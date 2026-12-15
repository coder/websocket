//go:build !js

// Package wstest provides in-memory connections for testing WebSocket applications.
package wstest

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"

	"github.com/coder/websocket"
)

// Pipe creates a client and server WebSocket over net.Pipe without opening a
// listener. It runs a normal WebSocket handshake using the supplied options,
// except that DialOptions.HTTPClient is replaced by the in-memory transport.
// The context controls the handshake. The caller must close both connections.
// On error, Pipe returns two nil connections.
func Pipe(ctx context.Context, dialOpts *websocket.DialOptions, acceptOpts *websocket.AcceptOptions) (*websocket.Conn, *websocket.Conn, error) {
	var opts websocket.DialOptions
	if dialOpts != nil {
		opts = *dialOpts
	}
	transport := &pipeTransport{acceptOpts: acceptOpts}
	opts.HTTPClient = &http.Client{Transport: transport}
	client, _, err := websocket.Dial(ctx, "ws://example.com", &opts)
	if err != nil {
		if transport.server != nil {
			_ = transport.server.CloseNow()
		}
		return nil, nil, err
	}
	return client, transport.server, nil
}

type pipeTransport struct {
	acceptOpts *websocket.AcceptOptions
	server     *websocket.Conn
}

func (t *pipeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}

	clientConn, serverConn := net.Pipe()
	hj := testHijacker{
		ResponseRecorder: httptest.NewRecorder(),
		serverConn:       serverConn,
	}

	server, err := websocket.Accept(hj, r, t.acceptOpts)
	resp := hj.ResponseRecorder.Result()
	if err != nil {
		_ = clientConn.Close()
		_ = serverConn.Close()
		return resp, nil
	}
	t.server = server
	_ = resp.Body.Close()
	resp.Body = clientConn
	return resp, nil
}

type testHijacker struct {
	*httptest.ResponseRecorder
	serverConn net.Conn
}

var _ http.Hijacker = testHijacker{}

func (hj testHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return hj.serverConn, bufio.NewReadWriter(bufio.NewReader(hj.serverConn), bufio.NewWriter(hj.serverConn)), nil
}
