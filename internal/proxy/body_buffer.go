package proxy

import (
	"bytes"
	"context"
	"io"
	"sync"
	"time"

	"github.com/cockroachdb/errors"
)

// bodyChunk is how much bodyBuffer asks for in one Read.
const bodyChunk = 32 << 10

// bodyBufferBudget bounds how long the proxy waits for a request body it
// buffers for a mirror copy or a retry. Past it the request goes on without
// what the buffer was for.
const bodyBufferBudget = 5 * time.Second

// bodyBuffer reads a request body in the background, at most limit+1 bytes,
// and stops after the Read in progress once told to.
type bodyBuffer struct {
	src   io.ReadCloser
	limit int64

	mu   sync.Mutex
	buf  []byte
	err  error
	stop bool

	done chan struct{}
}

func (b *bodyBuffer) run() {
	defer close(b.done)

	chunk := make([]byte, bodyChunk)

	for {
		b.mu.Lock()
		want := min(int64(bodyChunk), b.limit+1-int64(len(b.buf)))
		b.mu.Unlock()

		n, err := b.src.Read(chunk[:want])

		b.mu.Lock()
		b.buf = append(b.buf, chunk[:n]...)
		b.err = err
		finished := err != nil || int64(len(b.buf)) > b.limit || b.stop
		b.mu.Unlock()

		if finished {
			return
		}
	}
}

// bufferBodyWithin reads body into memory before ctx ends, at most limit
// bytes. It returns the whole body when it ends in time. A longer body
// returns errBodyTooLarge, and one still arriving when ctx ends returns
// ctx's error; both come with a reader that yields every byte of the body
// once, what was read first, so the request can go on without the buffer.
// When the request's own context ended, or reading failed, there is no such
// reader: the body is closed and the error returned. Ending a Read by Close
// holds on the tunnel transports only, as readBodyWithin says.
func bufferBodyWithin(ctx context.Context, body io.ReadCloser, limit int64) ([]byte, io.ReadCloser, error) {
	buffer := &bodyBuffer{src: body, limit: limit, done: make(chan struct{})}

	go buffer.run()

	select {
	case <-buffer.done:
	case <-ctx.Done():
		buffer.mu.Lock()
		buffer.stop = true
		buffer.mu.Unlock()

		select {
		case <-buffer.done:
		default:
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, &resumedBody{buffer: buffer}, errors.WithStack(ctx.Err())
			}

			_ = body.Close()

			<-buffer.done

			return nil, nil, errors.WithStack(ctx.Err())
		}
	}

	return buffer.finish(ctx.Err())
}

// finish reports what a background read that has returned leaves: ctxErr is
// the reason it was stopped, nil when it ran to the end of the body or past
// the limit.
func (b *bodyBuffer) finish(ctxErr error) ([]byte, io.ReadCloser, error) {
	switch {
	case b.err != nil && !errors.Is(b.err, io.EOF):
		return nil, nil, errors.Wrap(b.err, "read request body")
	case int64(len(b.buf)) > b.limit:
		return nil, &resumedBody{buffer: b}, errBodyTooLarge
	case b.err == nil && errors.Is(ctxErr, context.DeadlineExceeded):
		// Stopped at the budget before the body ended.
		return nil, &resumedBody{buffer: b}, errors.WithStack(ctxErr)
	case b.err == nil:
		_ = b.src.Close()

		return nil, nil, errors.WithStack(ctxErr)
	default:
		return b.buf, nil, nil
	}
}

// resumedBody yields what a bodyBuffer read, once its last Read has
// returned, and then the rest of the source.
type resumedBody struct {
	buffer *bodyBuffer
	read   *bytes.Reader
}

func (r *resumedBody) Read(payload []byte) (int, error) {
	if r.read == nil {
		<-r.buffer.done
		r.read = bytes.NewReader(r.buffer.buf)
	}

	if r.read.Len() > 0 {
		return r.read.Read(payload) //nolint:wrapcheck // a bytes.Reader returns no error with data left
	}

	if r.buffer.err != nil {
		return 0, r.buffer.err
	}

	return r.buffer.src.Read(payload) //nolint:wrapcheck // the source's errors pass through by identity
}

// Close closes the source, which also ends a Read the buffer may still be
// waiting on.
func (r *resumedBody) Close() error {
	return r.buffer.src.Close() //nolint:wrapcheck // the source's Close error passes through
}
