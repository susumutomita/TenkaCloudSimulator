package privateca

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" // the key identifiers of RFC 5280, which protect nothing
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// certificateConfig describes a certificate without ASN.1.
type certificateConfig struct {
	SubjectConfig subjectConfig   `json:"subjectConfig"`
	X509Config    *x509Parameters `json:"x509Config,omitempty"`
	PublicKey     *publicKey      `json:"publicKey,omitempty"`
}

type subjectConfig struct {
	Subject        *subject         `json:"subject,omitempty"`
	SubjectAltName *subjectAltNames `json:"subjectAltName,omitempty"`
}

type subject struct {
	CommonName         string  `json:"commonName,omitempty"`
	CountryCode        string  `json:"countryCode,omitempty"`
	Organization       string  `json:"organization,omitempty"`
	OrganizationalUnit string  `json:"organizationalUnit,omitempty"`
	Locality           string  `json:"locality,omitempty"`
	Province           string  `json:"province,omitempty"`
	StreetAddress      string  `json:"streetAddress,omitempty"`
	PostalCode         string  `json:"postalCode,omitempty"`
	Sequence           []names `json:"rdnSequence,omitempty"`
}

type names struct {
	Attributes []attribute `json:"attributes"`
}

type attribute struct {
	Type  attributeType `json:"type,omitempty"`
	ID    *objectID     `json:"objectId,omitempty"`
	Value string        `json:"value"`
}

type subjectAltNames struct {
	DNSNames       []string `json:"dnsNames,omitempty"`
	URIs           []string `json:"uris,omitempty"`
	EmailAddresses []string `json:"emailAddresses,omitempty"`
	IPAddresses    []string `json:"ipAddresses,omitempty"`
}

type objectID struct {
	Path []int `json:"objectIdPath"`
}

type x509Parameters struct {
	KeyUsage             *keyUsage        `json:"keyUsage,omitempty"`
	CAOptions            *caOptions       `json:"caOptions,omitempty"`
	PolicyIDs            []objectID       `json:"policyIds,omitempty"`
	OCSPServers          []string         `json:"aiaOcspServers,omitempty"`
	NameConstraints      *nameConstraints `json:"nameConstraints,omitempty"`
	AdditionalExtensions []extension      `json:"additionalExtensions,omitempty"`
}

type keyUsage struct {
	Base     *baseKeyUsage     `json:"baseKeyUsage,omitempty"`
	Extended *extendedKeyUsage `json:"extendedKeyUsage,omitempty"`
	Unknown  []objectID        `json:"unknownExtendedKeyUsages,omitempty"`
}

// extendedUsage is a usage that the API has a member for.
type extendedUsage struct {
	usage  x509.ExtKeyUsage
	member func(*extendedKeyUsage) *bool
}

type baseKeyUsage struct {
	DigitalSignature  bool `json:"digitalSignature,omitempty"`
	ContentCommitment bool `json:"contentCommitment,omitempty"`
	KeyEncipherment   bool `json:"keyEncipherment,omitempty"`
	DataEncipherment  bool `json:"dataEncipherment,omitempty"`
	KeyAgreement      bool `json:"keyAgreement,omitempty"`
	CertSign          bool `json:"certSign,omitempty"`
	CRLSign           bool `json:"crlSign,omitempty"`
	EncipherOnly      bool `json:"encipherOnly,omitempty"`
	DecipherOnly      bool `json:"decipherOnly,omitempty"`
}

type extendedKeyUsage struct {
	ServerAuth      bool `json:"serverAuth,omitempty"`
	ClientAuth      bool `json:"clientAuth,omitempty"`
	CodeSigning     bool `json:"codeSigning,omitempty"`
	EmailProtection bool `json:"emailProtection,omitempty"`
	TimeStamping    bool `json:"timeStamping,omitempty"`
	OCSPSigning     bool `json:"ocspSigning,omitempty"`
}

type caOptions struct {
	IsCA                *bool `json:"isCa,omitempty"`
	MaxIssuerPathLength *int  `json:"maxIssuerPathLength,omitempty"`
}

type nameConstraints struct {
	Critical                bool     `json:"critical,omitempty"`
	PermittedDNSNames       []string `json:"permittedDnsNames,omitempty"`
	ExcludedDNSNames        []string `json:"excludedDnsNames,omitempty"`
	PermittedIPRanges       []string `json:"permittedIpRanges,omitempty"`
	ExcludedIPRanges        []string `json:"excludedIpRanges,omitempty"`
	PermittedEmailAddresses []string `json:"permittedEmailAddresses,omitempty"`
	ExcludedEmailAddresses  []string `json:"excludedEmailAddresses,omitempty"`
	PermittedURIs           []string `json:"permittedUris,omitempty"`
	ExcludedURIs            []string `json:"excludedUris,omitempty"`
}

type extension struct {
	ID       objectID   `json:"objectId"`
	Critical bool       `json:"critical,omitempty"`
	Value    rest.Bytes `json:"value"`
}

type publicKey struct {
	Format keyFormat  `json:"format"`
	Key    rest.Bytes `json:"key"`
}

type (
	attributeType string
	keyFormat     string
)

func (f *keyFormat) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "publicKey.format", []string{"KEY_FORMAT_UNSPECIFIED", "PEM"})
	*f = keyFormat(name)
	return err
}

func (a *attributeType) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "The type of an attribute", []string{"ATTRIBUTE_TYPE_UNSPECIFIED", "COMMON_NAME", "COUNTRY_CODE", "ORGANIZATION", "ORGANIZATIONAL_UNIT", "LOCALITY", "PROVINCE", "STREET_ADDRESS", "POSTAL_CODE"})
	*a = attributeType(name)
	return err
}

// attributes have a member of their own in a subject. The simulator writes them
// in this order, because Google documents none.
var attributes = []struct {
	name   attributeType
	oid    asn1.ObjectIdentifier
	member func(*subject) *string
}{
	{"COUNTRY_CODE", asn1.ObjectIdentifier{2, 5, 4, 6}, func(s *subject) *string { return &s.CountryCode }},
	{"PROVINCE", asn1.ObjectIdentifier{2, 5, 4, 8}, func(s *subject) *string { return &s.Province }},
	{"LOCALITY", asn1.ObjectIdentifier{2, 5, 4, 7}, func(s *subject) *string { return &s.Locality }},
	{"STREET_ADDRESS", asn1.ObjectIdentifier{2, 5, 4, 9}, func(s *subject) *string { return &s.StreetAddress }},
	{"POSTAL_CODE", asn1.ObjectIdentifier{2, 5, 4, 17}, func(s *subject) *string { return &s.PostalCode }},
	{"ORGANIZATION", asn1.ObjectIdentifier{2, 5, 4, 10}, func(s *subject) *string { return &s.Organization }},
	{"ORGANIZATIONAL_UNIT", asn1.ObjectIdentifier{2, 5, 4, 11}, func(s *subject) *string { return &s.OrganizationalUnit }},
	{"COMMON_NAME", asn1.ObjectIdentifier{2, 5, 4, 3}, func(s *subject) *string { return &s.CommonName }},
}

func (s *subject) encode() ([]byte, error) {
	sequence := pkix.RDNSequence{}
	if s == nil {
		return asn1.Marshal(sequence)
	}
	for _, a := range attributes {
		if value := *a.member(s); value != "" {
			sequence = append(sequence, pkix.RelativeDistinguishedNameSET{{Type: a.oid, Value: value}})
		}
	}
	if len(sequence) > 0 && len(s.Sequence) > 0 {
		return nil, rest.Invalid("A subject has rdnSequence or the other members.")
	}
	for _, given := range s.Sequence {
		set := pkix.RelativeDistinguishedNameSET{}
		for _, a := range given.Attributes {
			var oid asn1.ObjectIdentifier
			for _, known := range attributes {
				if a.Type == known.name {
					oid = known.oid
				}
			}
			if (oid == nil) == (a.ID == nil) || a.Value == "" {
				return nil, rest.Invalid("An attribute of a subject has a value and either a type or an objectId.")
			}
			if a.ID != nil {
				var err error
				if oid, err = a.ID.oid(); err != nil {
					return nil, err
				}
			}
			set = append(set, pkix.AttributeTypeAndValue{Type: oid, Value: a.Value})
		}
		if len(set) == 0 {
			return nil, rest.Invalid("Each part of rdnSequence has attributes.")
		}
		sequence = append(sequence, set)
	}
	raw, err := asn1.Marshal(sequence)
	if err != nil {
		return nil, rest.Invalid("The subject cannot be encoded: %v.", err)
	}
	return raw, nil
}

// readSubject reads a distinguished name. Only a sequence can say the order of
// the parts, or that one appears twice.
func readSubject(raw []byte, sequence bool) *subject {
	var parts pkix.RDNSequence
	if _, err := asn1.Unmarshal(raw, &parts); err != nil || len(parts) == 0 {
		return nil // The certificate was parsed before, with this name.
	}
	plain, full := &subject{}, &subject{}
	for _, part := range parts {
		sequence = sequence || len(part) != 1
		set := names{}
		for _, a := range part {
			value := fmt.Sprint(a.Value)
			found := attribute{ID: readOID(a.Type), Value: value}
			for _, known := range attributes {
				if known.oid.Equal(a.Type) {
					found.Type, found.ID = known.name, nil
					member := known.member(plain)
					sequence = sequence || *member != ""
					*member = value
				}
			}
			sequence = sequence || found.ID != nil
			set.Attributes = append(set.Attributes, found)
		}
		full.Sequence = append(full.Sequence, set)
	}
	if sequence {
		return full
	}
	return plain
}

func (o objectID) oid() (asn1.ObjectIdentifier, error) {
	p := o.Path
	if len(p) < 2 || len(p) > 32 || p[0] > 2 || p[0] < 2 && p[1] > 39 || slices.Min(p) < 0 {
		return nil, rest.Invalid("objectIdPath must have the 2 to 32 numbers of an object identifier.")
	}
	return p, nil
}

func readOID(oid asn1.ObjectIdentifier) *objectID { return &objectID{Path: oid} }

type pkixExtension = pkix.Extension

const (
	subjectKeyOID, authorityKeyOID = "2.5.29.14", "2.5.29.35"
	issuerNamesOID, crlsOID        = "2.5.29.18", "2.5.29.31"
	constraintsOID, policiesOID    = "2.5.29.30", "2.5.29.32"
	namesOID, accessOID            = "2.5.29.17", "1.3.6.1.5.5.7.1.1"
)

// ownExtensions are described by other members than additionalExtensions, so
// that the rules of a pool for those members hold.
var ownExtensions = []string{subjectKeyOID, authorityKeyOID, "2.5.29.15", namesOID, issuerNamesOID, "2.5.29.19", constraintsOID, crlsOID, policiesOID, "2.5.29.37", accessOID}

var (
	hostName = regexp.MustCompile(`^(\*\.)?([a-zA-Z0-9_]([a-zA-Z0-9_-]{0,61}[a-zA-Z0-9_])?\.)*[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

	baseUsages = []struct {
		bit    x509.KeyUsage
		member func(*baseKeyUsage) *bool
	}{
		{x509.KeyUsageDigitalSignature, func(u *baseKeyUsage) *bool { return &u.DigitalSignature }},
		{x509.KeyUsageContentCommitment, func(u *baseKeyUsage) *bool { return &u.ContentCommitment }},
		{x509.KeyUsageKeyEncipherment, func(u *baseKeyUsage) *bool { return &u.KeyEncipherment }},
		{x509.KeyUsageDataEncipherment, func(u *baseKeyUsage) *bool { return &u.DataEncipherment }},
		{x509.KeyUsageKeyAgreement, func(u *baseKeyUsage) *bool { return &u.KeyAgreement }},
		{x509.KeyUsageCertSign, func(u *baseKeyUsage) *bool { return &u.CertSign }},
		{x509.KeyUsageCRLSign, func(u *baseKeyUsage) *bool { return &u.CRLSign }},
		{x509.KeyUsageEncipherOnly, func(u *baseKeyUsage) *bool { return &u.EncipherOnly }},
		{x509.KeyUsageDecipherOnly, func(u *baseKeyUsage) *bool { return &u.DecipherOnly }},
	}
	extendedUsages = []extendedUsage{
		{x509.ExtKeyUsageServerAuth, func(u *extendedKeyUsage) *bool { return &u.ServerAuth }},
		{x509.ExtKeyUsageClientAuth, func(u *extendedKeyUsage) *bool { return &u.ClientAuth }},
		{x509.ExtKeyUsageCodeSigning, func(u *extendedKeyUsage) *bool { return &u.CodeSigning }},
		{x509.ExtKeyUsageEmailProtection, func(u *extendedKeyUsage) *bool { return &u.EmailProtection }},
		{x509.ExtKeyUsageTimeStamping, func(u *extendedKeyUsage) *bool { return &u.TimeStamping }},
		{x509.ExtKeyUsageOCSPSigning, func(u *extendedKeyUsage) *bool { return &u.OCSPSigning }},
	}
)

// certificate is what the config says, without the key, the serial number and
// the validity.
func (c *certificateConfig) certificate() (*x509.Certificate, error) {
	cert := &x509.Certificate{SerialNumber: new(big.Int), MaxPathLen: -1}
	var err error
	if cert.RawSubject, err = c.SubjectConfig.Subject.encode(); err != nil {
		return nil, err
	}
	if san := c.SubjectConfig.SubjectAltName; san != nil {
		for _, name := range san.DNSNames {
			if len(name) > 253 || !hostName.MatchString(name) {
				return nil, rest.Invalid("dnsNames must hold host names, not %.80q.", name)
			}
		}
		for _, address := range san.EmailAddresses {
			if parsed, err := mail.ParseAddress(address); err != nil || parsed.Address != address {
				return nil, rest.Invalid("emailAddresses must hold e-mail addresses, not %.80q.", address)
			}
		}
		for _, address := range san.IPAddresses {
			ip := net.ParseIP(address)
			if ip == nil {
				return nil, rest.Invalid("ipAddresses must hold IPv4 and IPv6 addresses, not %.80q.", address)
			}
			if short := ip.To4(); short != nil {
				ip = short
			}
			cert.IPAddresses = append(cert.IPAddresses, ip)
		}
		for _, text := range san.URIs {
			uri, err := url.Parse(text)
			if err != nil || !uri.IsAbs() {
				return nil, rest.Invalid("uris must hold absolute URIs, not %.80q.", text)
			}
			cert.URIs = append(cert.URIs, uri)
		}
		cert.DNSNames, cert.EmailAddresses = san.DNSNames, san.EmailAddresses
	}
	return cert, c.X509Config.apply(cert)
}

// apply sets the extensions that the parameters describe.
func (p *x509Parameters) apply(cert *x509.Certificate) error {
	if p == nil {
		p = &x509Parameters{}
	}
	if u := p.KeyUsage; u != nil {
		if u.Base != nil {
			for _, known := range baseUsages {
				if *known.member(u.Base) {
					cert.KeyUsage |= known.bit
				}
			}
		}
		if u.Extended != nil {
			for _, known := range extendedUsages {
				if *known.member(u.Extended) {
					cert.ExtKeyUsage = append(cert.ExtKeyUsage, known.usage)
				}
			}
		}
		for _, id := range u.Unknown {
			oid, err := id.oid()
			if err != nil {
				return err
			}
			cert.UnknownExtKeyUsage = append(cert.UnknownExtKeyUsage, oid)
		}
	}
	options := p.CAOptions
	if options == nil {
		options = &caOptions{IsCA: new(bool)}
	}
	if options.IsCA != nil {
		cert.BasicConstraintsValid, cert.IsCA = true, *options.IsCA
	}
	if length := options.MaxIssuerPathLength; length != nil {
		if *length < 0 || !cert.IsCA {
			return rest.Invalid("maxIssuerPathLength must be at least 0 and needs isCa.")
		}
		cert.MaxPathLen, cert.MaxPathLenZero = *length, *length == 0
	}
	for _, id := range p.PolicyIDs {
		oid, err := id.oid()
		if err != nil {
			return err
		}
		policy, err := x509.ParseOID(oid.String())
		if err != nil {
			return err
		}
		cert.Policies = append(cert.Policies, policy)
	}
	cert.OCSPServer = p.OCSPServers
	if err := checkURLs(p.OCSPServers); err != nil {
		return err
	}
	if n := p.NameConstraints; n != nil {
		var err error
		if cert.PermittedIPRanges, err = ranges(n.PermittedIPRanges); err != nil {
			return err
		}
		if cert.ExcludedIPRanges, err = ranges(n.ExcludedIPRanges); err != nil {
			return err
		}
		cert.PermittedDNSDomainsCritical = n.Critical
		cert.PermittedDNSDomains, cert.ExcludedDNSDomains = n.PermittedDNSNames, n.ExcludedDNSNames
		cert.PermittedEmailAddresses, cert.ExcludedEmailAddresses = n.PermittedEmailAddresses, n.ExcludedEmailAddresses
		cert.PermittedURIDomains, cert.ExcludedURIDomains = n.PermittedURIs, n.ExcludedURIs
	}
	seen := map[string]bool{}
	for _, x := range p.AdditionalExtensions {
		oid, err := x.ID.oid()
		if err != nil {
			return err
		}
		if seen[oid.String()] || slices.Contains(ownExtensions, oid.String()) {
			return rest.Invalid("additionalExtensions holds the extension %s twice, or it is one that another member describes.", oid)
		}
		seen[oid.String()] = true
		cert.ExtraExtensions = append(cert.ExtraExtensions, pkix.Extension{Id: oid, Critical: x.Critical, Value: x.Value})
	}
	return nil
}

func ranges(given []string) ([]*net.IPNet, error) {
	found := []*net.IPNet{}
	for _, text := range given {
		_, network, err := net.ParseCIDR(text)
		if err != nil {
			return nil, rest.Invalid("An IP range must be in CIDR notation, not %.80q.", text)
		}
		found = append(found, network)
	}
	return found, nil
}

const maxURLs = 10

func checkURLs(given []string) error {
	if len(given) > maxURLs {
		return rest.Invalid("The simulator takes at most %d URLs for one member.", maxURLs)
	}
	for _, text := range given {
		if u, err := url.Parse(text); err != nil || u.Host == "" || len(text) > 2048 {
			return rest.Invalid("%.80q is not a URL with a host.", text)
		}
	}
	return nil
}

// parameters describes the extensions of a certificate.
func parameters(cert *x509.Certificate) *x509Parameters {
	p, usage := &x509Parameters{}, &keyUsage{}
	for _, x := range cert.Extensions {
		switch id := x.Id.String(); {
		case id == "2.5.29.15":
			usage.Base = &baseKeyUsage{}
			for _, known := range baseUsages {
				*known.member(usage.Base) = cert.KeyUsage&known.bit != 0
			}
		case id == "2.5.29.37":
			usage.Extended = &extendedKeyUsage{}
			for _, known := range extendedUsages {
				*known.member(usage.Extended) = slices.Contains(cert.ExtKeyUsage, known.usage)
			}
			// crypto/x509 knows more usages by name than the API does, so the
			// others are read from the extension, which it has parsed before.
			var ids []asn1.ObjectIdentifier
			_, _ = asn1.Unmarshal(x.Value, &ids)
			for _, oid := range ids {
				if !slices.ContainsFunc(extendedUsages, func(known extendedUsage) bool { return known.usage.OID().EqualASN1OID(oid) }) {
					usage.Unknown = append(usage.Unknown, *readOID(oid))
				}
			}
		case id == "2.5.29.19":
			p.CAOptions = &caOptions{IsCA: &cert.IsCA}
			if cert.MaxPathLen > 0 || cert.MaxPathLenZero {
				p.CAOptions.MaxIssuerPathLength = &cert.MaxPathLen
			}
		case id == policiesOID:
			for _, oid := range cert.PolicyIdentifiers {
				p.PolicyIDs = append(p.PolicyIDs, *readOID(oid))
			}
		case id == constraintsOID:
			n := &nameConstraints{Critical: x.Critical, PermittedDNSNames: cert.PermittedDNSDomains, ExcludedDNSNames: cert.ExcludedDNSDomains,
				PermittedEmailAddresses: cert.PermittedEmailAddresses, ExcludedEmailAddresses: cert.ExcludedEmailAddresses,
				PermittedURIs: cert.PermittedURIDomains, ExcludedURIs: cert.ExcludedURIDomains}
			for _, network := range cert.PermittedIPRanges {
				n.PermittedIPRanges = append(n.PermittedIPRanges, network.String())
			}
			for _, network := range cert.ExcludedIPRanges {
				n.ExcludedIPRanges = append(n.ExcludedIPRanges, network.String())
			}
			p.NameConstraints = n
		case !slices.Contains(ownExtensions, id):
			p.AdditionalExtensions = append(p.AdditionalExtensions, extension{ID: *readOID(x.Id), Critical: x.Critical, Value: x.Value})
		}
	}
	p.OCSPServers = cert.OCSPServer
	if usage.Base != nil || usage.Extended != nil {
		p.KeyUsage = usage
	}
	return p
}

// describe is the config of which a certificate would be the result.
func describe(cert *x509.Certificate, sequence bool) *certificateConfig {
	c := &certificateConfig{X509Config: parameters(cert), SubjectConfig: subjectConfig{Subject: readSubject(cert.RawSubject, sequence)}}
	san := &subjectAltNames{DNSNames: cert.DNSNames, EmailAddresses: cert.EmailAddresses}
	for _, ip := range cert.IPAddresses {
		san.IPAddresses = append(san.IPAddresses, ip.String())
	}
	for _, uri := range cert.URIs {
		san.URIs = append(san.URIs, uri.String())
	}
	if len(san.DNSNames)+len(san.EmailAddresses)+len(san.IPAddresses)+len(san.URIs) > 0 {
		c.SubjectConfig.SubjectAltName = san
	}
	return c
}

// description is the certificateDescription of the API.
func description(cert *x509.Certificate) any {
	c := describe(cert, false)
	print, body := sha256.Sum256(cert.Raw), sha256.Sum256(cert.RawTBSCertificate)
	reply := map[string]any{
		"subjectDescription": map[string]any{
			"subject": c.SubjectConfig.Subject, "subjectAltName": c.SubjectConfig.SubjectAltName, "hexSerialNumber": serial(cert),
			"notBeforeTime": rest.Time{Time: cert.NotBefore}, "notAfterTime": rest.Time{Time: cert.NotAfter},
			// A time.Duration has no room for a root of another tool that never expires.
			"lifetime": fmt.Sprintf("%ds", cert.NotAfter.Unix()-cert.NotBefore.Unix()+1),
		},
		"x509Description":      c.X509Config,
		"publicKey":            publicKey{Format: "PEM", Key: pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: cert.RawSubjectPublicKeyInfo})},
		"subjectKeyId":         map[string]any{"keyId": hex.EncodeToString(cert.SubjectKeyId)},
		"certFingerprint":      map[string]any{"sha256Hash": hex.EncodeToString(print[:])},
		"tbsCertificateDigest": hex.EncodeToString(body[:]),
	}
	if len(cert.AuthorityKeyId) > 0 {
		reply["authorityKeyId"] = map[string]any{"keyId": hex.EncodeToString(cert.AuthorityKeyId)}
	}
	if len(cert.CRLDistributionPoints) > 0 {
		reply["crlDistributionPoints"] = cert.CRLDistributionPoints
	}
	if len(cert.IssuingCertificateURL) > 0 {
		reply["aiaIssuingCertificateUrls"] = cert.IssuingCertificateURL
	}
	return reply
}

const emptySubject = 2 // bytes of a name without parts

// emptyName is true for a certificate that names nobody.
func emptyName(cert *x509.Certificate) bool {
	return len(cert.RawSubject) <= emptySubject && len(cert.DNSNames)+len(cert.EmailAddresses)+len(cert.IPAddresses)+len(cert.URIs) == 0
}

func serial(cert *x509.Certificate) string { return hex.EncodeToString(cert.SerialNumber.Bytes()) }

func encodePEM(cert *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}))
}

func encodeChain(chain []*x509.Certificate) []string {
	texts := []string{}
	for _, cert := range chain {
		texts = append(texts, encodePEM(cert))
	}
	return texts
}

// decodePEM reads a text that is one block of one of these types.
func decodePEM(text []byte, types ...string) (*pem.Block, error) {
	block, more := pem.Decode(text)
	if block == nil || len(bytes.TrimSpace(more)) > 0 || !slices.Contains(types, block.Type) {
		return nil, rest.Invalid("The value must be one PEM block of the type %s.", strings.Join(types, " or "))
	}
	return block, nil
}

func decodeCertificate(text string) (*x509.Certificate, error) {
	block, err := decodePEM([]byte(text), "CERTIFICATE")
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, rest.Invalid("The certificate cannot be read: %v.", err)
	}
	// The time to check a signature grows with the size of the key.
	if err := checkKey(cert.PublicKey, nil); err != nil {
		return nil, err
	}
	return cert, checkConstraints(cert)
}

// checkWhole refuses the extensions of a signing request of which the certificate
// would silently not have a part, because crypto/x509 or the API has no place for
// it.
func checkWhole(cert *x509.Certificate) error {
	for _, x := range cert.Extensions {
		var items []asn1.RawValue
		switch x.Id.String() {
		case issuerNamesOID, crlsOID:
			return errURLs
		case accessOID:
			if _, err := asn1.Unmarshal(x.Value, &items); err != nil || len(items) != len(cert.OCSPServer) {
				return errURLs
			}
		case namesOID:
			if _, err := asn1.Unmarshal(x.Value, &items); err != nil || len(items) != len(cert.DNSNames)+len(cert.EmailAddresses)+len(cert.IPAddresses)+len(cert.URIs) {
				return rest.Invalid("The simulator takes DNS names, e-mail addresses, IP addresses and URIs as subject alternative names.")
			}
		case policiesOID:
			if _, err := asn1.Unmarshal(x.Value, &items); err != nil || len(items) != len(cert.PolicyIdentifiers) || !single(items) {
				return rest.Invalid("A policy of a signing request must be an ID without qualifiers, with numbers of at most 31 bits.")
			}
		}
	}
	return checkConstraints(cert)
}

var errURLs = rest.Invalid("A signing request can ask for URLs of OCSP servers, but not for names of the issuer or for other URLs. userDefinedAccessUrls of the authority has those of its certificate and revocation lists.")

// single is true for sequences with one part each.
func single(items []asn1.RawValue) bool {
	return !slices.ContainsFunc(items, func(item asn1.RawValue) bool {
		more, err := asn1.Unmarshal(item.Bytes, &asn1.RawValue{})
		return err != nil || len(more) > 0
	})
}

// checkConstraints refuses name constraints that crypto/x509 skips: a copy of the
// certificate would not have them, and nothing would hold to them.
func checkConstraints(cert *x509.Certificate) error {
	for _, x := range cert.Extensions {
		if x.Id.String() != constraintsOID {
			continue
		}
		var given struct {
			Permitted []asn1.RawValue `asn1:"optional,tag:0"`
			Excluded  []asn1.RawValue `asn1:"optional,tag:1"`
		}
		_, err := asn1.Unmarshal(x.Value, &given)
		all := append(given.Permitted, given.Excluded...)
		read := len(cert.PermittedDNSDomains) + len(cert.ExcludedDNSDomains) + len(cert.PermittedIPRanges) + len(cert.ExcludedIPRanges) +
			len(cert.PermittedEmailAddresses) + len(cert.ExcludedEmailAddresses) + len(cert.PermittedURIDomains) + len(cert.ExcludedURIDomains)
		// After the name of a subtree there can be distances, which are skipped too.
		if err != nil || len(all) != read || !single(all) {
			return rest.Invalid("The simulator takes DNS names, IP addresses, e-mail addresses and URIs as name constraints.")
		}
	}
	return nil
}

const requestBlock, oldRequestBlock = "CERTIFICATE REQUEST", "NEW CERTIFICATE REQUEST"

// decodeRequest reads a signing request, of which the signature shows that its
// author has the private key.
func decodeRequest(text []byte) (*x509.CertificateRequest, error) {
	block, err := decodePEM(text, requestBlock, oldRequestBlock)
	if err != nil {
		return nil, err
	}
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err == nil {
		err = checkKey(request.PublicKey, nil)
	}
	if err == nil {
		err = request.CheckSignature()
	}
	var refusal *rest.Error
	if err != nil && !errors.As(err, &refusal) {
		err = rest.Invalid("The certificate signing request is not valid: %v.", err)
	}
	return request, err
}

// key reads the public key of a config. It can also be in a signing request.
func (p *publicKey) key() (crypto.PublicKey, error) {
	if p == nil || p.Format != "PEM" || len(p.Key) > maxPublicBytes {
		return nil, rest.Invalid("config.publicKey must have the format PEM and a key of at most %d bytes.", maxPublicBytes)
	}
	block, err := decodePEM(p.Key, "PUBLIC KEY", "RSA PUBLIC KEY", requestBlock, oldRequestBlock)
	if err != nil {
		return nil, err
	}
	var key crypto.PublicKey
	switch block.Type {
	case "PUBLIC KEY":
		key, err = x509.ParsePKIXPublicKey(block.Bytes)
	case "RSA PUBLIC KEY":
		key, err = x509.ParsePKCS1PublicKey(block.Bytes)
	default:
		var request *x509.CertificateRequest
		if request, err = x509.ParseCertificateRequest(block.Bytes); err == nil {
			key = request.PublicKey
		}
	}
	if err != nil {
		return nil, rest.Invalid("The public key cannot be read: %v.", err)
	}
	return key, checkKey(key, nil)
}

// checkKey refuses a key that is none of the allowed ones. Without them any key
// goes that the API documents.
func checkKey(key crypto.PublicKey, allowed []allowedKeyType) error {
	bits, curve := 0, ""
	switch key := key.(type) {
	case *rsa.PublicKey:
		bits = key.N.BitLen()
	case *ecdsa.PublicKey:
		curve = map[string]string{"P-256": "ECDSA_P256", "P-384": "ECDSA_P384"}[key.Curve.Params().Name]
	case ed25519.PublicKey:
		curve = "EDDSA_25519"
	}
	if curve == "" && (bits < minRSABits || bits > maxRSABits) {
		return rest.Invalid("A key must be RSA with %d to %d bits, ECDSA on P-256 or P-384, or Ed25519.", minRSABits, maxRSABits)
	}
	for _, a := range allowed {
		if a.RSA != nil && bits > 0 && bits >= int(a.RSA.Min) && (a.RSA.Max == 0 || bits <= int(a.RSA.Max)) {
			return nil
		}
		if a.EC != nil && curve != "" && (a.EC.Algorithm == "" || string(a.EC.Algorithm) == curve) {
			return nil
		}
	}
	if len(allowed) > 0 {
		return rest.Invalid("The issuance policy of the pool does not allow this type of key.")
	}
	return nil
}

// keyID is the key identifier of RFC 5280, method 1.
func keyID(key crypto.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		return nil, err
	}
	var info struct {
		Algorithm pkix.AlgorithmIdentifier
		Key       asn1.BitString
	}
	if _, err := asn1.Unmarshal(der, &info); err != nil {
		return nil, err
	}
	id := sha1.Sum(info.Key.RightAlign())
	return id[:], nil
}

// sign makes a certificate from the template. The parent is its issuer.
func sign(template, parent *x509.Certificate, key crypto.PublicKey, issuer crypto.Signer) (*x509.Certificate, error) {
	der, err := x509.CreateCertificate(rand.Reader, template, parent, key, issuer)
	if err != nil {
		return nil, rest.Invalid("The certificate cannot be made: %v.", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, rest.Invalid("The certificate would not be valid: %v.", err)
	}
	return cert, nil
}

// sample signs the template with a key that nobody keeps, because crypto/x509
// reads and writes most extensions only in certificates.
func sample(template *x509.Certificate) (*x509.Certificate, error) {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	template.SerialNumber = big.NewInt(1)
	return sign(template, template, public, private)
}

// verify checks a certificate as a client would that trusts the last one of the
// chain of issuers: signatures, validity in whole seconds, path length and name
// constraints.
func verify(cert *x509.Certificate, chain []*x509.Certificate, now time.Time) error {
	roots, others := x509.NewCertPool(), x509.NewCertPool()
	for i, issuer := range chain {
		// An owner may set critical extensions that this package does not know. Name
		// constraints are not among them: checkConstraints refused those.
		known := *issuer
		known.UnhandledCriticalExtensions = nil
		if i == len(chain)-1 {
			roots.AddCert(&known)
		} else {
			others.AddCert(&known)
		}
	}
	for i, issuer := range chain {
		// crypto/x509 checks the length only of a path that goes on below cert.
		if cert.IsCA && issuer.MaxPathLen >= 0 && issuer.MaxPathLen <= i {
			return rest.Invalid("The certificate would not be valid under its issuer: maxIssuerPathLength of an authority above it is %d.", issuer.MaxPathLen)
		}
	}
	leaf := *cert
	leaf.UnhandledCriticalExtensions = nil
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: others, CurrentTime: now.Truncate(time.Second), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return rest.Invalid("The certificate would not be valid under its issuer: %v.", err)
	}
	return nil
}
