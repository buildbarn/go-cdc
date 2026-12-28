package cdc

import (
	"bytes"
	"encoding/binary"
	"io"
	"math/bits"
	"slices"
)

// repLexIncompleteChunks represents a sequence of potential cutting
// points that are equidistant.
//
// In the case of RepMaxCDC, potential cutting points tend to be
// randomly distributed, only occurring with a relatively low
// probability. However, in the case of RepLexCDC it is easily possible
// to create long runs of closely spaced potential cutting points.
//
// Consider the sequence "...bababababac...". In that case each "b" and
// "c" is a potential cutting point, with the most preferable one being
// (the ones closest to) "c". For such a sequence, the `last` field will
// contain the offset of "c", and `period` will be set to 2.
type repLexIncompleteChunks struct {
	last   int
	period int
}

type repLexContentDefinedChunker struct {
	// TODO: Add support for synchronizing.
	nonSynchronizableContentDefinedChunker

	substitutionBox *SubstitutionBox
	minSizeBytes    int
	peekSizeBytes   int
}

// NewRepLexContentDefinedChunker returns a content defined chunker
// that, like RepMaxCDC, repeatedly applies the chunking process until
// chunks are [minSizeBytes, 2*minSizeBytes) in size.
//
// The difference between this algorithm and RepMaxCDC is that this
// algorithm does not use rolling hash functions. Instead, it selects
// cutting points by computing lexicographically maximum suffixes. By
// not depending on a rolling hash function with a fixed window size,
// this algorithm is capable of selecting cutting points in a more
// stable manner.
//
// A downside of using lexicographic comparisons is that it will cause
// poor performance if input data is sorted. In that case the start of
// each record may be treated as a potential cutting point, leading to
// excessive memory usage and poor chunking behavior. To address this,
// data is first passed through an S-box (substitution box).
func NewRepLexContentDefinedChunker(substitutionBox *SubstitutionBox, minSizeBytes, horizonSizeBytes int) ContentDefinedChunker {
	return &repLexContentDefinedChunker{
		substitutionBox: substitutionBox,
		minSizeBytes:    minSizeBytes,
		peekSizeBytes:   2*minSizeBytes + horizonSizeBytes,
	}
}

func (c *repLexContentDefinedChunker) NewChunkReader(peeker Peeker) ChunkReader {
	return &repLexChunkReader{
		contentDefinedChunker:      c,
		peeker:                     errorStoppingPeeker{Peeker: peeker},
		completeChunks:             make([]int, 0, c.peekSizeBytes/c.minSizeBytes),
		completeChunkSettleOffsets: make([]int64, 0, c.peekSizeBytes/c.minSizeBytes),
		oldChunks:                  make([]repLexIncompleteChunks, 0, 64),
		firstBestChunks:            repLexIncompleteChunks{},
		currentChunk:               1,
	}
}

func (c *repLexContentDefinedChunker) GetMaximumPeekSizeBytes() int {
	return c.peekSizeBytes
}

type repLexChunkReader struct {
	contentDefinedChunker *repLexContentDefinedChunker
	peeker                errorStoppingPeeker
	settlementTracker

	// The size of the previous chunk returned by ReadNextChunk().
	// This amount of data will be discarded from the input stream
	// at the start of the next call to ReadNextChunk().
	previousChunkSizeBytes int

	// List of chunks for which no future data can influence their
	// length. For each chunk, its size is stored. Chunks are stored
	// in reverse order, so that they can be popped from the end.
	completeChunks []int

	// For each of the chunks in completeChunks, the offset in the
	// input up to which data needs to be returned for the chunk to
	// become settled.
	completeChunkSettleOffsets []int64

	// List of cutting points that will determine the length of
	// future chunks. The data after the positions of the cutting
	// points in this list will be strictly monotonically increasing
	// when compared lexicographically.
	//
	// Cutting points are addressed relative to the first eligible
	// position at which they may be placed (i.e., the end of the
	// last complete chunk, plus the minimum chunk size). This means
	// that the first entry is always equal to zero.
	oldChunks       []repLexIncompleteChunks
	firstBestChunks repLexIncompleteChunks

	// Last occurrence of the data associated with the best
	// potential cutting point. If the same data occurs at two
	// different positions, the algorithm should prefer cutting at
	// the first occurrence. However, in order to properly compute
	// periodicity, we must also keep track of the last occurrence.
	lastBestChunk int

	// Offset for which it's being checked whether it corresponds to
	// a potential cutting point.
	currentChunk int

	// Number of bytes past `currentChunk` that are equal to those
	// past `lastBestChunk`.
	matchLength int
}

func (r *repLexChunkReader) ReadNextChunk() ([]byte, int, error) {
	// Discard data that was handed out by the previous call.
	discardedSizeBytes, err := r.peeker.Discard(r.previousChunkSizeBytes)
	r.previousChunkSizeBytes -= discardedSizeBytes
	if err != nil {
		return nil, 0, err
	}

	// If the previous iteration yielded multiple chunks, we can
	// return them without peeking the full horizon. Doing so allows
	// us to discard data as aggressively as possible. This reduces
	// the amount of data that needs to be retained (copied) when
	// the read buffer is refilled.
	completeChunks := r.completeChunks
	if len(completeChunks) > 0 {
		firstChunk := completeChunks[len(completeChunks)-1]
		d, err := r.peeker.Peek(firstChunk)
		if err != nil {
			return nil, 0, err
		}
		r.previousChunkSizeBytes = firstChunk
		r.completeChunks = completeChunks[:len(completeChunks)-1]
		settleOffset := r.completeChunkSettleOffsets[len(r.completeChunkSettleOffsets)-1]
		r.completeChunkSettleOffsets = r.completeChunkSettleOffsets[:len(r.completeChunkSettleOffsets)-1]
		return d, r.settleAt(firstChunk, settleOffset), nil
	}

	// Gain access to the data corresponding to the next chunk(s).
	// If we're reaching the end of the input, either consume all
	// data or leave at least minSizeBytes behind. This ensures that
	// all chunks of the file are at least minSizeBytes in size,
	// assuming the file is as well.
	c := r.contentDefinedChunker
	d, err := r.peeker.Peek(c.peekSizeBytes)
	if err != nil && err != io.EOF {
		return nil, 0, err
	}
	minSizeBytes := c.minSizeBytes
	if len(d) < 2*minSizeBytes {
		if len(d) == 0 {
			return nil, 0, io.EOF
		}
		r.previousChunkSizeBytes = len(d)
		return d, r.settleAfter(len(d), c.peekSizeBytes), nil
	}

	// Continue processing input where the previous call left off.
	completeChunkSettleOffsets := r.completeChunkSettleOffsets
	var completedRegionSizeBytes int
	uncompletedRegion := d[minSizeBytes:]
	oldChunks := r.oldChunks
	firstBestChunks := r.firstBestChunks
	lastBestChunk := r.lastBestChunk
	currentChunk := r.currentChunk
	matchLength := r.matchLength
	sbox := c.substitutionBox

	if matchLength != 0 {
		goto MatchSlow
	}

MatchFirstBytes:
	// Optimize the case where we haven't yet matched any leading
	// bytes, and the region to scan is still sufficiently large. In
	// that case we may compare eight bytes at once, processing
	// blocks of eight offsets per iteration.
	//
	// Stop before reaching the last offset at which a better cutting
	// point may be placed. The code that compares individual bytes
	// needs to process it, so that chunks are completed.
	if maxOffset := min(firstBestChunks.last+minSizeBytes-9, len(uncompletedRegion)-16); currentChunk <= maxOffset {
		bestFirstByte := sbox[uncompletedRegion[lastBestChunk]]
		bestFirstBytes := uint64(bestFirstByte)<<56 |
			uint64(sbox[uncompletedRegion[lastBestChunk+1]])<<48 |
			uint64(sbox[uncompletedRegion[lastBestChunk+2]])<<40 |
			uint64(sbox[uncompletedRegion[lastBestChunk+3]])<<32 |
			uint64(sbox[uncompletedRegion[lastBestChunk+4]])<<24 |
			uint64(sbox[uncompletedRegion[lastBestChunk+5]])<<16 |
			uint64(sbox[uncompletedRegion[lastBestChunk+6]])<<8 |
			uint64(sbox[uncompletedRegion[lastBestChunk+7]])
		var mergedFirstBytes uint64
		i := currentChunk
		if bestFirstByte == 0xff {
			// The best potential cutting point starts with
			// the byte that has the highest possible value.
			// Any better one needs to start with the same
			// byte. Use this to skip blocks in which this
			// byte does not occur.
			//
			// If it does occur, compare all offsets in the
			// block, even though most don't start with the
			// right byte. This keeps branches predictable,
			// meaning that performance remains acceptable if
			// the byte occurs frequently. It does mean that
			// the first byte needs to be part of the
			// comparison, as it rejects those offsets.
			//
			// Calling bytes.IndexByte() is relatively
			// expensive if it only skips a small amount of
			// data. Only do so after observing multiple
			// blocks in a row that don't contain the byte.
			const lowBits, topBits = 0x0101010101010101, 0x8080808080808080
			const minNonMatchingBlocks = 4
			repeatedFirstByte := uint64(uncompletedRegion[lastBestChunk]) * lowBits
			var currentBytes, nextBytes uint64
			nextBytesOffset := -1
			nonMatchingBlocks := 0
			for i <= maxOffset {
				// Bytes that are equal become zero. Check
				// whether there are any by letting those
				// borrow.
				difference := binary.LittleEndian.Uint64(uncompletedRegion[i:]) ^ repeatedFirstByte
				if (difference-lowBits)&^difference&topBits == 0 {
					i += 8
					nonMatchingBlocks++
					if nonMatchingBlocks < minNonMatchingBlocks {
						continue
					}

					// The byte does not seem to occur
					// frequently. Use bytes.IndexByte()
					// to jump to the next occurrence,
					// as it is a lot faster at skipping
					// large amounts of data.
					nonMatchingBlocks = 0
					distance := bytes.IndexByte(uncompletedRegion[i:maxOffset+8], uncompletedRegion[lastBestChunk])
					if distance < 0 {
						i = maxOffset + 8
						break
					}
					i += distance
					if i > maxOffset {
						break
					}

					// Only compare this occurrence, as
					// the ones following it are likely
					// not nearby.
					mergedFirstBytes = uint64(sbox[uncompletedRegion[i]])<<56 |
						uint64(sbox[uncompletedRegion[i+1]])<<48 |
						uint64(sbox[uncompletedRegion[i+2]])<<40 |
						uint64(sbox[uncompletedRegion[i+3]])<<32 |
						uint64(sbox[uncompletedRegion[i+4]])<<24 |
						uint64(sbox[uncompletedRegion[i+5]])<<16 |
						uint64(sbox[uncompletedRegion[i+6]])<<8 |
						uint64(sbox[uncompletedRegion[i+7]])
					if mergedFirstBytes >= bestFirstBytes {
						goto MaybeFoundBetter
					}
					i++
					continue
				}
				nonMatchingBlocks = 0

				// Load the block and the one following
				// it. Reuse the latter if the previous
				// block was compared as well.
				if nextBytesOffset == i {
					currentBytes = nextBytes
				} else {
					currentBytes = uint64(sbox[uncompletedRegion[i]])<<56 |
						uint64(sbox[uncompletedRegion[i+1]])<<48 |
						uint64(sbox[uncompletedRegion[i+2]])<<40 |
						uint64(sbox[uncompletedRegion[i+3]])<<32 |
						uint64(sbox[uncompletedRegion[i+4]])<<24 |
						uint64(sbox[uncompletedRegion[i+5]])<<16 |
						uint64(sbox[uncompletedRegion[i+6]])<<8 |
						uint64(sbox[uncompletedRegion[i+7]])
				}
				nextBytesOffset = i + 8
				nextBytes = uint64(sbox[uncompletedRegion[i+8]])<<56 |
					uint64(sbox[uncompletedRegion[i+9]])<<48 |
					uint64(sbox[uncompletedRegion[i+10]])<<40 |
					uint64(sbox[uncompletedRegion[i+11]])<<32 |
					uint64(sbox[uncompletedRegion[i+12]])<<24 |
					uint64(sbox[uncompletedRegion[i+13]])<<16 |
					uint64(sbox[uncompletedRegion[i+14]])<<8 |
					uint64(sbox[uncompletedRegion[i+15]])
				mergedFirstBytes = currentBytes
				if mergedFirstBytes >= bestFirstBytes {
					goto MaybeFoundBetter
				}
				mergedFirstBytes = (currentBytes << 8) | (nextBytes >> 56)
				if mergedFirstBytes >= bestFirstBytes {
					i += 1
					goto MaybeFoundBetter
				}
				mergedFirstBytes = (currentBytes << 16) | (nextBytes >> 48)
				if mergedFirstBytes >= bestFirstBytes {
					i += 2
					goto MaybeFoundBetter
				}
				mergedFirstBytes = (currentBytes << 24) | (nextBytes >> 40)
				if mergedFirstBytes >= bestFirstBytes {
					i += 3
					goto MaybeFoundBetter
				}
				mergedFirstBytes = (currentBytes << 32) | (nextBytes >> 32)
				if mergedFirstBytes >= bestFirstBytes {
					i += 4
					goto MaybeFoundBetter
				}
				mergedFirstBytes = (currentBytes << 40) | (nextBytes >> 24)
				if mergedFirstBytes >= bestFirstBytes {
					i += 5
					goto MaybeFoundBetter
				}
				mergedFirstBytes = (currentBytes << 48) | (nextBytes >> 16)
				if mergedFirstBytes >= bestFirstBytes {
					i += 6
					goto MaybeFoundBetter
				}
				mergedFirstBytes = (currentBytes << 56) | (nextBytes >> 8)
				if mergedFirstBytes >= bestFirstBytes {
					i += 7
					goto MaybeFoundBetter
				}
				i += 8
			}
		} else {
			// Unroll the loop, similar to what we do for
			// plain RepMaxCDC.
			currentFirstBytes := uint64(sbox[uncompletedRegion[i]])<<48 |
				uint64(sbox[uncompletedRegion[i+1]])<<40 |
				uint64(sbox[uncompletedRegion[i+2]])<<32 |
				uint64(sbox[uncompletedRegion[i+3]])<<24 |
				uint64(sbox[uncompletedRegion[i+4]])<<16 |
				uint64(sbox[uncompletedRegion[i+5]])<<8 |
				uint64(sbox[uncompletedRegion[i+6]])

			// Comparing the final block, starting at maxOffset,
			// requires access to 15 bytes. The first seven
			// bytes of every block have already been loaded.
			// Let j refer to the ones following it, as
			// computing i for every block is slower.
			region := uncompletedRegion[:maxOffset+15]
			j := i + 7
			for ; j+8 <= len(region); j += 8 {
				b := [8]byte(region[j : j+8])
				newFirstBytes := uint64(sbox[b[0]])
				mergedFirstBytes = (currentFirstBytes << 8) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 7
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(sbox[b[1]])
				mergedFirstBytes = (currentFirstBytes << 16) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 6
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(sbox[b[2]])
				mergedFirstBytes = (currentFirstBytes << 24) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 5
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(sbox[b[3]])
				mergedFirstBytes = (currentFirstBytes << 32) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 4
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(sbox[b[4]])
				mergedFirstBytes = (currentFirstBytes << 40) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 3
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(sbox[b[5]])
				mergedFirstBytes = (currentFirstBytes << 48) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 2
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(sbox[b[6]])
				mergedFirstBytes = (currentFirstBytes << 56) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 1
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(sbox[b[7]])
				mergedFirstBytes = newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j
					goto MaybeFoundBetter
				}
				currentFirstBytes = mergedFirstBytes
			}
			i = j - 7
		}

		// Too few offsets remain to process a full block.
		// Process those byte-wise.
		currentChunk = i
		goto MatchSlow

	MaybeFoundBetter:
		currentChunk = i
		if mergedFirstBytes == bestFirstBytes {
			// First eight bytes match those at the best known
			// offset. Continue byte-wise matching.
			matchLength = 8
			goto MatchSlow
		}
		matchLength = bits.LeadingZeros64(mergedFirstBytes^bestFirstBytes) >> 3
		goto FoundBetter
	}
	goto MatchSlow

	// Current candidate is better than what has already been
	// observed. Store its offset.
FoundBetter:
	if distance := currentChunk - firstBestChunks.last; firstBestChunks.period == distance {
		firstBestChunks.last = currentChunk
	} else {
		oldChunks = append(oldChunks, firstBestChunks)
		firstBestChunks = repLexIncompleteChunks{
			last:   currentChunk,
			period: distance,
		}
	}

	// If the best potential cutting point is followed by repeated
	// data, we we may register multiple potential cutting points at
	// once.
	if period := currentChunk - lastBestChunk; matchLength >= period {
		lastBestChunk = currentChunk + matchLength/period*period
		if firstBestChunks.period == period {
			firstBestChunks.last = lastBestChunk
		} else {
			oldChunks = append(oldChunks, firstBestChunks)
			firstBestChunks = repLexIncompleteChunks{
				last:   lastBestChunk,
				period: period,
			}
		}
	} else {
		lastBestChunk = currentChunk
	}
	currentChunk = lastBestChunk + 1
	matchLength = 0
	goto MatchFirstBytes

MatchSlow:
	for currentChunk+matchLength < len(uncompletedRegion) {
		if ca, cb := sbox[uncompletedRegion[lastBestChunk+matchLength]], sbox[uncompletedRegion[currentChunk+matchLength]]; ca > cb {
			// Current candidate is worse than what has
			// already been observed. Reset and match from
			// the beginning.
			currentChunk += matchLength + 1
			if currentChunk >= firstBestChunks.last+minSizeBytes {
				completedRegionSizeBytes = currentChunk
				goto CompleteChunks
			}
			matchLength = 0
			goto MatchFirstBytes
		} else if ca < cb {
			goto FoundBetter
		} else {
			// Best candidate and current candidate share the
			// same prefix. Continue matching the next byte.
			matchLength++
			if matchLength == minSizeBytes {
				// We only want to compare up to minSizeBytes
				// of data, as otherwise we may be influenced
				// by data residing beyond the resulting
				// chunk.
				//
				// If we end up here, the best and current
				// candidate are equally good. As the
				// algorithm should prefer cutting at the
				// first occurrence of data, the current
				// candidate is not eligible. However, the
				// current candidate should still be respected
				// to make computation of the period work.
				period := currentChunk - lastBestChunk
				completedRegionSizeBytes = currentChunk + matchLength
				lastBestChunk = currentChunk
				currentChunk += period
				if currentChunk >= firstBestChunks.last+minSizeBytes {
					goto CompleteChunks
				}
				matchLength -= period
			}
		}
		continue

	CompleteChunks:
		// We've reached the point where none of the cutting
		// points obtained thus far can be further influenced by
		// data that follows. This means we can complete all
		// chunks up to this point.
		//
		// Perform a reverse pass against all obtained cutting
		// points to select ones that are at least minSizeBytes
		// apart.
		//
		// Completing these chunks required inspecting data up to
		// completedRegionSizeBytes into the uncompleted region.
		// Once that data has been returned, these chunks become
		// settled.
		//
		// When comparing eight bytes at once, candidates close to
		// the end of the region may have been rejected based on
		// up to six bytes past it. Those bytes need to be
		// accounted for as well. This never exceeds the amount of
		// data that is available, or what is needed to compare
		// minSizeBytes of the final candidate.
		completedRegionSizeBytes = max(
			completedRegionSizeBytes,
			min(
				firstBestChunks.last+minSizeBytes+min(6, minSizeBytes-1),
				len(uncompletedRegion),
			),
		)
		settleOffset := r.getChunkOffset() + int64(len(d)-len(uncompletedRegion)+completedRegionSizeBytes)
		uncompletedRegion = uncompletedRegion[minSizeBytes+firstBestChunks.last:]
		previousCompleteChunksCount := len(completeChunks)
		for i := len(oldChunks) - 1; firstBestChunks.last >= minSizeBytes; i-- {
			previousChunk := oldChunks[i]
			for {
				maxNextChunk := firstBestChunks.last - minSizeBytes
				if previousChunk.last > maxNextChunk {
					break
				}
				chunk := previousChunk.last + (maxNextChunk-previousChunk.last)/firstBestChunks.period*firstBestChunks.period
				completeChunks = append(completeChunks, firstBestChunks.last-chunk)
				firstBestChunks.last = chunk
			}
			firstBestChunks.period = previousChunk.period
		}
		completeChunks = append(completeChunks, minSizeBytes+firstBestChunks.last)
		slices.Reverse(completeChunks[previousCompleteChunksCount:])
		for len(completeChunkSettleOffsets) < len(completeChunks) {
			completeChunkSettleOffsets = append(completeChunkSettleOffsets, settleOffset)
		}

		// Reinitialize, so that we compute chunks following the
		// ones that were completed.
		oldChunks = oldChunks[:0]
		firstBestChunks = repLexIncompleteChunks{}
		lastBestChunk = 0
		currentChunk = 1
		matchLength = 0
		if len(uncompletedRegion) <= 1 {
			break
		}
		goto MatchFirstBytes
	}

	// Processed the full horizon. Return the first chunk.
	var firstChunk int
	var settleOffset int64
	if len(completeChunks) > 0 {
		slices.Reverse(completeChunks)
		firstChunk = completeChunks[len(completeChunks)-1]
		completeChunks = completeChunks[:len(completeChunks)-1]
		slices.Reverse(completeChunkSettleOffsets)
		settleOffset = completeChunkSettleOffsets[len(completeChunkSettleOffsets)-1]
		completeChunkSettleOffsets = completeChunkSettleOffsets[:len(completeChunkSettleOffsets)-1]
	} else {
		// The process above did not yield any complete chunks,
		// either because we reached the end of the file or the
		// horizon size wasn't large enough.
		//
		// Ensure that we pick a cutting point respecting the
		// maximum chunk size that still allows us to pick the
		// most optimal cutting point in the horizon later on.
		//
		// The process above doesn't just guarantee finding all
		// potential cutting points inside the horizon. It may
		// also discover ones in the minSizeBytes that were
		// peeked beyond it. In order behave consistency with
		// the simple algorithm, we first remove the excess
		// cutting points.
		for len(oldChunks) > 0 && oldChunks[len(oldChunks)-1].last >= len(d)-2*minSizeBytes {
			firstBestChunks = oldChunks[len(oldChunks)-1]
			oldChunks = oldChunks[:len(oldChunks)-1]
		}
		if firstBestChunks.last > len(d)-2*minSizeBytes {
			firstBestChunks.last -= (firstBestChunks.last - (len(d) - 2*minSizeBytes) + (firstBestChunks.period - 1)) / firstBestChunks.period * firstBestChunks.period
		}
		for i := len(oldChunks) - 1; firstBestChunks.last >= minSizeBytes; i-- {
			previousChunk := oldChunks[i]
			for {
				maxNextChunk := firstBestChunks.last - minSizeBytes
				if previousChunk.last > maxNextChunk {
					break
				}
				chunk := previousChunk.last + (maxNextChunk-previousChunk.last)/firstBestChunks.period*firstBestChunks.period
				firstBestChunks.last = chunk
			}
			firstBestChunks.period = previousChunk.period
		}

		// RepMaxCDC has logic for preserving cutting points,
		// only recomputing ones in a small region following the
		// chunk. We simply reinitialize at this point.
		//
		// TODO: Do we want to port over this logic? Given a
		// sufficiently large horizon, this should only occur
		// rarely.
		firstChunk = minSizeBytes + firstBestChunks.last

		// The cutting point selected above depends on all data
		// in the horizon. If the horizon was truncated by
		// end-of-file, the chunk will thus never settle.
		settleOffset = r.getChunkOffset() + int64(c.peekSizeBytes)
		oldChunks = oldChunks[:0]
		firstBestChunks = repLexIncompleteChunks{}
		lastBestChunk = 0
		currentChunk = 1
		matchLength = 0
	}
	r.previousChunkSizeBytes = firstChunk
	r.completeChunks = completeChunks
	r.completeChunkSettleOffsets = completeChunkSettleOffsets
	r.oldChunks = oldChunks
	r.firstBestChunks = firstBestChunks
	r.lastBestChunk = lastBestChunk
	r.currentChunk = currentChunk
	r.matchLength = matchLength
	return d[:firstChunk], r.settleAt(firstChunk, settleOffset), nil
}
