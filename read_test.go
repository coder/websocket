//go:build !js

package websocket

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/coder/websocket/internal/test/assert"
	"github.com/coder/websocket/internal/xsync"
)

// TestClientRejectsMaskedFrame checks that a client fails the connection with
// StatusProtocolError when the server masks a frame, as RFC 6455 section 5.1
// requires, and still reads unmasked frames.
func TestClientRejectsMaskedFrame(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		masked bool
	}{
		{name: "unmasked", masked: false},
		{name: "masked", masked: true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			clientSide, serverSide := net.Pipe()
			defer clientSide.Close()
			defer serverSide.Close()

			c := newConn(connConfig{
				rwc:    clientSide,
				client: true,
				br:     bufio.NewReader(clientSide),
				bw:     bufio.NewWriter(clientSide),
			})
			defer c.CloseNow()

			const msg = "hello"
			peerErr := xsync.Go(func() error {
				br := bufio.NewReader(serverSide)
				bw := bufio.NewWriter(serverSide)
				buf := make([]byte, 8)

				p := []byte(msg)
				h := header{fin: true, opcode: opText, payloadLength: int64(len(p))}
				if tc.masked {
					h.masked = true
					h.maskKey = 0x01020304
					mask(p, h.maskKey)
				}
				err := writeFrameHeader(h, bw, buf)
				if err != nil {
					return err
				}
				_, err = bw.Write(p)
				if err != nil {
					return err
				}
				err = bw.Flush()
				if err != nil {
					return err
				}
				if !tc.masked {
					return nil
				}

				h, err = readFrameHeader(br, buf)
				if err != nil {
					return err
				}
				if h.opcode != opClose || h.payloadLength < 2 {
					return fmt.Errorf("expected close frame, got opcode %v with length %v", h.opcode, h.payloadLength)
				}
				code := make([]byte, 2)
				_, err = io.ReadFull(br, code)
				if err != nil {
					return err
				}
				if h.masked {
					mask(code, h.maskKey)
				}
				if got := StatusCode(binary.BigEndian.Uint16(code)); got != StatusProtocolError {
					return fmt.Errorf("expected close status %v, got %v", StatusProtocolError, got)
				}
				return nil
			})

			typ, p, err := c.Read(ctx)
			if tc.masked {
				if err == nil {
					// Unblock the peer waiting for the close frame.
					c.CloseNow()
					t.Fatalf("expected error, read %v message %q", typ, p)
				}
			} else {
				assert.Success(t, err)
				assert.Equal(t, "message type", MessageText, typ)
				assert.Equal(t, "message", msg, string(p))
			}
			assert.Success(t, <-peerErr)
		})
	}
}
