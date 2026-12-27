package cdc_test

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"testing"

	"github.com/buildbarn/go-cdc"
	"github.com/stretchr/testify/require"
)

func TestSimpleRapidAsymmetricMaximumContentDefinedChunker(t *testing.T) {
	for _, testCase := range []struct {
		minSizeBytes int
		maxSizeBytes int
		data         string
		cuts         []int
	}{
		{
			// Bytes equal to the maximum also cause a cut.
			minSizeBytes: 2,
			maxSizeBytes: 134,
			data:         "0001",
			cuts:         []int{3, 1},
		},
		{
			// Lower bytes following the window are skipped.
			// The final chunk has no cutting point.
			minSizeBytes: 3,
			maxSizeBytes: 100,
			data:         "1210120312",
			cuts:         []int{6, 4},
		},
		{
			// The first chunk is limited by the maximum size.
			minSizeBytes: 2,
			maxSizeBytes: 5,
			data:         "9812345678",
			cuts:         []int{5, 3, 2},
		},
	} {
		t.Run(fmt.Sprintf("%d/%d/%s", testCase.minSizeBytes, testCase.maxSizeBytes, testCase.data), func(t *testing.T) {
			chunker := cdc.NewSimpleRapidAsymmetricMaximumContentDefinedChunker(
				testCase.minSizeBytes,
				testCase.maxSizeBytes,
			)
			chunkReader := chunker.NewChunkReader(
				bufio.NewReader(bytes.NewBufferString(testCase.data)),
			)

			for _, cut := range testCase.cuts {
				chunk, _, err := chunkReader.ReadNextChunk()
				require.NoError(t, err)
				require.Len(t, chunk, cut)
			}

			_, _, err := chunkReader.ReadNextChunk()
			require.Equal(t, io.EOF, err)
		})
	}
}
