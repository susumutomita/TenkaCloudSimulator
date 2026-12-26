package privateca

import (
	"crypto"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/jsonwire"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

type issued struct {
	Name        any                `json:"name,omitempty"`
	Authority   any                `json:"issuerCertificateAuthority,omitempty"`
	Config      *certificateConfig `json:"config,omitempty"`
	Request     string             `json:"pemCsr,omitempty"`
	Template    string             `json:"certificateTemplate,omitempty"`
	Lifetime    *rest.Duration     `json:"lifetime,omitempty"`
	SubjectMode subjectMode        `json:"subjectMode,omitempty"`
	NotBefore   *rest.Time         `json:"requestedNotBeforeTime,omitempty"`
	Labels      rest.Labels        `json:"labels,omitempty"`
	PEM         any                `json:"pemCertificate,omitempty"`
	Chain       any                `json:"pemCertificateChain,omitempty"`
	Description any                `json:"certificateDescription,omitempty"`
	Revocation  any                `json:"revocationDetails,omitempty"`
	CreateTime  any                `json:"createTime,omitempty"`
	UpdateTime  any                `json:"updateTime,omitempty"`
}

type subjectMode string

func (m *subjectMode) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "subjectMode", []string{"", "DEFAULT", "REFLECTED_SPIFFE", "RDN_SEQUENCE"})
	if name == "REFLECTED_SPIFFE" {
		return jsonwire.Refusal("subjectMode REFLECTED_SPIFFE needs the identity of a workload, which the simulator does not have.")
	}
	*m = subjectMode(name)
	return err
}

func (c *issued) clean() {
	c.Name, c.Authority, c.PEM, c.Chain, c.Description, c.Revocation, c.CreateTime, c.UpdateTime = nil, nil, nil, nil, nil, nil, nil, nil
}

// asked reads the names, the extensions and the key that a request is for.
func (c *issued) asked() (certificateConfig, crypto.PublicKey, error) {
	if (c.Config == nil) == (c.Request == "") {
		return certificateConfig{}, nil, rest.Invalid("A certificate needs either config or pemCsr.")
	}
	if c.Config != nil {
		// Before the policies: they read the extensions by ID, which loses a wrong or repeated one.
		if err := c.Config.X509Config.check(); err != nil {
			return certificateConfig{}, nil, err
		}
		key, err := c.Config.PublicKey.key()
		return *c.Config, key, err
	}
	request, err := decodeRequest([]byte(c.Request))
	if err != nil {
		return certificateConfig{}, nil, err
	}
	cert, err := sample(&x509.Certificate{RawSubject: request.RawSubject, ExtraExtensions: request.Extensions})
	if err != nil {
		return certificateConfig{}, nil, err
	}
	if err := checkWhole(cert); err != nil {
		return certificateConfig{}, nil, err
	}
	config := *describe(cert, c.SubjectMode == "RDN_SEQUENCE")
	if s := config.SubjectConfig.Subject; s != nil && s.Sequence != nil && c.SubjectMode != "RDN_SEQUENCE" {
		return config, nil, rest.Invalid("Only the subjectMode RDN_SEQUENCE keeps a subject that has a part twice, or one of another type than those of the message Subject.")
	}
	return config, request.PublicKey, nil
}

// template applies the rules of the pool and of the template to a request.
func (c *issued) template(config certificateConfig, key crypto.PublicKey, policy *issuancePolicy, t *certificateTemplate) (*x509.Certificate, error) {
	if modes := policy.AllowedIssuanceModes; modes != nil && (c.Config != nil && !modes.Config || c.Config == nil && !modes.CSR) {
		return nil, rest.Invalid("The issuance policy of the pool does not allow this kind of request.")
	}
	if err := checkKey(key, policy.AllowedKeyTypes); err != nil {
		return nil, err
	}
	policy.IdentityConstraints.apply(&config.SubjectConfig)
	t.IdentityConstraints.apply(&config.SubjectConfig)
	var err error
	if config.X509Config, err = policy.apply(config.X509Config, t); err != nil {
		return nil, err
	}
	cert, err := config.certificate()
	if err != nil {
		return nil, err
	}
	if emptyName(cert) {
		return nil, rest.Invalid("The certificate would have no subject and no subject alternative name.")
	}
	cert.SubjectKeyId, err = keyID(key)
	return cert, err
}

// period sets the validity: what was asked for, cut to the policies and to the
// lives of the issuers.
func (c *issued) period(cert *x509.Certificate, policy *issuancePolicy, t *certificateTemplate, chain []*x509.Certificate, now time.Time) error {
	lifetime := *c.Lifetime
	for _, most := range []*rest.Duration{policy.MaximumLifetime, t.MaximumLifetime} {
		if most != nil {
			lifetime = min(lifetime, *most)
		}
	}
	cert.NotBefore = now
	if policy.BackdateDuration != nil {
		cert.NotBefore = now.Add(-time.Duration(*policy.BackdateDuration))
	}
	if c.NotBefore != nil {
		if !policy.RequestedNotBefore {
			return rest.Invalid("The issuance policy of the pool does not allow requestedNotBeforeTime.")
		}
		if c.NotBefore.After(now) || c.NotBefore.Before(now.Add(-maxBackdate)) || c.NotBefore.Before(chain[0].NotBefore) {
			return rest.Invalid("requestedNotBeforeTime must be in the last 48 hours and in the life of the certificate authority.")
		}
		cert.NotBefore = c.NotBefore.Time
	}
	cert.NotBefore = cert.NotBefore.UTC().Truncate(time.Second)
	cert.NotAfter = cert.NotBefore.Add(time.Duration(lifetime) - time.Second)
	for _, issuer := range chain {
		if issuer.NotAfter.Before(cert.NotAfter) {
			cert.NotAfter = issuer.NotAfter
		}
	}
	return nil
}

// certificate is a stored certificate.
type certificate struct {
	seq              int64
	id, authority    string
	spec             issued
	cert             *x509.Certificate
	chain            []*x509.Certificate // of its issuers
	created, updated int64
	revoked          sql.NullInt64
	reason           sql.NullString
	parse            func(*certificate) error // sets spec, cert and chain
}

func (e *Engine) createCertificate(q *rest.Request) (any, error) {
	only, err := flag(q, "validateOnly")
	if err != nil {
		return nil, err
	}
	var in issued
	if err := q.Decode("Certificate", unsupported, &in); err != nil {
		return nil, err
	}
	in.clean()
	if in.Lifetime == nil || *in.Lifetime < rest.Duration(time.Second) {
		return nil, rest.Invalid("lifetime must be at least one second.")
	}
	config, key, err := in.asked()
	if err != nil {
		return nil, err
	}
	var reply any
	err = e.transact(q.Context, func(tx *sql.Tx) error {
		d, err := e.document(tx, poolKind, q.IDs[0], q.IDs[1])
		if err != nil {
			return err
		}
		var pool caPool
		if err := json.Unmarshal(d.spec, &pool); err != nil {
			return err
		}
		policy, t := &issuancePolicy{}, &certificateTemplate{}
		if pool.IssuancePolicy != nil {
			policy = pool.IssuancePolicy
		}
		if in.Template != "" {
			ids, ours := e.ids(in.Template, "locations", "certificateTemplates")
			if !ours || ids[0] != q.IDs[0] {
				return rest.Invalid("certificateTemplate must be the name of a template of this project and location.")
			}
			used, err := e.document(tx, templateKind, ids[0], ids[1])
			if err != nil {
				return err
			}
			if err := json.Unmarshal(used.spec, t); err != nil {
				return err
			}
		}
		a, err := e.issuer(tx, q)
		if err != nil {
			return err
		}
		id := ""
		if pool.Tier == enterprise && !only {
			if id, err = e.freeID(tx, q, d.seq); err != nil {
				return err
			}
		}
		template, err := in.template(config, key, policy, t)
		if err != nil {
			return err
		}
		if err := in.period(template, policy, t, a.chain, q.Now); err != nil {
			return err
		}
		template.SerialNumber, template.SignatureAlgorithm, template.AuthorityKeyId = newSerial(), signAlgorithms[a.spec.KeySpec.Algorithm].signature, a.chain[0].SubjectKeyId
		if urls := a.spec.URLs; urls != nil {
			template.IssuingCertificateURL, template.CRLDistributionPoints = urls.Issuers, urls.CRLs
		}
		signer, err := a.signer(tx)
		if err != nil {
			return err
		}
		cert, err := sign(template, a.chain[0], key, signer)
		if err != nil {
			return err
		}
		if err := verify(cert, a.chain, q.Now); err != nil {
			return err
		}
		c := certificate{id: id, authority: a.id, spec: in, cert: cert, chain: a.chain, created: q.Now.UnixMicro(), updated: q.Now.UnixMicro()}
		answer := e.certificateReply(q.IDs, c)
		reply = answer
		if only {
			answer.PEM = nil
			return nil
		}
		a.issued++
		if err := a.save(tx); err != nil || id == "" {
			return err
		}
		return e.keep(tx, a, c)
	})
	return reply, err
}

// issuer is the authority that the request names, or the enabled one of the pool
// that has issued the least. An expired authority issues nothing, so it is only
// the choice when all of them expired, and then signing says so.
func (e *Engine) issuer(tx *sql.Tx, q *rest.Request) (authority, error) {
	if q.Query.Has("issuingCertificateAuthorityId") {
		id, err := newID(q, "issuingCertificateAuthorityId")
		if err != nil {
			return authority{}, err
		}
		a, err := e.authority(tx, []string{q.IDs[0], q.IDs[1], id})
		if err != nil {
			return a, err
		}
		return a, a.in("issues nothing", enabled, staged)
	}
	found, err := e.readAuthorities(tx, "AND d.location=? AND d.id=? AND a.state='ENABLED' ORDER BY a.issued, a.seq", q.IDs[0], q.IDs[1])
	if err != nil {
		return authority{}, err
	}
	if len(found) == 0 {
		return authority{}, rest.FailedPrecondition("The pool %s has no certificate authority in the state ENABLED.", q.IDs[1])
	}
	valid := slices.IndexFunc(found, func(a authority) bool {
		return !slices.ContainsFunc(a.chain, func(cert *x509.Certificate) bool { return q.Now.After(cert.NotAfter) })
	})
	return found[max(valid, 0)], nil
}

func (e *Engine) freeID(tx *sql.Tx, q *rest.Request, pool int64) (string, error) {
	id, err := newID(q, "certificateId")
	if err != nil {
		return "", err
	}
	var same int
	if err := tx.QueryRow("SELECT count(*) FROM gcp_ca_certificates WHERE pool=? AND id=?", pool, id).Scan(&same); err != nil {
		return "", err
	}
	if same > 0 {
		return "", rest.Exists("Resource '%s' already exists.", e.certificateName(q.IDs[0], q.IDs[1], id))
	}
	return id, nil
}

func (e *Engine) certificateName(location, pool, id string) string {
	return e.name("locations", location, "caPools", pool, "certificates", id)
}

// room makes sure that a new or changed certificate with this specification fits
// next to the others. When it does not, the other ones that expired go.
func (c *certificate) room(tx *sql.Tx, spec []byte) error {
	for clean := false; ; clean = true {
		var count, size int
		if err := tx.QueryRow("SELECT count(*), coalesce(sum(length(CAST(spec AS BLOB))+length(certificate)), 0) FROM gcp_ca_certificates WHERE seq<>?", c.seq).Scan(&count, &size); err != nil {
			return err
		}
		if count < maxCertificates && size+len(spec)+len(c.cert.Raw) <= maxIssuedBytes {
			return nil
		}
		if clean {
			return rest.Exhausted("The simulator stores at most %d certificates that have not expired, with %d MiB. Delete a certificate authority first.", maxCertificates, maxIssuedBytes>>20)
		}
		if _, err := tx.Exec("DELETE FROM gcp_ca_certificates WHERE expires<=? AND seq<>?", c.updated, c.seq); err != nil {
			return err
		}
	}
}

// keep stores a certificate.
func (e *Engine) keep(tx *sql.Tx, a authority, c certificate) error {
	spec, err := json.Marshal(c.spec)
	if err != nil {
		return err
	}
	if err := c.room(tx, spec); err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO gcp_ca_certificates(authority, pool, id, serial, spec, certificate, created, updated, expires) VALUES(?,?,?,?,?,?,?,?,?)",
		a.seq, a.pool, c.id, serial(c.cert), string(spec), c.cert.Raw, c.created, c.updated, c.cert.NotAfter.UnixMicro())
	return err
}

func (e *Engine) certificateReply(ids []string, c certificate) *issued {
	reply := c.spec
	if c.id != "" {
		reply.Name = e.certificateName(ids[0], ids[1], c.id)
	}
	reply.Authority = e.authorityName(ids[0], ids[1], c.authority)
	reply.PEM, reply.Chain, reply.Description = encodePEM(c.cert), encodeChain(c.chain), description(c.cert)
	reply.CreateTime, reply.UpdateTime = at(c.created), at(c.updated)
	if c.revoked.Valid {
		reply.Revocation = map[string]any{"revocationState": c.reason.String, "revocationTime": at(c.revoked.Int64)}
	}
	return &reply
}

// readCertificates reads those of the pool in the path. The ones of a deleted
// authority do not show until it is back. The caller parses what it needs.
func (e *Engine) readCertificates(tx *sql.Tx, ids []string, where string, args ...any) ([]certificate, error) {
	d, err := e.document(tx, poolKind, ids[0], ids[1])
	if err != nil {
		return nil, err
	}
	var pool caPool
	if err := json.Unmarshal(d.spec, &pool); err != nil {
		return nil, err
	}
	if pool.Tier == devops {
		return nil, rest.FailedPrecondition("The certificates of a pool of the tier DEVOPS are not stored. They cannot be read, listed or revoked.")
	}
	rows, err := tx.Query(`SELECT c.seq, c.id, a.id, c.spec, c.certificate, a.chain, c.created, c.updated, c.revoked, c.reason
 FROM gcp_ca_certificates c JOIN gcp_ca_authorities a ON a.seq=c.authority WHERE c.pool=? AND a.state<>'DELETED' `+where, append([]any{d.seq}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	found := []certificate{}
	for rows.Next() {
		var c certificate
		var spec, cert, chain []byte
		if err := rows.Scan(&c.seq, &c.id, &c.authority, &spec, &cert, &chain, &c.created, &c.updated, &c.revoked, &c.reason); err != nil {
			return nil, err
		}
		c.parse = func(c *certificate) (err error) {
			if err = json.Unmarshal(spec, &c.spec); err != nil {
				return err
			}
			if c.cert, err = x509.ParseCertificate(cert); err != nil {
				return err
			}
			c.chain, err = x509.ParseCertificates(chain)
			return err
		}
		found = append(found, c)
	}
	return found, rows.Err()
}

func (e *Engine) certificate(tx *sql.Tx, ids []string) (certificate, error) {
	found, err := e.readCertificates(tx, ids, "AND c.id=?", ids[2])
	if err != nil {
		return certificate{}, err
	}
	if len(found) == 0 {
		return certificate{}, rest.NotFound("Resource '%s' was not found.", e.certificateName(ids[0], ids[1], ids[2]))
	}
	return found[0], found[0].parse(&found[0])
}

func (e *Engine) getCertificate(q *rest.Request) (any, error) {
	var reply any
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		c, err := e.certificate(tx, q.IDs)
		if err == nil {
			reply = e.certificateReply(q.IDs, c)
		}
		return err
	})
	return reply, err
}

func (e *Engine) listCertificates(q *rest.Request) (any, error) {
	var all []certificate
	err := e.transact(q.Context, func(tx *sql.Tx) (err error) {
		all, err = e.readCertificates(tx, q.IDs, "ORDER BY c.id")
		return err
	})
	if err != nil {
		return nil, err
	}
	return listOf(q, "certificates", all, func(c certificate) string { return c.id }, func(c certificate) (any, error) {
		err := c.parse(&c)
		if err != nil {
			return nil, err
		}
		return e.certificateReply(q.IDs, c), nil
	})
}

func (e *Engine) patchCertificate(q *rest.Request) (any, error) {
	var in issued
	if err := q.Decode("Certificate", unsupported, &in); err != nil {
		return nil, err
	}
	var reply any
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		c, err := e.certificate(tx, q.IDs)
		if err != nil {
			return err
		}
		var next issued
		if err := rest.Merge(q.Query.Get("updateMask"), []string{"labels"}, c.spec, in, &next); err != nil {
			return err
		}
		c.spec, c.updated = next, q.Now.UnixMicro()
		spec, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if err := c.room(tx, spec); err != nil {
			return err
		}
		reply = e.certificateReply(q.IDs, c)
		_, err = tx.Exec("UPDATE gcp_ca_certificates SET spec=?, updated=? WHERE seq=?", string(spec), c.updated, c.seq)
		return err
	})
	return reply, err
}
