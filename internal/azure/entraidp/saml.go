package entraidp

import (
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"

	"encoding/base64"
	"encoding/xml"
	"errors"

	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/crewjam/saml"
	dsig "github.com/russellhaering/goxmldsig"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entrasigning"
)

// NameClaimURI is the optional synthetic display name for the profile scope.
const NameClaimURI = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name"

// EmailClaimURI is the SAML attribute a relying party maps to its email
// field. It is not NameID and does not attest to mailbox verification.
const EmailClaimURI = "http://schemas.xmlsoap.org/ws/2005/05/identity/claims/emailaddress"

const (
	protocolNamespace = "urn:oasis:names:tc:SAML:2.0:protocol"
	oidClaim          = "http://schemas.microsoft.com/identity/claims/objectidentifier"
	tenantClaim       = "http://schemas.microsoft.com/identity/claims/tenantid"
	bearerMethod      = "urn:oasis:names:tc:SAML:2.0:cm:bearer"
)

var (
	entityURN = regexp.MustCompile(`^urn:[A-Za-z][A-Za-z0-9_.-]*:[A-Za-z0-9_.:~-]+$`)
	requestID = regexp.MustCompile(`^[_A-Za-z][A-Za-z0-9_.:-]{0,127}$`)
)

func validEntityID(text string) bool {
	if len(text) == 0 || len(text) > 256 {
		return false
	}
	if entityURN.MatchString(text) {
		// An entity ID is a label and is never resolved.
		return true
	}
	_, err := exactLoopbackURL(text, true)
	return err == nil
}

type singleProvider struct{ metadata *saml.EntityDescriptor }

func (s singleProvider) GetServiceProvider(_ *http.Request, entityID string) (*saml.EntityDescriptor, error) {
	if entityID != s.metadata.EntityID {
		return nil, os.ErrNotExist
	}
	return s.metadata, nil
}

func (f *Fixture) enrollSP(provider ServiceProvider, now time.Time) error {
	der := provider.SigningCertificateDER
	if len(der) == 0 || len(der) > 4096 {
		return errors.New("one bounded SP signing certificate is required")
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil || now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) ||
		cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageDigitalSignature == 0 {
		return errors.New("a current public SP signing certificate is required")
	}
	key, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok || key.N.BitLen() < 2048 || key.N.BitLen() > 4096 || key.E != 65537 {
		return errors.New("the SP pin must be RSA 2048–4096 with exponent 65537")
	}
	flag := true
	desc := &saml.EntityDescriptor{EntityID: provider.EntityID, SPSSODescriptors: []saml.SPSSODescriptor{{
		SSODescriptor: saml.SSODescriptor{RoleDescriptor: saml.RoleDescriptor{
			ProtocolSupportEnumeration: protocolNamespace,
			KeyDescriptors:             []saml.KeyDescriptor{signingDescriptor(cert.Raw)},
		}},
		AuthnRequestsSigned:  &flag,
		WantAssertionsSigned: &flag,
		AssertionConsumerServices: []saml.IndexedEndpoint{{
			Binding: saml.HTTPPostBinding, Location: provider.ACS, IsDefault: &flag,
		}},
	}}}
	if provider.LogoutACS != "" {
		f.logoutPinFrom, f.logoutPinUntil = cert.NotBefore, cert.NotAfter
		desc.SPSSODescriptors[0].SingleLogoutServices = []saml.Endpoint{{Binding: saml.HTTPPostBinding, Location: provider.LogoutACS}}
	}

	f.idp.ServiceProviderProvider = singleProvider{desc}
	return nil
}

func (f *Fixture) issueMetadata(now time.Time) error {
	var signingKey crypto.Signer
	var signed []byte
	var err error
	if f.access == nil {
		signingKey, signed, err = entrasigning.New("TenkaCloud synthetic local SAML signer", now.Add(-time.Minute), f.expires.Add(assertionLife))
	} else {
		signingKey, signed, err = f.access.SigningCertificate()
	}
	if err != nil {
		return err
	}
	signingCert, err := x509.ParseCertificate(signed)
	if err != nil {
		return err
	}
	public, ok := signingCert.PublicKey.(*rsa.PublicKey)
	if !ok || signingKey == nil || !public.Equal(signingKey.Public()) || now.Before(signingCert.NotBefore) || !now.Before(signingCert.NotAfter) {
		return errors.New("an active matching SAML signing certificate is required")
	}
	f.expires = earlier(f.expires, signingCert.NotAfter)
	f.public.SigningCertificateDER = signed
	meta, _ := url.Parse(f.public.MetadataURL)
	sso, _ := url.Parse(f.public.SSOURL)
	f.idp = &saml.IdentityProvider{
		MetadataURL: *meta, SSOURL: *sso, Signer: signingKey, Certificate: signingCert,
		SignatureMethod: dsig.RSASHA256SignatureMethod, RejectSHA1Signatures: true,
		WantAuthnRequestsSigned: true, StrictACSBinding: true,
		NameIDFormats: []saml.NameIDFormat{saml.PersistentNameIDFormat},
	}
	if f.public.LogoutURL != "" {
		logout, _ := url.Parse(f.public.LogoutURL)
		f.idp.LogoutURL = *logout
	}
	f.metadata, err = publishedMetadata(f.idp, f.expires, f.public.LogoutURL)
	return err
}

// Publish only the implemented binding and the public signing pin, not the
// library's other useful defaults such as encryption or POST initiation.
func publishedMetadata(idp *saml.IdentityProvider, until time.Time, logout string) ([]byte, error) {
	published := idp.Metadata()
	published.ValidUntil = until
	published.CacheDuration = 0
	role := &published.IDPSSODescriptors[0]
	role.KeyDescriptors = []saml.KeyDescriptor{signingDescriptor(idp.Certificate.Raw)}
	role.SingleSignOnServices = []saml.Endpoint{{Binding: saml.HTTPRedirectBinding, Location: idp.SSOURL.String()}}
	role.SingleLogoutServices = nil
	if logout != "" {
		role.SingleLogoutServices = []saml.Endpoint{{Binding: saml.HTTPRedirectBinding, Location: logout}}
	}
	return xml.Marshal(published)
}

func signingDescriptor(der []byte) saml.KeyDescriptor {
	return saml.KeyDescriptor{Use: "signing", KeyInfo: saml.KeyInfo{
		X509Data: saml.X509Data{X509Certificates: []saml.X509Certificate{{Data: base64.StdEncoding.EncodeToString(der)}}},
	}}
}

func (f *Fixture) signedRequest(r *http.Request) (*saml.IdpAuthnRequest, error) {
	invalid := errors.New("unsupported local SAML request")
	if !signedRedirectQuery(r.URL.RawQuery, false) {
		return nil, invalid
	}
	req, err := saml.NewIdpAuthnRequest(f.idp, r)
	if err != nil || len(req.RequestBuffer) > 12<<10 || req.Validate() != nil {
		return nil, invalid
	}
	a := req.Request
	now := time.Now().UTC()
	if !requestID.MatchString(a.ID) || a.IssueInstant.After(now.Add(3*time.Second)) ||
		!now.Before(a.IssueInstant.Add(AuthnRequestLifetime)) || a.AssertionConsumerServiceURL != f.acs ||
		a.ProtocolBinding != saml.HTTPPostBinding || req.ACSEndpoint == nil || req.ACSEndpoint.Location != f.acs ||
		a.AssertionConsumerServiceIndex != "" || a.AttributeConsumingServiceIndex != "" || a.RequestedAuthnContext != nil ||
		a.Subject != nil || a.Conditions != nil || a.Scoping != nil || a.Signature != nil || a.IsPassive != nil && *a.IsPassive ||
		a.NameIDPolicy == nil || a.NameIDPolicy.Format == nil || *a.NameIDPolicy.Format != string(saml.PersistentNameIDFormat) ||
		a.NameIDPolicy.SPNameQualifier != nil && *a.NameIDPolicy.SPNameQualifier != req.ServiceProviderMetadata.EntityID {
		return nil, invalid
	}
	// Never retain inbound browser HTTP headers, an open body, or raw XML as
	// part of login state. PostBinding needs only the resolved trusted inputs.
	req.HTTPRequest, req.RequestBuffer = nil, nil
	return req, nil
}

func signedRedirectQuery(raw string, requireRelay bool) bool {
	q, err := url.ParseQuery(raw)
	if err != nil || len(q) < 3 || len(q) > 4 || q.Get("SigAlg") != dsig.RSASHA256SignatureMethod ||
		q.Get("SAMLRequest") == "" || q.Get("Signature") == "" || requireRelay && len(q) != 4 {
		return false
	}
	for name, values := range q {
		switch name {
		case "SAMLRequest", "SigAlg", "Signature":
			if len(values) != 1 || values[0] == "" {
				return false
			}
		case "RelayState":
			if len(values) != 1 || !safeRelay(values[0]) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func safeRelay(value string) bool {
	return len(value) > 0 && len(value) <= 80 && strings.IndexFunc(value, func(r rune) bool {
		return r < 0x21 || r > 0x7e
	}) == -1
}

func (f *Fixture) response(req *saml.IdpAuthnRequest, now time.Time, mapping entraclaims.Mapping) (saml.IdpAuthnRequestForm, error) {
	exp := earlier(now.Add(assertionLife), f.expires)
	sessionUntil := exp
	if f.logoutACS != "" {
		sessionUntil = earlier(now.Add(logoutSessionLife), earlier(f.expires, f.logoutPinUntil))
	}
	issuer, audience := f.public.Issuer, req.ServiceProviderMetadata.EntityID
	subject, email, name := f.public.ObjectID, f.public.Email(), "Synthetic user"
	// The disposable directory's UPN is its generated address. Its default
	// persistent subject already equals its object ID. Never accept values
	// from a policy, request or assertion for either field.
	if mapping.ObjectIDAsSubject || mapping.UPNAsEmail || mapping.UPNAsName {
		tenant, object := f.access.Subject()
		upn, err := syntheticEmail(tenant, object)
		if err != nil || tenant != f.public.TenantID || object != f.public.ObjectID || upn != f.public.Email() {
			return saml.IdpAuthnRequestForm{}, errors.New("directory claim projection changed")
		}
		if mapping.UPNAsName {
			name = upn
		}
		if mapping.ObjectIDAsSubject {
			subject = object
		}
		if mapping.UPNAsEmail {
			email = upn
		}
	}
	if !f.includeName && !mapping.UPNAsName {
		name = ""
	}
	req.Now = now
	req.Assertion = newAssertion(assertionContent{
		issuer: issuer, audience: audience, recipient: f.acs, request: req.Request.ID, now: now, until: exp,
		subject: saml.NameID{Format: string(saml.PersistentNameIDFormat), Value: subject},
		tenant:  f.public.TenantID, object: f.public.ObjectID, email: email, name: name,
	})
	req.Assertion.AuthnStatements[0].SessionNotOnOrAfter = &sessionUntil
	// Generic XMLDSig signs both the assertion and the response. No
	// hand-built signed XML or implicit redirect destination.
	form, err := req.PostBinding()
	if err == nil && f.logoutACS != "" && now.Before(sessionUntil) {
		// finish holds f.mu. Retain only the identity and index needed
		// for a signed logout, never the browser request or assertion.
		session := &logoutSession{*req.Assertion.Subject.NameID, req.Assertion.AuthnStatements[0].SessionIndex, sessionUntil}
		if f.interactive != nil && f.interactive.sessions != nil {
			f.interactive.sessions[session.index] = session
		} else {
			f.logoutSession = session
		}
	}
	return form, err
}

type assertionContent struct {
	issuer, audience, recipient, request string
	now, until                           time.Time
	subject                              saml.NameID
	tenant, object, email                string
	name                                 string // the name claim, omitted when empty
}

func newAssertion(c assertionContent) *saml.Assertion {
	c.subject.NameQualifier = c.issuer
	if c.subject.SPNameQualifier == "" {
		c.subject.SPNameQualifier = c.audience
	}
	claim := func(name, value string) saml.Attribute {
		return saml.Attribute{Name: name, NameFormat: "urn:oasis:names:tc:SAML:2.0:attrname-format:uri", Values: []saml.AttributeValue{{Value: value}}}
	}
	attributes := []saml.Attribute{
		{Name: oidClaim, Values: []saml.AttributeValue{{Value: c.object}}},
		{Name: tenantClaim, Values: []saml.AttributeValue{{Value: c.tenant}}},
		claim(EmailClaimURI, c.email),
	}
	if c.name != "" {
		attributes = append(attributes, claim(NameClaimURI, c.name))
	}
	return &saml.Assertion{
		ID: "_" + randomOpaque(), Version: "2.0", IssueInstant: c.now, Issuer: saml.Issuer{Value: c.issuer},
		Subject: &saml.Subject{
			NameID: &c.subject,
			SubjectConfirmations: []saml.SubjectConfirmation{{
				Method: bearerMethod, SubjectConfirmationData: &saml.SubjectConfirmationData{
					InResponseTo: c.request, Recipient: c.recipient, NotOnOrAfter: c.until,
				},
			}},
		},
		Conditions: &saml.Conditions{
			NotBefore: c.now.Add(-3 * time.Second), NotOnOrAfter: c.until,
			AudienceRestrictions: []saml.AudienceRestriction{{Audience: saml.Audience{Value: c.audience}}},
		},
		AuthnStatements: []saml.AuthnStatement{{
			AuthnInstant: c.now, SessionIndex: "_" + randomOpaque(),
			AuthnContext: saml.AuthnContext{AuthnContextClassRef: &saml.AuthnContextClassRef{
				Value: "urn:oasis:names:tc:SAML:2.0:ac:classes:unspecified",
			}},
		}},
		AttributeStatements: []saml.AttributeStatement{{Attributes: attributes}},
	}
}
