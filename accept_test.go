//go:build !js

package websocket

import (
	"bufio"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket/internal/test/assert"
	"github.com/coder/websocket/internal/test/xrand"
)

func TestAccept(t *testing.T) {
	t.Parallel()

	t.Run("badClientHandshake", func(t *testing.T) {
		t.Parallel()

		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)

		_, err := Accept(w, r, nil)
		assert.Contains(t, err, "protocol violation")
	})

	t.Run("badOrigin", func(t *testing.T) {
		t.Parallel()

		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", xrand.Base64(16))
		r.Header.Set("Origin", "harhar.com")

		_, err := Accept(w, r, nil)
		assert.Contains(t, err, `request Origin "harhar.com" is not a valid URL with a host`)
	})

	// #247
	t.Run("unauthorizedOriginErrorMessage", func(t *testing.T) {
		t.Parallel()

		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", xrand.Base64(16))
		r.Header.Set("Origin", "https://harhar.com")

		_, err := Accept(w, r, nil)
		assert.Contains(t, err, `request Origin "harhar.com" is not authorized for Host "example.com"`)
	})

	t.Run("badCompression", func(t *testing.T) {
		t.Parallel()

		newRequest := func(extensions string) *http.Request {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
			r.Header.Set("Sec-WebSocket-Version", "13")
			r.Header.Set("Sec-WebSocket-Key", xrand.Base64(16))
			r.Header.Set("Sec-WebSocket-Extensions", extensions)
			return r
		}
		errHijack := errors.New("hijack error")
		newResponseWriter := func() http.ResponseWriter {
			return mockHijacker{
				ResponseWriter: httptest.NewRecorder(),
				hijack: func() (net.Conn, *bufio.ReadWriter, error) {
					return nil, nil, errHijack
				},
			}
		}

		t.Run("withoutFallback", func(t *testing.T) {
			t.Parallel()

			w := newResponseWriter()
			r := newRequest("permessage-deflate; harharhar")
			_, err := Accept(w, r, &AcceptOptions{
				CompressionMode: CompressionNoContextTakeover,
			})
			assert.ErrorIs(t, errHijack, err)
			assert.Equal(t, "extension header", w.Header().Get("Sec-WebSocket-Extensions"), "")
		})
		t.Run("withFallback", func(t *testing.T) {
			t.Parallel()

			w := newResponseWriter()
			r := newRequest("permessage-deflate; harharhar, permessage-deflate")
			_, err := Accept(w, r, &AcceptOptions{
				CompressionMode: CompressionNoContextTakeover,
			})
			assert.ErrorIs(t, errHijack, err)
			assert.Equal(t, "extension header",
				w.Header().Get("Sec-WebSocket-Extensions"),
				CompressionNoContextTakeover.opts().String(),
			)
		})
	})

	t.Run("requireHttpHijacker", func(t *testing.T) {
		t.Parallel()

		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", xrand.Base64(16))

		_, err := Accept(w, r, nil)
		assert.Contains(t, err, `http.ResponseWriter does not implement http.Hijacker`)
	})

	t.Run("badHijack", func(t *testing.T) {
		t.Parallel()

		w := mockHijacker{
			ResponseWriter: httptest.NewRecorder(),
			hijack: func() (conn net.Conn, writer *bufio.ReadWriter, err error) {
				return nil, nil, errors.New("haha")
			},
		}

		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", xrand.Base64(16))

		_, err := Accept(w, r, nil)
		assert.Contains(t, err, `failed to hijack connection`)
	})

	t.Run("wrapperHijackerIsUnwrapped", func(t *testing.T) {
		t.Parallel()

		rr := httptest.NewRecorder()
		w := mockUnwrapper{
			ResponseWriter: rr,
			unwrap: func() http.ResponseWriter {
				return mockHijacker{
					ResponseWriter: rr,
					hijack: func() (conn net.Conn, writer *bufio.ReadWriter, err error) {
						return nil, nil, errors.New("haha")
					},
				}
			},
		}

		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", xrand.Base64(16))

		_, err := Accept(w, r, nil)
		assert.Contains(t, err, "failed to hijack connection")
	})

	t.Run("closeRace", func(t *testing.T) {
		t.Parallel()

		server, _ := net.Pipe()

		rw := bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))
		newResponseWriter := func() http.ResponseWriter {
			return mockHijacker{
				ResponseWriter: httptest.NewRecorder(),
				hijack: func() (net.Conn, *bufio.ReadWriter, error) {
					return server, rw, nil
				},
			}
		}
		w := newResponseWriter()

		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", xrand.Base64(16))

		c, err := Accept(w, r, nil)
		wg := &sync.WaitGroup{}
		wg.Add(2)
		go func() {
			c.Close(StatusInternalError, "the sky is falling")
			wg.Done()
		}()
		go func() {
			c.CloseNow()
			wg.Done()
		}()
		wg.Wait()
		assert.Success(t, err)
	})
}

func Test_verifyClientHandshake(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		method  string
		http1   bool
		h       map[string]string
		success bool
	}{
		{
			name: "badConnection",
			h: map[string]string{
				"Connection": "notUpgrade",
			},
		},
		{
			name: "badUpgrade",
			h: map[string]string{
				"Connection": "Upgrade",
				"Upgrade":    "notWebSocket",
			},
		},
		{
			name:   "badMethod",
			method: "POST",
			h: map[string]string{
				"Connection": "Upgrade",
				"Upgrade":    "websocket",
			},
		},
		{
			name: "badWebSocketVersion",
			h: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "14",
			},
		},
		{
			name: "missingWebSocketKey",
			h: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
			},
		},
		{
			name: "emptyWebSocketKey",
			h: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
				"Sec-WebSocket-Key":     "",
			},
		},
		{
			name: "shortWebSocketKey",
			h: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
				"Sec-WebSocket-Key":     xrand.Base64(15),
			},
		},
		{
			name: "invalidWebSocketKey",
			h: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
				"Sec-WebSocket-Key":     "notbase64",
			},
		},
		{
			name: "extraWebSocketKey",
			h: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
				// Kinda cheeky, but http headers are case-insensitive.
				// If 2 sec keys are present, this is a failure condition.
				"Sec-WebSocket-Key": xrand.Base64(16),
				"sec-webSocket-key": xrand.Base64(16),
			},
		},
		{
			name: "badHTTPVersion",
			h: map[string]string{
				"Connection":            "Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
				"Sec-WebSocket-Key":     xrand.Base64(16),
			},
			http1: true,
		},
		{
			name: "success",
			h: map[string]string{
				"Connection":            "keep-alive, Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
				"Sec-WebSocket-Key":     xrand.Base64(16),
			},
			success: true,
		},
		{
			name: "successSecKeyExtraSpace",
			h: map[string]string{
				"Connection":            "keep-alive, Upgrade",
				"Upgrade":               "websocket",
				"Sec-WebSocket-Version": "13",
				"Sec-WebSocket-Key":     "   " + xrand.Base64(16) + "  ",
			},
			success: true,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := httptest.NewRequest(tc.method, "/", nil)

			r.ProtoMajor = 1
			r.ProtoMinor = 1
			if tc.http1 {
				r.ProtoMinor = 0
			}

			for k, v := range tc.h {
				r.Header.Add(k, v)
			}

			_, err := verifyClientRequest(httptest.NewRecorder(), r)
			if tc.success {
				assert.Success(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func Test_selectSubprotocol(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		clientProtocols []string
		serverProtocols []string
		negotiated      string
	}{
		{
			name:            "empty",
			clientProtocols: nil,
			serverProtocols: nil,
			negotiated:      "",
		},
		{
			name:            "basic",
			clientProtocols: []string{"echo", "echo2"},
			serverProtocols: []string{"echo2", "echo"},
			negotiated:      "echo2",
		},
		{
			name:            "none",
			clientProtocols: []string{"echo", "echo3"},
			serverProtocols: []string{"echo2", "echo4"},
			negotiated:      "",
		},
		{
			name:            "fallback",
			clientProtocols: []string{"echo", "echo3"},
			serverProtocols: []string{"echo2", "echo3"},
			negotiated:      "echo3",
		},
		{
			name:            "clientCasePresered",
			clientProtocols: []string{"Echo1"},
			serverProtocols: []string{"echo1"},
			negotiated:      "Echo1",
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("Sec-WebSocket-Protocol", strings.Join(tc.clientProtocols, ","))

			negotiated := selectSubprotocol(r, tc.serverProtocols)
			assert.Equal(t, "negotiated", tc.negotiated, negotiated)
		})
	}
}

func Test_authenticateOrigin(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		origin         string
		host           string
		originPatterns []string
		success        bool
	}{
		{
			name:    "none",
			success: true,
			host:    "example.com",
		},
		{
			name:    "invalid",
			origin:  "$#)(*)$#@*$(#@*$)#@*%)#(@*%)#(@%#@$#@$#$#@$#@}{}{}",
			host:    "example.com",
			success: false,
		},
		{
			name:    "unauthorized",
			origin:  "https://example.com",
			host:    "example1.com",
			success: false,
		},
		{
			name:    "authorized",
			origin:  "https://example.com",
			host:    "example.com",
			success: true,
		},
		{
			name:    "authorizedCaseInsensitive",
			origin:  "https://examplE.com",
			host:    "example.com",
			success: true,
		},
		{
			name:   "originPatterns",
			origin: "https://two.examplE.com",
			host:   "example.com",
			originPatterns: []string{
				"*.example.com",
				"bar.com",
			},
			success: true,
		},
		{
			name:   "originPatternsUnauthorized",
			origin: "https://two.examplE.com",
			host:   "example.com",
			originPatterns: []string{
				"exam3.com",
				"bar.com",
			},
			success: false,
		},
		{
			name:   "originPatternsWithSchemeHttps",
			origin: "https://two.example.com",
			host:   "example.com",
			originPatterns: []string{
				"https://*.example.com",
			},
			success: true,
		},
		{
			name:   "originPatternsWithSchemeMismatch",
			origin: "https://two.example.com",
			host:   "example.com",
			originPatterns: []string{
				"http://*.example.com",
			},
			success: false,
		},
		{
			name:   "originPatternsWithSchemeAndPort",
			origin: "https://example.com:8443",
			host:   "example.com",
			originPatterns: []string{
				"https://example.com:8443",
			},
			success: true,
		},
		{
			name:   "backwardsCompatHostOnlyPattern",
			origin: "http://two.example.com",
			host:   "example.com",
			originPatterns: []string{
				"*.example.com",
			},
			success: true,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := httptest.NewRequest("GET", "http://"+tc.host+"/", nil)
			r.Header.Set("Origin", tc.origin)

			err := authenticateOrigin(r, tc.originPatterns)
			if tc.success {
				assert.Success(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func Test_selectDeflate(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		mode     CompressionMode
		header   string
		expCopts *compressionOptions
		expOK    bool
	}{
		{
			name:     "disabled",
			mode:     CompressionDisabled,
			expCopts: nil,
			expOK:    false,
		},
		{
			name:     "noClientSupport",
			mode:     CompressionNoContextTakeover,
			expCopts: nil,
			expOK:    false,
		},
		{
			name:   "permessage-deflate",
			mode:   CompressionNoContextTakeover,
			header: "permessage-deflate; client_max_window_bits",
			expCopts: &compressionOptions{
				clientNoContextTakeover: true,
				serverNoContextTakeover: true,
			},
			expOK: true,
		},
		{
			name:   "permessage-deflate/unknown-parameter",
			mode:   CompressionNoContextTakeover,
			header: "permessage-deflate; meow",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/empty-parameter",
			mode:   CompressionNoContextTakeover,
			header: "permessage-deflate;;",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/unknown-parameter-fallback",
			mode:   CompressionNoContextTakeover,
			header: "permessage-deflate; meow, permessage-deflate; client_max_window_bits",
			expCopts: &compressionOptions{
				clientNoContextTakeover: true,
				serverNoContextTakeover: true,
			},
			expOK: true,
		},
		{
			name:   "permessage-deflate/valid-window-bits-min",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; client_max_window_bits=8; server_max_window_bits=15",
			expCopts: &compressionOptions{
				clientNoContextTakeover: false,
				serverNoContextTakeover: false,
			},
			expOK: true,
		},
		{
			name:   "permessage-deflate/valid-quoted-window-bits",
			mode:   CompressionContextTakeover,
			header: `permessage-deflate; client_max_window_bits="12"; server_max_window_bits="15"`,
			expCopts: &compressionOptions{
				clientNoContextTakeover: false,
				serverNoContextTakeover: false,
			},
			expOK: true,
		},
		{
			name:   "permessage-deflate/empty-client-max-window-bits",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; client_max_window_bits=",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/below-min-client-max-window-bits",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; client_max_window_bits=7",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/above-max-client-max-window-bits",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; client_max_window_bits=16",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/leading-zero-client-max-window-bits",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; client_max_window_bits=08",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/non-numeric-client-max-window-bits",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; client_max_window_bits=abc",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/quoted-leading-zero-client-max-window-bits",
			mode:   CompressionContextTakeover,
			header: `permessage-deflate; client_max_window_bits="09"`,
			expOK:  false,
		},
		{
			name:   "permessage-deflate/duplicate-client-no-context-takeover",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; client_no_context_takeover; client_no_context_takeover",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/duplicate-server-no-context-takeover",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; server_no_context_takeover; server_no_context_takeover",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/duplicate-client-max-window-bits",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; client_max_window_bits; client_max_window_bits=15",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/duplicate-server-max-window-bits",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; server_max_window_bits=15; server_max_window_bits=15",
			expOK:  false,
		},
		{
			name:   "permessage-deflate/invalid-first-offer-falls-back-to-valid",
			mode:   CompressionContextTakeover,
			header: "permessage-deflate; client_max_window_bits=99, permessage-deflate; client_max_window_bits=15",
			expCopts: &compressionOptions{
				clientNoContextTakeover: false,
				serverNoContextTakeover: false,
			},
			expOK: true,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			h := http.Header{}
			h.Set("Sec-WebSocket-Extensions", tc.header)
			copts, ok := selectDeflate(websocketExtensions(h), tc.mode)
			assert.Equal(t, "selected options", tc.expOK, ok)
			assert.Equal(t, "compression options", tc.expCopts, copts)
		})
	}
}

func TestHeaderParsingAllocations(t *testing.T) {
	// Allocation counters are process-wide, so this test must not run in parallel.
	oldProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(oldProcs)
	const (
		key    = "dGhlIHNhbXBsZSBub25jZQ=="
		runs   = 100
		rounds = 3
	)
	newRequest := func() *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", key)
		return r
	}

	cases := []struct {
		name       string
		wantAllocs uint64
		prepare    func(int) func() bool
	}{
		{"connection", 3, func(n int) func() bool {
			r := newRequest()
			r.Header.Set("Connection", strings.Repeat("keep-alive,", n)+"Upgrade")
			w := httptest.NewRecorder()
			return func() bool { _, err := verifyClientRequest(w, r); return err == nil }
		}},
		{"upgrade", 3, func(n int) func() bool {
			r := newRequest()
			r.Header.Set("Upgrade", strings.Repeat("other,", n)+"websocket")
			w := httptest.NewRecorder()
			return func() bool { _, err := verifyClientRequest(w, r); return err == nil }
		}},
		{"subprotocol-preferences", 1, func(n int) func() bool {
			r := newRequest()
			r.Header.Set("Sec-WebSocket-Protocol", strings.Repeat("other,", n)+"Echo,FOO")
			return func() bool { return selectSubprotocol(r, []string{"missing", "foo", "echo"}) == "FOO" }
		}},
		{"extension-names", 2, func(n int) func() bool {
			h := http.Header{}
			h.Set("Sec-WebSocket-Extensions", strings.Repeat("x,", n)+"permessage-deflate")
			return func() bool {
				copts, ok := selectDeflate(websocketExtensions(h), CompressionNoContextTakeover)
				return ok && copts != nil
			}
		}},
		{"rejected-deflate-offers", 2, func(n int) func() bool {
			h := http.Header{}
			h.Set("Sec-WebSocket-Extensions", strings.Repeat("permessage-deflate;unknown,", n)+"permessage-deflate")
			return func() bool {
				copts, ok := selectDeflate(websocketExtensions(h), CompressionNoContextTakeover)
				return ok && copts != nil
			}
		}},
		{"rejected-deflate-parameters", 1, func(n int) func() bool {
			h := http.Header{}
			h.Set("Sec-WebSocket-Extensions", "permessage-deflate;"+strings.Repeat("client_no_context_takeover;", n)+"unknown")
			return func() bool {
				copts, ok := selectDeflate(websocketExtensions(h), CompressionNoContextTakeover)
				return !ok && copts == nil
			}
		}},
		{"compression-disabled", 0, func(n int) func() bool {
			h := http.Header{}
			h.Set("Sec-WebSocket-Extensions", strings.Repeat("x,", n)+"permessage-deflate")
			return func() bool {
				copts, ok := selectDeflate(websocketExtensions(h), CompressionDisabled)
				return !ok && copts == nil
			}
		}},
		{"client-response", 6, func(n int) func() bool {
			h := http.Header{}
			h.Set("Connection", strings.Repeat("keep-alive,", n)+"Upgrade")
			h.Set("Upgrade", strings.Repeat("other,", n)+"websocket")
			h.Set("Sec-WebSocket-Accept", secWebSocketAccept(key))
			h.Set("Sec-WebSocket-Extensions", "permessage-deflate; server_no_context_takeover")
			resp := &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: h}
			opts := &DialOptions{}
			copts := CompressionNoContextTakeover.opts()
			return func() bool {
				result, err := verifyServerResponse(opts, copts, key, resp)
				return err == nil && result != nil
			}
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := tc.prepare(1024)
			if !run() {
				t.Fatal("unexpected handshake result")
			}
			var allocs, bytes uint64
			for round := 0; round < rounds; round++ {
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				for i := 0; i < runs; i++ {
					if !run() {
						t.Fatal("unexpected handshake result")
					}
				}
				runtime.ReadMemStats(&after)
				if delta := after.Mallocs - before.Mallocs; round == 0 || delta < allocs {
					allocs = delta
				}
				if delta := after.TotalAlloc - before.TotalAlloc; round == 0 || delta < bytes {
					bytes = delta
				}
			}
			if allocs != tc.wantAllocs*runs {
				t.Errorf("got %d allocations over %d runs, want %d per run", allocs, runs, tc.wantAllocs)
			}
			// A token-sized slice can increase bytes without increasing the count.
			// Allow for allocator rounding and the race build's larger allocations.
			const maxBytesPerRun = 256
			if bytes > maxBytesPerRun*runs {
				t.Errorf("got %d allocated bytes over %d runs, want at most %d per run", bytes, runs, maxBytesPerRun)
			}
		})
	}
}

func BenchmarkAcceptDelimiterHeaders(b *testing.B) {
	cases := []struct {
		name   string
		header string
		value  string
	}{
		{"connection-commas", "Connection", strings.Repeat(",", http.DefaultMaxHeaderBytes) + "Upgrade"},
		{"extension-commas", "Sec-WebSocket-Extensions", strings.Repeat(",", http.DefaultMaxHeaderBytes)},
		{"extension-semicolons", "Sec-WebSocket-Extensions", strings.Repeat(";", http.DefaultMaxHeaderBytes)},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
			r.Header.Set("Sec-WebSocket-Version", "13")
			r.Header.Set("Sec-WebSocket-Key", xrand.Base64(16))
			r.Header.Set(tc.header, tc.value)

			errHijack := errors.New("hijack error")
			b.ReportAllocs()
			for b.Loop() {
				w := mockHijacker{
					ResponseWriter: httptest.NewRecorder(),
					hijack: func() (net.Conn, *bufio.ReadWriter, error) {
						return nil, nil, errHijack
					},
				}
				_, err := Accept(w, r, &AcceptOptions{CompressionMode: CompressionNoContextTakeover})
				if !errors.Is(err, errHijack) {
					b.Fatalf("expected hijack error, got %v", err)
				}
			}
		})
	}
}

type mockHijacker struct {
	http.ResponseWriter
	hijack func() (net.Conn, *bufio.ReadWriter, error)
}

var _ http.Hijacker = mockHijacker{}

func (mj mockHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return mj.hijack()
}

type mockUnwrapper struct {
	http.ResponseWriter
	unwrap func() http.ResponseWriter
}

var _ rwUnwrapper = mockUnwrapper{}

func (mu mockUnwrapper) Unwrap() http.ResponseWriter {
	return mu.unwrap()
}
