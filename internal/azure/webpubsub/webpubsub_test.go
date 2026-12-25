package webpubsub

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/websocket"
)

const (
	management = "2024-03-01"
	hub        = "/live/api/hubs/chat"
	ver        = "?api-version=" + version
)

type fixture struct {
	*datatest.Host
	t       *testing.T
	handler *Handler
	server  *httptest.Server
	revoked atomic.Pointer[string] // a part of the URL of the clients whose token ended
}

func start(t *testing.T) *fixture {
	f := &fixture{t: t}
	f.Host = datatest.New(t, ResourceType, func(db *sql.DB, cfg dataplane.Config) (_ http.Handler, err error) {
		f.handler, err = New(db, cfg, "/base")
		return f.handler, err
	})
	f.Resource(management, "live", map[string]any{"location": "eastus"})
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.handler.ServeHTTP(w, r.WithContext(provider.WithLiveCredential(r.Context(), func(ctx context.Context) (context.Context, error) {
			if part := f.revoked.Load(); part != nil && strings.Contains(r.URL.RequestURI(), *part) {
				return nil, errors.New("revoked")
			}
			return ctx, nil
		})))
	}))
	t.Cleanup(f.server.Close)
	return f
}

type client struct {
	t    *testing.T
	conn net.Conn
	in   *bufio.Reader
	id   string
}

// dial opens a WebSocket connection and wants the status of its answer.
func (f *fixture) dial(path, protocol string, status int) *client {
	f.t.Helper()
	conn, err := net.Dial("tcp", f.server.Listener.Addr().String())
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if protocol != "" {
		protocol = "Sec-WebSocket-Protocol: " + protocol + "\r\n"
	}
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: test\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n%s\r\n", path, base64.StdEncoding.EncodeToString(make([]byte, 16)), protocol)
	c := &client{t: f.t, conn: conn, in: bufio.NewReader(conn)}
	response, err := http.ReadResponse(c.in, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	if response.StatusCode != status {
		body, _ := io.ReadAll(response.Body)
		f.t.Fatalf("%s: %d %s, want %d", path, response.StatusCode, body, status)
	}
	return c
}

// join opens a client of the JSON subprotocol and reads who it is.
func (f *fixture) join() *client {
	f.t.Helper()
	c := f.dial("/live/client/hubs/chat", subprotocol, 101)
	_, data := c.read()
	var hello struct{ Type, Event, UserID, ConnectionID string }
	if json.Unmarshal(data, &hello) != nil || hello.Type != "system" || hello.Event != "connected" || hello.UserID != "owner" || hello.ConnectionID == "" {
		f.t.Fatalf("the first message is %s", data)
	}
	c.id = hello.ConnectionID
	return c
}

func (c *client) write(op byte, data string) {
	c.t.Helper()
	frame := []byte{0x80 | op, 0x80 | byte(min(len(data), 126))}
	if len(data) >= 126 {
		if len(data) >= 1<<16 {
			frame = binary.BigEndian.AppendUint64([]byte{0x80 | op, 0x80 | 127}, uint64(len(data)))
		} else {
			frame = binary.BigEndian.AppendUint16(frame, uint16(len(data)))
		}
	}
	if _, err := c.conn.Write(append(append(frame, 0, 0, 0, 0), data...)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) read() (byte, []byte) {
	c.t.Helper()
	header := make([]byte, 2)
	if _, err := io.ReadFull(c.in, header); err != nil {
		c.t.Fatal(err)
	}
	size := uint64(header[1])
	if header[1] >= 126 {
		length := make([]byte, 8)
		if _, err := io.ReadFull(c.in, length[8-map[byte]int{126: 2, 127: 8}[header[1]]:]); err != nil {
			c.t.Fatal(err)
		}
		size = binary.BigEndian.Uint64(length)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(c.in, data); err != nil {
		c.t.Fatal(err)
	}
	return header[0] & 15, data
}

// want checks the next text messages.
func (c *client) want(messages ...string) {
	c.t.Helper()
	for _, message := range messages {
		if op, data := c.read(); op != websocket.Text || string(data) != message {
			c.t.Fatalf("got %d %.400s, want %s", op, data, message)
		}
	}
}

// ends checks that the connection ends with the code and the reason.
func (c *client) ends(code uint16, reason string) {
	c.t.Helper()
	op, data := c.read()
	if op != websocket.Close || binary.BigEndian.Uint16(data) != code || !strings.Contains(string(data[2:]), reason) {
		c.t.Fatalf("got %d %q, want the end with %d %s", op, data, code, reason)
	}
}

func ack(id int) string { return fmt.Sprintf(`{"type":"ack","ackId":%d,"success":true}`, id) }

func nack(id int, name string) string {
	return fmt.Sprintf(`{"type":"ack","ackId":%d,"success":false,"error":{"name":"%s"`, id, name)
}

func (c *client) wantPrefix(prefix string) {
	c.t.Helper()
	if _, data := c.read(); !strings.HasPrefix(string(data), prefix) {
		c.t.Fatalf("got %.400s, want %s", data, prefix)
	}
}

func (f *fixture) grant(c *client, action, target string) {
	f.t.Helper()
	f.Want("PUT "+hub+"/permissions/"+action+"/connections/"+c.id+ver+target, "", 200)
}

func TestClients(t *testing.T) {
	f := start(t)
	a, b := f.join(), f.join()
	a.write(websocket.Text, `{"type":"ping"}`)
	a.want(`{"type":"pong"}`)
	a.write(websocket.Text, `{"type":"joinGroup","group":"g","ackId":1}`)
	a.wantPrefix(nack(1, "Forbidden"))
	f.grant(a, joinLeave, "&targetName=g")
	a.write(websocket.Text, `{"type":"joinGroup","group":"other","ackId":2}`)
	a.wantPrefix(nack(2, "Forbidden"))
	// The refused request did not use up its ackId.
	a.write(websocket.Text, `{"type":"joinGroup","group":"g","ackId":1}`)
	a.want(ack(1))
	b.write(websocket.Text, `{"type":"sendToGroup","group":"g","data":1,"ackId":1}`)
	b.wantPrefix(nack(1, "Forbidden"))
	f.grant(b, sendTo, "")
	f.grant(b, joinLeave, "")
	b.write(websocket.Text, `{"type":"joinGroup","group":"g","ackId":2}`)
	b.want(ack(2))
	b.write(websocket.Text, `{"type":"sendToGroup","group":"g","noEcho":true,"data":{"a":"<1>"},"ackId":3}`)
	b.write(websocket.Text, `{"type":"sendToGroup","group":"g","noEcho":true,"data":0,"ackId":3}`)
	b.write(websocket.Binary, `{"type":"sendToGroup","group":"g","dataType":"text","data":"hi"}`)
	b.write(websocket.Text, `{"type":"sendToGroup","group":"g","noEcho":true,"dataType":"binary","data":"AQI="}`)
	b.want(ack(3))
	b.wantPrefix(nack(3, "Duplicate"))
	const from = `{"type":"message","from":"group","group":"g",`
	b.want(from + `"dataType":"text","data":"hi","fromUserId":"owner"}`)
	a.want(from+`"dataType":"json","data":{"a":"<1>"},"fromUserId":"owner"}`, from+`"dataType":"text","data":"hi","fromUserId":"owner"}`,
		from+`"dataType":"binary","data":"AQI=","fromUserId":"owner"}`)
	a.write(websocket.Text, `{"type":"leaveGroup","group":"g","ackId":4}`)
	a.want(ack(4))
	b.write(websocket.Text, `{"type":"sendToGroup","group":"g","noEcho":true,"data":2,"ackId":5}`)
	b.want(ack(5))
	b.write(websocket.Text, `{"type":"event","event":"order","data":1,"ackId":6}`)
	b.wantPrefix(nack(6, "NoEventHandler"))
	b.write(websocket.Text, `{"type":"sendToGroup","group":"g","stream":{"streamId":"s"}}`)
	b.wantPrefix(`{"type":"streamClosed","streamId":"s","error":{"name":"BadRequest"`)
	// a got none of these. A message in another form ends the connection.
	a.write(websocket.Text, `{"type":"joinGroup","group":"g","extra":1}`)
	a.wantPrefix(`{"type":"system","event":"disconnected","message":"The message is not`)
	a.ends(1008, "The message is not")
	f.Want("HEAD "+hub+"/connections/"+a.id+ver, "", 404)

	silent := f.dial("/live/client/hubs/chat?webpubsub_mode=sendToGroup&group=g", "", 101)
	silent.write(websocket.Text, "not published")
	silent.ends(1008, "permission")
	// Simple clients get the data alone, and publish what they send.
	listener := f.dial("/live/client/?hub=chat", "", 101)
	talker := f.dial("/live/client/hubs/chat?webpubsub_mode=sendToGroup&group=g", "", 101)
	f.Want("PUT "+hub+"/users/owner/groups/g"+ver, "", 200)
	f.Want("DELETE "+hub+"/groups/g/connections/"+b.id+ver, "", 204)
	f.Want("POST "+hub+"/:send"+ver, `{ "a": 1 }`, 202)
	listener.want(`{ "a": 1 }`)
	talker.want(`{ "a": 1 }`)
	b.want(`{"type":"message","from":"server","dataType":"json","data":{"a":1}}`)
	for _, m := range f.members("g") {
		f.Want("PUT "+hub+"/permissions/sendToGroup/connections/"+m+ver+"&targetName=g", "", 200)
	}
	talker.write(websocket.Text, "plain")
	listener.want("plain")
	talker.want("plain")
	listener.write(websocket.Text, "nobody listens")
	listener.ends(1008, "no event handler")
	talker.write(websocket.Close, "\x03\xe8")
	talker.ends(1000, "")
}

func (f *fixture) members(group string) []string {
	f.t.Helper()
	var page struct {
		Value []struct{ ConnectionID, UserID string }
	}
	if err := json.Unmarshal(f.Want("GET "+hub+"/groups/"+group+"/connections"+ver, "", 200).Body.Bytes(), &page); err != nil {
		f.t.Fatal(err)
	}
	var ids []string
	for _, m := range page.Value {
		ids = append(ids, m.ConnectionID)
	}
	return ids
}

func TestService(t *testing.T) {
	f := start(t)
	a, b := f.join(), f.join()
	server := func(dataType, data string) string {
		return `{"type":"message","from":"server","dataType":"` + dataType + `","data":` + data + `}`
	}
	group := func(data string) string {
		return `{"type":"message","from":"group","group":"g","dataType":"json","data":` + data + `}`
	}
	f.Want("HEAD /live/api/health"+ver, "", 200)
	f.Want("POST "+hub+"/:send"+ver+"&excluded="+b.id+"&excluded=x", "1", 202)
	f.Want("POST "+hub+"/connections/"+b.id+"/:send"+ver, "2", 202)
	f.Want("POST "+hub+"/users/owner/:send"+ver+"&filter=connectionId+ne+'"+b.id+"'&messageTtlSeconds=60", "3", 202)
	f.Want("POST "+hub+"/users/nobody/:send"+ver, "4", 202)
	f.Want("POST /live/api/hubs/other/:send"+ver, "5", 202)
	datatest.Check(t, "text", f.Call("POST "+hub+"/:send"+ver, "hi", "Content-Type: text/plain; charset=utf-8"), 202)
	datatest.Check(t, "bytes", f.Call("POST "+hub+"/:send"+ver, "\x01\xff", "Content-Type: application/octet-stream"), 202)
	a.want(server("json", "1"), server("json", "3"), server("text", `"hi"`), server("binary", `"Af8="`))
	b.want(server("json", "2"), server("text", `"hi"`), server("binary", `"Af8="`))

	// Its time ended while it waited, so it is not sent.
	f.handler.mu.Lock()
	for c := range f.handler.connections {
		f.handler.deliver([]*connection{c}, message{dataType: textData, data: []byte("late"), until: time.Now().Add(-time.Second)})
	}
	f.handler.mu.Unlock()

	f.Want("HEAD "+hub+"/groups/g"+ver, "", 404)
	f.Want("PUT "+hub+"/groups/g/connections/"+a.id+ver, "", 200)
	f.Want("HEAD "+hub+"/groups/g"+ver, "", 200)
	f.Want("POST "+hub+"/:addToGroups"+ver, `{"groups":["g","h"],"filter":"not ('g' in groups)"}`, 200)
	f.Want("POST "+hub+"/groups/g/:send"+ver+"&filter='h'+in+groups", "6", 202)
	b.want(group("6"))
	first, last := min(a.id, b.id), max(a.id, b.id)
	page := f.Want("GET "+hub+"/groups/g/connections"+ver+"&maxpagesize=1", "", 200, `"nextLink":"http://example.com/base/live/api/hubs/chat/groups/g/connections?`, `"value":[{"connectionId":"`+first+`","userId":"owner"}]`)
	var next struct{ NextLink string }
	if err := json.Unmarshal(page.Body.Bytes(), &next); err != nil {
		t.Fatal(err)
	}
	if body := f.Want("GET "+strings.TrimPrefix(next.NextLink, "http://example.com/base"), "", 200, last).Body.String(); strings.Contains(body, first) || strings.Contains(body, "nextLink") {
		t.Fatalf("the second page is %s", body)
	}
	if body := f.Want("GET "+hub+"/groups/g/connections"+ver+"&top=1", "", 200, first).Body.String(); strings.Contains(body, last) || strings.Contains(body, "nextLink") {
		t.Fatalf("one connection is %s", body)
	}
	f.Want("POST "+hub+"/:removeFromGroups"+ver, `{"groups":["g"],"filter":"connectionId eq '`+b.id+`'"}`, 200)
	f.Want("DELETE "+hub+"/connections/"+a.id+"/groups"+ver, "", 204)
	f.Want("HEAD "+hub+"/groups/g"+ver, "", 404)
	f.Want("HEAD "+hub+"/groups/h"+ver, "", 200)

	check := "HEAD " + hub + "/permissions/sendToGroup/connections/" + a.id + ver
	f.Want(check, "", 404)
	f.grant(a, sendTo, "&targetName=g")
	f.Want(check+"&targetName=g", "", 200)
	f.Want(check+"&targetName=h", "", 404)
	f.Want(check, "", 404)
	f.Want(strings.Replace(check, "HEAD", "DELETE", 1)+"&targetName=g", "", 204)
	f.Want(check+"&targetName=g", "", 404)

	for i := range maxGrants {
		f.grant(a, joinLeave, fmt.Sprintf("&targetName=%d", i))
	}
	f.grant(a, joinLeave, "&targetName=0")
	f.Want("PUT "+hub+"/permissions/sendToGroup/connections/"+a.id+ver+"&targetName=g", "", 429, "TooManyRequests")

	f.Want("HEAD "+hub+"/users/owner"+ver, "", 200)
	f.Want("DELETE "+hub+"/connections/"+a.id+ver+"&reason=goodbye", "", 204)
	a.want(`{"type":"system","event":"disconnected","message":"goodbye"}`)
	a.ends(1000, "goodbye")
	f.Want("POST "+hub+"/groups/h/:closeConnections"+ver+"&excluded="+b.id, "", 204)
	f.Want("HEAD "+hub+"/connections/"+b.id+ver, "", 200)
	f.Want("POST "+hub+"/:closeConnections"+ver, "", 204)
	b.want(`{"type":"system","event":"disconnected","message":"ClosedByAppServer"}`)
	b.ends(1000, "")
	f.Want("HEAD "+hub+"/users/owner"+ver, "", 404)
}

func TestRefusals(t *testing.T) {
	f := start(t)
	for _, c := range []struct {
		request, body string
		status        int
		code          string
	}{
		{"POST " + hub + "/:generateToken" + ver + "&role=a&role=b", "", 501, "NotImplemented"},
		{"POST " + hub + "/:send" + ver + "&access_token=x", "1", 401, "Unauthorized"},
		{"POST " + hub + "/:send?api-version=2021-10-01", "1", 400, "BadRequest"},
		{"POST " + hub + "/:send" + ver + "&other=1", "1", 400, "BadRequest"},
		{"POST " + hub + "/:send" + ver + "&messageTtlSeconds=301", "1", 400, "BadRequest"},
		{"POST " + hub + "/:send" + ver + "&filter=userId", "1", 400, "BadRequest"},
		{"POST " + hub + "/:send" + ver, "1,2", 400, "BadRequest"},
		{"POST " + hub + "/:send" + ver, strings.Repeat("1", maxMessage+1), 413, "PayloadTooLarge"},
		{"GET " + hub + "/:send" + ver, "", 405, "MethodNotAllowed"},
		{"POST /live/api/hubs/1st/:send" + ver, "1", 400, "BadRequest"},
		{"POST /none/api/hubs/chat/:send" + ver, "1", 404, "NotFound"},
		{"POST " + hub + "/groups/a%2Fb/:send" + ver, "1", 400, "BadRequest"},
		{"POST " + hub + "/unknown" + ver, "1", 404, "NotFound"},
		{"POST " + hub + "/:addToGroups" + ver, `{"groups":[]}`, 400, "BadRequest"},
		{"PUT " + hub + "/groups/" + strings.Repeat("g", maxGroupName+1) + "/connections/x" + ver, "", 400, "BadRequest"},
		{"PUT " + hub + "/groups/g/connections/x" + ver, "", 404, "NotFound"},
		{"PUT " + hub + "/permissions/other/connections/x" + ver, "", 400, "BadRequest"},
		{"PUT " + hub + "/permissions/sendToGroup/connections/x" + ver, "", 404, "NotFound"},
		{"GET /live/clients/mqtt/hubs/chat", "", 501, "NotImplemented"},
		{"GET /live/client/hubs/chat", "", 400, "BadRequest"},
	} {
		w := f.Want(c.request, c.body, c.status, `{"code":"`+c.code+`","message":`)
		if w.Header().Get("x-ms-error-code") != c.code {
			t.Errorf("%s: the header has %q", c.request, w.Header().Get("x-ms-error-code"))
		}
	}
	datatest.Check(t, "key", f.Call("POST "+hub+"/:send"+ver, "1", "Authorization: Bearer x"), 401, "Unauthorized")
	datatest.Check(t, "media", f.Call("POST "+hub+"/:send"+ver, "1", "Content-Type: text/html"), 415)
	for path, status := range map[string]int{"?access_token=x": 401, "?webpubsub_mode=other": 400, "?webpubsub_mode=sendToGroup": 400, "?group=g": 400, "?other=1": 400} {
		f.dial("/live/client/hubs/chat"+path, "", status)
	}
	f.dial("/live/client/hubs/chat", "json.reliable.webpubsub.azure.v1", 400)
	f.dial("/live/client/hubs/chat", "json.reliable.webpubsub.azure.v1, "+subprotocol, 101)
	f.dial("/none/client/hubs/chat", subprotocol, 404)
	f.dial("/live/client/", "", 400)
	type object = map[string]any
	for _, c := range []struct {
		properties object
		rest, dial int
	}{
		{object{"resourceStopped": "true"}, 503, 503},
		{object{"publicNetworkAccess": "Disabled", "networkACLs": object{"defaultAction": "Allow"}}, 403, 403},
		{object{"networkACLs": object{"defaultAction": "Deny"}}, 403, 403},
		{object{"networkACLs": object{"defaultAction": "Deny", "publicNetwork": object{"allow": []any{"ClientConnection"}}}}, 403, 101},
		{object{"networkACLs": object{"defaultAction": "Allow", "publicNetwork": object{"deny": []any{"ClientConnection"}}}}, 202, 403},
	} {
		f.Resource(management, "live", object{"location": "eastus", "properties": c.properties})
		f.Want("POST "+hub+"/:send"+ver, "1", c.rest)
		f.dial("/live/client/hubs/chat", subprotocol, c.dial)
	}

	other := start(t)
	other.Subject = "outsider"
	for _, name := range []string{"live", "none"} {
		other.Want("POST /"+name+"/api/hubs/chat/:send"+ver, "1", 403, "Forbidden")
		other.dial("/"+name+"/client/hubs/chat", subprotocol, 403)
	}
	other.Subject = ""
	other.Want("POST "+hub+"/:send"+ver, "1", 401, "Unauthorized")
}

func TestLimits(t *testing.T) {
	f := start(t)
	h := &f.handler.hubs
	at := space{key: "k", hub: "chat"}
	open := func() *connection { return h.open(t.Context(), at, "owner", false, "") }
	c := open()
	for range maxConnections - 1 {
		open()
	}
	if open() != nil {
		t.Fatal("there is one connection too many")
	}
	f.dial("/live/client/hubs/chat", "", 429)

	h.mu.Lock()
	defer h.mu.Unlock()
	names := make([]string, maxGroups)
	for i := range names {
		names[i] = fmt.Sprint(i)
	}
	if err := h.join([]*connection{c}, at, names); err != nil {
		t.Fatal(err)
	}
	if h.join([]*connection{c}, at, []string{"0", "new"}) == nil || h.groups[groupKey{at, "new"}] != nil {
		t.Fatal("there is one group too many")
	}
	for id := range uint64(maxAckIDs + 1) {
		c.remember(id)
	}
	if _, old := c.acked[0]; old || len(c.acked) != maxAckIDs {
		t.Fatalf("%d ackIds are remembered", len(c.acked))
	}
	// Empty frames count too.
	flooded := &connection{space: at, wake: make(chan struct{}, 1)}
	for range maxBacklog / frameWeight {
		h.push(flooded, frame{op: websocket.Pong})
	}
	if flooded.ended {
		t.Fatal("the client is disconnected too early")
	}
	if h.push(flooded, frame{op: websocket.Pong}); !flooded.ended {
		t.Fatal("empty frames wait without a limit")
	}
	// One message of any size waits, and the next one is too much.
	big := message{dataType: binaryData, data: make([]byte, maxBacklog+1)}
	h.deliver([]*connection{c}, big)
	if c.ended || len(c.queue) != 1 {
		t.Fatal("the first message did not wait")
	}
	h.deliver([]*connection{c}, big)
	if !c.ended || len(h.groups) != 0 || len(c.queue) != 1 || c.queue[0].op != websocket.Close {
		t.Fatalf("the slow client is still connected: %v, %d groups", c.ended, len(h.groups))
	}
}

func TestEnd(t *testing.T) {
	f := start(t)
	a := f.join()
	talker := f.dial("/live/client/hubs/chat?webpubsub_mode=sendToGroup&group=g", "", 101)
	f.Want("PUT "+hub+"/users/owner/groups/g"+ver, "", 200)
	for _, m := range f.members("g") {
		f.Want("PUT "+hub+"/permissions/sendToGroup/connections/"+m+ver, "", 200)
	}
	simple, every := "webpubsub_mode", "/live/client/"
	f.revoked.Store(&simple)
	talker.write(websocket.Text, "not published")
	talker.ends(1008, "The access token expired")
	f.revoked.Store(&every)
	f.Want("POST "+hub+"/:send"+ver, "1", 202)
	a.wantPrefix(`{"type":"system","event":"disconnected","message":"The access token expired`)
	a.ends(1008, "The access token expired")
	f.revoked.Store(nil)

	b := f.join()
	if err := f.handler.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.Want("HEAD "+hub+"/connections/"+b.id+ver, "", 200)
	f.Delete(management, "live")
	f.Resource(management, "live", map[string]any{"location": "eastus"})
	// The clients of the deleted resource are strangers to the new one.
	f.Want("HEAD "+hub+"/connections/"+b.id+ver, "", 404)
	f.Want("POST "+hub+"/:send"+ver, "1", 202)
	if err := f.handler.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	b.wantPrefix(`{"type":"system","event":"disconnected","message":"The Web PubSub resource was deleted`)
	b.ends(1001, "deleted")

	// The length is refused before the data arrive.
	c := f.join()
	if _, err := c.conn.Write(binary.BigEndian.AppendUint64([]byte{0x81, 0x80 | 127}, maxMessage+1)); err != nil {
		t.Fatal(err)
	}
	c.wantPrefix(`{"type":"system","event":"disconnected","message":"A message has at most`)

	d := f.join()
	f.Resource(management, "live", map[string]any{"location": "eastus", "properties": map[string]any{"publicNetworkAccess": "Disabled"}})
	if err := f.handler.sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	d.wantPrefix(`{"type":"system","event":"disconnected","message":"The Web PubSub resource was deleted`)
	d.ends(1001, "closed to clients")
	f.Resource(management, "live", map[string]any{"location": "eastus"})

	e := f.join()
	stopping, stop := context.WithCancel(t.Context())
	stop()
	f.handler.Run(stopping)
	e.wantPrefix(`{"type":"system","event":"disconnected","message":"ServiceReload"`)
	e.ends(1001, "ServiceReload")
}

func TestFilter(t *testing.T) {
	c := &connection{user: "User-1", id: "abc", groups: map[string]*group{"g": nil, "h": nil}}
	for text, want := range map[string]any{
		"": true, "true": true, "userId eq 'User-1'": true, "USERID eq 'user-1'": false, "tolower(userId) eq 'user-1'": true,
		"userId ne null": true, "null eq userId": false, "userId eq 'it''s'": false,
		"'g' in groups and not ('x' in (groups))": true, "'x' in groups or 'h' in groups": true, "userId in ('a', 'User-1')": true,
		"false and false or true": true, "true or false and false": true, "(true or false) and false": false,
		"length(groups) gt 1 and length(userId) le 6": true, "length(groups) ge 3": false, "indexof(userId,'-') eq 4": true, "indexof(userId,'x') lt 0": true,
		"startswith(userId,'User') and endswith(userId,'1') and contains(userId,'er-')": true, "substring(userId,5) eq '1'": true, "substring(userId,1,2) eq 'se'": true,
		"concat(trim(' a '),'b') eq 'ab'": true, "toupper(connectionId) eq 'ABC'": true, "not (length(userId) gt 6)": true,
		"userId": nil, "length(userId)": nil, "not length(userId) gt 5": nil, "userId eq 1": nil, "userId gt 'a'": nil, "userId eq 'a": nil, "userId = 'a'": nil,
		"userId eq 'a' 'b'": nil, "unknown eq 'a'": nil, "length() eq 1": nil, "f(userId) eq 1": nil, "groups eq null": nil, "1 in groups": nil, "true and": nil,
		"length(userId) eq 99999999999999999999": nil, strings.Repeat("(", 60) + "true" + strings.Repeat(")", 60): nil, strings.Repeat("not ", 60) + "(true)": nil,
		"true" + strings.Repeat(" or true", maxFilterParts/2): nil, "'" + strings.Repeat("a", maxFilter) + "' eq userId": nil,
	} {
		selects, err := compileFilter(text)
		if want == nil {
			if err == nil {
				t.Errorf("%.60s is accepted", text)
			}
		} else if err != nil || selects(c) != want {
			t.Errorf("%s: %v, want %v", text, err, want)
		}
	}
}
