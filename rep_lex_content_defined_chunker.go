package cdc

import (
	"io"
	"slices"
)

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
	base := repLexContentDefinedChunker{
		minSizeBytes:  minSizeBytes,
		peekSizeBytes: 2*minSizeBytes + horizonSizeBytes,
	}
	if *substitutionBox == NoSubstitutionBox {
		return &unseededRepLexContentDefinedChunker{
			repLexContentDefinedChunker: base,
		}
	}
	return &seededRepLexContentDefinedChunker{
		repLexContentDefinedChunker: base,
		substitutionBox:             substitutionBox,
	}
}

// repLexContentDefinedChunker contains the parts of RepLexCDC that are
// shared by the seeded and unseeded implementations.
type repLexContentDefinedChunker struct {
	// TODO: Add support for synchronizing.
	nonSynchronizableContentDefinedChunker

	minSizeBytes  int
	peekSizeBytes int
}

func (c *repLexContentDefinedChunker) GetMaximumPeekSizeBytes() int {
	return c.peekSizeBytes
}

func (c *repLexContentDefinedChunker) newChunkReader(peeker Peeker) repLexChunkReader {
	return repLexChunkReader{
		minSizeBytes:               c.minSizeBytes,
		peekSizeBytes:              c.peekSizeBytes,
		peeker:                     errorStoppingPeeker{Peeker: peeker},
		completeChunks:             make([]int, 0, c.peekSizeBytes/c.minSizeBytes),
		completeChunkSettleOffsets: make([]int64, 0, c.peekSizeBytes/c.minSizeBytes),
		oldChunks:                  make([]repLexIncompleteChunks, 0, 64),
		firstBestChunks:            repLexIncompleteChunks{},
		currentChunk:               1,
	}
}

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

// repLexChunkReader contains the state and bookkeeping that is shared by
// the seeded and unseeded implementations of RepLexCDC. The algorithm
// for finding potential cutting points is provided by the types
// embedding it.
type repLexChunkReader struct {
	minSizeBytes  int
	peekSizeBytes int
	peeker        errorStoppingPeeker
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

// readWithoutScanning attempts to return the next chunk without
// searching for any new cutting points. If this is not possible, the
// horizon that needs to be scanned is returned instead.
func (r *repLexChunkReader) readWithoutScanning() (chunk []byte, settledChunks int, horizon []byte, err error) {
	// Discard data that was handed out by the previous call.
	discardedSizeBytes, err := r.peeker.Discard(r.previousChunkSizeBytes)
	r.previousChunkSizeBytes -= discardedSizeBytes
	if err != nil {
		return nil, 0, nil, err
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
			return nil, 0, nil, err
		}
		r.previousChunkSizeBytes = firstChunk
		r.completeChunks = completeChunks[:len(completeChunks)-1]
		settleOffset := r.completeChunkSettleOffsets[len(r.completeChunkSettleOffsets)-1]
		r.completeChunkSettleOffsets = r.completeChunkSettleOffsets[:len(r.completeChunkSettleOffsets)-1]
		return d, r.settleAt(firstChunk, settleOffset), nil, nil
	}

	// Gain access to the data corresponding to the next chunk(s).
	// If we're reaching the end of the input, either consume all
	// data or leave at least minSizeBytes behind. This ensures that
	// all chunks of the file are at least minSizeBytes in size,
	// assuming the file is as well.
	d, err := r.peeker.Peek(r.peekSizeBytes)
	if err != nil && err != io.EOF {
		return nil, 0, nil, err
	}
	if len(d) < 2*r.minSizeBytes {
		if len(d) == 0 {
			return nil, 0, nil, io.EOF
		}
		r.previousChunkSizeBytes = len(d)
		return d, r.settleAfter(len(d), r.peekSizeBytes), nil, nil
	}
	return nil, 0, d, nil
}

// completePendingChunks converts all potential cutting points that were
// obtained thus far to complete chunks. It returns the part of the
// uncompleted region that follows these chunks.
func (r *repLexChunkReader) completePendingChunks(d, uncompletedRegion []byte, completedRegionSizeBytes int, oldChunks []repLexIncompleteChunks, firstBestChunks repLexIncompleteChunks) []byte {
	minSizeBytes := r.minSizeBytes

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
	previousCompleteChunksCount := len(r.completeChunks)
	for i := len(oldChunks) - 1; firstBestChunks.last >= minSizeBytes; i-- {
		previousChunk := oldChunks[i]
		for {
			maxNextChunk := firstBestChunks.last - minSizeBytes
			if previousChunk.last > maxNextChunk {
				break
			}
			chunk := previousChunk.last + (maxNextChunk-previousChunk.last)/firstBestChunks.period*firstBestChunks.period
			r.completeChunks = append(r.completeChunks, firstBestChunks.last-chunk)
			firstBestChunks.last = chunk
		}
		firstBestChunks.period = previousChunk.period
	}
	r.completeChunks = append(r.completeChunks, minSizeBytes+firstBestChunks.last)
	slices.Reverse(r.completeChunks[previousCompleteChunksCount:])
	for len(r.completeChunkSettleOffsets) < len(r.completeChunks) {
		r.completeChunkSettleOffsets = append(r.completeChunkSettleOffsets, settleOffset)
	}
	return uncompletedRegion
}

// returnFirstChunk returns the first chunk after the full horizon has
// been scanned. The state of the scan is preserved, so that the next
// call to ReadNextChunk() is able to continue where it left off.
func (r *repLexChunkReader) returnFirstChunk(d []byte, oldChunks []repLexIncompleteChunks, firstBestChunks repLexIncompleteChunks, lastBestChunk, currentChunk, matchLength int) ([]byte, int, error) {
	minSizeBytes := r.minSizeBytes
	var firstChunk int
	var settleOffset int64
	if len(r.completeChunks) > 0 {
		slices.Reverse(r.completeChunks)
		firstChunk = r.completeChunks[len(r.completeChunks)-1]
		r.completeChunks = r.completeChunks[:len(r.completeChunks)-1]
		slices.Reverse(r.completeChunkSettleOffsets)
		settleOffset = r.completeChunkSettleOffsets[len(r.completeChunkSettleOffsets)-1]
		r.completeChunkSettleOffsets = r.completeChunkSettleOffsets[:len(r.completeChunkSettleOffsets)-1]
	} else {
		// Scanning the horizon did not yield any complete chunks,
		// either because we reached the end of the file or the
		// horizon size wasn't large enough.
		//
		// Ensure that we pick a cutting point respecting the
		// maximum chunk size that still allows us to pick the
		// most optimal cutting point in the horizon later on.
		//
		// Scanning the horizon doesn't just guarantee finding all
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
		settleOffset = r.getChunkOffset() + int64(r.peekSizeBytes)
		oldChunks = oldChunks[:0]
		firstBestChunks = repLexIncompleteChunks{}
		lastBestChunk = 0
		currentChunk = 1
		matchLength = 0
	}
	r.previousChunkSizeBytes = firstChunk
	r.oldChunks = oldChunks
	r.firstBestChunks = firstBestChunks
	r.lastBestChunk = lastBestChunk
	r.currentChunk = currentChunk
	r.matchLength = matchLength
	return d[:firstChunk], r.settleAt(firstChunk, settleOffset), nil
}
