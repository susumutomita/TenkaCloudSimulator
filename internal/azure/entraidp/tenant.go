package entraidp

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
)

const (
	tenantFlowLife   = 5 * time.Minute
	maxTenantFlows   = 64
	maxTenantMessage = 12 << 10
	federationPath   = "/federationmetadata/2007-06/federationmetadata.xml"
)

// Applications finds the enterprise applications of one directory. Every call
// reads the current configuration.
type Applications interface {
	Subject() (tenant, user string)
	// ByClient finds an application by its client ID.
	ByClient(appID string) (Application, bool)
	// ByIdentifier finds the application that has this exact identifier URI.
	ByIdentifier(entityID string) (Application, bool)
}

// Application is one enterprise application at the time of the lookup.
type Application struct {
	AppID, Name string
	ReplyURLs   []string
	Access      DirectoryAccess
}

// TenantConfig is supplied by the trusted launcher.
type TenantConfig struct {
	Applications Applications
	Origin       string
	LocalReplies []LocalReply
	Until        time.Time
	// Publish stores the current login code where only the owner can read it.
	Publish func(code string) error
}

// TenantPublication holds the public addresses of a tenant issuer.
type TenantPublication struct {
	Directory
	Issuer, SignInURL, MetadataURL string
}

// Tenant is the SAML issuer of a whole directory. It has no registrations of
// its own: each request is decided by the application's settings in the
// directory. It keeps no browser session, so every sign-in needs a code.
type Tenant struct {
	apps    Applications
	origin  string
	local   []LocalReply
	until   time.Time
	publish func(string) error
	public  TenantPublication

	mu     sync.Mutex
	closed bool
	code   [sha256.Size]byte
	flows  map[string]*tenantFlow
}

// tenantFlow is one open sign-in form.
type tenantFlow struct {
	request  tenantRequest
	appID    string
	name     string
	to       destination
	browser  [sha256.Size]byte
	codes    [][sha256.Size]byte // valid while this form was open
	attempts int
	expires  time.Time
}

type tenantRequest struct {
	id, entityID, acs, nameFormat string
	relay                         string
	hasRelay                      bool
}

// NewTenant publishes the first login code before it returns.
func NewTenant(config TenantConfig) (*Tenant, error) {
	if config.Applications == nil || config.Publish == nil {
		return nil, errors.New("a directory and a private code publisher are required")
	}
	if _, err := exactLoopbackURL(config.Origin, false); err != nil {
		return nil, err
	}
	var dir Directory
	var err error
	dir.TenantID, dir.ObjectID = config.Applications.Subject()
	if dir.email, err = syntheticEmail(dir.TenantID, dir.ObjectID); err != nil {
		return nil, err
	}
	base := config.Origin + "/" + dir.TenantID
	t := &Tenant{apps: config.Applications, origin: config.Origin, local: config.LocalReplies, until: config.Until, publish: config.Publish,
		public: TenantPublication{Directory: dir, Issuer: base + "/", SignInURL: base + "/saml2", MetadataURL: base + federationPath},
		flows:  make(map[string]*tenantFlow)}
	return t, t.rotate()
}

// Public returns the addresses that a startup script hands out.
func (t *Tenant) Public() TenantPublication { return t.public }

// Close ends every open sign-in.
func (t *Tenant) Close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	clear(t.flows)
}

// Handles reports whether a path belongs to this issuer and not to Graph.
func (t *Tenant) Handles(path string) bool {
	return t.origin+path == t.public.SignInURL || t.metadataPath(path)
}

func (t *Tenant) metadataPath(path string) bool {
	return strings.EqualFold(t.origin+path, t.public.MetadataURL)
}

// rotate replaces the login code. A form that is open keeps the codes that
// were current since it was opened, so that parallel sign-ins do not disturb
// each other.
func (t *Tenant) rotate() error {
	code := randomOpaque()
	if err := t.publish(code); err != nil {
		return errors.New("could not publish a login code")
	}
	t.code = sha256.Sum256([]byte(code))
	for _, flow := range t.flows {
		flow.codes = append(flow.codes, t.code)
	}
	return nil
}

func (t *Tenant) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w.Header(), "'none'")
	if !admittedAt(t.origin, r) {
		refused(w, http.StatusForbidden)
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now().UTC()
	if t.closed || !now.Before(t.until) {
		refused(w, http.StatusGone)
		return
	}
	for id, flow := range t.flows {
		if !now.Before(flow.expires) {
			delete(t.flows, id)
		}
	}
	empty := r.ContentLength == 0 && len(r.TransferEncoding) == 0 && len(r.URL.RawQuery) <= queryLimit
	switch {
	case t.metadataPath(r.URL.Path) && r.Method == http.MethodGet && empty:
		t.metadata(w, r, now)
	case t.origin+r.URL.Path != t.public.SignInURL:
		refused(w, http.StatusNotFound)
	case r.Method == http.MethodGet && empty:
		t.receive(w, r, now)
	case r.Method == http.MethodPost:
		t.finish(w, r, now)
	default:
		refused(w, http.StatusBadRequest)
	}
}

// metadata describes the issuer to one application, with the certificate that
// the application prefers.
func (t *Tenant) metadata(w http.ResponseWriter, r *http.Request, now time.Time) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(q) != 1 || len(q["appid"]) != 1 {
		refused(w, http.StatusBadRequest)
		return
	}
	app, ok := t.apps.ByClient(q.Get("appid"))
	if !ok {
		refused(w, http.StatusNotFound)
		return
	}
	idp, err := t.signer(app)
	if err != nil {
		refused(w, http.StatusNotFound)
		return
	}
	document, err := publishedMetadata(idp, earlier(t.until, idp.Certificate.NotAfter), t.public.SignInURL)
	if err != nil {
		refused(w, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/samlmetadata+xml")
	_, _ = w.Write(document)
}

func (t *Tenant) signer(app Application) (*saml.IdentityProvider, error) {
	key, der, err := app.Access.SigningCertificate()
	if err != nil {
		return nil, err
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	issuer, _ := url.Parse(t.public.Issuer)
	sso, _ := url.Parse(t.public.SignInURL)
	return &saml.IdentityProvider{MetadataURL: *issuer, SSOURL: *sso, Signer: key, Certificate: certificate,
		SignatureMethod: dsig.RSASHA256SignatureMethod,
		NameIDFormats: []saml.NameIDFormat{saml.PersistentNameIDFormat, saml.EmailAddressNameIDFormat,
			saml.UnspecifiedNameIDFormat, saml.TransientNameIDFormat}}, nil
}

// receive answers a message of the HTTP-Redirect binding. As in Entra, sign-in
// and sign-out share one address.
func (t *Tenant) receive(w http.ResponseWriter, r *http.Request, now time.Time) {
	document, request, ok := redirectMessage(r.URL.RawQuery)
	if !ok {
		t.page(w, "refused", interactiveView{}, "", http.StatusBadRequest)
		return
	}
	if rootElement(document) == "LogoutRequest" {
		t.signOut(w, document)
		return
	}
	app, to, ok := Application{}, destination{}, readAuthnRequest(document, &request)
	if ok {
		app, to, ok = t.resolve(request)
	}
	if ok {
		_, err := t.signer(app)
		ok = err == nil
	}
	if !ok {
		t.page(w, "refused", interactiveView{}, "", http.StatusBadRequest)
		return
	}
	if len(t.flows) >= maxTenantFlows {
		oldest := ""
		for id, flow := range t.flows {
			if oldest == "" || flow.expires.Before(t.flows[oldest].expires) {
				oldest = id
			}
		}
		delete(t.flows, oldest)
	}
	browser, id := randomOpaque(), randomOpaque()
	t.flows[id] = &tenantFlow{request: request, appID: app.AppID, name: app.Name, to: to, browser: sha256.Sum256([]byte(browser)),
		codes: [][sha256.Size]byte{t.code}, expires: earlier(now.Add(tenantFlowLife), t.until)}
	http.SetCookie(w, browserCookie(t.cookie(id), browser, int(tenantFlowLife.Seconds())))
	t.page(w, "login", interactiveView{Name: app.Name}, id, http.StatusOK)
}

// resolve finds the application that a request names and where to answer it.
func (t *Tenant) resolve(request tenantRequest) (Application, destination, bool) {
	app, ok := t.apps.ByIdentifier(request.entityID)
	if !ok {
		return Application{}, destination{}, false
	}
	to, ok := t.destination(app.ReplyURLs, request.acs)
	return app, to, ok
}

func (t *Tenant) page(w http.ResponseWriter, page string, view interactiveView, flow string, status int) {
	view.TenantID, view.SSO = t.public.TenantID, t.public.SignInURL
	writeInteractivePage(w, &view, t.origin, page, flow, status)
}

// One cookie per form lets one browser sign in from several tabs.
func (t *Tenant) cookie(flow string) string {
	digest := sha256.Sum256([]byte(flow))
	return "__Host-tcsim-entra-" + base64.RawURLEncoding.EncodeToString(digest[:12])
}

func (f *tenantFlow) accepts(code string) bool {
	digest, found := sha256.Sum256([]byte(code)), 0
	for _, known := range f.codes {
		found |= subtle.ConstantTimeCompare(digest[:], known[:])
	}
	return found == 1
}

func (t *Tenant) finish(w http.ResponseWriter, r *http.Request, now time.Time) {
	id, code, ok := loginForm(w, r, t.origin)
	if !ok {
		refused(w, http.StatusBadRequest)
		return
	}
	flow := t.flows[id]
	cookies := r.CookiesNamed(t.cookie(id))
	if flow == nil || len(cookies) != 1 {
		t.page(w, "refused", interactiveView{}, "", http.StatusBadRequest)
		return
	}
	if browser := sha256.Sum256([]byte(cookies[0].Value)); subtle.ConstantTimeCompare(browser[:], flow.browser[:]) != 1 {
		t.page(w, "refused", interactiveView{}, "", http.StatusBadRequest)
		return
	}
	if !flow.accepts(code) {
		if flow.attempts++; flow.attempts < maxCodeAttempts {
			t.page(w, "login", interactiveView{Name: flow.name, Retry: true}, id, http.StatusBadRequest)
			return
		}
		delete(t.flows, id)
		t.page(w, "refused", interactiveView{}, "", http.StatusBadRequest)
		return
	}
	// The form and the code are used up before anything is decided or signed.
	delete(t.flows, id)
	http.SetCookie(w, browserCookie(t.cookie(id), "", -1))
	if t.rotate() != nil {
		refused(w, http.StatusInternalServerError)
		return
	}
	// The settings can change while a form is open. Decide with the current ones.
	app, to, ok := t.resolve(flow.request)
	var mapping entraclaims.Mapping
	if ok = ok && app.AppID == flow.appID && to == flow.to; ok {
		mapping, ok = app.Access.AssertionMapping(t.public.TenantID, t.public.ObjectID)
	}
	if !ok {
		t.page(w, "denied", interactiveView{Name: flow.name}, "", http.StatusForbidden)
		return
	}
	form, err := t.respond(app, flow, mapping, now)
	if err != nil {
		t.page(w, "denied", interactiveView{Name: flow.name}, "", http.StatusForbidden)
		return
	}
	address, _ := url.Parse(to.address)
	returnToApplication(w, form, flow.request.hasRelay, "https://"+address.Host)
}

func (t *Tenant) respond(app Application, flow *tenantFlow, mapping entraclaims.Mapping, now time.Time) (saml.IdpAuthnRequestForm, error) {
	idp, err := t.signer(app)
	if err != nil {
		return saml.IdpAuthnRequestForm{}, err
	}
	until := earlier(now.Add(assertionLife), earlier(t.until, idp.Certificate.NotAfter))
	response := &saml.IdpAuthnRequest{IDP: idp, Now: now, RelayState: flow.request.relay,
		Request:         saml.AuthnRequest{ID: flow.request.id},
		SPSSODescriptor: &saml.SPSSODescriptor{},
		ACSEndpoint:     &saml.IndexedEndpoint{Binding: saml.HTTPPostBinding, Location: flow.to.recipient},
		// Entra's default name claim is the user principal name.
		Assertion: newAssertion(assertionContent{
			issuer: t.public.Issuer, audience: flow.request.entityID, recipient: flow.to.recipient, request: flow.request.id,
			now: now, until: until, subject: t.nameID(flow.request.nameFormat, mapping),
			tenant: t.public.TenantID, object: t.public.ObjectID, email: t.public.Email(), name: t.public.Email(),
		})}
	form, err := response.PostBinding()
	form.URL = flow.to.address
	return form, err
}

// nameID answers the NameIDPolicy of the request. The default persistent
// identifier of the synthetic user is its object ID.
func (t *Tenant) nameID(format string, mapping entraclaims.Mapping) saml.NameID {
	switch format {
	case string(saml.TransientNameIDFormat):
		return saml.NameID{Format: format, Value: "_" + randomOpaque()}
	case string(saml.EmailAddressNameIDFormat):
		if !mapping.ObjectIDAsSubject {
			return saml.NameID{Format: format, Value: t.public.Email()}
		}
		return saml.NameID{Format: format, Value: t.public.ObjectID}
	default:
		return saml.NameID{Format: string(saml.PersistentNameIDFormat), Value: t.public.ObjectID}
	}
}

// signOut ends at a local page. There is no session to end here, and an
// application without a registered logout URL gets no LogoutResponse.
func (t *Tenant) signOut(w http.ResponseWriter, document []byte) {
	var request saml.LogoutRequest
	known := xml.Unmarshal(document, &request) == nil && request.Version == "2.0" && requestID.MatchString(request.ID) && request.Issuer != nil
	var app Application
	if known {
		app, known = t.apps.ByIdentifier(request.Issuer.Value)
	}
	if !known {
		t.page(w, "refused", interactiveView{}, "", http.StatusBadRequest)
		return
	}
	t.page(w, "signed-out", interactiveView{Name: app.Name}, "", http.StatusOK)
}

// redirectMessage decodes the HTTP-Redirect binding. Like Entra without
// required verification certificates, it does not check a signature, and
// nothing after this point treats the request as signed.
// https://learn.microsoft.com/entra/identity/enterprise-apps/howto-enforce-signed-saml-authentication
func redirectMessage(raw string) (document []byte, request tenantRequest, ok bool) {
	q, err := url.ParseQuery(raw)
	if err != nil || len(q["SAMLRequest"]) != 1 || len(q["RelayState"]) > 1 {
		return nil, request, false
	}
	request.relay, request.hasRelay = q.Get("RelayState"), q.Has("RelayState")
	// An HTML form cannot carry these characters unchanged.
	if !utf8.ValidString(request.relay) || strings.ContainsFunc(request.relay, unicode.IsControl) {
		return nil, request, false
	}
	packed, err := base64.StdEncoding.DecodeString(q.Get("SAMLRequest"))
	if err != nil {
		return nil, request, false
	}
	document, err = io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(packed)), maxTenantMessage+1))
	return document, request, err == nil && len(document) <= maxTenantMessage
}

func rootElement(document []byte) string {
	decoder := xml.NewDecoder(bytes.NewReader(document))
	for {
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		if start, ok := token.(xml.StartElement); ok {
			return start.Name.Local
		}
	}
}

// readAuthnRequest follows the request rules of Entra's SAML protocol.
// Members that the protocol says are ignored are not looked at.
// https://learn.microsoft.com/entra/identity-platform/single-sign-on-saml-protocol
func readAuthnRequest(document []byte, request *tenantRequest) bool {
	var a saml.AuthnRequest
	if xml.Unmarshal(document, &a) != nil || a.Version != "2.0" || !requestID.MatchString(a.ID) || a.IssueInstant.IsZero() || a.Issuer == nil ||
		// The protocol refuses a Subject. The other three need a session, a
		// choice of authentication method or a proxy, which do not exist here.
		a.Subject != nil || a.IsPassive != nil && *a.IsPassive || a.RequestedAuthnContext != nil || a.Scoping != nil {
		return false
	}
	request.id, request.entityID, request.acs = a.ID, a.Issuer.Value, a.AssertionConsumerServiceURL
	if a.NameIDPolicy != nil && a.NameIDPolicy.Format != nil {
		request.nameFormat = *a.NameIDPolicy.Format
	}
	switch saml.NameIDFormat(request.nameFormat) {
	case "", saml.PersistentNameIDFormat, saml.UnspecifiedNameIDFormat, saml.EmailAddressNameIDFormat, saml.TransientNameIDFormat:
		return true
	}
	return false
}
