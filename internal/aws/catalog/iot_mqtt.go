package catalog

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/websocket"
)

// MQTT 3.1.1 over WebSocket for clients that sign with IAM credentials:
// https://docs.aws.amazon.com/iot/latest/developerguide/protocols.html
// https://docs.oasis-open.org/mqtt/mqtt/v3.1.1/os/mqtt-v3.1.1-os.html
//
// One goroutine reads a connection and answers its packets; another sends the
// messages queued for it. A publisher only appends to those queues, so a slow
// subscriber delays nobody else.
const (
	mqttPath = "/mqtt"
	// Documented AWS IoT Core limits:
	// https://docs.aws.amazon.com/general/latest/gr/iot-core.html
	mqttMaxClientID      = 128
	mqttMaxFilters       = 8 // of one SUBSCRIBE
	mqttMaxSubscriptions = 50
	mqttMaxInFlight      = 100 // QoS 1 messages sent and not acknowledged
	mqttMinKeepAlive     = 30
	mqttMaxKeepAlive     = 1200
	mqttLifetime         = 24 * time.Hour
	// Simulator choices.
	mqttMaxConnections = 100
	mqttMaxOpening     = 25 // of one identity, before their CONNECT
	mqttMaxQueued      = 100
	mqttMaxQueuedBytes = 1 << 20
	mqttMaxFrame       = 256 << 10
	mqttMaxPacket      = iotMaxPayload + 1<<10
	mqttWait           = 10 * time.Second // for CONNECT, and for a peer to read a packet
)

// MQTT control packet types.
const (
	mqttConnect     = 1
	mqttConnack     = 2
	mqttPublish     = 3
	mqttPuback      = 4
	mqttSubscribe   = 8
	mqttSuback      = 9
	mqttUnsubscribe = 10
	mqttUnsuback    = 11
	mqttPingreq     = 12
	mqttPingresp    = 13
	mqttDisconnect  = 14
)

const mqttFailure = 0x80 // SUBACK return code

// mqttEnd is why a connection ends: a WebSocket status and its reason.
type mqttEnd struct {
	code   uint16
	reason string
}

func (e *mqttEnd) Error() string { return e.reason }

var (
	mqttDisconnected = &mqttEnd{1000, "Disconnected."}
	mqttStopping     = &mqttEnd{1001, "The simulator is stopping."}
	mqttMalformed    = &mqttEnd{1002, "The packet is not valid MQTT 3.1.1."}
)

// mqttEndOf maps the error that stopped a connection to what its peer is told.
func mqttEndOf(err error) *mqttEnd {
	var end *mqttEnd
	var refused *fault
	var broken *net.OpError
	switch {
	case errors.As(err, &end):
		return end
	case errors.As(err, &refused):
		return &mqttEnd{1008, refused.message}
	case errors.Is(err, websocket.ErrProtocol):
		return &mqttEnd{1002, "The WebSocket frame is not valid."}
	case errors.Is(err, os.ErrDeadlineExceeded):
		return &mqttEnd{1008, "The client did not send or read a packet in time."}
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.As(err, &broken):
		return &mqttEnd{1000, "The client closed the connection."}
	}
	return &mqttEnd{1011, "Simulator state operation failed."}
}

// iotBroker holds the MQTT connections of the process.
type iotBroker struct {
	// retained keeps the change of a retained message and its delivery in one
	// order for the subscribers that read it. It is taken before mu.
	retained sync.Mutex
	mu       sync.Mutex
	open     map[*mqttClient]bool      // true once connected
	clients  map[[2]string]*mqttClient // connected, by Region and client ID
	stopped  bool
	running  sync.WaitGroup
}

func (b *iotBroker) admit(c *mqttClient) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped || len(b.open) >= mqttMaxConnections {
		return false
	}
	// An identity that may not connect cannot keep the others out.
	opening := 0
	for other, connected := range b.open {
		if !connected && other.principal == c.principal {
			opening++
		}
	}
	if opening >= mqttMaxOpening {
		return false
	}
	if b.open == nil {
		b.open, b.clients = map[*mqttClient]bool{}, map[[2]string]*mqttClient{}
	}
	b.open[c] = false
	b.running.Add(1)
	return true
}

func (b *iotBroker) release(c *mqttClient) {
	b.mu.Lock()
	delete(b.open, c)
	b.mu.Unlock()
	b.running.Done()
}

// join connects c and ends the connection that had its client ID. It returns
// once that one published its Will, which would else follow what c publishes.
func (b *iotBroker) join(c *mqttClient) {
	b.mu.Lock()
	key := [2]string{c.region, c.id}
	former := b.clients[key]
	b.clients[key], b.open[c] = c, true
	b.mu.Unlock()
	if former != nil {
		former.end(&mqttEnd{1008, "Another connection uses this client ID."})
		<-former.served
	}
}

func (b *iotBroker) leave(c *mqttClient) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if key := [2]string{c.region, c.id}; b.clients[key] == c {
		delete(b.clients, key)
	}
}

func (b *iotBroker) subscribe(c *mqttClient, filter string, qos byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, known := c.filters[filter]; !known && len(c.filters) >= mqttMaxSubscriptions {
		return false
	}
	c.filters[filter] = qos
	return true
}

func (b *iotBroker) unsubscribe(c *mqttClient, filter string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(c.filters, filter)
}

// deliver queues m once for every matching client, with the highest QoS its
// matching subscriptions were granted, and never waits for one.
func (b *iotBroker) deliver(region string, m iotMessage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key, c := range b.clients {
		if key[0] != region {
			continue
		}
		granted := -1
		for filter, qos := range c.filters {
			if iotTopicMatches(filter, m.topic) {
				granted = max(granted, int(qos))
			}
		}
		if granted >= 0 {
			c.enqueue(iotMessage{topic: m.topic, payload: m.payload, qos: min(m.qos, byte(granted))})
		}
	}
}

// CloseConnections ends every MQTT connection and admits no other. It returns
// once none of them uses the database any more.
func (e *Engine) CloseConnections() {
	b := &e.mqtt
	b.mu.Lock()
	b.stopped = true
	for c := range b.open {
		c.end(mqttStopping)
	}
	b.mu.Unlock()
	b.running.Wait()
}

// mqttClient is one WebSocket connection.
type mqttClient struct {
	e                     *Engine
	b                     *binding
	ctx                   context.Context
	region, principal, id string
	will                  *iotMessage
	filters               map[string]byte // guarded by the broker's mu
	served                chan struct{}   // closed after the Will

	// Read by the connection's own goroutine only.
	frames     *bufio.Reader
	rest       []byte // of the last frame; packets and frames need not align
	fragmented bool
	idle       time.Duration

	out  sync.Mutex // serializes frames
	torn bool       // a frame was sent in part

	mu      sync.Mutex
	conn    net.Conn
	ready   *sync.Cond // signals a change of what follows
	ended   *mqttEnd   // set once
	queue   []iotMessage
	queued  int // payload bytes in queue
	unacked map[uint16]bool
	packet  uint16 // the last packet identifier used
}

// end records why the connection ends and interrupts its reads and writes.
// It never waits for the peer.
func (c *mqttClient) end(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endLocked(err)
}

func (c *mqttClient) endLocked(err error) {
	if c.ended != nil {
		return
	}
	c.ended = mqttEndOf(err)
	c.queue = nil
	if c.conn != nil {
		_ = c.conn.SetDeadline(time.Unix(1, 0))
	}
	c.ready.Broadcast()
}

// limit sets a deadline, unless the connection ends: that deadline stays.
func (c *mqttClient) limit(set func(time.Time) error, wait time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended != nil {
		return c.ended
	}
	return set(time.Now().Add(wait))
}

func (c *mqttClient) send(op byte, data []byte) error {
	c.out.Lock()
	defer c.out.Unlock()
	if err := c.limit(c.conn.SetWriteDeadline, mqttWait); err != nil {
		return err
	}
	err := websocket.WriteFrame(c.conn, op, data)
	c.torn = c.torn || err != nil
	return err
}

// answer sends one MQTT packet.
func (c *mqttClient) answer(kind, flags byte, body ...byte) error {
	packet := []byte{kind<<4 | flags}
	for size := len(body); ; {
		digit := byte(size % 128)
		if size /= 128; size > 0 {
			digit |= 128
		}
		if packet = append(packet, digit); size == 0 {
			break
		}
	}
	return c.send(websocket.Binary, append(packet, body...))
}

func (c *mqttClient) enqueue(m iotMessage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.ended != nil:
	case len(c.queue) < mqttMaxQueued && c.queued+len(m.payload) <= mqttMaxQueuedBytes:
		c.queue = append(c.queue, m)
		c.queued += len(m.payload)
		c.ready.Broadcast()
	case m.qos > 0:
		c.endLocked(&mqttEnd{1008, "The client reads its messages too slowly."})
	}
}

// next waits for a message that may be sent now and gives a QoS 1 message its
// packet identifier.
func (c *mqttClient) next() (iotMessage, uint16, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.ended == nil && (len(c.queue) == 0 || c.queue[0].qos > 0 && len(c.unacked) >= mqttMaxInFlight) {
		c.ready.Wait()
	}
	if c.ended != nil {
		return iotMessage{}, 0, false
	}
	m := c.queue[0]
	c.queue = slices.Delete(c.queue, 0, 1)
	c.queued -= len(m.payload)
	if m.qos == 0 {
		return m, 0, true
	}
	for c.packet++; c.packet == 0 || c.unacked[c.packet]; c.packet++ {
	}
	c.unacked[c.packet] = true
	return m, c.packet, true
}

func (c *mqttClient) acknowledged(id uint16) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.unacked, id)
	c.ready.Broadcast()
}

// deliver sends the queued messages until the connection ends. A message the
// client may no longer receive is skipped.
func (c *mqttClient) deliver() {
	for {
		m, id, ok := c.next()
		if !ok {
			return
		}
		q, err := c.caller()
		if err == nil {
			err = q.authorizeAction("iot:Receive", q.iotNamedARN("topic", m.topic))
		}
		if mqttDenied(err) {
			c.acknowledged(id)
			continue
		}
		if err == nil {
			body := mqttText(m.topic)
			flags := m.qos << 1
			if m.retain {
				flags |= 1
			}
			if m.qos > 0 {
				body = binary.BigEndian.AppendUint16(body, id)
			}
			err = c.answer(mqttPublish, flags, append(body, m.payload...)...)
		}
		if err != nil {
			c.end(err)
			return
		}
	}
}

func mqttText(text string) []byte {
	return append(binary.BigEndian.AppendUint16(nil, uint16(len(text))), text...)
}

func mqttDenied(err error) bool {
	var refused *fault
	return errors.As(err, &refused) && refused.kind == "denied"
}

// noReply takes the decision header that an HTTP response would carry.
type noReply http.Header

func (r noReply) Header() http.Header       { return http.Header(r) }
func (noReply) Write(p []byte) (int, error) { return len(p), nil }
func (noReply) WriteHeader(int)             {}

// caller returns the request that one packet or delivery acts as, after the
// credential the connection was opened with was checked again.
func (c *mqttClient) caller() (*request, error) {
	ctx, err := provider.LiveCredential(c.ctx)
	if err != nil {
		return nil, &mqttEnd{1008, "The credentials of the connection are no longer valid."}
	}
	return &request{e: c.e, b: c.b, op: c.b.ops["Publish"], region: c.region, principal: c.principal, ctx: ctx, w: noReply{}}, nil
}

// mqttBinding is the iot-data binding when r opens an MQTT connection. The
// credential is in the query, so the path is claimed here.
func (e *Engine) mqttBinding(r *http.Request) *binding {
	if r.URL.Path != mqttPath || !websocket.Requested(r) || r.Header.Get("Authorization") != "" {
		return nil
	}
	for _, b := range e.bySigning["iotdata"] {
		return b
	}
	return nil
}

// mqttRegion reads the Region of the presigned URL. The signature of a local
// session or operator key was verified before the request came here; other
// TCSIM keys are dummies, as for every service of the simulator.
func (e *Engine) mqttRegion(r *http.Request) (string, error) {
	query := r.URL.Query()
	scope := strings.Split(query.Get("X-Amz-Credential"), "/")
	if len(query["X-Amz-Credential"]) != 1 || len(scope) != 5 || scope[3] != "iotdevicegateway" || scope[4] != "aws4_request" || query.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || !strings.HasPrefix(scope[0], "TCSIM") {
		return "", &fault{kind: "denied", message: "Presign the /mqtt URL with Signature Version 4 for the service iotdevicegateway and local TCSIM credentials."}
	}
	if chosen := r.Header.Get("X-Simulator-Region"); !slices.Contains(e.cfg.Regions, scope[2]) || chosen != "" && chosen != scope[2] {
		return "", invalid("The Region of the credential scope is not available.")
	}
	return scope[2], nil
}

// serveMQTT serves one MQTT connection until it ends.
func (e *Engine) serveMQTT(w http.ResponseWriter, r *http.Request) bool {
	b := e.mqttBinding(r)
	if b == nil {
		return false
	}
	region, err := e.mqttRegion(r)
	if err == nil && (websocket.Check(r) != nil || !websocket.Offers(r, "mqtt")) {
		err = iotRequest("Open /mqtt as a version 13 WebSocket with the subprotocol mqtt.")
	}
	// net/http cancels the context of the request when reading fails, and a Will
	// is published after that. The end of the connection stops its work instead.
	c := &mqttClient{e: e, b: b, ctx: context.WithoutCancel(r.Context()), region: region, principal: r.Header.Get("X-Simulator-Principal"), filters: map[string]byte{}, served: make(chan struct{}), unacked: map[uint16]bool{}, idle: mqttWait}
	c.ready = sync.NewCond(&c.mu)
	if c.principal == "" {
		c.principal = e.cfg.DefaultPrincipal
	}
	if err == nil && !e.mqtt.admit(c) {
		err = &fault{kind: "limit", code: "ThrottlingException", message: "The simulator serves at most 100 MQTT connections, of which 25 per identity may wait for their CONNECT."}
	}
	if err != nil {
		e.fail(w, b, b.ops["Publish"], err)
		return true
	}
	defer e.mqtt.release(c)
	conn, frames, err := websocket.Accept(w, r, "mqtt", mqttWait)
	if err != nil {
		return true
	}
	c.mu.Lock()
	c.conn, c.frames = conn, frames
	c.mu.Unlock()
	c.serve()
	return true
}

func (c *mqttClient) serve() {
	defer close(c.served)
	defer c.e.mqtt.leave(c) // after the Will: a successor waits for it
	lifetime := time.AfterFunc(mqttLifetime, func() { c.end(&mqttEnd{1001, "A WebSocket connection lasts at most 24 hours."}) })
	defer lifetime.Stop()
	delivered := make(chan struct{})
	go func() { defer close(delivered); c.deliver() }()
	err := c.connect()
	for err == nil {
		err = c.receive()
	}
	c.end(err)
	<-delivered
	// Both goroutines are done with the connection: nothing below is shared.
	if !c.torn && c.conn.SetWriteDeadline(time.Now().Add(time.Second)) == nil {
		reason := strings.ToValidUTF8(c.ended.reason[:min(len(c.ended.reason), 120)], "")
		_ = websocket.WriteFrame(c.conn, websocket.Close, append(binary.BigEndian.AppendUint16(nil, c.ended.code), reason...))
	}
	_ = c.conn.Close()
	if c.will != nil && c.ended != mqttDisconnected && c.ended != mqttStopping {
		if q, err := c.caller(); err == nil {
			_ = q.iotPublish(*c.will) // refused like any other message; nobody is left to tell
		}
	}
}

// Read joins the WebSocket frames to the byte stream that holds the packets.
func (c *mqttClient) Read(p []byte) (int, error) {
	for len(c.rest) == 0 {
		frame, err := websocket.ReadFrame(c.frames, mqttMaxFrame)
		switch {
		case errors.Is(err, websocket.ErrTooLong):
			return 0, &mqttEnd{1009, "A WebSocket frame holds at most 256 KB."}
		case err != nil:
			return 0, err
		case frame.Op == websocket.Ping:
			err = c.send(websocket.Pong, frame.Data)
		case frame.Op == websocket.Close:
			err = io.EOF
		case frame.Op == websocket.Pong:
		case frame.Op == websocket.Binary && !c.fragmented, frame.Op == websocket.Continuation && c.fragmented:
			c.rest, c.fragmented = frame.Data, !frame.Final
		default:
			err = &mqttEnd{1003, "MQTT packets are sent in binary WebSocket messages."}
		}
		if err != nil {
			return 0, err
		}
	}
	n := copy(p, c.rest)
	c.rest = c.rest[n:]
	return n, nil
}

// mqttFields reads the fields of a packet. Reading past its end or a text that
// is no UTF-8 sets bad and yields zero values.
type mqttFields struct {
	data []byte
	bad  bool
}

func (f *mqttFields) take(n int) []byte {
	if len(f.data) < n {
		f.data, f.bad = nil, true
		return make([]byte, n)
	}
	taken := f.data[:n:n]
	f.data = f.data[n:]
	return taken
}

func (f *mqttFields) byte() byte     { return f.take(1)[0] }
func (f *mqttFields) uint16() uint16 { return binary.BigEndian.Uint16(f.take(2)) }
func (f *mqttFields) bytes() []byte  { return f.take(int(f.uint16())) }
func (f *mqttFields) text() string {
	text := string(f.bytes())
	f.bad = f.bad || !utf8.ValidString(text) || strings.ContainsRune(text, 0)
	return text
}

// read waits up to the keep-alive for one packet.
func (c *mqttClient) read() (kind, flags byte, fields mqttFields, err error) {
	if err = c.limit(c.conn.SetReadDeadline, c.idle); err != nil {
		return
	}
	var one [1]byte
	if _, err = io.ReadFull(c, one[:]); err != nil {
		return
	}
	kind, flags = one[0]>>4, one[0]&15
	size := 0
	for shift := 0; ; shift += 7 {
		if _, err = io.ReadFull(c, one[:]); err != nil {
			return
		}
		size |= int(one[0]&127) << shift
		if one[0] < 128 {
			break
		}
		if shift == 21 {
			return 0, 0, fields, mqttMalformed
		}
	}
	if size > mqttMaxPacket {
		return 0, 0, fields, &mqttEnd{1009, "A message payload holds at most 128 KB."}
	}
	fields.data = make([]byte, size)
	_, err = io.ReadFull(c, fields.data)
	return
}

// connect answers the CONNECT packet that opens an MQTT connection.
func (c *mqttClient) connect() error {
	kind, reserved, f, err := c.read()
	if err != nil {
		return err
	}
	name, level, flags, keep := f.text(), f.byte(), f.byte(), int(f.uint16())
	if kind != mqttConnect || reserved != 0 || f.bad || name != "MQTT" && name != "MQIsdp" {
		return mqttMalformed
	}
	refuse := func(code byte, reason string) error {
		if err := c.answer(mqttConnack, 0, 0, code); err != nil {
			return err
		}
		return &mqttEnd{1008, reason}
	}
	if name != "MQTT" || level != 4 {
		return refuse(1, "The simulator serves MQTT 3.1.1 only.")
	}
	c.id = f.text()
	hasWill, willQoS, willRetain, password, user := flags&4 != 0, flags>>3&3, flags&32 != 0, flags&64 != 0, flags&128 != 0
	var will *iotMessage
	if hasWill {
		will = &iotMessage{client: c.id, topic: f.text(), payload: f.bytes(), qos: willQoS, retain: willRetain}
	}
	// AWS SDKs send metrics as the user name. Neither field signs in a client
	// that signed its URL.
	if user {
		f.text()
	}
	if password {
		f.bytes()
	}
	if f.bad || len(f.data) != 0 || flags&1 != 0 || !hasWill && (willQoS != 0 || willRetain) || willQoS == 3 || password && !user {
		return mqttMalformed
	}
	if flags&2 == 0 {
		return &mqttEnd{1008, "Persistent sessions are not served; connect with a clean session."}
	}
	if willQoS == 2 {
		return &mqttEnd{1008, "QoS 2 is not supported."}
	}
	if c.id == "" || len(c.id) > mqttMaxClientID {
		return refuse(2, "A client ID holds 1 to 128 bytes.")
	}
	q, err := c.caller()
	if err != nil {
		return err
	}
	err = q.authorizeAction("iot:Connect", q.iotNamedARN("client", c.id))
	if err == nil && will != nil {
		err = q.iotMayPublish(*will)
	}
	if mqttDenied(err) {
		return refuse(5, err.Error())
	}
	if err != nil {
		return err
	}
	if keep == 0 {
		keep = mqttMaxKeepAlive
	}
	keep = min(max(keep, mqttMinKeepAlive), mqttMaxKeepAlive)
	c.idle, c.will = time.Duration(keep)*time.Second*3/2, will // only now: a refused client has no Will
	c.e.mqtt.join(c)
	return c.answer(mqttConnack, 0, 0, 0)
}

// receive answers one packet of a connected client.
func (c *mqttClient) receive() error {
	kind, flags, f, err := c.read()
	if err != nil {
		return err
	}
	q, err := c.caller()
	if err != nil {
		return err
	}
	switch {
	case kind == mqttPublish:
		m, id := iotMessage{client: c.id, topic: f.text(), qos: flags >> 1 & 3, retain: flags&1 != 0}, uint16(1)
		if m.qos > 0 {
			id = f.uint16()
		}
		m.payload = f.data
		if f.bad || id == 0 || m.qos == 3 || m.qos == 0 && flags&8 != 0 {
			return mqttMalformed
		}
		if m.qos == 2 {
			return &mqttEnd{1008, "QoS 2 is not supported."}
		}
		if err := q.iotPublish(m); err != nil || m.qos == 0 {
			return err
		}
		return c.answer(mqttPuback, 0, byte(id>>8), byte(id))
	case kind == mqttPuback && flags == 0 && len(f.data) == 2:
		c.acknowledged(f.uint16())
		return nil
	case kind == mqttSubscribe && flags == 2:
		return c.subscribe(q, f)
	case kind == mqttUnsubscribe && flags == 2:
		id, filters := f.uint16(), []string{f.text()}
		for len(f.data) > 0 {
			filters = append(filters, f.text())
		}
		if f.bad || id == 0 {
			return mqttMalformed
		}
		for _, filter := range filters {
			c.e.mqtt.unsubscribe(c, filter)
		}
		return c.answer(mqttUnsuback, 0, byte(id>>8), byte(id))
	case kind == mqttPingreq && flags == 0 && len(f.data) == 0:
		return c.answer(mqttPingresp, 0)
	case kind == mqttDisconnect && flags == 0 && len(f.data) == 0:
		return mqttDisconnected
	}
	return mqttMalformed
}

// subscribe answers each topic filter with the QoS it granted or a failure,
// then sends the retained messages of the granted ones.
func (c *mqttClient) subscribe(q *request, f mqttFields) error {
	id := f.uint16()
	var requested []iotMessage // topic is the filter
	for first := true; first || len(f.data) > 0; first = false {
		requested = append(requested, iotMessage{topic: f.text(), qos: f.byte()})
		f.bad = f.bad || requested[len(requested)-1].qos > 2
	}
	if f.bad || id == 0 {
		return mqttMalformed
	}
	codes := []byte{byte(id >> 8), byte(id)}
	var granted []iotMessage
	for _, s := range requested {
		code := byte(mqttFailure)
		if len(requested) <= mqttMaxFilters && s.qos < 2 && iotTopicFilter(s.topic) == nil {
			err := q.authorizeAction("iot:Subscribe", q.iotNamedARN("topicfilter", s.topic))
			if err != nil && !mqttDenied(err) {
				return err
			}
			if err == nil && c.e.mqtt.subscribe(c, s.topic, s.qos) {
				code, granted = s.qos, append(granted, s)
			}
		}
		codes = append(codes, code)
	}
	if err := c.answer(mqttSuback, 0, codes...); err != nil {
		return err
	}
	for _, s := range granted {
		if err := c.sendRetained(s); err != nil {
			return err
		}
	}
	return nil
}

// sendRetained queues the retained message of a topic equal to the filter. No
// topic holds a wildcard, so a filter with one finds none, as AWS documents.
func (c *mqttClient) sendRetained(s iotMessage) error {
	c.e.mqtt.retained.Lock()
	defer c.e.mqtt.retained.Unlock()
	m, _, err := iotReadRetained(c.e.store.db, c.region, s.topic)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	m.qos = min(m.qos, s.qos)
	c.enqueue(m)
	return nil
}
