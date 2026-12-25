package server

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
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

// presignMQTT returns the query of a presigned /mqtt URL and its signature.
func presignMQTT(srv *httptest.Server, id, secret string) (query, signature string) {
	now := time.Now().UTC().Format("20060102T150405Z")
	scope := now[:8] + "/us-east-1/iotdevicegateway/aws4_request"
	query = "X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" + id + "%2F" + url.QueryEscape(scope) + "&X-Amz-Date=" + now + "&X-Amz-SignedHeaders=host"
	return query, signCanonical(secret, now, scope, "GET\n/mqtt\n"+query+"\nhost:"+srv.Listener.Addr().String()+"\n\nhost\n")
}

// signCanonical signs a canonical request, given without the hash of its empty
// body, as a client does.
func signCanonical(secret, now, scope, canonical string) string {
	hash := func(text string) string { sum := sha256.Sum256([]byte(text)); return hex.EncodeToString(sum[:]) }
	key := []byte("AWS4" + secret)
	for _, part := range append(strings.Split(scope, "/"), "AWS4-HMAC-SHA256\n"+now+"\n"+scope+"\n"+hash(canonical+hash(""))) {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	return hex.EncodeToString(key)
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

	query, signature := presignMQTT(srv, "TCSIMOPERATOR", token)
	if _, answer := dialMQTT(t, srv, query+"&X-Amz-Signature="+strings.Repeat("0", 64), ""); !strings.Contains(answer, " 403 ") {
		t.Fatal("forged signature:", answer)
	}
	app, answer := dialMQTT(t, srv, query+"&X-Amz-Signature="+signature, "")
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

	// The policy of its role, read again for every packet, decides for a role
	// session, and not the stored policy of the same name.
	var denied, gone, slow, changing atomic.Bool
	checked := make(chan struct{}, 8)
	credentials, err := access.sdk.Issue(aws.STSSessionRequest{Principal: "device", RoleARN: "arn:aws:iam::000000000000:role/device", RoleID: "AROA-device", SessionName: "drill", Duration: 15 * time.Minute,
		Validate: func(context.Context) error {
			if gone.Load() {
				return errors.New("the role is gone")
			}
			if slow.Load() {
				checked <- struct{}{}
				time.Sleep(200 * time.Millisecond)
			}
			return nil
		}, Snapshot: func(context.Context) (core.Policy, error) {
			policy := core.Policy{Version: "2012-10-17", Statement: []core.Statement{{Effect: "Allow", Action: core.StringList{"iot:*"}, Resource: core.StringList{"*"}}}}
			if denied.Load() {
				policy.Statement = append(policy.Statement, core.Statement{Effect: "Deny", Action: core.StringList{"iot:Subscribe", "iot:RetainPublish"}, Resource: core.StringList{"*"}})
			}
			if changing.Load() { // right after this read
				denied.Store(true)
			}
			return policy, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	query, signature = presignMQTT(srv, credentials.AccessKeyID, credentials.SecretAccessKey)
	query += "&X-Amz-Signature=" + signature
	if _, answer := dialMQTT(t, srv, query, ""); !strings.Contains(answer, " 403 ") {
		t.Fatal("role session without its token:", answer)
	}
	role, _ := dialMQTT(t, srv, query+"&X-Amz-Security-Token="+url.QueryEscape(credentials.SessionToken), "")
	role.expect(mqttConnect("role"), "\x20\x02\x00\x00")
	role.expect(mqttPacket(0x82, "\x00\x01"+mqttString("door")+"\x00"), "\x90\x03\x00\x01\x00")
	status(t, srv, "POST", "/topics/door", "open", 200, operator)
	role.expect("", "\x30\x0a\x00\x04dooropen")

	// A rule acts on the message of a client and answers with its own role.
	iam := map[string]string{"X-Simulator-Token": token, "Content-Type": "application/x-www-form-urlencoded", "Authorization": strings.Replace(operator["Authorization"], "iotdata", "iam", 1)}
	for _, form := range []string{
		"Action=CreateRole&AssumeRolePolicyDocument=" + url.QueryEscape(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"iot.amazonaws.com"},"Action":"sts:AssumeRole"}]}`),
		"Action=PutRolePolicy&PolicyName=door&PolicyDocument=" + url.QueryEscape(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iot:Publish","Resource":"arn:aws:iot:us-east-1:000000000000:topic/door"}]}`),
	} {
		status(t, srv, "POST", "/", form+"&Version=2010-05-08&RoleName=rules", 200, iam)
	}
	status(t, srv, "POST", "/rules/answer", `{"sql":"SELECT clientid() AS id FROM 'bell/+'","actions":[{"republish":{"topic":"door","roleArn":"arn:aws:iam::000000000000:role/rules"}}]}`, 200,
		map[string]string{"X-Simulator-Token": token, "Authorization": strings.Replace(operator["Authorization"], "iotdata", "iot", 1)})
	role.expect(mqttPacket(0x30, mqttString("bell/1")+"ring"), "\x30\x13\x00\x04door"+`{"id":"role"}`)

	// A client that connects again publishes after the Will of its former
	// connection, whether it ended that one or the network did.
	own := "X-Simulator-Token: " + token + "\r\n"
	watch, _ := dialMQTT(t, srv, dummy, own)
	watch.expect(mqttConnect("watch"), "\x20\x02\x00\x00")
	watch.expect(mqttPacket(0x82, "\x00\x01"+mqttString("state")+"\x00"), "\x90\x03\x00\x01\x00")
	for _, broken := range []bool{false, true} {
		former, _ := dialMQTT(t, srv, query+"&X-Amz-Security-Token="+url.QueryEscape(credentials.SessionToken), "")
		former.expect(mqttPacket(0x10, mqttString("MQTT")+"\x04\x26\x00\x3c"+mqttString("dev")+mqttString("state")+mqttString("off")), "\x20\x02\x00\x00")
		slow.Store(true)
		if broken {
			for len(checked) > 0 {
				<-checked
			}
			_ = former.conn.Close()
			<-checked // the Will is on its way
		}
		again, _ := dialMQTT(t, srv, dummy, own)
		again.expect(mqttConnect("dev"), "\x20\x02\x00\x00")
		slow.Store(false)
		again.expect(mqttPacket(0x33, mqttString("state")+"\x00\x01on"), "\x40\x02\x00\x01")
		watch.expect("", "\x30\x0a\x00\x05stateoff")
		watch.expect("", "\x30\x09\x00\x05stateon")
		if got := string(status(t, srv, "GET", "/retainedMessage/state", "", 200, operator)); !strings.Contains(got, `"b24="`) {
			t.Fatalf("retained state after the reconnect: %s", got)
		}
		again.expect("\xe0\x00", "\x03\xe8Disconnected")
	}

	// A retained message waits for others; the policy after that wait decides.
	late, _ := dialMQTT(t, srv, query+"&X-Amz-Security-Token="+url.QueryEscape(credentials.SessionToken), "")
	late.expect(mqttConnect("late"), "\x20\x02\x00\x00")
	changing.Store(true)
	late.expect(mqttPacket(0x33, mqttString("state")+"\x00\x01late"), "\x03\xf0IAM evaluation")
	changing.Store(false)

	// An identity that may not connect cannot take every connection.
	for i := range 26 {
		_, answer := dialMQTT(t, srv, dummy, "X-Simulator-Token: "+session.AccessToken+"\r\n")
		if want := map[bool]string{false: " 101 ", true: " 429 "}[i == 25]; !strings.Contains(answer, want) {
			t.Fatalf("connection %d without CONNECT: %s", i, answer)
		}
	}
	if _, answer := dialMQTT(t, srv, dummy, own); !strings.Contains(answer, " 101 ") {
		t.Fatal("another identity:", answer)
	}

	role.expect(mqttPacket(0x82, "\x00\x02"+mqttString("gate")+"\x00"), "\x90\x03\x00\x02\x80")
	gone.Store(true)
	role.expect("\xc0\x00", "\x03\xf0The credentials")
}
