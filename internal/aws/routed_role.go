package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Only record the binding and expiry of grants issued by this process's
// pinned STS backend. The router has no role signing key and cannot mint
// operations on behalf of a role. The issuer authenticates the original
// signature and evaluates its own IAM policy.
//
// CloudFormation is the exception. Tenka can change a template, which the role's
// signature covers, and reads a template in S3 as the role. So keep retains the
// signing key in memory until the grant expires.
type emulatorRoleGrants struct {
	mu    sync.Mutex
	until map[[32]byte]time.Time
	keep  bool
	keys  map[[32]byte]string
}

// signer returns the identity of a live grant and when it ends. The identity
// has no secret unless kept. Nobody may use it after the end.
func (g *emulatorRoleGrants) signer(key, token string, now time.Time) (as signer, end time.Time, live bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	id := roleGrantID(key, token)
	if end = g.until[id]; !now.Before(end) {
		return signer{}, end, false
	}
	return signer{key, g.keys[id], token}, end, true
}

func roleGrantID(key, token string) [32]byte {
	return sha256.Sum256([]byte(key + "\x00" + token))
}

func (g *emulatorRoleGrants) remember(data []byte, now time.Time) bool {
	var doc struct {
		XMLName xml.Name `xml:"AssumeRoleResponse"`
		Results []struct {
			Credentials []struct {
				AccessKeyId, SecretAccessKey, SessionToken, Expiration []string
			} `xml:"Credentials"`
		} `xml:"AssumeRoleResult"`
	}
	if len(data) > 128<<10 || xml.Unmarshal(data, &doc) != nil || len(doc.Results) != 1 || len(doc.Results[0].Credentials) != 1 {
		return false
	}
	c := doc.Results[0].Credentials[0]
	if len(c.AccessKeyId) != 1 || len(c.SessionToken) != 1 || len(c.Expiration) != 1 {
		return false
	}
	key, token := c.AccessKeyId[0], c.SessionToken[0]
	exp, err := time.Parse(time.RFC3339Nano, c.Expiration[0])
	if g.keep && (len(c.SecretAccessKey) != 1 || c.SecretAccessKey[0] == "") {
		return false // Every request for a stack would fail.
	}
	if err != nil || !exp.After(now) || exp.After(now.Add(12*time.Hour+time.Minute)) ||
		len(key) < 8 || len(key) > 128 || strings.HasPrefix(key, "TCSIM") ||
		len(token) < 8 || len(token) > 16384 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for hash, end := range g.until {
		if !now.Before(end) {
			delete(g.until, hash)
			delete(g.keys, hash)
		}
	}
	id := roleGrantID(key, token)
	if _, duplicate := g.until[id]; duplicate || len(g.until) >= 1024 {
		return false
	}
	g.until[id] = exp
	if g.keep {
		if g.keys == nil {
			g.keys = map[[32]byte]string{}
		}
		g.keys[id] = c.SecretAccessKey[0]
		time.AfterFunc(exp.Sub(now), func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if end, later := g.until[id]; !later || end.Equal(exp) {
				delete(g.keys, id)
			}
		})
	}
	return true
}

func (g *emulatorRoleGrants) issued(key, token string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return now.Before(g.until[roleGrantID(key, token)])
}

// ForwardEmulatorRole has no access to native handlers or resource
// extensions. The operator signs only the reads of a stack's present templates
// and the copies that prepare a stack. The stack request itself is signed for
// the role. Retain the signed numeric loopback host, while selecting the actual
// TLS peer exclusively from configuration.
func (routes *ServiceRoutes) ForwardEmulatorRole(w http.ResponseWriter, r *http.Request) bool {
	if routes == nil || routes.roles == nil || routes.emulator == nil || r.Header.Get("X-Amz-Security-Token") == "" || strings.Contains(r.Header.Get("Authorization"), "Credential=TCSIM") {
		return false
	}
	held := &heldResponse{ResponseWriter: w}
	defer held.send() // This runs after every release below.
	w = held
	deny := func() bool {
		cfnError(w, ssmFailure{"AccessDenied", "Invalid local role request."})
		return true
	}
	ip, port, err := net.SplitHostPort(r.Host)
	portNum, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || ip != "127.0.0.1" || portErr != nil || portNum == 0 || r.TLS == nil ||
		len(r.Header.Values("X-Amz-Security-Token")) != 1 || len(r.Header.Values("X-Amz-Date")) != 1 || len(r.Header.Values("X-Amz-Target")) > 1 || len(r.Header.Values("Content-Type")) > 1 {
		return deny()
	}
	sig, err := parseScopedSignature(r, routes, true)
	if err != nil || !routes.external[sig.service] || !routes.roles.issued(sig.key, r.Header.Get("X-Amz-Security-Token"), time.Now()) {
		return deny()
	}
	signed := ";" + sig.headers + ";"
	for _, name := range []string{"x-amz-security-token", "host", "x-amz-date"} {
		if !strings.Contains(signed, ";"+name+";") {
			return deny()
		}
	}
	check := r.Clone(r.Context())
	check.Header.Del("X-Amz-Security-Token")
	if _, ok := routedRequest(check, sig.service); !ok {
		return deny()
	}
	limit := routedLimit(sig.service)
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return deny()
	}
	caller, end, live := routes.roles.signer(sig.key, r.Header.Get("X-Amz-Security-Token"), time.Now())
	prepares := sig.service == "cloudformation" && routes.channel != nil
	if !live || prepares && !caller.verify(r, sig, body, time.Now()) {
		return deny()
	}
	// Every later step for the role ends with the grant: a wait, a preparation, a
	// signature and the call itself.
	granted, expire := context.WithDeadline(r.Context(), end)
	defer expire()
	r = r.WithContext(granted)
	var stack url.Values
	if sig.service == "cloudformation" {
		if stack, err = stackForm(body); err != nil {
			cfnError(w, err)
			return true
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(cfnMutationWriteBudget))
	}
	if routes.stacks != nil {
		wait, done := context.WithTimeout(r.Context(), relayDeadline)
		reserved, err := routes.stacks.reserved(wait, sig.service, sig.region, body)
		done()
		if err != nil {
			cfnError(w, ssmFailure{"Throttling", "A change of a composite stack did not finish in time. Retry later."})
			return true
		}
		if reserved {
			return deny()
		}
	}
	prepared := body
	if prepares {
		prepare, done := context.WithTimeout(r.Context(), provisionDeadline)
		defer done()
		if prepared, err = routes.prepareStack(prepare, caller, sig.region, stack, body); err != nil {
			cfnError(w, err)
			return true
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), relayDeadline)
	defer cancel()
	if sig.service == "cloudformation" && routes.stacks != nil {
		// A composite stack can have begun since the look above.
		call, release, err := routes.stacks.admitCall(r.Context(), sig.region, stack)
		if err != nil {
			cfnError(w, err)
			return true
		}
		defer release()
		ctx = call
	}
	if !bytes.Equal(prepared, body) {
		resp, err := routes.emulator.signed(ctx, caller, sig.region, sig.service, http.MethodPost, "/", nil, prepared)
		if err != nil {
			http.Error(w, "Local AWS Emulator unavailable", http.StatusBadGateway)
			return true
		}
		w.Header().Set("X-Simulator-AWS-Backend", "aws-emulator")
		return routes.relayResponse(w, r, resp, sig, caller, prepared)
	}
	ep := url.URL{Scheme: "https", Host: routes.emulator.host, Path: r.URL.Path, RawQuery: r.URL.RawQuery}
	request, err := http.NewRequestWithContext(ctx, r.Method, ep.String(), bytes.NewReader(body))
	if err != nil {
		return deny()
	}
	request.Host = r.Host
	for name, values := range r.Header {
		lower := strings.ToLower(name)
		if objectMetadata[lower] && !strings.Contains(signed, ";"+lower+";") {
			continue // The operator's requests keep only what is signed, too.
		}
		if forwardedHeader(sig.service, lower) || lower == "authorization" || lower == "amz-sdk-invocation-id" || lower == "amz-sdk-request" {
			request.Header[name] = values
		}
	}
	if sig.service == "cognito-idp" && routes.stacks != nil && routes.stacks.poolMFA {
		release, err := routes.stacks.mu.read(ctx)
		if err != nil {
			http.Error(w, "A stack with user pools is still changing. Retry later.", http.StatusServiceUnavailable)
			return true
		}
		defer release()
		if !routes.stacks.poolAccess(sig.region, r.Header.Values("X-Amz-Target"), body) {
			return deny()
		}
	}
	if sig.service == "cognito-idp" {
		// A stack that is created takes the lock of the stacks first, too.
		release, err := routes.emulator.pools.read(ctx)
		if err != nil {
			http.Error(w, "A sign-in still changes a user pool. Retry later.", http.StatusServiceUnavailable)
			return true
		}
		defer release()
	}
	resp, err := routes.emulator.transport.RoundTrip(request)
	if err != nil {
		http.Error(w, "Local AWS Emulator unavailable", http.StatusBadGateway)
		return true
	}
	w.Header().Set("X-Simulator-AWS-Backend", "aws-emulator")
	return routes.relayResponse(w, r, resp, sig, caller, body)
}

// Resource extensions are operator-only. Role calls cannot mutate the
// delegated portion of a composite stack independently of its owner.
func (rs *routedStacks) reserved(ctx context.Context, service, region string, body []byte) (bool, error) {
	switch service {
	case "cloudformation":
		fields, err := stackForm(body)
		if err != nil {
			return true, nil
		}
		release, err := rs.admit(ctx, region, fields)
		if errors.Is(err, errStackReserved) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		release()
	case "wafv2":
		return rs.edge, nil
	}
	return false, nil
}
