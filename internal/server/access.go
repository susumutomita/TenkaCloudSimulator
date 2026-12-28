package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
	"github.com/susumutomita/TenkaCloudSimulator/internal/vmwarecloud"
)

type accessSession struct {
	principal string
	expires   time.Time
}

type browserSession struct {
	accessSession
	parent [32]byte
}

// Access binds opaque local credentials to exercise identities. A separate
// Access instance and database must be assigned to each team by the host.
type Access struct {
	next             http.Handler
	sdk              *sdkAuthority
	routes           *aws.ServiceRoutes
	operator         [32]byte
	cookie           string
	remote           bool
	mu               sync.Mutex
	sessions         map[[32]byte]accessSession
	browsers         map[[32]byte]browserSession
	handoffs         map[[32]byte]consoleHandoff
	terminalHandoffs map[[32]byte]terminalHandoff
	terminalBrowsers map[[32]byte]terminalHandoff
	boundBrowsers    map[[32]byte]consoleHandoff
	vmwareTokens     map[[32]byte]vmwareSession
	vmwareIssued     int
	VMwareCloud      bool // The provider has an owner, so its token service exists.
	now              func() time.Time
}

func NewAccess(next http.Handler, operatorToken string, allowRemote bool) (*Access, error) {
	return NewAccessWithRoutes(next, operatorToken, allowRemote, nil)
}

func NewAccessWithRoutes(next http.Handler, operatorToken string, allowRemote bool, routes *aws.ServiceRoutes) (*Access, error) {
	if routes != nil && allowRemote {
		return nil, fmt.Errorf("AWS service routing requires local access")
	}
	if !regexp.MustCompile(`^[A-Za-z0-9_-]{32,256}$`).MatchString(operatorToken) {
		return nil, fmt.Errorf("operator token must contain 32–256 URL-safe characters")
	}
	sum := sha256.Sum256([]byte(operatorToken))
	return &Access{next: next, routes: routes, sdk: newSDKAuthority(operatorToken), operator: sum, cookie: "tcsim_" + hex.EncodeToString(sum[:6]), remote: allowRemote, sessions: map[[32]byte]accessSession{}, browsers: map[[32]byte]browserSession{}, handoffs: map[[32]byte]consoleHandoff{}, terminalHandoffs: map[[32]byte]terminalHandoff{}, terminalBrowsers: map[[32]byte]terminalHandoff{}, boundBrowsers: map[[32]byte]consoleHandoff{}, vmwareTokens: map[[32]byte]vmwareSession{}, now: time.Now}, nil
}
func (a *Access) credential(token string) (accessSession, bool) {
	sum := sha256.Sum256([]byte(token))
	if subtle.ConstantTimeCompare(sum[:], a.operator[:]) == 1 {
		return accessSession{principal: "simulator-admin"}, true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[sum]
	if !ok || !a.now().Before(session.expires) {
		delete(a.sessions, sum)
		return accessSession{}, false
	}
	return session, true
}
func (a *Access) identity(token string) (string, bool) {
	session, ok := a.credential(token)
	return session.principal, ok
}
func (a *Access) browserIdentity(token string) (string, bool) {
	sum := sha256.Sum256([]byte(token))
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.browsers[sum]
	if !ok {
		return "", false
	}
	now := a.now()
	valid := now.Before(session.expires)
	if session.parent != a.operator {
		parent, exists := a.sessions[session.parent]
		valid = valid && exists && now.Before(parent.expires) && parent.principal == session.principal
	}
	if !valid {
		delete(a.browsers, sum)
		return "", false
	}
	return session.principal, true
}

// withLiveIdentity lets a connection that outlives r check again that the
// token still names the identity it was opened with.
func withLiveIdentity(r *http.Request, identify func(string) (string, bool), token, principal string) *http.Request {
	return r.WithContext(liveIdentity(r.Context(), identify, token, principal))
}

func liveIdentity(ctx context.Context, identify func(string) (string, bool), token, principal string) context.Context {
	return provider.WithLiveCredential(ctx, func(ctx context.Context) (context.Context, error) {
		if current, ok := identify(token); !ok || current != principal {
			return nil, errors.New("the access token expired or was revoked")
		}
		return ctx, nil
	})
}
func (a *Access) browserCookie(r *http.Request, token string, expires time.Time) *http.Cookie {
	return &http.Cookie{Name: a.cookie, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, Expires: expires}
}

// revokeBrowser signs the browser of r out and ends its open terminals. It
// requires a.mu to be held.
func (a *Access) revokeBrowser(r *http.Request) {
	if cookie, err := r.Cookie(a.cookie); err == nil {
		key := sha256.Sum256([]byte(cookie.Value))
		delete(a.browsers, key)
		if session, ok := a.boundBrowsers[key]; ok {
			session.cancel()
		}
		delete(a.boundBrowsers, key)
	}
}

// isArtifactDocumentURL reports a read of one document URL of AWS Artifact.
// That URL is its own credential, as a presigned URL is: the handler serves
// only what a seal of this process opens. ServeMux routes by the escaped path,
// so a path that is escaped in any way of its own is not a document URL: it
// could reach another handler than the decoded path names.
func isArtifactDocumentURL(r *http.Request) bool {
	seal, ok := strings.CutPrefix(r.URL.Path, catalog.ArtifactDocumentPath)
	return ok && !strings.Contains(seal, "/") && r.URL.RawPath == "" && (r.Method == http.MethodGet || r.Method == http.MethodHead)
}

// withPrincipal binds the verified identity to the request. It reports false if a
// participant's request selects another identity.
func withPrincipal(r *http.Request, principal string) (*http.Request, bool) {
	r.Header.Set("X-Simulator-Access-Role", "operator")
	if principal != "simulator-admin" {
		r.Header.Set("X-Simulator-Access-Role", "participant")
		if selected := r.Header.Get("X-Simulator-Principal"); selected != "" && selected != principal && r.URL.Path != "/_simulator/v1/capabilities" {
			return r, false
		}
		r.Header.Set("X-Simulator-Principal", principal)
	}
	// Preserve the authenticated credential identity independently of an operator's
	// exercise selection. New providers consume this trusted context, not headers.
	exerciseIdentity := r.Header.Get("X-Simulator-Principal")
	if exerciseIdentity == "" {
		exerciseIdentity = principal
	}
	credentialRole := provider.CredentialOperator
	if principal != "simulator-admin" {
		credentialRole = provider.CredentialParticipant
	}
	return r.WithContext(provider.WithActor(r.Context(), provider.Actor{
		CredentialIdentity: principal, ExerciseIdentity: exerciseIdentity, CredentialRole: credentialRole,
	})), true
}

func (a *Access) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// net/http sends 100 Continue once a handler reads the body, so never for an
	// empty one. boto3 then takes the final status for the interim answer, and
	// waits in vain for the answer to the next upload on that connection.
	if r.ContentLength == 0 && r.ProtoAtLeast(1, 1) && strings.EqualFold(r.Header.Get("Expect"), "100-continue") {
		w.WriteHeader(http.StatusContinue)
	}
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/_simulator/login" || r.URL.Path == "/_simulator/v1/capabilities" {
		w.Header().Set("X-Simulator-Authentication", "required")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; form-action 'self'")
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !a.remote && !ip.IsLoopback()) {
		http.Error(w, "Unrecognized simulator host", 403)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, e := url.Parse(origin)
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		if e != nil || u.Host != r.Host || u.Scheme != scheme || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			http.Error(w, "Cross-origin request rejected", 403)
			return
		}
	}
	// The rules here read the decoded path and the router the written one. One
	// that only decodes into the simulator's own prefix would be judged as a
	// page and answered by a cloud service.
	const own = "/_simulator/"
	if strings.HasPrefix(r.URL.Path, own) && !strings.HasPrefix(r.URL.EscapedPath(), own) {
		http.Error(w, "Encoded simulator path rejected", 400)
		return
	}
	loginNavigation := r.Method == "GET" && r.URL.Path == "/_simulator/login" && r.URL.RawQuery == "" && r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
	terminalNavigation := r.Method == "GET" && r.URL.Path == "/_simulator/terminal" && r.URL.RawQuery == "" && r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" && !loginNavigation && !terminalNavigation {
		http.Error(w, "Cross-site request rejected", 403)
		return
	}
	if r.URL.Path == "/_simulator/terminal" {
		serveTerminalRedemption(w, r)
		return
	}
	if r.URL.Path == "/_simulator/terminal-redeem" {
		a.redeemTerminalHandoff(w, r)
		return
	}
	if a.terminalBrowserRequest(w, r) {
		return
	}
	// Public product information is an exact asset allowlist. Host/origin checks
	// above still apply; API paths and console authentication remain protected.
	if isLandingPath(r.URL.Path) {
		a.next.ServeHTTP(w, r)
		return
	}
	if isArtifactDocumentURL(r) {
		a.next.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/_simulator/logout" {
		if r.Method != "POST" {
			w.Header().Set("Allow", "POST")
			w.WriteHeader(405)
			return
		}
		a.mu.Lock()
		a.revokeBrowser(r)
		if terminalCookie, e := r.Cookie(a.cookie + "_terminal"); e == nil {
			key := sha256.Sum256([]byte(terminalCookie.Value))
			if session, ok := a.terminalBrowsers[key]; ok && session.cancel != nil {
				session.cancel()
			}
			delete(a.terminalBrowsers, key)
		}
		a.mu.Unlock()
		cookie := a.browserCookie(r, "", time.Unix(1, 0))
		cookie.MaxAge = -1
		http.SetCookie(w, cookie)
		http.SetCookie(w, &http.Cookie{Name: a.cookie + "_terminal", Value: "", Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil, Expires: time.Unix(1, 0), MaxAge: -1})
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.URL.Path == "/_simulator/login" {
		if r.Method == "GET" {
			clone := r.Clone(r.Context())
			u := *r.URL
			clone.URL = &u
			clone.URL.Path = "/_simulator/console/"
			// This exception serves only public login HTML, never an authenticated API.
			if loginNavigation {
				clone.Header.Del("Sec-Fetch-Site")
			}
			a.next.ServeHTTP(w, clone)
			return
		}
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if r.ParseForm() != nil {
			http.Error(w, "Invalid sign-in request", 400)
			return
		}
		if r.PostForm.Has("handoff") {
			a.redeemConsoleHandoff(w, r)
			return
		}
		token := r.PostForm.Get("token")
		parent, ok := a.credential(token)
		if !ok {
			http.Error(w, "Invalid or expired access token", 401)
			return
		}
		random := make([]byte, 32)
		_, _ = rand.Read(random)
		browserToken := hex.EncodeToString(random)
		now := a.now()
		expires := now.Add(15 * time.Minute)
		if !parent.expires.IsZero() && parent.expires.Before(expires) {
			expires = parent.expires
		}
		a.mu.Lock()
		parentHash := sha256.Sum256([]byte(token))
		if parentHash != a.operator {
			current, exists := a.sessions[parentHash]
			if !exists || !now.Before(current.expires) || current.principal != parent.principal {
				a.mu.Unlock()
				http.Error(w, "Invalid or expired access token", 401)
				return
			}
		}
		a.pruneConsoleSessions(now)
		// Replacing this browser's session must not consume another quota slot.
		oldToken := ""
		if old, err := r.Cookie(a.cookie); err == nil {
			oldToken = old.Value
		}
		_, replacing := a.browsers[sha256.Sum256([]byte(oldToken))]
		_, replacingBound := a.boundBrowsers[sha256.Sum256([]byte(oldToken))]
		if len(a.browsers)+len(a.boundBrowsers) >= 1000 && !replacing && !replacingBound {
			a.mu.Unlock()
			http.Error(w, "Browser-session limit reached", 429)
			return
		}
		a.revokeBrowser(r)
		if terminalCookie, e := r.Cookie(a.cookie + "_terminal"); e == nil {
			key := sha256.Sum256([]byte(terminalCookie.Value))
			if session, ok := a.terminalBrowsers[key]; ok && session.cancel != nil {
				session.cancel()
			}
			delete(a.terminalBrowsers, key)
		}
		a.browsers[sha256.Sum256([]byte(browserToken))] = browserSession{accessSession{parent.principal, expires}, parentHash}
		a.mu.Unlock()
		http.SetCookie(w, a.browserCookie(r, browserToken, expires))
		http.Redirect(w, r, "/_simulator/console/", 303)
		return
	}
	// Bootstrap assets contain no exercise values or credentials.
	if r.Method == "GET" && (strings.HasSuffix(r.URL.Path, ".js") || strings.HasSuffix(r.URL.Path, ".css")) && strings.HasPrefix(r.URL.Path, "/_simulator/console/") {
		a.next.ServeHTTP(w, r)
		return
	}
	if a.VMwareCloud && r.URL.Path == vmwareCloudPath+vmwarecloud.TokenPath {
		a.exchangeVMwareToken(w, r)
		return
	}
	token := r.Header.Get("X-Simulator-Token")
	var principal string
	var ok bool
	if request, identity, attempted := a.sdkAuthentication(w, r); attempted {
		if identity == "" {
			return
		}
		if a.routes.Forward(w, request) {
			return
		}
		r, principal, ok = request, identity, true
	} else if native := vmwareToken(r); native != "" {
		principal, ok = a.vmwareIdentity(native)
	} else if token != "" {
		principal, ok = a.identity(token)
		r = withLiveIdentity(r, a.identity, token, principal)
	} else {
		if cookie, e := r.Cookie(a.cookie); e == nil {
			var bound bool
			r, principal, ok, bound = a.consoleBrowserRequest(r, cookie.Value)
			if bound && !ok && principal != "" {
				http.Error(w, "Request outside console session scope", 403)
				return
			}
			if !bound {
				principal, ok = a.browserIdentity(cookie.Value)
				r = withLiveIdentity(r, a.browserIdentity, cookie.Value, principal)
			}
		}
	}
	if !ok {
		if r.Method == "GET" && (strings.HasPrefix(r.URL.Path, "/_simulator/console/") || strings.HasPrefix(r.URL.Path, "/_simulator/docs/")) {
			http.Redirect(w, r, "/_simulator/login", 303)
			return
		}
		if path, found := strings.CutPrefix(r.URL.Path, vmwareCloudPath+"/"); found {
			vmwarecloud.Unauthenticated(w, "/"+path)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(401)
		// Google clients parse a native error object before exposing the HTTP
		// status. Keep authentication identical while preserving their wire
		// contract; the legacy control/AWS response remains unchanged.
		if strings.HasPrefix(r.URL.Path, provider.Prefix+"gcp/") {
			_, _ = fmt.Fprint(w, `{"error":{"code":401,"message":"A valid simulator access token is required","status":"UNAUTHENTICATED"}}`)
		} else if strings.HasPrefix(r.URL.Path, provider.Prefix+"azure-arm/") {
			// Azure management clients parse the ARM error envelope.
			_, _ = fmt.Fprint(w, `{"error":{"code":"AuthenticationFailed","message":"A valid simulator access token is required"}}`)
		} else {
			_, _ = fmt.Fprint(w, `{"error":"A valid simulator access token is required"}`)
		}
		return
	}
	if r, ok = withPrincipal(r, principal); !ok {
		http.Error(w, "Cannot select another identity with this access token", 403)
		return
	}
	if r.URL.Path == "/_simulator/v1/access" {
		if principal != "simulator-admin" {
			http.Error(w, "Only the host may issue participant access", 403)
			return
		}
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		var input struct{ Principal string }
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		d.DisallowUnknownFields()
		if d.Decode(&input) != nil || d.Decode(new(any)) != io.EOF || !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(input.Principal) || input.Principal == "simulator-admin" {
			http.Error(w, "Choose a non-reserved exercise identity", 400)
			return
		}
		random := make([]byte, 32)
		_, _ = rand.Read(random)
		newToken := hex.EncodeToString(random)
		a.mu.Lock()
		for key, session := range a.sessions {
			if !a.now().Before(session.expires) {
				delete(a.sessions, key)
			}
		}
		if len(a.sessions) >= 1000 {
			a.mu.Unlock()
			http.Error(w, "Access-session limit reached", 429)
			return
		}
		expires := a.now().Add(15 * time.Minute)
		a.sessions[sha256.Sum256([]byte(newToken))] = accessSession{input.Principal, expires}
		a.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"AccessToken": newToken, "Principal": input.Principal, "ExpiresAt": expires.Format(time.RFC3339)})
		return
	}
	if strings.HasPrefix(r.URL.Path, aws.EmulatorResourcesPath) {
		// The AWS Emulator answers as its own operator. No exercise identity,
		// chosen or issued, may see that.
		if actor, _ := provider.ActorFromContext(r.Context()); !hostsTheSimulator(actor) {
			http.Error(w, "Only the host may list resources of the AWS Emulator", 403)
			return
		}
		a.routes.ServeEmulatorResources(w, r)
		return
	}
	if r.URL.Path == "/_simulator/v1/terminal-handoffs" {
		a.issueTerminalHandoff(w, r)
		return
	}
	if r.URL.Path == "/_simulator/v1/console-handoffs" {
		a.issueConsoleHandoff(w, r)
		return
	}
	a.next.ServeHTTP(w, a.sdk.WithCloud9SessionLookup(r))
}
