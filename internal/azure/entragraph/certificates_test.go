package entragraph

import (
	"crypto"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCertificateLifecycle(t *testing.T) {
	d, admin := New()
	c := operator{t, d, admin}
	now := time.Now().UTC().Truncate(time.Second)
	d.now = func() time.Time { return now }
	_, reader := c.newClient(readApplications)
	_, writer := c.newClient(writeApplications)
	ro, rw := reader(), writer()
	const base = "/v1.0/servicePrincipals"
	const project = "?$select=preferredTokenSigningKeyThumbprint,keyCredentials"
	create := func() string {
		result := c.call(rw, "POST", "/v1.0/applicationTemplates/"+nonGalleryTemplate+"/instantiate", map[string]string{"displayName": "Guide"}, 201)
		return base + "/" + result["servicePrincipal"].(map[string]any)["id"].(string)
	}
	path, other := create(), create()
	view := func() map[string]any { return c.call(ro, "GET", path+project, nil, 200) }
	if got := view(); len(got) != 2 || got["preferredTokenSigningKeyThumbprint"] != nil || len(got["keyCredentials"].([]any)) != 0 {
		t.Fatal("unexpected initial credential")
	}
	issue := path + "/addTokenSigningCertificate"
	body := map[string]string{"displayName": "CN=Local guide", "endDateTime": now.AddDate(3, 0, 0).Format(time.RFC3339)}
	c.call(ro, "POST", issue, body, 403)
	c.call(rw, "POST", issue+"?x=1", body, 400)
	c.call(rw, "POST", issue, url.Values{"displayName": {"CN=Test"}}, 400)
	for _, invalid := range []string{`{}`, `{"displayName":"CN="}`, `{"displayName":"Guide"}`, `{"displayName":"CN=Test","unknown":0}`, `{"displayName":"CN=Test","endDateTime":null}`, `{"displayName":"CN=Test","endDateTime":"not-a-date"}`} {
		c.call(rw, "POST", issue, invalid, 400)
	}
	for _, end := range []time.Time{now, now.AddDate(3, 0, 1)} {
		c.call(rw, "POST", issue, map[string]string{"displayName": "CN=Invalid", "endDateTime": end.Format(time.RFC3339)}, 400)
	}
	cert := c.call(rw, "POST", issue, body, 200)
	der, err := base64.StdEncoding.DecodeString(cert["key"].(string))
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil || parsed.Subject.CommonName != "Local guide" || !parsed.NotAfter.Equal(now.AddDate(3, 0, 0)) ||
		parsed.SignatureAlgorithm != x509.SHA256WithRSA || parsed.CheckSignature(parsed.SignatureAlgorithm, parsed.RawTBSCertificate, parsed.Signature) != nil {
		t.Fatal("invalid self-signed certificate")
	}
	thumb := sha1.Sum(der)
	if cert["thumbprint"] != fmt.Sprintf("%X", thumb) || cert["customKeyIdentifier"] != base64.StdEncoding.EncodeToString(thumb[:]) || cert["usage"] != "Verify" {
		t.Fatal("inconsistent certificate identifiers")
	}
	selection := map[string]any{"preferredTokenSigningKeyThumbprint": cert["thumbprint"]}
	c.call(ro, "PATCH", path, selection, 403)
	c.call(rw, "PATCH", other, selection, 400)
	c.call(rw, "PATCH", path, selection, 204)
	got := view()
	pair := got["keyCredentials"].([]any)
	if len(pair) != 2 || got["preferredTokenSigningKeyThumbprint"] != cert["thumbprint"] {
		t.Fatal("selection mismatch")
	}
	for _, item := range pair {
		key := item.(map[string]any)
		if key["customKeyIdentifier"] != cert["customKeyIdentifier"] {
			t.Fatal("pair identity mismatch")
		}
		switch key["usage"] {
		case "Sign":
			if key["key"] != nil || key["keyId"] == cert["keyId"] {
				t.Fatal("private credential exposed")
			}
		case "Verify":
			if key["key"] != cert["key"] || key["keyId"] != cert["keyId"] {
				t.Fatal("wrong public credential")
			}
		default:
			t.Fatal("invalid usage")
		}
	}
	items := c.call(ro, "GET", base+project, nil, 200)["value"].([]any)
	for _, item := range items {
		for _, key := range item.(map[string]any)["keyCredentials"].([]any) {
			if key.(map[string]any)["key"] != nil {
				t.Fatal("collection included key data")
			}
		}
	}
	sp := strings.TrimPrefix(path, base+"/")
	binding, err := d.BindSAML(sp)
	if err != nil {
		t.Fatal(err)
	}
	_, user := binding.Subject()
	c.call(rw, "PATCH", path, `{"preferredSingleSignOnMode":"saml","appRoleAssignmentRequired":true}`, 204)
	role := c.call(ro, "GET", path+"?$select=appRoles", nil, 200)["appRoles"].([]any)[0].(map[string]any)["id"]
	c.call(admin, "POST", path+"/appRoleAssignedTo", map[string]any{"principalId": user, "resourceId": sp, "appRoleId": role}, 201)
	signer, _, err := binding.SigningCertificate()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("synthetic certificate rollover"))
	next := c.call(rw, "POST", issue, `{"displayName":"CN=Next"}`, 200)
	for range 2 {
		c.call(rw, "POST", issue, `{"displayName":"CN=Other"}`, 200)
	}
	c.call(rw, "POST", issue, body, 429)
	if view()["preferredTokenSigningKeyThumbprint"] != cert["thumbprint"] {
		t.Fatal("implicit rotation")
	}
	// A refused update selects nothing. The members have no fixed order, so one
	// attempt is not enough.
	for range 16 {
		c.call(rw, "PATCH", path, map[string]any{"preferredTokenSigningKeyThumbprint": next["thumbprint"], "replyUrls": []string{"https://other.example/"}}, 400)
	}
	if _, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256); err != nil || view()["preferredTokenSigningKeyThumbprint"] != cert["thumbprint"] {
		t.Fatal("a refused update selected a certificate", err)
	}
	c.call(rw, "PATCH", path, map[string]any{"preferredTokenSigningKeyThumbprint": next["thumbprint"]}, 204)
	if _, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256); err == nil {
		t.Fatal("old key still active")
	}
	if view()["preferredTokenSigningKeyThumbprint"] != next["thumbprint"] {
		t.Fatal("explicit rotation failure")
	}
	c.call(rw, "PATCH", path, selection, 204)
	if _, err := signer.Sign(rand.Reader, digest[:], crypto.SHA256); err == nil {
		t.Fatal("reselection restored a retired signing handle")
	}
	fresh, _, err := binding.SigningCertificate()
	if err != nil {
		t.Fatal(err)
	}
	c.call(rw, "PATCH", path, selection, 204)
	if _, err := fresh.Sign(rand.Reader, digest[:], crypto.SHA256); err != nil {
		t.Fatal("idempotent selection retired the current signing handle")
	}
	now = parsed.NotAfter
	if _, _, err := binding.SigningCertificate(); err == nil {
		t.Fatal("expired key still active")
	}
	c.call(writer(), "PATCH", path, selection, 400)
	c.call(writer(), "POST", issue, `{"displayName":"CN=Replacement"}`, 200)
}
