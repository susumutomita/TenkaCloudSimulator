package entraidp

import (
	"bytes"
	"compress/flate"
	"crypto"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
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

// Application is one enterprise application. All members come from the same
// state of the directory, so that one decision never mixes two configurations.
type Application struct {
	AppID, Name string
	ReplyURLs   []string
	Assigned    bool                // The user may sign in, with the claims of Mapping.
	Mapping     entraclaims.Mapping // The attached policy, also without an assignment.
	// Both are nil without a valid selected certificate. The signer can refuse
	// when the directory changed after the lookup.
	Signer      crypto.Signer
	Certificate []byte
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

	// mu is never held while a client sends or receives.
	mu     sync.Mutex
	closed bool
	codes  [][sha256.Size]byte // the current login code and the earlier ones that an open form accepts
	first  int                 // the number of codes[0], counted from the start of the run
	used   bool                // the current code is used up, but the next one did not reach its file
	opened int                 // the number of forms so far
	flows  map[string]*tenantFlow
}

// tenantFlow is one open sign-in form.
type tenantFlow struct {
	request  tenantRequest
	appID    string
	name     string
	to       destination
	browser  [sha256.Size]byte
	order    int // its place among all forms
	from     int // the number of the code that was current when it opened
	attempts int
	expires  time.Time
}

type tenantRequest struct {
	id, entityID, acs     string
	nameFormat, qualifier string // of the NameIDPolicy
	relay                 string
	hasRelay              bool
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
	t.closed, t.codes = true, nil
	clear(t.flows)
}

// Handles reports whether a path belongs to this issuer and not to Graph.
func (t *Tenant) Handles(path string) bool {
	return t.origin+path == t.public.SignInURL || t.metadataPath(path)
}

func (t *Tenant) metadataPath(path string) bool {
	return strings.EqualFold(t.origin+path, t.public.MetadataURL)
}

// rotate replaces the login code. A form that is open keeps accepting the codes
// that were current since it was opened, so that parallel sign-ins do not
// disturb each other.
func (t *Tenant) rotate() error {
	code := randomOpaque()
	if t.used = t.publish(code) != nil; t.used {
		return errors.New("could not publish a login code")
	}
	t.codes = append(t.codes, sha256.Sum256([]byte(code)))
	return nil
}

func (t *Tenant) current() int { return t.first + len(t.codes) - 1 }

// enter takes the mutex, which the caller releases, and then reads the clock:
// the wait for the mutex counts too. It drops the forms that expired and the
// codes that no form accepts any more. It reports false after the end of the run.
func (t *Tenant) enter() (time.Time, bool) {
	t.mu.Lock()
	now := time.Now().UTC()
	if t.closed || !now.Before(t.until) {
		return now, false
	}
	oldest := t.current()
	for id, flow := range t.flows {
		if !now.Before(flow.expires) {
			delete(t.flows, id)
		} else {
			oldest = min(oldest, flow.from)
		}
	}
	t.codes, t.first = t.codes[oldest-t.first:], oldest
	return now, true
}

func (t *Tenant) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w.Header(), "'none'")
	if !admittedAt(t.origin, r) {
		refused(w, http.StatusForbidden)
		return
	}
	_, running := t.enter()
	t.mu.Unlock()
	empty := r.ContentLength == 0 && len(r.TransferEncoding) == 0 && len(r.URL.RawQuery) <= queryLimit
	switch {
	case !running:
		refused(w, http.StatusGone)
	case t.metadataPath(r.URL.Path) && r.Method == http.MethodGet && empty:
		t.metadata(w, r)
	case t.origin+r.URL.Path != t.public.SignInURL:
		refused(w, http.StatusNotFound)
	case r.Method == http.MethodGet && empty:
		t.receive(w, r)
	case r.Method == http.MethodPost:
		t.finish(w, r)
	default:
		refused(w, http.StatusBadRequest)
	}
}

// metadata describes the issuer to one application, with the certificate that
// the application prefers.
func (t *Tenant) metadata(w http.ResponseWriter, r *http.Request) {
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
	if app.Signer == nil {
		return nil, errors.New("no active signing certificate")
	}
	certificate, err := x509.ParseCertificate(app.Certificate)
	if err != nil {
		return nil, err
	}
	issuer, _ := url.Parse(t.public.Issuer)
	sso, _ := url.Parse(t.public.SignInURL)
	return &saml.IdentityProvider{MetadataURL: *issuer, SSOURL: *sso, Signer: app.Signer, Certificate: certificate,
		SignatureMethod: dsig.RSASHA256SignatureMethod,
		NameIDFormats: []saml.NameIDFormat{saml.PersistentNameIDFormat, saml.EmailAddressNameIDFormat,
			saml.UnspecifiedNameIDFormat, saml.TransientNameIDFormat}}, nil
}

// receive answers a message of the HTTP-Redirect binding. As in Entra, sign-in
// and sign-out share one address.
func (t *Tenant) receive(w http.ResponseWriter, r *http.Request) {
	document, request, ok := redirectMessage(r.URL.RawQuery)
	var root message
	if ok {
		root, ok = readMessage(document)
	}
	if ok && root.kind == "LogoutRequest" {
		t.signOut(w, document)
		return
	}
	var app Application
	var to destination
	if ok = ok && readAuthnRequest(document, root, &request); ok {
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
	browser, id := randomOpaque(), randomOpaque()
	if status := t.keep(id, &tenantFlow{request: request, appID: app.AppID, name: app.Name, to: to, browser: sha256.Sum256([]byte(browser))}); status != http.StatusOK {
		refused(w, status)
		return
	}
	http.SetCookie(w, browserCookie(t.cookie(id), browser, int(tenantFlowLife.Seconds())))
	t.page(w, "login", interactiveView{Name: app.Name}, id, http.StatusOK)
}

// keep opens a form. The oldest one makes room for it when there are too many.
// No form opens on a used code.
func (t *Tenant) keep(id string, flow *tenantFlow) int {
	defer t.mu.Unlock()
	now, running := t.enter()
	if !running {
		return http.StatusGone
	}
	if t.used && t.rotate() != nil {
		return http.StatusInternalServerError
	}
	if len(t.flows) >= maxTenantFlows {
		oldest := ""
		for other, open := range t.flows {
			if oldest == "" || open.order < t.flows[oldest].order {
				oldest = other
			}
		}
		delete(t.flows, oldest)
	}
	t.opened++
	flow.order, flow.from, flow.expires = t.opened, t.current(), now.Add(tenantFlowLife)
	t.flows[id] = flow
	return http.StatusOK
}

// resolve finds the application that a request names and where to answer it.
func (t *Tenant) resolve(request tenantRequest) (Application, destination, bool) {
	app, ok := t.apps.ByIdentifier(request.entityID)
	if !ok {
		return Application{}, destination{}, false
	}
	to, ok := t.destination(app.ReplyURLs, request.acs)
	// Entra does not document the value of an email address format for a policy
	// that selects the object ID. Refuse this instead of a guess.
	ok = ok && !(app.Mapping.ObjectIDAsSubject && request.nameFormat == string(saml.EmailAddressNameIDFormat))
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

// accepts compares with every code that was current while the form was open.
func (t *Tenant) accepts(flow *tenantFlow, code string) bool {
	digest, found := sha256.Sum256([]byte(code)), 0
	for _, known := range t.codes[flow.from-t.first:] {
		found |= subtle.ConstantTimeCompare(digest[:], known[:])
	}
	return found == 1
}

// redeem uses up a form and a login code, and tells when. With any status but
// 200 there is no sign-in. A form that comes back with 400 can be tried again.
func (t *Tenant) redeem(id, code string, cookies []*http.Cookie) (*tenantFlow, time.Time, int) {
	defer t.mu.Unlock()
	now, running := t.enter()
	if !running {
		return nil, now, http.StatusGone
	}
	flow := t.flows[id]
	if flow == nil || len(cookies) != 1 {
		return nil, now, http.StatusBadRequest
	}
	if browser := sha256.Sum256([]byte(cookies[0].Value)); subtle.ConstantTimeCompare(browser[:], flow.browser[:]) != 1 {
		return nil, now, http.StatusBadRequest
	}
	if !t.accepts(flow, code) {
		if flow.attempts++; flow.attempts < maxCodeAttempts {
			return flow, now, http.StatusBadRequest
		}
		delete(t.flows, id)
		return nil, now, http.StatusBadRequest
	}
	// The form and the code are used up before anything is decided or signed.
	delete(t.flows, id)
	if t.rotate() != nil {
		return nil, now, http.StatusInternalServerError
	}
	return flow, now, http.StatusOK
}

func (t *Tenant) finish(w http.ResponseWriter, r *http.Request) {
	id, code, ok := loginForm(w, r, t.origin)
	if !ok {
		refused(w, http.StatusBadRequest)
		return
	}
	flow, now, status := t.redeem(id, code, r.CookiesNamed(t.cookie(id)))
	switch {
	case status == http.StatusOK:
	case status != http.StatusBadRequest:
		refused(w, status)
		return
	case flow == nil:
		t.page(w, "refused", interactiveView{}, "", status)
		return
	default:
		t.page(w, "login", interactiveView{Name: flow.name, Retry: true}, id, status)
		return
	}
	http.SetCookie(w, browserCookie(t.cookie(id), "", -1))
	// The settings can change while a form is open. Decide with the current
	// ones, all from one lookup.
	app, to, ok := t.resolve(flow.request)
	if ok && app.AppID == flow.appID && to == flow.to && app.Assigned {
		if form, err := t.respond(app, flow, now); err == nil {
			address, _ := url.Parse(to.address)
			returnToApplication(w, form, flow.request.hasRelay, "https://"+address.Host)
			return
		}
	}
	t.page(w, "denied", interactiveView{Name: flow.name}, "", http.StatusForbidden)
}

func (t *Tenant) respond(app Application, flow *tenantFlow, now time.Time) (saml.IdpAuthnRequestForm, error) {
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
			now: now, until: until, subject: t.nameID(flow.request, app),
			tenant: t.public.TenantID, object: t.public.ObjectID, email: t.public.Email(), name: t.public.Email(),
		})}
	form, err := response.PostBinding()
	form.URL = flow.to.address
	return form, err
}

// nameID answers the NameIDPolicy of the request. Without a policy that selects
// the object ID, a persistent identifier belongs to one application: it is the
// same for every sign-in there and different for another application.
// https://learn.microsoft.com/entra/identity-platform/single-sign-on-saml-protocol#nameidpolicy
func (t *Tenant) nameID(request tenantRequest, app Application) saml.NameID {
	id := saml.NameID{Format: string(saml.PersistentNameIDFormat), SPNameQualifier: request.qualifier}
	switch {
	case request.nameFormat == string(saml.TransientNameIDFormat):
		id.Format, id.Value = request.nameFormat, "_"+randomOpaque()
	case request.nameFormat == string(saml.EmailAddressNameIDFormat):
		id.Format, id.Value = request.nameFormat, t.public.Email()
	case app.Mapping.ObjectIDAsSubject:
		id.Value = t.public.ObjectID
	default:
		digest := sha256.Sum256([]byte(t.public.TenantID + "/" + t.public.ObjectID + "/" + app.AppID))
		id.Value = base64.StdEncoding.EncodeToString(digest[:])
	}
	return id
}

// signOut ends at a local page. There is no session to end here, and an
// application without a registered logout URL gets no LogoutResponse. Entra
// does not consider the value of the NameID.
// https://learn.microsoft.com/entra/identity-platform/single-sign-out-saml-protocol
func (t *Tenant) signOut(w http.ResponseWriter, document []byte) {
	var request saml.LogoutRequest
	known := xml.Unmarshal(document, &request) == nil && request.Issuer != nil && request.NameID != nil && request.NameID.Value != ""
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

// message is the root element of a protocol message.
type message struct {
	kind       string
	attributes map[string]string
}

// An xs:ID has no colon. The time of a request is in UTC. As in Entra, it can
// be old.
var (
	messageID    = regexp.MustCompile(`^[_A-Za-z][A-Za-z0-9_.-]{0,127}$`)
	issueInstant = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z$`)
)

// Attributes that any XML element can have. The issuer does not use them.
var schemaHints = map[xml.Name]bool{
	{Space: "http://www.w3.org/2001/XMLSchema-instance", Local: "schemaLocation"}: true,
	{Space: "http://www.w3.org/2001/XMLSchema-instance", Local: "type"}:           true,
}

// readMessage lists what a protocol message can look like. encoding/xml alone
// stops after the first element, takes the last one of two members and ignores
// the namespace of an attribute: it reads even xmlns:ID as an ID.
func readMessage(document []byte) (message, bool) {
	root := message{attributes: map[string]string{}}
	decoder := xml.NewDecoder(bytes.NewReader(document))
	children := map[string]bool{}
	for depth := 0; ; {
		token, err := decoder.Token()
		if err == io.EOF {
			return root, root.attributes["Version"] == "2.0" && messageID.MatchString(root.attributes["ID"]) &&
				issueInstant.MatchString(root.attributes["IssueInstant"])
		}
		if err != nil {
			return root, false
		}
		switch token := token.(type) {
		case xml.Directive:
			return root, false
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(token)) > 0 {
				return root, false
			}
		case xml.EndElement:
			depth--
		case xml.StartElement:
			depth++
			if depth > 2 {
				continue // The issuer reads nothing below the members of the root.
			}
			name, values := token.Name.Local, map[string]string{}
			for _, a := range token.Attr {
				_, repeated := values[a.Name.Local]
				if repeated || a.Name.Space != "" && a.Name.Space != "xmlns" && !schemaHints[a.Name] {
					return root, false
				}
				values[a.Name.Local] = a.Value
			}
			switch {
			case depth == 1 && root.kind == "":
				root.kind, root.attributes = name, values
			case depth == 1 || children[name] && name != "SessionIndex":
				return root, false
			default:
				children[name] = true
			}
		}
	}
}

// readAuthnRequest follows the request rules of Entra's SAML protocol.
// Members that the protocol says are ignored are not looked at.
// https://learn.microsoft.com/entra/identity-platform/single-sign-on-saml-protocol
func readAuthnRequest(document []byte, root message, request *tenantRequest) bool {
	var a saml.AuthnRequest
	if xml.Unmarshal(document, &a) != nil || a.Issuer == nil ||
		// The protocol refuses a Subject. The other three need a session, a
		// choice of authentication method or a proxy, which do not exist here.
		a.Subject != nil || a.IsPassive != nil && *a.IsPassive || a.RequestedAuthnContext != nil || a.Scoping != nil {
		return false
	}
	request.id, request.entityID, request.acs = a.ID, a.Issuer.Value, a.AssertionConsumerServiceURL
	// An address or a name rule that is present but empty is not an absent one.
	if _, present := root.attributes["AssertionConsumerServiceURL"]; present && request.acs == "" {
		return false
	}
	if policy := a.NameIDPolicy; policy != nil {
		for _, member := range []struct {
			value *string
			into  *string
		}{{policy.Format, &request.nameFormat}, {policy.SPNameQualifier, &request.qualifier}} {
			if member.value != nil {
				*member.into = *member.value
				if *member.value == "" {
					return false
				}
			}
		}
	}
	switch saml.NameIDFormat(request.nameFormat) {
	case "", saml.PersistentNameIDFormat, saml.UnspecifiedNameIDFormat, saml.EmailAddressNameIDFormat, saml.TransientNameIDFormat:
		return true
	}
	return false
}
