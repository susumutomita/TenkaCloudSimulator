// Package webpubsub serves the clients and the REST API of Azure Web PubSub.
// Connections, groups and permissions live in memory: they end with the
// WebSocket connection, as in Azure.
package webpubsub

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/websocket"
)

// fault is a refusal in the documented form of an error.
type fault struct {
	status        int
	code, message string
}

func (f *fault) Error() string { return f.message }

func refuse(status int, code, format string, args ...any) error {
	return &fault{status, code, fmt.Sprintf(format, args...)}
}

func invalid(format string, args ...any) error { return refuse(400, "BadRequest", format, args...) }

const (
	jsonData   = "json"
	textData   = "text"
	binaryData = "binary"
)

// message is what a client gets. The data are JSON text, plain text or bytes.
type message struct {
	dataType string
	data     []byte
	group    string // empty when the message comes from the server
	sender   string // the user that published to the group
	until    time.Time
}

// frame is one WebSocket frame that waits for its connection.
type frame struct {
	op    byte
	data  []byte
	until time.Time // not sent later than this; zero for no limit
	// farewell goes out even when the access token of the client has ended.
	farewell bool
}

func encode(v any) []byte {
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
	return bytes.TrimSuffix(out.Bytes(), []byte("\n"))
}

// plain is the frame for a simple client: the data alone.
func (m message) plain() frame {
	if m.dataType == binaryData {
		return frame{op: websocket.Binary, data: m.data, until: m.until}
	}
	return frame{op: websocket.Text, data: m.data, until: m.until}
}

// structured is the frame for a client of the JSON subprotocol.
func (m message) structured() frame {
	out := struct {
		Type       string `json:"type"`
		From       string `json:"from"`
		Group      string `json:"group,omitempty"`
		DataType   string `json:"dataType"`
		Data       any    `json:"data"`
		FromUserID string `json:"fromUserId,omitempty"`
	}{"message", "server", m.group, m.dataType, m.data, m.sender}
	if m.group != "" {
		out.From = "group"
	}
	switch m.dataType {
	case jsonData:
		out.Data = json.RawMessage(m.data)
	case textData:
		out.Data = string(m.data)
	}
	return frame{op: websocket.Text, data: encode(out), until: m.until}
}

func connected(c *connection) frame {
	return frame{op: websocket.Text, data: encode(struct {
		Type         string `json:"type"`
		Event        string `json:"event"`
		UserID       string `json:"userId"`
		ConnectionID string `json:"connectionId"`
	}{"system", "connected", c.user, c.id})}
}

func disconnected(reason string) frame {
	return frame{op: websocket.Text, farewell: true, data: encode(struct {
		Type    string `json:"type"`
		Event   string `json:"event"`
		Message string `json:"message"`
	}{"system", "disconnected", reason})}
}

type problem struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

func acknowledgement(id uint64, failure *problem) frame {
	return frame{op: websocket.Text, data: encode(struct {
		Type    string   `json:"type"`
		AckID   uint64   `json:"ackId"`
		Success bool     `json:"success"`
		Error   *problem `json:"error,omitempty"`
	}{"ack", id, failure == nil, failure})}
}

// streamClosed answers every part of a stream, which the simulator has not.
func streamClosed(id string) frame {
	return frame{op: websocket.Text, data: encode(struct {
		Type     string  `json:"type"`
		StreamID string  `json:"streamId"`
		Error    problem `json:"error"`
	}{"streamClosed", id, problem{"BadRequest", "The simulator does not support streams."}})}
}

// closing is the frame that ends a connection. Its reason has at most 123 bytes.
func closing(code uint16, reason string) frame {
	if len(reason) > 123 {
		reason = reason[:123]
		for !utf8.ValidString(reason) {
			reason = reason[:len(reason)-1]
		}
	}
	return frame{op: websocket.Close, data: append(binary.BigEndian.AppendUint16(nil, code), reason...), farewell: true}
}

// clientRequest is a message of a client in the JSON subprotocol. ping needs
// the type alone.
type clientRequest struct {
	Type     string          `json:"type"`
	Group    string          `json:"group"`
	Event    string          `json:"event"`
	AckID    *uint64         `json:"ackId"`
	NoEcho   bool            `json:"noEcho"`
	DataType string          `json:"dataType"`
	Data     json.RawMessage `json:"data"`
	StreamID string          `json:"streamId"`
	Stream   *struct {
		StreamID      string `json:"streamId"`
		IdleTimeoutMs int64  `json:"idleTimeoutMs"`
	} `json:"stream"`
	StreamSequenceID json.RawMessage `json:"streamSequenceId"`
	Error            json.RawMessage `json:"error"`

	content []byte // the checked data
}

// parse reads one message of a client. The service ends the connection of a
// client whose message has not the described form.
func parse(data []byte) (clientRequest, error) {
	var q clientRequest
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if !utf8.Valid(data) || !json.Valid(data) || d.Decode(&q) != nil {
		return q, invalid("The message is not a JSON object with the members of the subprotocol json.webpubsub.azure.v1.")
	}
	var err error
	switch q.Type {
	case "ping", "streamData", "streamEnd":
	case "joinGroup", "leaveGroup":
		err = checkGroup(q.Group)
	case "sendToGroup":
		if err = checkGroup(q.Group); err == nil && q.Stream == nil {
			q.content, err = content(q.DataType, q.Data)
		}
	case "event":
		if q.Event == "" {
			err = invalid("The member event is required.")
		}
	default:
		err = invalid("The type of the message is not known.")
	}
	return q, err
}

// content returns the bytes of the data member.
func content(dataType string, data json.RawMessage) ([]byte, error) {
	if len(data) == 0 {
		return nil, invalid("The member data is required.")
	}
	var text string
	switch dataType {
	case "", jsonData:
		return data, nil
	case textData, binaryData:
		if data[0] != '"' || json.Unmarshal(data, &text) != nil {
			return nil, invalid("The member data must be a string for the data type %s.", dataType)
		}
	default:
		return nil, invalid("The member dataType must be json, text or binary.")
	}
	if dataType == textData {
		return []byte(text), nil
	}
	out, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, invalid("The member data must be base64 for the data type binary.")
	}
	return out, nil
}

// checkGroup applies the documented length of a group name.
func checkGroup(name string) error {
	if strings.TrimSpace(name) == "" || len(name) > 4*maxGroupName || !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxGroupName {
		return invalid("The name of a group must have 1 to %d characters that are not all spaces.", maxGroupName)
	}
	return nil
}
