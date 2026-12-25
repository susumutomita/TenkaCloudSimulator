package webpubsub

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/websocket"
)

const (
	maxMessage     = 1 << 20 // documented
	maxGroupName   = 1024    // documented
	maxConnections = 100
	maxGroups      = 1000
	maxGrants      = 100
	maxBacklog     = 1 << 20
	frameWeight    = 64 // what a frame takes besides its data
	maxAckIDs      = 1000
)

// space is one hub of one resource. The sequence number changes when the
// resource is deleted and created again, so that the clients of the old one
// never meet those of the new one.
type space struct {
	key string
	seq int64
	hub string
}

// grant is a permission; an empty group stands for every group.
type grant struct{ action, group string }

const (
	joinLeave = "joinLeaveGroup"
	sendTo    = "sendToGroup"
)

type group struct {
	name    string
	members map[*connection]struct{}
}

type groupKey struct {
	space
	name string
}

// connection is one WebSocket client. The fields below ctx belong to the lock
// of the hubs.
type connection struct {
	space      space
	id, user   string
	structured bool   // it uses the JSON subprotocol
	publishes  string // the group that every message of a simple client goes to
	ctx        context.Context

	groups  map[string]*group
	grants  map[grant]struct{}
	queue   []frame
	waiting int // the weight of the queue in bytes
	ended   bool
	acked   map[uint64]struct{} // of the last successful requests
	recent  []uint64            // the same in their order, as a ring
	oldest  int
	wake    chan struct{}
	done    chan struct{} // closed when nothing more is written
}

// hubs are the connections and groups of every hub. All of it is small enough
// to look through under one lock.
type hubs struct {
	mu          sync.Mutex
	connections map[*connection]struct{}
	groups      map[groupKey]*group
}

// open registers a connection, or returns nil when there are too many.
func (h *hubs) open(ctx context.Context, at space, user string, structured bool, publishes string) *connection {
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	c := &connection{space: at, id: base64.RawURLEncoding.EncodeToString(id), user: user, structured: structured, publishes: publishes, ctx: context.WithoutCancel(ctx),
		groups: map[string]*group{}, grants: map[grant]struct{}{}, acked: map[uint64]struct{}{}, wake: make(chan struct{}, 1), done: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.connections) >= maxConnections {
		return nil
	}
	h.connections[c] = struct{}{}
	if structured {
		h.push(c, connected(c))
	}
	return c
}

// push adds a frame to the queue of a connection. A client that does not read
// its messages loses the connection. The caller holds the lock.
func (h *hubs) push(c *connection, f frame) {
	if c.ended {
		return
	}
	if len(c.queue) > 0 && c.waiting+len(f.data)+frameWeight > maxBacklog {
		h.end(c, 1008, "SlowClient", true)
		return
	}
	c.append(f)
}

func (c *connection) append(f frame) {
	c.queue, c.waiting = append(c.queue, f), c.waiting+len(f.data)+frameWeight
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// pop returns the next frame, if there is one.
func (h *hubs) pop(c *connection) (frame, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(c.queue) == 0 {
		return frame{}, false
	}
	f := c.queue[0]
	c.queue[0] = frame{}
	c.queue, c.waiting = c.queue[1:], c.waiting-len(f.data)-frameWeight
	return f, true
}

// end takes the connection out of the hub and says goodbye. drop leaves out
// the messages that still wait. The caller holds the lock.
func (h *hubs) end(c *connection, code uint16, reason string, drop bool) {
	if c.ended {
		return
	}
	c.ended = true
	delete(h.connections, c)
	for name := range c.groups {
		h.leave(c, name)
	}
	if drop {
		c.queue, c.waiting = nil, 0
	}
	if c.structured {
		c.append(disconnected(reason))
	}
	c.append(closing(code, reason))
}

func (h *hubs) close(c *connection, code uint16, reason string, drop bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.end(c, code, reason, drop)
}

// goodbye ends every connection and waits a moment for its last messages: the
// server does not wait for WebSocket connections when the process stops.
func (h *hubs) goodbye(within time.Duration) {
	h.mu.Lock()
	all := slices.Collect(maps.Keys(h.connections))
	for _, c := range all {
		h.end(c, 1001, "ServiceReload", false)
	}
	h.mu.Unlock()
	late := time.After(within)
	for _, c := range all {
		select {
		case <-c.done:
		case <-late:
			return
		}
	}
}

// selected returns the connections of a hub that match. The caller holds the
// lock.
func (h *hubs) selected(at space, match func(*connection) bool) []*connection {
	var out []*connection
	for c := range h.connections {
		if c.space == at && match(c) {
			out = append(out, c)
		}
	}
	return out
}

// deliver queues a message for the connections. The caller holds the lock.
func (h *hubs) deliver(to []*connection, m message) {
	var plain, structured *frame
	for _, c := range to {
		form, render := &plain, m.plain
		if c.structured {
			form, render = &structured, m.structured
		}
		if *form == nil {
			f := render()
			*form = &f
		}
		h.push(c, **form)
	}
}

// join puts connections into groups, all or nothing. The caller holds the lock.
func (h *hubs) join(to []*connection, at space, names []string) error {
	if len(to) == 0 {
		return nil
	}
	fresh := map[string]struct{}{}
	for _, name := range names {
		if h.groups[groupKey{at, name}] == nil {
			fresh[name] = struct{}{}
		}
	}
	if len(h.groups)+len(fresh) > maxGroups {
		return refuse(429, "TooManyRequests", "The simulator has at most %d groups with members.", maxGroups)
	}
	for _, name := range names {
		key := groupKey{at, name}
		g := h.groups[key]
		if g == nil {
			g = &group{name, map[*connection]struct{}{}}
			h.groups[key] = g
		}
		for _, c := range to {
			// The name of the group, so that every member shares one string.
			g.members[c], c.groups[g.name] = struct{}{}, g
		}
	}
	return nil
}

// leave ends the group with its last member. The caller holds the lock.
func (h *hubs) leave(c *connection, name string) {
	g := c.groups[name]
	if g == nil {
		return
	}
	delete(c.groups, name)
	if delete(g.members, c); len(g.members) == 0 {
		delete(h.groups, groupKey{c.space, name})
	}
}

func (c *connection) may(action, group string) bool {
	_, every := c.grants[grant{action, ""}]
	_, one := c.grants[grant{action, group}]
	return every || one
}

// remember keeps an ackId, and forgets the oldest one when there are too many.
func (c *connection) remember(id uint64) {
	if len(c.recent) < maxAckIDs {
		c.recent = append(c.recent, id)
	} else {
		delete(c.acked, c.recent[c.oldest])
		c.recent[c.oldest] = id
		c.oldest = (c.oldest + 1) % maxAckIDs
	}
	c.acked[id] = struct{}{}
}

// received does what a client asks for in the JSON subprotocol.
func (h *hubs) received(c *connection, q clientRequest) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case q.Type == "ping":
		h.push(c, frame{op: websocket.Text, data: []byte(`{"type":"pong"}`)})
		return
	case q.Stream != nil:
		h.push(c, streamClosed(q.Stream.StreamID))
		return
	case q.Type == "streamData" || q.Type == "streamEnd":
		h.push(c, streamClosed(q.StreamID))
		return
	}
	failure := h.act(c, q)
	// Without an ackId the client is not told, as documented.
	if q.AckID == nil {
		return
	}
	if failure == nil {
		c.remember(*q.AckID)
	}
	h.push(c, acknowledgement(*q.AckID, failure))
}

func (h *hubs) act(c *connection, q clientRequest) *problem {
	if q.AckID != nil {
		if _, seen := c.acked[*q.AckID]; seen {
			return &problem{"Duplicate", "A message with this ackId was already processed."}
		}
	}
	if q.Type == "event" {
		return &problem{"NoEventHandler", "The simulator has no event handlers, so nobody receives this event."}
	}
	action := joinLeave
	if q.Type == "sendToGroup" {
		action = sendTo
	}
	if !c.may(action, q.Group) {
		return &problem{"Forbidden", "The client has not the permission " + action + " for this group."}
	}
	switch q.Type {
	case "sendToGroup":
		m := message{dataType: q.DataType, data: q.content, group: q.Group, sender: c.user}
		if m.dataType == "" {
			m.dataType = jsonData
		}
		h.publish(c, m, q.NoEcho)
	case "leaveGroup":
		h.leave(c, q.Group)
	default:
		if err := h.join([]*connection{c}, c.space, []string{q.Group}); err != nil {
			return &problem{"TooManyGroups", err.Error()}
		}
	}
	return nil
}

// publish sends the message of a client to its group. The caller holds the lock.
func (h *hubs) publish(c *connection, m message, noEcho bool) {
	g := h.groups[groupKey{c.space, m.group}]
	if g == nil {
		return
	}
	var to []*connection
	for member := range g.members {
		if member != c || !noEcho {
			to = append(to, member)
		}
	}
	h.deliver(to, m)
}

// credentialLives repeats the check of the access token with which the client
// connected.
func credentialLives(c *connection, subject func(context.Context) (string, bool)) bool {
	ctx, err := provider.LiveCredential(c.ctx)
	if err != nil {
		return false
	}
	user, ok := subject(ctx)
	return ok && user == c.user
}
