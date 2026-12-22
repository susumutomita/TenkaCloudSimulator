// Package entrasigning creates process-local synthetic SAML signing keys.
// It never imports external keys or writes key material to disk.
package entrasigning

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"time"
)

// ErrAuthorityUnavailable indicates a retired binding or revoked assignment.
var ErrAuthorityUnavailable = errors.New("directory signing authority unavailable")

func New(name string, start, end time.Time) (crypto.Signer, []byte, error) {
	signingKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, nil, err
	}
	serial.Add(serial, big.NewInt(1))
	t := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: name},
		NotBefore: start, NotAfter: end, KeyUsage: x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true}
	signed, err := x509.CreateCertificate(rand.Reader, t, t, &signingKey.PublicKey, signingKey)
	if err != nil {
		return nil, nil, err
	}
	return signingKey, signed, nil
}
