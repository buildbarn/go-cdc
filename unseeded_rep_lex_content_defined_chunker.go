package cdc

import (
	"bytes"
	"encoding/binary"
	"math/bits"
)

// unseededRepLexContentDefinedChunker is an implementation of RepLexCDC
// that is optimized for the case where the substitution box is equal to
// NoSubstitutionBox. Because bytes don't need to be substituted, it can
// load multiple bytes at once.
//
// To allow for fair comparisons between the two, this implementation
// should only differ from seededRepLexContentDefinedChunker in how bytes
// are loaded. It should not contain any optimizations that depend on the
// input, as those may cause it to be slower in some cases.
type unseededRepLexContentDefinedChunker struct {
	repLexContentDefinedChunker
}

func (c *unseededRepLexContentDefinedChunker) NewChunkReader(peeker Peeker) ChunkReader {
	return &unseededRepLexChunkReader{
		repLexChunkReader: c.newChunkReader(peeker),
	}
}

type unseededRepLexChunkReader struct {
	repLexChunkReader
}

func (r *unseededRepLexChunkReader) ReadNextChunk() ([]byte, int, error) {
	chunk, settledChunks, d, err := r.readWithoutScanning()
	if d == nil {
		return chunk, settledChunks, err
	}

	// Continue processing input where the previous call left off.
	minSizeBytes := r.minSizeBytes
	var completedRegionSizeBytes int
	uncompletedRegion := d[minSizeBytes:]
	oldChunks := r.oldChunks
	firstBestChunks := r.firstBestChunks
	lastBestChunk := r.lastBestChunk
	currentChunk := r.currentChunk
	matchLength := r.matchLength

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
		bestFirstByte := uncompletedRegion[lastBestChunk]
		bestFirstBytes := binary.BigEndian.Uint64(uncompletedRegion[lastBestChunk : lastBestChunk+8])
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
					mergedFirstBytes = binary.BigEndian.Uint64(uncompletedRegion[i : i+8])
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
					currentBytes = binary.BigEndian.Uint64(uncompletedRegion[i : i+8])
				}
				nextBytesOffset = i + 8
				nextBytes = binary.BigEndian.Uint64(uncompletedRegion[i+8 : i+16])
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
			currentFirstBytes := binary.BigEndian.Uint64(uncompletedRegion[i:i+8]) >> 8

			// Comparing the final block, starting at maxOffset,
			// requires access to 15 bytes. The first seven
			// bytes of every block have already been loaded.
			// Let j refer to the ones following it, as
			// computing i for every block is slower.
			region := uncompletedRegion[:maxOffset+15]
			j := i + 7
			for ; j+8 <= len(region); j += 8 {
				b := [8]byte(region[j : j+8])
				newFirstBytes := uint64(b[0])
				mergedFirstBytes = (currentFirstBytes << 8) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 7
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(b[1])
				mergedFirstBytes = (currentFirstBytes << 16) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 6
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(b[2])
				mergedFirstBytes = (currentFirstBytes << 24) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 5
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(b[3])
				mergedFirstBytes = (currentFirstBytes << 32) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 4
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(b[4])
				mergedFirstBytes = (currentFirstBytes << 40) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 3
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(b[5])
				mergedFirstBytes = (currentFirstBytes << 48) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 2
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(b[6])
				mergedFirstBytes = (currentFirstBytes << 56) | newFirstBytes
				if mergedFirstBytes >= bestFirstBytes {
					i = j - 1
					goto MaybeFoundBetter
				}
				newFirstBytes = (newFirstBytes << 8) | uint64(b[7])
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
		// Skip eight bytes at once if they are all equal. Always
		// leave at least one byte to be compared below, as that
		// code deals with reaching minSizeBytes.
		if matchLength+8 < minSizeBytes && currentChunk+matchLength+8 <= len(uncompletedRegion) {
			difference := binary.LittleEndian.Uint64(uncompletedRegion[lastBestChunk+matchLength:]) ^
				binary.LittleEndian.Uint64(uncompletedRegion[currentChunk+matchLength:])
			if difference == 0 {
				matchLength += 8
				continue
			}
			matchLength += bits.TrailingZeros64(difference) >> 3
		}

		if ca, cb := uncompletedRegion[lastBestChunk+matchLength], uncompletedRegion[currentChunk+matchLength]; ca > cb {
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
		uncompletedRegion = r.completePendingChunks(d, uncompletedRegion, completedRegionSizeBytes, oldChunks, firstBestChunks)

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
	return r.returnFirstChunk(d, oldChunks, firstBestChunks, lastBestChunk, currentChunk, matchLength)
}
