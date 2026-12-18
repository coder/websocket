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
	"time"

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

func TestReadLimitAtEOF(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		mode    CompressionMode
		payload []byte
	}{
		{"plain", CompressionDisabled, []byte("AB")},
		// Final stored blocks let flate return the last bytes together with EOF.
		{"oneStream", CompressionNoContextTakeover, []byte{1, 2, 0, 0xfd, 0xff, 'A', 'B'}},
		{"twoStreams", CompressionNoContextTakeover, []byte{1, 1, 0, 0xfe, 0xff, 'A', 1, 1, 0, 0xfe, 0xff, 'B'}},
	} {
		for _, limit := range []int64{1, 2} {
			t.Run(fmt.Sprintf("%s/limit=%d", tc.name, limit), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					local, peer := net.Pipe()
					defer peer.Close()
					c := newPipeConn(local, false, tc.mode)
					defer c.CloseNow()
					c.SetReadLimit(limit)

					peerErr := xsync.Go(func() error {
						var buf [8]byte
						h := header{fin: true, masked: true, opcode: opText, rsv1: tc.mode != CompressionDisabled}
						if err := writeTestFrame(bufio.NewWriter(peer), buf[:], h, tc.payload); err != nil {
							return err
						}
						if limit == 1 {
							return readTestCloseFrame(bufio.NewReader(peer), buf[:], StatusMessageTooBig)
						}
						return nil
					})

					_, b, err := c.Read(context.Background())
					if limit == 1 {
						assert.ErrorIs(t, ErrMessageTooBig, err)
						assert.Equal(t, "message prefix", "A", string(b))
					} else {
						assert.Success(t, err)
						assert.Equal(t, "message", "AB", string(b))
					}
					assert.Success(t, <-peerErr)
				})
			})
		}
	}
}

func TestReadMessageCompletion(t *testing.T) {
	t.Parallel()

	for _, encoding := range []struct {
		name    string
		payload []byte
		flate   bool
		split   int
	}{
		{"plain", []byte("Hello"), false, 4},
		// RFC 7692 sections 7.2.3.1 and 7.2.3.4 encode the same message.
		{"deflate", []byte{0xf2, 0x48, 0xcd, 0xc9, 0xc9, 0x07, 0x00}, true, 6},
		{"deflateBFINAL", []byte{0xf3, 0x48, 0xcd, 0xc9, 0xc9, 0x07, 0x00, 0x00}, true, 7},
		// Two stored blocks with BFINAL set, followed by the empty flush header.
		{"deflateTwoStreams", []byte{
			1, 2, 0, 0xfd, 0xff, 'H', 'e',
			1, 3, 0, 0xfc, 0xff, 'l', 'l', 'o', 0,
		}, true, 7},
	} {
		for _, client := range []bool{false, true} {
			for _, reader := range []bool{false, true} {
				name := fmt.Sprintf("%s/client=%t/reader=%t", encoding.name, client, reader)
				t.Run(name, func(t *testing.T) {
					payload := encoding.payload
					first := byte(opText)
					if encoding.flate {
						first |= 0x40
					}
					frame := func(op byte, length int, data []byte) []byte {
						b := []byte{op, byte(length)}
						if !client {
							const key = 0x12345678
							b[1] |= 0x80
							b = binary.LittleEndian.AppendUint32(b, key)
							b = append(b, data...)
							mask(b[6:], key)
							return b
						}
						return append(b, data...)
					}
					split := encoding.split
					remaining := len(payload) - split
					fragment := func(last []byte) []byte {
						return append(frame(first, split, payload[:split]), last...)
					}

					for _, tc := range []struct {
						name     string
						wire     []byte
						complete bool
					}{
						{"missingContinuation", frame(first, len(payload), payload), false},
						{"partialContinuationHeader", fragment([]byte{0x80}), false},
						{"missingPayload", frame(first|0x80, len(payload), nil), false},
						{"partialPayload", frame(first|0x80, len(payload), payload[:split]), false},
						{"missingContinuationPayload", fragment(frame(0x80, remaining, nil)), false},
						{"partialContinuationPayload", fragment(frame(0x80, remaining+1, payload[split:])), false},
						{"complete", frame(first|0x80, len(payload), payload), true},
						{"completeFragmented", fragment(frame(0x80, remaining, payload[split:])), true},
						{"emptyFinalFragment", append(frame(first, len(payload), payload), frame(0x80, 0, nil)...), true},
					} {
						t.Run(tc.name, func(t *testing.T) {
							t.Parallel()
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							local, peer := net.Pipe()
							c := newConn(connConfig{
								rwc: local, client: client,
								br: bufio.NewReader(local), bw: bufio.NewWriter(local),
							})
							if encoding.flate {
								c.copts = CompressionNoContextTakeover.opts()
							}
							defer c.CloseNow()
							defer peer.Close()

							wire := tc.wire
							if tc.complete {
								wire = append(wire, frame(0x80|byte(opBinary), 4, []byte("next"))...)
								wire = append(wire, frame(first|0x80, len(payload), payload)...)
							}
							written := make(chan error, 1)
							go func() {
								_, err := peer.Write(wire)
								peer.Close()
								written <- err
							}()

							read := func() (MessageType, []byte, error) {
								if !reader {
									return c.Read(ctx)
								}
								typ, r, err := c.Reader(ctx)
								if err != nil {
									return typ, nil, err
								}
								b, err := io.ReadAll(r)
								return typ, b, err
							}
							typ, b, err := read()
							if !tc.complete {
								if !errors.Is(err, io.ErrUnexpectedEOF) {
									t.Fatalf("read truncated message %q: got %v, want unexpected EOF", b, err)
								}
								if !encoding.flate && tc.name == "partialPayload" {
									assert.Equal(t, "partial message", "Hell", string(b))
								}
							} else {
								if err != nil || typ != MessageText || string(b) != "Hello" {
									t.Fatalf("read complete message: got %v %q %v", typ, b, err)
								}
								typ, b, err = read()
								if err != nil || typ != MessageBinary || string(b) != "next" {
									t.Fatalf("read following message: got %v %q %v", typ, b, err)
								}
								typ, b, err = read()
								if err != nil || typ != MessageText || string(b) != "Hello" {
									t.Fatalf("read repeated message: got %v %q %v", typ, b, err)
								}
							}
							select {
							case err := <-written:
								if err != nil {
									t.Fatal(err)
								}
							case <-ctx.Done():
								t.Fatal(ctx.Err())
							}
						})
					}
				})
			}
		}
	}
}
