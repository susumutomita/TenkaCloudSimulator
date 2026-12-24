package aws

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"time"
)

const (
	outsideHello    = 10 * time.Second // until the browser has named its host
	outsideParallel = 256              // connections, as many as Chromium opens
)

// LetBrowserOut opens the public hosts to a browser with the published rules,
// as *=direct in SelectFunctionHosts does to functions.
func (r *ServiceRoutes) LetBrowserOut() { r.outside = r.browser }

// BrowserOutside returns the way to public hosts, or nil without one.
func (r *ServiceRoutes) BrowserOutside() *BrowserOutside {
	if r == nil || !r.outside {
		return nil
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: publicAddress}
	return &BrowserOutside{dial: dialer.DialContext, entra: r.entra.path != ""}
}

// BrowserOutside passes connections on to the hosts that they name. The browser
// and the host encrypt them, so that the browser sees the certificate of the
// host, and Tenka sees only the name.
type BrowserOutside struct {
	dial  func(ctx context.Context, network, address string) (net.Conn, error)
	entra bool // A local Entra answers for entraHosts.
}

// Serve passes connections on until the context ends. It then closes them and
// the listener.
func (o *BrowserOutside) Serve(ctx context.Context, l net.Listener) {
	defer context.AfterFunc(ctx, func() { _ = l.Close() })()
	var connections sync.WaitGroup
	defer connections.Wait()
	free := make(chan struct{}, outsideParallel)
	for {
		select {
		case free <- struct{}{}:
		case <-ctx.Done():
			return
		}
		connection, err := l.Accept()
		if err != nil {
			<-free
			if ctx.Err() != nil {
				return
			}
			time.Sleep(10 * time.Millisecond) // such as too many open files
			continue
		}
		connections.Go(func() {
			defer func() { <-free }()
			o.pass(ctx, connection)
		})
	}
}

func (o *BrowserOutside) pass(ctx context.Context, browser net.Conn) {
	defer closeWith(ctx, browser)()
	_ = browser.SetReadDeadline(time.Now().Add(outsideHello))
	name, hello := helloName(ctx, browser)
	if !o.public(name) || browser.SetReadDeadline(time.Time{}) != nil {
		return
	}
	host, err := o.dial(ctx, "tcp", net.JoinHostPort(name, "443"))
	if err != nil {
		return
	}
	defer closeWith(ctx, host)()
	if _, err := host.Write(hello); err != nil {
		return
	}
	var answers sync.WaitGroup
	answers.Go(func() { forward(browser, host) })
	forward(host, browser)
	answers.Wait()
}

// public refuses the names for which a local program answers.
func (o *BrowserOutside) public(name string) bool {
	return len(name) <= 253 && egressHostname.MatchString(name) && !ownZone(name) && !(o.entra && slices.Contains(entraHosts, name))
}

// closeWith closes a connection when the context or the returned function ends it.
func closeWith(ctx context.Context, c net.Conn) func() {
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	return func() { stop(); _ = c.Close() }
}

// forward tells the receiver when the sender has finished. After an error
// nobody can use either direction.
func forward(to, from net.Conn) {
	_, err := io.Copy(to, from)
	if half, ok := to.(interface{ CloseWrite() error }); err == nil && ok && half.CloseWrite() == nil {
		return
	}
	_, _ = to.Close(), from.Close()
}

var errHelloRead = errors.New("the name is known")

// heard keeps what the browser sends, and sends nothing back.
type heard struct {
	net.Conn
	data bytes.Buffer
}

func (c *heard) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.data.Write(p[:n])
	return n, err
}

func (*heard) Write([]byte) (int, error) { return 0, errHelloRead }

// helloName returns the host that a TLS connection asks for, which is empty if
// it names none, and everything that has been read.
func helloName(ctx context.Context, c net.Conn) (name string, read []byte) {
	first := &heard{Conn: c}
	_ = tls.Server(first, &tls.Config{MinVersion: tls.VersionTLS12, GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		name = h.ServerName
		return nil, errHelloRead
	}}).HandshakeContext(ctx)
	return name, first.data.Bytes()
}
