//go:build !js

package websocket

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket/internal/test/assert"
	"github.com/coder/websocket/internal/xsync"
)

func TestCloseError(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		ce      CloseError
		want    CloseError
		success bool
	}{
		{
			name: "normal",
			ce: CloseError{
				Code:   StatusNormalClosure,
				Reason: strings.Repeat("x", maxCloseReason),
			},
			want: CloseError{
				Code:   StatusNormalClosure,
				Reason: strings.Repeat("x", maxCloseReason),
			},
			success: true,
		},
		{
			name: "bigReason",
			ce: CloseError{
				Code:   StatusNormalClosure,
				Reason: strings.Repeat("x", maxCloseReason+1),
			},
			want: CloseError{
				Code:   StatusNormalClosure,
				Reason: strings.Repeat("x", maxCloseReason),
			},
			success: false,
		},
		{
			name: "bigCode",
			ce: CloseError{
				Code:   math.MaxUint16,
				Reason: strings.Repeat("x", maxCloseReason),
			},
			want:    CloseError{Code: StatusInternalError},
			success: false,
		},
		{
			name: "noStatus",
			ce: CloseError{
				Code:   StatusNoStatusRcvd,
				Reason: "dropped",
			},
			want:    CloseError{Code: StatusNoStatusRcvd},
			success: true,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ce, err := wireCloseError(tc.ce.Code, tc.ce.Reason)
			if tc.success {
				assert.Success(t, err)
			} else {
				assert.Error(t, err)
			}
			assert.Equal(t, "wire close error", tc.want, ce)
		})
	}

	t.Run("Error", func(t *testing.T) {
		exp := `status = StatusInternalError and reason = "meow"`
		act := CloseError{
			Code:   StatusInternalError,
			Reason: "meow",
		}.Error()
		assert.Equal(t, "CloseError.Error()", exp, act)
	})
}

func Test_wireCloseReason(t *testing.T) {
	t.Parallel()

	ascii := strings.Repeat("x", maxCloseReason)
	testCases := []struct {
		name          string
		reason        string
		want          string
		wantErrSuffix string
	}{
		{name: "empty", reason: "", want: ""},
		{name: "max", reason: ascii, want: ascii},
		{name: "maxPlusOne", reason: ascii + "x", want: ascii, wantErrSuffix: "from 124 to 123 bytes"},
		{name: "twoByteFits", reason: ascii[:121] + "é", want: ascii[:121] + "é"},
		{name: "twoByteSplit", reason: ascii[:122] + "é", want: ascii[:122], wantErrSuffix: "from 124 to 122 bytes"},
		{name: "threeByteAligned", reason: strings.Repeat("€", 42), want: strings.Repeat("€", 41), wantErrSuffix: "from 126 to 123 bytes"},
		{name: "threeByteSplit", reason: ascii[:122] + "€", want: ascii[:122], wantErrSuffix: "from 125 to 122 bytes"},
		{name: "fourByteSplit", reason: strings.Repeat("😀", 31), want: strings.Repeat("😀", 30), wantErrSuffix: "from 124 to 120 bytes"},
		{name: "replacementCharSplit", reason: ascii[:122] + "\uFFFD", want: ascii[:122], wantErrSuffix: "from 125 to 122 bytes"},
		{name: "invalidByte", reason: "a\x80b", want: "a\uFFFDb"},
		{name: "invalidRun", reason: "a\x80\x80\xffb", want: "a\uFFFDb"},
		{name: "incompleteRune", reason: "a\xe2\x82", want: "a\uFFFD"},
		{name: "invalidRunOverMax", reason: strings.Repeat("\x80", 200), want: "\uFFFD"},
		{name: "growthFromMax", reason: ascii[:122] + "\x80", want: ascii[:122], wantErrSuffix: "from 125 to 122 bytes after replacing invalid UTF-8"},
		{name: "growthIsolated", reason: strings.Repeat("\x80x", 61), want: strings.Repeat("\uFFFDx", 30) + "\uFFFD", wantErrSuffix: "from 244 to 123 bytes after replacing invalid UTF-8"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := wireCloseReason(tc.reason)
			assert.Equal(t, "reason", tc.want, got)
			if tc.wantErrSuffix == "" {
				assert.Success(t, err)
			} else {
				assert.ErrorIs(t, ErrCloseReasonTruncated, err)
				assert.Equal(t, "error", "websocket: close reason truncated "+tc.wantErrSuffix, err.Error())
			}
			if !utf8.ValidString(got) || len(got) > maxCloseReason {
				t.Fatalf("reason %q is not valid UTF-8 within %d bytes", got, maxCloseReason)
			}
		})
	}
}

func Test_parseClosePayload(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		p       []byte
		success bool
		ce      CloseError
		err     string
	}{
		{
			name:    "normal",
			p:       append([]byte{0x3, 0xE8}, []byte("hello")...),
			success: true,
			ce: CloseError{
				Code:   StatusNormalClosure,
				Reason: "hello",
			},
		},
		{
			name:    "nothing",
			success: true,
			ce: CloseError{
				Code: StatusNoStatusRcvd,
			},
		},
		{
			name:    "oneByte",
			p:       []byte{0},
			success: false,
		},
		{
			name:    "badStatusCode",
			p:       []byte{0x17, 0x70},
			success: false,
			err:     "invalid close status code StatusCode(6000)",
		},
		{
			name:    "noStatusCode",
			p:       []byte{0x03, 0xED},
			success: false,
			err:     "invalid close status code StatusNoStatusRcvd",
		},
		{
			name:    "invalidUTF8Reason",
			p:       []byte{0x03, 0xE8, 0xFF, 'a'},
			success: true,
			ce:      CloseError{Code: StatusNormalClosure, Reason: "\uFFFDa"},
		},
		{
			// Each "\xFFa" becomes 4 bytes, so the reason is truncated.
			name:    "invalidUTF8ReasonTooLong",
			p:       append([]byte{0x03, 0xE8}, strings.Repeat("\xFFa", 61)+"a"...),
			success: true,
			ce:      CloseError{Code: StatusNormalClosure, Reason: strings.Repeat("\uFFFDa", 30) + "\uFFFD"},
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ce, err := parseClosePayload(tc.p)
			if tc.success {
				assert.Success(t, err)
				assert.Equal(t, "close payload", tc.ce, ce)
			} else {
				assert.Error(t, err)
				if tc.err != "" {
					assert.Equal(t, "error", tc.err, err.Error())
				}
			}
		})
	}
}

func Test_validWireCloseCode(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name  string
		code  StatusCode
		valid bool
	}{
		{
			name:  "normal",
			code:  StatusNormalClosure,
			valid: true,
		},
		{
			name:  "noStatus",
			code:  StatusNoStatusRcvd,
			valid: false,
		},
		{
			name:  "3000",
			code:  3000,
			valid: true,
		},
		{
			name:  "4999",
			code:  4999,
			valid: true,
		},
		{
			name:  "unknown",
			code:  5000,
			valid: false,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			act := validWireCloseCode(tc.code)
			assert.Equal(t, "wire close code", tc.valid, act)
		})
	}
}

func TestCloseStatus(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		in   error
		exp  StatusCode
	}{
		{
			name: "nil",
			in:   nil,
			exp:  -1,
		},
		{
			name: "io.EOF",
			in:   io.EOF,
			exp:  -1,
		},
		{
			name: "StatusInternalError",
			in: CloseError{
				Code: StatusInternalError,
			},
			exp: StatusInternalError,
		},
	}

	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			act := CloseStatus(tc.in)
			assert.Equal(t, "close status", tc.exp, act)
		})
	}
}

func TestCloseAnswersPingBeforePeerClose(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		read func(c *Conn) <-chan error
	}{
		{name: "closeOnly"},
		{name: "closeRead", read: func(c *Conn) <-chan error {
			c.CloseRead(context.Background())
			return nil
		}},
		{name: "read", read: func(c *Conn) <-chan error {
			return xsync.Go(func() error {
				_, _, err := c.Read(context.Background())
				return err
			})
		}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				serverSide, peerSide := net.Pipe()
				defer serverSide.Close()
				defer peerSide.Close()

				c := newConn(connConfig{
					rwc: serverSide,
					br:  bufio.NewReader(serverSide),
					bw:  bufio.NewWriter(serverSide),
				})
				defer c.CloseNow()

				var readErr <-chan error
				if tc.read != nil {
					readErr = tc.read(c)
					// Let the reader take the read lock before Close runs so Close
					// does not read the ping itself.
					synctest.Wait()
				}

				peerErr := xsync.Go(func() error {
					br := bufio.NewReader(peerSide)
					bw := bufio.NewWriter(peerSide)
					buf := make([]byte, 8)

					readFrame := func() (header, []byte, error) {
						h, err := readFrameHeader(br, buf)
						if err != nil {
							return h, nil, err
						}
						p := make([]byte, h.payloadLength)
						_, err = io.ReadFull(br, p)
						return h, p, err
					}
					writeFrame := func(op opcode, p []byte) error {
						// The server Conn rejects unmasked frames. A zero
						// mask key leaves p unchanged.
						h := header{fin: true, opcode: op, payloadLength: int64(len(p)), masked: true}
						err := writeFrameHeader(h, bw, buf)
						if err != nil {
							return err
						}
						_, err = bw.Write(p)
						if err != nil {
							return err
						}
						return bw.Flush()
					}

					h, _, err := readFrame()
					if err != nil {
						return err
					}
					if h.opcode != opClose {
						return fmt.Errorf("expected close frame, got opcode %v", h.opcode)
					}

					err = writeFrame(opPing, []byte("hi"))
					if err != nil {
						return err
					}
					h, p, err := readFrame()
					if err != nil {
						return err
					}
					if h.opcode != opPong || string(p) != "hi" {
						return fmt.Errorf("expected pong with payload %q, got opcode %v with %q", "hi", h.opcode, p)
					}

					closePayload := make([]byte, 2)
					binary.BigEndian.PutUint16(closePayload, uint16(StatusNormalClosure))
					return writeFrame(opClose, closePayload)
				})

				assert.Success(t, c.Close(StatusNormalClosure, ""))
				assert.Success(t, <-peerErr)
				if readErr != nil {
					assert.Equal(t, "read close status", StatusNormalClosure, CloseStatus(<-readErr))
				}
			})
		})
	}
}

func TestCloseDiscardTimeout(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name        string
		beforeClose bool
	}{
		// Discards the unread payload of the message's current frame.
		{name: "unreadMessage", beforeClose: true},
		// Discards a data frame received after sending the close frame.
		{name: "messageDuringClose", beforeClose: false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				connSide, peerSide := net.Pipe()
				defer connSide.Close()
				defer peerSide.Close()

				c := newConn(connConfig{
					rwc:    connSide,
					client: true,
					br:     bufio.NewReader(connSide),
					bw:     bufio.NewWriter(connSide),
				})
				defer c.CloseNow()

				peerReader := bufio.NewReader(peerSide)
				peerWriter := bufio.NewWriter(peerSide)
				buf := make([]byte, 8)

				// Write fewer payload bytes than the header declares so the
				// discard read blocks waiting for the rest.
				writePartialFrame := func() error {
					h := header{fin: true, opcode: opBinary, payloadLength: 5}
					err := writeFrameHeader(h, peerWriter, buf)
					if err != nil {
						return err
					}
					_, err = peerWriter.WriteString("ab")
					if err != nil {
						return err
					}
					return peerWriter.Flush()
				}

				if tc.beforeClose {
					writeErr := xsync.Go(writePartialFrame)
					_, _, err := c.Reader(context.Background())
					assert.Success(t, err)
					assert.Success(t, <-writeErr)
				}

				closeErr := xsync.Go(func() error {
					return c.Close(StatusNormalClosure, "")
				})
				h, err := readFrameHeader(peerReader, buf)
				assert.Success(t, err)
				assert.Equal(t, "opcode", opClose, h.opcode)
				_, err = io.CopyN(io.Discard, peerReader, h.payloadLength)
				assert.Success(t, err)

				if !tc.beforeClose {
					assert.Success(t, writePartialFrame())
				}

				// Advance the bubble clock by Close's 5s wait; once all
				// goroutines are durably blocked, Close must have returned
				// instead of staying blocked on the discard read.
				time.Sleep(5 * time.Second)
				synctest.Wait()
				select {
				case err := <-closeErr:
					assert.ErrorIs(t, context.DeadlineExceeded, err)
				default:
					t.Fatal("Close has not returned after 5s")
				}
			})
		})
	}
}
