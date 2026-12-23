package cognitoidp

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/crewjam/saml"
)

// federatedSession is what a single sign-out needs to name the user's session
// at the identity provider. It grants nothing in the user pool.
type federatedSession struct {
	pool, provider, trust string
	idp                   federationProvider
	name                  saml.NameID
	index                 string
	until                 time.Time
}

// federatedLogout is one LogoutRequest that waits for its only answer.
type federatedLogout struct {
	browser, id, pool, client, address string
	idp                                federationProvider
	until                              time.Time
}

func federatedSessionCookie(domain string) string { return "tcs_session_" + domain }

// startSession replaces the browser's session with the one of a new sign-in.
// Without a new one, a sign-out would end the session of the user before.
func (f *FederatedSignIn) startSession(w http.ResponseWriter, r *http.Request, domain, pool string, request federatedRequest, a *saml.Assertion, signsOut bool) {
	until := time.Now().Add(federatedSessionTTL)
	statement := a.AuthnStatements[0]
	if end := statement.SessionNotOnOrAfter; end != nil && end.Before(until) {
		until = *end
	}
	secret := hostedRandom()
	f.mu.Lock()
	defer f.mu.Unlock()
	dropExpired(f.sessions, func(s federatedSession) time.Time { return s.until })
	f.endSession(w, r, domain)
	if !signsOut || !printableNonSpace(statement.SessionIndex, 256) || len(f.sessions) >= federatedLimit {
		return // The user can still leave the application, not the provider.
	}
	f.sessions[hostedDigest(secret)] = federatedSession{pool: pool, provider: request.query.Get("identity_provider"), trust: request.trust, idp: request.idp,
		name: *a.Subject.NameID, index: statement.SessionIndex, until: until}
	// The path covers the next sign-in, which has to find this session.
	http.SetCookie(w, &http.Cookie{Name: federatedSessionCookie(domain), Value: secret, Path: "/" + domain + "/",
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: until})
}

// session returns the browser's session if it is current.
func (f *FederatedSignIn) session(r *http.Request, domain, pool string) (federatedSession, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, cookie := range r.CookiesNamed(federatedSessionCookie(domain)) {
		if session, ok := f.sessions[hostedDigest(cookie.Value)]; ok && session.pool == pool && time.Now().Before(session.until) {
			return session, true
		}
	}
	return federatedSession{}, false
}

// endSession forgets the browser's session and reports whether there was one.
// The caller holds the lock.
func (f *FederatedSignIn) endSession(w http.ResponseWriter, r *http.Request, domain string) bool {
	cookies := r.CookiesNamed(federatedSessionCookie(domain))
	if len(cookies) == 0 {
		return false
	}
	http.SetCookie(w, &http.Cookie{Name: federatedSessionCookie(domain), Path: "/" + domain + "/",
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	before := len(f.sessions)
	for _, cookie := range cookies {
		delete(f.sessions, hostedDigest(cookie.Value))
	}
	return len(f.sessions) < before
}

func (f *FederatedSignIn) logout(w http.ResponseWriter, r *http.Request, domain string) error {
	destination, err := f.signOut(w, r, domain)
	if err != nil {
		return err
	}
	http.Redirect(w, r, destination.String(), http.StatusFound)
	return nil
}

// signOutAddress returns the address to which a client's sign-out leads now.
func signOutAddress(ctx context.Context, pools poolCaller, pool, id, asked string) (*url.URL, error) {
	client, err := findClient(ctx, pools, pool, id)
	if err != nil {
		return nil, err
	}
	address := registered(client.LogoutURLs, asked)
	switch {
	case address == "":
		return nil, refuse("logout_uri is not a sign-out URL of this client.")
	case !linkable(address):
		return nil, refuse("logout_uri is not an HTTP or HTTPS address, and the page that ends the sign-out cannot open another one.")
	}
	return url.Parse(address)
}

// signOut ends the browser's session and returns where the browser goes. It
// sets cookies but writes no answer, so none is written under the lock.
func (f *FederatedSignIn) signOut(w http.ResponseWriter, r *http.Request, domain string) (*url.URL, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["client_id"]) != 1 || len(q["logout_uri"]) != 1 {
		return nil, refuse("A sign-out needs one client_id and one logout_uri.")
	}
	var pool userPool
	var target *url.URL
	var session federatedSession
	var ok bool
	err = f.decide(r.Context(), func(pools ReservedPools) (err error) {
		if pool, err = findPool(r.Context(), pools, domain); err != nil {
			return err
		}
		if target, err = signOutAddress(r.Context(), pools, pool.Id, q.Get("client_id"), q.Get("logout_uri")); err != nil {
			return err
		}
		if session, ok = f.session(r, domain, pool.Id); !ok {
			return nil
		}
		// A provider that was removed or replaced since the sign-in does not know
		// the session. Another one with its name must not receive it either.
		provider, err := findProvider(r.Context(), pools, pool.Id, session.provider)
		ok = err == nil && provider.ProviderType == "SAML" && provider.trustedMetadata() == session.trust && signsOut(provider)
		if errors.As(err, new(refusal)) {
			return nil
		}
		return err
	})
	if err != nil {
		return nil, err // The browser keeps its session and can try again.
	}
	if !ok || session.idp.SignoutURL == "" {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.endSession(w, r, domain)
		return target, nil
	}
	sp := f.serviceProvider(domain, pool.Id, &session.idp)
	request, err := sp.MakeLogoutRequest(session.idp.SignoutURL, session.name.Value, saml.WithSessionIndex(session.index), func(request *saml.LogoutRequest) {
		request.NameID.Format = session.name.Format
		request.NameID.NameQualifier = session.name.NameQualifier
		request.NameID.SPNameQualifier = session.name.SPNameQualifier
	})
	if err != nil {
		return nil, err
	}
	relay := hostedRandom()
	destination, err := sp.RedirectLogoutRequestURL(request, relay)
	if err != nil {
		return nil, err
	}
	until := time.Now().Add(hostedLogoutTTL)
	f.mu.Lock()
	defer f.mu.Unlock()
	dropExpired(f.logouts, func(l federatedLogout) time.Time { return l.until })
	if len(f.logouts) >= federatedLimit {
		return nil, refusal{http.StatusServiceUnavailable, "Too many sign-outs are waiting for an identity provider."}
	}
	if !f.endSession(w, r, domain) {
		return target, nil // Another tab has just signed out.
	}
	browser := f.bindBrowser(w, "/"+domain+"/"+hostedLogoutACS, relay, until)
	f.logouts[hostedDigest(relay)] = federatedLogout{browser: browser, id: request.ID, pool: pool.Id, client: q.Get("client_id"), address: q.Get("logout_uri"), idp: session.idp, until: until}
	return destination, nil
}

func (f *FederatedSignIn) finishLogout(w http.ResponseWriter, r *http.Request, domain string) error {
	form, err := hostedPost(r, "SAMLResponse RelayState", 24<<10)
	if err != nil || len(form) != 2 {
		return refuse("The identity provider's answer is not a SAML logout response.")
	}
	relay := form.Get("RelayState")
	f.mu.Lock()
	key := hostedDigest(relay)
	pending, ok := f.logouts[key]
	if ok = ok && holdsRelay(r, relay, pending.browser); ok {
		delete(f.logouts, key)
	}
	f.mu.Unlock()
	if !ok || !time.Now().Before(pending.until) {
		return refuse("No sign-out of this browser waits for this answer.")
	}
	f.releaseBrowser(w, "/"+domain+"/"+hostedLogoutACS, relay)
	if verifyLogoutResponse(f.serviceProvider(domain, pending.pool, &pending.idp), pending.idp.EntityID, pending.id, r, form) != nil {
		return refuse("The identity provider did not confirm the sign-out.")
	}
	// The client can have lost the address while the browser was away.
	var target *url.URL
	err = f.decide(r.Context(), func(pools ReservedPools) error {
		pool, err := findPool(r.Context(), pools, domain)
		if err == nil && pool.Id != pending.pool {
			err = refuse("The domain moved to another user pool during the sign-out.")
		}
		if err == nil {
			target, err = signOutAddress(r.Context(), pools, pool.Id, pending.client, pending.address)
		}
		return err
	})
	if err != nil {
		return err
	}
	return returnToApplication(w, "Sign-out complete", target)
}
