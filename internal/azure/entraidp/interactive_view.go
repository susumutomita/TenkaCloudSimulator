package entraidp

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
)

// A public, read-only projection of one enrolled application. The template
// is never given a fixture, raw request, identity, session or certificate.
type interactiveView struct {
	TenantID, SettingsURL, Application              string
	EntityID, ACS, LogoutACS                        string
	Issuer, SSO, Logout, Metadata                   string
	Fingerprint, CertificateUntil, RunUntil         string
	EmailClaim, ObjectClaim, TenantClaim, NameClaim string
	Parallel                                        bool
	// Name is the enterprise application of a directory-wide sign-in.
	Name string
	// Account is the address of the member that can sign in with a password.
	// Step is the field that the form asks for after the first page, and Wrong
	// the field whose last answer was wrong.
	Account, Step, Wrong string
	// CodeCommand shows the login code to the person who started this program.
	CodeCommand string
}

// codeCommand is a line for a shell. The page names the file and never its
// content.
func codeCommand(file string) string {
	if file == "" {
		return ""
	}
	return "cat '" + strings.ReplaceAll(file, "'", `'\''`) + "'"
}

// ShowCodeFile lets the form name the file that has the login code. Call it
// before the fixture serves requests.
func (f *Fixture) ShowCodeFile(path string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.codeCommand = codeCommand(path)
	if f.view != nil {
		view := *f.view
		view.CodeCommand = f.codeCommand
		f.view = &view
	}
}

// Domain is the part of every member's address after the @.
func (v interactiveView) Domain() string { return entraclaims.SyntheticDomain(v.TenantID) }

func (f *Fixture) newInteractiveView(sp ServiceProvider, opts InteractiveOptions) *interactiveView {
	var nameClaim string
	if f.includeName {
		nameClaim = NameClaimURI
	}
	return &interactiveView{
		TenantID: f.public.TenantID, SettingsURL: f.public.SSOURL + "/settings",
		Application: opts.ApplicationOrigin, EntityID: sp.EntityID, ACS: f.acs, LogoutACS: f.logoutACS,
		Issuer: f.public.Issuer, SSO: f.public.SSOURL, Logout: f.public.LogoutURL, Metadata: f.public.MetadataURL,
		Fingerprint:      fmt.Sprintf("%X", sha256.Sum256(f.public.SigningCertificateDER)),
		CertificateUntil: f.idp.Certificate.NotAfter.UTC().Format(time.RFC3339), RunUntil: f.expires.UTC().Format(time.RFC3339),
		EmailClaim: EmailClaimURI, NameClaim: nameClaim, ObjectClaim: oidClaim, TenantClaim: tenantClaim, Parallel: opts.ParallelSignIns, CodeCommand: f.codeCommand,
	}
}

//go:embed interactive.html
var interactiveHTML string

var interactiveTemplate = template.Must(template.New("interactive").Parse(interactiveHTML))

func (f *Fixture) signInRefused(w http.ResponseWriter) {
	if f.view == nil {
		refused(w, http.StatusBadRequest)
		return
	}
	f.interactivePage(w, "refused", "", http.StatusBadRequest)
}

func (f *Fixture) interactivePage(w http.ResponseWriter, page, flow string, status int) {
	writeInteractivePage(w, f.view, f.origin, page, flow, status)
}

func writeInteractivePage(w http.ResponseWriter, view *interactiveView, origin, page, flow string, status int) {
	nonce := randomOpaque()
	var buf bytes.Buffer
	err := interactiveTemplate.Execute(&buf, struct {
		*interactiveView
		Page, Flow, Nonce string
	}{view, page, flow, nonce})
	if err != nil {
		refused(w, http.StatusInternalServerError)
		return
	}
	h := w.Header()
	if page == "login" {
		securityHeaders(h, origin)
		h.Set("Referrer-Policy", "origin")
	}
	h.Set("Content-Security-Policy", h.Get("Content-Security-Policy")+"; style-src 'nonce-"+nonce+"'")
	h.Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}
