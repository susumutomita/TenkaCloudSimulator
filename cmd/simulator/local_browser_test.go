package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"strings"
	"testing"
)

func TestBrowserEndpointProfileOnlyNamesLocalResources(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"reading-room.example.invalid", "checkout.example.invalid"}
	cert, err := browserCert(key, names)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil || leaf.IsCA || leaf.VerifyHostname(names[0]) != nil || leaf.VerifyHostname("other.example.invalid") == nil {
		t.Fatal("unexpected certificate scope")
	}
	curl, rules := browserSettings(names, "127.0.0.1:22345")
	for _, h := range names {
		if !strings.Contains(curl, h+":443:127.0.0.1:22345") || !strings.Contains(rules, "MAP "+h+":443 127.0.0.1:22345") {
			t.Fatal("missing endpoint mapping")
		}
	}
	if !strings.Contains(curl, "::127.0.0.1:1") || !strings.Contains(rules, "MAP * ~NOTFOUND") || strings.Contains(curl, "insecure") {
		t.Fatal("client settings allow fallback")
	}
}
