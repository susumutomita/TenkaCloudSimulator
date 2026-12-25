package webpubsub

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/websocket"
)

const (
	subprotocol = "json.webpubsub.azure.v1"
	pingEvery   = 20 * time.Second
	idleLimit   = 60 * time.Second
	writeLimit  = 10 * time.Second
)

// connect serves one WebSocket client until it ends. It returns a refusal as
// long as the request is still an HTTP request.
func (h *Handler) connect(w http.ResponseWriter, r *http.Request, name, hub string, query url.Values) error {
	mode, target := query.Get("webpubsub_mode"), query.Get("group")
	for parameter, values := range query {
		if parameter != "webpubsub_mode" && parameter != "group" && parameter != "hub" || len(values) != 1 {
			return invalid("The query parameter '%.64s' is not known here or appears more than once.", parameter)
		}
	}
	structured := websocket.Offers(r, subprotocol)
	switch {
	case !structured && len(r.Header.Values("Sec-WebSocket-Protocol")) > 0:
		return invalid("The simulator speaks the subprotocol %s, or none. It has neither the reliable, protobuf and MQTT subprotocols nor event handlers that could select another one.", subprotocol)
	case mode != "" && mode != "sendEvent" && mode != "sendToGroup":
		return invalid("webpubsub_mode must be sendEvent or sendToGroup.")
	case structured && mode != "" || mode != "sendToGroup" && query.Has("group"):
		return invalid("webpubsub_mode is for a client without a subprotocol, and group for the mode sendToGroup.")
	case mode == "sendToGroup":
		if err := checkGroup(target); err != nil {
			return err
		}
	}
	if !hubName.MatchString(hub) {
		return errHub
	}
	if err := websocket.Check(r); err != nil {
		return invalid("This path takes a WebSocket connection: %s.", err)
	}
	at, err := h.space(r.Context(), name, hub, clientConnection)
	if err != nil {
		return err
	}
	user, _ := h.cfg.Subject(r.Context())
	c := h.open(r.Context(), at, user, structured, target)
	if c == nil {
		return refuse(429, "ConnectionCountLimitReached", "The simulator serves %d connections at a time.", maxConnections)
	}
	selected := ""
	if structured {
		selected = subprotocol
	}
	conn, in, err := websocket.Accept(w, r, selected, writeLimit)
	if err != nil {
		h.close(c, 1011, "", true)
		return nil
	}
	go h.write(c, conn)
	code, reason := h.read(c, conn, in)
	h.close(c, code, reason, code == 1000) // a client that closed reads no more
	<-c.done
	return nil
}

// write sends what waits for the client, and is the only one that closes conn.
func (h *Handler) write(c *connection, conn net.Conn) {
	defer close(c.done)
	defer func() { _ = conn.Close() }()
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		f, some := h.pop(c)
		if !some {
			select {
			case <-c.wake:
				continue
			case <-ping.C:
				f = frame{op: websocket.Ping}
			}
		}
		if !f.until.IsZero() && time.Now().After(f.until) {
			continue
		}
		if !f.farewell && !credentialLives(c, h.cfg.Subject) {
			h.close(c, 1008, "The access token expired or was revoked.", true)
			continue
		}
		_ = conn.SetWriteDeadline(time.Now().Add(writeLimit))
		if websocket.WriteFrame(conn, f.op, f.data) != nil {
			h.close(c, 1006, "", true)
			return
		}
		if f.op == websocket.Close {
			return
		}
	}
}

// read handles the messages of the client. It returns why the connection ends.
func (h *Handler) read(c *connection, conn net.Conn, in io.Reader) (uint16, string) {
	var data []byte
	var op byte // of the unfinished message; zero without one
	for {
		_ = conn.SetReadDeadline(time.Now().Add(idleLimit))
		f, err := websocket.ReadFrame(in, maxMessage-len(data))
		var late net.Error
		switch {
		case errors.Is(err, websocket.ErrTooLong):
			return 1009, "A message has at most 1 MB."
		case errors.Is(err, websocket.ErrProtocol):
			return 1002, "The WebSocket frame is not valid."
		case errors.As(err, &late) && late.Timeout():
			return 1001, "PingTimeout"
		case err != nil:
			return 1000, "Normal"
		}
		switch f.Op {
		case websocket.Close:
			if len(f.Data) == 1 || len(f.Data) > 1 && (binary.BigEndian.Uint16(f.Data) < 1000 || !utf8.Valid(f.Data[2:])) {
				return 1002, "The WebSocket frame is not valid."
			}
			return 1000, "Normal"
		case websocket.Ping:
			h.mu.Lock()
			h.push(c, frame{op: websocket.Pong, data: f.Data})
			h.mu.Unlock()
			continue
		case websocket.Pong:
			continue
		case websocket.Text, websocket.Binary:
			if op != 0 {
				return 1002, "A message is not finished."
			}
			op = f.Op
		case websocket.Continuation:
			if op == 0 {
				return 1002, "There is no message to continue."
			}
		default:
			return 1002, "The WebSocket frame is not valid."
		}
		if data = append(data, f.Data...); !f.Final {
			continue
		}
		if op == websocket.Text && !utf8.Valid(data) {
			return 1007, "A text message must be UTF-8."
		}
		if code, reason := h.handle(c, op, data); code != 0 {
			return code, reason
		}
		// Published data may still wait for its receivers, so nothing is reused.
		data, op = nil, 0
	}
}

// handle does what one message asks for, or returns why the connection ends.
func (h *Handler) handle(c *connection, op byte, data []byte) (uint16, string) {
	if !credentialLives(c, h.cfg.Subject) {
		return 1008, "The access token expired or was revoked."
	}
	if c.structured {
		q, err := parse(data)
		if err != nil {
			return 1008, err.Error()
		}
		h.received(c, q)
		return 0, ""
	}
	if c.publishes == "" {
		return 1008, "The simulator has no event handler to receive a message."
	}
	m := message{dataType: textData, data: data, group: c.publishes, sender: c.user}
	if op == websocket.Binary {
		m.dataType = binaryData
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !c.may(sendTo, c.publishes) {
		return 1008, "The client has not the permission sendToGroup for its group."
	}
	h.publish(c, m, false)
	return 0, ""
}
