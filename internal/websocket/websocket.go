// Package websocket is the RFC 6455 server handshake and framing that every
// WebSocket endpoint of the simulator shares. An endpoint authenticates the
// request first and decides which frames it accepts; extensions are never
// negotiated, so a frame with a reserved bit is refused.
package websocket

import (
	"bufio"
	"crypto/sha1" // RFC 6455 handshake, not credential hashing.
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Opcodes of RFC 6455 section 5.2.
const (
	Continuation byte = 0
	Text         byte = 1
	Binary       byte = 2
	Close        byte = 8
	Ping         byte = 9
	Pong         byte = 10
)

// ReadFrame refuses a frame before it reads the payload.
var (
	ErrTooLong  = errors.New("frame limit")
	ErrProtocol = errors.New("invalid WebSocket frame") // answered with status 1002
)

// Requested reports whether r asks for a WebSocket upgrade, valid or not.
func Requested(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// Offers reports whether the client offers the subprotocol.
func Offers(r *http.Request, protocol string) bool {
	return listed(strings.Join(r.Header.Values("Sec-WebSocket-Protocol"), ","), protocol)
}

func listed(list, name string) bool {
	for _, item := range strings.Split(list, ",") {
		if strings.EqualFold(strings.TrimSpace(item), name) {
			return true
		}
	}
	return false
}

// Check returns why r is not an unambiguous version 13 upgrade, or nil.
func Check(r *http.Request) error {
	for _, name := range []string{"Connection", "Upgrade", "Sec-WebSocket-Key", "Sec-WebSocket-Version"} {
		if len(r.Header.Values(name)) != 1 {
			return errors.New("ambiguous WebSocket upgrade")
		}
	}
	key, err := base64.StdEncoding.DecodeString(r.Header.Get("Sec-WebSocket-Key"))
	if r.Method != http.MethodGet || !listed(r.Header.Get("Connection"), "upgrade") || !Requested(r) || r.Header.Get("Sec-WebSocket-Version") != "13" || err != nil || len(key) != 16 {
		return errors.New("unsupported WebSocket upgrade")
	}
	return nil
}

// Accept takes over the connection of a request that Check accepted and
// answers with the selected subprotocol, if any, within the time given. An
// error leaves nothing to answer: the connection is closed, or w cannot be
// taken over.
func Accept(w http.ResponseWriter, r *http.Request, protocol string, within time.Duration) (net.Conn, *bufio.Reader, error) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, nil, err
	}
	sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	answer := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n"
	if protocol != "" {
		answer += "Sec-WebSocket-Protocol: " + protocol + "\r\n"
	}
	if err = conn.SetWriteDeadline(time.Now().Add(within)); err == nil {
		if _, err = rw.WriteString(answer + "\r\n"); err == nil {
			err = rw.Flush()
		}
	}
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, rw.Reader, nil
}

// Frame is one unmasked client frame. A message ends with its Final frame.
type Frame struct {
	Final bool
	Op    byte
	Data  []byte
}

// ReadFrame reads one masked client frame of at most limit payload bytes, or
// 125 for a control frame.
func ReadFrame(r io.Reader, limit int) (Frame, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return Frame{}, err
	}
	frame := Frame{Final: header[0]&0x80 != 0, Op: header[0] & 15}
	if header[0]&0x70 != 0 || header[1]&0x80 == 0 || frame.Op >= Close && !frame.Final {
		return Frame{}, ErrProtocol
	}
	size, smallest := uint64(header[1]&127), uint64(0)
	var length [8]byte
	extended := length[8:]
	switch size {
	case 126:
		extended, smallest = length[6:], 126
	case 127:
		extended, smallest = length[:], 1<<16
	}
	if len(extended) > 0 {
		if _, err := io.ReadFull(r, extended); err != nil {
			return Frame{}, err
		}
		if size = binary.BigEndian.Uint64(length[:]); size < smallest {
			return Frame{}, ErrProtocol
		}
	}
	if size > uint64(limit) || frame.Op >= Close && size > 125 {
		return Frame{}, ErrTooLong
	}
	var mask [4]byte
	if _, err := io.ReadFull(r, mask[:]); err != nil {
		return Frame{}, err
	}
	frame.Data = make([]byte, size)
	if _, err := io.ReadFull(r, frame.Data); err != nil {
		return Frame{}, err
	}
	for i := range frame.Data {
		frame.Data[i] ^= mask[i%4]
	}
	return frame, nil
}

// WriteFrame writes one final server frame. The caller serializes writers and
// sets the write deadline.
func WriteFrame(w io.Writer, op byte, data []byte) error {
	header := []byte{0x80 | op, byte(len(data))}
	switch {
	case len(data) >= 1<<16:
		header = binary.BigEndian.AppendUint64([]byte{0x80 | op, 127}, uint64(len(data)))
	case len(data) >= 126:
		header = binary.BigEndian.AppendUint16([]byte{0x80 | op, 126}, uint16(len(data)))
	}
	payload := append(header, data...)
	for len(payload) > 0 {
		n, err := w.Write(payload)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		payload = payload[n:]
	}
	return nil
}
