package entraidp

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/beevik/etree"
	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entrasigning"
)

const (
	logoutSessionLife = 5 * time.Minute
	logoutRequestLife = 2 * time.Minute
	logoutXMLLimit    = 12 << 10
	assertionNS       = "urn:oasis:names:tc:SAML:2.0:assertion"
	entityIssuer      = "urn:oasis:names:tc:SAML:2.0:nameid-format:entity"
)

// Only a live session issued by this fixture can be signed out.
type logoutSession struct {
	nameID saml.NameID
	index  string
	until  time.Time
}

func (f *Fixture) logoutPinCurrent(now time.Time) bool {
	return f.logoutACS == "" || !now.Before(f.logoutPinFrom) && now.Before(f.logoutPinUntil)
}

// signOut implements the selected local Redirect → POST fixture profile. It
// is compatible with the managed Cognito callback, not a claim about the real
// Entra service's Redirect-only single logout binding.
func (f *Fixture) signOut(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 || len(r.URL.RawQuery) > queryLimit ||
		!signedRedirectQuery(r.URL.RawQuery, true) {
		refused(w, http.StatusBadRequest)
		return
	}
	req, err := saml.NewIdpLogoutRequest(f.idp, r)
	if err != nil || !localLogoutXML(req.RequestBuffer) || req.Validate() != nil ||
		req.Binding != saml.HTTPRedirectBinding || req.SLOEndpoint == nil ||
		req.SLOEndpoint.Binding != saml.HTTPPostBinding || req.SLOEndpoint.Location != f.logoutACS ||
		req.SLOEndpoint.ResponseLocation != "" {
		refused(w, http.StatusBadRequest)
		return
	}
	a := req.Request
	f.mu.Lock()
	now := time.Now().UTC()
	session := f.logoutSession
	if f.interactive != nil && f.interactive.sessions != nil && a.SessionIndex != nil {
		session = f.interactive.sessions[a.SessionIndex.Value]
	}
	if !f.current(now) || !f.logoutPinCurrent(now) || session == nil || !now.Before(session.until) ||
		!requestID.MatchString(a.ID) || a.IssueInstant.IsZero() || a.IssueInstant.After(now.Add(3*time.Second)) ||
		!now.Before(a.IssueInstant.Add(logoutRequestLife)) || a.Destination != f.public.LogoutURL ||
		a.NotOnOrAfter != nil && (!a.IssueInstant.Before(*a.NotOnOrAfter) || !now.Before(*a.NotOnOrAfter)) ||
		a.Issuer == nil || a.Issuer.Format != "" && a.Issuer.Format != entityIssuer ||
		a.NameID == nil || *a.NameID != session.nameID || a.SessionIndex == nil || a.SessionIndex.Value != session.index ||
		len(a.AdditionalSessionIndexes) != 0 {
		f.mu.Unlock()
		refused(w, http.StatusBadRequest)
		return
	}
	// Commit the one-use local sign-out before signing. Malformed or stale
	// requests never consume a newer session; concurrent valid ones get one POST.
	if f.interactive != nil && f.interactive.sessions != nil {
		delete(f.interactive.sessions, session.index)
	} else {
		f.logoutSession = nil
	}
	req.Now = now
	form, err := f.signedLogoutForm(req)
	f.mu.Unlock()
	// The local session remains consumed. A retired directory binding
	// cannot sign a successful logout response for the service provider.
	if errors.Is(err, entrasigning.ErrAuthorityUnavailable) {
		refused(w, http.StatusForbidden)
		return
	}
	if err != nil {
		refused(w, http.StatusInternalServerError)
		return
	}
	nonce := randomOpaque()
	renderForm(w, postPage, struct {
		saml.IdpAuthnRequestForm
		Nonce string
	}{form, nonce}, f.acsOrigin, nonce)
}

// Select exactly the implemented unsigned document inside the signed Redirect
// binding. The library validates the XML and detached signature against the
// already admitted SP pin. Refuse alternate subjects, embedded signatures,
// nested fields or extra session indexes before its general-purpose decoder.
func localLogoutXML(data []byte) bool {
	if len(data) == 0 || len(data) > logoutXMLLimit {
		return false
	}
	shape := [...]struct {
		name xml.Name
		attr string
	}{
		{xml.Name{Space: protocolNamespace, Local: "LogoutRequest"}, " ID Version IssueInstant NotOnOrAfter Destination "},
		{xml.Name{Space: assertionNS, Local: "Issuer"}, " Format "},
		{xml.Name{Space: assertionNS, Local: "NameID"}, " Format NameQualifier SPNameQualifier "},
		{xml.Name{Space: protocolNamespace, Local: "SessionIndex"}, ""},
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	depth, member := 0, -1
	for {
		token, err := d.Token()
		if err != nil {
			return err == io.EOF && depth == 0 && member == len(shape)-1
		}
		switch x := token.(type) {
		case xml.StartElement:
			if depth > 1 || depth == 0 && member != -1 {
				return false
			}
			member++
			if member >= len(shape) || x.Name != shape[member].name {
				return false
			}
			seen := make(map[xml.Name]bool, len(x.Attr))
			for _, a := range x.Attr {
				if seen[a.Name] {
					return false
				}
				seen[a.Name] = true
				if a.Name.Space == "xmlns" || a.Name.Space == "" && a.Name.Local == "xmlns" {
					continue
				}
				if a.Name.Space != "" || !strings.Contains(shape[member].attr, " "+a.Name.Local+" ") {
					return false
				}
			}
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth != 2 && len(bytes.TrimSpace(x)) != 0 {
				return false
			}
		default:
			return false
		}
	}
}

func (f *Fixture) signedLogoutForm(req *saml.IdpLogoutRequest) (saml.IdpAuthnRequestForm, error) {
	response := req.MakeLogoutResponse(saml.StatusSuccess)
	if response.Destination != f.logoutACS {
		return saml.IdpAuthnRequestForm{}, errors.New("logout response destination mismatch")
	}
	ctx, err := dsig.NewSigningContext(f.idp.Signer, [][]byte{f.idp.Certificate.Raw})
	if err != nil {
		return saml.IdpAuthnRequestForm{}, err
	}
	ctx.Canonicalizer = dsig.MakeC14N10ExclusiveCanonicalizerWithPrefixList("")
	if err := ctx.SetSignatureMethod(dsig.RSASHA256SignatureMethod); err != nil {
		return saml.IdpAuthnRequestForm{}, err
	}
	// The typed serializer puts the generated signature before Status, as in
	// the protocol schema. The enveloped digest excludes that signature.
	response.Signature, err = ctx.ConstructSignature(response.Element(), true)
	if err != nil {
		return saml.IdpAuthnRequestForm{}, err
	}
	doc := etree.NewDocument()
	doc.SetRoot(response.Element())
	data, err := doc.WriteToBytes()
	if err != nil {
		return saml.IdpAuthnRequestForm{}, err
	}
	return saml.IdpAuthnRequestForm{URL: f.logoutACS, SAMLResponse: base64.StdEncoding.EncodeToString(data), RelayState: req.RelayState}, nil
}
