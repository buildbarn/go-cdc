package cdc

import (
	"encoding/binary"
	"io"
	"math/bits"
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

	maxValue := d[0]
	maxPosition := c.minSizeBytes + 1
	i := 1
	for {
		// Scan up to the current cutting point for a byte having
		// a higher value. There is no need to scan if the highest
		// possible value has already been observed.
		region := d[:min(len(d), maxPosition)]
		if maxValue == 0xff {
			i = len(region)
		}

		// Compare eight bytes at once by treating them as lanes
		// of a 64-bit integer. A byte is higher than maxValue if
		// adding it to the inverse of maxValue overflows. Compute
		// the average of the two instead of the sum, so that the
		// overflow ends up in the top bit of the same lane,
		// without affecting the next one.
		//
		// This is similar to the filter used by RepLexCDC for
		// skipping data. However, that one may also let through
		// bytes that are one too low. The comparison needs to be
		// exact in this case, as it is used to obtain the
		// position of the byte.
		//
		// As the input is loaded in little endian order, the
		// lowest lane that is set corresponds to the first byte
		// having a higher value.
		const topBits = 0x8080808080808080
		invertedMaxValues := uint64(^maxValue) * 0x0101010101010101
		for ; i+8 <= len(region); i += 8 {
			v := binary.LittleEndian.Uint64(region[i:])
			averages := v&invertedMaxValues + (v^invertedMaxValues)>>1&^topBits
			if better := averages & topBits; better != 0 {
				i += bits.TrailingZeros64(better) / 8
				goto FoundBetter
			}
		}
		for ; i < len(region); i++ {
			if region[i] > maxValue {
				goto FoundBetter
			}
		}
		if maxPosition <= len(d) {
			r.previousChunkSizeBytes = maxPosition
			return d[:maxPosition], 1, nil
		}
		break

	FoundBetter:
		maxValue = d[i]
		i++
		maxPosition = i + c.minSizeBytes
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
