package cdc_test

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"testing"

	"github.com/buildbarn/go-cdc"
	"github.com/stretchr/testify/require"
)

type chunkingResult struct {
	// Sizes of all chunks returned.
	sizes []int
	// For each call to ReadNextChunk() that returned a chunk, the
	// total number of chunks settled after that call.
	settledChunks []int
}

// getSizeBytes returns the total size of the first n chunks.
func (r *chunkingResult) getSizeBytes(n int) int {
	sizeBytes := 0
	for _, chunkSizeBytes := range r.sizes[:n] {
		sizeBytes += chunkSizeBytes
	}
	return sizeBytes
}

func chunkWithSettlement(t *testing.T, chunker cdc.ContentDefinedChunker, peeker cdc.Peeker) chunkingResult {
	result := chunkingResult{sizes: []int{}}
	totalSettledChunks := 0
	chunkReader := chunker.NewChunkReader(peeker)
	for {
		chunk, newlySettledChunks, err := chunkReader.ReadNextChunk()
		if err == io.EOF {
			require.Zero(t, newlySettledChunks)
			return result
		}
		require.NoError(t, err)
		result.sizes = append(result.sizes, len(chunk))

		// Only chunks that have been returned can settle.
		require.GreaterOrEqual(t, newlySettledChunks, 0)
		totalSettledChunks += newlySettledChunks
		require.LessOrEqual(t, totalSettledChunks, len(result.sizes))
		result.settledChunks = append(result.settledChunks, totalSettledChunks)
	}
}

func newPeeker(data []byte, useBufio bool, bufferSizeBytes int) cdc.Peeker {
	if useBufio {
		return bufio.NewReaderSize(bytes.NewReader(data), bufferSizeBytes)
	}
	return cdc.NewBytesPeeker(data)
}

// getAdversarialSuffixes returns data that may be appended to an input
// that is likely to cause cutting points to be selected differently.
func getAdversarialSuffixes(r *rand.Rand, prefix []byte, sizeBytes int, substitutionBox *cdc.SubstitutionBox) [][]byte {
	suffixes := [][]byte{make([]byte, sizeBytes)}
	r.Read(suffixes[0])

	// Long runs of identical bytes. Use bytes that either compare
	// lowest or highest after substitution, as these are likely to
	// be preferred by RepLexCDC.
	substitutedLowest, substitutedHighest := byte(0), byte(0)
	for b, substituted := range substitutionBox {
		if substituted == 0x00 {
			substitutedLowest = byte(b)
		} else if substituted == 0xff {
			substitutedHighest = byte(b)
		}
	}
	for _, b := range []byte{0x00, 0xff, substitutedLowest, substitutedHighest} {
		suffixes = append(suffixes, bytes.Repeat([]byte{b}, sizeBytes))
	}

	// Repetitions of data that precedes it, so that sequences
	// compare equal for as long as possible.
	if len(prefix) > 0 {
		period := 1 + r.Intn(min(len(prefix), 256))
		suffix := make([]byte, sizeBytes)
		for i := range suffix {
			suffix[i] = prefix[len(prefix)-period+i%period]
		}
		suffixes = append(suffixes, suffix)
	}
	return suffixes
}

func TestChunkReaderSettledChunks(t *testing.T) {
	gearTable := &cdc.FastContentDefinedChunkerGearTable
	substitutionBox := cdc.NewSeededSubstitutionBox([]byte("settled"))
	chunkers := map[string]cdc.ContentDefinedChunker{
		"AE":           cdc.NewAsymmetricExtremumContentDefinedChunker(128, 1024),
		"SimpleAE":     cdc.NewSimpleAsymmetricExtremumContentDefinedChunker(128, 1024),
		"SimpleRAM":    cdc.NewSimpleRapidAsymmetricMaximumContentDefinedChunker(128, 1024),
		"Fast":         cdc.NewFastContentDefinedChunker(gearTable, 1024),
		"Max":          cdc.NewMaxContentDefinedChunker(gearTable, 128, 1024),
		"SimpleMax":    cdc.NewSimpleMaxContentDefinedChunker(gearTable, 128, 1024),
		"RepMax":       cdc.NewRepMaxContentDefinedChunker(gearTable, 128, 1024),
		"SimpleRepMax": cdc.NewSimpleRepMaxContentDefinedChunker(gearTable, 128, 1024),
		"RepLex":       cdc.NewRepLexContentDefinedChunker(substitutionBox, 128, 1024),
		"SimpleRepLex": cdc.NewSimpleRepLexContentDefinedChunker(substitutionBox, 128, 1024),

		// Small horizons, so that cutting points frequently need
		// to be selected without the chunk being complete.
		"RepMaxHorizon0":         cdc.NewRepMaxContentDefinedChunker(gearTable, 128, 0),
		"RepMaxHorizon100":       cdc.NewRepMaxContentDefinedChunker(gearTable, 128, 100),
		"SimpleRepMaxHorizon100": cdc.NewSimpleRepMaxContentDefinedChunker(gearTable, 128, 100),
		"RepLexHorizon0":         cdc.NewRepLexContentDefinedChunker(substitutionBox, 128, 0),
		"RepLexHorizon100":       cdc.NewRepLexContentDefinedChunker(substitutionBox, 128, 100),
		"SimpleRepLexHorizon100": cdc.NewSimpleRepLexContentDefinedChunker(substitutionBox, 128, 100),
	}

	for name, chunker := range chunkers {
		t.Run(name, func(t *testing.T) {
			peekSizeBytes := chunker.GetMaximumPeekSizeBytes()
			r := rand.New(rand.NewSource(rand.Int63()))
			for iteration := 0; iteration < 100; iteration++ {
				// Alternate between random data and data
				// using a small alphabet, as the latter
				// tends to contain repetitions.
				data := make([]byte, r.Intn(8*1024))
				r.Read(data)
				if alphabet := iteration % 4; alphabet > 0 {
					for i := range data {
						data[i] %= byte(alphabet + 1)
					}
				}
				useBufio := iteration%2 == 0

				full := chunkWithSettlement(t, chunker, newPeeker(data, useBufio, peekSizeBytes))
				require.Equal(t, len(data), full.getSizeBytes(len(full.sizes)))
				if len(full.sizes) == 0 {
					continue
				}

				// The amount of data that has been returned,
				// but is not settled, must remain bounded.
				for n := range full.sizes {
					returnedSizeBytes := full.getSizeBytes(n + 1)
					if len(data)-returnedSizeBytes >= peekSizeBytes {
						require.Less(t, returnedSizeBytes-full.getSizeBytes(full.settledChunks[n]), 2*peekSizeBytes)
					}
				}

				for n := range full.sizes {
					t.Run(fmt.Sprintf("Iteration=%d/Call=%d", iteration, n), func(t *testing.T) {
						// Chunks that are settled must also
						// be returned if the input ends right
						// after the data that was returned, or
						// if it is followed by different data.
						returnedSizeBytes := full.getSizeBytes(n + 1)
						settledChunks := full.settledChunks[n]
						truncated := chunkWithSettlement(t, chunker, newPeeker(data[:returnedSizeBytes], useBufio, peekSizeBytes))
						require.LessOrEqual(t, settledChunks, len(truncated.sizes))
						require.Equal(t, full.sizes[:settledChunks], truncated.sizes[:settledChunks])

						for _, suffix := range getAdversarialSuffixes(r, data[:returnedSizeBytes], 2*peekSizeBytes, substitutionBox) {
							extended := chunkWithSettlement(t, chunker, newPeeker(append(data[:returnedSizeBytes:returnedSizeBytes], suffix...), useBufio, peekSizeBytes))
							require.LessOrEqual(t, settledChunks, len(extended.sizes))
							require.Equal(t, full.sizes[:settledChunks], extended.sizes[:settledChunks])
						}

						// It must be possible to resume
						// chunking at the end of the last
						// settled chunk.
						resumed := chunkWithSettlement(t, chunker, newPeeker(data[full.getSizeBytes(settledChunks):], useBufio, peekSizeBytes))
						require.Equal(t, full.sizes[settledChunks:], resumed.sizes)
					})
				}
			}
		})
	}
}

// growingPeeker is a Peeker for data of which only a prefix is
// visible. This prefix may be extended while the Peeker is in use,
// thereby simulating input that is appended to after end-of-file was
// observed.
type growingPeeker struct {
	data         []byte
	visibleBytes int
	reportedEOF  bool
}

func (p *growingPeeker) Discard(n int) (int, error) {
	if n > p.visibleBytes {
		n = p.visibleBytes
		p.data, p.visibleBytes = p.data[n:], 0
		p.reportedEOF = true
		return n, io.EOF
	}
	p.data, p.visibleBytes = p.data[n:], p.visibleBytes-n
	return n, nil
}

func (p *growingPeeker) Peek(n int) ([]byte, error) {
	if n > p.visibleBytes {
		p.reportedEOF = true
		return p.data[:p.visibleBytes:p.visibleBytes], io.EOF
	}
	return p.data[:n:n], nil
}

func TestChunkReaderSettledChunksGrowingInput(t *testing.T) {
	gearTable := &cdc.FastContentDefinedChunkerGearTable
	substitutionBox := cdc.NewSeededSubstitutionBox([]byte("settled"))
	chunkers := map[string]cdc.ContentDefinedChunker{
		"AE":               cdc.NewAsymmetricExtremumContentDefinedChunker(128, 1024),
		"SimpleAE":         cdc.NewSimpleAsymmetricExtremumContentDefinedChunker(128, 1024),
		"SimpleRAM":        cdc.NewSimpleRapidAsymmetricMaximumContentDefinedChunker(128, 1024),
		"Fast":             cdc.NewFastContentDefinedChunker(gearTable, 1024),
		"Max":              cdc.NewMaxContentDefinedChunker(gearTable, 128, 1024),
		"SimpleMax":        cdc.NewSimpleMaxContentDefinedChunker(gearTable, 128, 1024),
		"RepMax":           cdc.NewRepMaxContentDefinedChunker(gearTable, 128, 1024),
		"RepMaxHorizon100": cdc.NewRepMaxContentDefinedChunker(gearTable, 128, 100),
		"SimpleRepMax":     cdc.NewSimpleRepMaxContentDefinedChunker(gearTable, 128, 1024),
		"RepLex":           cdc.NewRepLexContentDefinedChunker(substitutionBox, 128, 1024),
		"RepLexHorizon100": cdc.NewRepLexContentDefinedChunker(substitutionBox, 128, 100),
		"SimpleRepLex":     cdc.NewSimpleRepLexContentDefinedChunker(substitutionBox, 128, 1024),
	}

	for name, chunker := range chunkers {
		t.Run(name, func(t *testing.T) {
			r := rand.New(rand.NewSource(rand.Int63()))
			for iteration := 0; iteration < 200; iteration++ {
				data := make([]byte, 1+r.Intn(16*1024))
				r.Read(data)
				full := chunkWithSettlement(t, chunker, cdc.NewBytesPeeker(data))

				// Read chunks until all data in the prefix has
				// been returned. Then make the remainder of the
				// data visible and continue reading.
				peeker := growingPeeker{data: data, visibleBytes: r.Intn(len(data) + 1)}
				prefixSizeBytes := peeker.visibleBytes
				chunkReader := chunker.NewChunkReader(&peeker)
				var sizes []int
				var returnedSizeBytes int64
				settledChunks := 0
				grown, reportedEOFBeforeGrowing := false, false
				for {
					if !grown && returnedSizeBytes == int64(prefixSizeBytes) {
						grown, reportedEOFBeforeGrowing = true, peeker.reportedEOF
						peeker.visibleBytes = len(data) - prefixSizeBytes
					}
					chunk, newlySettledChunks, err := chunkReader.ReadNextChunk()
					if err == io.EOF {
						break
					}
					require.NoError(t, err)
					sizes = append(sizes, len(chunk))
					returnedSizeBytes += int64(len(chunk))
					settledChunks += newlySettledChunks
				}

				// Once end-of-file has been observed, the
				// ChunkReader must not read any more data.
				if reportedEOFBeforeGrowing {
					require.Equal(t, int64(prefixSizeBytes), returnedSizeBytes)
				} else {
					require.Equal(t, int64(len(data)), returnedSizeBytes)
				}

				// Chunks making up the settled data must be
				// identical to the ones of the full input.
				require.LessOrEqual(t, settledChunks, len(sizes))
				require.LessOrEqual(t, settledChunks, len(full.sizes))
				require.Equal(t, full.sizes[:settledChunks], sizes[:settledChunks])
			}
		})
	}
}

func TestRepLexSettledChunksLookahead(t *testing.T) {
	// RepLexCDC may reject a potential cutting point by looking at
	// data that comes after it. If this data lies past the end of the
	// chunks that have been returned, it must not report any chunks
	// that depend on it as being settled.
	//
	// In this input the cutting point at offset 18 is slightly more
	// preferable than the one at offset 34. This is determined by the
	// byte at offset 37, while the second chunk ends at offset 36.
	const minSizeBytes = 18
	data1 := make([]byte, 12*minSizeBytes)
	copy(data1[18:], []byte{0xff, 0x80, 0x80, 0x20})
	copy(data1[34:], []byte{0xff, 0x80, 0x80, 0x10})
	data2 := append([]byte(nil), data1...)
	data2[37] = 0xff

	for name, newChunker := range map[string]func(*cdc.SubstitutionBox, int, int) cdc.ContentDefinedChunker{
		"RepLex":       cdc.NewRepLexContentDefinedChunker,
		"SimpleRepLex": cdc.NewSimpleRepLexContentDefinedChunker,
	} {
		for substitutionBoxName, substitutionBox := range repLexSubstitutionBoxes {
			t.Run(name+"/"+substitutionBoxName, func(t *testing.T) {
				chunker := newChunker(substitutionBox, minSizeBytes, 8*minSizeBytes)
				result1 := chunkWithSettlement(t, chunker, cdc.NewBytesPeeker(invertSubstitution(substitutionBox, data1)))
				require.Equal(t, []int{18, 18}, result1.sizes[:2])

				// Changing the byte at offset 37 causes the first
				// chunk to change. It can thus not be settled after
				// only returning the first 36 bytes.
				result2 := chunkWithSettlement(t, chunker, cdc.NewBytesPeeker(invertSubstitution(substitutionBox, data2)))
				require.Equal(t, 34, result2.sizes[0])
				require.Equal(t, []int{0, 0}, result1.settledChunks[:2])
			})
		}
	}
}
