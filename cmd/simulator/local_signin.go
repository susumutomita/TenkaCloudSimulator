package main

import (
	"crypto/ecdsa"
	"crypto/tls"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
)

// signInFile holds the origin of the SAML sign-in, for the operator of an
// identity provider that needs its assertion consumer address.
const signInFile = "browser-signin"

// startFederatedSignIn serves the SAML sign-in on an address of its own. An
// identity provider on this computer knows a service provider by a numeric
// loopback address, not by the name of a user pool domain. The certificate
// uses the browser endpoints' key, so that one pin covers both.
func startFederatedSignIn(dir string, routes *aws.ServiceRoutes, key *ecdsa.PrivateKey) (certificate []byte, stop func() error, err error) {
	if !routes.FederationEnabled() {
		return nil, func() error { return nil }, nil
	}
	certs, err := browserCert(key, nil, net.IPv4(127, 0, 0, 1))
	if err != nil {
		return nil, nil, err
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	origin := "https://" + l.Addr().String()
	handler, err := routes.OpenFederatedSignIn(origin)
	if err == nil {
		err = writeBrowserFile(dir, signInFile, []byte(origin+"\n"))
	}
	if err != nil {
		_ = l.Close()
		return nil, nil, err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	go func() {
		_ = server.Serve(tls.NewListener(l, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certs}}))
	}()
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certs.Certificate[0]}), server.Close, nil
}
