package websocket

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// DeadlineWriter writes WebSocket messages with a shared write deadline.
// Its methods may be called concurrently.
type DeadlineWriter struct {
	c       *Conn
	msgType MessageType
	parent  context.Context

	stateMu  sync.Mutex // Guards the fields below, never held across I/O.
	ctx      context.Context
	cancel   context.CancelFunc
	timer    *time.Timer
	deadline time.Time // Has a monotonic reading, like net.Conn deadlines.
	expired  bool      // The deadline cancelled ctx.
	closed   bool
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
	w.parent = ctx
	w.ctx, w.cancel = context.WithCancel(ctx)
}

// Write sends p as a single WebSocket message.
func (w *DeadlineWriter) Write(p []byte) (int, error) {
	w.stateMu.Lock()
	ctx, expired := w.ctx, w.expired
	w.stateMu.Unlock()

	if expired {
		return 0, fmt.Errorf("failed to write: %w", context.DeadlineExceeded)
	}
	// Conn.Write can close the connection when given a done context.
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := w.c.Write(ctx, w.msgType, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// SetWriteDeadline sets the deadline for pending and future calls to Write.
// A zero time clears the deadline.
//
// When the deadline expires, pending writes are cancelled, which may close
// the connection. Later writes return an error wrapping
// context.DeadlineExceeded until the deadline is reset.
func (w *DeadlineWriter) SetWriteDeadline(t time.Time) error {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()

	if w.closed {
		return nil
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	w.deadline = time.Time{}
	if w.expired {
		w.ctx, w.cancel = context.WithCancel(w.parent)
		w.expired = false
	}
	if t.IsZero() {
		return nil
	}

	now := time.Now()
	d := t.Sub(now)
	if d <= 0 {
		w.expire()
		return nil
	}
	// now.Add keeps the monotonic reading that t may lack, so timeout's check
	// matches the timer even if the wall clock changes.
	w.deadline = now.Add(d)
	if w.timer == nil {
		w.timer = time.AfterFunc(d, w.timeout)
	} else {
		w.timer.Reset(d)
	}
	return nil
}

func (w *DeadlineWriter) timeout() {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()

	// Stop and Reset do not wait for an already started callback.
	if !w.deadline.IsZero() && time.Until(w.deadline) <= 0 {
		w.expire()
	}
}

// expire runs with stateMu held. Cancelling even when no write is pending
// avoids racing a Write that is about to finish; SetWriteDeadline replaces
// the context.
func (w *DeadlineWriter) expire() {
	w.deadline = time.Time{}
	w.expired = true
	// Conn.Write handles cancellation both while waiting for the message
	// writer and while writing to the transport.
	w.cancel()
}

// Close stops the timer and cancels the writer. It leaves c open unless a
// write to the transport is interrupted.
func (w *DeadlineWriter) Close() error {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()

	if w.timer != nil {
		w.timer.Stop()
	}
	w.deadline = time.Time{}
	w.expired = false // Report the close rather than an old deadline.
	w.closed = true
	w.cancel()
	return nil
}
