package websocket_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall/js"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/internal/test/assert"
	"github.com/coder/websocket/internal/test/wstest"
)

func TestWasm(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	c, resp, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL"), &websocket.DialOptions{
		Subprotocols: []string{"echo"},
	})
	assert.Success(t, err)
	defer c.Close(websocket.StatusInternalError, "")

	assert.Equal(t, "subprotocol", "echo", c.Subprotocol())
	assert.Equal(t, "response code", http.StatusSwitchingProtocols, resp.StatusCode)

	c.SetReadLimit(65536)
	for range 10 {
		err = wstest.Echo(ctx, c, 65536)
		assert.Success(t, err)
	}

	err = c.Close(websocket.StatusNormalClosure, "")
	assert.Success(t, err)
}

func TestWasmCloseReasonTruncated(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	c, _, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL"), &websocket.DialOptions{
		Subprotocols: []string{"echo"},
	})
	assert.Success(t, err)

	// The echo server checks the close code.
	err = c.Close(websocket.StatusNormalClosure, strings.Repeat("é", 62))
	assert.ErrorIs(t, websocket.ErrCloseReasonTruncated, err)
	assert.Equal(t, "close error", "websocket: close reason truncated from 124 to 122 bytes", err.Error())
}

func TestWasmCloseReasonInvalidUTF8(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	c, _, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL"), &websocket.DialOptions{
		Subprotocols: []string{"echo"},
	})
	assert.Success(t, err)

	// Without the U+FFFD replacement, these 50 bytes become more than 123 bytes
	// when converted to a JavaScript string. The echo server checks the close code.
	err = c.Close(websocket.StatusNormalClosure, strings.Repeat("\x80", 50))
	assert.Success(t, err)
}

func TestWasmDialTimeout(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()

	beforeDial := time.Now()
	_, _, err := websocket.Dial(ctx, "ws://example.com:9893", &websocket.DialOptions{
		Subprotocols: []string{"echo"},
	})
	assert.Error(t, err)
	if time.Since(beforeDial) >= time.Second {
		t.Fatal("wasm context dial timeout is not working", time.Since(beforeDial))
	}
}

func TestWasmCloseNowNonBlocking(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	c, _, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL")+"/stall", nil)
	assert.Success(t, err)

	readErrCh := make(chan error, 1)
	go func() {
		_, _, err := c.Read(ctx)
		readErrCh <- err
	}()
	// Give the reader goroutine time to block in c.read.
	time.Sleep(20 * time.Millisecond)

	start := time.Now()
	err = c.CloseNow()
	assert.Success(t, err)
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("CloseNow blocked for %v", elapsed)
	}

	select {
	case err := <-readErrCh:
		assert.ErrorIs(t, net.ErrClosed, err)
	case <-time.After(time.Second):
		t.Fatal("Read did not unblock after CloseNow")
	}

	err = c.Write(ctx, websocket.MessageText, []byte("after"))
	assert.ErrorIs(t, net.ErrClosed, err)

	err = c.CloseNow()
	assert.ErrorIs(t, net.ErrClosed, err)

	err = c.Close(websocket.StatusNormalClosure, "")
	assert.ErrorIs(t, net.ErrClosed, err)
}

func TestWasmCloseNowCloseRead(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	c, _, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL")+"/stall", nil)
	assert.Success(t, err)

	readCtx := c.CloseRead(ctx)
	err = c.CloseNow()
	assert.Success(t, err)

	select {
	case <-readCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("CloseRead context did not cancel after CloseNow")
	}
}

func TestWasmCloseNowConcurrent(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	c, _, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL")+"/stall", nil)
	assert.Success(t, err)

	const callers = 10
	start := make(chan struct{})
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- c.CloseNow()
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	var okCount, closedCount int
	for err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, net.ErrClosed):
			closedCount++
		default:
			t.Fatalf("unexpected CloseNow error: %v", err)
		}
	}
	assert.Equal(t, "nil CloseNow results", 1, okCount)
	assert.Equal(t, "net.ErrClosed CloseNow results", callers-1, closedCount)
}

func TestWasmCloseNowAfterClose(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	c, _, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL"), &websocket.DialOptions{
		Subprotocols: []string{"echo"},
	})
	assert.Success(t, err)

	err = c.Close(websocket.StatusNormalClosure, "")
	assert.Success(t, err)

	err = c.CloseNow()
	assert.ErrorIs(t, net.ErrClosed, err)
}

var peerStatusSeq atomic.Int64

func TestWasmCloseNowPeerStatus(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	baseURL := os.Getenv("WS_ECHO_SERVER_URL")
	id := strconv.FormatInt(peerStatusSeq.Add(1), 10)
	c, _, err := websocket.Dial(ctx, baseURL+"/read-close?id="+id, nil)
	assert.Success(t, err)

	err = c.CloseNow()
	assert.Success(t, err)

	httpURL := baseURL
	if rest, ok := strings.CutPrefix(httpURL, "ws://"); ok {
		httpURL = "http://" + rest
	} else if rest, ok := strings.CutPrefix(httpURL, "wss://"); ok {
		httpURL = "https://" + rest
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, httpURL+"/read-close-status?id="+id, nil)
	assert.Success(t, err)
	resp, err := http.DefaultClient.Do(req)
	assert.Success(t, err)
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	assert.Success(t, err)
	assert.Equal(t, "status endpoint code", http.StatusOK, resp.StatusCode)
	assert.Equal(t, "peer close status", strconv.Itoa(int(websocket.StatusNoStatusRcvd)), string(body))
}

func TestWasmCloseNowBrowserState(t *testing.T) {
	// Not parallel: replaces globalThis.WebSocket.
	js.Global().Call("eval", `(() => {
		const orig = globalThis.WebSocket;
		const events = new Set(["close", "error", "message", "open"]);
		globalThis.__origWebSocket = orig;
		globalThis.__lastWebSocket = null;
		globalThis.WebSocket = class extends orig {
			constructor(...args) {
				super(...args);
				this.__activeListeners = 0;
				globalThis.__lastWebSocket = this;
			}
			addEventListener(type, listener, options) {
				if (events.has(type)) this.__activeListeners++;
				return super.addEventListener(type, listener, options);
			}
			removeEventListener(type, listener, options) {
				if (events.has(type)) this.__activeListeners--;
				return super.removeEventListener(type, listener, options);
			}
		};
	})()`)
	defer js.Global().Call("eval", `(() => {
		globalThis.WebSocket = globalThis.__origWebSocket;
		delete globalThis.__origWebSocket;
		delete globalThis.__lastWebSocket;
	})()`)

	t.Run("releasesListenersAndClosesSocket", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		c, _, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL")+"/stall", nil)
		assert.Success(t, err)
		ws := js.Global().Get("__lastWebSocket")

		assert.Equal(t, "active listeners before CloseNow", 3, ws.Get("__activeListeners").Int())

		err = c.CloseNow()
		assert.Success(t, err)

		const closing = 2
		if state := ws.Get("readyState").Int(); state < closing {
			t.Fatalf("expected WebSocket readyState >= %d, got %d", closing, state)
		}
		assert.Equal(t, "active listeners after CloseNow", 0, ws.Get("__activeListeners").Int())
	})

	t.Run("unblocksBlockedClose", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		c, _, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL")+"/stall", nil)
		assert.Success(t, err)
		ws := js.Global().Get("__lastWebSocket")

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- c.Close(websocket.StatusNormalClosure, "")
		}()

		const closing = 2
		deadline := time.Now().Add(time.Second)
		for ws.Get("readyState").Int() < closing {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for Close to start closing socket (readyState=%d)", ws.Get("readyState").Int())
			}
			time.Sleep(time.Millisecond)
		}

		err = c.CloseNow()
		assert.Success(t, err)

		select {
		case err := <-closeErrCh:
			assert.Error(t, err)
		case <-time.After(time.Second):
			t.Fatal("blocked Close did not unblock after CloseNow")
		}
		assert.Equal(t, "active listeners after CloseNow", 0, ws.Get("__activeListeners").Int())
	})

	t.Run("reentrantCloseNow", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		c, _, err := websocket.Dial(ctx, os.Getenv("WS_ECHO_SERVER_URL")+"/stall", nil)
		assert.Success(t, err)
		ws := js.Global().Get("__lastWebSocket")

		var reenterErr error
		reentered := false
		origClose := ws.Get("close")
		wrappedClose := js.FuncOf(func(this js.Value, args []js.Value) any {
			if !reentered {
				reentered = true
				reenterErr = c.CloseNow()
			}
			return origClose.Call("call", this)
		})
		defer wrappedClose.Release()
		ws.Set("close", wrappedClose)

		err = c.CloseNow()
		assert.Success(t, err)
		assert.Equal(t, "reentered CloseNow", true, reentered)
		assert.ErrorIs(t, net.ErrClosed, reenterErr)
		assert.Equal(t, "active listeners after CloseNow", 0, ws.Get("__activeListeners").Int())
	})
}
