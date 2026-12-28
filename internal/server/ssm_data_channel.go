package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/websocket"
)

// This is the protocol of the data channel between Session Manager and a client such
// as session-manager-plugin. AWS publishes it as the source of that client:
// https://github.com/aws/session-manager-plugin/tree/51c5a46755fc4c41e13e7fe30e0cc94008973c24/src
const (
	sessionInput       = "input_stream_data"
	sessionOutput      = "output_stream_data"
	sessionAcknowledge = "acknowledge"
	sessionClosed      = "channel_closed"
)

// Kinds of payload in sessionInput and sessionOutput.
const (
	payloadText              uint32 = 1
	payloadSize              uint32 = 3
	payloadHandshakeRequest  uint32 = 5
	payloadHandshakeResponse uint32 = 6
	payloadHandshakeComplete uint32 = 7
)

const (
	sessionResend     = 200 * time.Millisecond // doubles up to sessionResendLast
	sessionResendLast = 10 * time.Second
)

var errDataChannel = errors.New("invalid data channel message")

// sessionMessage is one binary message:
//
//	header length 4 | type 32 | schema version 4 | created 8 | sequence 8 | flags 8 |
//	message ID 16, its second half first | SHA-256 of the payload 32 | payload type 4 |
//	payload length 4 | payload
type sessionMessage struct {
	kind        string
	sequence    int64
	flags       uint64
	id          [16]byte
	payloadType uint32
	payload     []byte
}

const sessionHeader = 116 // up to the payload length

func newSessionMessage(kind string, sequence int64, payloadType uint32, payload []byte) sessionMessage {
	m := sessionMessage{kind: kind, sequence: sequence, payloadType: payloadType, payload: payload}
	_, _ = rand.Read(m.id[:])
	m.id[6], m.id[8] = m.id[6]&15|0x40, m.id[8]&0x3f|0x80
	return m
}

func (m sessionMessage) messageID() string {
	text := hex.EncodeToString(m.id[:])
	return strings.Join([]string{text[:8], text[8:12], text[12:16], text[16:20], text[20:]}, "-")
}

func (m sessionMessage) encode() []byte {
	digest := sha256.Sum256(m.payload)
	b := binary.BigEndian.AppendUint32(make([]byte, 0, sessionHeader+4+len(m.payload)), sessionHeader)
	b = append(b, m.kind+strings.Repeat(" ", 32-len(m.kind))...)
	b = binary.BigEndian.AppendUint32(b, 1)
	b = binary.BigEndian.AppendUint64(b, uint64(time.Now().UnixMilli()))
	b = binary.BigEndian.AppendUint64(b, uint64(m.sequence))
	b = binary.BigEndian.AppendUint64(b, m.flags)
	b = append(append(b, m.id[8:]...), m.id[:8]...)
	b = append(b, digest[:]...)
	b = binary.BigEndian.AppendUint32(b, m.payloadType)
	b = binary.BigEndian.AppendUint32(b, uint32(len(m.payload)))
	return append(b, m.payload...)
}

func decodeSessionMessage(b []byte) (m sessionMessage, err error) {
	if len(b) < sessionHeader+4 || binary.BigEndian.Uint32(b) != sessionHeader || int64(binary.BigEndian.Uint32(b[sessionHeader:])) != int64(len(b)-sessionHeader-4) {
		return m, errDataChannel
	}
	m.kind = strings.Trim(string(b[4:36]), " \x00")
	m.sequence = int64(binary.BigEndian.Uint64(b[48:]))
	m.flags = binary.BigEndian.Uint64(b[56:])
	copy(m.id[8:], b[64:72])
	copy(m.id[:8], b[72:80])
	m.payloadType = binary.BigEndian.Uint32(b[112:])
	m.payload = b[sessionHeader+4:]
	if digest := sha256.Sum256(m.payload); !bytes.Equal(digest[:], b[80:112]) {
		return m, errDataChannel
	}
	return m, nil
}

// serveDataChannel connects an SDK client whose signature is verified already.
func (h terminalHandler) serveDataChannel(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, aws.DataChannelPath)
	if h.store == nil || r.Header.Get("Authorization") == "" || r.Header.Get("Origin") != "" {
		http.Error(w, "A signed Session Manager client is required.", http.StatusForbidden)
		return
	}
	client := &dataChannel{id: id, confirmed: make(chan struct{}, 1), listening: make(chan struct{})}
	joined := h.converse(w, r, func(wire *terminalWire) terminalDialect {
		client.wire, wire.binary = wire, true
		return client
	}, func(ctx context.Context, first terminalOpening) (terminalPeer, error) {
		channel, err := h.store.OpenDataChannel(r.WithContext(ctx), id, first.Token)
		if err != nil {
			return nil, err
		}
		stream := channel.Stream()
		select { // The connection before this one ends when the client resumes the session.
		case stream.Held <- struct{}{}:
			client.stream = stream
			return channel, nil
		case <-time.After(5 * time.Second):
			_ = channel.Close()
			return nil, errDataChannel
		}
	})
	if joined && client.stream != nil {
		<-client.stream.Held
	}
}

// dataChannel is the dialect of session-manager-plugin.
type dataChannel struct {
	wire      *terminalWire
	id        string
	stream    *aws.SSMDataStream
	resumed   bool
	oldest    int64         // the first output of the shell that was pending after a resume
	answer    []byte        // confirms the message that is being handled
	listening chan struct{} // closed once the client can show output
	heard     bool          // listening is closed
	active    atomic.Int64  // when the client last sent input
	last      atomic.Int64  // the newest number confirmed on this connection, plus one
	confirmed chan struct{} // has a value after each change of last
}

// sessionPending is how many messages a session keeps for its client. Only a client whose
// connections all break before it confirms anything needs more than a few.
const sessionPending = 100

func (c *dataChannel) opening() (first terminalOpening, err error) {
	raw, err := c.wire.receive()
	if err != nil {
		return first, err
	}
	var input struct{ MessageSchemaVersion, RequestId, TokenValue, ClientId, ClientVersion string }
	if err = decodeTerminal(raw, &input); err != nil || input.MessageSchemaVersion != "1.0" {
		return first, errDataChannel
	}
	return terminalOpening{Token: input.TokenValue}, nil
}

// number makes the next message of the output, which stays pending until the client
// has confirmed it, also on the next connection.
func (c *dataChannel) number(payloadType uint32, payload []byte) {
	c.stream.Pending = append(c.stream.Pending, newSessionMessage(sessionOutput, c.stream.Sent, payloadType, payload).encode())
	c.stream.Sent++
}

func (c *dataChannel) sendPending() error {
	for _, raw := range c.stream.Pending {
		if err := c.wire.sendFrame(websocket.Binary, raw); err != nil {
			return err
		}
	}
	return nil
}

func (c *dataChannel) ready(context.Context, terminalPeer) error {
	if c.stream.Greeted {
		if len(c.stream.Pending) >= sessionPending {
			return errDataChannel
		}
		c.resumed, c.oldest = true, max(c.stream.Sent-int64(len(c.stream.Pending)), 2)
		// The size follows the answer to the handshake. A second output follows the
		// confirmation of the first.
		if c.stream.Received > 1 || c.stream.Sent > 3 {
			c.hear()
		}
		return c.sendPending()
	}
	started := time.Now()
	request, _ := json.Marshal(map[string]any{"AgentVersion": "", "RequestedClientActions": []any{
		map[string]any{"ActionType": "SessionType", "ActionParameters": map[string]any{"SessionType": "Standard_Stream", "Properties": nil}}}})
	if len(c.stream.Pending) == 0 { // Otherwise an earlier connection has ended here.
		c.number(payloadHandshakeRequest, request)
	}
	if err := c.sendPending(); err != nil {
		return err
	}
	message, err := c.message()
	if err != nil {
		return err
	}
	var response struct {
		ProcessedClientActions []struct{ ActionStatus int }
	}
	if message.payloadType != payloadHandshakeResponse || json.Unmarshal(message.payload, &response) != nil || len(response.ProcessedClientActions) != 1 || response.ProcessedClientActions[0].ActionStatus != 1 {
		return errDataChannel
	}
	complete, _ := json.Marshal(map[string]any{"HandshakeTimeToComplete": time.Since(started), "CustomerMessage": ""})
	c.stream.Greeted, c.stream.Pending = true, nil
	c.number(payloadHandshakeComplete, complete)
	if err = c.handled(); err != nil {
		return err
	}
	return c.sendPending()
}

func (c *dataChannel) hear() {
	if !c.heard {
		c.heard = true
		close(c.listening)
	}
}

// begin waits until the client has everything from the connections before this one.
//
// The client does not confirm again what it has, so an empty message asks for that: a
// confirmation covers all that was sent before on the same connection. That is not so
// while the client starts. It drops output until it can show it, but confirms what comes
// after the gap. It can show output when it has confirmed the first or has sent the size
// of its terminal.
func (c *dataChannel) begin(ctx context.Context) error {
	if !c.resumed {
		return c.confirm(ctx)
	}
	if len(c.stream.Pending) == 0 || c.stream.Sent == c.oldest {
		return nil // No output of the shell is pending.
	}
	select {
	case <-c.listening:
	case <-ctx.Done():
		return ctx.Err()
	}
	c.number(payloadText, nil)
	if err := c.sendPending(); err != nil {
		return err
	}
	return c.confirm(ctx)
}

// handled counts and confirms the last message of the input. A message that did not
// reach the shell stays unconfirmed, so the client sends it on the next connection.
func (c *dataChannel) handled() error {
	if c.answer == nil {
		return nil
	}
	answer := c.answer
	c.stream.Received++
	c.answer = nil
	return c.wire.sendFrame(websocket.Binary, answer)
}

// message returns the next one of the input that is not a repetition.
func (c *dataChannel) message() (sessionMessage, error) {
	for {
		raw, err := c.wire.receive()
		if err != nil {
			return sessionMessage{}, err
		}
		m, err := decodeSessionMessage(raw)
		if err != nil {
			return m, err
		}
		if m.kind == sessionInput { // Also a repeated one: a paused client cannot read the answer.
			c.active.Store(time.Now().UnixNano())
		}
		switch {
		case m.kind == sessionAcknowledge:
			var content struct {
				AcknowledgedMessageSequenceNumber int64
			}
			if json.Unmarshal(m.payload, &content) != nil {
				return m, errDataChannel
			}
			if c.resumed && content.AcknowledgedMessageSequenceNumber == c.oldest {
				c.hear()
			}
			if next := content.AcknowledgedMessageSequenceNumber + 1; next > c.last.Load() {
				c.last.Store(next)
				select {
				case c.confirmed <- struct{}{}:
				default:
				}
			}
		case m.kind != sessionInput || m.sequence < 0:
			return m, errDataChannel
		case m.sequence == c.stream.Received:
			c.answer = m.acknowledgement()
			return m, nil
		case m.sequence < c.stream.Received: // It was sent again before the answer arrived.
			if err = c.wire.sendFrame(websocket.Binary, m.acknowledgement()); err != nil {
				return m, err
			}
		}
		// The client sends again what comes too early.
	}
}

func (m sessionMessage) acknowledgement() []byte {
	content, _ := json.Marshal(map[string]any{"AcknowledgedMessageType": m.kind, "AcknowledgedMessageId": m.messageID(),
		"AcknowledgedMessageSequenceNumber": m.sequence, "IsSequentialMessage": true})
	answer := newSessionMessage(sessionAcknowledge, 0, 0, content)
	answer.flags = 3
	return answer.encode()
}

func (c *dataChannel) next() (data []byte, rows, cols uint16, err error) {
	if err = c.handled(); err != nil {
		return nil, 0, 0, err
	}
	m, err := c.message()
	if err != nil {
		return nil, 0, 0, err
	}
	c.hear()
	switch m.payloadType {
	case payloadText:
		return slices.Clip(m.payload), 0, 0, nil
	case payloadSize:
		var size struct{ Cols, Rows uint32 }
		if json.Unmarshal(m.payload, &size) != nil {
			return nil, 0, 0, errDataChannel
		}
		return nil, uint16(min(max(size.Rows, 1), 300)), uint16(min(max(size.Cols, 1), 500)), nil
	}
	return nil, 0, 0, errDataChannel // Port forwarding and encryption, for example.
}

func (c *dataChannel) output(ctx context.Context, data []byte) error {
	c.number(payloadText, data) // The next connection sends it, if this one has ended.
	if err := c.wire.sendFrame(websocket.Binary, c.stream.Pending[len(c.stream.Pending)-1]); err != nil {
		return err
	}
	return c.confirm(ctx)
}

// confirm waits until the client has confirmed the last message, and sends again from
// time to time what is pending. It gives up on a client that only answers pings.
func (c *dataChannel) confirm(ctx context.Context) error {
	started := time.Now()
	for wait := sessionResend; c.last.Load() < c.stream.Sent; {
		select {
		case <-c.confirmed:
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
			if time.Since(started) > terminalIdleLimit && time.Since(time.Unix(0, c.active.Load())) > terminalIdleLimit {
				return errDataChannel
			}
			if err := c.sendPending(); err != nil {
				return err
			}
			wait = min(2*wait, sessionResendLast)
		}
	}
	c.stream.Pending = nil
	return nil
}

func (c *dataChannel) ended() {
	m := newSessionMessage(sessionClosed, 0, 0, nil)
	m.payload, _ = json.Marshal(map[string]any{"MessageId": m.messageID(), "CreatedDate": strconv.FormatInt(time.Now().UnixMilli(), 10), "DestinationId": "",
		"SessionId": c.id, "MessageType": sessionClosed, "SchemaVersion": 1, "Output": ""})
	_ = c.wire.sendFrame(websocket.Binary, m.encode())
}
