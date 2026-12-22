package cognitoidp

import (
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/crewjam/saml"
)

// federatedSession is what a single sign-out needs to name the user's session
// at the identity provider. It grants nothing in the user pool.
type federatedSession struct {
	pool, provider string
	idp            federationProvider
	name           saml.NameID
	index          string
	until          time.Time
}

// federatedLogout is one LogoutRequest that waits for its only answer.
type federatedLogout struct {
	browser, id, pool string
	idp               federationProvider
	target            *url.URL
	until             time.Time
}

func federatedSessionCookie(domain string) string { return "tcs_session_" + domain }

func (f *FederatedSignIn) startSession(w http.ResponseWriter, domain, pool string, request federatedRequest, a *saml.Assertion) {
	until := time.Now().Add(federatedSessionTTL)
	statement := a.AuthnStatements[0]
	if end := statement.SessionNotOnOrAfter; end != nil && end.Before(until) {
		until = *end
	}
	if !printableNonSpace(statement.SessionIndex, 256) {
		return
	}
	secret := hostedRandom()
	f.mu.Lock()
	defer f.mu.Unlock()
	dropExpired(f.sessions, func(s federatedSession) time.Time { return s.until })
	if len(f.sessions) >= federatedLimit {
		return // The user can still leave the application, not the provider.
	}
	f.sessions[hostedDigest(secret)] = federatedSession{pool: pool, provider: request.query.Get("identity_provider"), idp: request.idp,
		name: *a.Subject.NameID, index: statement.SessionIndex, until: until}
	http.SetCookie(w, &http.Cookie{Name: federatedSessionCookie(domain), Value: secret, Path: "/" + domain + "/" + hostedLogoutStart,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: until})
}

// endSession forgets the browser's session and returns it if it was current.
func (f *FederatedSignIn) endSession(w http.ResponseWriter, r *http.Request, domain, pool string) (federatedSession, bool) {
	cookies := r.CookiesNamed(federatedSessionCookie(domain))
	if len(cookies) == 0 {
		return federatedSession{}, false
	}
	http.SetCookie(w, &http.Cookie{Name: federatedSessionCookie(domain), Path: "/" + domain + "/" + hostedLogoutStart,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	key := hostedDigest(cookies[0].Value)
	f.mu.Lock()
	defer f.mu.Unlock()
	session, ok := f.sessions[key]
	delete(f.sessions, key)
	return session, ok && session.pool == pool && time.Now().Before(session.until)
}

func (f *FederatedSignIn) logout(w http.ResponseWriter, r *http.Request, domain string) error {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q["client_id"]) != 1 || len(q["logout_uri"]) != 1 {
		return refuse("A sign-out needs one client_id and one logout_uri.")
	}
	pool, err := f.pool(r.Context(), domain)
	if err != nil {
		return err
	}
	client, err := f.client(r.Context(), pool.Id, q.Get("client_id"))
	if err != nil {
		return err
	}
	target, err := url.Parse(q.Get("logout_uri"))
	if err != nil || !slices.Contains(client.LogoutURLs, q.Get("logout_uri")) {
		return refuse("logout_uri is not a sign-out URL of this client.")
	}
	session, ok := f.endSession(w, r, domain, pool.Id)
	if ok {
		// The provider may have been removed or replaced since the sign-in.
		provider, err := f.provider(r.Context(), pool.Id, session.provider)
		ok = err == nil && signsOut(provider)
	}
	if !ok || session.idp.SignoutURL == "" {
		http.Redirect(w, r, target.String(), http.StatusFound)
		return nil
	}
	sp := f.serviceProvider(domain, pool.Id, &session.idp)
	request, err := sp.MakeLogoutRequest(session.idp.SignoutURL, session.name.Value, saml.WithSessionIndex(session.index), func(request *saml.LogoutRequest) {
		request.NameID.Format = session.name.Format
		request.NameID.NameQualifier = session.name.NameQualifier
		request.NameID.SPNameQualifier = session.name.SPNameQualifier
	})
	if err != nil {
		return err
	}
	relay := hostedRandom()
	destination, err := sp.RedirectLogoutRequestURL(request, relay)
	if err != nil {
		return err
	}
	until := time.Now().Add(hostedLogoutTTL)
	f.mu.Lock()
	defer f.mu.Unlock()
	dropExpired(f.logouts, func(l federatedLogout) time.Time { return l.until })
	if len(f.logouts) >= federatedLimit {
		return refusal{http.StatusServiceUnavailable, "Too many sign-outs are waiting for an identity provider."}
	}
	browser := f.bindBrowser(w, "/"+domain+"/"+hostedLogoutACS, relay, until)
	f.logouts[hostedDigest(relay)] = federatedLogout{browser: browser, id: request.ID, pool: pool.Id, idp: session.idp, target: target, until: until}
	http.Redirect(w, r, destination.String(), http.StatusFound)
	return nil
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
	return returnToApplication(w, "Sign-out complete", pending.target)
}
