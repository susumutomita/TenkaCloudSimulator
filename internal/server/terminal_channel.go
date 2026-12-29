package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/websocket"
)

// terminalHandler accepts only the private Access-created terminal context.
// Its store enforces the original participant credential and target again.
// Zero liveness durations select the defaults below.
type terminalHandler struct {
	store        *aws.SSMSessionStore
	idleLimit    time.Duration
	pingInterval time.Duration
}

// A participant who only watches output sends no text frame, and browsers
// answer WebSocket pings on their own. The server therefore probes the peer
// instead of treating a pause in typing as a dead connection. A peer that
// stops answering is still dropped within the idle limit.
const (
	terminalIdleLimit    = 60 * time.Second
	terminalPingInterval = 20 * time.Second
)

func (h terminalHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	scope, ok := r.Context().Value(terminalScopeKey{}).(terminalScope)
	if !ok || h.store == nil {
		http.Error(w, "Participant terminal unavailable", 403)
		return
	}
	if r.URL.Path == "/_simulator/v1/terminal-control" {
		h.control(w, r, scope)
		return
	}
	if r.URL.Path == "/_simulator/v1/terminal-readiness" {
		h.readiness(w, r, scope)
		return
	}
	prefix := "/_simulator/v1/terminal-channel/"
	if !strings.HasPrefix(r.URL.Path, prefix) || r.Method != "GET" {
		http.NotFound(w, r)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, prefix)
	if id == "" || len(id) > 256 || strings.ContainsAny(id, "/?#") {
		http.Error(w, "Invalid session", 400)
		return
	}
	h.channel(w, r, id)
}

// readiness reports only whether the guest relay for the scoped target can be
// opened now. It starts nothing and never depends on URL registration or grading.
func (h terminalHandler) readiness(w http.ResponseWriter, r *http.Request, scope terminalScope) {
	if r.Method != "GET" {
		w.WriteHeader(405)
		return
	}
	connectable := h.store.Connectable(r.Context(), scope.Region, scope.Target)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{"Target": scope.Target, "Region": scope.Region, "Connectable": connectable})
}
func (h terminalHandler) control(w http.ResponseWriter, r *http.Request, scope terminalScope) {
	if r.Method != "POST" || r.Header.Get("Content-Type") != "application/x-amz-json-1.1" || len(r.Header.Values("X-Amz-Target")) != 1 {
		http.Error(w, "Invalid terminal request", 400)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	if err != nil || !terminalJSON(raw) {
		http.Error(w, "Invalid terminal request", 400)
		return
	}
	var input struct{ Target, DocumentName, SessionId string }
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if d.Decode(&input) != nil {
		http.Error(w, "Invalid terminal request", 400)
		return
	}
	var value any
	var action string // A fixed name: the operator log never echoes the request header.
	switch r.Header.Get("X-Amz-Target") {
	case "AmazonSSM.StartSession":
		action = "StartSession"
		if input.Target != scope.Target || input.SessionId != "" {
			http.Error(w, "Terminal target mismatch", 403)
			return
		}
		value, err = h.store.Start(r, scope.Region, input.Target, input.DocumentName)
	case "AmazonSSM.ResumeSession":
		action = "ResumeSession"
		if input.Target != "" || input.DocumentName != "" || input.SessionId == "" {
			http.Error(w, "Invalid terminal request", 400)
			return
		}
		value, err = h.store.Resume(r, scope.Region, input.SessionId)
	case "AmazonSSM.TerminateSession":
		action = "TerminateSession"
		if input.Target != "" || input.DocumentName != "" || input.SessionId == "" {
			http.Error(w, "Invalid terminal request", 400)
			return
		}
		err = h.store.Terminate(r, scope.Region, input.SessionId)
		value = map[string]string{"SessionId": input.SessionId}
	default:
		http.Error(w, "Unsupported terminal action", 400)
		return
	}
	if errors.Is(err, aws.ErrSSMSessionBusy) {
		http.Error(w, "Another terminal is open on this instance", http.StatusLocked)
		return
	}
	if err != nil {
		// The participant sees only the generic refusal; the operator log keeps the cause.
		slog.Error("terminal operation refused or outcome unknown", "action", action, "error", err)
		http.Error(w, "Terminal operation refused or outcome unknown", 409)
		return
	}
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	_ = json.NewEncoder(w).Encode(value)
}

const (
	terminalFrameLimit  = 12000
	terminalOutputLimit = 8192
)

// Single-message, masked text subset. Fragmentation and extensions are rejected,
// not silently interpreted as the AWS ssmmessages protocol.
type terminalWire struct {
	conn net.Conn
	read *bufio.Reader
	mu   sync.Mutex
	// idle is zero during the bounded open handshake. Afterwards every control
	// frame from the peer proves liveness and renews the read deadline.
	idle   time.Duration
	binary bool // Accept binary messages too.
}

func (t *terminalWire) alive() error {
	if t.idle <= 0 {
		return nil
	}
	return t.conn.SetReadDeadline(time.Now().Add(t.idle))
}

func (t *terminalWire) receive() ([]byte, error) {
	for {
		frame, e := websocket.ReadFrame(t.read, terminalFrameLimit)
		if e != nil {
			return nil, e
		}
		if !frame.Final {
			return nil, errTerminalFrame
		}
		data := frame.Data
		if frame.Op == websocket.Text || frame.Op == websocket.Binary && t.binary {
			return data, t.alive()
		}
		switch frame.Op {
		case websocket.Close:
			return nil, io.EOF
		case websocket.Ping:
			if e := t.sendFrame(websocket.Pong, data); e != nil {
				return nil, e
			}
			if e := t.alive(); e != nil {
				return nil, e
			}
		case websocket.Pong:
			if e := t.alive(); e != nil {
				return nil, e
			}
		default:
			return nil, errors.New("unsupported frame")
		}
	}
}
func (t *terminalWire) sendFrame(op byte, data []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(data) > terminalFrameLimit {
		return errors.New("output limit")
	}
	if err := t.conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	return websocket.WriteFrame(t.conn, op, data)
}
func (t *terminalWire) send(value any) error {
	raw, e := json.Marshal(value)
	if e != nil {
		return e
	}
	return t.sendFrame(websocket.Text, raw)
}

func (t *terminalWire) sendOutput(data []byte) error {
	return t.send(map[string]string{"type": "output", "data": base64.StdEncoding.EncodeToString(data)})
}

// terminalPeer is the shell behind one WebSocket.
type terminalPeer interface {
	Next() ([]byte, error)
	Input([]byte) error
	Resize(rows, cols uint16) error
	Close() error
}

// terminalOpening is the first frame of the browser.
type terminalOpening struct {
	Type, Token string
	Rows, Cols  uint16
}

// terminalDialect is how one kind of client talks on its WebSocket.
type terminalDialect interface {
	opening() (terminalOpening, error)
	// ready follows once the shell is there.
	ready(context.Context, terminalPeer) error
	// next returns input for the shell, or no data and the new size.
	next() (data []byte, rows, cols uint16, err error)
	// begin comes before the first output, and while next runs.
	begin(context.Context) error
	output(context.Context, []byte) error
	// ended follows the last output of the shell.
	ended()
}

// terminalPage is the dialect of the console: JSON in text frames.
type terminalPage struct{ wire *terminalWire }

func (p terminalPage) opening() (first terminalOpening, err error) {
	raw, err := p.wire.receive()
	if err != nil {
		return first, err
	}
	if err = decodeTerminal(raw, &first); err == nil && first.Type != "open" {
		err = errTerminalFrame
	}
	return first, err
}
func (p terminalPage) ready(_ context.Context, shell terminalPeer) error {
	// What the terminal showed before comes ahead of `ready`, so that the browser does
	// not answer the questions in it once more.
	if shown, ok := shell.(interface{ Shown() []byte }); ok {
		for data := range slices.Chunk(shown.Shown(), terminalOutputLimit) {
			if err := p.wire.sendOutput(data); err != nil {
				return err
			}
		}
	}
	return p.wire.send(map[string]string{"type": "ready"})
}
func (p terminalPage) next() (data []byte, rows, cols uint16, err error) {
	raw, err := p.wire.receive()
	if err != nil {
		return nil, 0, 0, err
	}
	var frame struct {
		Type       string
		Data       *string
		Rows, Cols *uint16
	}
	if err = decodeTerminal(raw, &frame); err != nil {
		return nil, 0, 0, err
	}
	switch {
	case frame.Type == "input" && frame.Data != nil && frame.Rows == nil && frame.Cols == nil:
		data, err = base64.StdEncoding.Strict().DecodeString(*frame.Data)
		if err != nil || len(data) > 8192 {
			return nil, 0, 0, errTerminalFrame
		}
		return data, 0, 0, nil
	case frame.Type == "resize" && frame.Data == nil && frame.Rows != nil && frame.Cols != nil && terminalSize(*frame.Rows, *frame.Cols):
		return nil, *frame.Rows, *frame.Cols, nil
	}
	return nil, 0, 0, errTerminalFrame
}
func (terminalPage) begin(context.Context) error                   { return nil }
func (p terminalPage) output(_ context.Context, data []byte) error { return p.wire.sendOutput(data) }
func (terminalPage) ended()                                        {}

var errTerminalFrame = errors.New("invalid terminal frame")

func decodeTerminal(raw []byte, into any) error {
	if !terminalJSON(raw) {
		return errTerminalFrame
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(into)
}

func terminalSize(rows, cols uint16) bool {
	return rows >= 1 && rows <= 300 && cols >= 1 && cols <= 500
}

func (h terminalHandler) channel(w http.ResponseWriter, r *http.Request, id string) {
	h.serve(w, r, func(ctx context.Context, first terminalOpening) (terminalPeer, error) {
		if len(first.Token) < 16 || len(first.Token) > 4096 || first.Rows != 0 || first.Cols != 0 {
			return nil, errors.New("invalid opening")
		}
		return h.store.OpenDataChannel(r.WithContext(ctx), id, first.Token)
	})
}

// serve connects the browser with the shell that open returns for the first frame.
func (h terminalHandler) serve(w http.ResponseWriter, r *http.Request, open func(context.Context, terminalOpening) (terminalPeer, error)) {
	if len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") == "" {
		http.Error(w, "Unsupported terminal upgrade", 400)
		return
	}
	h.converse(w, r, func(wire *terminalWire) terminalDialect { return terminalPage{wire} }, open)
}

// converse returns whether nothing of the connection runs any more.
func (h terminalHandler) converse(w http.ResponseWriter, r *http.Request, speak func(*terminalWire) terminalDialect, open func(context.Context, terminalOpening) (terminalPeer, error)) (joined bool) {
	joined = true
	if websocket.Check(r) != nil {
		http.Error(w, "Unsupported terminal upgrade", 400)
		return
	}
	if r.Header.Get("Sec-WebSocket-Protocol") != "" {
		http.Error(w, "Unsupported terminal subprotocol", 400)
		return
	}
	conn, read, err := websocket.Accept(w, r, "", 5*time.Second)
	if errors.Is(err, http.ErrNotSupported) {
		http.Error(w, "Terminal upgrade unavailable", 500)
		return
	}
	if err != nil {
		return
	}
	defer conn.Close()
	wire := &terminalWire{conn: conn, read: read}
	client := speak(wire)
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return
	}
	first, err := client.opening()
	if err != nil {
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	channel, err := open(ctx, first)
	first.Token = ""
	if err != nil {
		return
	}
	defer channel.Close()
	if client.ready(ctx, channel) != nil {
		return
	}
	idle, interval := h.idleLimit, h.pingInterval
	if idle <= 0 {
		idle = terminalIdleLimit
	}
	if interval <= 0 {
		interval = terminalPingInterval
	}
	wire.idle = idle
	if wire.alive() != nil {
		return
	}
	pings := make(chan struct{})
	go func() {
		defer close(pings)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if wire.sendFrame(websocket.Ping, nil) != nil {
					cancel()
					_ = conn.Close()
					return
				}
			}
		}
	}()
	// The wait for the client also ends with the session, and when the client resumes it
	// on a newer connection.
	speaking := ctx
	if session, ok := channel.(interface{ Context() context.Context }); ok {
		speaking = session.Context()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			cancel()
			_ = conn.Close()
		}()
		err := client.begin(speaking)
		for err == nil {
			data, e := channel.Next()
			if e != nil {
				break
			}
			if len(data) > terminalOutputLimit {
				return
			}
			err = client.output(speaking, data)
		}
		// Without either, the client does not take output. It may resume the session.
		if ctx.Err() == nil && (err == nil || speaking.Err() != nil) {
			client.ended()
		}
	}()
	defer func() {
		cancel()
		_ = channel.Close()
		_ = conn.Close()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for _, ended := range []chan struct{}{done, pings} {
			select {
			case <-ended:
			case <-timer.C: /* Retained store ownership is not reported as joined. */
				joined = false
				return
			}
		}
	}()
	for {
		data, rows, cols, err := client.next()
		if err != nil {
			return
		}
		if data != nil {
			err = channel.Input(data)
		} else {
			err = channel.Resize(rows, cols)
		}
		if err != nil {
			return
		}
	}
}
