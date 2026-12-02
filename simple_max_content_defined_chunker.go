package cdc

import (
	"io"
)

type simpleMaxContentDefinedChunker struct {
	nonSynchronizableContentDefinedChunker

	gearTable     *GearTable
	minSizeBytes  int
	peekSizeBytes int
}

// NewSimpleMaxContentDefinedChunker returns a content defined chunker
// that provides the same behavior as the one returned by
// NewMaxContentDefinedChunker. However, this implementation is simpler
// and less efficient. It is merely provided for testing purposes.
func NewSimpleMaxContentDefinedChunker(gearTable *GearTable, minSizeBytes, maxSizeBytes int) ContentDefinedChunker {
	return &simpleMaxContentDefinedChunker{
		gearTable:     gearTable,
		minSizeBytes:  minSizeBytes,
		peekSizeBytes: minSizeBytes + maxSizeBytes,
	}
}

func (c *simpleMaxContentDefinedChunker) NewChunkReader(peeker Peeker) ChunkReader {
	return &simpleMaxChunkReader{
		contentDefinedChunker: c,
		peeker:                errorStoppingPeeker{Peeker: peeker},
	}
}

func (c *simpleMaxContentDefinedChunker) GetMaximumPeekSizeBytes() int {
	return c.peekSizeBytes
}

type simpleMaxChunkReader struct {
	contentDefinedChunker *simpleMaxContentDefinedChunker
	peeker                errorStoppingPeeker
	settlementTracker

	previousChunkSizeBytes int
}

func (r *simpleMaxChunkReader) ReadNextChunk() ([]byte, int, error) {
	// Discard data that was handed out by the previous call.
	discardedSizeBytes, err := r.peeker.Discard(r.previousChunkSizeBytes)
	r.previousChunkSizeBytes -= discardedSizeBytes
	if err != nil {
		return nil, 0, err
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
	if len(d) < 2*c.minSizeBytes {
		if len(d) == 0 {
			return nil, 0, io.EOF
		}
		r.previousChunkSizeBytes = len(d)
		return d, r.settleAfter(len(d), c.peekSizeBytes), nil
	}
	d = d[:len(d)-c.minSizeBytes]

	// Compute the rolling hash leading up to the first position at
	// which we may place a cut.
	gear := &c.gearTable.values
	var hash uint64
	for _, b := range d[c.minSizeBytes-gearHashWindowSizeBytes : c.minSizeBytes] {
		hash = (hash << 1) + gear[b]
	}

	// Scan the entire input to see if there's a more suitable
	// position at which we should cut.
	bestHash := hash
	bestCutOffsetBytes := 0
	for i, b := range d[c.minSizeBytes:] {
		hash = (hash << 1) + gear[b]
		if bestHash < hash {
			bestHash = hash
			bestCutOffsetBytes = i + 1
		}
	}

	// The chunk depends on all data in the peek window, meaning it
	// settles once that has been returned.
	bestChunkSizeBytes := c.minSizeBytes + bestCutOffsetBytes
	r.previousChunkSizeBytes = bestChunkSizeBytes
	return d[:bestChunkSizeBytes], r.settleAfter(bestChunkSizeBytes, c.peekSizeBytes), nil
}
