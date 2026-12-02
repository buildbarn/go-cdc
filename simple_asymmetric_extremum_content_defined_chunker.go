package cdc

import (
	"io"
)

type simpleAsymmetricExtremumContentDefinedChunker struct {
	nonSynchronizableContentDefinedChunker

	minSizeBytes int
	maxSizeBytes int
}

// NewSimpleAsymmetricExtremumContentDefinedChunker returns a content
// defined chunker that provides the same behavior as the one returned
// by NewAsymmetricExtremumContentDefinedChunker. However, this
// implementation is simpler and less efficient. It is merely provided
// for testing purposes.
func NewSimpleAsymmetricExtremumContentDefinedChunker(minSizeBytes, maxSizeBytes int) ContentDefinedChunker {
	return &simpleAsymmetricExtremumContentDefinedChunker{
		minSizeBytes: minSizeBytes,
		maxSizeBytes: maxSizeBytes,
	}
}

func (c *simpleAsymmetricExtremumContentDefinedChunker) NewChunkReader(peeker Peeker) ChunkReader {
	return &simpleAsymmetricExtremumChunkReader{
		contentDefinedChunker: c,
		peeker:                errorStoppingPeeker{Peeker: peeker},
	}
}

func (c *simpleAsymmetricExtremumContentDefinedChunker) GetMaximumPeekSizeBytes() int {
	return c.maxSizeBytes
}

type simpleAsymmetricExtremumChunkReader struct {
	contentDefinedChunker *simpleAsymmetricExtremumContentDefinedChunker
	peeker                errorStoppingPeeker

	previousChunkSizeBytes int
}

func (r *simpleAsymmetricExtremumChunkReader) ReadNextChunk() ([]byte, int, error) {
	// Discard data that was handed out by the previous call.
	discardedSizeBytes, err := r.peeker.Discard(r.previousChunkSizeBytes)
	r.previousChunkSizeBytes -= discardedSizeBytes
	if err != nil {
		return nil, 0, err
	}

	// Gain access to the data corresponding to the next chunk(s).
	c := r.contentDefinedChunker
	d, err := r.peeker.Peek(c.maxSizeBytes)
	if err != nil && err != io.EOF {
		return nil, 0, err
	}
	if len(d) == 0 {
		return nil, 0, io.EOF
	}

	i := 1
	maxValue := d[i-1]
	maxPosition := i
	i++
	// Also consider placing a cut at the very end of the data. This
	// doesn't affect the chunk that is returned, but does allow us
	// to determine that it is settled.
	for i <= len(d) {
		if d[i-1] <= maxValue {
			if i == maxPosition+c.minSizeBytes {
				r.previousChunkSizeBytes = i
				return d[:i], 1, nil
			}
		} else {
			maxValue = d[i-1]
			maxPosition = i
		}
		i++
	}
	// No cutting point was found. The chunk only settles if it is
	// the maximum size, as opposed to being truncated by end-of-file.
	// Chunks ending at a cutting point only depend on the data
	// contained in them, meaning they always settle immediately.
	//
	// As the input can't grow after end-of-file is observed, a
	// truncated chunk is always the final chunk. There is thus no
	// need to keep track of whether subsequent chunks are settled.
	r.previousChunkSizeBytes = len(d)
	if len(d) < c.maxSizeBytes {
		return d, 0, nil
	}
	return d, 1, nil
}
