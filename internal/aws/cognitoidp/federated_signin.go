package cognitoidp

import (
	"context"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/crewjam/saml"
)

// PoolOwner is another local implementation that stores the user pools. It
// keeps the users, clients, codes and tokens. This package adds only the SAML
// sign-in that the owner does not have.
type PoolOwner interface {
	// Pool performs one Cognito operation. An error answer is an OwnerFailure.
	// The call waits while somebody has reserved the pools. ErrPoolsReserved
	// means that it was never sent.
	Pool(ctx context.Context, operation string, input, output any) error
	// Trigger runs one function. failed reports an error of the function.
	Trigger(ctx context.Context, function string, event []byte) (answer []byte, failed bool, err error)
	// Import adds the one user in a CSV file to a pool and runs no trigger. It
	// reports whether this import has added the user. Only after an
	// UncertainImport can the user still appear.
	Import(ctx context.Context, pool string, file []byte) (added bool, err error)
	// EndImport stops the job of an UncertainImport and reports like Import.
	EndImport(ctx context.Context, pool, job string) (added bool, err error)
	// Reserve keeps every other caller away from the user pools. Until release,
	// only the returned pools can be used.
	Reserve(ctx context.Context) (pools ReservedPools, release func(), err error)
}

// ReservedPools are the user pools without other callers.
type ReservedPools interface {
	Pool(ctx context.Context, operation string, input, output any) error
	// SignIn submits a user name and password to the owner's sign-in page. It
	// returns the address to which the page sends the browser.
	SignIn(ctx context.Context, domain string, query, form url.Values) (*url.URL, error)
}

// ErrPoolsReserved ends a wait for user pools that somebody has reserved.
var ErrPoolsReserved = errors.New("a sign-in still changes a user pool")

// UncertainImport is the failure of an import whose job may still run.
type UncertainImport struct {
	Job string
	Err error
}

func (e UncertainImport) Error() string { return "the user import did not finish: " + e.Err.Error() }
func (e UncertainImport) Unwrap() error { return e.Err }

// OwnerFailure is an error that the owner of the user pools reported.
type OwnerFailure struct{ Code, Message string }

func (e OwnerFailure) Error() string { return e.Code + ": " + e.Message }

func ownerSays(err error, code string) bool {
	var failure OwnerFailure
	return errors.As(err, &failure) && failure.Code == code
}

const (
	federatedLimit      = 64
	federatedSessionTTL = time.Hour
	federatedDeadline   = 60 * time.Second
	maxPoolAttribute    = 2048
)

// FederatedSignIn is a SAML service provider for user pools of a PoolOwner.
// Its state lives in memory: after a restart, a user starts the sign-in again.
type FederatedSignIn struct {
	owner       PoolOwner
	origin      string
	host        string // the host name of origin
	key         *rsa.PrivateKey
	certificate *x509.Certificate
	roots       func() (*x509.CertPool, error)

	// What a sign-in could not put back is repaired in the background until
	// this context ends: the MFA requirement of a pool, or an unfinished user.
	repairs context.Context
	stop    context.CancelFunc
	repair  sync.WaitGroup
	linked  func(Link) // see LinkInvited

	mu       sync.Mutex
	busy     map[string]chan struct{} // users of sign-ins in progress
	requests map[string]federatedRequest
	sessions map[string]federatedSession
	logouts  map[string]federatedLogout
	claims   map[claimedUser]map[string]suppliedClaim
}

// federatedRequest is one AuthnRequest that waits for its only answer.
type federatedRequest struct {
	browser, id, pool, trust string
	query                    url.Values
	idp                      federationProvider
	until                    time.Time
}

// NewFederatedSignIn serves origin. roots returns the authorities that a
// provider's metadata address may use; it is read for each request because an
// identity provider can start after the simulator.
func NewFederatedSignIn(owner PoolOwner, origin string, roots func() (*x509.CertPool, error)) (*FederatedSignIn, error) {
	return newFederatedSignIn(owner, origin, roots, newSAMLSigner)
}

func newFederatedSignIn(owner PoolOwner, origin string, roots func() (*x509.CertPool, error), signer func() (*rsa.PrivateKey, *x509.Certificate, error)) (*FederatedSignIn, error) {
	u, err := parseLocalHostedOrigin(origin)
	if owner == nil || roots == nil || err != nil {
		return nil, errors.New("a federated sign-in requires a pool owner and a numeric-loopback HTTPS origin")
	}
	key, certificate, err := signer()
	if err != nil {
		return nil, err
	}
	repairs, stop := context.WithCancel(context.Background())
	return &FederatedSignIn{owner: owner, origin: hostedOrigin(u), host: u.Hostname(), key: key, certificate: certificate, roots: roots, repairs: repairs, stop: stop,
		busy: map[string]chan struct{}{}, requests: map[string]federatedRequest{}, sessions: map[string]federatedSession{}, logouts: map[string]federatedLogout{},
		claims: map[claimedUser]map[string]suppliedClaim{}}, nil
}

// Close ends the repairs. Call it after the last sign-in has ended.
func (f *FederatedSignIn) Close() {
	f.stop()
	f.repair.Wait()
}

// hold waits until no other sign-in works on the same user.
func (f *FederatedSignIn) hold(ctx context.Context, user string) (release func(), err error) {
	for {
		f.mu.Lock()
		other := f.busy[user]
		if other == nil {
			done := make(chan struct{})
			f.busy[user] = done
			f.mu.Unlock()
			return func() {
				f.mu.Lock()
				defer f.mu.Unlock()
				delete(f.busy, user)
				close(done)
			}, nil
		}
		f.mu.Unlock()
		select {
		case <-other:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// turn is the right of one sign-in to work on users of a pool: on the one that
// its identity names, and on the one to whom the identity is linked.
type turn struct {
	signIn   *FederatedSignIn
	pool     string
	sameCase bool // The pool tells names apart by their case, too.
	names    []string
	releases []func()
}

func (t *turn) take(ctx context.Context, name string) error {
	if !t.sameCase {
		name = strings.ToLower(name)
	}
	if slices.Contains(t.names, name) {
		return nil
	}
	release, err := t.signIn.hold(ctx, t.pool+" "+name)
	if err != nil {
		return errors.Join(err, refusal{http.StatusServiceUnavailable, "An earlier sign-in of this user has not finished. Retry later."})
	}
	t.names, t.releases = append(t.names, name), append(t.releases, release)
	return nil
}

func (t *turn) end() {
	for _, release := range t.releases {
		release()
	}
}

// SigningCertificate returns the certificate for GetSigningCertificate.
func (f *FederatedSignIn) SigningCertificate() string {
	return base64.StdEncoding.EncodeToString(f.certificate.Raw)
}

// refusal is an answer that the browser may see. Its text is fixed: it never
// holds values from the request, the assertion or the owner.
type refusal struct {
	status int
	text   string
}

func (r refusal) Error() string { return r.text }

func refuse(text string) error { return refusal{http.StatusBadRequest, text} }

// Conflict is a PoolOwner's error whose text the browser may see. It names
// something of somebody else that the operator has to look at.
func Conflict(text string) error { return refusal{http.StatusConflict, text} }

var federatedDomain = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")

func (f *FederatedSignIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-TenkaCloud-Simulator", "true")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", hostedBrowserCSP)
	domain, operation, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	serve, method := f.authorize, http.MethodGet
	switch operation {
	case hostedAuthorize:
	case hostedLogoutStart:
		serve = f.logout
	case hostedACS:
		serve, method = f.consume, http.MethodPost
	case hostedLogoutACS:
		serve, method = f.finishLogout, http.MethodPost
	default:
		http.NotFound(w, r)
		return
	}
	if !f.accepts(r) || r.Method != method || !federatedDomain.MatchString(domain) {
		http.Error(w, "Invalid local Cognito endpoint", http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), federatedDeadline)
	defer cancel()
	if err := serve(w, r.WithContext(ctx), domain); err != nil {
		answer := refusal{http.StatusBadGateway, "The owner of the user pool did not complete the request."}
		switch {
		case errors.Is(err, errInvalid):
			answer = refusal{http.StatusBadRequest, "Invalid local Cognito request."}
		case errors.Is(err, ErrPoolsReserved):
			answer = refusal{http.StatusServiceUnavailable, "A sign-in still changes a user pool. Retry later."}
		}
		errors.As(err, &answer)
		http.Error(w, answer.text, answer.status)
	}
}

func (f *FederatedSignIn) accepts(r *http.Request) bool {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !peer.Addr().IsLoopback() || r.TLS == nil || "https://"+r.Host != f.origin ||
		r.URL.RawPath != "" || r.URL.IsAbs() || len(r.URL.RawQuery) > 8192 || r.Header.Get("Authorization") != "" {
		return false
	}
	for name := range r.Header {
		if name == "Forwarded" || strings.HasPrefix(name, "X-Forwarded-") {
			return false
		}
	}
	return true
}

type poolClient struct {
	ClientId, UserPoolId                                                                                                         string
	CallbackURLs, LogoutURLs, AllowedOAuthFlows, AllowedOAuthScopes, SupportedIdentityProviders, ReadAttributes, WriteAttributes []string
	AllowedOAuthFlowsUserPoolClient                                                                                              bool
}

type poolProvider struct {
	UserPoolId                        string
	ProviderName, ProviderType        string
	ProviderDetails, AttributeMapping map[string]string
	IdpIdentifiers                    []string
}

// trustedMetadata identifies where a provider's keys come from: an address or
// a document. A sign-in that began with one cannot end with another.
func (p poolProvider) trustedMetadata() string {
	return hostedDigest(p.ProviderDetails["MetadataURL"] + "\x00" + p.ProviderDetails["MetadataFile"])
}

type userPool struct {
	Id, Arn               string
	LambdaConfig          map[string]any
	UsernameAttributes    []string
	UsernameConfiguration struct{ CaseSensitive *bool }
	SchemaAttributes      []schemaAttribute
}

type schemaAttribute struct {
	Name              string
	Required, Mutable bool
}

// decide reserves the user pools for everything that one decision reads. A
// browser is sent to an address only if its registrations were valid at the
// same time. The reservation has ended when the browser gets its answer.
func (f *FederatedSignIn) decide(ctx context.Context, read func(ReservedPools) error) error {
	pools, release, err := f.owner.Reserve(ctx)
	if err != nil {
		return err
	}
	defer release()
	return read(pools)
}

func findPool(ctx context.Context, pools poolCaller, domain string) (userPool, error) {
	var found struct {
		DomainDescription struct{ Domain, UserPoolId string }
	}
	if err := pools.Pool(ctx, "DescribeUserPoolDomain", map[string]string{"Domain": domain}, &found); err != nil {
		return userPool{}, err
	}
	id := found.DomainDescription.UserPoolId
	if _, ok := hostedPoolRegion(id); !ok || found.DomainDescription.Domain != domain {
		return userPool{}, refuse("No user pool has this domain.")
	}
	var described struct{ UserPool userPool }
	if err := pools.Pool(ctx, "DescribeUserPool", map[string]string{"UserPoolId": id}, &described); err != nil {
		return userPool{}, err
	}
	if described.UserPool.Id != id {
		return userPool{}, errors.New("the owner described another user pool")
	}
	return described.UserPool, nil
}

var poolClientID = regexp.MustCompile(`^[A-Za-z0-9_+]{1,128}$`)

func findClient(ctx context.Context, pools poolCaller, pool, id string) (poolClient, error) {
	if !poolClientID.MatchString(id) {
		return poolClient{}, refuse("client_id does not name a client of this user pool.")
	}
	var described struct{ UserPoolClient poolClient }
	err := pools.Pool(ctx, "DescribeUserPoolClient", map[string]string{"UserPoolId": pool, "ClientId": id}, &described)
	if ownerSays(err, "ResourceNotFoundException") || err == nil && (described.UserPoolClient.ClientId != id || described.UserPoolClient.UserPoolId != pool) {
		return poolClient{}, refuse("client_id does not name a client of this user pool.")
	}
	return described.UserPoolClient, err
}

func findProvider(ctx context.Context, pools poolCaller, pool, name string) (poolProvider, error) {
	var described struct{ IdentityProvider poolProvider }
	err := pools.Pool(ctx, "DescribeIdentityProvider", map[string]string{"UserPoolId": pool, "ProviderName": name}, &described)
	if ownerSays(err, "ResourceNotFoundException") || err == nil && (described.IdentityProvider.ProviderName != name || described.IdentityProvider.UserPoolId != pool) {
		return poolProvider{}, refuse("identity_provider does not name a provider of this user pool.")
	}
	return described.IdentityProvider, err
}

// signInQuery accepts the parameters of an authorization code request. Cognito
// forwards a login_hint to other kinds of providers, but not to a SAML one.
func signInQuery(raw string) (url.Values, error) {
	q, err := url.ParseQuery(raw)
	if err != nil || !hostedStrictFields(q, "response_type client_id redirect_uri scope state nonce code_challenge code_challenge_method identity_provider lang login_hint", 4096) {
		return nil, refuse("The sign-in request has a repeated, oversized or unsupported parameter.")
	}
	if q.Has("state") && q.Get("state") == "" {
		return nil, refuse("The state parameter is empty. The owner of the user pool would not return it.")
	}
	if q.Get("response_type") != "code" {
		return nil, refuse("Only response_type=code is supported.")
	}
	// Like Cognito, accept a client that does not use PKCE. A challenge that the
	// owner could not verify ends here, before anything has changed.
	if (q.Has("code_challenge") || q.Has("code_challenge_method")) && (q.Get("code_challenge_method") != "S256" || !hostedCanonicalNonce(q.Get("code_challenge"))) {
		return nil, refuse("A sign-in with PKCE needs code_challenge_method=S256 and the code_challenge of a verifier.")
	}
	return q, nil
}

// registered returns the address of a list that equals the one of a request, or
// nothing. The browser goes only to text that the owner of the user pool has
// stored, never to the text of the request.
func registered(addresses []string, asked string) string {
	if at := slices.Index(addresses, asked); at >= 0 {
		return addresses[at]
	}
	return ""
}

// linkable reports whether the page that ends a sign-in or a sign-out can link
// to an address. The owner also registers ones that open an application.
func linkable(address string) bool {
	u, err := url.Parse(address)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https")
}

// signInBinding checks a request against the registrations as they are now.
func signInBinding(ctx context.Context, pools poolCaller, pool string, q url.Values) (poolClient, poolProvider, error) {
	client, err := findClient(ctx, pools, pool, q.Get("client_id"))
	if err != nil {
		return poolClient{}, poolProvider{}, err
	}
	for _, scope := range strings.Fields(q.Get("scope")) {
		if !slices.Contains(client.AllowedOAuthScopes, scope) {
			return poolClient{}, poolProvider{}, refuse("The client may not request this scope.")
		}
	}
	switch name := q.Get("identity_provider"); {
	case registered(client.CallbackURLs, q.Get("redirect_uri")) == "":
		return poolClient{}, poolProvider{}, refuse("redirect_uri is not a callback URL of this client.")
	case !linkable(q.Get("redirect_uri")):
		return poolClient{}, poolProvider{}, refuse("redirect_uri is not an HTTP or HTTPS address, and the page that ends the sign-in cannot open another one.")
	case strings.ContainsAny(q.Get("redirect_uri"), "?#"):
		// The owner appends "?code=…" without a look at a query that is there.
		return poolClient{}, poolProvider{}, refuse("redirect_uri has a query or a fragment, to which the owner of the user pool cannot add its answer.")
	case !client.AllowedOAuthFlowsUserPoolClient || !slices.Contains(client.AllowedOAuthFlows, "code"):
		return poolClient{}, poolProvider{}, refuse("The client does not allow the authorization code flow.")
	case !slices.Contains(client.SupportedIdentityProviders, name):
		return poolClient{}, poolProvider{}, refuse("The client does not support this identity provider.")
	default:
		provider, err := findProvider(ctx, pools, pool, name)
		if err != nil {
			return poolClient{}, poolProvider{}, err
		}
		if provider.ProviderType != "SAML" || strings.EqualFold(provider.ProviderDetails["EncryptedResponses"], "true") {
			return poolClient{}, poolProvider{}, refuse("Only SAML providers with unencrypted responses are supported.")
		}
		return client, provider, nil
	}
}

// trust reads the provider's metadata from the pool or from this computer. The
// provider's pages post their answers to this origin with a cookie that a
// browser sends only within one site: HTTPS and the same host name.
func (f *FederatedSignIn) trust(ctx context.Context, p poolProvider) (federationProvider, error) {
	document := p.ProviderDetails["MetadataFile"]
	if location := p.ProviderDetails["MetadataURL"]; location != "" {
		var err error
		if document, err = f.fetchMetadata(ctx, location); err != nil {
			return federationProvider{}, err
		}
	}
	now := time.Now().UTC()
	idp, err := readIdPMetadata(document, signsOut(p), now)
	if err != nil || !printableNonSpace(idp.EntityID, maxFederationURL) || !idp.currentPin(now) {
		return federationProvider{}, refusal{http.StatusBadGateway, "The identity provider's metadata is not usable."}
	}
	_, err = hostedLocalURL(idp.RedirectURL, false, f.host)
	if err == nil && idp.SignoutURL != "" {
		_, err = hostedLocalURL(idp.SignoutURL, false, f.host)
	}
	if err != nil {
		return federationProvider{}, refuse("The identity provider's sign-in and sign-out pages must be HTTPS addresses of " + f.host + ".")
	}
	return idp, nil
}

func signsOut(p poolProvider) bool {
	return strings.EqualFold(p.ProviderDetails["IDPSignout"], "true")
}

func (f *FederatedSignIn) fetchMetadata(ctx context.Context, location string) (string, error) {
	u, err := localFederationURL(location, true) // Entra ID names the application in the query
	if err != nil || u.Scheme != "https" {
		return "", refuse("The identity provider's MetadataURL must be an HTTPS address of this computer, with a numeric loopback host and a port.")
	}
	unreachable := refusal{http.StatusBadGateway, "The identity provider's metadata could not be read."}
	roots, err := f.roots()
	if err != nil {
		return "", unreachable
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", unreachable
	}
	// No proxy, ambient trust roots, credentials or redirects.
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10}
	response, err := transport.RoundTrip(request)
	if err != nil {
		return "", unreachable
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxFederationXML+1))
	if err != nil || response.StatusCode != http.StatusOK || len(data) > maxFederationXML {
		return "", unreachable
	}
	return string(data), nil
}

func (f *FederatedSignIn) serviceProvider(domain, pool string, idp *federationProvider) *saml.ServiceProvider {
	return poolServiceProvider(pool, f.origin+"/"+domain, f.key, f.certificate, true, idp)
}

// bindBrowser gives one browser the only secret that can use a relay state.
func (f *FederatedSignIn) bindBrowser(w http.ResponseWriter, path, relay string, until time.Time) (digest string) {
	secret := hostedRandom()
	http.SetCookie(w, &http.Cookie{Name: relayCookie(relay), Value: secret, Path: path,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: until})
	return hostedDigest(secret)
}

func (f *FederatedSignIn) releaseBrowser(w http.ResponseWriter, path, relay string) {
	http.SetCookie(w, &http.Cookie{Name: relayCookie(relay), Path: path, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

// A name per relay state lets one browser sign in from two tabs.
func relayCookie(relay string) string { return "tcs_saml_" + hostedDigest(relay)[:22] }

func holdsRelay(r *http.Request, relay, browser string) bool {
	cookies := r.CookiesNamed(relayCookie(relay))
	return len(cookies) == 1 && hostedSameValue(hostedDigest(cookies[0].Value), browser)
}

func dropExpired[T any](entries map[string]T, until func(T) time.Time) {
	now := time.Now()
	for key, entry := range entries {
		if !now.Before(until(entry)) {
			delete(entries, key)
		}
	}
}

func (f *FederatedSignIn) authorize(w http.ResponseWriter, r *http.Request, domain string) error {
	q, err := signInQuery(r.URL.RawQuery)
	if err != nil {
		return err
	}
	pool, err := findPool(r.Context(), f.owner, domain)
	if err != nil {
		return err
	}
	if _, err := pool.triggers(); err != nil {
		return err
	}
	client, provider, err := signInBinding(r.Context(), f.owner, pool.Id, q)
	if err != nil {
		return err
	}
	// A request without a scope gets all of its client. The owner's page names
	// them, so the request to the page does it too, in the same way.
	scopes := strings.Fields(q.Get("scope"))
	if len(scopes) == 0 {
		scopes = client.AllowedOAuthScopes
	}
	q.Set("scope", strings.Join(scopes, " "))
	idp, err := f.trust(r.Context(), provider)
	if err != nil {
		return err
	}
	sp := f.serviceProvider(domain, pool.Id, &idp)
	request, err := sp.MakeAuthenticationRequest(idp.RedirectURL, saml.HTTPRedirectBinding, saml.HTTPPostBinding)
	if err != nil {
		return err
	}
	relay := hostedRandom()
	target, err := request.Redirect(relay, sp)
	if err != nil {
		return err
	}
	pending := federatedRequest{id: request.ID, pool: pool.Id, trust: provider.trustedMetadata(), query: q, idp: idp, until: time.Now().Add(hostedPendingTTL)}
	if err := f.await(w, "/"+domain+"/"+hostedACS, relay, pending); err != nil {
		return err
	}
	http.Redirect(w, r, target.String(), http.StatusFound)
	return nil
}

// await keeps a request for its browser. Like every holder of the lock, it
// writes no answer: a browser that does not read would hold up everyone.
func (f *FederatedSignIn) await(w http.ResponseWriter, path, relay string, pending federatedRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	dropExpired(f.requests, func(p federatedRequest) time.Time { return p.until })
	if len(f.requests) >= federatedLimit {
		return refusal{http.StatusServiceUnavailable, "Too many sign-ins are waiting for an identity provider."}
	}
	pending.browser = f.bindBrowser(w, path, relay, pending.until)
	f.requests[hostedDigest(relay)] = pending
	return nil
}

// take removes the request that this browser may answer. The answer is used
// once, whether or not it proves to be valid.
func (f *FederatedSignIn) take(r *http.Request, relay string) (federatedRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := hostedDigest(relay)
	pending, ok := f.requests[key]
	if !ok || !holdsRelay(r, relay, pending.browser) {
		return federatedRequest{}, false
	}
	delete(f.requests, key)
	return pending, time.Now().Before(pending.until)
}

// registrations reads what a waiting sign-in depends on again. It can have
// changed whenever the browser or the sign-in had to wait.
func registrations(ctx context.Context, pools poolCaller, domain string, pending federatedRequest) (userPool, poolClient, poolProvider, error) {
	pool, err := findPool(ctx, pools, domain)
	if err != nil {
		return pool, poolClient{}, poolProvider{}, err
	}
	client, provider, err := signInBinding(ctx, pools, pool.Id, pending.query)
	if err == nil && (pool.Id != pending.pool || provider.trustedMetadata() != pending.trust) {
		err = refuse("The user pool's identity provider changed during the sign-in. Start the sign-in again.")
	}
	return pool, client, provider, err
}

func (f *FederatedSignIn) consume(w http.ResponseWriter, r *http.Request, domain string) error {
	form, err := hostedPost(r, "SAMLResponse RelayState", 256<<10)
	if err != nil || len(form) != 2 {
		return refuse("The identity provider's answer is not a SAML response to this service provider.")
	}
	relay := form.Get("RelayState")
	pending, ok := f.take(r, relay)
	if !ok {
		return refuse("No sign-in of this browser waits for this answer. Start the sign-in again.")
	}
	f.releaseBrowser(w, "/"+domain+"/"+hostedACS, relay)
	raw, err := base64.StdEncoding.DecodeString(form.Get("SAMLResponse"))
	if err != nil {
		return refuse("The identity provider's answer is not a SAML response to this service provider.")
	}
	pool, client, provider, err := registrations(r.Context(), f.owner, domain, pending)
	if err != nil {
		return err
	}
	sp := f.serviceProvider(domain, pool.Id, &pending.idp)
	unsafe := map[string]bool{}
	assertion, err := verifySAMLResponse(sp, pending.idp.EntityID, pending.id, raw, unsafe)
	if err != nil {
		return refuse("The SAML response is not a valid answer to this sign-in.")
	}
	subject, err := federatedSubject(assertion, pending.idp.EntityID, sp.EntityID)
	if err != nil {
		return err
	}
	attributes, err := poolAttributes(assertion, provider.AttributeMapping, client.WriteAttributes, unsafe)
	if err != nil {
		return err
	}
	target, err := f.signIn(r.Context(), pool, domain, pending.query, client, federatedUser{provider: provider.ProviderName, subject: subject, attributes: attributes})
	var denied triggerRefusal
	refused := errors.As(err, &denied)
	if err != nil && !refused {
		return err
	}
	// The address of the request may no longer be the client's.
	err = f.decide(r.Context(), func(pools ReservedPools) (err error) {
		_, client, provider, err = registrations(r.Context(), pools, domain, pending)
		return err
	})
	if err != nil {
		return err
	}
	if !refused {
		f.startSession(w, r, domain, pool.Id, pending, assertion, signsOut(provider))
		return returnToApplication(w, "Sign-in complete", target)
	}
	// Cognito reports a trigger's refusal to the application.
	target, err = denied.callback(registered(client.CallbackURLs, pending.query.Get("redirect_uri")), pending.query["state"])
	if err != nil {
		return err
	}
	return returnToApplication(w, "Sign-in complete", target)
}

// returnToApplication stops the identity provider's form submission at this
// origin. Its form-action policy would refuse an HTTP redirect.
func returnToApplication(w http.ResponseWriter, title string, target *url.URL) error {
	nonce := hostedRandom()
	page, err := completionHTML(title, nonce, target.String())
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", hostedBrowserCSP+"; script-src 'nonce-"+nonce+"'")
	_, _ = w.Write(page)
	return nil
}

// federatedSubject returns the NameID, from which Cognito derives the user.
func federatedSubject(a *saml.Assertion, issuer, audience string) (string, error) {
	n := a.Subject.NameID
	if !printableNonSpace(n.Value, 128) || n.NameQualifier != "" && n.NameQualifier != issuer ||
		n.SPNameQualifier != "" && n.SPNameQualifier != audience {
		return "", refuse("The SAML response names no usable user.")
	}
	return n.Value, nil
}

// poolAttributes applies a provider's attribute mapping. An attribute that
// the assertion does not have is absent from the result. An empty value means
// that the user loses the attribute.
func poolAttributes(a *saml.Assertion, mapping map[string]string, writable []string, unsafe map[string]bool) (map[string]string, error) {
	values := map[string][]string{}
	for _, statement := range a.AttributeStatements {
		for _, attribute := range statement.Attributes {
			for _, v := range attribute.Values {
				if unsafe[attribute.Name] || !plainAttributeValue(v, true) {
					values[attribute.Name] = append(values[attribute.Name], "\x00")
					continue
				}
				values[attribute.Name] = append(values[attribute.Name], v.Value)
			}
		}
	}
	result := map[string]string{}
	for destination, source := range mapping {
		found := values[source]
		if len(found) == 0 || !clientWrites(writable, destination) {
			continue
		}
		value := found[0]
		if len(found) > 1 {
			value = flattenAttribute(found)
		}
		if destination == "username" || destination == "sub" || destination == "identities" || strings.Contains(strings.Join(found, ""), "\x00") || utf8.RuneCountInString(value) > maxPoolAttribute {
			return nil, refuse("The provider's attribute mapping or an attribute value is not supported.")
		}
		result[destination] = value
	}
	return result, nil
}

// clientWrites follows WriteAttributes. Cognito lists the attribute that
// holds an address there, not the one that says whether it is verified.
func clientWrites(writable []string, name string) bool {
	if len(writable) == 0 {
		return !strings.HasPrefix(name, "custom:")
	}
	switch name {
	case "email_verified":
		name = "email"
	case "phone_number_verified":
		name = "phone_number"
	}
	return slices.Contains(writable, name)
}

// flattenAttribute joins several values as Cognito documents it: form-encoded
// except for the characters . - * and _, in square brackets.
func flattenAttribute(values []string) string {
	encoded := make([]string, len(values))
	for i, value := range values {
		encoded[i] = strings.NewReplacer("%2A", "*", "~", "%7E").Replace(url.QueryEscape(value))
	}
	return "[" + strings.Join(encoded, ",") + "]"
}
