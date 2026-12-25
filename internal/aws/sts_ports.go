package aws

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"time"
)

// PortSignature is a SigV4 signature that a client sent inside a protocol
// other than HTTP, or in a token. It covers a canonical request whose one header
// is the host, unless the function that verifies it says otherwise.
type PortSignature struct {
	AccessKeyID, SessionToken, Region, Service string
	Time                                       string
	Lifetime                                   time.Duration
	Method, Path, Query, Host, Body            string
	Signature                                  string
}

// portSignatureLifetime is the longest one AWS documents for these tokens.
const portSignatureLifetime = 15 * time.Minute

// AuthenticatePort verifies s and returns the context of the connection it
// opens, as AuthenticateMQTT does.
func (a *STSAuthority) AuthenticatePort(ctx context.Context, s PortSignature) (context.Context, SDKIdentity, error) {
	return a.authenticatePresigned(ctx, s, "host", "host:"+s.Host+"\n")
}

// authenticatePresigned verifies s, whose canonical request has these headers.
func (a *STSAuthority) authenticatePresigned(ctx context.Context, s PortSignature, names, headers string) (context.Context, SDKIdentity, error) {
	fail := fmt.Errorf("local SigV4 signature verification failed")
	session, now, err := a.lookup(s.AccessKeyID, s.SessionToken)
	if err != nil {
		return nil, SDKIdentity{}, err
	}
	date, err := time.Parse("20060102T150405Z", s.Time)
	if err != nil || !slices.Contains(Regions, s.Region) || s.Lifetime <= 0 ||
		date.Before(now.Add(-min(s.Lifetime, portSignatureLifetime))) || date.After(now.Add(5*time.Minute)) {
		return nil, SDKIdentity{}, fail
	}
	day := date.Format("20060102")
	body := sha256.Sum256([]byte(s.Body))
	expected := signatureMAC(sdkSignature{date: day, region: s.Region, service: s.Service, scope: day + "/" + s.Region + "/" + s.Service + "/aws4_request", headers: names},
		session.credentials.SecretAccessKey, s.Time, s.Method, s.Path, s.Query, headers, hex.EncodeToString(body[:]))
	provided, err := hex.DecodeString(s.Signature)
	if err != nil || session.credentials.SecretAccessKey == "" || !hmac.Equal(provided, expected) {
		return nil, SDKIdentity{}, fail
	}
	live, err := a.live(ctx, s.AccessKeyID, session.identity)
	return live, session.identity, err
}

// PortKey returns the secret of a live local access key to a protocol in which
// the client proves that it knows the secret without sending it.
func (a *STSAuthority) PortKey(ctx context.Context, accessKeyID string) (string, context.Context, SDKIdentity, error) {
	a.mu.Lock()
	token := a.sessions[accessKeyID].credentials.SessionToken
	a.mu.Unlock()
	session, _, err := a.lookup(accessKeyID, token)
	if err != nil || session.credentials.SecretAccessKey == "" {
		return "", nil, SDKIdentity{}, fmt.Errorf("invalid or expired local AWS credentials")
	}
	live, err := a.live(ctx, accessKeyID, session.identity)
	return session.credentials.SecretAccessKey, live, session.identity, err
}
