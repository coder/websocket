//go:build !js

package websocket

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/coder/websocket/internal/test/assert"
	"github.com/coder/websocket/internal/xsync"
)

var (
	allCompressionModes = []struct {
		name string
		mode CompressionMode
	}{
		{name: "uncompressed", mode: CompressionDisabled},
		{name: "noContextTakeover", mode: CompressionNoContextTakeover},
		{name: "contextTakeover", mode: CompressionContextTakeover},
	}

	compressedModes = allCompressionModes[1:]
)

func newPipeConn(rwc io.ReadWriteCloser, client bool, mode CompressionMode) *Conn {
	cfg := connConfig{
		rwc:    rwc,
		client: client,
	}
	if mode != CompressionDisabled {
		cfg.copts = mode.opts()
		cfg.flateThreshold = 1
	}
	if client {
		cfg.br = getBufioReader(rwc)
		cfg.bw = getBufioWriter(rwc)
	} else {
		cfg.br = bufio.NewReader(rwc)
		cfg.bw = bufio.NewWriter(rwc)
	}
	return newConn(cfg)
}

func compressMessage(t *testing.T, msg []byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	fw, err := flate.NewWriter(&buf, flate.BestSpeed)
	assert.Success(t, err)
	_, err = fw.Write(msg)
	assert.Success(t, err)
	assert.Success(t, fw.Flush())
	// RFC 7692 section 7.2.1 removes the trailing sync flush marker.
	return buf.Bytes()[:buf.Len()-len(deflateMessageTail)]
}

// writeTestFrame writes a single WebSocket frame. With a zero maskKey,
// masked payloads are written unchanged.
func writeTestFrame(bw *bufio.Writer, hdrBuf []byte, h header, payload []byte) error {
	h.payloadLength = int64(len(payload))
	if err := writeFrameHeader(h, bw, hdrBuf); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := bw.Write(payload); err != nil {
			return err
		}
	}
	return bw.Flush()
}

func readTestCloseFrame(br *bufio.Reader, hdrBuf []byte, want StatusCode) error {
	h, err := readFrameHeader(br, hdrBuf)
	if err != nil {
		return err
	}
	p := make([]byte, h.payloadLength)
	if _, err := io.ReadFull(br, p); err != nil {
		return err
	}
	if h.masked {
		mask(p, h.maskKey)
	}
	if h.opcode != opClose {
		return fmt.Errorf("expected close frame, got opcode %v", h.opcode)
	}
	ce, err := parseClosePayload(p)
	if err != nil {
		return err
	}
	if ce.Code != want {
		return fmt.Errorf("expected close code %v, got %v", want, ce.Code)
	}
	return nil
}

func TestCloseFrameBetweenFragments(t *testing.T) {
	t.Parallel()

	plain := []byte(strings.Repeat("fragment payload ", 64))
	compressed := compressMessage(t, plain)
	closePayload := make([]byte, 2)
	binary.BigEndian.PutUint16(closePayload, uint16(StatusNormalClosure))

	for _, client := range []bool{false, true} {
		role := "server"
		if client {
			role = "client"
		}
		for _, m := range allCompressionModes {
			t.Run(role+"/"+m.name, func(t *testing.T) {
				t.Parallel()
				synctest.Test(t, func(t *testing.T) {
					connSide, peerSide := net.Pipe()
					defer connSide.Close()
					defer peerSide.Close()

					c := newPipeConn(connSide, client, m.mode)
					defer c.CloseNow()

					firstPayload := plain[:len(plain)/2]
					rsv1 := false
					if m.mode != CompressionDisabled {
						firstPayload = compressed[:len(compressed)/2]
						rsv1 = true
					}
					peerMasked := !client

					peerErr := xsync.Go(func() error {
						br := bufio.NewReader(peerSide)
						bw := bufio.NewWriter(peerSide)
						var hdrBuf [8]byte

						if err := writeTestFrame(bw, hdrBuf[:], header{
							fin:    false,
							rsv1:   rsv1,
							opcode: opText,
							masked: peerMasked,
						}, firstPayload); err != nil {
							return err
						}
						if err := writeTestFrame(bw, hdrBuf[:], header{
							fin:    true,
							opcode: opClose,
							masked: peerMasked,
						}, closePayload); err != nil {
							return err
						}
						return readTestCloseFrame(br, hdrBuf[:], StatusNormalClosure)
					})

					_, _, err := c.Read(context.Background())
					assert.Equal(t, "close status", StatusNormalClosure, CloseStatus(err))
					assert.Success(t, <-peerErr)
					assert.Equal(t, "closed", true, c.isClosed())
				})
			})
		}
	}
}

func TestReadAfterEOF(t *testing.T) {
	msg := []byte(strings.Repeat("message body ", 32))
	compressed := compressMessage(t, msg)

	var finalBlock bytes.Buffer
	fw, err := flate.NewWriter(&finalBlock, flate.BestSpeed)
	assert.Success(t, err)
	_, err = fw.Write(msg)
	assert.Success(t, err)
	assert.Success(t, fw.Close())

	const limit = 256
	exact := bytes.Repeat([]byte("a"), limit)
	exactCompressed := compressMessage(t, exact)

	testCases := []struct {
		name    string
		mode    CompressionMode
		payload []byte
		want    []byte
		limit   int64
	}{
		{name: "uncompressed", mode: CompressionDisabled, payload: msg, want: msg},
		{name: "noContextTakeover", mode: CompressionNoContextTakeover, payload: compressed, want: msg},
		{name: "contextTakeover", mode: CompressionContextTakeover, payload: compressed, want: msg},
		{name: "finalBlock", mode: CompressionNoContextTakeover, payload: finalBlock.Bytes(), want: msg},
		{name: "atReadLimit", mode: CompressionNoContextTakeover, payload: exactCompressed, want: exact, limit: limit},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				serverSide, peerSide := net.Pipe()
				defer serverSide.Close()
				defer peerSide.Close()

				c := newPipeConn(serverSide, false, tc.mode)
				defer c.CloseNow()
				if tc.limit > 0 {
					c.SetReadLimit(tc.limit)
				}

				bw := bufio.NewWriter(peerSide)
				var hdrBuf [8]byte
				for range 2 {
					peerErr := xsync.Go(func() error {
						return writeTestFrame(bw, hdrBuf[:], header{
							fin:    true,
							rsv1:   tc.mode != CompressionDisabled,
							opcode: opText,
							masked: true,
						}, tc.payload)
					})

					_, r, err := c.Reader(context.Background())
					assert.Success(t, err)

					got, err := io.ReadAll(r)
					assert.Success(t, err)
					assert.Equal(t, "message", tc.want, got)
					assert.Success(t, <-peerErr)

					buf := make([]byte, 32)
					for range 2 {
						n, err := r.Read(buf)
						assert.Equal(t, "bytes read after EOF", 0, n)
						assert.Equal(t, "error after EOF", io.EOF, err)
					}
				}
			})
		})
	}
}

func TestInvalidClosePayloadBetweenFragments(t *testing.T) {
	t.Parallel()

	plain := []byte(strings.Repeat("fragment payload ", 64))
	compressed := compressMessage(t, plain)

	for _, m := range allCompressionModes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				serverSide, peerSide := net.Pipe()
				defer serverSide.Close()
				defer peerSide.Close()

				c := newPipeConn(serverSide, false, m.mode)
				defer c.CloseNow()

				firstPayload := plain[:len(plain)/2]
				rsv1 := false
				if m.mode != CompressionDisabled {
					firstPayload = compressed[:len(compressed)/2]
					rsv1 = true
				}

				peerErr := xsync.Go(func() error {
					br := bufio.NewReader(peerSide)
					bw := bufio.NewWriter(peerSide)
					var hdrBuf [8]byte

					if err := writeTestFrame(bw, hdrBuf[:], header{
						fin:    false,
						rsv1:   rsv1,
						opcode: opText,
						masked: true,
					}, firstPayload); err != nil {
						return err
					}
					if err := writeTestFrame(bw, hdrBuf[:], header{
						fin:    true,
						opcode: opClose,
						masked: true,
					}, []byte{0x03}); err != nil {
						return err
					}
					return readTestCloseFrame(br, hdrBuf[:], StatusProtocolError)
				})

				_, _, err := c.Read(context.Background())
				assert.Contains(t, err, "received invalid close payload")
				assert.Success(t, <-peerErr)
			})
		})
	}
}

func TestReadLimitCompressed(t *testing.T) {
	t.Parallel()

	const limit = 256
	over := compressMessage(t, bytes.Repeat([]byte("x"), limit*4))

	for _, m := range compressedModes {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				serverSide, peerSide := net.Pipe()
				defer serverSide.Close()
				defer peerSide.Close()

				c := newPipeConn(serverSide, false, m.mode)
				defer c.CloseNow()
				c.SetReadLimit(limit)

				peerErr := xsync.Go(func() error {
					br := bufio.NewReader(peerSide)
					bw := bufio.NewWriter(peerSide)
					var hdrBuf [8]byte

					if err := writeTestFrame(bw, hdrBuf[:], header{
						fin:    true,
						rsv1:   true,
						opcode: opText,
						masked: true,
					}, over); err != nil {
						return err
					}
					return readTestCloseFrame(br, hdrBuf[:], StatusMessageTooBig)
				})

				_, _, err := c.Read(context.Background())
				assert.ErrorIs(t, ErrMessageTooBig, err)
				assert.Success(t, <-peerErr)
			})
		})
	}
}

func TestCloseDuringFragmentedCompressedRead(t *testing.T) {
	t.Parallel()

	compressed := compressMessage(t, []byte(strings.Repeat("fragment payload ", 64)))
	firstFragment := compressed[:len(compressed)/2]
	closePayload := make([]byte, 2)
	binary.BigEndian.PutUint16(closePayload, uint16(StatusNormalClosure))

	for _, m := range compressedModes {
		t.Run(m.name+"/concurrentClose", func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				serverSide, peerSide := net.Pipe()
				defer serverSide.Close()
				defer peerSide.Close()

				c := newPipeConn(serverSide, false, m.mode)
				defer c.CloseNow()

				readErr := xsync.Go(func() error {
					_, _, err := c.Read(context.Background())
					return err
				})

				bw := bufio.NewWriter(peerSide)
				var hdrBuf [8]byte
				assert.Success(t, writeTestFrame(bw, hdrBuf[:], header{
					fin:    false,
					rsv1:   true,
					opcode: opText,
					masked: true,
				}, firstFragment))
				synctest.Wait()

				// Start local Close and wait for it to block writing its close frame
				// before the peer sends its own close frame.
				localCloseErr := xsync.Go(func() error {
					return c.Close(StatusNormalClosure, "bye")
				})
				synctest.Wait()

				peerErr := xsync.Go(func() error {
					if err := writeTestFrame(bw, hdrBuf[:], header{
						fin:    true,
						opcode: opClose,
						masked: true,
					}, closePayload); err != nil {
						return err
					}
					synctest.Wait()

					br := bufio.NewReader(peerSide)
					var peerHdr [8]byte
					return readTestCloseFrame(br, peerHdr[:], StatusNormalClosure)
				})

				rErr := <-readErr
				assert.Success(t, <-localCloseErr)
				assert.Success(t, <-peerErr)
				assert.Equal(t, "close status", StatusNormalClosure, CloseStatus(rErr))
				assert.Equal(t, "closed", true, c.isClosed())
			})
		})

		t.Run(m.name+"/cancelContext", func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				serverSide, peerSide := net.Pipe()
				defer serverSide.Close()
				defer peerSide.Close()

				c := newPipeConn(serverSide, false, m.mode)
				defer c.CloseNow()

				readCtx, cancel := context.WithCancel(context.Background())
				defer cancel()

				readErr := xsync.Go(func() error {
					_, _, err := c.Read(readCtx)
					return err
				})

				bw := bufio.NewWriter(peerSide)
				var hdrBuf [8]byte
				assert.Success(t, writeTestFrame(bw, hdrBuf[:], header{
					fin:    false,
					rsv1:   true,
					opcode: opText,
					masked: true,
				}, firstFragment))
				synctest.Wait()

				cancel()

				err := <-readErr
				if !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed) {
					t.Fatalf("expected context.Canceled or net.ErrClosed, got %v", err)
				}
				synctest.Wait()
				assert.Equal(t, "closed", true, c.isClosed())
			})
		})
	}
}

func TestCloseDuringReadError(t *testing.T) {
	t.Parallel()

	closePayload := func(code StatusCode) []byte {
		p := make([]byte, 2)
		binary.BigEndian.PutUint16(p, uint16(code))
		return p
	}

	assertPeerEOF := func(t *testing.T, br *bufio.Reader) {
		t.Helper()
		_, err := br.ReadByte()
		assert.ErrorIs(t, io.EOF, err)
	}

	t.Run("protocolError/closeSentFirst", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			serverSide, peerSide := net.Pipe()
			defer serverSide.Close()
			defer peerSide.Close()

			c := newPipeConn(serverSide, false, CompressionDisabled)
			defer c.CloseNow()

			readErr := xsync.Go(func() error {
				_, _, err := c.Read(context.Background())
				return err
			})
			synctest.Wait()

			closeErr := xsync.Go(func() error {
				return c.Close(StatusNormalClosure, "bye")
			})

			br := bufio.NewReader(peerSide)
			bw := bufio.NewWriter(peerSide)
			var hdrBuf [8]byte

			assert.Success(t, readTestCloseFrame(br, hdrBuf[:], StatusNormalClosure))
			// Wait for Close to send its close frame and block on readMu.
			synctest.Wait()

			// Opcode 3 is a reserved non-control opcode (RFC 6455 section 5.2).
			assert.Success(t, writeTestFrame(bw, hdrBuf[:], header{
				fin:    true,
				opcode: opcode(3),
				masked: true,
			}, nil))
			assert.Contains(t, <-readErr, "received unknown opcode")
			// Wait for Close to block on the peer's close frame.
			synctest.Wait()

			assert.Success(t, writeTestFrame(bw, hdrBuf[:], header{
				fin:    true,
				opcode: opClose,
				masked: true,
			}, closePayload(StatusNormalClosure)))
			assert.Success(t, <-closeErr)
			assertPeerEOF(t, br)
		})
	})

	t.Run("protocolError/errorCloseBlocked", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			serverSide, peerSide := net.Pipe()
			defer serverSide.Close()
			defer peerSide.Close()

			c := newPipeConn(serverSide, false, CompressionDisabled)
			defer c.CloseNow()

			readErr := xsync.Go(func() error {
				_, _, err := c.Read(context.Background())
				return err
			})
			synctest.Wait()

			br := bufio.NewReader(peerSide)
			bw := bufio.NewWriter(peerSide)
			var hdrBuf [8]byte

			// Opcode 3 is a reserved non-control opcode (RFC 6455 section 5.2).
			assert.Success(t, writeTestFrame(bw, hdrBuf[:], header{
				fin:    true,
				opcode: opcode(3),
				masked: true,
			}, nil))
			// Wait for the read's deferred close frame write to block on the pipe.
			synctest.Wait()

			closeErr := xsync.Go(func() error {
				return c.Close(StatusNormalClosure, "bye")
			})
			// Wait for Close to block on writeFrameMu behind the read's close write.
			synctest.Wait()

			assert.Success(t, readTestCloseFrame(br, hdrBuf[:], StatusProtocolError))
			assert.Contains(t, <-readErr, "received unknown opcode")
			// Wait for Close to block on the peer's close frame.
			synctest.Wait()

			assert.Success(t, writeTestFrame(bw, hdrBuf[:], header{
				fin:    true,
				opcode: opClose,
				masked: true,
			}, closePayload(StatusProtocolError)))
			assert.Equal(t, "close status", StatusProtocolError, CloseStatus(<-closeErr))
			assertPeerEOF(t, br)
		})
	})

	t.Run("readLimit/errorCloseBlocked", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			serverSide, peerSide := net.Pipe()
			defer serverSide.Close()
			defer peerSide.Close()

			c := newPipeConn(serverSide, false, CompressionDisabled)
			defer c.CloseNow()
			c.SetReadLimit(16)

			readErr := xsync.Go(func() error {
				_, _, err := c.Read(context.Background())
				return err
			})
			synctest.Wait()

			br := bufio.NewReader(peerSide)
			bw := bufio.NewWriter(peerSide)
			var hdrBuf [8]byte

			assert.Success(t, writeTestFrame(bw, hdrBuf[:], header{
				fin:    true,
				opcode: opText,
				masked: true,
			}, bytes.Repeat([]byte("x"), 64)))
			// Wait for the read's deferred close frame write to block on the pipe.
			synctest.Wait()

			closeErr := xsync.Go(func() error {
				return c.Close(StatusNormalClosure, "bye")
			})
			// Wait for Close to block on writeFrameMu behind the read's close write.
			synctest.Wait()

			assert.Success(t, readTestCloseFrame(br, hdrBuf[:], StatusMessageTooBig))
			assert.ErrorIs(t, ErrMessageTooBig, <-readErr)
			// Wait for Close to discard unread payload and wait for peer close.
			synctest.Wait()

			assert.Success(t, writeTestFrame(bw, hdrBuf[:], header{
				fin:    true,
				opcode: opClose,
				masked: true,
			}, closePayload(StatusMessageTooBig)))
			assert.Equal(t, "close status", StatusMessageTooBig, CloseStatus(<-closeErr))
			assertPeerEOF(t, br)
		})
	})
}

// TestServerFailsConnectionOnUnmaskedFrame checks that a server fails the
// connection with StatusProtocolError when a client sends an unmasked frame,
// as RFC 6455 section 5.1 requires, instead of only returning an error to
// the reader and leaving the peer without a close frame.
func TestServerFailsConnectionOnUnmaskedFrame(t *testing.T) {
	t.Parallel()

	for _, opcode := range []opcode{opText, opPing, opContinuation} {
		t.Run(opcode.String(), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				serverSide, peerSide := net.Pipe()
				defer serverSide.Close()
				defer peerSide.Close()

				c := newPipeConn(serverSide, false, CompressionDisabled)
				defer c.CloseNow()

				readErr := xsync.Go(func() error {
					_, _, err := c.Read(context.Background())
					return err
				})

				br := bufio.NewReader(peerSide)
				bw := bufio.NewWriter(peerSide)
				var hdrBuf [8]byte

				assert.Success(t, writeTestFrame(bw, hdrBuf[:], header{
					fin:    true,
					opcode: opcode,
				}, nil))
				assert.Success(t, readTestCloseFrame(br, hdrBuf[:], StatusProtocolError))
				assert.Contains(t, <-readErr, "received unmasked frame from client")
			})
		})
	}
}
