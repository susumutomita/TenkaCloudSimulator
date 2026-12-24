package cognitoidp

import (
	"bytes"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/crewjam/saml"
)

const (
	hostedLogoutStart  = "logout"
	hostedLogoutACS    = "saml2/logout"
	hostedSessionLimit = 128
	hostedLogoutLimit  = 128
	hostedSessionTTL   = 5 * time.Minute
	hostedLogoutTTL    = time.Minute
)

type hostedSAMLSession struct {
	Client, Provider, Trust, NameID, Format, NameQualifier, SPNameQualifier, SessionIndex, AppOrigin string
	Until                                                                                            time.Time
}

type hostedPendingLogout struct {
	Session, RequestID, Redirect string
	Until                        time.Time
}

func hostedSessionCookieName(id string) string { return "tcs_cognito_session_" + id }

func hostedSessionKey(r *http.Request, id string) (string, bool) {
	cookies := r.CookiesNamed(hostedSessionCookieName(id))
	if len(cookies) != 1 || !hostedCanonicalNonce(cookies[0].Value) {
		return "", false
	}
	return hostedDigest(cookies[0].Value), true
}

func (b *hostedBrowser) startSession(s *hostedState, cfg federationConfig, v federationProvider, p hostedPending, a *saml.Assertion, scope Scope, id string, now time.Time) (string, time.Time, error) {
	i := cfg.clientIndex(p.Client)
	if v.SignoutURL == "" || i < 0 || len(cfg.Clients[i].LogoutURLs) == 0 {
		return "", time.Time{}, nil
	}
	if len(s.Sessions) >= hostedSessionLimit {
		return "", time.Time{}, errFederationLimit
	}
	callback, err := hostedLocalURL(p.Redirect, true, b.origin.Hostname())
	if err != nil {
		return "", time.Time{}, err
	}
	auth, name := a.AuthnStatements[0], a.Subject.NameID
	if auth.SessionNotOnOrAfter == nil || !now.Before(*auth.SessionNotOnOrAfter) ||
		!printableNonSpace(auth.SessionIndex, 256) || !printableNonSpace(name.Value, 256) {
		return "", time.Time{}, errInvalid
	}
	until := now.Add(hostedSessionTTL)
	if auth.SessionNotOnOrAfter.Before(until) {
		until = *auth.SessionNotOnOrAfter
	}
	key := hostedRandom()
	if s.Sessions == nil {
		s.Sessions = make(map[string]hostedSAMLSession)
	}
	s.Sessions[hostedDigest(key)] = hostedSAMLSession{
		Client: p.Client, Provider: p.Provider, Trust: hostedIdentityNamespace(scope, id, v),
		NameID: name.Value, Format: name.Format, NameQualifier: name.NameQualifier, SPNameQualifier: name.SPNameQualifier,
		SessionIndex: auth.SessionIndex, AppOrigin: hostedOrigin(callback), Until: until,
	}
	return key, until, nil
}

// Only the authority bound to the existing browser session may start logout.
// The redirect can only be a registered sign-out destination on this client.
func (b *hostedBrowser) logoutBinding(cfg federationConfig, s hostedSAMLSession, scope Scope, id, redirect string, now time.Time) (federationProvider, *url.URL, error) {
	i, j := cfg.clientIndex(s.Client), cfg.providerIndex(s.Provider)
	if i < 0 || j < 0 || !now.Before(s.Until) {
		return federationProvider{}, nil, errInvalid
	}
	c, v := cfg.Clients[i], cfg.Providers[j]
	if !v.currentPin(now) || hostedIdentityNamespace(scope, id, v) != s.Trust || !slices.Contains(c.Providers, s.Provider) ||
		!slices.Contains(c.LogoutURLs, redirect) {
		return federationProvider{}, nil, errInvalid
	}
	endpoint, err := hostedLocalURL(v.SignoutURL, false, b.origin.Hostname())
	if err != nil {
		return federationProvider{}, nil, err
	}
	returnTo, err := hostedLocalURL(redirect, true, b.origin.Hostname())
	if err != nil || hostedOrigin(returnTo) != s.AppOrigin {
		return federationProvider{}, nil, errInvalid
	}
	return v, endpoint, nil
}

func (b *hostedBrowser) logout(w http.ResponseWriter, r *http.Request, scope Scope, id string) error {
	if len(r.URL.RawQuery) > 4096 || r.Header.Get("Sec-Fetch-Site") == "cross-site" ||
		(r.Header.Get("Origin") != "" && r.Header.Get("Origin") != hostedOrigin(b.origin)) {
		return errInvalid
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	session, ok := hostedSessionKey(r, id)
	if err != nil || !ok || len(q) != 2 || !hostedStrictFields(q, "client_id logout_uri", 2048) ||
		!validFederationClientID(q.Get("client_id")) || q.Get("logout_uri") == "" {
		return errInvalid
	}
	relay := hostedRandom()
	var target string
	err = b.transition(r.Context(), scope, id, nil, func(cfg federationConfig, _ federationRevision, st *hostedState) (bool, error) {
		current, ok := st.Sessions[session]
		if !ok || current.Client != q.Get("client_id") || len(st.Logouts) >= hostedLogoutLimit {
			return false, errInvalid
		}
		for _, other := range st.Logouts {
			if other.Session == session {
				return false, errInvalid
			}
		}
		now := time.Now().UTC()
		p, endpoint, err := b.logoutBinding(cfg, current, scope, id, q.Get("logout_uri"), now)
		if err != nil {
			return false, err
		}
		sp := b.serviceProvider(id, &p)
		req, err := sp.MakeLogoutRequest(endpoint.String(), current.NameID, saml.WithSessionIndex(current.SessionIndex), func(req *saml.LogoutRequest) {
			req.NameID.Format = current.Format
			req.NameID.NameQualifier = current.NameQualifier
			req.NameID.SPNameQualifier = current.SPNameQualifier
		})
		if err != nil {
			return false, errInvalid
		}
		destination, err := sp.RedirectLogoutRequestURL(req, relay)
		if err != nil || hostedOrigin(destination) != hostedOrigin(endpoint) || destination.Path != endpoint.Path {
			return false, errInvalid
		}
		if st.Logouts == nil {
			st.Logouts = make(map[string]hostedPendingLogout)
		}
		until := now.Add(hostedLogoutTTL)
		if current.Until.Before(until) {
			until = current.Until
		}
		st.Logouts[hostedDigest(relay)] = hostedPendingLogout{Session: session, RequestID: req.ID, Redirect: q.Get("logout_uri"), Until: until}
		target = destination.String()
		return true, nil
	})
	if err != nil {
		return err
	}
	http.Redirect(w, r, target, http.StatusFound)
	return nil
}

func (b *hostedBrowser) logoutACS(w http.ResponseWriter, r *http.Request, scope Scope, id string) error {
	values, err := hostedPost(r, "SAMLResponse RelayState", 24<<10)
	session, ok := hostedSessionKey(r, id)
	if err != nil || !ok || len(values) != 2 || !hostedCanonicalNonce(values.Get("RelayState")) ||
		len(r.Header.Values("Origin")) != 1 {
		return errInvalid
	}
	lookup := hostedDigest(values.Get("RelayState"))
	var pending hostedPendingLogout
	var provider federationProvider
	var revision federationRevision
	err = b.transition(r.Context(), scope, id, nil, func(cfg federationConfig, rev federationRevision, st *hostedState) (bool, error) {
		p, waiting := st.Logouts[lookup]
		current, exists := st.Sessions[session]
		if !waiting || !exists || p.Session != session {
			return false, errInvalid
		}
		v, endpoint, err := b.logoutBinding(cfg, current, scope, id, p.Redirect, time.Now().UTC())
		if err != nil || r.Header.Get("Origin") != hostedOrigin(endpoint) {
			return false, errInvalid
		}
		pending, provider, revision = p, v, rev
		return false, nil
	})
	if err != nil {
		return err
	}
	if err := verifyLogoutResponse(b.serviceProvider(id, &provider), provider.EntityID, pending.RequestID, r, values); err != nil {
		return err
	}
	nonce := hostedRandom()
	var completion []byte
	err = b.transition(r.Context(), scope, id, &revision, func(cfg federationConfig, _ federationRevision, st *hostedState) (bool, error) {
		p, waiting := st.Logouts[lookup]
		current, exists := st.Sessions[session]
		if !waiting || !exists || p != pending || p.Session != session {
			return false, errInvalid
		}
		_, endpoint, err := b.logoutBinding(cfg, current, scope, id, p.Redirect, time.Now().UTC())
		if err != nil || r.Header.Get("Origin") != hostedOrigin(endpoint) {
			return false, errInvalid
		}
		completion, err = renderHostedLogoutCompletion(nonce, p.Redirect)
		if err != nil {
			return false, err
		}
		delete(st.Logouts, lookup)
		delete(st.Sessions, session)
		return true, nil
	})
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: hostedSessionCookieName(id), Path: hostedPrefix + id + "/", Secure: true,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", hostedBrowserCSP+"; script-src 'nonce-"+nonce+"'")
	_, _ = w.Write(completion)
	return nil
}

// The maintained SAML verifier reads this already bounded strict POST body
// and returns the signed response bound to our outstanding request.
func verifyLogoutResponse(sp *saml.ServiceProvider, issuer, requestID string, r *http.Request, values url.Values) error {
	body := values.Encode()
	verifiedReq := r.Clone(r.Context())
	verifiedReq.Body = io.NopCloser(strings.NewReader(body))
	verifiedReq.ContentLength = int64(len(body))
	verifiedReq.Form, verifiedReq.PostForm = nil, nil
	result, err := sp.ParseLogoutResponse(verifiedReq, []string{requestID})
	now := time.Now().UTC()
	if err != nil || result == nil || result.Issuer == nil || result.Issuer.Value != issuer ||
		result.Version != "2.0" || result.IssueInstant.IsZero() || now.Before(result.IssueInstant) || now.Sub(result.IssueInstant) > hostedLogoutTTL ||
		!hostedFullLogoutSuccess(result.Status.StatusCode) || !printableNonSpace(result.ID, 256) {
		return errInvalid
	}
	return nil
}

// A nested code (including PartialLogout) is not full sign-out.
func hostedFullLogoutSuccess(status saml.StatusCode) bool {
	return status.Value == saml.StatusSuccess && status.StatusCode == nil
}

var hostedLogoutComplete = template.Must(template.New("cognito-logout-complete").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Sign-out complete</title></head>
<body><main><h1>Sign-out complete</h1><p><a id="callback" rel="noreferrer" href="{{.Callback}}">Return to the application</a></p></main><script nonce="{{.Nonce}}">window.location.replace(document.getElementById("callback").href);</script></body></html>`))

func renderHostedLogoutCompletion(nonce, callback string) ([]byte, error) {
	var out bytes.Buffer
	err := hostedLogoutComplete.Execute(&out, struct{ Nonce, Callback string }{nonce, callback})
	return out.Bytes(), err
}
