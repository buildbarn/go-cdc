package cdc_test

import (
	"bufio"
	"bytes"
	"io"
	"math/rand"
	"testing"

	"github.com/buildbarn/go-cdc"
	"github.com/stretchr/testify/require"
)

func TestMaxContentDefinedChunker(t *testing.T) {
	// Test that MaxContentDefinedChunker behaves the same way as
	// SimpleMaxContentDefinedChunker.
	seed := rand.Int63()
	r1 := rand.New(rand.NewSource(seed))
	r2 := rand.New(rand.NewSource(seed))

	chunker1 := cdc.NewSimpleMaxContentDefinedChunker(
		&cdc.FastContentDefinedChunkerGearTable,
		/* minSizeBytes = */ 2*1024,
		/* maxSizeBytes = */ 16*1024,
	)
	chunker2 := cdc.NewMaxContentDefinedChunker(
		&cdc.FastContentDefinedChunkerGearTable,
		/* minSizeBytes = */ 2*1024,
		/* maxSizeBytes = */ 16*1024,
	)

	for i := 0; i < 1000; i++ {
		chunkReader1 := chunker1.NewChunkReader(
			bufio.NewReaderSize(io.LimitReader(r1, 1024*1024), 64*1024),
		)
		chunkReader2 := chunker2.NewChunkReader(
			bufio.NewReaderSize(io.LimitReader(r2, 1024*1024), 64*1024),
		)

		for totalRead := 0; totalRead < 1024*1024; {
			chunk1, settledChunks1, err1 := chunkReader1.ReadNextChunk()
			require.NoError(t, err1)
			require.LessOrEqual(t, 2*1024, len(chunk1))
			require.GreaterOrEqual(t, 16*1024, len(chunk1))

			chunk2, settledChunks2, err2 := chunkReader2.ReadNextChunk()
			require.NoError(t, err2)
			require.Equal(t, chunk1, chunk2)
			require.Equal(t, settledChunks1, settledChunks2)
			totalRead += len(chunk1)
		}

		_, _, err1 := chunkReader1.ReadNextChunk()
		require.Equal(t, io.EOF, err1)
		_, _, err2 := chunkReader2.ReadNextChunk()
		require.Equal(t, io.EOF, err2)
	}
}

func FuzzMaxContentDefinedChunker(f *testing.F) {
	f.Fuzz(func(t *testing.T, gearSeed []byte, minSizeBytes, maxSizeBytes int, data []byte) {
		if minSizeBytes < 64 || maxSizeBytes < minSizeBytes {
			return
		}

		gearTable := cdc.NewSeededGearTable(gearSeed)
		chunker1 := cdc.NewSimpleMaxContentDefinedChunker(
			gearTable,
			minSizeBytes,
			maxSizeBytes,
		)
		chunker2 := cdc.NewMaxContentDefinedChunker(
			gearTable,
			minSizeBytes,
			maxSizeBytes,
		)

		chunkReader1 := chunker1.NewChunkReader(
			bufio.NewReader(bytes.NewBuffer(data)),
		)
		chunkReader2 := chunker2.NewChunkReader(
			bufio.NewReader(bytes.NewBuffer(data)),
		)

		for totalRead := 0; totalRead < len(data); {
			chunk1, settledChunks1, err1 := chunkReader1.ReadNextChunk()
			require.NoError(t, err1)
			require.LessOrEqual(t, min(minSizeBytes, len(data)), len(chunk1))
			require.GreaterOrEqual(t, max(maxSizeBytes, 2*minSizeBytes), len(chunk1))

			chunk2, settledChunks2, err2 := chunkReader2.ReadNextChunk()
			require.NoError(t, err2)
			require.Equal(t, chunk1, chunk2)
			require.Equal(t, settledChunks1, settledChunks2)
			totalRead += len(chunk1)
		}

		_, _, err1 := chunkReader1.ReadNextChunk()
		require.Equal(t, io.EOF, err1)
		_, _, err2 := chunkReader2.ReadNextChunk()
		require.Equal(t, io.EOF, err2)
	})
}
