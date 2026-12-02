package cdc

import (
	"bufio"
)

// Peeker is used by implementations of ContentDefinedChunker to access
// data that needs to be chunked.
type Peeker interface {
	Discard(n int) (int, error)
	Peek(n int) ([]byte, error)
}

var _ Peeker = (*bufio.Reader)(nil)

// errorStoppingPeeker is a decorator for Peeker that prevents any
// further data from being read from the underlying Peeker once an
// error, such as io.EOF, has been returned.
//
// This is used by implementations of ChunkReader to ensure that the
// input cannot grow after end-of-file has been observed. If this were
// permitted, chunks would be returned that start at offsets that only
// happened to be chunk boundaries because end-of-file occurred there.
// Such chunks could not be reported as being settled.
type errorStoppingPeeker struct {
	Peeker

	// The error returned by the underlying Peeker, and the data
	// that was still available at the time. Once set, calls to
	// Peek() are served from this slice.
	err  error
	data []byte
}

func (p *errorStoppingPeeker) Peek(n int) ([]byte, error) {
	if p.err != nil {
		if n < 0 || n > len(p.data) {
			return p.data[:len(p.data):len(p.data)], p.err
		}
		return p.data[:n:n], nil
	}
	data, err := p.Peeker.Peek(n)
	if err != nil {
		p.err = err
		p.data = data
	}
	return data, err
}

func (p *errorStoppingPeeker) Discard(n int) (int, error) {
	if p.err != nil {
		// Only discard data that was already available when
		// the error occurred, so that the underlying Peeker
		// does not read any more data. This keeps the slice
		// returned by the underlying Peeker valid.
		if n >= 0 && n <= len(p.data) {
			discarded, err := p.Peeker.Discard(n)
			p.data = p.data[discarded:]
			return discarded, err
		}
		discarded, _ := p.Peeker.Discard(len(p.data))
		p.data = p.data[discarded:]
		return discarded, p.err
	}
	discarded, err := p.Peeker.Discard(n)
	if err != nil {
		p.err = err
		p.data = nil
	}
	return discarded, err
}
