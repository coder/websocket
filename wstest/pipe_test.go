//go:build !js

package wstest_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wstest"
)

func TestPipe(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	client, server, err := wstest.Pipe(ctx, &websocket.DialOptions{
		Subprotocols: []string{"test"},
	}, &websocket.AcceptOptions{Subprotocols: []string{"test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseNow()
	defer server.CloseNow()
	if client.Subprotocol() != "test" || server.Subprotocol() != "test" {
		t.Fatal("both connections should have negotiated the test subprotocol")
	}

	written := make(chan error, 1)
	go func() { written <- client.Write(ctx, websocket.MessageText, []byte("hello")) }()
	typ, msg, err := server.Read(ctx)
	if err != nil || typ != websocket.MessageText || string(msg) != "hello" {
		t.Fatalf("Read = %v, %q, %v", typ, msg, err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
}

func TestPipeHandshakeFailure(t *testing.T) {
	t.Parallel()
	opts := &websocket.DialOptions{
		HTTPClient: http.DefaultClient,
		HTTPHeader: http.Header{"Origin": {"https://different.example"}},
	}
	client, server, err := wstest.Pipe(t.Context(), opts, nil)
	if client != nil || server != nil || err == nil {
		t.Fatalf("Pipe = %v, %v, %v; want nil, nil, error", client, server, err)
	}
	if opts.HTTPClient != http.DefaultClient {
		t.Fatal("Pipe changed the caller's HTTP client")
	}
}

func TestPipeCanceled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client, server, err := wstest.Pipe(ctx, nil, nil)
	if client != nil || server != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("Pipe = %v, %v, %v; want nil, nil, context.Canceled", client, server, err)
	}
}
