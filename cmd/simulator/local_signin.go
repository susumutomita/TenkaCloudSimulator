package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"encoding/pem"
	"errors"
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

// signInForFile holds the origin of the AWS Emulator whose user pools this
// sign-in serves. The emulator's own origin does not complete it.
const signInForFile = "browser-signin-for"

// companionFile holds the same origin if this simulator completes the emulator
// for an operator who chose nothing else. The local Entra programs next to it
// then do more by themselves.
const companionFile = "browser-companion"

// signInShutdown is longer than a sign-in needs after its browser has left.
var signInShutdown = 45 * time.Second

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
	if err == nil && routes.LinksInvitedUsers() {
		err = writeBrowserFile(dir, companionFile, []byte(routes.EmulatorOrigin()+"\n"))
	}
	if err == nil {
		err = writeBrowserFile(dir, signInForFile, []byte(routes.EmulatorOrigin()+"\n"))
	}
	if err == nil {
		err = writeBrowserFile(dir, signInFile, []byte(origin+"\n"))
	}
	if err != nil {
		_ = l.Close()
		return nil, nil, err
	}
	end := serveSignIn(l, handler, certs)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certs.Certificate[0]}), func() error {
		return errors.Join(end(), removeFiles(dir, signInFile, signInForFile, companionFile))
	}, nil
}

// serveSignIn returns a function that stops the listener. Every wait then ends
// at once. A sign-in that has changed a user pool goes on until it has
// restored it.
func serveSignIn(l net.Listener, handler http.Handler, certificate tls.Certificate) (stop func() error) {
	ctx, cancel := context.WithCancel(context.Background())
	server := &http.Server{Handler: handler, BaseContext: func(net.Listener) context.Context { return ctx }, ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 90 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10, ErrorLog: log.New(io.Discard, "", 0)}
	go func() {
		_ = server.Serve(tls.NewListener(l, &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{certificate}}))
	}()
	return func() error {
		cancel()
		wait, done := context.WithTimeout(context.Background(), signInShutdown)
		defer done()
		if err := server.Shutdown(wait); err != nil {
			return errors.Join(err, server.Close())
		}
		return nil
	}
}
