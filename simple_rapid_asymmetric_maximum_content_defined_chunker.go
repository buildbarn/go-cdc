package cdc

import (
	"io"
)

type simpleRapidAsymmetricMaximumContentDefinedChunker struct {
	nonSynchronizableContentDefinedChunker

	minSizeBytes int
	maxSizeBytes int
}

// NewSimpleRapidAsymmetricMaximumContentDefinedChunker creates a
// content defined chunker that uses the Rapid Asymmetric Maximum (RAM)
// algorithm as described in the paper "A new content-defined chunking
// algorithm for data deduplication in cloud storage".
//
// This algorithm computes the maximum byte value in a fixed size window
// at the start of the chunk. It then places a cut right after the first
// byte following the window whose value is at least as high.
//
// minSizeBytes corresponds to the size of the window. As the byte
// following the window is part of the chunk, chunks ending at a cutting
// point are at least minSizeBytes+1 bytes in size.
//
// This implementation is written for simplicity, not efficiency.
func NewSimpleRapidAsymmetricMaximumContentDefinedChunker(minSizeBytes, maxSizeBytes int) ContentDefinedChunker {
	return &simpleRapidAsymmetricMaximumContentDefinedChunker{
		minSizeBytes: minSizeBytes,
		maxSizeBytes: maxSizeBytes,
	}
}

func (c *simpleRapidAsymmetricMaximumContentDefinedChunker) NewChunkReader(peeker Peeker) ChunkReader {
	return &simpleRapidAsymmetricMaximumChunkReader{
		contentDefinedChunker: c,
		peeker:                errorStoppingPeeker{Peeker: peeker},
	}
}

func (c *simpleRapidAsymmetricMaximumContentDefinedChunker) GetMaximumPeekSizeBytes() int {
	return c.maxSizeBytes
}

type simpleRapidAsymmetricMaximumChunkReader struct {
	contentDefinedChunker *simpleRapidAsymmetricMaximumContentDefinedChunker
	peeker                errorStoppingPeeker

	previousChunkSizeBytes int
}

func (r *simpleRapidAsymmetricMaximumChunkReader) ReadNextChunk() ([]byte, int, error) {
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

	var maxValue byte
	for i, b := range d {
		if i < c.minSizeBytes {
			// Still inside the window.
			maxValue = max(maxValue, b)
		} else if b >= maxValue {
			// Chunks ending at a cutting point only depend
			// on the data contained in them, meaning they
			// always settle immediately.
			r.previousChunkSizeBytes = i + 1
			return d[:i+1], 1, nil
		}
	}

	// No cutting point was found. The chunk only settles if it is
	// the maximum size, as opposed to being truncated by end-of-file.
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
