// Package guesthttp is the wire between http.client of a guest function and the
// trusted provider that answers its requests (bridge/http/client.py). It opens
// no socket and grants nothing: each provider decides which hosts it answers.
package guesthttp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// MaxBytes bounds one request or response, its head included. Encoded, it stays
// within one capability message of the sandbox.
const MaxBytes = 40 << 10

// The kinds of failure that the guest module knows.
const (
	Refused = "Refused" // no connection: the guest sees ConnectionRefusedError
	Timeout = "Timeout"
	Failed  = "Failed"
)

var errInvalid = errors.New("invalid guest HTTP request")

// Call is one step of a connection to the HTTPS port of Host.
type Call struct {
	Host string
	// Request is nil while the guest only connects. Its body is already read.
	Request *http.Request
	Body    []byte
	Timeout time.Duration // that the guest chose for the answer, or 0
}

// Read parses a capability message. ok is false for one of another service.
func Read(message json.RawMessage) (call Call, ok bool, err error) {
	var frame struct {
		Service, Operation, Scheme, Host string
		Port                             int
		Timeout                          float64
		Request                          []byte
	}
	var header struct{ Service string }
	if json.Unmarshal(message, &header) != nil || header.Service != "http" {
		return Call{}, false, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(message))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&frame) != nil || frame.Scheme != "http" && frame.Scheme != "https" {
		return Call{}, true, errInvalid
	}
	call = Call{Host: frame.Host}
	if frame.Scheme != "https" || frame.Port != 443 {
		call.Host = "" // No provider answers there.
	}
	switch frame.Operation {
	case "Connect":
		return call, true, nil
	case "Send":
	default:
		return Call{}, true, errInvalid
	}
	if frame.Timeout > 0 && frame.Timeout < 3600 {
		call.Timeout = time.Duration(frame.Timeout * float64(time.Second))
	}
	reader := bufio.NewReader(bytes.NewReader(frame.Request))
	if len(frame.Request) > MaxBytes {
		return Call{}, true, errInvalid
	}
	if call.Request, err = http.ReadRequest(reader); err != nil {
		return Call{}, true, errInvalid
	}
	if call.Body, err = io.ReadAll(call.Request.Body); err != nil {
		return Call{}, true, errInvalid
	}
	// One message is one request to the host that the guest connected to.
	if _, err = reader.ReadByte(); err != io.EOF || call.Request.URL.Host != "" ||
		strings.TrimSuffix(strings.ToLower(call.Request.Host), ":443") != frame.Host {
		return Call{}, true, errInvalid
	}
	return call, true, nil
}

// Connected accepts a connection.
func Connected() json.RawMessage { return json.RawMessage(`{"result":{}}`) }

// Fail reports a failure below HTTP, which the guest sees as an OSError.
func Fail(kind, message string) json.RawMessage {
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"code": kind, "message": message}})
	return body
}

// Answer encodes the response to call.
func (call Call) Answer(status int, header http.Header, body []byte) json.RawMessage {
	header = header.Clone()
	header.Del("Content-Length")
	header.Del("Transfer-Encoding")
	response := http.Response{StatusCode: status, ProtoMajor: 1, ProtoMinor: 1, Header: header, Request: call.Request,
		Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Close: true}
	var raw bytes.Buffer
	if err := response.Write(&raw); err != nil {
		return Fail(Failed, "The local answer is not valid HTTP.")
	}
	if raw.Len() > MaxBytes {
		return Fail(Failed, "An HTTP response to a local function may have at most 40 KiB.")
	}
	encoded, _ := json.Marshal(map[string]any{"result": map[string][]byte{"response": raw.Bytes()}})
	return encoded
}
