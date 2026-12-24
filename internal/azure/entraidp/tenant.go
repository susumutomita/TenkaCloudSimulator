package entraidp

import (
	"crypto"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
)

const (
	tenantFlowLife = 5 * time.Minute
	maxTenantFlows = 64
	federationPath = "/federationmetadata/2007-06/federationmetadata.xml"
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
	// CodeFile is where Publish stores it, for the sign-in form.
	CodeFile string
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
	apps        Applications
	origin      string
	local       []LocalReply
	until       time.Time
	publish     func(string) error
	codeCommand string
	public      TenantPublication
	cookies     string // the start of the name of every form cookie
	member      Member
	secret      []byte // of the member's authenticator app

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
	order    int    // its place among all forms
	from     int    // the number of the code that was current when it opened
	step     string // the field that it waits for, or nothing on the first page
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
	t := &Tenant{apps: config.Applications, origin: config.Origin, local: config.LocalReplies, until: config.Until, publish: config.Publish, codeCommand: codeCommand(config.CodeFile),
		public:  TenantPublication{Directory: dir, Issuer: base + "/", SignInURL: base + "/saml2", MetadataURL: base + federationPath},
		cookies: "__Host-tcsim-saml-" + dir.TenantID + "-", flows: make(map[string]*tenantFlow)}
	t.member, t.secret = newMember(dir.email)
	return t, t.rotate()
}

// Member returns what the user signs in with instead of a login code. The
// caller must keep it where only the owner can read it.
func (t *Tenant) Member() Member { return t.member }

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
	// The library rounds to the nearest millisecond, which could be too late.
	until := earlier(t.until, idp.Certificate.NotAfter).Truncate(time.Millisecond)
	document, err := publishedMetadata(idp, until, t.public.SignInURL)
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
	var message *element
	if ok {
		message, ok = readMessage(document)
	}
	if ok && message.name.Local == "LogoutRequest" {
		t.signOut(w, message)
		return
	}
	var app Application
	var to destination
	if ok = ok && readAuthnRequest(message, &request); ok {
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
	t.forget(w, r)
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
	view.TenantID, view.SSO, view.Account, view.CodeCommand = t.public.TenantID, t.public.SignInURL, t.member.Email, t.codeCommand
	writeInteractivePage(w, &view, t.origin, page, flow, status)
}

// cookie names the cookie of a form. A browser sends the cookies of every
// directory on this computer to all of them, so the name has the tenant.
func (t *Tenant) cookie(flow string) string {
	digest := sha256.Sum256([]byte(flow))
	return t.cookies + base64.RawURLEncoding.EncodeToString(digest[:12])
}

// forget lets the browser drop the cookies of forms that are no longer open.
// They would pile up until the listener refuses the size of a request.
func (t *Tenant) forget(w http.ResponseWriter, r *http.Request) {
	open := map[string]bool{}
	t.mu.Lock()
	for id := range t.flows {
		open[t.cookie(id)] = true
	}
	t.mu.Unlock()
	for _, cookie := range r.Cookies() {
		if strings.HasPrefix(cookie.Name, t.cookies) && !open[cookie.Name] {
			http.SetCookie(w, browserCookie(cookie.Name, "", -1))
		}
	}
}

// accepts compares with every code that was current while the form was open.
func (t *Tenant) accepts(flow *tenantFlow, code string) bool {
	digest, found := sha256.Sum256([]byte(code)), 0
	for _, known := range t.codes[flow.from-t.first:] {
		found |= subtle.ConstantTimeCompare(digest[:], known[:])
	}
	return found == 1
}

// redeem gives a form one answer, and tells when. Status 200 uses up the form,
// and also the login code if that was the answer. A form that comes back with
// 202 waits for its next field, and one with 400 can be tried again. With any
// other status there is no sign-in.
func (t *Tenant) redeem(id, field, value string, cookies []*http.Cookie) (*tenantFlow, time.Time, int) {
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
	next, correct := t.answers(flow, field, value, now)
	if !correct {
		if flow.attempts++; flow.attempts < maxCodeAttempts {
			open := *flow
			return &open, now, http.StatusBadRequest
		}
		delete(t.flows, id)
		return nil, now, http.StatusBadRequest
	}
	if next != "" {
		flow.step = next
		open := *flow
		return &open, now, http.StatusAccepted
	}
	// The form and the code are used up before anything is decided or signed.
	delete(t.flows, id)
	if field == fieldCode && t.rotate() != nil {
		return nil, now, http.StatusInternalServerError
	}
	return flow, now, http.StatusOK
}

func (t *Tenant) finish(w http.ResponseWriter, r *http.Request) {
	id, field, value, ok := loginForm(w, r, t.origin, signInFields...)
	if !ok {
		refused(w, http.StatusBadRequest)
		return
	}
	flow, now, status := t.redeem(id, field, value, r.CookiesNamed(t.cookie(id)))
	t.forget(w, r)
	switch {
	case status == http.StatusOK:
	case status == http.StatusAccepted:
		t.page(w, "login", interactiveView{Name: flow.name, Step: flow.step}, id, http.StatusOK)
		return
	case status != http.StatusBadRequest:
		refused(w, status)
		return
	case flow == nil:
		t.page(w, "refused", interactiveView{}, "", status)
		return
	default:
		t.page(w, "login", interactiveView{Name: flow.name, Step: flow.step, Wrong: field}, id, status)
		return
	}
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
func (t *Tenant) signOut(w http.ResponseWriter, request *element) {
	var app Application
	end, limited := request.attribute("NotOnOrAfter")
	known := request.child("NameID") != nil && (!limited || utcTime(end))
	if known {
		app, known = t.apps.ByIdentifier(request.child("Issuer").text)
	}
	if !known {
		t.page(w, "refused", interactiveView{}, "", http.StatusBadRequest)
		return
	}
	t.page(w, "signed-out", interactiveView{Name: app.Name}, "", http.StatusOK)
}
