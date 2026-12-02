package cdc

import (
	"io"
)

type asymmetricExtremumContentDefinedChunker struct {
	nonSynchronizableContentDefinedChunker

	minSizeBytes int
	maxSizeBytes int
}

// NewAsymmetricExtremumContentDefinedChunker creates a content defined
// chunker that uses the Asymmetric Extremum algorithm as described in
// the paper "AE: An Asymmetric Extremum Content Defined Chunking
// Algorithm for Fast and Bandwidth-Efficient Data Deduplication".
func NewAsymmetricExtremumContentDefinedChunker(minSizeBytes, maxSizeBytes int) ContentDefinedChunker {
	return &asymmetricExtremumContentDefinedChunker{
		minSizeBytes: minSizeBytes,
		maxSizeBytes: maxSizeBytes,
	}
}

func (c *asymmetricExtremumContentDefinedChunker) NewChunkReader(peeker Peeker) ChunkReader {
	return &asymmetricExtremumChunkReader{
		contentDefinedChunker: c,
		peeker:                errorStoppingPeeker{Peeker: peeker},
	}
}

func (c *asymmetricExtremumContentDefinedChunker) GetMaximumPeekSizeBytes() int {
	return c.maxSizeBytes
}

type asymmetricExtremumChunkReader struct {
	contentDefinedChunker *asymmetricExtremumContentDefinedChunker
	peeker                errorStoppingPeeker

	previousChunkSizeBytes int
}

func (r *asymmetricExtremumChunkReader) ReadNextChunk() ([]byte, int, error) {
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

	// Process eight bytes per iteration.
	maxValue := d[0]
	maxPosition := c.minSizeBytes + 1
	i := 1
	for ; i+8 <= len(d); i += 8 {
		b := [8]byte(d[i : i+8])
		if v := b[0]; v > maxValue && maxPosition >= i+1 {
			maxValue = v
			maxPosition = i + 1 + c.minSizeBytes
		}
		if v := b[1]; v > maxValue && maxPosition >= i+2 {
			maxValue = v
			maxPosition = i + 2 + c.minSizeBytes
		}
		if v := b[2]; v > maxValue && maxPosition >= i+3 {
			maxValue = v
			maxPosition = i + 3 + c.minSizeBytes
		}
		if v := b[3]; v > maxValue && maxPosition >= i+4 {
			maxValue = v
			maxPosition = i + 4 + c.minSizeBytes
		}
		if v := b[4]; v > maxValue && maxPosition >= i+5 {
			maxValue = v
			maxPosition = i + 5 + c.minSizeBytes
		}
		if v := b[5]; v > maxValue && maxPosition >= i+6 {
			maxValue = v
			maxPosition = i + 6 + c.minSizeBytes
		}
		if v := b[6]; v > maxValue && maxPosition >= i+7 {
			maxValue = v
			maxPosition = i + 7 + c.minSizeBytes
		}
		if v := b[7]; v > maxValue && maxPosition >= i+8 {
			maxValue = v
			maxPosition = i + 8 + c.minSizeBytes
		}
		if i+8 >= maxPosition {
			r.previousChunkSizeBytes = maxPosition
			return d[:maxPosition], 1, nil
		}
	}

	// Process the trailing bytes.
	for i < len(d) {
		if d[i] <= maxValue {
			if i+1 == maxPosition {
				r.previousChunkSizeBytes = maxPosition
				return d[:maxPosition], 1, nil
			}
		} else {
			maxValue = d[i]
			maxPosition = i + 1 + c.minSizeBytes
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
