package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// portHost is an authenticated simulator that opens local ports.
type portHost struct {
	*httptest.Server
	t      *testing.T
	access *Access
	token  string
	stop   func()
}

func startPorts(t *testing.T, path string) *portHost {
	t.Helper()
	ports, err := catalog.NewLocalPorts()
	if err != nil {
		t.Fatal(err)
	}
	native, closeState, err := NewWithProviders(path, ProviderConfig{CloudStorage: DefaultCloudStorageConfig(), LocalPorts: ports})
	if err != nil {
		t.Fatal(err)
	}
	h := &portHost{t: t, token: strings.Repeat("p", 64)}
	if h.access, err = NewAccess(native, h.token, false); err != nil {
		t.Fatal(err)
	}
	ports.Admit(h.access.PortIdentities())
	h.Server = httptest.NewServer(h.access)
	stopped := false
	h.stop = func() {
		if stopped {
			return
		}
		stopped = true
		h.Server.Close()
		if err := closeState(); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(h.stop)
	return h
}

// aws calls an operation of the Query protocol with token as the identity.
func (h *portHost) aws(token, service, version, query string, want int) string {
	h.t.Helper()
	return string(status(h.t, h.Server, "POST", "/", query+"&Version="+version, want, map[string]string{"X-Simulator-Token": token, "Content-Type": "application/x-www-form-urlencoded",
		"Authorization": "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261224/us-east-1/" + service + "/aws4_request, SignedHeaders=host, Signature=0"}))
}

// json calls an operation of an AWS JSON protocol with token as the identity.
func (h *portHost) json(token, service, target, body string, want int) string {
	h.t.Helper()
	return string(status(h.t, h.Server, "POST", "/", body, want, map[string]string{"X-Simulator-Token": token, "Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": target,
		"Authorization": "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261224/us-east-1/" + service + "/aws4_request, SignedHeaders=host, Signature=0"}))
}

// participant returns the access token of an identity with one inline policy.
func (h *portHost) participant(name, statements string) string {
	h.t.Helper()
	operator := map[string]string{"X-Simulator-Token": h.token}
	status(h.t, h.Server, "PUT", "/_simulator/v1/iam/principals/"+name+"/policy", `{"Version":"2012-10-17","Statement":[`+statements+`]}`, 200, operator)
	var session struct{ AccessToken string }
	if err := json.Unmarshal(status(h.t, h.Server, "POST", "/_simulator/v1/access", `{"Principal":"`+name+`"}`, 200, operator), &session); err != nil {
		h.t.Fatal(err)
	}
	return session.AccessToken
}

func (h *portHost) list(token string) []catalog.PortView {
	h.t.Helper()
	var listed struct{ Ports []catalog.PortView }
	if err := json.Unmarshal(status(h.t, h.Server, "GET", localPortsPath, "", 200, map[string]string{"X-Simulator-Token": token}), &listed); err != nil {
		h.t.Fatal(err)
	}
	return listed.Ports
}

// port waits until the port of the resource whose ARN ends with suffix is open.
func (h *portHost) port(suffix string) catalog.PortView {
	h.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		for _, port := range h.list(h.token) {
			if strings.HasSuffix(port.Resource, suffix) {
				return port
			}
		}
	}
	h.t.Fatalf("no port of %s opened", suffix)
	return catalog.PortView{}
}

// dial connects as a client does that trusts only the served certificate.
func (h *portHost) dial(port catalog.PortView) net.Conn {
	h.t.Helper()
	var conn net.Conn
	var err error
	address := net.JoinHostPort(port.Address, strconv.Itoa(port.Port))
	if port.TLS {
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(status(h.t, h.Server, "GET", localPortsAuthorityPath, "", 200, map[string]string{"X-Simulator-Token": h.token})) {
			h.t.Fatal("no certificate authority")
		}
		conn, err = (&tls.Dialer{Config: &tls.Config{RootCAs: roots}}).DialContext(context.Background(), "tcp", address)
	} else {
		conn, err = net.Dial("tcp", address)
	}
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	return conn
}
