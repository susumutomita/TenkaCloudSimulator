package amqp

import (
	"context"
	"encoding/binary"
	"math"
	"sync/atomic"
)

// session is one session. Both directions have the channel of the client.
type session struct {
	c            *connection
	channel      uint16
	nextIncoming uint32
	grant        uint32 // transfers that the client may still send
	nextOutgoing uint32
	window       uint32 // transfers that the client takes
	links        map[uint32]*link
	ended        bool // the server sent end, and the client did not yet
}

// link is one link, under the handle of the client in both directions.
type link struct {
	Link
	s       *session
	handle  uint32
	node    Node
	target  string // where a client that receives wants the answers
	settled bool   // of what the server sends
	ready   atomic.Bool
	ended   bool // the server sent detach, and the client did not yet

	credit uint32
	count  uint32 // the delivery-count

	// The unfinished message of a client that sends.
	unfinished bool
	partial    []byte
	delivery   uint32
	format     uint32
	presettled bool

	// The messages for a client that receives, and how much of the first one
	// was sent.
	queue [][]byte
	begun int
	drain bool
}

var errHandle = &Error{"amqp:session:unattached-handle", "No link has the handle."}

// close releases what the links of the session hold. It may run twice.
func (s *session) close() {
	for _, l := range s.links {
		l.close()
	}
	s.c.links -= len(s.links)
	s.links = map[uint32]*link{}
}

func (l *link) close() {
	if l.ended {
		return
	}
	l.ended = true
	for _, message := range l.queue {
		l.s.c.held -= len(message)
	}
	l.s.c.partial -= len(l.partial)
	l.queue, l.partial = nil, nil
	if l.node.Close != nil {
		l.node.Close()
	}
}

// detach ends a link with an error.
func (l *link) detach(err error) {
	l.close()
	l.s.c.send(l.s.channel, codeDetach, List{l.handle, true, refusal(err).value()}, nil)
}

// handle does what a performative says. An error ends the session.
func (s *session) handle(ctx context.Context, f *frame) error {
	switch f.code {
	case codeAttach:
		return s.attach(ctx, &f.fields)
	case codeFlow:
		return s.flow(&f.fields)
	case codeTransfer:
		return s.transfer(ctx, f)
	case codeDisposition:
		return s.disposition(&f.fields)
	case codeDetach:
		handle, closed := field(&f.fields, 0, uint32(math.MaxUint32)), field(&f.fields, 1, false)
		l := s.links[handle]
		if f.fields.bad || l == nil {
			return errHandle
		}
		if !l.ended {
			l.close()
			s.c.send(s.channel, codeDetach, List{handle, closed}, nil)
		}
		delete(s.links, handle)
		s.c.links--
		return nil
	}
	return &Error{"amqp:not-allowed", "The performative is not allowed here."}
}

func (s *session) attach(ctx context.Context, f *fields) error {
	name, handle, receives := f.text(0), field(f, 1, uint32(math.MaxUint32)), field(f, 2, false)
	settle, initial := field(f, 3, uint8(2)), field(f, 9, uint32(0))
	source, target := f.inner(5, codeSource), f.inner(6, codeTarget)
	filter := field(source, 7, Map(nil))
	l := &link{s: s, handle: handle, target: target.text(0), settled: settle != 0, count: initial,
		Link: Link{Address: target.text(0), Receives: receives, Filter: filter, Properties: field(f, 13, Map(nil))}}
	if receives {
		l.Address, l.count = source.text(0), 0
	}
	switch desired := f.at(12).(type) {
	case Symbol:
		l.Desired = []Symbol{desired}
	case Array:
		for _, item := range desired {
			symbol, _ := item.(Symbol)
			l.Desired = append(l.Desired, symbol)
		}
	}
	l.Wake = s.c.signal(&l.ready)
	dynamic := field(source, 4, false) || field(target, 4, false)
	switch old := s.links[handle]; {
	case f.bad || source.bad || target.bad || name == "" || settle > 2 || !f.has(2) || !receives && !f.has(9):
		return errFields
	case handle > maxHandle:
		return &Error{"amqp:connection:framing-error", "The handle is above the handle-max of the session."}
	case old != nil && !old.ended:
		return &Error{"amqp:session:handle-in-use", "Another link has the handle."}
	case old == nil && s.c.links >= maxLinks:
		return &Error{"amqp:resource-limit-exceeded", "The simulator serves 256 links in one connection."}
	case old == nil:
		s.c.links++
	}
	s.links[handle] = l
	err := error(nil)
	if dynamic {
		err = &Error{"amqp:not-implemented", "The simulator creates no dynamic nodes."}
	} else if l.Address == cbsNode {
		l.node = Node{Answer: authorize, MaxMessage: maxRequest}
	} else {
		l.node, err = s.c.cfg.Attach(ctx, l.Link)
	}
	if err == nil && l.node.Answer == nil && (receives && l.node.Next == nil || !receives && l.node.Send == nil) {
		err = &Error{"amqp:not-allowed", "The node does not take a link in this direction."}
	}
	if l.node.Answer != nil {
		l.node.MaxMessage = maxRequest
	}
	reply := List{name, handle, !receives, settle, uint8(0), nil, nil, nil, nil, nil, nil}
	if receives {
		reply[9] = uint32(0)
	} else {
		reply[10] = uint64(l.node.MaxMessage)
	}
	if err != nil {
		// A link that is refused is attached without its node and detached at once.
		s.c.send(s.channel, codeAttach, reply, nil)
		l.detach(err)
		return nil
	}
	var filters any
	if filter != nil {
		filters = filter
	}
	reply[5] = Described{codeSource, List{source.at(0), nil, nil, nil, nil, nil, nil, filters}}
	reply[6] = Described{codeTarget, List{target.at(0)}}
	s.c.send(s.channel, codeAttach, reply, nil)
	if receives {
		l.ready.Store(true)
		return nil
	}
	l.credit = grantedCredit
	l.sendFlow(false)
	return nil
}

// sendFlow tells the client the state of the link and of the session.
func (l *link) sendFlow(drained bool) {
	l.s.sendFlow(l.handle, l.count, l.credit, nil, drained)
}

func (s *session) sendFlow(link ...any) {
	s.grant = window
	s.c.send(s.channel, codeFlow, append(List{s.nextIncoming, s.grant, s.nextOutgoing, uint32(window)}, link...), nil)
}

func (s *session) flow(f *fields) error {
	next, size := field(f, 0, uint32(0)), field(f, 1, uint32(0))
	count, credit := field(f, 5, uint32(0)), field(f, 6, uint32(0))
	drain, echo := field(f, 8, false), field(f, 9, false)
	var l *link
	if f.has(4) {
		if l = s.links[field(f, 4, uint32(0))]; l == nil {
			return errHandle
		}
	}
	if f.bad || !f.has(1) {
		return errFields
	}
	s.window = left(size, s.nextOutgoing-next)
	switch {
	case l == nil:
		if echo {
			s.sendFlow()
		}
	case l.ended:
	case l.Receives:
		l.credit = left(credit, l.count-count)
		l.drain = drain
		l.ready.Store(true)
		if echo && !drain {
			l.sendFlow(false)
		}
	case echo:
		l.sendFlow(false)
	}
	return nil
}

// left is what remains of a limit that the client set before it knew of the
// last ones that the server used.
func left(limit, used uint32) uint32 {
	return uint32(min(max(int64(limit)-int64(int32(used)), 0), math.MaxUint32))
}

// transfer takes one part of a message.
func (s *session) transfer(ctx context.Context, f *frame) error {
	l := s.links[field(&f.fields, 0, uint32(math.MaxUint32))]
	id, format := field(&f.fields, 1, uint32(0)), field(&f.fields, 3, uint32(0))
	settled, more, aborted := field(&f.fields, 4, false), field(&f.fields, 5, false), field(&f.fields, 9, false)
	s.nextIncoming++
	s.grant--
	switch {
	case f.fields.bad:
		return errFields
	case l == nil:
		return errHandle
	case !l.ended && l.Receives:
		return &Error{"amqp:not-allowed", "The client receives on this link."}
	case !l.ended && !l.unfinished && !f.fields.has(1):
		return errFields
	}
	// The window is not enforced: a transfer is handled before the next one is
	// read, so a client that sends more cannot make anything pile up.
	if s.grant <= window/2 || s.grant > window {
		s.sendFlow()
	}
	if l.ended {
		return nil
	}
	c := s.c
	if !l.unfinished {
		l.unfinished, l.delivery, l.format, l.presettled = true, id, format, false
	}
	l.presettled = l.presettled || settled
	switch size := len(l.partial) + len(f.payload); {
	case aborted:
		c.partial -= len(l.partial)
		l.unfinished, l.partial = false, nil
		return nil
	case size > l.node.MaxMessage:
		l.detach(&Error{"amqp:link:message-size-exceeded", "The message is larger than the max-message-size of the link."})
		return nil
	case more && c.partial+len(f.payload) > maxHeld:
		l.detach(&Error{"amqp:resource-limit-exceeded", "The unfinished messages of the connection are larger than 2 MiB."})
		return nil
	case more:
		c.partial += len(f.payload)
		l.partial = append(l.partial, f.payload...)
		return nil
	}
	data := f.payload
	if l.partial != nil {
		data = append(l.partial, f.payload...)
		c.partial -= len(l.partial)
	}
	l.unfinished, l.partial = false, nil
	var err error
	if l.node.Answer != nil {
		err = l.request(ctx, data)
	} else {
		err = l.node.Send(ctx, data, l.format)
	}
	if !l.presettled {
		outcome := Described{codeAccepted, List{}}
		if err != nil {
			outcome = Described{codeRejected, List{refusal(err).value()}}
		}
		c.send(s.channel, codeDisposition, List{true, l.delivery, l.delivery, true, outcome}, nil)
	}
	l.count++
	if l.credit--; l.credit <= grantedCredit/2 || l.credit > grantedCredit {
		l.credit = grantedCredit
		l.sendFlow(false)
	}
	return nil
}

// disposition confirms what a client says about the messages that it got.
// Reading does not depend on it, so nothing is stored.
func (s *session) disposition(f *fields) error {
	receiver, first, settled := field(f, 0, false), field(f, 1, uint32(0)), field(f, 3, false)
	last := field(f, 2, first)
	if f.bad || !f.has(0) || !f.has(1) {
		return errFields
	}
	if receiver && !settled {
		s.c.send(s.channel, codeDisposition, List{false, first, last, true}, nil)
	}
	return nil
}

// deliver sends the messages that wait, one batch for each link. It reports
// whether a link has more, so that the frames of the client get their turn.
func (c *connection) deliver(ctx context.Context) (more bool) {
	for _, s := range c.sessions {
		for _, l := range s.links {
			more = l.deliver(ctx) || more
		}
	}
	return more
}

func (l *link) deliver(ctx context.Context) (more bool) {
	c := l.s.c
	if l.ended || !l.Receives {
		return false
	}
	if l.waits() {
		l.ready.Store(false) // before the look, so that nothing new is missed
		messages, err := l.node.Next(ctx, int(min(l.credit, batchMessages)))
		if err != nil {
			l.detach(err)
			return false
		}
		if l.queue = messages; len(messages) > 0 {
			l.ready.Store(true)
		}
		for _, message := range messages {
			c.held += len(message)
		}
	}
	for len(l.queue) > 0 && l.s.window > 0 && (l.credit > 0 || l.begun > 0) {
		l.transfer()
	}
	if l.drain && l.credit > 0 && len(l.queue) == 0 && !(l.node.Next != nil && l.ready.Load()) {
		// The rest of the credit is used up without a message.
		l.count, l.credit, l.drain = l.count+l.credit, 0, false
		l.sendFlow(true)
	}
	return l.waits()
}

// waits reports whether the link takes messages now and may have some.
func (l *link) waits() bool {
	return l.node.Next != nil && len(l.queue) == 0 && l.credit > 0 && l.s.window > 0 && l.s.c.held < maxHeld && l.ready.Load()
}

// transfer sends one frame of the first message.
func (l *link) transfer() {
	message, s := l.queue[0], l.s
	if l.begun == 0 {
		l.credit--
		l.count++
		l.delivery = s.nextOutgoing
	}
	// The performative takes less than 64 bytes.
	part := message[l.begun:min(len(message), l.begun+s.c.peerFrame-72)]
	l.begun += len(part)
	more := l.begun < len(message)
	s.nextOutgoing++
	s.window--
	s.c.send(s.channel, codeTransfer, List{l.handle, l.delivery, binary.BigEndian.AppendUint32(nil, l.delivery), uint32(0), l.settled, more}, part)
	if !more {
		s.c.held -= len(message)
		l.queue, l.begun = l.queue[1:], 0
	}
}
