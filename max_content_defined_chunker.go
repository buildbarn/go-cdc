package cdc

import (
	"io"
)

type maxContentDefinedChunker struct {
	nonSynchronizableContentDefinedChunker

	gearTable     *GearTable
	minSizeBytes  int
	peekSizeBytes int
}

// NewMaxContentDefinedChunker returns a content defined chunker that
// uses an algorithm that is inspired by FastCDC. Instead of placing
// cutting points at the first position at which a rolling hash has a
// given number of zero bits, it uses the position at which the rolling
// hash is maximized.
//
// This approach requires the algorithm to compute the rolling hash up
// to maxSizeBytes-minSizeBytes past the eventually chosen cutting
// point. To prevent this from being wasteful, this implementation
// stores cutting points on a stack that is preserved across calls.
//
// Throughput of this implementation is supposed to be nearly identical
// to plain FastCDC. Due to the sizes of chunks being uniformly
// distributed as opposed to normal-like, the spread in chunk size is
// smaller. Furthermore, it is expected that this distribution also
// causes the sequence of chunks to converge more quickly after parts
// that differ between files have finished processing.
func NewMaxContentDefinedChunker(gearTable *GearTable, minSizeBytes, maxSizeBytes int) ContentDefinedChunker {
	return &maxContentDefinedChunker{
		gearTable:     gearTable,
		minSizeBytes:  minSizeBytes,
		peekSizeBytes: minSizeBytes + maxSizeBytes,
	}
}

func (c *maxContentDefinedChunker) NewChunkReader(peeker Peeker) ChunkReader {
	return &maxChunkReader{
		contentDefinedChunker: c,
		peeker:                errorStoppingPeeker{Peeker: peeker},
		chunks:                make([]chunk, 1, c.peekSizeBytes/c.minSizeBytes+1),
	}
}

func (c *maxContentDefinedChunker) GetMaximumPeekSizeBytes() int {
	return c.peekSizeBytes
}

type chunk struct {
	hash uint64
	end  int
}

type maxChunkReader struct {
	contentDefinedChunker *maxContentDefinedChunker
	peeker                errorStoppingPeeker
	settlementTracker

	chunks []chunk
}

func (r *maxChunkReader) ReadNextChunk() ([]byte, int, error) {
	// Discard data that was handed out by the previous call.
	discardedSizeBytes, err := r.peeker.Discard(r.chunks[0].end)
	for i := range r.chunks {
		r.chunks[i].end -= discardedSizeBytes
	}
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
		r.chunks = append(r.chunks[:0], chunk{end: len(d)})
		return d, r.settleAfter(len(d), c.peekSizeBytes), nil
	}
	d = d[:len(d)-c.minSizeBytes]

	// Extract the two final chunks from the stack. The last chunk
	// denotes where the previous call stopped hashing the input.
	// The second from last chunk is used to derive the size of the
	// last chunk and to determine whether a new potential cutting
	// point is found.
	gear := &c.gearTable.values
	var previousChunk, currentChunk chunk
	var oldChunks []chunk
	if len(r.chunks) > 2 {
		previousChunk, currentChunk = r.chunks[len(r.chunks)-2], r.chunks[len(r.chunks)-1]
		oldChunks = append(r.chunks[:0], r.chunks[1:len(r.chunks)-2]...)
	} else {
		// This is the very first chunk, or the previous chunk
		// was larger than maxSizeBytes-minSizeBytes. We know
		// that the first minSizeBytes positions can't contain a
		// cut. Skip them.
		for _, b := range d[c.minSizeBytes-gearHashWindowSizeBytes : c.minSizeBytes] {
			previousChunk.hash = (previousChunk.hash << 1) + gear[b]
		}
		previousChunk.end = c.minSizeBytes
		currentChunk = previousChunk
		oldChunks = r.chunks[:0]
	}

	for {
		// Start hashing data where the previous call left off. Stop
		// hashing when the current chunk becomes minSizeBytes in
		// size, as this requires us to insert a new chunk.
		hashRegion := d[currentChunk.end:]
		if m := c.minSizeBytes - (currentChunk.end - previousChunk.end); len(hashRegion) > m {
			hashRegion = hashRegion[:m]
		}
		if len(hashRegion) == 0 {
			if currentChunk.end-previousChunk.end == c.minSizeBytes {
				oldChunks = append(oldChunks, previousChunk)
				previousChunk = currentChunk
				continue
			}

			// Processed maxSizeBytes. Return the first chunk.
			// It depends on all data in the peek window,
			// meaning it settles once that has been returned.
			r.chunks = append(oldChunks, previousChunk, currentChunk)
			return d[:r.chunks[0].end], r.settleAfter(r.chunks[0].end, c.peekSizeBytes), nil
		}

		// Process eight bytes per iteration. Storing a new
		// cutting point is done by leaving the loop and
		// reentering it, so that the compiler places it out of
		// line. RepMaxCDC does the same.
		currentHash := currentChunk.hash
		bestHash := previousChunk.hash
		i := 0
	HashRegion:
		for ; i+8 <= len(hashRegion); i += 8 {
			b := [8]byte(hashRegion[i : i+8])
			s := gear[b[0]]
			h := (currentHash << 1) + s
			if bestHash < h {
				i += 1
				goto FoundBetter
			}
			s = (s << 1) + gear[b[1]]
			h = (currentHash << 2) + s
			if bestHash < h {
				i += 2
				goto FoundBetter
			}
			s = (s << 1) + gear[b[2]]
			h = (currentHash << 3) + s
			if bestHash < h {
				i += 3
				goto FoundBetter
			}
			s = (s << 1) + gear[b[3]]
			h = (currentHash << 4) + s
			if bestHash < h {
				i += 4
				goto FoundBetter
			}
			s = (s << 1) + gear[b[4]]
			h = (currentHash << 5) + s
			if bestHash < h {
				i += 5
				goto FoundBetter
			}
			s = (s << 1) + gear[b[5]]
			h = (currentHash << 6) + s
			if bestHash < h {
				i += 6
				goto FoundBetter
			}
			s = (s << 1) + gear[b[6]]
			h = (currentHash << 7) + s
			if bestHash < h {
				i += 7
				goto FoundBetter
			}
			s = (s << 1) + gear[b[7]]
			h = (currentHash << 8) + s
			if bestHash < h {
				i += 8
				goto FoundBetter
			}
			currentHash = h
			continue

		FoundBetter:
			// A cutting point has been found that is more
			// favorable than the previous one. Collapse
			// the current chunk into previous ones.
			currentHash = h
			bestHash = h
			for len(oldChunks) > 0 && bestHash > oldChunks[len(oldChunks)-1].hash {
				oldChunks = oldChunks[:len(oldChunks)-1]
			}
			previousChunk = chunk{
				hash: bestHash,
				end:  currentChunk.end + i,
			}
			goto HashRegion
		}
		for ; i < len(hashRegion); i++ {
			currentHash = (currentHash << 1) + gear[hashRegion[i]]
			if bestHash < currentHash {
				bestHash = currentHash
				for len(oldChunks) > 0 && bestHash > oldChunks[len(oldChunks)-1].hash {
					oldChunks = oldChunks[:len(oldChunks)-1]
				}
				previousChunk = chunk{
					hash: bestHash,
					end:  currentChunk.end + i + 1,
				}
			}
		}
		currentChunk.hash = currentHash
		currentChunk.end += len(hashRegion)
	}
}
