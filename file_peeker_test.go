package cdc_test

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"math/rand"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/buildbarn/go-cdc"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
)

// emptyReader is an io.Reader that never makes any progress.
type emptyReader struct{}

func (emptyReader) Read(p []byte) (int, error) {
	return 0, nil
}

// readSizeRecorder is an io.Reader that keeps track of the amount of
// data that was requested through each call to Read().
type readSizeRecorder struct {
	io.Reader
	readSizesBytes []int
}

func (r *readSizeRecorder) Read(p []byte) (int, error) {
	r.readSizesBytes = append(r.readSizesBytes, len(p))
	return r.Reader.Read(p)
}

// closeRecorder is an io.ReadCloser that keeps track of the number of
// times it is closed.
type closeRecorder struct {
	io.Reader
	err        error
	closeCount int
}

func (r *closeRecorder) Close() error {
	r.closeCount++
	return r.err
}

func TestFilePeekerPool(t *testing.T) {
	// Ways in which readers may return their data. All of these
	// should yield the same results.
	readerWrappers := map[string]func(io.Reader) io.Reader{
		"Plain":      func(r io.Reader) io.Reader { return r },
		"OneByte":    iotest.OneByteReader,
		"Half":       iotest.HalfReader,
		"DataErr":    iotest.DataErrReader,
		"ErrReader":  func(r io.Reader) io.Reader { return io.MultiReader(r, iotest.ErrReader(errors.New("disk on fire"))) },
		"DataErrOne": func(r io.Reader) io.Reader { return iotest.DataErrReader(iotest.OneByteReader(r)) },
	}

	for name, wrapReader := range readerWrappers {
		t.Run("MatchesBufioReader/"+name, func(t *testing.T) {
			// Apply random sequences of operations to both a
			// FilePeeker and a bufio.Reader whose buffer
			// is large enough to hold all data. Both should
			// behave identically. Use pools with small
			// buffers, so that they need to grow.
			r := rand.New(rand.NewSource(rand.Int63()))
			for i := 0; i < 20; i++ {
				pool := cdc.NewFilePeekerPool(r.Intn(1000))
				for j := 0; j < 10; j++ {
					data := make([]byte, r.Intn(30000))
					r.Read(data)
					p1 := pool.NewFilePeeker(io.NopCloser(wrapReader(bytes.NewReader(data))))
					p2 := bufio.NewReaderSize(wrapReader(bytes.NewReader(data)), 40000)
					for k := 0; k < 30; k++ {
						n := r.Intn(1 << r.Intn(16))
						if r.Intn(2) == 0 {
							d1, err1 := p1.Peek(n)
							d2, err2 := p2.Peek(n)
							require.True(t, bytes.Equal(d2, d1))
							require.Equal(t, err2, err1)
						} else {
							n1, err1 := p1.Discard(n)
							n2, err2 := p2.Discard(n)
							require.Equal(t, n2, n1)
							require.Equal(t, err2, err1)
						}
					}
					require.NoError(t, p1.Close())
				}
			}
		})
	}

	t.Run("BufferSize", func(t *testing.T) {
		// Observe the size of buffers through calls to Read().
		// Initially reads should be as large as the size that
		// was provided when creating the pool.
		pool := cdc.NewFilePeekerPool(16)
		data := make([]byte, 1000)
		r1 := readSizeRecorder{Reader: bytes.NewReader(data)}
		p1 := pool.NewFilePeeker(io.NopCloser(&r1))
		r2 := readSizeRecorder{Reader: bytes.NewReader(data)}
		p2 := pool.NewFilePeeker(io.NopCloser(&r2))
		for _, p := range []cdc.Peeker{p1, p2} {
			_, err := p.Peek(1)
			require.NoError(t, err)
		}
		require.Equal(t, []int{16}, r1.readSizesBytes)
		require.Equal(t, []int{16}, r2.readSizesBytes)

		// Peeking more data than fits in the buffer should
		// cause it to be replaced by a larger one. Only the
		// data that hasn't been discarded should be retained.
		_, err := p1.Discard(6)
		require.NoError(t, err)
		_, err = p1.Peek(100)
		require.NoError(t, err)
		require.Equal(t, []int{16, 90}, r1.readSizesBytes)

		// Subsequently created peekers should use the larger
		// size, even if smaller buffers are returned to the
		// pool.
		require.NoError(t, p2.Close())
		for i := 0; i < 10; i++ {
			r3 := readSizeRecorder{Reader: bytes.NewReader(data)}
			p3 := pool.NewFilePeeker(io.NopCloser(&r3))
			_, err := p3.Peek(1)
			require.NoError(t, err)
			require.Equal(t, []int{100}, r3.readSizesBytes)
			require.NoError(t, p3.Close())
		}
		require.NoError(t, p1.Close())
	})

	t.Run("NegativeCount", func(t *testing.T) {
		p := cdc.NewFilePeekerPool(16).NewFilePeeker(io.NopCloser(strings.NewReader("Hello")))
		defer p.Close()
		_, err := p.Peek(-1)
		require.Equal(t, bufio.ErrNegativeCount, err)
		_, err = p.Discard(-1)
		require.Equal(t, bufio.ErrNegativeCount, err)
	})

	t.Run("NoProgress", func(t *testing.T) {
		p := cdc.NewFilePeekerPool(16).NewFilePeeker(io.NopCloser(emptyReader{}))
		defer p.Close()
		_, err := p.Peek(1)
		require.Equal(t, io.ErrNoProgress, err)
		_, err = p.Discard(1)
		require.Equal(t, io.ErrNoProgress, err)
	})

	t.Run("NoAppendingIntoBuffer", func(t *testing.T) {
		// Appending to slices returned by Peek() should not
		// overwrite data that has not been peeked at.
		p := cdc.NewFilePeekerPool(16).NewFilePeeker(io.NopCloser(strings.NewReader("Hello world")))
		defer p.Close()
		d, err := p.Peek(5)
		require.NoError(t, err)
		_ = append(d, 'X')
		d, err = p.Peek(11)
		require.NoError(t, err)
		require.Equal(t, "Hello world", string(d))
	})

	t.Run("Close", func(t *testing.T) {
		// Closing the peeker should close the file exactly
		// once, and propagate any error. Using the peeker
		// afterwards should panic, as opposed to interfering
		// with the next user of the buffer.
		errClose := errors.New("disk on fire")
		file := closeRecorder{Reader: strings.NewReader("Hello"), err: errClose}
		p := cdc.NewFilePeekerPool(16).NewFilePeeker(&file)
		_, err := p.Peek(2)
		require.NoError(t, err)
		require.Equal(t, 0, file.closeCount)
		require.Equal(t, errClose, p.Close())
		require.Equal(t, 1, file.closeCount)

		require.Panics(t, func() { p.Peek(1) })
		require.Panics(t, func() { p.Discard(1) })
		require.Panics(t, func() { p.Close() })
		require.Equal(t, 1, file.closeCount)
	})

	t.Run("Chunking", func(t *testing.T) {
		// Chunking files in parallel should not cause buffers to
		// be shared. It should yield the same chunks as chunking
		// them from memory.
		chunker := cdc.NewRepMaxContentDefinedChunker(
			&cdc.FastContentDefinedChunkerGearTable,
			/* minSizeBytes = */ 2*1024,
			/* horizonSizeBytes = */ 16*1024,
		)
		pool := cdc.NewFilePeekerPool(1)
		var group errgroup.Group
		for i := 0; i < 8; i++ {
			seed := rand.Int63()
			group.Go(func() error {
				r := rand.New(rand.NewSource(seed))
				for j := 0; j < 25; j++ {
					data := make([]byte, r.Intn(256*1024))
					r.Read(data)
					p := pool.NewFilePeeker(io.NopCloser(iotest.HalfReader(bytes.NewReader(data))))
					chunkReader1 := chunker.NewChunkReader(p)
					chunkReader2 := chunker.NewChunkReader(cdc.NewBytesPeeker(data))
					for {
						chunk1, settled1, err1 := chunkReader1.ReadNextChunk()
						chunk2, settled2, err2 := chunkReader2.ReadNextChunk()
						if !bytes.Equal(chunk1, chunk2) || settled1 != settled2 || err1 != err2 {
							return errors.New("chunks do not match")
						}
						if err1 == io.EOF {
							break
						}
						if err1 != nil {
							return err1
						}
					}
					if err := p.Close(); err != nil {
						return err
					}
				}
				return nil
			})
		}
		require.NoError(t, group.Wait())
	})
}
