package websocket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// NetConn converts a *websocket.Conn into a net.Conn.
//
// It's for tunneling arbitrary protocols over WebSockets.
// Few users of the library will need this but it's tricky to implement
// correctly and so provided in the library.
// See https://github.com/coder/websocket/issues/100.
//
// Every Write to the net.Conn will correspond to a message write of
// the given type on *websocket.Conn.
//
// The passed ctx bounds the lifetime of the net.Conn. If cancelled,
// all reads and writes on the net.Conn will be cancelled.
//
// If a message is read that is not of the correct type, the connection
// will be closed with StatusUnsupportedData and an error will be returned.
//
// Close will close the *websocket.Conn with StatusNormalClosure.
//
// When a deadline is hit and there is an active read or write goroutine, the
// connection will be closed. This is different from most net.Conn implementations
// where only the reading/writing goroutines are interrupted but the connection
// is kept alive.
//
// The Addr methods will return the real addresses for connections obtained
// from websocket.Accept. But for connections obtained from websocket.Dial, a mock net.Addr
// will be returned that gives "websocket" for Network() and "websocket/unknown-addr" for
// String(). This is because websocket.Dial only exposes a io.ReadWriteCloser instead of the
// full net.Conn to us.
//
// When running as WASM, the Addr methods will always return the mock address described above.
//
// A received StatusNormalClosure or StatusGoingAway close frame will be translated to
// io.EOF when reading.
//
// Furthermore, the ReadLimit is set to -1 to disable it.
func NetConn(ctx context.Context, c *Conn, msgType MessageType) net.Conn {
	c.SetReadLimit(-1)

	nc := &netConn{
		c:       c,
		msgType: msgType,
		readMu:  newMu(c),
		writeMu: newMu(c),
	}

	nc.writeCtx, nc.writeCancel = context.WithCancelCause(ctx)
	nc.readCtx, nc.readCancel = context.WithCancelCause(ctx)

	nc.writeTimer = time.AfterFunc(math.MaxInt64, func() {
		nc.writeDeadlineMu.Lock()
		defer nc.writeDeadlineMu.Unlock()
		if nc.writeDeadline.IsZero() || time.Now().Before(nc.writeDeadline) {
			return // The deadline was cleared or extended after this timer fired.
		}

		if !nc.writeMu.tryLock() {
			// If the lock cannot be acquired, then there is an
			// active write goroutine and so we should cancel the context.
			// The cause lets the active write report a timeout, and the flag
			// fails later writes until the deadline is reset.
			nc.writeExpired.Store(1)
			nc.writeCancel(errDeadlineExceeded)
			return
		}
		defer nc.writeMu.unlock()

		// Prevents future writes from writing until the deadline is reset.
		nc.writeExpired.Store(1)
	})
	if !nc.writeTimer.Stop() {
		<-nc.writeTimer.C
	}

	nc.readTimer = time.AfterFunc(math.MaxInt64, func() {
		nc.readDeadlineMu.Lock()
		defer nc.readDeadlineMu.Unlock()
		if nc.readDeadline.IsZero() || time.Now().Before(nc.readDeadline) {
			return // The deadline was cleared or extended after this timer fired.
		}

		if !nc.readMu.tryLock() {
			// If the lock cannot be acquired, then there is an
			// active read goroutine and so we should cancel the context.
			// The cause lets the active read report a timeout, and the flag
			// fails later reads until the deadline is reset.
			nc.readExpired.Store(1)
			nc.readCancel(errDeadlineExceeded)
			return
		}
		defer nc.readMu.unlock()

		// Prevents future reads from reading until the deadline is reset.
		nc.readExpired.Store(1)
	})
	if !nc.readTimer.Stop() {
		<-nc.readTimer.C
	}

	return nc
}

type netConn struct {
	c       *Conn
	msgType MessageType

	writeTimer      *time.Timer
	writeDeadlineMu sync.Mutex // Orders SetWriteDeadline with writeTimer.
	writeDeadline   time.Time
	writeMu         *mu
	writeExpired    atomic.Int64
	writeCtx        context.Context
	writeCancel     context.CancelCauseFunc

	readTimer      *time.Timer
	readDeadlineMu sync.Mutex // Orders SetReadDeadline with readTimer.
	readDeadline   time.Time
	readMu         *mu
	readExpired    atomic.Int64
	readCtx        context.Context
	readCancel     context.CancelCauseFunc
	readEOFed      bool
	reader         io.Reader
}

var _ net.Conn = &netConn{}

// errDeadlineExceeded is returned once a deadline set with SetDeadline,
// SetReadDeadline or SetWriteDeadline expires. It wraps os.ErrDeadlineExceeded
// as net.Conn requires, and context.DeadlineExceeded for existing callers.
var errDeadlineExceeded = fmt.Errorf("%w (%w)", os.ErrDeadlineExceeded, context.DeadlineExceeded)

// deadlineErr reports err as a deadline timeout when it is the cancellation of
// ctx by its deadline timer. Other errors, including cancellation of the parent
// context, are returned unchanged.
func deadlineErr(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) && context.Cause(ctx) == errDeadlineExceeded {
		return fmt.Errorf("%w: %w", errDeadlineExceeded, err)
	}
	return err
}

func (nc *netConn) Close() error {
	nc.writeTimer.Stop()
	nc.writeCancel(nil)
	nc.readTimer.Stop()
	nc.readCancel(nil)
	return nc.c.Close(StatusNormalClosure, "")
}

func (nc *netConn) Write(p []byte) (int, error) {
	nc.writeMu.forceLock()
	defer nc.writeMu.unlock()

	if nc.writeExpired.Load() == 1 {
		return 0, fmt.Errorf("failed to write: %w", errDeadlineExceeded)
	}

	err := nc.c.Write(nc.writeCtx, nc.msgType, p)
	if err != nil {
		return 0, deadlineErr(nc.writeCtx, err)
	}
	return len(p), nil
}

func (nc *netConn) Read(p []byte) (int, error) {
	nc.readMu.forceLock()
	defer nc.readMu.unlock()

	for {
		n, err := nc.read(p)
		if err != nil {
			return n, deadlineErr(nc.readCtx, err)
		}
		if n == 0 {
			continue
		}
		return n, nil
	}
}

func (nc *netConn) read(p []byte) (int, error) {
	if nc.readExpired.Load() == 1 {
		return 0, fmt.Errorf("failed to read: %w", errDeadlineExceeded)
	}

	if nc.readEOFed {
		return 0, io.EOF
	}

	if nc.reader == nil {
		typ, r, err := nc.c.Reader(nc.readCtx)
		if err != nil {
			switch CloseStatus(err) {
			case StatusNormalClosure, StatusGoingAway:
				nc.readEOFed = true
				return 0, io.EOF
			}
			return 0, err
		}
		if typ != nc.msgType {
			err := fmt.Errorf("unexpected frame type read (expected %v): %v", nc.msgType, typ)
			nc.c.Close(StatusUnsupportedData, err.Error())
			return 0, err
		}
		nc.reader = r
	}

	n, err := nc.reader.Read(p)
	if err == io.EOF {
		nc.reader = nil
		err = nil
	}
	return n, err
}

type websocketAddr struct{}

func (a websocketAddr) Network() string {
	return "websocket"
}

func (a websocketAddr) String() string {
	return "websocket/unknown-addr"
}

func (nc *netConn) SetDeadline(t time.Time) error {
	nc.SetWriteDeadline(t)
	nc.SetReadDeadline(t)
	return nil
}

func (nc *netConn) SetWriteDeadline(t time.Time) error {
	nc.writeDeadlineMu.Lock()
	defer nc.writeDeadlineMu.Unlock()
	nc.writeExpired.Store(0)
	if t.IsZero() {
		nc.writeDeadline = time.Time{}
		nc.writeTimer.Stop()
	} else {
		dur := time.Until(t)
		if dur <= 0 {
			dur = 1
		}
		// Measured on the monotonic clock, like the timer.
		nc.writeDeadline = time.Now().Add(dur)
		nc.writeTimer.Reset(dur)
	}
	return nil
}

func (nc *netConn) SetReadDeadline(t time.Time) error {
	nc.readDeadlineMu.Lock()
	defer nc.readDeadlineMu.Unlock()
	nc.readExpired.Store(0)
	if t.IsZero() {
		nc.readDeadline = time.Time{}
		nc.readTimer.Stop()
	} else {
		dur := time.Until(t)
		if dur <= 0 {
			dur = 1
		}
		// Measured on the monotonic clock, like the timer.
		nc.readDeadline = time.Now().Add(dur)
		nc.readTimer.Reset(dur)
	}
	return nil
}
