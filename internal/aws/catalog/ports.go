package catalog

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"math/big"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// Protocols that do not travel over HTTP have a TCP port of their own. A port
// is open while the resource it belongs to can be used, and never before one
// exists. Every port is on 127.0.0.1: listenLoopback holds the only address and
// no setting changes it. A client is served only after its protocol handler
// signed it in with a credential of this simulator.

const (
	portAddress = "127.0.0.1"
	portPeriod  = time.Second

	// Simulator limits.
	portMaxOpen     = 64
	portMaxClients  = 200
	portMaxUnsigned = 50
	portSignIn      = 10 * time.Second
	portIdle        = time.Hour
	portHeldIdle    = 5 * time.Minute // while the simulator keeps bytes for the client
	portWrite       = 30 * time.Second
	portMaxHeld     = 128 << 20 // bytes kept for all clients together, beyond
	portFreeHeld    = 64 << 10  // what every client may keep
	portTransaction = 2 * time.Second
	portQuick       = 50 * time.Millisecond
)

const portSchema = `CREATE TABLE IF NOT EXISTS aws_catalog_ports(target TEXT PRIMARY KEY, port INTEGER NOT NULL)`

// PortIdentity is a verified local credential. Its context carries the check
// that provider.LiveCredential repeats.
type PortIdentity struct {
	Context   context.Context
	Principal string
}

// PortSignature is a Signature Version 4 signature that a client sent inside
// another protocol. Only the host header is signed.
type PortSignature struct {
	AccessKeyID, SessionToken, Region, Service string
	Time                                       string // X-Amz-Date
	Lifetime                                   time.Duration
	Method, Path, Query, Host, Body            string
	Signature                                  string
}

// PortIdentities verifies the credentials of this simulator. No port has
// credentials of its own that would have to be stored.
type PortIdentities interface {
	// Token verifies an access token of the simulator.
	Token(ctx context.Context, token string) (PortIdentity, error)
	// Key returns the secret access key of a local access key ID, for protocols
	// in which the client only proves that it knows the secret. The identity is
	// meaningless before the protocol verified that proof.
	Key(ctx context.Context, accessKeyID string) (string, PortIdentity, error)
	Signed(ctx context.Context, signature PortSignature) (PortIdentity, error)
}

var errPortSignIn = errors.New("the credentials are not valid in this simulator")

// LocalPorts belongs to one engine. Nothing listens before Admit.
type LocalPorts struct {
	identities PortIdentities
	admitted   chan struct{}
	authority  []byte // PEM
	tls        *tls.Config

	mu       sync.Mutex
	open     map[string]*localPort
	clients  int
	unsigned int
	accepted int64
	held     int
	serving  sync.WaitGroup

	turn    chan struct{} // held by the one port whose transaction runs
	watched redisWatched
}

// portTarget is an endpoint that accepts clients while its service lists it.
type portTarget struct {
	// id names the endpoint for as long as it exists: a resource created again
	// under the same name has another one.
	id               string
	protocol         string
	region, resource string
	// action on resource lets an identity see the port in the list of ports.
	action string
	secure bool
	// mode is what else a client learns once, when it connects. A change of
	// secure or mode ends the connections; the port keeps its number.
	mode string
	// serve speaks the protocol until the client or the port ends.
	serve func(*portClient)
}

type localPort struct {
	target   portTarget
	binding  *binding
	listener net.Listener
	number   int
	clients  map[*portClient]struct{}
	turn     chan struct{} // held by its one client that has the turn or waits for it
}

// NewLocalPorts makes the certificate authority of the ports. Its key lives in
// this process only and can sign for nothing but this computer.
func NewLocalPorts() (*LocalPorts, error) {
	now := time.Now()
	issue := func(template, parent *x509.Certificate, signer *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		if template.SerialNumber, err = rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127)); err != nil {
			return nil, nil, err
		}
		template.NotBefore, template.NotAfter = now.Add(-time.Minute), now.AddDate(1, 0, 0)
		if signer == nil {
			parent, signer = template, key
		}
		der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
		if err != nil {
			return nil, nil, err
		}
		certificate, err := x509.ParseCertificate(der)
		return certificate, key, err
	}
	loopback := net.IPv4(127, 0, 0, 1).To4()
	authority, authorityKey, err := issue(&x509.Certificate{
		Subject: pkix.Name{CommonName: "TenkaCloudSimulator local ports"},
		IsCA:    true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign,
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: []string{"localhost"},
		PermittedIPRanges: []*net.IPNet{{IP: loopback, Mask: net.CIDRMask(32, 32)}},
	}, nil, nil)
	if err != nil {
		return nil, err
	}
	leaf, leafKey, err := issue(&x509.Certificate{
		Subject:     pkix.Name{CommonName: "TenkaCloudSimulator loopback"},
		IPAddresses: []net.IP{loopback}, DNSNames: []string{"localhost"},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, authority, authorityKey)
	if err != nil {
		return nil, err
	}
	return &LocalPorts{
		turn:      make(chan struct{}, 1),
		admitted:  make(chan struct{}),
		open:      map[string]*localPort{},
		authority: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: authority.Raw}),
		tls:       &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{leaf.Raw}, PrivateKey: leafKey}}},
	}, nil
}

// Admit lets the ports open, once, with what verifies their clients.
func (p *LocalPorts) Admit(identities PortIdentities) {
	if p != nil && identities != nil {
		p.identities = identities
		close(p.admitted)
	}
}

// Authority is the certificate, in PEM, that signs the TLS ports.
func (p *LocalPorts) Authority() []byte { return p.authority }

func listenLoopback(port int) (net.Listener, error) {
	return net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
}

// endpoint returns the port of a target that accepts clients now.
func (p *LocalPorts) endpoint(id string) (int, bool) {
	if p == nil {
		return 0, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	open := p.open[id]
	if open == nil {
		return 0, false
	}
	return open.number, true
}

// RunPorts keeps the open ports equal to what the services list. It returns
// after the last client was served, so that nothing uses the database then.
func (e *Engine) RunPorts(ctx context.Context) {
	p := e.cfg.Ports
	if p == nil {
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-p.admitted:
	}
	tick := time.NewTicker(portPeriod)
	defer tick.Stop()
	for ctx.Err() == nil {
		e.matchPorts(ctx)
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	for _, open := range p.open { // only this goroutine writes the map
		p.close(open)
	}
	p.serving.Wait()
}

func (e *Engine) matchPorts(ctx context.Context) {
	p := e.cfg.Ports
	wanted := map[string]bool{}
	for _, b := range e.bindings {
		if b.spec.Ports == nil {
			continue
		}
		targets, err := b.spec.Ports(e, b)
		if err != nil {
			// The store could not be read. What is open stays until it can be.
			for id, open := range p.open {
				wanted[id] = wanted[id] || open.binding == b
			}
			continue
		}
		for _, target := range targets {
			wanted[target.id] = true
			if open := p.open[target.id]; open != nil {
				if open.target.secure == target.secure && open.target.mode == target.mode {
					p.mu.Lock()
					open.target = target // the next clients see what was modified
					p.mu.Unlock()
					continue
				}
				p.close(open)
			}
			if len(p.open) < portMaxOpen {
				_ = e.openPort(ctx, b, target) // tried again in a second; until then no endpoint is shown
			}
		}
	}
	for id, open := range p.open {
		if !wanted[id] {
			p.close(open)
			_, _ = e.store.db.Exec("DELETE FROM aws_catalog_ports WHERE target=?", id)
		}
	}
}

// openPort listens on the number the target had before a restart, or on
// another one when that is taken.
func (e *Engine) openPort(ctx context.Context, b *binding, target portTarget) error {
	var number int
	err := e.store.db.QueryRow("SELECT port FROM aws_catalog_ports WHERE target=?", target.id).Scan(&number)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	listener, err := listenLoopback(number)
	if err != nil && number != 0 {
		listener, err = listenLoopback(0)
	}
	if err != nil {
		return err
	}
	open := &localPort{target: target, binding: b, listener: listener, number: listener.Addr().(*net.TCPAddr).Port, clients: map[*portClient]struct{}{}, turn: make(chan struct{}, 1)}
	if open.number != number {
		if _, err := e.store.db.Exec("INSERT INTO aws_catalog_ports(target,port) VALUES(?,?) ON CONFLICT(target) DO UPDATE SET port=excluded.port", target.id, open.number); err != nil {
			return errors.Join(err, listener.Close())
		}
	}
	p := e.cfg.Ports
	p.mu.Lock()
	p.open[target.id] = open
	p.mu.Unlock()
	p.serving.Add(1)
	go func() {
		defer p.serving.Done()
		for {
			conn, err := listener.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				time.Sleep(100 * time.Millisecond) // out of descriptors, or the client is gone
				continue
			}
			e.admitClient(ctx, open, conn)
		}
	}()
	return nil
}

// close ends the port and everything its clients still wait for.
func (p *LocalPorts) close(open *localPort) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open[open.target.id] == open {
		delete(p.open, open.target.id)
	}
	_ = open.listener.Close()
	for c := range open.clients {
		c.cancel()
		_ = c.raw.Close()
	}
	open.clients = nil
}

// portClient is one connection of a port. Reads end when the client does not
// sign in or sends nothing for too long.
type portClient struct {
	net.Conn
	raw      net.Conn
	number   int64 // counts the clients of this process
	held     int
	turn     chan struct{} // of its port
	until    time.Time     // the end of its transaction
	e        *Engine
	b        *binding
	target   portTarget
	ctx      context.Context // ends with the port
	cancel   context.CancelFunc
	signInBy time.Time
	signed   atomic.Bool
	identity PortIdentity
}

func (e *Engine) admitClient(ctx context.Context, open *localPort, conn net.Conn) {
	p := e.cfg.Ports
	c := &portClient{Conn: conn, raw: conn, e: e, b: open.binding, turn: open.turn, signInBy: time.Now().Add(portSignIn)}
	c.ctx, c.cancel = context.WithCancel(ctx)
	p.mu.Lock()
	if open.clients == nil || p.clients >= portMaxClients || p.unsigned >= portMaxUnsigned {
		p.mu.Unlock()
		c.cancel()
		_ = conn.Close()
		return
	}
	open.clients[c] = struct{}{}
	c.target = open.target
	p.accepted++
	c.number = p.accepted
	p.clients++
	p.unsigned++
	p.serving.Add(1)
	p.mu.Unlock()
	go func() {
		defer func() {
			// A fault in one connection must not end the simulator, as in net/http.
			if fault := recover(); fault != nil {
				log.Printf("local %s port of %s: %v\n%s", c.target.protocol, c.target.resource, fault, debug.Stack())
			}
			c.cancel()
			_ = conn.Close()
			p.mu.Lock()
			delete(open.clients, c)
			p.held -= c.held
			p.clients--
			if !c.signed.Load() {
				p.unsigned--
			}
			p.mu.Unlock()
			p.serving.Done()
		}()
		if c.target.secure {
			secured := tls.Server(conn, p.tls)
			if conn.SetDeadline(c.signInBy) != nil || secured.HandshakeContext(c.ctx) != nil {
				return
			}
			c.Conn = secured
		}
		c.target.serve(c)
	}()
}

func (c *portClient) Read(p []byte) (int, error) {
	until := c.signInBy
	if c.signed.Load() {
		until = time.Now().Add(c.patience())
	}
	if err := c.Conn.SetReadDeadline(until); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *portClient) Write(p []byte) (int, error) {
	if err := c.Conn.SetWriteDeadline(time.Now().Add(portWrite)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

// signIn makes the client act as a verified identity from now on.
func (c *portClient) signIn(identity PortIdentity) {
	c.identity = identity
	if !c.signed.Swap(true) {
		p := c.e.cfg.Ports
		p.mu.Lock()
		p.unsigned--
		p.mu.Unlock()
	}
}

// password verifies what a protocol calls user name and password: an access
// key ID with its secret access key, or any other name with an access token.
func (c *portClient) password(user, credential string) (PortIdentity, error) {
	if !strings.HasPrefix(user, "TCSIM") {
		return c.e.cfg.Ports.identities.Token(c.ctx, credential)
	}
	secret, identity, err := c.e.cfg.Ports.identities.Key(c.ctx, user)
	if err != nil {
		return PortIdentity{}, err
	}
	if subtle.ConstantTimeCompare([]byte(secret), []byte(credential)) != 1 {
		return PortIdentity{}, errPortSignIn
	}
	return identity, nil
}

// acting returns the request that identity makes on this port, after its
// credential was checked again. A service calls it for every command.
func (c *portClient) acting(identity PortIdentity) (*request, error) {
	ctx, err := provider.LiveCredential(identity.Context)
	if err != nil {
		return nil, errPortSignIn
	}
	return &request{e: c.e, b: c.b, region: c.target.region, principal: identity.Principal, ctx: ctx, w: noReply{}}, nil
}

func (c *portClient) caller() (*request, error) { return c.acting(c.identity) }

// PortView is one open port as the simulator lists it.
type PortView struct {
	Service  string `json:"service"`
	Region   string `json:"region"`
	Resource string `json:"resource"`
	Protocol string `json:"protocol"`
	Address  string `json:"address"`
	Port     int    `json:"port"`
	TLS      bool   `json:"tls"`
}

// OpenPorts lists the open ports that the principal may see.
func (e *Engine) OpenPorts(ctx context.Context, principal string) ([]PortView, []byte, error) {
	p := e.cfg.Ports
	if p == nil {
		return nil, nil, fmt.Errorf("this simulator opens no ports: %w", errors.ErrUnsupported)
	}
	p.mu.Lock()
	open := make([]localPort, 0, len(p.open))
	for _, port := range p.open {
		open = append(open, *port)
	}
	p.mu.Unlock()
	views := []PortView{}
	for _, port := range open {
		decision, err := e.cfg.Authorize(ctx, principal, port.target.action, port.target.resource)
		if err != nil {
			return nil, nil, err
		}
		if decision == "allowed" {
			views = append(views, PortView{Service: port.binding.spec.Title, Region: port.target.region, Resource: port.target.resource, Protocol: port.target.protocol, Address: portAddress, Port: port.number, TLS: port.target.secure})
		}
	}
	return views, p.authority, nil
}

var errPortGone = errors.New("the resource of this endpoint no longer exists")

// owned runs change in a transaction in which r still exists, so that no data
// is stored for a resource that was deleted meanwhile. current is r as stored.
func (e *Engine) owned(r row, change func(tx *sql.Tx, current row) error) error {
	tx, err := e.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := findARN(tx, r.Service, r.ARN)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current.Seq != r.Seq {
		return errPortGone
	}
	if err != nil {
		return err
	}
	if err := change(tx, current); err != nil {
		return err
	}
	return tx.Commit()
}

// inTurn runs one transaction of a client's command, which calls begin once it
// has the store. The store has a single connection, so the ports take turns,
// however many clients one of them has, and after a transaction that took long
// the store is left to everybody else for as long.
func (c *portClient) inTurn(transaction func(begin func()) error) error {
	p := c.e.cfg.Ports
	take := func(turn chan struct{}) error {
		select {
		case turn <- struct{}{}:
			return nil
		case <-c.ctx.Done():
			return c.ctx.Err()
		}
	}
	if err := take(c.turn); err != nil {
		return err
	}
	defer func() { <-c.turn }()
	if err := take(p.turn); err != nil {
		return err
	}
	var began time.Time
	defer func() {
		if took := time.Since(began); !began.IsZero() && took > portQuick {
			time.AfterFunc(took, func() { <-p.turn })
		} else {
			<-p.turn
		}
	}()
	return transaction(func() {
		began = time.Now()
		c.until = began.Add(portTransaction)
	})
}

// owned is a transaction in its turn that changes or reads the data of r.
func (c *portClient) owned(r row, change func(tx *sql.Tx, current row) error) error {
	return c.inTurn(func(begin func()) error {
		return c.e.owned(r, func(tx *sql.Tx, current row) error {
			begin()
			return change(tx, current)
		})
	})
}

// spent reports that the transaction of a client has to end: its time is over,
// or the port closes. A handler asks before every statement and in every loop
// whose length a client chooses, and then undoes the transaction.
func (c *portClient) spent() bool { return c.ctx.Err() != nil || time.Now().After(c.until) }

// holds declares how many bytes the simulator keeps for this client from now
// on, such as queued commands and a reply it has not read. It is false, and
// nothing changes, when it would keep too much for all clients together.
func (c *portClient) holds(bytes int) bool {
	p, counted := c.e.cfg.Ports, max(bytes-portFreeHeld, 0)
	p.mu.Lock()
	defer p.mu.Unlock()
	if counted > c.held && p.held+counted-c.held > portMaxHeld {
		return false
	}
	p.held += counted - c.held
	c.held = counted
	return true
}

// patience is how long a client may be silent.
func (c *portClient) patience() time.Duration {
	c.e.cfg.Ports.mu.Lock()
	defer c.e.cfg.Ports.mu.Unlock()
	if c.held > 0 {
		return portHeldIdle
	}
	return portIdle
}
