package proxy

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptedBody hands out its chunks in order, keeping what a short Read
// leaves of one. The Read numbered in gates waits for its gate first; a
// closed body ends that wait with an error.
type scriptedBody struct {
	mu         sync.Mutex
	chunks     []string
	gates      map[int]<-chan struct{}
	closed     chan struct{}
	closes     atomic.Int32
	reads      atomic.Int32
	readsEnded atomic.Int32
	failWith   error
}

func newScriptedBody(chunks ...string) *scriptedBody {
	return &scriptedBody{chunks: chunks, gates: map[int]<-chan struct{}{}, closed: make(chan struct{})}
}

var (
	errScriptedClosed = errors.New("closed")
	errBodyReset      = errors.New("connection reset")
)

func (b *scriptedBody) Read(payload []byte) (int, error) {
	idx := int(b.reads.Add(1)) - 1
	defer b.readsEnded.Add(1)

	if gate, ok := b.gates[idx]; ok {
		select {
		case <-gate:
		case <-b.closed:
			return 0, errScriptedClosed
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.chunks) == 0 {
		if b.failWith != nil {
			return 0, b.failWith
		}

		return 0, io.EOF
	}

	n := copy(payload, b.chunks[0])

	if b.chunks[0] = b.chunks[0][n:]; b.chunks[0] == "" {
		b.chunks = b.chunks[1:]
	}

	return n, nil
}

func (b *scriptedBody) Close() error {
	if b.closes.Add(1) == 1 {
		close(b.closed)
	}

	return nil
}

func drain(t *testing.T, rest io.ReadCloser) string {
	t.Helper()

	got, err := io.ReadAll(rest)
	require.NoError(t, err)

	return string(got)
}

func TestBufferBodyWithin_WholeBody(t *testing.T) {
	t.Parallel()

	body := newScriptedBody("ab", "cd")
	buf, rest, err := bufferBodyWithin(t.Context(), body, 8)

	require.NoError(t, err)
	assert.Nil(t, rest)
	assert.Equal(t, "abcd", string(buf))
	assert.Equal(t, body.reads.Load(), body.readsEnded.Load())
}

// TestBufferBodyWithin_PastTheLimitHandsOnEveryByte pins that a body larger
// than the limit is handed on whole: what was read, then the rest.
func TestBufferBodyWithin_PastTheLimitHandsOnEveryByte(t *testing.T) {
	t.Parallel()

	body := newScriptedBody("abc", "def", "ghi")
	_, rest, err := bufferBodyWithin(t.Context(), body, 4)

	require.ErrorIs(t, err, errBodyTooLarge)
	require.NotNil(t, rest)
	assert.Equal(t, "abcdefghi", drain(t, rest))
}

// TestBufferBodyWithin_BudgetMidReadHandsOnEveryByte pins the hand-off when
// the budget ends while a Read is still waiting: the bytes that Read returns
// later come next, once, and then the rest of the body.
func TestBufferBodyWithin_BudgetMidReadHandsOnEveryByte(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	body := newScriptedBody("ab", "cd", "ef")
	body.gates[1] = release

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, rest, err := bufferBodyWithin(ctx, body, 1024)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotNil(t, rest)

	close(release)

	// Buffering stops after the Read that was waiting: nothing more is read
	// until the request reads on.
	assert.Eventually(t, func() bool { return body.readsEnded.Load() == 2 }, time.Second, 5*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, int32(2), body.reads.Load())

	assert.Equal(t, "abcdef", drain(t, rest))
	assert.Equal(t, body.reads.Load(), body.readsEnded.Load())
	assert.Zero(t, body.closes.Load())
}

// TestBufferBodyWithin_DataAtTheDeadline covers a Read that returns data just
// as the budget ends: those bytes are neither lost nor repeated.
func TestBufferBodyWithin_DataAtTheDeadline(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	body := newScriptedBody("ab", "cd")
	body.gates[1] = ctx.Done()

	buf, rest, err := bufferBodyWithin(ctx, body, 1024)

	if rest == nil {
		require.NoError(t, err)
		assert.Equal(t, "abcd", string(buf))

		return
	}

	assert.Equal(t, "abcd", drain(t, rest))
}

// TestBufferBodyWithin_CloseInterruptsTheWaitingRead pins that closing the
// handed-on body closes the source, returns at once, and lets the read that
// was waiting end.
func TestBufferBodyWithin_CloseInterruptsTheWaitingRead(t *testing.T) {
	t.Parallel()

	never := make(chan struct{})
	body := newScriptedBody("ab", "cd")
	body.gates[1] = never

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, rest, err := bufferBodyWithin(ctx, body, 1024)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	closed := make(chan error, 1)

	go func() { closed <- rest.Close() }()

	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Close did not return")
	}

	assert.Equal(t, int32(1), body.closes.Load())
	assert.Eventually(t, func() bool { return body.reads.Load() == body.readsEnded.Load() }, time.Second, 5*time.Millisecond)
}

func TestBufferBodyWithin_ReadError(t *testing.T) {
	t.Parallel()

	body := newScriptedBody("ab")
	body.failWith = errBodyReset

	_, rest, err := bufferBodyWithin(t.Context(), body, 1024)

	require.Error(t, err)
	require.NotErrorIs(t, err, errBodyTooLarge)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	assert.Nil(t, rest)
}

// TestBufferBodyWithin_ClientGoneEndsTheRead pins that a request whose client
// went away stops reading at once: the body is closed and the read joined.
func TestBufferBodyWithin_ClientGoneEndsTheRead(t *testing.T) {
	t.Parallel()

	never := make(chan struct{})
	body := newScriptedBody("ab", "cd")
	body.gates[1] = never

	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, cancel)

	_, rest, err := bufferBodyWithin(ctx, body, 1024)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, rest)
	assert.Equal(t, int32(1), body.closes.Load())
	assert.Equal(t, body.reads.Load(), body.readsEnded.Load())
}

var errReadAfterEnd = errors.New("read after the body ended")

// endingBody returns its data and io.EOF from one Read, once gate yields, and
// refuses any Read after that, which io.Reader leaves undefined.
type endingBody struct {
	gate  <-chan struct{}
	ended atomic.Bool
}

func (b *endingBody) Read(payload []byte) (int, error) {
	if b.ended.Load() {
		return 0, errReadAfterEnd
	}

	<-b.gate
	b.ended.Store(true)

	return copy(payload, "last"), io.EOF
}

func (*endingBody) Close() error { return nil }

// TestBufferBodyWithin_EndAfterTheBudgetIsFinal pins that a body which ends in
// the Read the budget interrupted is not read again.
func TestBufferBodyWithin_EndAfterTheBudgetIsFinal(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	body := &endingBody{gate: release}

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, rest, err := bufferBodyWithin(ctx, body, 1024)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	close(release)

	assert.Equal(t, "last", drain(t, rest))
}

// TestBodyBufferFinish pins what a background read that has returned leaves,
// whatever stopped it, including a client that went away just as a Read
// returned data: it gets no reader for the rest of its body.
func TestBodyBufferFinish(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		buf      string
		readErr  error
		ctxErr   error
		wantBody string
		wantRest bool
		wantErr  error
		closes   int32
	}{
		{name: "ended", buf: "ab", readErr: io.EOF, wantBody: "ab"},
		{name: "past the limit", buf: "abcde", wantRest: true, wantErr: errBodyTooLarge},
		{name: "stopped at the budget", buf: "ab", ctxErr: context.DeadlineExceeded, wantRest: true, wantErr: context.DeadlineExceeded},
		{name: "stopped as the client left", buf: "ab", ctxErr: context.Canceled, wantErr: context.Canceled, closes: 1},
		{name: "read failed", buf: "ab", readErr: errBodyReset, wantErr: errBodyReset},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			src := newScriptedBody()
			buffer := &bodyBuffer{src: src, limit: 4, buf: []byte(tt.buf), err: tt.readErr, done: make(chan struct{})}
			close(buffer.done)

			body, rest, err := buffer.finish(tt.ctxErr)

			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantBody, string(body))
			assert.Equal(t, tt.wantRest, rest != nil)
			assert.Equal(t, tt.closes, src.closes.Load())
		})
	}
}

// TestBodyBufferBudget pins the bound the docs give for both buffers.
func TestBodyBufferBudget(t *testing.T) {
	t.Parallel()

	assert.Equal(t, 5*time.Second, bodyBufferBudget)
}
