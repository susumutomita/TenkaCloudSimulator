package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// pluginClient answers as session-manager-plugin does.
type pluginClient struct {
	*wsConn
	t         *testing.T
	confirmed map[int64]bool // the input that the server has confirmed on this connection
}

// expect returns the next message that is not a confirmation, and confirms it.
func (c pluginClient) expect(kind string, sequence int64, payloadType uint32) string {
	c.t.Helper()
	text, m := c.see(kind, sequence, payloadType)
	if kind == sessionOutput {
		_ = c.send(2, m.acknowledgement())
	}
	return text
}

// see is expect without the confirmation.
func (c pluginClient) see(kind string, sequence int64, payloadType uint32) (string, sessionMessage) {
	c.t.Helper()
	m := c.message()
	// Output that is not confirmed comes again.
	for m.kind == sessionAcknowledge || m.kind == sessionOutput && (m.sequence < sequence || kind == sessionClosed) {
		m = c.message()
	}
	if m.kind != kind || m.sequence != sequence || m.payloadType != payloadType {
		c.t.Fatalf("got %s %d %d %q, want %s %d %d", m.kind, m.sequence, m.payloadType, m.payload, kind, sequence, payloadType)
	}
	return string(m.payload), m
}

// confirms waits until the server has confirmed the input.
func (c pluginClient) confirms(sequence int64) {
	c.t.Helper()
	for !c.confirmed[sequence] {
		c.message()
	}
}
func (c pluginClient) message() sessionMessage {
	c.t.Helper()
	op, raw, err := c.frame(time.Now().Add(10 * time.Second))
	if err != nil || op != 2 {
		c.t.Fatal("no message", op, err)
	}
	m, err := decodeSessionMessage(raw)
	if err != nil {
		c.t.Fatal(err)
	}
	c.note(m)
	return m
}
func (c pluginClient) note(m sessionMessage) {
	var content struct{ AcknowledgedMessageSequenceNumber int64 }
	if m.kind == sessionAcknowledge && json.Unmarshal(m.payload, &content) == nil {
		c.confirmed[content.AcknowledgedMessageSequenceNumber] = true
	}
}
func (c pluginClient) input(sequence int64, payloadType uint32, payload string) {
	_ = c.send(2, newSessionMessage(sessionInput, sequence, payloadType, []byte(payload)).encode())
}

// dataChannels has the calls of the AWS CLI and of the plugin for one role session.
type dataChannels struct {
	call  func(operation, body string) aws.SSMSessionResponse
	dial  func(aws.SSMSessionResponse, func(*http.Request)) (pluginClient, string)
	valid *atomic.Bool       // whether the role is there
	other aws.STSCredentials // of another session of the same role
}

func newDataChannels(t *testing.T, backend *flowBackend) dataChannels {
	t.Helper()
	a, credentials, valid := terminalFixture(t)
	db, err := core.New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sessions, err := aws.NewSSMSessionStore(db.Database(), backend, "ws://127.0.0.1:4566/_simulator/v1/terminal-channel")
	if err != nil {
		t.Fatal(err)
	}
	gateway := &aws.Gateway{Sessions: sessions}
	a.next = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, aws.DataChannelPath) {
			terminalHandler{store: sessions}.serveDataChannel(w, r)
			return
		}
		gateway.ServeHTTP(w, r)
	})
	flow := &terminalFlow{t: t, server: httptest.NewServer(a), cookie: &http.Cookie{}}
	t.Cleanup(flow.server.Close)
	call := func(operation, body string) (answer aws.SSMSessionResponse) {
		t.Helper()
		w := httptest.NewRecorder()
		a.ServeHTTP(w, signedNativeSession(credentials, "AmazonSSM."+operation, body))
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &answer) != nil {
			t.Fatal(operation, w.Code, w.Body.String())
		}
		return answer
	}
	dial := func(session aws.SSMSessionResponse, change func(*http.Request)) (pluginClient, string) {
		t.Helper()
		stream, err := url.Parse(session.StreamURL)
		if err != nil || stream.Scheme != "ws" || stream.Host != "127.0.0.1:4566" || stream.Path != "/v1/data-channel/"+session.SessionID || stream.RawQuery != "role=publish_subscribe" {
			t.Fatal("stream URL", session.StreamURL)
		}
		r := httptest.NewRequest("GET", session.StreamURL, nil)
		signNative(r, credentials, "ssmmessages", "/v1/data-channel/"+url.QueryEscape(session.SessionID), "")
		change(r)
		headers := map[string]string{"Origin": "", "Cookie": ""}
		for name := range r.Header {
			headers[name] = r.Header.Get(name)
		}
		conn, status := flow.dialPath(stream.RequestURI(), headers)
		if strings.Contains(status, "101") {
			_ = conn.sendJSON(map[string]string{"MessageSchemaVersion": "1.0", "RequestId": "r", "TokenValue": session.TokenValue, "ClientId": "c", "ClientVersion": "1.2.936.0"})
		}
		return pluginClient{conn, t, map[int64]bool{}}, status
	}
	allow := core.Policy{Version: "2012-10-17", Statement: core.Statements{{Effect: "Allow", Action: core.StringList{"ssm:*", "ssmmessages:*"}, Resource: core.StringList{"*"}}}}
	other, err := a.sdk.Issue(aws.STSSessionRequest{Principal: "viewer", RoleARN: "arn:aws:iam::000000000000:role/viewer", RoleID: "original", SessionName: "other", Duration: 15 * time.Minute,
		Validate: func(context.Context) error { return nil }, Snapshot: func(context.Context) (core.Policy, error) { return allow, nil }})
	if err != nil {
		t.Fatal(err)
	}
	return dataChannels{call, dial, valid, other}
}

func same(*http.Request) {}

const handshakeResponse = `{"ProcessedClientActions":[{"ActionType":"SessionType","ActionStatus":1}]}`

func TestDataChannelSpeaksWithTheSessionManagerPlugin(t *testing.T) {
	f := newDataChannels(t, &flowBackend{})
	call, dial := f.call, f.dial
	started := call("StartSession", `{"Target":"i-12345678"}`)
	for name, change := range map[string]func(*http.Request){
		"no signature": func(r *http.Request) { r.Header.Del("Authorization") },
		"another signature": func(r *http.Request) {
			h := r.Header
			h.Set("Authorization", h.Get("Authorization")[:len(h.Get("Authorization"))-8]+"00000000")
		},
		"a web page": func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:4566") },
	} {
		if _, status := dial(started, change); !strings.Contains(status, " 40") {
			t.Fatal(name, status)
		}
	}
	// Another session of the same role knows the token. It does not even use it up.
	other, status := dial(started, func(r *http.Request) {
		r.Header.Del("Authorization")
		signNative(r, f.other, "ssmmessages", "/v1/data-channel/"+url.QueryEscape(started.SessionID), "")
	})
	if _, _, err := other.frame(time.Now().Add(10 * time.Second)); !strings.Contains(status, "101") || err != io.EOF {
		t.Fatal("another role session opened the channel", status, err)
	}
	client, _ := dial(started, same)
	if request := client.expect(sessionOutput, 0, payloadHandshakeRequest); !strings.Contains(request, `"SessionType":"Standard_Stream"`) {
		t.Fatal(request)
	}
	client.input(0, payloadHandshakeResponse, handshakeResponse)
	client.expect(sessionOutput, 1, payloadHandshakeComplete)
	client.input(1, payloadSize, `{"cols":4000,"rows":40}`)
	if got := client.expect(sessionOutput, 2, payloadText); got != "resized" {
		t.Fatal(got)
	}
	client.input(2, payloadText, "one")
	client.input(2, payloadText, "one") // Sent again: the shell gets it once.
	client.input(4, payloadText, "early")
	client.input(3, payloadText, "two")
	for i, want := range []string{"echo:one", "echo:two"} {
		if got := client.expect(sessionOutput, int64(3+i), payloadText); got != want {
			t.Fatal(got)
		}
	}
	client.input(4, payloadText, "three")
	for range 2 { // It comes again until it is confirmed.
		if got, m := client.see(sessionOutput, 5, payloadText); got != "echo:three" {
			t.Fatal(m.sequence, got)
		}
	}
	client.confirms(4)
	client.input(1, payloadText, "again") // Its confirmation was lost.
	delete(client.confirmed, 1)
	client.confirms(1)
	if again, _ := dial(started, same); again.wsConn != nil {
		if _, _, err := again.frame(time.Now().Add(10 * time.Second)); err != io.EOF {
			t.Fatal("a used token opened the channel", err)
		}
	}
	// The connection breaks twice. The client has message 5 already or not, which the
	// server cannot know, so all of it comes until a newer message is confirmed.
	resume := func() {
		_ = client.conn.Close()
		client, _ = dial(call("ResumeSession", `{"SessionId":"`+started.SessionID+`"}`), same)
	}
	silent := client // This end of the first one is gone, but the server does not see it.
	client, _ = dial(call("ResumeSession", `{"SessionId":"`+started.SessionID+`"}`), same)
	client.see(sessionOutput, 5, payloadText)
	client.see(sessionOutput, 6, payloadText)
	_ = silent.conn.Close()
	resume()
	for i, want := range []string{"echo:three", "", ""} {
		if got := client.expect(sessionOutput, int64(5+i), payloadText); got != want {
			t.Fatal(i, got)
		}
	}
	// Input that does not reach the shell is not confirmed, and can come again.
	f.valid.Store(false)
	client.input(5, payloadText, "four")
	for err := error(nil); err == nil; {
		var raw []byte
		if _, raw, err = client.frame(time.Now().Add(10 * time.Second)); err == nil {
			if m, err := decodeSessionMessage(raw); err == nil {
				client.note(m)
			}
		}
	}
	if client.confirmed[5] {
		t.Fatal("confirmed input that the shell did not get")
	}
	f.valid.Store(true)
	resume()
	client.input(5, payloadText, "four")
	if got := client.expect(sessionOutput, 8, payloadText); got != "echo:four" {
		t.Fatal(got)
	}
	client.confirms(5)
	broken := newSessionMessage(sessionInput, 6, payloadText, []byte("five")).encode()
	broken[len(broken)-1]++
	_ = client.send(2, broken)
	if _, _, err := client.frame(time.Now().Add(10 * time.Second)); err != io.EOF {
		t.Fatal("a wrong digest was accepted", err)
	}
	resume()
	client.input(6, payloadText, "five")
	if got := client.expect(sessionOutput, 9, payloadText); got != "echo:five" {
		t.Fatal(got)
	}
	client.input(7, payloadText, "six")
	client.see(sessionOutput, 10, payloadText) // Not confirmed: the end does not wait for that.
	call("TerminateSession", `{"SessionId":"`+started.SessionID+`"}`)
	if closed := client.expect(sessionClosed, 0, 0); !strings.Contains(closed, `"SessionId":"`+started.SessionID+`"`) {
		t.Fatal(closed)
	}
	started = call("StartSession", `{"Target":"i-12345678"}`)
	f.valid.Store(false) // The role is gone before the client connects.
	if _, status := dial(started, same); !strings.Contains(status, " 403") {
		t.Fatal(status)
	}
}

// The connection breaks twice in the handshake, and then again. The client could not send the
// size of its terminal, but it can show output, and gets all of it without a key.
func TestDataChannelGoesOnAfterABrokenHandshake(t *testing.T) {
	f := newDataChannels(t, &flowBackend{prompt: "$ "})
	session := f.call("StartSession", `{"Target":"i-12345678"}`)
	client, _ := f.dial(session, same)
	client.see(sessionOutput, 0, payloadHandshakeRequest)
	resume := func() {
		_ = client.conn.Close()
		client, _ = f.dial(f.call("ResumeSession", `{"SessionId":"`+session.SessionID+`"}`), same)
	}
	resume()
	client.expect(sessionOutput, 0, payloadHandshakeRequest)
	client.input(0, payloadHandshakeResponse, handshakeResponse)
	client.confirms(0)
	resume()
	client.see(sessionOutput, 1, payloadHandshakeComplete)
	client.see(sessionOutput, 2, payloadText)
	resume()
	for i, want := range []string{"$ ", ""} {
		if got := client.expect(sessionOutput, int64(2+i), payloadText); got != want {
			t.Fatal(i, got)
		}
	}
}

// The client keeps what the plugin keeps, and its connections break all the time.
func TestDataChannelLosesNothingWhenItBreaks(t *testing.T) {
	const inputs, breaks = 1200, 150
	f := newDataChannels(t, &flowBackend{prompt: "$ "})
	session := f.call("StartSession", `{"Target":"i-12345678"}`)
	var want, shown strings.Builder
	want.WriteString("$ resized")
	for i := range inputs {
		fmt.Fprintf(&want, "echo:%d;", i)
	}
	first, expected := int64(0), int64(0) // The oldest input to confirm and the next output.
	echoes := int64(0)
	early := map[int64]string{}
	payload := func(sequence int64) (uint32, string) {
		switch sequence {
		case 0:
			return payloadHandshakeResponse, handshakeResponse
		case 1:
			return payloadSize, `{"cols":80,"rows":40}`
		}
		return payloadText, fmt.Sprintf("%d;", sequence-2)
	}
	deadline := time.Now().Add(10 * time.Second)
	for connection := 0; shown.Len() < want.Len(); connection++ {
		if time.Now().After(deadline) {
			t.Fatalf("connection %d: %d of %d bytes", connection, shown.Len(), want.Len())
		}
		if connection > 0 {
			session = f.call("ResumeSession", `{"SessionId":"`+session.SessionID+`"}`)
		}
		client, _ := f.dial(session, same)
		next, dropped := first, false
		left := connection * 7 % 23
		if connection == 4 { // Long enough to begin.
			left = 40
		}
		for ; connection >= breaks || left > 0; left-- {
			// The client starts slowly. Later it sends no more than the shell answers, because
			// the shell of this test reads no input while its output waits.
			last := min(echoes+5, inputs+1)
			if connection < 4 || connection == 4 && !dropped {
				last = 0
			}
			for ; expected > 0 && next <= last; next++ {
				kind, text := payload(next)
				client.input(next, kind, text)
			}
			_, raw, err := client.frame(time.Now().Add(300 * time.Millisecond))
			if err != nil {
				break
			}
			m, err := decodeSessionMessage(raw)
			if err != nil {
				t.Fatal(err)
			}
			client.note(m)
			for ; client.confirmed[first]; first++ {
			}
			ready := next > 1
			if m.kind != sessionOutput || m.sequence < expected {
				continue
			}
			if m.sequence == expected && m.payloadType == payloadText && !ready {
				dropped = true
				continue
			}
			_ = client.send(2, m.acknowledgement())
			early[m.sequence] = ""
			if m.payloadType == payloadText {
				early[m.sequence] = string(m.payload)
			}
			for text, ok := early[expected]; ok; text, ok = early[expected] {
				if ready {
					shown.WriteString(text)
				}
				echoes += int64(strings.Count(text, ";"))
				expected++
			}
			if shown.Len() >= want.Len() {
				break
			}
		}
		_ = client.conn.Close()
	}
	if shown.String() != want.String() {
		t.Fatal("output was lost, repeated or in another order")
	}
}
