package aws

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// emulatorRoleGrants records the sessions of roles that this process's pinned
// STS backend issued. The router has no role signing key and cannot mint
// operations on behalf of a role. The issuer authenticates the original
// signature and evaluates its own IAM policy.
//
// Two uses need more, so keep retains the signing keys in memory until the
// grant expires. Tenka can change a template, which the role's signature
// covers, and reads a template in S3 as the role. A request for a service of
// Tenka never reaches the issuer.
type emulatorRoleGrants struct {
	mu     sync.Mutex
	keep   bool
	grants map[[32]byte]roleGrant
	// narrow holds the ends of limited sessions by their names. A message that
	// such a session sent to Tenka can outlive its grant.
	narrow map[string]time.Time
}

// roleGrant is one issued session.
type roleGrant struct {
	signer  // the secret is empty unless kept
	until   time.Time
	session string // the ID of the role and the name of the session
	limited bool   // the session may do less, or something else, than its role
	lent    int    // how many containers use the session, 0 for one that STS issued here
	told    bool   // the holder says itself what the AWS Emulator refused
}

// lend admits a session of a role that the AWS Emulator issued without this
// process, such as that of a Lambda function, until the caller releases it.
// The caller has confirmed with the issuer whose session it is.
func (g *emulatorRoleGrants) lend(as signer, session string, until time.Time) (release func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	id := roleGrantID(as.key, as.token)
	grant, known := g.grants[id]
	if known && grant.lent == 0 {
		return func() {}
	}
	if g.grants == nil {
		g.grants = map[[32]byte]roleGrant{}
	}
	g.grants[id] = roleGrant{signer: as, until: until, session: session, lent: grant.lent + 1}
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if grant := g.grants[id]; grant.lent > 1 {
			grant.lent--
			g.grants[id] = grant
		} else if grant.lent == 1 {
			delete(g.grants, id)
		}
	})
}

// withKey finds a session by its access key alone. It proves nothing about who
// sends a request.
func (g *emulatorRoleGrants) withKey(key string, now time.Time) (roleGrant, bool) {
	if g == nil {
		return roleGrant{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, grant := range g.grants {
		if grant.key == key && now.Before(grant.until) {
			return grant, true
		}
	}
	return roleGrant{}, false
}

// find returns a live grant. Nobody may use its identity after its end.
func (g *emulatorRoleGrants) find(key, token string, now time.Time) (roleGrant, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if grant := g.grants[roleGrantID(key, token)]; now.Before(grant.until) {
		return grant, true
	}
	return roleGrant{}, false
}

// limits reports whether a session with this name can have been limited when it
// sent a message. The queue can stamp a message after the end of the session
// that it accepted it from.
func (g *emulatorRoleGrants) limits(session string, sent time.Time) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	end, known := g.narrow[session]
	return known && sent.Before(end.Add(egressPatience))
}

func roleGrantID(key, token string) [32]byte {
	return sha256.Sum256([]byte(key + "\x00" + token))
}

// plainRoleRequest lists the parameters that leave a session with exactly the
// permissions of its role. A session policy narrows them, and a condition can
// depend on a session tag.
var plainRoleRequest = []string{"Action", "Version", "RoleArn", "RoleSessionName", "DurationSeconds", "ExternalId"}

// remember records the session in response, the issuer's answer to request.
// Session tags can pass from one session to the next, so a session is limited
// if the one that requested it was.
func (g *emulatorRoleGrants) remember(request, response []byte, limited bool, now time.Time) bool {
	var doc struct {
		XMLName xml.Name `xml:"AssumeRoleResponse"`
		Results []struct {
			Credentials []struct {
				AccessKeyId, SecretAccessKey, SessionToken, Expiration []string
			} `xml:"Credentials"`
			Session string `xml:"AssumedRoleUser>AssumedRoleId"`
		} `xml:"AssumeRoleResult"`
	}
	form, err := url.ParseQuery(string(request))
	if err != nil || len(response) > 128<<10 || xml.Unmarshal(response, &doc) != nil || len(doc.Results) != 1 || len(doc.Results[0].Credentials) != 1 {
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
	grant := roleGrant{signer: signer{key: key, token: token}, until: exp, session: doc.Results[0].Session, limited: limited}
	for name := range form {
		grant.limited = grant.limited || !slices.Contains(plainRoleRequest, name)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for id, grant := range g.grants {
		if !now.Before(grant.until) {
			delete(g.grants, id)
		}
	}
	id := roleGrantID(key, token)
	if _, duplicate := g.grants[id]; duplicate || len(g.grants) >= 1024 {
		return false
	}
	if g.grants == nil {
		g.grants = map[[32]byte]roleGrant{}
	}
	if g.keep {
		grant.secret = c.SecretAccessKey[0]
		time.AfterFunc(exp.Sub(now), func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.grants[id].until.Equal(exp) {
				delete(g.grants, id)
			}
		})
	}
	g.grants[id] = grant
	// The last message is stamped within the margin of limits, leaves the queue
	// after a minute, and then waits for others.
	maps.DeleteFunc(g.narrow, func(_ string, end time.Time) bool { return now.After(end.Add(10 * egressPatience)) })
	if grant.limited && exp.After(g.narrow[grant.session]) {
		if g.narrow == nil {
			g.narrow = map[string]time.Time{}
		}
		g.narrow[grant.session] = exp
	}
	return true
}

// ForwardEmulatorRole has no access to native handlers or resource
// extensions. The operator signs only the reads of a stack's present templates
// and the copies that prepare a stack. The stack request itself is signed for
// the role. Retain the signed numeric loopback host, while selecting the actual
// TLS peer exclusively from configuration.
func (routes *ServiceRoutes) ForwardEmulatorRole(w http.ResponseWriter, r *http.Request) bool {
	if !routes.ofRole(r) {
		return false
	}
	ip, port, err := net.SplitHostPort(r.Host)
	portNum, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || ip != "127.0.0.1" || portErr != nil || portNum == 0 || r.TLS == nil {
		cfnError(w, ssmFailure{"AccessDenied", "Invalid local role request."})
		return true
	}
	return routes.forwardRole(w, r, nil)
}

func (routes *ServiceRoutes) ofRole(r *http.Request) bool {
	return routes != nil && routes.roles != nil && routes.emulator != nil && r.Header.Get("X-Amz-Security-Token") != "" &&
		!strings.Contains(r.Header.Get("Authorization"), "Credential=TCSIM")
}

// forwardRole is ForwardEmulatorRole for a host that its caller has checked. If
// the host belongs to a service, the signature must have one of its scopes.
func (routes *ServiceRoutes) forwardRole(w http.ResponseWriter, r *http.Request, scopes []serviceScope) bool {
	if !routes.ofRole(r) {
		return false
	}
	token := r.Header.Get("X-Amz-Security-Token")
	deny := func() bool {
		cfnError(w, ssmFailure{"AccessDenied", "Invalid local role request."})
		return true
	}
	sig, err := parseScopedSignature(r, routes, true)
	grant, live := routes.roles.find(sig.key, token, time.Now())
	if !live || scopes != nil && !slices.Contains(scopes, serviceScope{sig.service, sig.region}) {
		return deny()
	}
	delegated := routes.delegated(sig.service) || routes.groupDelegated(sig.service, r.Header.Get("X-Amz-Target"))
	if delegated || routes.calls.serves(sig.service) {
		err = nil // parseScopedSignature knows services, not their operations
	}
	if err == nil {
		err = relayable(r, sig.service)
	}
	if refusal := (Refusal{}); errors.As(err, &refusal) {
		refusal.Write(w, r)
		return true
	}
	if err != nil {
		return deny()
	}
	signed := ";" + sig.headers + ";"
	for _, name := range []string{"x-amz-security-token", "host", "x-amz-date"} {
		if !strings.Contains(signed, ";"+name+";") {
			return deny()
		}
	}
	if !delegated {
		routes.calls.answer(w, r, sig, grant)
		return true
	}
	w.Header().Set("X-Simulator-AWS-Backend", "aws-emulator")
	ctx, cancel := routes.settings.lifetime(r, sig.service, allowTime(w, sig.service))
	defer cancel()
	w, leavePage, entered := routes.enterPage(ctx, w, r, sig.service)
	if !entered {
		return true
	}
	defer leavePage()
	if grant.secret != "" && tooLarge(r, sig) {
		if verifyRelayed(r, sig, grant.secret, time.Now()) != nil {
			return deny()
		}
		return routes.finish(w, r, sig, grant, nil, func() (*http.Response, error) {
			return routes.emulator.relayInParts(ctx, r, sig, grant.signer)
		})
	}
	if zones := routes.zonesFor(sig.service); zones != nil && grant.secret != "" {
		body, err := io.ReadAll(io.LimitReader(r.Body, relayedLimit(sig.service)+1))
		if err != nil || int64(len(body)) > relayedLimit(sig.service) || !grant.verify(r, sig, body, time.Now()) {
			return deny()
		}
		answer, local, body, leave, err := zones.enter(ctx, w, r, body)
		if err == nil {
			sig, err = signAgain(local, sig, grant.signer, body)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return true
		}
		defer leave()
		w, r = answer, local
	}
	interpreted := slices.Contains(interpretedServices, sig.service)
	repeatable, changesCode := routes.standIns.repeatable(r, sig, grant), routes.provisioner.changesCode(r, sig.service)
	if !interpreted && !repeatable && !changesCode && !routes.settings.changedBy(sig.service, r.Header.Get("X-Amz-Target")) {
		return routes.finish(w, r, sig, grant, nil, func() (*http.Response, error) {
			return routes.emulator.relay(ctx, r, sig, nil, "", r.Body, r.ContentLength)
		})
	}
	if interpreted {
		held := &heldResponse{ResponseWriter: w}
		defer held.send() // This runs after every release below.
		w = held
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, relayedLimit(sig.service)+1))
	if err != nil || int64(len(body)) > relayedLimit(sig.service) {
		return deny()
	}
	if grant, live = routes.roles.find(sig.key, token, time.Now()); !live {
		return deny()
	}
	prepares := sig.service == "cloudformation" && routes.channel != nil
	verified := grant.secret != "" && grant.verify(r, sig, body, time.Now())
	if !interpreted && !(verified && (repeatable || changesCode)) { // The AWS Emulator verifies it.
		return routes.finish(w, r, sig, grant, body, func() (*http.Response, error) {
			return routes.emulator.relay(ctx, r, sig, nil, "", bytes.NewReader(body), int64(len(body)))
		})
	}
	if !verified && (grant.secret != "" || prepares) {
		return deny()
	}
	if interpreted {
		// Every later step for the role ends with the grant: a wait, a preparation, a
		// signature and the call itself. Any other request goes on if it has started.
		granted, expire := context.WithDeadline(ctx, grant.until)
		defer expire()
		ctx, r = granted, r.WithContext(granted)
	}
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
	leave, err := routes.enterPools(ctx, sig, r.Header.Values("X-Amz-Target"), body)
	if busy := poolsBusy(""); errors.As(err, &busy) {
		http.Error(w, string(busy), http.StatusServiceUnavailable)
		return true
	}
	if err != nil {
		return deny()
	}
	defer leave()
	var as *signer
	if verified {
		completed, err := routes.complete(ctx, r, sig, grant.signer, stack, body)
		if err != nil {
			cfnError(w, err)
			return true
		}
		if !bytes.Equal(completed, body) {
			body, as = completed, &grant.signer
		}
	}
	var other *standInRole
	if sig.service == "cloudformation" && routes.standIns != nil && verified && !grant.limited {
		prepare, done := context.WithTimeout(ctx, provisionDeadline)
		other, body, err = routes.standIns.forChange(prepare, sig.region, grant, body)
		done()
		if err != nil {
			log.Printf("cannot evaluate the conditions of a role for a stack: %v", err)
			cfnError(w, ssmFailure{"InternalFailure", "TenkaCloud Simulator cannot evaluate the conditions in the policies of this role. Its log has the reason."})
			return true
		}
		if other != nil {
			as = &other.signer
		}
	}
	left, err := routes.enterStacks(ctx, sig, stack)
	if err != nil {
		if other != nil {
			other.sent(true) // Nothing uses the role.
		}
		cfnError(w, err)
		return true
	}
	defer left()
	send := func(as *signer, body []byte) (*http.Response, error) {
		if as != nil && !time.Now().Before(grant.until) {
			return nil, context.DeadlineExceeded // The key signs nothing after the end of its grant.
		}
		resp, err := routes.emulator.relay(ctx, r, sig, as, payloadHash(body), bytes.NewReader(body), int64(len(body)))
		switch {
		case other != nil:
			other.sent(err == nil && resp.StatusCode != http.StatusOK)
		case err == nil && verified && repeatable && time.Now().Before(grant.until):
			return routes.standIns.repeat(ctx, r, sig, grant, body, resp)
		}
		return resp, err
	}
	return routes.finish(w, r, sig, grant, body, func() (*http.Response, error) {
		resp, err := send(as, body)
		if err != nil || !verified {
			return resp, err
		}
		return routes.provisioner.changeImage(ctx, r, sig, body, resp, func(body []byte) (*http.Response, error) { return send(&grant.signer, body) })
	})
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
