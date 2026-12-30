package websocket

import (
	"context"
	"errors"
	"fmt"
	"io"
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

	return nc
}

type netConn struct {
	c       *Conn
	msgType MessageType

	writeTimer      *time.Timer
	writeDeadlineMu sync.Mutex
	writeDeadline   time.Time
	writeDeadlineID uint64
	writeActive     bool
	writeMu         *mu
	writeExpired    atomic.Int64
	writeCtx        context.Context
	writeCancel     context.CancelCauseFunc

	readTimer      *time.Timer
	readDeadlineMu sync.Mutex
	readDeadline   time.Time
	readDeadlineID uint64
	readActive     bool
	readMu         *mu
	readExpired    atomic.Int64
	readCtx        context.Context
	readCancel     context.CancelCauseFunc
	readEOFed      bool
	reader         io.Reader
}

var _ net.Conn = &netConn{}

func (nc *netConn) Close() error {
	nc.writeDeadlineMu.Lock()
	if nc.writeTimer != nil {
		nc.writeTimer.Stop()
	}
	nc.writeDeadlineID++
	nc.writeDeadlineMu.Unlock()
	nc.writeCancel(nil)
	nc.readDeadlineMu.Lock()
	if nc.readTimer != nil {
		nc.readTimer.Stop()
	}
	nc.readDeadlineID++
	nc.readDeadlineMu.Unlock()
	nc.readCancel(nil)
	return nc.c.Close(StatusNormalClosure, "")
}

func (nc *netConn) Write(p []byte) (int, error) {
	nc.writeMu.forceLock()
	defer nc.writeMu.unlock()

	if !nc.beginWrite() {
		return 0, fmt.Errorf("failed to write: %w", errDeadlineExceeded)
	}
	defer nc.endWrite()

	err := nc.c.Write(nc.writeCtx, nc.msgType, p)
	nc.writeDeadlineMu.Lock()
	writeDeadlineSet := !nc.writeDeadline.IsZero()
	nc.writeDeadlineMu.Unlock()
	err = nc.wrapDeadlineError(nc.writeCtx, writeDeadlineSet, err)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (nc *netConn) Read(p []byte) (int, error) {
	nc.readMu.forceLock()
	defer nc.readMu.unlock()
	if !nc.beginRead() {
		return 0, fmt.Errorf("failed to read: %w", errDeadlineExceeded)
	}
	defer nc.endRead()

	for {
		n, err := nc.read(p)
		if err != nil {
			nc.readDeadlineMu.Lock()
			readDeadlineSet := !nc.readDeadline.IsZero()
			nc.readDeadlineMu.Unlock()
			err = nc.wrapDeadlineError(nc.readCtx, readDeadlineSet, err)
			return n, err
		}
		if n == 0 {
			continue
		}
		return n, nil
	}
}

func (nc *netConn) beginWrite() bool {
	nc.writeDeadlineMu.Lock()
	defer nc.writeDeadlineMu.Unlock()
	if nc.writeExpired.Load() == 1 || (!nc.writeDeadline.IsZero() && !time.Now().Before(nc.writeDeadline)) {
		nc.writeExpired.Store(1)
		return false
	}
	nc.writeActive = true
	return true
}

func (nc *netConn) endWrite() {
	nc.writeDeadlineMu.Lock()
	nc.writeActive = false
	nc.writeDeadlineMu.Unlock()
}

func (nc *netConn) beginRead() bool {
	nc.readDeadlineMu.Lock()
	defer nc.readDeadlineMu.Unlock()
	if nc.readExpired.Load() == 1 || (!nc.readDeadline.IsZero() && !time.Now().Before(nc.readDeadline)) {
		nc.readExpired.Store(1)
		return false
	}
	nc.readActive = true
	return true
}

func (nc *netConn) endRead() {
	nc.readDeadlineMu.Lock()
	nc.readActive = false
	nc.readDeadlineMu.Unlock()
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

type deadlineError struct{}

func (deadlineError) Error() string   { return "i/o timeout" }
func (deadlineError) Timeout() bool   { return true }
func (deadlineError) Temporary() bool { return true }
func (deadlineError) Unwrap() []error {
	return []error{os.ErrDeadlineExceeded, context.DeadlineExceeded}
}

// errDeadlineExceeded is comparable because context.Cause uses it as an identity.
// Keep deadlineError free of fields so this remains true.
var errDeadlineExceeded error = deadlineError{}

func (nc *netConn) wrapDeadlineError(ctx context.Context, deadlineSet bool, err error) error {
	// A cleared deadline must expose the cancelled connection context instead of
	// disguising every later operation as another deadline failure.
	if deadlineSet && err != nil && errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), errDeadlineExceeded) {
		return fmt.Errorf("%w: %v", errDeadlineExceeded, err)
	}
	return err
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
	nc.writeDeadlineID++
	id := nc.writeDeadlineID
	nc.writeDeadline = t
	nc.writeExpired.Store(0)
	if nc.writeTimer != nil {
		nc.writeTimer.Stop()
		nc.writeTimer = nil
	}
	if !t.IsZero() {
		if d := time.Until(t); d <= 0 {
			if nc.writeActive {
				nc.writeCancel(errDeadlineExceeded)
				return nil
			}
			nc.writeExpired.Store(1)
		} else {
			nc.writeTimer = time.AfterFunc(d, func() {
				nc.expireWriteDeadline(id)
			})
		}
	}
	return nil
}

func (nc *netConn) expireWriteDeadline(id uint64) {
	nc.writeDeadlineMu.Lock()
	defer nc.writeDeadlineMu.Unlock()
	if id != nc.writeDeadlineID {
		return
	}
	if d := time.Until(nc.writeDeadline); d > 0 {
		nc.writeTimer = time.AfterFunc(d, func() {
			nc.expireWriteDeadline(id)
		})
		return
	}
	if nc.writeActive {
		// An active write cannot be interrupted without closing the connection.
		nc.writeCancel(errDeadlineExceeded)
		return
	}
	nc.writeExpired.Store(1)
}

func (nc *netConn) SetReadDeadline(t time.Time) error {
	nc.readDeadlineMu.Lock()
	defer nc.readDeadlineMu.Unlock()
	nc.readDeadlineID++
	id := nc.readDeadlineID
	nc.readDeadline = t
	nc.readExpired.Store(0)
	if nc.readTimer != nil {
		nc.readTimer.Stop()
		nc.readTimer = nil
	}
	if !t.IsZero() {
		if d := time.Until(t); d <= 0 {
			if nc.readActive {
				nc.readCancel(errDeadlineExceeded)
				return nil
			}
			nc.readExpired.Store(1)
		} else {
			nc.readTimer = time.AfterFunc(d, func() {
				nc.expireReadDeadline(id)
			})
		}
	}
	return nil
}

func (nc *netConn) expireReadDeadline(id uint64) {
	nc.readDeadlineMu.Lock()
	defer nc.readDeadlineMu.Unlock()
	if id != nc.readDeadlineID {
		return
	}
	if d := time.Until(nc.readDeadline); d > 0 {
		nc.readTimer = time.AfterFunc(d, func() {
			nc.expireReadDeadline(id)
		})
		return
	}
	if nc.readActive {
		// An active read cannot be interrupted without closing the connection.
		nc.readCancel(errDeadlineExceeded)
		return
	}
	nc.readExpired.Store(1)
}
