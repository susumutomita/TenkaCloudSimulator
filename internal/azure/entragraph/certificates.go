package entragraph

import (
	"crypto"
	"crypto/sha1"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entrasigning"
)

// Only public credentials cross the API boundary. Keys and the preference
// live with the active directory owner, never in the persisted registration.
type certificate struct {
	signer                                         crypto.Signer
	der                                            []byte
	name, thumbprint, identifier, signID, verifyID string
	start, end                                     time.Time
}

const clockSkew = 5 * time.Minute

func (c *certificate) valid(now time.Time) bool {
	return c != nil && !now.Before(c.start) && now.Before(c.end)
}

func (c *certificate) projection(verify, includeDER bool) map[string]any {
	fields := map[string]any{"displayName": c.name, "customKeyIdentifier": c.identifier, "startDateTime": c.start, "endDateTime": c.end,
		"keyId": c.signID, "type": "X509CertAndPassword", "usage": "Sign", "key": nil}
	if verify {
		fields["usage"], fields["type"], fields["keyId"] = "Verify", "AsymmetricX509Cert", c.verifyID
		if includeDER {
			fields["key"] = c.der
		}
	}
	return fields
}

func (d *Directory) issueCertificate(w http.ResponseWriter, a *application, body []byte) {
	values, ok := object(body, "displayName", "endDateTime")
	if !ok {
		values, ok = object(body, "displayName")
	}
	name := field(values["displayName"])
	cn, prefix := strings.CutPrefix(name, "CN=")
	if !ok || !prefix || strings.TrimSpace(cn) == "" {
		refuse(w, 400)
		return
	}
	now := d.now().UTC()
	maxEnd := now.AddDate(3, 0, 0)
	end := maxEnd
	if value, found := values["endDateTime"]; found {
		var err error
		end, err = time.Parse(time.RFC3339Nano, field(value))
		// The caller computes three years from its own clock.
		if err != nil || !end.After(now) || end.After(maxEnd.Add(clockSkew)) {
			refuse(w, 400)
			return
		}
	}
	end = end.UTC().Truncate(time.Second)
	if !end.After(now) {
		refuse(w, 400)
		return
	}
	// Keep concurrent rotation bounded without discarding a live pin.
	live := slices.DeleteFunc(a.certificates, func(c *certificate) bool { return !now.Before(c.end) })
	a.certificates = live
	if a.preferred != nil && !now.Before(a.preferred.end) {
		a.preferred = nil
	}
	if len(live) >= 4 {
		refuse(w, 429)
		return
	}
	start := now.Truncate(time.Second)
	signer, der, err := entrasigning.New(cn, start, end)
	if err != nil || !d.current() {
		refuse(w, 503)
		return
	}
	// Graph's X.509 thumbprint is an identifier only. SAML uses RSA-SHA256.
	thumb := sha1.Sum(der)
	c := &certificate{signer: signer, der: der, name: name, thumbprint: fmt.Sprintf("%X", thumb), identifier: base64.StdEncoding.EncodeToString(thumb[:]), signID: id(), verifyID: id(), start: start, end: end}
	a.certificates = append(live, c)
	result := c.projection(true, true)
	result["thumbprint"] = c.thumbprint
	respond(w, 200, result)
}

func (a *application) selectCertificate(raw string, now time.Time) bool {
	for _, c := range a.certificates {
		if strings.EqualFold(c.thumbprint, raw) && c.valid(now) {
			// One immutable selection per rotation, even when returning to a
			// previously used certificate. Repeating the current choice is a no-op.
			if a.preferred == nil || a.preferred.signID != c.signID {
				selected := *c
				a.preferred = &selected
			}
			return true
		}
	}
	return false
}

// Use the directory as the authority at signing time, including after a
// rotation. Never expose the private key through the signer interface.
type boundSigner struct {
	binding *SAMLAccess
	pin     *certificate
	public  crypto.PublicKey
}

func (b *SAMLAccess) SigningCertificate() (crypto.Signer, []byte, error) {
	if b == nil || b.directory == nil {
		return nil, nil, errors.New("missing directory binding")
	}
	d := b.directory
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.apps[b.object]
	if a == nil || a.principal != b.principal {
		return nil, nil, errors.New("no active directory signing certificate")
	}
	return b.signer(a)
}

// The caller holds the directory mutex.
func (b *SAMLAccess) signer(a *application) (crypto.Signer, []byte, error) {
	if !a.preferred.valid(b.directory.now()) || !b.directory.current() {
		return nil, nil, errors.New("no active directory signing certificate")
	}
	der := slices.Clone(a.preferred.der)
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	return &boundSigner{b, a.preferred, cert.PublicKey}, der, nil
}

func (s *boundSigner) Public() crypto.PublicKey { return s.public }
func (s *boundSigner) Sign(random io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	d := s.binding.directory
	d.mu.Lock()
	defer d.mu.Unlock()
	a := d.apps[s.binding.object]
	if a == nil || a.principal != s.binding.principal || a.preferred != s.pin || !s.pin.valid(d.now()) ||
		!a.required || a.mode != "saml" || a.assignment == "" || !d.current() || opts != crypto.SHA256 {
		return nil, entrasigning.ErrAuthorityUnavailable
	}
	return s.pin.signer.Sign(random, digest, opts)
}
