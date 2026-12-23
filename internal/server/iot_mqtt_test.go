package server

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type mqttPeer struct {
	t    *testing.T
	conn net.Conn
	in   *bufio.Reader
}

// dialMQTT opens a WebSocket at /mqtt and returns the peer and the status line.
func dialMQTT(t *testing.T, srv *httptest.Server, query, headers string) (*mqttPeer, string) {
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	fmt.Fprintf(conn, "GET /mqtt?%s HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Protocol: mqtt\r\n%s\r\n", query, conn.RemoteAddr(), headers)
	p := &mqttPeer{t, conn, bufio.NewReader(conn)}
	first, _ := p.in.ReadString('\n')
	for line := "x"; strings.TrimSpace(line) != ""; line, _ = p.in.ReadString('\n') {
	}
	return p, strings.TrimSpace(first)
}

// expect sends a packet, if any, in one masked frame and compares the answer.
func (p *mqttPeer) expect(packet, answer string) {
	p.t.Helper()
	if packet != "" {
		_, _ = p.conn.Write(append([]byte{0x82, 0x80 | byte(len(packet)), 0, 0, 0, 0}, packet...))
	}
	var head [2]byte
	_, err := io.ReadFull(p.in, head[:])
	got := make([]byte, head[1])
	if _, more := io.ReadFull(p.in, got); err != nil || more != nil || !strings.HasPrefix(string(got), answer) {
		p.t.Fatalf("answer %q, want %q (%v)", got, answer, err)
	}
}

func mqttString(text string) string {
	return string(binary.BigEndian.AppendUint16(nil, uint16(len(text)))) + text
}

func mqttPacket(first byte, body string) string {
	return string([]byte{first, byte(len(body))}) + body
}

func mqttConnect(client string) string {
	return mqttPacket(0x10, mqttString("MQTT")+"\x04\x02\x00\x3c"+mqttString(client))
}

// A signed client receives what the Publish operation and another client
// publish, and IAM policies decide what a participant's client may do.
func TestIoTMessagesReachMQTTSubscribers(t *testing.T) {
	native, closeState, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeState() }()
	token := strings.Repeat("m", 64)
	access, err := NewAccess(native, token, false)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(access)
	defer srv.Close()

	now := time.Now().UTC().Format("20060102T150405Z")
	scope := now[:8] + "/us-east-1/iotdevicegateway/aws4_request"
	query := "X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=TCSIMOPERATOR%2F" + url.QueryEscape(scope) + "&X-Amz-Date=" + now + "&X-Amz-SignedHeaders=host"
	hash := func(text string) string { sum := sha256.Sum256([]byte(text)); return hex.EncodeToString(sum[:]) }
	key := []byte("AWS4" + token)
	request := hash("GET\n/mqtt\n" + query + "\nhost:" + srv.Listener.Addr().String() + "\n\nhost\n" + hash(""))
	for _, part := range append(strings.Split(scope, "/"), "AWS4-HMAC-SHA256\n"+now+"\n"+scope+"\n"+request) {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	if _, answer := dialMQTT(t, srv, query+"&X-Amz-Signature="+hash("forged"), ""); !strings.Contains(answer, " 403 ") {
		t.Fatal("forged signature:", answer)
	}
	app, answer := dialMQTT(t, srv, query+"&X-Amz-Signature="+hex.EncodeToString(key), "")
	if !strings.Contains(answer, " 101 ") {
		t.Fatal("signed URL:", answer)
	}
	app.expect(mqttConnect("app"), "\x20\x02\x00\x00")
	app.expect(mqttPacket(0x82, "\x00\x01"+mqttString("sensor/#")+"\x01"+mqttString("$aws/things/a")+"\x01"), "\x90\x04\x00\x01\x01\x80")

	operator := map[string]string{"X-Simulator-Token": token, "Authorization": "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/iotdata/aws4_request, SignedHeaders=host, Signature=0"}
	status(t, srv, "POST", "/topics/sensor%2Fa?qos=1&retain=true", "21", 200, operator)
	app.expect("", "\x32\x0e\x00\x08sensor/a\x00\x0121")
	status(t, srv, "POST", "/topics/sensor%2Fa?contentType=text", "21", 400, operator)

	policy := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["iot:Connect","iot:Publish","iot:Subscribe","iot:Receive"],"Resource":["arn:aws:iot:us-east-1:000000000000:client/device","arn:aws:iot:us-east-1:000000000000:topic*/sensor/*"]}]}`
	status(t, srv, "PUT", "/_simulator/v1/iam/principals/device/policy", policy, 200, map[string]string{"X-Simulator-Token": token})
	var session struct{ AccessToken string }
	if err := json.Unmarshal(status(t, srv, "POST", "/_simulator/v1/access", `{"Principal":"device"}`, 200, map[string]string{"X-Simulator-Token": token}), &session); err != nil {
		t.Fatal(err)
	}
	dummy := strings.Replace(query, "TCSIMOPERATOR", "TCSIMEXAMPLE", 1)
	other, _ := dialMQTT(t, srv, dummy, "X-Simulator-Token: "+session.AccessToken+"\r\n")
	other.expect(mqttConnect("other"), "\x20\x02\x00\x05")
	device, _ := dialMQTT(t, srv, dummy, "X-Simulator-Token: "+session.AccessToken+"\r\n")
	device.expect(mqttConnect("device"), "\x20\x02\x00\x00")
	device.expect(mqttPacket(0x82, "\x00\x02"+mqttString("sensor/a")+"\x00"), "\x90\x03\x00\x02\x00")
	device.expect("", "\x31\x0c\x00\x08sensor/a21") // retained, at the granted QoS
	device.expect(mqttPacket(0x32, mqttString("sensor/b")+"\x00\x07on"), "\x40\x02\x00\x07")
	app.expect("", "\x32\x0e\x00\x08sensor/b\x00\x02on")
	device.expect(mqttPacket(0x32, mqttString("door")+"\x00\x08open"), "\x03\xf0IAM evaluation")
	_, _ = app.conn.Write([]byte{0x82, 0}) // an unmasked frame
	app.expect("", "\x03\xeaThe WebSocket frame")
}
