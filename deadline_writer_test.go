//go:build !js

package websocket_test

import (
	"context"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/internal/test/assert"
	"github.com/coder/websocket/internal/test/wstest"
	"github.com/coder/websocket/internal/xsync"
)

func TestDeadlineWriter(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (*websocket.DeadlineWriter, *websocket.Conn, *websocket.Conn) {
		peer, c := wstest.Pipe(nil, nil)
		c.SetReadLimit(1)
		w := websocket.NewDeadlineWriter(t.Context(), c, websocket.MessageText)
		t.Cleanup(func() {
			w.Close()
			c.CloseNow()
			peer.CloseNow()
		})
		return w, c, peer
	}

	t.Run("idle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, _, peer := setup(t)
			assert.Success(t, w.SetWriteDeadline(time.Now().Add(-time.Second)))
			n, err := w.Write(nil)
			assert.ErrorIs(t, context.DeadlineExceeded, err)
			assert.Equal(t, "bytes written", 0, n)

			assert.Success(t, w.SetWriteDeadline(time.Now().Add(time.Second)))
			time.Sleep(time.Second)
			synctest.Wait()
			for range 2 {
				_, err := w.Write(nil)
				assert.ErrorIs(t, context.DeadlineExceeded, err)
			}

			assert.Success(t, w.SetWriteDeadline(time.Time{}))
			done := xsync.Go(func() error {
				n, err := w.Write([]byte("hello"))
				if n != 5 {
					t.Errorf("wrote %d bytes, want 5", n)
				}
				return err
			})
			typ, p, err := peer.Read(t.Context())
			assert.Success(t, err)
			assert.Equal(t, "type", websocket.MessageText, typ)
			assert.Equal(t, "message", "hello", string(p))
			assert.Success(t, <-done)
		})
	})

	t.Run("writerLock", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, c, peer := setup(t)
			held, err := c.Writer(t.Context(), websocket.MessageBinary)
			assert.Success(t, err)
			assert.Success(t, w.SetWriteDeadline(time.Now().Add(time.Second)))
			_, err = w.Write(nil)
			assert.ErrorIs(t, context.Canceled, err)

			// Cancellation while waiting for the lock leaves the holder alone.
			done := xsync.Go(held.Close)
			_, _, err = peer.Read(t.Context())
			assert.Success(t, err)
			assert.Success(t, <-done)

			// The connection is still open, so resetting the deadline makes
			// the writer usable again.
			_, err = w.Write(nil)
			assert.ErrorIs(t, context.DeadlineExceeded, err)
			assert.Success(t, w.SetWriteDeadline(time.Time{}))
			done = xsync.Go(func() error {
				_, err := w.Write([]byte("after"))
				return err
			})
			typ, p, err := peer.Read(t.Context())
			assert.Success(t, err)
			assert.Equal(t, "type", websocket.MessageText, typ)
			assert.Equal(t, "message", "after", string(p))
			assert.Success(t, <-done)
		})
	})

	t.Run("blockedWrite", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, c, peer := setup(t)
			assert.Success(t, w.SetWriteDeadline(time.Now().Add(time.Second)))
			done := xsync.Go(func() error {
				_, err := w.Write([]byte("blocked"))
				return err
			})
			// With no peer reader, Write is blocked in net.Pipe.
			synctest.Wait()
			assert.Success(t, w.SetWriteDeadline(time.Time{}))
			time.Sleep(2 * time.Second)
			synctest.Wait()
			select {
			case err := <-done:
				t.Fatalf("write returned after clearing deadline: %v", err)
			default:
			}
			assert.Success(t, w.SetWriteDeadline(time.Now().Add(time.Second)))
			assert.ErrorIs(t, context.Canceled, <-done)
			assert.ErrorIs(t, net.ErrClosed, c.Write(t.Context(), websocket.MessageBinary, nil))
			_, _, err := peer.Read(t.Context())
			assert.ErrorIs(t, io.EOF, err)
		})
	})

	t.Run("readLimit", func(t *testing.T) {
		_, c, peer := setup(t)
		peer.CloseRead(t.Context())
		done := xsync.Go(func() error {
			return peer.Write(t.Context(), websocket.MessageText, []byte("ab"))
		})
		_, _, err := c.Read(t.Context())
		assert.ErrorIs(t, websocket.ErrMessageTooBig, err)
		assert.Success(t, <-done)
	})

	t.Run("close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, c, peer := setup(t)
			assert.Success(t, w.SetWriteDeadline(time.Now().Add(time.Second)))
			assert.Success(t, w.Close())
			time.Sleep(2 * time.Second)
			_, err := w.Write(nil)
			assert.ErrorIs(t, context.Canceled, err)

			done := xsync.Go(func() error {
				return c.Write(t.Context(), websocket.MessageText, nil)
			})
			_, _, err = peer.Read(t.Context())
			assert.Success(t, err)
			assert.Success(t, <-done)
		})
	})

	t.Run("concurrent", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			w, c, peer := setup(t)
			c.CloseRead(t.Context())
			ping := xsync.Go(func() error { return c.Ping(t.Context()) })
			var writes [16]<-chan error
			for i := range writes {
				writes[i] = xsync.Go(func() error {
					if err := w.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
						return err
					}
					_, err := w.Write([]byte{byte(i)})
					return err
				})
			}
			seen := make(map[byte]bool)
			for range writes {
				typ, p, err := peer.Read(t.Context())
				assert.Success(t, err)
				assert.Equal(t, "type", websocket.MessageText, typ)
				assert.Equal(t, "length", 1, len(p))
				seen[p[0]] = true
			}
			peer.CloseRead(t.Context())
			assert.Success(t, <-ping)
			for i, done := range writes {
				assert.Success(t, <-done)
				assert.Equal(t, "message received", true, seen[byte(i)])
			}
			assert.Success(t, c.Close(websocket.StatusNormalClosure, ""))
		})
	})
}
