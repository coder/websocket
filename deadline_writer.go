package websocket

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// DeadlineWriter writes WebSocket messages with a shared write deadline.
// Its methods may be called concurrently.
type DeadlineWriter struct {
	c       *Conn
	msgType MessageType
	ctx     context.Context
	cancel  context.CancelFunc

	writeMu *mu
	expired atomic.Bool

	timerMu  sync.Mutex // Guards the timer and deadline, never held across I/O.
	timer    *time.Timer
	deadline time.Time
}

// NewDeadlineWriter returns a writer that sends each Write as one message of
// type msgType on c. It reuses a single context and timer across writes.
//
// The writer does not read from c or change its read limit. Keep reading
// from c or call c.CloseRead to handle control frames.
//
// Call Close to release the writer's resources. Cancelling ctx or closing
// the writer cancels pending writes. As with Conn.Write, interrupting a
// write to the transport closes the connection.
func NewDeadlineWriter(ctx context.Context, c *Conn, msgType MessageType) *DeadlineWriter {
	w := new(DeadlineWriter)
	w.init(ctx, c, msgType)
	return w
}

func (w *DeadlineWriter) init(ctx context.Context, c *Conn, msgType MessageType) {
	w.c = c
	w.msgType = msgType
	w.writeMu = newMu(c)
	w.ctx, w.cancel = context.WithCancel(ctx)
}

// Write sends p as a single WebSocket message.
func (w *DeadlineWriter) Write(p []byte) (int, error) {
	if err := w.writeMu.lock(w.ctx); err != nil {
		return 0, err
	}
	defer w.writeMu.unlock()

	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	if w.expired.Load() {
		return 0, fmt.Errorf("failed to write: %w", context.DeadlineExceeded)
	}
	if err := w.c.Write(w.ctx, w.msgType, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// SetWriteDeadline sets the deadline for pending and future calls to Write.
// A zero time clears the deadline.
//
// If the deadline expires while idle, Write returns an error wrapping
// context.DeadlineExceeded until the deadline is reset. If a write is pending,
// expiry cancels the writer and may close the connection.
func (w *DeadlineWriter) SetWriteDeadline(t time.Time) error {
	w.timerMu.Lock()
	defer w.timerMu.Unlock()

	if w.ctx.Err() != nil {
		return nil
	}
	w.deadline = t
	d := time.Until(t)
	if d <= 0 {
		if w.timer != nil {
			w.timer.Stop()
		}
		if !t.IsZero() {
			w.expire()
			return nil
		}
	} else if w.timer == nil {
		w.timer = time.AfterFunc(d, w.timeout)
	} else {
		w.timer.Reset(d)
	}
	w.expired.Store(false)
	return nil
}

func (w *DeadlineWriter) timeout() {
	w.timerMu.Lock()
	defer w.timerMu.Unlock()

	// Stop and Reset do not wait for an already started callback.
	if !w.deadline.IsZero() && time.Until(w.deadline) <= 0 {
		w.expire()
	}
}

// expire runs with timerMu held.
func (w *DeadlineWriter) expire() {
	w.deadline = time.Time{}
	if !w.writeMu.tryLock() {
		// Conn.Write handles cancellation both while waiting for the
		// message writer and while writing to the transport.
		w.cancel()
		return
	}
	defer w.writeMu.unlock()

	w.expired.Store(true)
}

// Close stops the timer and cancels the writer. It leaves c open unless a
// write to the transport is interrupted.
func (w *DeadlineWriter) Close() error {
	w.timerMu.Lock()
	defer w.timerMu.Unlock()

	if w.timer != nil {
		w.timer.Stop()
	}
	w.deadline = time.Time{}
	w.cancel()
	return nil
}
