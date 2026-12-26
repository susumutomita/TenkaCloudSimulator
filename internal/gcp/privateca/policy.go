package privateca

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// The messages have the output-only members too, as values that are not read: a
// client may send a resource back as it got it.
type caPool struct {
	Name              any                `json:"name,omitempty"`
	Tier              tier               `json:"tier,omitempty"`
	IssuancePolicy    *issuancePolicy    `json:"issuancePolicy,omitempty"`
	PublishingOptions *publishingOptions `json:"publishingOptions,omitempty"`
	Labels            rest.Labels        `json:"labels,omitempty"`
}

type publishingOptions struct {
	PublishCACert  bool           `json:"publishCaCert,omitempty"`
	PublishCRL     bool           `json:"publishCrl,omitempty"`
	EncodingFormat encodingFormat `json:"encodingFormat,omitempty"`
}

type issuancePolicy struct {
	AllowedKeyTypes      []allowedKeyType      `json:"allowedKeyTypes,omitempty"`
	MaximumLifetime      *rest.Duration        `json:"maximumLifetime,omitempty"`
	BackdateDuration     *rest.Duration        `json:"backdateDuration,omitempty"`
	RequestedNotBefore   bool                  `json:"allowRequesterSpecifiedNotBeforeTime,omitempty"`
	AllowedIssuanceModes *issuanceModes        `json:"allowedIssuanceModes,omitempty"`
	BaselineValues       *x509Parameters       `json:"baselineValues,omitempty"`
	IdentityConstraints  *identityConstraints  `json:"identityConstraints,omitempty"`
	PassthroughExtension *extensionConstraints `json:"passthroughExtensions,omitempty"`
}

type allowedKeyType struct {
	RSA *rsaKeyType `json:"rsa,omitempty"`
	EC  *ecKeyType  `json:"ellipticCurve,omitempty"`
}

type rsaKeyType struct {
	Min jsonwire.Int64 `json:"minModulusSize,omitempty"`
	Max jsonwire.Int64 `json:"maxModulusSize,omitempty"`
}

type ecKeyType struct {
	Algorithm ecAlgorithm `json:"signatureAlgorithm,omitempty"`
}

type issuanceModes struct {
	CSR    bool `json:"allowCsrBasedIssuance,omitempty"`
	Config bool `json:"allowConfigBasedIssuance,omitempty"`
}

type identityConstraints struct {
	Subject         bool `json:"allowSubjectPassthrough,omitempty"`
	SubjectAltNames bool `json:"allowSubjectAltNamesPassthrough,omitempty"`
}

type extensionConstraints struct {
	Known      []knownExtension `json:"knownExtensions,omitempty"`
	Additional []objectID       `json:"additionalExtensions,omitempty"`
}

type certificateTemplate struct {
	Name                 any                   `json:"name,omitempty"`
	Description          string                `json:"description,omitempty"`
	PredefinedValues     *x509Parameters       `json:"predefinedValues,omitempty"`
	IdentityConstraints  *identityConstraints  `json:"identityConstraints,omitempty"`
	PassthroughExtension *extensionConstraints `json:"passthroughExtensions,omitempty"`
	MaximumLifetime      *rest.Duration        `json:"maximumLifetime,omitempty"`
	Labels               rest.Labels           `json:"labels,omitempty"`
	CreateTime           any                   `json:"createTime,omitempty"`
	UpdateTime           any                   `json:"updateTime,omitempty"`
}

type (
	tier           string
	encodingFormat string
	ecAlgorithm    string
	knownExtension string
)

const enterprise, devops = "ENTERPRISE", "DEVOPS"

func (t *tier) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "tier", []string{"", enterprise, devops})
	*t = tier(name)
	return err
}

func (f *encodingFormat) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "encodingFormat", []string{"", "PEM", "DER"})
	*f = encodingFormat(name)
	return err
}

func (a *ecAlgorithm) UnmarshalJSON(raw []byte) error {
	const anyAlgorithm = "EC_SIGNATURE_ALGORITHM_UNSPECIFIED" // the default, which JSON leaves out
	name, err := rest.Enum(raw, "signatureAlgorithm", []string{anyAlgorithm, "ECDSA_P256", "ECDSA_P384", "EDDSA_25519"})
	if name == anyAlgorithm {
		name = ""
	}
	*a = ecAlgorithm(name)
	return err
}

const (
	basePart       = "BASE_KEY_USAGE"
	extendedPart   = "EXTENDED_KEY_USAGE"
	caPart         = "CA_OPTIONS"
	policyPart     = "POLICY_IDS"
	ocspPart       = "AIA_OCSP_SERVERS"
	constraintPart = "NAME_CONSTRAINTS"
)

func (k *knownExtension) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "knownExtensions", []string{"KNOWN_CERTIFICATE_EXTENSION_UNSPECIFIED", basePart, extendedPart, caPart, policyPart, ocspPart, constraintPart})
	*k = knownExtension(name)
	return err
}

// parts are the extensions that the parameters set, by the names that a policy
// has for them. Policies treat an extension as one unit.
func (p *x509Parameters) parts() map[string]any {
	parts := map[string]any{}
	if p == nil {
		return parts
	}
	if u := p.KeyUsage; u != nil {
		if u.Base != nil {
			parts[basePart] = u.Base
		}
		if u.Extended != nil || len(u.Unknown) > 0 {
			parts[extendedPart] = keyUsage{Extended: u.Extended, Unknown: u.Unknown}
		}
	}
	if p.CAOptions != nil {
		parts[caPart] = p.CAOptions
	}
	if len(p.PolicyIDs) > 0 {
		parts[policyPart] = p.PolicyIDs
	}
	if len(p.OCSPServers) > 0 {
		parts[ocspPart] = p.OCSPServers
	}
	if p.NameConstraints != nil {
		parts[constraintPart] = p.NameConstraints
	}
	for _, x := range p.AdditionalExtensions {
		if oid, err := x.ID.oid(); err == nil { // Another ID was refused before.
			parts[oid.String()] = x
		}
	}
	return parts
}

// assemble is the reverse of parts.
func assemble(parts map[string]any) *x509Parameters {
	p, usage := &x509Parameters{}, keyUsage{}
	for _, name := range slices.Sorted(maps.Keys(parts)) {
		switch part := parts[name].(type) {
		case *baseKeyUsage:
			usage.Base = part
		case keyUsage:
			usage.Extended, usage.Unknown = part.Extended, part.Unknown
		case *caOptions:
			p.CAOptions = part
		case []objectID:
			p.PolicyIDs = part
		case []string:
			p.OCSPServers = part
		case *nameConstraints:
			p.NameConstraints = part
		case extension:
			p.AdditionalExtensions = append(p.AdditionalExtensions, part)
		}
	}
	if usage.Base != nil || usage.Extended != nil || len(usage.Unknown) > 0 {
		p.KeyUsage = &usage
	}
	return p
}

// allows is true for each extension that is named, and for all without constraints.
func (c *extensionConstraints) allows(part string) bool {
	return c == nil || slices.Contains(c.Known, knownExtension(part)) || slices.ContainsFunc(c.Additional, func(id objectID) bool {
		oid, err := id.oid()
		return err == nil && oid.String() == part
	})
}

// apply gives the extensions of a certificate: what the request asks for as far
// as both policies let it pass, and the values that the policies set.
func (p *issuancePolicy) apply(asked *x509Parameters, t *certificateTemplate) (*x509Parameters, error) {
	type policy struct {
		values map[string]any
		pass   *extensionConstraints
	}
	policies := []policy{{p.BaselineValues.parts(), p.PassthroughExtension}, {t.PredefinedValues.parts(), t.PassthroughExtension}}
	result := asked.parts()
	for _, policy := range policies {
		maps.DeleteFunc(result, func(name string, _ any) bool { return !policy.pass.allows(name) })
	}
	for i, policy := range policies {
		other := policies[1-i]
		for name, value := range policy.values {
			if _, both := other.values[name]; both || !other.pass.allows(name) {
				return nil, rest.Invalid("The issuance policy of the pool and the certificate template conflict: both set the extension %s, or one sets it and the other does not let it pass.", name)
			}
			result[name] = value
		}
	}
	return assemble(result), nil
}

func (c *identityConstraints) apply(asked *subjectConfig) {
	if c != nil && !c.Subject {
		asked.Subject = nil
	}
	if c != nil && !c.SubjectAltNames {
		asked.SubjectAltName = nil
	}
}

func (c *extensionConstraints) check() error {
	if c != nil {
		for _, id := range c.Additional {
			if _, err := id.oid(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *caPool) check() error {
	if p.Tier == "" {
		return rest.Invalid("The tier of a pool is required.")
	}
	if o := p.PublishingOptions; o != nil {
		if o.PublishCACert || o.EncodingFormat == "DER" {
			return rest.Invalid("The simulator publishes nothing at a URL, so publishCaCert must be false and encodingFormat PEM. With publishCrl the revocation lists are made for the methods of the API.")
		}
		if o.PublishCRL && p.Tier == devops {
			return rest.Invalid("A pool of the tier DEVOPS has no certificate revocation lists.")
		}
	}
	policy := p.IssuancePolicy
	if policy == nil {
		return nil
	}
	if policy.BackdateDuration != nil && (policy.RequestedNotBefore || time.Duration(*policy.BackdateDuration) > maxBackdate) {
		return rest.Invalid("backdateDuration must be at most 48 hours and cannot be used with allowRequesterSpecifiedNotBeforeTime.")
	}
	if policy.MaximumLifetime != nil && *policy.MaximumLifetime < rest.Duration(time.Second) {
		return rest.Invalid("maximumLifetime must be at least one second.")
	}
	for _, allowed := range policy.AllowedKeyTypes {
		if (allowed.RSA == nil) == (allowed.EC == nil) {
			return rest.Invalid("Each of allowedKeyTypes has either rsa or ellipticCurve.")
		}
	}
	return cmp.Or(policy.BaselineValues.check(), policy.PassthroughExtension.check())
}

func (t *certificateTemplate) check() error {
	if t.MaximumLifetime != nil && *t.MaximumLifetime < rest.Duration(time.Second) {
		return rest.Invalid("maximumLifetime must be at least one second.")
	}
	return cmp.Or(t.PredefinedValues.check(), t.PassthroughExtension.check())
}

// check refuses values that no certificate could have.
func (p *x509Parameters) check() error {
	if p == nil {
		return nil
	}
	cert, err := (&certificateConfig{X509Config: p}).certificate()
	if err == nil {
		_, err = sample(cert)
	}
	return err
}

// message is a pool or a template. mark sets what only the service writes.
type message interface {
	check() error
	mark(name, created, updated any)
}

func (p *caPool) mark(name, _, _ any) { p.Name = name }
func (t *certificateTemplate) mark(name, created, updated any) {
	t.Name, t.CreateTime, t.UpdateTime = name, created, updated
}

// kind is one of the two resources that only hold what a caller sets.
type kind struct {
	collection, parameter, message string
	most                           int
	fields                         []string // that patch changes
	empty                          func() message
}

var (
	poolKind = kind{"caPools", "caPoolId", "CaPool", maxPools, []string{"issuancePolicy", "publishingOptions", "labels"}, func() message { return &caPool{} }}

	templateKind = kind{"certificateTemplates", "certificateTemplateId", "CertificateTemplate", maxTemplates,
		[]string{"description", "predefinedValues", "identityConstraints", "passthroughExtensions", "maximumLifetime", "labels"}, func() message { return &certificateTemplate{} }}
)

func (e *Engine) reply(k kind, d document) (message, error) {
	m := k.empty()
	err := json.Unmarshal(d.spec, m)
	m.mark(e.name("locations", d.location, k.collection, d.id), at(d.created), at(d.updated))
	return m, err
}

func (e *Engine) create(k kind) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (any, error) {
		id, err := newID(q, k.parameter)
		if err != nil {
			return nil, err
		}
		in := k.empty()
		if err := q.Decode(k.message, unsupported, in); err != nil {
			return nil, err
		}
		in.mark(nil, nil, nil)
		if err := in.check(); err != nil {
			return nil, err
		}
		return e.operate(q, "create", func(tx *sql.Tx) (string, any, error) {
			d, err := e.insertDocument(tx, k, q.IDs[0], id, in, q.Now)
			if err != nil {
				return "", nil, err
			}
			reply, err := e.reply(k, d)
			return e.name("locations", q.IDs[0], k.collection, id), reply, err
		})
	}
}

func (e *Engine) get(k kind) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (reply any, err error) {
		err = e.transact(q.Context, func(tx *sql.Tx) error {
			d, err := e.document(tx, k, q.IDs[0], q.IDs[1])
			if err == nil {
				reply, err = e.reply(k, d)
			}
			return err
		})
		return reply, err
	}
}

func (e *Engine) list(k kind) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (any, error) {
		type item struct {
			id    string
			reply message
		}
		all := []item{}
		err := e.transact(q.Context, func(tx *sql.Tx) error {
			found, err := e.readDocuments(tx, k, "AND location=? ORDER BY id", q.IDs[0])
			if err != nil {
				return err
			}
			for _, d := range found {
				m, err := e.reply(k, d)
				if err != nil {
					return err
				}
				all = append(all, item{d.id, m})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return listOf(q, k.collection, all, func(i item) string { return i.id }, func(i item) (any, error) { return i.reply, nil })
	}
}

func (e *Engine) patch(k kind) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (any, error) {
		in := k.empty()
		if err := q.Decode(k.message, unsupported, in); err != nil {
			return nil, err
		}
		return e.operate(q, "update", func(tx *sql.Tx) (string, any, error) {
			d, err := e.document(tx, k, q.IDs[0], q.IDs[1])
			if err != nil {
				return "", nil, err
			}
			next := k.empty()
			if err := rest.Merge(q.Query.Get("updateMask"), k.fields, json.RawMessage(d.spec), in, next); err != nil {
				return "", nil, err
			}
			if err := next.check(); err != nil {
				return "", nil, err
			}
			if d.spec, err = json.Marshal(next); err != nil {
				return "", nil, err
			}
			d.updated = q.Now.UnixMicro()
			if _, err := tx.Exec("UPDATE gcp_ca_documents SET spec=?, updated=? WHERE seq=?", string(d.spec), d.updated, d.seq); err != nil {
				return "", nil, err
			}
			reply, err := e.reply(k, d)
			return e.name("locations", d.location, k.collection, d.id), reply, err
		})
	}
}

func (e *Engine) remove(k kind) func(*rest.Request) (any, error) {
	return func(q *rest.Request) (any, error) {
		// Nothing in the simulator depends on a pool or a template.
		if _, err := flag(q, "ignoreDependentResources"); err != nil {
			return nil, err
		}
		return e.operate(q, "delete", func(tx *sql.Tx) (string, any, error) {
			d, err := e.document(tx, k, q.IDs[0], q.IDs[1])
			if err != nil {
				return "", nil, err
			}
			name := e.name("locations", d.location, k.collection, d.id)
			inside, err := e.readAuthorities(tx, "AND d.seq=? LIMIT 1", d.seq)
			if err != nil {
				return "", nil, err
			}
			if len(inside) > 0 {
				return "", nil, rest.FailedPrecondition("The pool %s has certificate authorities, or deleted ones in their grace period.", name)
			}
			_, err = tx.Exec("DELETE FROM gcp_ca_documents WHERE seq=?", d.seq)
			return name, nil, err
		})
	}
}
