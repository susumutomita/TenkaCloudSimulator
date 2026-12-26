package privateca

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"slices"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

type certificateAuthority struct {
	Name        any                `json:"name,omitempty"`
	Type        authorityType      `json:"type,omitempty"`
	Tier        any                `json:"tier,omitempty"`
	Config      *certificateConfig `json:"config,omitempty"`
	Lifetime    *rest.Duration     `json:"lifetime,omitempty"`
	KeySpec     keySpec            `json:"keySpec"`
	Subordinate *subordinateConfig `json:"subordinateConfig,omitempty"`
	State       any                `json:"state,omitempty"`
	Chain       any                `json:"pemCaCertificates,omitempty"`
	Description any                `json:"caCertificateDescriptions,omitempty"`
	URLs        *accessURLs        `json:"userDefinedAccessUrls,omitempty"`
	AccessURLs  any                `json:"accessUrls,omitempty"`
	CreateTime  any                `json:"createTime,omitempty"`
	UpdateTime  any                `json:"updateTime,omitempty"`
	DeleteTime  any                `json:"deleteTime,omitempty"`
	ExpireTime  any                `json:"expireTime,omitempty"`
	Labels      rest.Labels        `json:"labels,omitempty"`
}

type keySpec struct {
	Algorithm signAlgorithm `json:"algorithm"`
}

type subordinateConfig struct {
	Authority string       `json:"certificateAuthority,omitempty"`
	Chain     *issuerChain `json:"pemIssuerChain,omitempty"`
}

type issuerChain struct {
	Certificates []string `json:"pemCertificates"`
}

type accessURLs struct {
	Issuers []string `json:"aiaIssuingCertificateUrls,omitempty"`
	CRLs    []string `json:"crlAccessUrls,omitempty"`
}

type (
	authorityType string
	signAlgorithm string
)

const selfSigned, subordinate = "SELF_SIGNED", "SUBORDINATE"

const (
	enabled  = "ENABLED"
	disabled = "DISABLED"
	staged   = "STAGED"
	awaiting = "AWAITING_USER_ACTIVATION"
	deleted  = "DELETED"
)

func (t *authorityType) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "type", []string{"", selfSigned, subordinate})
	*t = authorityType(name)
	return err
}

func (a *signAlgorithm) UnmarshalJSON(raw []byte) error {
	name, err := rest.Enum(raw, "keySpec.algorithm", []string{"", "RSA_PSS_2048_SHA256", "RSA_PSS_3072_SHA256", "RSA_PSS_4096_SHA256", "EC_P256_SHA256", "EC_P384_SHA384", "RSA_PKCS1_2048_SHA256", "RSA_PKCS1_3072_SHA256", "RSA_PKCS1_4096_SHA256"})
	*a = signAlgorithm(name)
	return err
}

// signAlgorithms say the key of an authority, with a size for RSA or a curve,
// and how it signs.
var signAlgorithms = map[signAlgorithm]struct {
	bits      int
	curve     elliptic.Curve
	signature x509.SignatureAlgorithm
}{
	"RSA_PSS_2048_SHA256":   {2048, nil, x509.SHA256WithRSAPSS},
	"RSA_PSS_3072_SHA256":   {3072, nil, x509.SHA256WithRSAPSS},
	"RSA_PSS_4096_SHA256":   {4096, nil, x509.SHA256WithRSAPSS},
	"RSA_PKCS1_2048_SHA256": {2048, nil, x509.SHA256WithRSA},
	"RSA_PKCS1_3072_SHA256": {3072, nil, x509.SHA256WithRSA},
	"RSA_PKCS1_4096_SHA256": {4096, nil, x509.SHA256WithRSA},
	"EC_P256_SHA256":        {0, elliptic.P256(), x509.ECDSAWithSHA256},
	"EC_P384_SHA384":        {0, elliptic.P384(), x509.ECDSAWithSHA384},
}

func (e *Engine) generate(ctx context.Context, a signAlgorithm) (key crypto.Signer, err error) {
	known := signAlgorithms[a]
	if known.curve != nil {
		return ecdsa.GenerateKey(known.curve, rand.Reader)
	}
	err = e.line.Do(ctx, func() (err error) { key, err = rsaKey(known.bits); return err })
	return key, err
}

func rsaKey(bits int) (*rsa.PrivateKey, error) {
	if bits >= 2048 {
		return rsa.GenerateKey(rand.Reader, bits)
	}
	return nil, errors.New("the algorithm of an authority has no size for its key")
}

// clean removes what only the service writes.
func (c *certificateAuthority) clean() {
	c.Name, c.Tier, c.State, c.Chain, c.Description, c.AccessURLs = nil, nil, nil, nil, nil, nil
	c.CreateTime, c.UpdateTime, c.DeleteTime, c.ExpireTime = nil, nil, nil, nil
}

func (c *certificateAuthority) check() error {
	if c.Type == "" || c.KeySpec.Algorithm == "" || c.Config == nil || c.Lifetime == nil || *c.Lifetime < rest.Duration(time.Second) {
		return rest.Invalid("An authority needs type, config, keySpec.algorithm and a lifetime of at least one second.")
	}
	if c.Config.PublicKey != nil {
		return rest.Invalid("config.publicKey is not for an authority: the simulator makes the key that keySpec describes.")
	}
	return c.URLs.check()
}

func (u *accessURLs) check() error {
	if u == nil {
		return nil
	}
	if err := checkURLs(u.Issuers); err != nil {
		return err
	}
	return checkURLs(u.CRLs)
}

// template is the certificate that the authority asks for, without its key.
func (c *certificateAuthority) template() (*x509.Certificate, error) {
	cert, err := c.Config.certificate()
	if err != nil {
		return nil, err
	}
	if !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 || cert.KeyUsage&x509.KeyUsageCRLSign == 0 {
		return nil, rest.Invalid("config.x509Config of an authority needs caOptions.isCa, and certSign and crlSign in keyUsage.baseKeyUsage.")
	}
	if len(cert.RawSubject) <= emptySubject {
		return nil, rest.Invalid("An authority needs a subject.")
	}
	_, err = sample(cert)
	return cert, err
}

// request makes the signing request of a subordinate authority.
func request(template *x509.Certificate, signature x509.SignatureAlgorithm, key crypto.Signer) ([]byte, error) {
	asked, err := sample(template)
	if err != nil {
		return nil, err
	}
	extensions := slices.DeleteFunc(asked.Extensions, func(x pkixExtension) bool {
		return x.Id.String() == subjectKeyOID || x.Id.String() == authorityKeyOID
	})
	return x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{RawSubject: template.RawSubject, SignatureAlgorithm: signature, ExtraExtensions: extensions}, key)
}

func (e *Engine) createAuthority(q *rest.Request) (any, error) {
	id, err := newID(q, "certificateAuthorityId")
	if err != nil {
		return nil, err
	}
	var in certificateAuthority
	if err := q.Decode("CertificateAuthority", unsupported, &in); err != nil {
		return nil, err
	}
	in.clean()
	if err := in.check(); err != nil {
		return nil, err
	}
	if in.Subordinate != nil {
		return nil, rest.Invalid("subordinateConfig is set when the authority is activated.")
	}
	// All that can be refused is refused before a key is made.
	template, err := in.template()
	if err != nil {
		return nil, err
	}
	room := func(tx *sql.Tx) (int64, error) {
		pool, err := e.document(tx, poolKind, q.IDs[0], q.IDs[1])
		if err != nil {
			return 0, err
		}
		var same int
		if err := tx.QueryRow("SELECT count(*) FROM gcp_ca_authorities WHERE pool=? AND id=?", pool.seq, id).Scan(&same); err != nil {
			return 0, err
		}
		if same > 0 {
			return 0, rest.Exists("Resource '%s' already exists.", e.authorityName(q.IDs[0], q.IDs[1], id))
		}
		return pool.seq, e.room(tx, 1)
	}
	if err := e.transact(q.Context, func(tx *sql.Tx) error { _, err := room(tx); return err }); err != nil {
		return nil, err
	}
	key, err := e.generate(q.Context, in.KeySpec.Algorithm)
	if err != nil {
		return nil, err
	}
	signature := signAlgorithms[in.KeySpec.Algorithm].signature
	a := authority{location: q.IDs[0], poolID: q.IDs[1], id: id, state: staged, spec: in, created: q.Now.UnixMicro(), updated: q.Now.UnixMicro()}
	if in.Type == selfSigned {
		template.NotBefore = q.Now.UTC().Truncate(time.Second)
		template.NotAfter = template.NotBefore.Add(time.Duration(*in.Lifetime) - time.Second)
		template.SerialNumber, template.SignatureAlgorithm = newSerial(), signature
		if template.SubjectKeyId, err = keyID(key.Public()); err != nil {
			return nil, err
		}
		root, err := sign(template, template, key.Public(), key)
		if err != nil {
			return nil, err
		}
		a.chain = []*x509.Certificate{root}
	} else {
		if a.request, err = request(template, signature, key); err != nil {
			return nil, err
		}
		a.state, a.purgeAt = awaiting, sql.NullInt64{Int64: q.Now.Add(gracePeriod).UnixMicro(), Valid: true}
	}
	material, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return e.operate(q, "create", func(tx *sql.Tx) (string, any, error) {
		pool, err := room(tx)
		if err != nil {
			return "", nil, err
		}
		result, err := tx.Exec("INSERT INTO gcp_ca_authorities(pool, id, spec, state, created, updated, request) VALUES(?,?,'{}',?,?,?,?)", pool, id, a.state, a.created, a.updated, a.request)
		if err != nil {
			return "", nil, err
		}
		if a.seq, err = result.LastInsertId(); err != nil {
			return "", nil, err
		}
		if err := authorityKeys.Put(tx, a.seq, material); err != nil {
			return "", nil, err
		}
		return e.changed(tx, &a)
	})
}

// room refuses when there would be too many authorities. A deleted one takes the
// place of a live one only when it comes back.
func (e *Engine) room(tx *sql.Tx, more int) error {
	all, err := e.readAuthorities(tx, "")
	if err != nil {
		return err
	}
	live := 0
	for _, a := range all {
		if a.state != deleted {
			live++
		}
	}
	if live >= maxAuthorities || len(all)+more > 2*maxAuthorities {
		return rest.Exhausted("The simulator stores at most %d certificate authorities, and as many deleted ones in their grace period. Delete one with skipGracePeriod first.", maxAuthorities)
	}
	return nil
}

// changed stores an authority and is its reply.
func (e *Engine) changed(tx *sql.Tx, a *authority) (string, any, error) {
	if err := a.save(tx); err != nil {
		return "", nil, err
	}
	stored, err := e.authority(tx, []string{a.location, a.poolID, a.id})
	if err != nil {
		return "", nil, err
	}
	return e.authorityName(a.location, a.poolID, a.id), e.authorityReply(stored), nil
}

func (e *Engine) authorityReply(a authority) *certificateAuthority {
	reply := a.spec
	reply.Name, reply.Tier, reply.State = e.authorityName(a.location, a.poolID, a.id), a.tier, a.state
	reply.CreateTime, reply.UpdateTime = at(a.created), at(a.updated)
	if a.state == deleted {
		reply.DeleteTime, reply.ExpireTime = at(a.deleted.Int64), at(a.purgeAt.Int64)
	}
	if len(a.chain) > 0 {
		descriptions := []any{}
		for _, cert := range a.chain {
			descriptions = append(descriptions, description(cert))
		}
		reply.Chain, reply.Description = encodeChain(a.chain), descriptions
	}
	return &reply
}

func (e *Engine) getAuthority(q *rest.Request) (any, error) {
	var reply any
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		a, err := e.authority(tx, q.IDs)
		reply = e.authorityReply(a)
		return err
	})
	return reply, err
}

func (e *Engine) listAuthorities(q *rest.Request) (any, error) {
	all := []*certificateAuthority{}
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		if _, err := e.document(tx, poolKind, q.IDs[0], q.IDs[1]); err != nil {
			return err
		}
		found, err := e.readAuthorities(tx, "AND d.location=? AND d.id=? ORDER BY a.id", q.IDs[0], q.IDs[1])
		for _, a := range found {
			all = append(all, e.authorityReply(a))
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return rest.List(q, "certificateAuthorities", maxPage, all, func(a *certificateAuthority) string { return a.Name.(string) })
}

func (e *Engine) fetchRequest(q *rest.Request) (any, error) {
	var reply any
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		a, err := e.authority(tx, q.IDs)
		if err == nil {
			err = a.in("has no signing request", awaiting)
		}
		reply = map[string]any{"pemCsr": string(pem.EncodeToMemory(&pem.Block{Type: requestBlock, Bytes: a.request}))}
		return err
	})
	return reply, err
}

// in refuses when the authority is in another state than these.
func (a *authority) in(why string, states ...string) error {
	if slices.Contains(states, a.state) {
		return nil
	}
	return rest.FailedPrecondition("The certificate authority %s %s in the state %s.", a.id, why, a.state)
}

// change runs a change of the authority in the path, which must be in one of
// these states.
func (e *Engine) change(q *rest.Request, verb, why string, states []string, work func(*sql.Tx, *authority) error) (any, error) {
	return e.operate(q, verb, func(tx *sql.Tx) (string, any, error) {
		a, err := e.authority(tx, q.IDs)
		if err != nil {
			return "", nil, err
		}
		if err := a.in(why, states...); err != nil {
			return "", nil, err
		}
		if err := work(tx, &a); err != nil {
			return "", nil, err
		}
		a.updated = q.Now.UnixMicro()
		return e.changed(tx, &a)
	})
}

func (e *Engine) patchAuthority(q *rest.Request) (any, error) {
	var in certificateAuthority
	if err := q.Decode("CertificateAuthority", unsupported, &in); err != nil {
		return nil, err
	}
	in.clean()
	given, err := in.Subordinate.issuers()
	if err != nil {
		return nil, err
	}
	return e.change(q, "update", "cannot be updated", []string{enabled, staged}, func(tx *sql.Tx, a *authority) error {
		before, err := json.Marshal(a.spec.Subordinate)
		if err != nil {
			return err
		}
		var next certificateAuthority
		if err := rest.Merge(q.Query.Get("updateMask"), []string{"labels", "subordinateConfig", "userDefinedAccessUrls"}, a.spec, in, &next); err != nil {
			return err
		}
		if err := next.check(); err != nil {
			return err
		}
		after, err := json.Marshal(next.Subordinate)
		if err != nil {
			return err
		}
		a.spec = next
		if bytes.Equal(before, after) {
			return nil
		}
		if len(a.chain) < 2 {
			return rest.Invalid("Only a subordinate authority that was activated has a subordinateConfig to change.")
		}
		return e.link(tx, a, a.chain[0], given, q.Now)
	})
}

// issuers reads and checks the chain that a caller gives. That is done before a
// transaction, because all services share one connection.
func (c *subordinateConfig) issuers() ([]*x509.Certificate, error) {
	if c == nil || c.Chain == nil {
		return nil, nil
	}
	if len(c.Chain.Certificates) == 0 || len(c.Chain.Certificates) >= maxChain {
		return nil, errChain
	}
	chain := []*x509.Certificate{}
	for _, text := range c.Chain.Certificates {
		issuer, err := decodeCertificate(text)
		if err != nil {
			return nil, err
		}
		chain = append(chain, issuer)
	}
	for i, issuer := range chain {
		if err := issuedBy(issuer, chain[min(i+1, len(chain)-1)]); err != nil {
			return nil, err
		}
	}
	return chain, nil
}

var errChain = rest.Invalid("The chain of issuers needs 1 to %d certificates.", maxChain-1)

// issuedBy refuses an issuer that did not sign the certificate. Verify of
// crypto/x509 does not: it takes the certificates between as a set.
func issuedBy(cert, issuer *x509.Certificate) error {
	err := cert.CheckSignatureFrom(issuer)
	if err == nil && !bytes.Equal(cert.RawIssuer, issuer.RawSubject) {
		err = errors.New("the name of the issuer is another one")
	}
	if err != nil {
		return rest.Invalid("The chain of issuers must go from the issuer of the certificate to a self-signed authority: %v.", err)
	}
	return nil
}

// link puts the authority with this certificate under the issuers of its
// subordinateConfig. They are given if it has a chain.
func (e *Engine) link(tx *sql.Tx, a *authority, cert *x509.Certificate, given []*x509.Certificate, now time.Time) error {
	config, chain := a.spec.Subordinate, given
	if config == nil || (config.Authority == "") == (config.Chain == nil) {
		return rest.Invalid("subordinateConfig needs either certificateAuthority or pemIssuerChain.")
	}
	if config.Chain == nil {
		ids, ours := e.ids(config.Authority, "locations", "caPools", "certificateAuthorities")
		if !ours {
			return rest.Invalid("subordinateConfig.certificateAuthority must be the name of an authority of this project.")
		}
		issuer, err := e.authority(tx, ids)
		if err != nil {
			return err
		}
		if err := issuer.in("issues nothing", enabled, disabled, staged); err != nil {
			return err
		}
		chain = issuer.chain
	}
	if len(chain) == 0 || len(chain) >= maxChain {
		return errChain
	}
	if err := issuedBy(cert, chain[0]); err != nil {
		return err
	}
	if err := verify(cert, chain, now); err != nil {
		return err
	}
	a.chain = append([]*x509.Certificate{cert}, chain...)
	return nil
}

func (e *Engine) activateAuthority(q *rest.Request) (any, error) {
	var in struct {
		Certificate string             `json:"pemCaCertificate"`
		Subordinate *subordinateConfig `json:"subordinateConfig"`
	}
	if err := q.Decode("ActivateCertificateAuthorityRequest", unsupported, &in); err != nil {
		return nil, err
	}
	cert, err := decodeCertificate(in.Certificate)
	if err != nil {
		return nil, err
	}
	given, err := in.Subordinate.issuers()
	if err != nil {
		return nil, err
	}
	return e.change(q, "activate", "cannot be activated", []string{awaiting}, func(tx *sql.Tx, a *authority) error {
		request, err := x509.ParseCertificateRequest(a.request)
		if err != nil {
			return err
		}
		same := bytes.Equal(cert.RawSubjectPublicKeyInfo, request.RawSubjectPublicKeyInfo) && bytes.Equal(cert.RawSubject, request.RawSubject)
		for _, asked := range request.Extensions {
			same = same && slices.ContainsFunc(cert.Extensions, func(x pkixExtension) bool { return x.Id.Equal(asked.Id) && bytes.Equal(x.Value, asked.Value) })
		}
		if !same || len(cert.SubjectKeyId) == 0 { // Without it a revocation list cannot name its issuer.
			return rest.Invalid("Fields in the CSR were modified or removed in the signed CA certificate.")
		}
		a.spec.Subordinate, a.state, a.purgeAt = in.Subordinate, staged, sql.NullInt64{}
		return e.link(tx, a, cert, given, q.Now)
	})
}

func (e *Engine) enableAuthority(q *rest.Request) (any, error) {
	if err := q.Decode("EnableCertificateAuthorityRequest", unsupported, &struct{}{}); err != nil {
		return nil, err
	}
	return e.change(q, "enable", "cannot be enabled", []string{staged, disabled}, func(_ *sql.Tx, a *authority) error {
		a.state = enabled
		return nil
	})
}

func (e *Engine) disableAuthority(q *rest.Request) (any, error) {
	// Nothing in the simulator depends on an authority.
	var in struct {
		Ignore bool `json:"ignoreDependentResources"`
	}
	if err := q.Decode("DisableCertificateAuthorityRequest", unsupported, &in); err != nil {
		return nil, err
	}
	return e.change(q, "disable", "cannot be disabled", []string{enabled, staged}, func(_ *sql.Tx, a *authority) error {
		a.state = disabled
		return nil
	})
}

func (e *Engine) undeleteAuthority(q *rest.Request) (any, error) {
	if err := q.Decode("UndeleteCertificateAuthorityRequest", unsupported, &struct{}{}); err != nil {
		return nil, err
	}
	return e.change(q, "undelete", "is not deleted", []string{deleted}, func(tx *sql.Tx, a *authority) error {
		a.state, a.deleted, a.purgeAt = disabled, sql.NullInt64{}, sql.NullInt64{}
		return e.room(tx, 0)
	})
}

func (e *Engine) deleteAuthority(q *rest.Request) (any, error) {
	skip, err := flag(q, "skipGracePeriod")
	if err != nil {
		return nil, err
	}
	ignore, err := flag(q, "ignoreActiveCertificates")
	if err != nil {
		return nil, err
	}
	if _, err := flag(q, "ignoreDependentResources"); err != nil {
		return nil, err
	}
	return e.operate(q, "delete", func(tx *sql.Tx) (string, any, error) {
		a, err := e.authority(tx, q.IDs)
		if err != nil {
			return "", nil, err
		}
		if err := a.in("cannot be deleted", awaiting, disabled, staged); err != nil {
			return "", nil, err
		}
		var active int
		if err := tx.QueryRow("SELECT count(*) FROM gcp_ca_certificates WHERE authority=? AND revoked IS NULL AND expires>?", a.seq, q.Now.UnixMicro()).Scan(&active); err != nil {
			return "", nil, err
		}
		if active > 0 && !ignore {
			return "", nil, rest.FailedPrecondition("The certificate authority %s has %d active certificates. Revoke them, or set ignoreActiveCertificates.", a.id, active)
		}
		// One that was never activated does not come back.
		gone := skip || a.state == awaiting
		a.state, a.updated = deleted, q.Now.UnixMicro()
		a.deleted, a.purgeAt = sql.NullInt64{Int64: a.updated, Valid: true}, sql.NullInt64{Int64: q.Now.Add(gracePeriod).UnixMicro(), Valid: true}
		if gone {
			a.purgeAt.Int64 = a.updated
		}
		name, reply, err := e.changed(tx, &a)
		if err == nil && gone {
			_, err = tx.Exec("DELETE FROM gcp_ca_authorities WHERE seq=?", a.seq)
		}
		return name, reply, err
	})
}

func (e *Engine) fetchCaCerts(q *rest.Request) (any, error) {
	if err := q.Decode("FetchCaCertsRequest", unsupported, &struct{}{}); err != nil {
		return nil, err
	}
	chains := []any{}
	err := e.transact(q.Context, func(tx *sql.Tx) error {
		if _, err := e.document(tx, poolKind, q.IDs[0], q.IDs[1]); err != nil {
			return err
		}
		found, err := e.readAuthorities(tx, "AND d.location=? AND d.id=? AND a.state IN ('ENABLED','DISABLED','STAGED') ORDER BY a.id", q.IDs[0], q.IDs[1])
		for _, a := range found {
			chains = append(chains, map[string]any{"certificates": encodeChain(a.chain)})
		}
		return err
	})
	return map[string]any{"caCerts": chains}, err
}

// newSerial is a positive number of at most 20 octets, as RFC 5280 asks for.
func newSerial() *big.Int {
	raw := make([]byte, 20)
	rand.Read(raw) // It never fails.
	raw[0] = raw[0]&0x7f | 0x40
	return new(big.Int).SetBytes(raw)
}
