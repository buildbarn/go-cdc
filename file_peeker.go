package cdc

import (
	"bufio"
	"io"
	"sync"
	"sync/atomic"
)

// FilePeekerPool is a pool of buffers that are used by FilePeeker. It
// prevents repeated allocation of large buffers when chunking many
// files, potentially in parallel.
//
// The pool keeps track of the largest amount of data that any of its
// users attempted to peek, and ensures that buffers handed out later on
// are at least that large. This means that a single pool can be shared
// by all chunking algorithms and parameters.
type FilePeekerPool struct {
	bufferSizeBytes atomic.Int64
	buffers         sync.Pool
}

// NewFilePeekerPool creates a FilePeekerPool whose buffers initially
// have a given size. As FilePeekers read as much data as fits in their
// buffers, providing a size that is larger than what is returned by
// ContentDefinedChunker.GetMaximumPeekSizeBytes() causes additional data
// to be read ahead.
func NewFilePeekerPool(initialBufferSizeBytes int) *FilePeekerPool {
	var pp FilePeekerPool
	pp.bufferSizeBytes.Store(int64(max(initialBufferSizeBytes, 1)))
	return &pp
}

// increaseBufferSize ensures that all buffers that are handed out from
// now on have at least a given size. It returns the resulting size.
func (pp *FilePeekerPool) increaseBufferSize(minimumSizeBytes int) int {
	for {
		current := pp.bufferSizeBytes.Load()
		if current >= int64(minimumSizeBytes) {
			return int(current)
		}
		if pp.bufferSizeBytes.CompareAndSwap(current, int64(minimumSizeBytes)) {
			return minimumSizeBytes
		}
	}
}

// NewFilePeeker creates a FilePeeker that reads data from a file. It
// takes ownership of the file, meaning that callers must call Close() on
// the FilePeeker when done, instead of on the file. Data that is already
// stored in memory should be accessed through NewBytesPeeker() instead,
// as that doesn't require a buffer.
func (pp *FilePeekerPool) NewFilePeeker(file io.ReadCloser) *FilePeeker {
	buffer, ok := pp.buffers.Get().(*[]byte)
	if !ok {
		buffer = new([]byte)
	}
	if bufferSizeBytes := int(pp.bufferSizeBytes.Load()); len(*buffer) < bufferSizeBytes {
		// No buffer available, or one that was allocated before
		// the size was increased.
		*buffer = make([]byte, bufferSizeBytes)
	}
	return &FilePeeker{
		pool:   pp,
		buffer: buffer,
		file:   file,
	}
}

// FilePeeker is a Peeker that reads data from a file, using a buffer
// that is obtained from a FilePeekerPool. Unlike bufio.Reader, it
// permits peeking arbitrarily far ahead.
//
// Only the buffer is returned to the pool; not the FilePeeker itself.
// This ensures that using a FilePeeker after it has been closed does
// not interfere with the next user of the buffer.
type FilePeeker struct {
	pool   *FilePeekerPool
	buffer *[]byte
	file   io.ReadCloser

	// The region of the buffer containing data that has been read,
	// but not discarded.
	start, end int

	// Any error returned by the file. It is only returned to the
	// caller once all data preceding it has been consumed.
	err error
}

var (
	_ Peeker    = (*FilePeeker)(nil)
	_ io.Closer = (*FilePeeker)(nil)
)

// The number of successive times a file may return no data and no error,
// before giving up. This is identical to what bufio.Reader uses.
const maximumConsecutiveEmptyReads = 100

// fill free space at the end of the buffer by performing a single
// successful read. There must be at least one byte of free space.
func (p *FilePeeker) fill() {
	free := (*p.buffer)[p.end:]
	for i := 0; i < maximumConsecutiveEmptyReads; i++ {
		n, err := p.file.Read(free)
		if n < 0 || n > len(free) {
			panic("Reader returned an invalid count from Read()")
		}
		p.end += n
		p.err = err
		if n > 0 || err != nil {
			return
		}
	}
	p.err = io.ErrNoProgress
}

// Peek returns the next n bytes without discarding them. The data
// remains valid until the next call to any of the methods of
// FilePeeker. If fewer than n bytes are returned, the error of the
// underlying file is returned as well.
func (p *FilePeeker) Peek(n int) ([]byte, error) {
	if n < 0 {
		return nil, bufio.ErrNegativeCount
	}

	if p.end-p.start < n && p.err == nil {
		if buffer := *p.buffer; n > len(buffer) {
			// Buffer is too small. Replace it by a larger
			// one, and let future users of the pool obtain
			// larger buffers right away.
			newBuffer := make([]byte, p.pool.increaseBufferSize(n))
			p.end = copy(newBuffer, buffer[p.start:p.end])
			p.start = 0
			*p.buffer = newBuffer
		} else if n > len(buffer)-p.start {
			// Not enough space after the current position.
			// Move the remaining data to the start of the
			// buffer.
			p.end = copy(buffer, buffer[p.start:p.end])
			p.start = 0
		}
		for p.end-p.start < n && p.err == nil {
			p.fill()
		}
	}

	var err error
	if buffered := p.end - p.start; n > buffered {
		n = buffered
		err = p.err
	}
	end := p.start + n
	return (*p.buffer)[p.start:end:end], err
}

// Discard skips the next n bytes, returning the number of bytes
// discarded. If fewer than n bytes are discarded, the error of the
// underlying file is returned as well.
func (p *FilePeeker) Discard(n int) (int, error) {
	if n < 0 {
		return 0, bufio.ErrNegativeCount
	}

	remaining := n
	for {
		skip := min(remaining, p.end-p.start)
		p.start += skip
		remaining -= skip
		if remaining == 0 {
			return n, nil
		}
		if p.err != nil {
			return n - remaining, p.err
		}

		// Discarding more data than is buffered.
		p.start, p.end = 0, 0
		p.fill()
	}
}

// Close the underlying file, and release the buffer so that it may be
// reused by others. Any data returned by Peek() may no longer be
// accessed afterwards.
func (p *FilePeeker) Close() error {
	// Clear all fields, so that any subsequent use of the
	// FilePeeker panics. Closing the file needs to be done first, as
	// it prevents repeated calls from adding nil to the pool.
	err := p.file.Close()
	p.pool.buffers.Put(p.buffer)
	*p = FilePeeker{}
	return err
}
