package amqp

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/websocket"
)

// Protocol is the WebSocket subprotocol of AMQP 1.0 with SASL. Older clients
// use the second name.
const (
	Protocol      = "amqp"
	ProtocolOlder = "AMQPWSB10"
)

const (
	maxWebSocketFrame = 256 << 10
	handshakeLimit    = 20 * time.Second
	writeLimit        = 10 * time.Second
	idleLimit         = 4 * time.Minute
	tickEvery         = 5 * time.Second
	minIdle           = time.Second // of the client
	maxSessions       = 64
	maxHandle         = 255
	maxLinks          = 256
	maxReplies        = 100
	window            = 4096
	grantedCredit     = 200
	batchMessages     = 100
	// maxHeld bounds the messages that a connection holds for its client while
	// a session window is closed, and also the unfinished messages of the client.
	maxHeld    = 2 << 20
	maxRequest = 64 << 10
)

// Config is what a service does with the links of a connection.
type Config struct {
	Container string
	// Live is an error when the credential of the connection has ended.
	Live func(context.Context) error
	// Attach opens the node that a link names. An error that is an *Error is
	// told to the client.
	Attach func(context.Context, Link) (Node, error)
}

// Link is what the client asks for.
type Link struct {
	Address    string
	Receives   bool // the client receives messages, otherwise it sends them
	Filter     Map
	Properties Map
	Desired    []Symbol
	// Wake says that Next of the node has something new. It never blocks.
	Wake func()
}

// Node is one end of a link. Send takes a message of the client, with its
// format. Next returns at most the given number of messages for the client, and
// none when nothing waits. Answer serves a pair of links for requests. A
// direction whose function is nil is refused.
type Node struct {
	Send   func(ctx context.Context, data []byte, format uint32) error
	Next   func(ctx context.Context, limit int) ([][]byte, error)
	Answer func(context.Context, Request) Response
	// Close is called once, when the link ends.
	Close func()
	// MaxMessage is the largest message that Send takes.
	MaxMessage int
}

// Request is a request to a node such as $management.
type Request struct {
	Operation, Type string
	Properties      Map // the application properties
}

// Response is the answer to a request.
type Response struct {
	Status      int32
	Description string
	Body        any
}

var (
	saslHeader = [8]byte{'A', 'M', 'Q', 'P', 3, 1, 0, 0}
	amqpHeader = [8]byte{'A', 'M', 'Q', 'P', 0, 1, 0, 0}
)

// ANONYMOUS and MSSBCBS leave the authentication to the node $cbs. PLAIN,
// which would carry a key, is not offered.
var mechanisms = Array{Symbol("MSSBCBS"), Symbol("ANONYMOUS")}

// event is what the reader hands to the connection: one of its members.
type event struct {
	pong   []byte
	header *[8]byte
	frame  *frame
	err    error
}

// reader turns the WebSocket frames of the client into events. The connection
// does all writing, so the reader hands it the answers to pings too.
type reader struct {
	conn   net.Conn
	in     io.Reader
	events chan event
	done   <-chan struct{}
	rest   []byte
	inside bool // a message has more WebSocket frames
}

func (r *reader) emit(e event) bool {
	select {
	case r.events <- e:
		return true
	case <-r.done:
		return false
	}
}

// Read joins the WebSocket frames to the byte stream that AMQP is.
func (r *reader) Read(p []byte) (int, error) {
	for len(r.rest) == 0 {
		f, err := websocket.ReadFrame(r.in, maxWebSocketFrame)
		switch {
		case err != nil:
			return 0, err
		case f.Op == websocket.Ping:
			if !r.emit(event{pong: append([]byte{}, f.Data...)}) {
				return 0, io.EOF
			}
		case f.Op == websocket.Pong:
		case f.Op == websocket.Close:
			return 0, io.EOF
		case f.Op == websocket.Binary && !r.inside, f.Op == websocket.Continuation && r.inside:
			r.rest, r.inside = f.Data, !f.Final
		default:
			return 0, websocket.ErrProtocol
		}
	}
	n := copy(p, r.rest)
	r.rest = r.rest[n:]
	return n, nil
}

// run reads until the connection ends. The order of what a client sends does
// not depend on the answers.
func (r *reader) run() {
	err := r.conn.SetReadDeadline(time.Now().Add(handshakeLimit))
	for _, want := range [][8]byte{saslHeader, amqpHeader} {
		var got [8]byte
		if err == nil {
			_, err = io.ReadFull(r, got[:])
		}
		if err != nil {
			r.emit(event{err: err})
			return
		}
		if !r.emit(event{header: &got}) || got != want {
			return
		}
		if want == saslHeader && !r.next(frameSASL) || want == amqpHeader && !r.next(frameAMQP) {
			return
		}
	}
	for r.conn.SetReadDeadline(time.Now().Add(idleLimit)) == nil && r.next(frameAMQP) {
	}
}

func (r *reader) next(kind byte) bool {
	f, err := readFrame(r, kind)
	if err != nil {
		r.emit(event{err: err})
		return false
	}
	return r.emit(event{frame: &f})
}

// connection is one AMQP connection. Only the goroutine of Serve uses it,
// except for wake.
type connection struct {
	cfg      Config
	conn     net.Conn
	out      *bufio.Writer
	events   chan event
	wake     chan struct{}
	sessions map[uint16]*session
	links    int
	partial  int // bytes of unfinished messages of the client
	held     int // bytes that wait for the client

	peerFrame int
	idle      time.Duration // after which the client gives up, or 0
	sent      time.Time
	tick      time.Time
}

var (
	// errClosed ends a connection that the client has closed.
	errClosed = errors.New("closed by the client")
	// errHandshake ends one that is not open yet, so that it needs no close.
	errHandshake = errors.New("the handshake failed")
)

// Serve speaks AMQP on an accepted WebSocket until the connection ends.
func Serve(ctx context.Context, conn net.Conn, in io.Reader, cfg Config) {
	// The end of the connection stops the work for it, and nothing else does.
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	c := &connection{cfg: cfg, conn: conn, out: bufio.NewWriterSize(conn, maxFrame), events: make(chan event), wake: make(chan struct{}, 1), sessions: map[uint16]*session{}}
	r := &reader{conn: conn, in: in, events: c.events, done: ctx.Done()}
	go r.run()
	defer func() { _ = conn.Close() }()
	err := c.open()
	if err == nil {
		err = c.run(ctx)
	}
	for _, s := range c.sessions {
		s.close()
	}
	c.bye(err)
}

// next waits for the next header or frame of the handshake.
func (c *connection) next() (event, error) {
	if err := c.out.Flush(); err != nil {
		return event{}, err
	}
	for e := range c.events {
		if e.pong == nil {
			return e, e.err
		}
		c.write(websocket.Pong, e.pong)
		if err := c.out.Flush(); err != nil {
			return event{}, err
		}
	}
	return event{}, io.EOF
}

func (c *connection) write(op byte, data []byte) {
	// An error of either stays with the writer until the next flush.
	_ = c.conn.SetWriteDeadline(time.Now().Add(writeLimit))
	_ = websocket.WriteFrame(c.out, op, data)
	c.sent = time.Now()
}

func (c *connection) send(channel uint16, code uint64, list List, payload []byte) {
	c.write(websocket.Binary, appendFrame(nil, frameAMQP, channel, code, list, payload))
}

// expect answers the protocol header of the client with the one that belongs
// here. That tells a client that sent another one what the server speaks.
func (c *connection) expect(want [8]byte) error {
	e, err := c.next()
	if err != nil {
		return err
	}
	c.write(websocket.Binary, want[:])
	if e.header == nil || *e.header != want {
		return errHandshake
	}
	return nil
}

// open does the handshake.
func (c *connection) open() error {
	if err := c.expect(saslHeader); err != nil {
		return err
	}
	c.write(websocket.Binary, appendFrame(nil, frameSASL, 0, codeMechanisms, List{mechanisms}, nil))
	e, err := c.next()
	if err != nil {
		return err
	}
	if e.frame.code != codeInit {
		return errHandshake
	}
	outcome := uint8(1) // the authentication failed
	for _, offered := range mechanisms {
		if Symbol(e.frame.fields.text(0)) == offered {
			outcome = 0
		}
	}
	c.write(websocket.Binary, appendFrame(nil, frameSASL, 0, codeOutcome, List{outcome}, nil))
	if outcome != 0 {
		return errHandshake
	}
	if err = c.expect(amqpHeader); err != nil {
		return err
	}
	if e, err = c.next(); err != nil {
		return err
	}
	f := &e.frame.fields
	frameSize, idle := field(f, 2, uint32(maxFrame)), field(f, 4, uint32(0))
	c.peerFrame, c.idle = int(min(frameSize, maxFrame)), time.Duration(idle)*time.Millisecond
	c.send(0, codeOpen, List{c.cfg.Container, nil, uint32(maxFrame), uint16(maxSessions - 1), uint32(idleLimit / time.Millisecond)}, nil)
	switch {
	case e.frame.code != codeOpen:
		return &Error{"amqp:not-allowed", "A connection starts with the performative open."}
	case f.bad || f.text(0) == "" || frameSize < minMaxFrame:
		return errFields
	case idle > 0 && c.idle < minIdle:
		return &Error{"amqp:not-allowed", "The simulator needs an idle-time-out of at least 1000 milliseconds."}
	}
	return nil
}

var errFields = &Error{"amqp:invalid-field", "A field of the performative is not valid."}

// run handles the frames of the client and sends what waits for it.
func (c *connection) run(ctx context.Context) error {
	c.tick = time.Now().Add(tickEvery)
	for {
		more := c.deliver(ctx)
		if err := c.out.Flush(); err != nil {
			return err
		}
		wait := time.Until(c.tick)
		if c.idle > 0 {
			wait = min(wait, time.Until(c.sent.Add(c.idle/2)))
		}
		if more {
			wait = 0
		}
		var e event
		select {
		case e = <-c.events:
		case <-c.wake:
		case <-time.After(wait):
		}
		if e.err != nil {
			return e.err
		}
		if err := c.cfg.Live(ctx); err != nil {
			return &Error{"amqp:unauthorized-access", "The access token of the connection expired or was revoked."}
		}
		now := time.Now()
		if now.After(c.tick) {
			// Everything that is new wakes its links. This is for what was missed.
			c.tick = now.Add(tickEvery)
			for _, s := range c.sessions {
				for _, l := range s.links {
					l.ready.Store(true)
				}
			}
		}
		if c.idle > 0 && now.Sub(c.sent) >= c.idle/2 {
			c.send(0, 0, nil, nil)
		}
		if e.pong != nil {
			c.write(websocket.Pong, e.pong)
		}
		if e.frame != nil && e.frame.code != 0 {
			if err := c.handle(ctx, e.frame); err != nil {
				return err
			}
		}
	}
}

// handle does what one frame says. An error ends the connection.
func (c *connection) handle(ctx context.Context, f *frame) error {
	s := c.sessions[f.channel]
	switch {
	case f.code == codeClose:
		return errClosed
	case f.code == codeBegin && s == nil:
		return c.begin(f)
	case f.code == codeBegin, f.code == codeOpen:
		return &Error{"amqp:not-allowed", "The performative is not allowed here."}
	case s == nil:
		return &Error{"amqp:not-allowed", "The channel has no session."}
	case f.code == codeEnd:
		s.close()
		if !s.ended {
			c.send(s.channel, codeEnd, nil, nil)
		}
		delete(c.sessions, f.channel)
		return nil
	case s.ended:
		return nil // sent before the client learned of the end
	}
	err := s.handle(ctx, f)
	if f.fields.bad {
		err = errFields
	}
	if err != nil {
		s.close()
		s.ended = true
		c.send(s.channel, codeEnd, List{refusal(err).value()}, nil)
	}
	return nil
}

func (c *connection) begin(f *frame) error {
	if f.fields.has(0) || !f.fields.has(1) || !f.fields.has(2) || !f.fields.has(3) {
		return errFields
	}
	s := &session{c: c, channel: f.channel, nextIncoming: field(&f.fields, 1, uint32(0)), window: field(&f.fields, 2, uint32(0)), grant: window, links: map[uint32]*link{}}
	if f.fields.bad {
		return errFields
	}
	if len(c.sessions) >= maxSessions || f.channel >= maxSessions {
		return &Error{"amqp:connection:framing-error", "The channel is above the channel-max of the connection."}
	}
	c.sessions[f.channel] = s
	c.send(f.channel, codeBegin, List{f.channel, s.nextOutgoing, uint32(window), uint32(window), uint32(maxHandle)}, nil)
	return nil
}

// refusal is the error that a client gets. It gets no detail of an error of
// the simulator itself.
func refusal(err error) *Error {
	var known *Error
	if errors.As(err, &known) {
		return known
	}
	return &Error{"amqp:internal-error", "The simulator could not complete the request."}
}

// bye ends the connection. It waits a moment for the client, because closing
// a connection with unread data can destroy what was sent.
func (c *connection) bye(err error) {
	var known *Error
	var late net.Error
	switch {
	case errors.As(err, &late) && late.Timeout() && c.peerFrame > 0:
		c.send(0, codeClose, List{(&Error{"amqp:connection:forced", "The client sent nothing for 240000 milliseconds."}).value()}, nil)
	case errors.As(err, &known) && c.peerFrame > 0:
		c.send(0, codeClose, List{known.value()}, nil)
	case errors.Is(err, errClosed):
		c.send(0, codeClose, nil, nil)
	case errors.Is(err, websocket.ErrProtocol), errors.Is(err, websocket.ErrTooLong):
		code := uint16(1002)
		if errors.Is(err, websocket.ErrTooLong) {
			code = 1009
		}
		c.write(websocket.Close, []byte{byte(code >> 8), byte(code)})
		_ = c.out.Flush()
		return
	}
	c.write(websocket.Close, []byte{1000 >> 8, 1000 & 255})
	if c.out.Flush() != nil {
		return
	}
	for late := time.After(time.Second); ; {
		select {
		case e := <-c.events:
			if e.err != nil {
				return
			}
		case <-late:
			return
		}
	}
}

// signal returns a function that marks a link for the next delivery and wakes
// its connection.
func (c *connection) signal(ready *atomic.Bool) func() {
	return func() {
		ready.Store(true)
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}
