package catalog

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"
)

// AWS IoT Core certificates, the policies attached to them and the things
// they are attached to. Certificates live in their own table; policies and
// things stay rows of aws_catalog_resources and are referenced by ARN, so a
// deleted policy or thing can never leave an attachment behind.
const iotCertSchema = `
CREATE TABLE IF NOT EXISTS aws_iot_certificates(
 region TEXT NOT NULL, id TEXT NOT NULL CHECK(length(id)=64), status TEXT NOT NULL, mode TEXT NOT NULL,
 pem TEXT NOT NULL, not_before INTEGER NOT NULL, not_after INTEGER NOT NULL,
 created INTEGER NOT NULL, updated INTEGER NOT NULL, generation TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,id));
CREATE TABLE IF NOT EXISTS aws_iot_policy_targets(
 region TEXT NOT NULL, policy TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 certificate TEXT NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,policy,certificate),
 FOREIGN KEY(region,certificate) REFERENCES aws_iot_certificates(region,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_iot_policy_targets_cert ON aws_iot_policy_targets(region,certificate);
CREATE TABLE IF NOT EXISTS aws_iot_thing_principals(
 region TEXT NOT NULL, thing TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 certificate TEXT NOT NULL, exclusive INTEGER NOT NULL CHECK(exclusive IN (0,1)), seq INTEGER NOT NULL,
 PRIMARY KEY(region,thing,certificate),
 FOREIGN KEY(region,certificate) REFERENCES aws_iot_certificates(region,id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS aws_iot_thing_principals_cert ON aws_iot_thing_principals(region,certificate);
`

// Simulator choices: the AWS IoT Core quotas page states no per-Region
// certificate count and no limit on things per certificate.
const (
	iotMaxCertificates     = 10000    // per Region
	iotMaxCertificateBytes = 32 << 20 // PEM bytes of every certificate of the team
	iotMaxThingPrincipals  = 10000    // thing-principal attachments per Region
	iotPoliciesPerCert     = 10       // documented AWS IoT Core quota
	iotDefaultPage         = 25       // documented for ListCertificates
)

// iotCertNotAfter is the end of validity of certificates the simulator
// issues with CreateKeysAndCertificate (a simulator choice).
var iotCertNotAfter = time.Date(2049, 12, 31, 23, 59, 59, 0, time.UTC)

var iotCertARNPattern = regexp.MustCompile(`^arn:aws:iot:([a-z0-9-]+):([0-9]{12}):cert/([a-f0-9]{64})$`)

type iotCert struct {
	id, status, mode, pem, generation string
	notBefore, notAfter, created      int64
	updated, seq                      int64
}

func iotNotFound(message string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: message}
}

func iotState(message string) error {
	return &fault{kind: "conflict", code: "CertificateStateException", message: message}
}

func iotConflict(message string) error {
	return &fault{kind: "conflict", code: "DeleteConflictException", message: message}
}

func iotRequest(message string) error {
	return Failure("InvalidRequestException", message)
}

func (q *request) iotCertARN(id string) string {
	return "arn:aws:iot:" + q.region + ":" + q.e.cfg.Account + ":cert/" + id
}

func (q *request) iotNamedARN(kind, name string) string {
	return "arn:aws:iot:" + q.region + ":" + q.e.cfg.Account + ":" + kind + "/" + name
}

// iotCertTarget checks that text is a certificate ARN. It returns the
// certificate id and whether the ARN names this Region and account.
func (q *request) iotCertTarget(text, member string) (string, bool, error) {
	match := iotCertARNPattern.FindStringSubmatch(text)
	if match == nil {
		return "", false, iotRequest(member + " must be the ARN of an X.509 certificate (arn:aws:iot:<region>:<account>:cert/<certificateId>); thing groups, Amazon Cognito identities and other principals are not supported by the simulator.")
	}
	return match[3], match[1] == q.region && match[2] == q.e.cfg.Account, nil
}

// iotCertID normalizes the certificateId path member. The model allows an
// optional 0x prefix and upper-case hexadecimal digits.
func iotCertID(input map[string]any) string {
	id, _ := input["certificateId"].(string)
	return strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(id, "0x"), "0X"))
}

func iotReadCert(db querier, region, id string) (iotCert, error) {
	var c iotCert
	err := db.QueryRow("SELECT id,status,mode,pem,not_before,not_after,created,updated,generation,seq FROM aws_iot_certificates WHERE region=? AND id=?", region, id).
		Scan(&c.id, &c.status, &c.mode, &c.pem, &c.notBefore, &c.notAfter, &c.created, &c.updated, &c.generation, &c.seq)
	if errors.Is(err, sql.ErrNoRows) {
		return c, iotNotFound("The certificate " + id + " does not exist.")
	}
	return c, err
}

// iotProject passes a native value through the official output shape.
func (q *request) iotProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid AWS IoT output")
	}
	return projected.(map[string]any), nil
}

func iotMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// iotStoreCert inserts a certificate inside the write transaction, after the
// documented duplicate check and the simulator's count and size budgets.
func (q *request) iotStoreCert(tx *sql.Tx, c iotCert) error {
	var n, used int64
	if err := tx.QueryRow("SELECT count(*) FROM aws_iot_certificates WHERE region=?", q.region).Scan(&n); err != nil {
		return err
	}
	if err := tx.QueryRow("SELECT COALESCE(sum(length(CAST(pem AS BLOB))),0) FROM aws_iot_certificates").Scan(&used); err != nil {
		return err
	}
	var exists int
	if err := tx.QueryRow("SELECT count(*) FROM aws_iot_certificates WHERE region=? AND id=?", q.region, c.id).Scan(&exists); err != nil {
		return err
	}
	if exists > 0 {
		return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: "The certificate is already registered.", fields: map[string]any{"resourceId": c.id, "resourceArn": q.iotCertARN(c.id)}}
	}
	if n >= iotMaxCertificates || used+int64(len(c.pem)) > iotMaxCertificateBytes {
		return iotRequest(fmt.Sprintf("The simulator stores at most %d certificates per Region and 32 MiB of certificate PEM per team.", iotMaxCertificates))
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_iot_certificates VALUES(?,?,?,?,?,?,?,?,?,?,?)", q.region, c.id, c.status, c.mode, c.pem, c.notBefore, c.notAfter, c.created, c.updated, c.generation, seq))
}

func iotGeneration() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// iotCreateKeysAndCertificate creates a 2048-bit RSA key pair and a
// certificate for its public key. The private key is returned once and
// never stored.
func iotCreateKeysAndCertificate(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	now := q.now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "TenkaCloud Simulator IoT certificate"},
		NotBefore:    now.Truncate(time.Second),
		NotAfter:     iotCertNotAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(der)
	generation, err := iotGeneration()
	if err != nil {
		return nil, err
	}
	status := "INACTIVE"
	if active, _ := q.input["setAsActive"].(bool); active {
		status = "ACTIVE"
	}
	c := iotCert{id: hex.EncodeToString(sum[:]), status: status, mode: "DEFAULT", generation: generation,
		pem:       string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		notBefore: template.NotBefore.UnixMilli(), notAfter: iotCertNotAfter.UnixMilli(), created: now.UnixMilli(), updated: now.UnixMilli()}
	if err := q.commit(func(tx *sql.Tx) error { return q.iotStoreCert(tx, c) }); err != nil {
		return nil, err
	}
	return q.iotProject(map[string]any{
		"certificateArn": q.iotCertARN(c.id), "certificateId": c.id, "certificatePem": c.pem,
		"keyPair": map[string]any{
			"PublicKey":  string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: public})),
			"PrivateKey": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})),
		},
	})
}

// iotParseCertificate accepts exactly one PEM CERTIFICATE block, with only
// white space around it, holding an X.509 certificate whose key and
// signature algorithms AWS IoT documents as supported.
func iotParseCertificate(text string) (*x509.Certificate, []byte, error) {
	bad := func(message string) error {
		return &fault{kind: "validation", code: "CertificateValidationException", message: message}
	}
	for _, r := range text {
		if r < 0x20 && r != '\n' && r != '\r' && r != '\t' || r == 0x7f {
			return nil, nil, bad("The certificate PEM contains a control character.")
		}
	}
	trimmed := bytes.TrimSpace([]byte(text))
	if !bytes.HasPrefix(trimmed, []byte("-----BEGIN CERTIFICATE-----")) {
		return nil, nil, bad("The certificate must be one PEM CERTIFICATE block.")
	}
	block, rest := pem.Decode(trimmed)
	if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil, nil, bad("The certificate must be one PEM CERTIFICATE block.")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, nil, bad("The certificate is not a valid X.509 certificate.")
	}
	switch public := cert.PublicKey.(type) {
	case *rsa.PublicKey:
		if public.N.BitLen() < 2048 {
			return nil, nil, bad("RSA certificate keys must have at least 2048 bits.")
		}
	case *ecdsa.PublicKey:
		if public.Curve != elliptic.P256() && public.Curve != elliptic.P384() && public.Curve != elliptic.P521() {
			return nil, nil, bad("ECC certificate keys must use NIST P-256, P-384 or P-521.")
		}
	default:
		return nil, nil, bad("Certificate keys must be RSA (2048 bits or more) or ECC NIST P-256, P-384 or P-521.")
	}
	if !slices.Contains([]x509.SignatureAlgorithm{x509.SHA256WithRSA, x509.SHA384WithRSA, x509.SHA512WithRSA,
		x509.SHA256WithRSAPSS, x509.SHA384WithRSAPSS, x509.SHA512WithRSAPSS,
		x509.ECDSAWithSHA256, x509.ECDSAWithSHA384, x509.ECDSAWithSHA512}, cert.SignatureAlgorithm) {
		return nil, nil, bad("The certificate signature algorithm is not supported by AWS IoT.")
	}
	return cert, block.Bytes, nil
}

// iotRegisterCertificateWithoutCA registers a certificate in SNI_ONLY mode.
func iotRegisterCertificateWithoutCA(q *request) (map[string]any, error) {
	status, sent := q.input["status"].(string)
	if !sent {
		status = "INACTIVE"
	}
	if status != "ACTIVE" && status != "INACTIVE" {
		return nil, iotRequest("status must be ACTIVE or INACTIVE; the other statuses cannot be set when a certificate is registered by the simulator.")
	}
	text, _ := q.input["certificatePem"].(string)
	cert, der, err := iotParseCertificate(text)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(der)
	generation, err := iotGeneration()
	if err != nil {
		return nil, err
	}
	now := q.now()
	c := iotCert{id: hex.EncodeToString(sum[:]), status: status, mode: "SNI_ONLY", generation: generation,
		pem:       string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		notBefore: cert.NotBefore.UnixMilli(), notAfter: cert.NotAfter.UnixMilli(), created: now.UnixMilli(), updated: now.UnixMilli()}
	if err := q.commit(func(tx *sql.Tx) error { return q.iotStoreCert(tx, c) }); err != nil {
		return nil, err
	}
	return q.iotProject(map[string]any{"certificateArn": q.iotCertARN(c.id), "certificateId": c.id})
}

func iotDescribeCertificate(q *request) (map[string]any, error) {
	id := iotCertID(q.input)
	if err := q.authorize(q.iotCertARN(id)); err != nil {
		return nil, err
	}
	c, err := iotReadCert(q.e.store.db, q.region, id)
	if err != nil {
		return nil, err
	}
	return q.iotProject(map[string]any{"certificateDescription": map[string]any{
		"certificateArn": q.iotCertARN(c.id), "certificateId": c.id, "status": c.status, "certificatePem": c.pem,
		"ownedBy": q.e.cfg.Account, "creationDate": iotMillis(c.created), "lastModifiedDate": iotMillis(c.updated),
		"generationId": c.generation, "certificateMode": c.mode,
		"validity": map[string]any{"notBefore": iotMillis(c.notBefore), "notAfter": iotMillis(c.notAfter)},
	}})
}

type iotItem struct {
	seq   int64
	value any
}

// iotPage serves one page of items that are already in list order, with a
// token bound to the operation, Region and scope that continues after the
// sequence number of the last item returned.
func (q *request) iotPage(items []iotItem, scope string, ascending bool, tokenIn, limitIn, member, tokenOut string, out map[string]any) error {
	limit := int64(iotDefaultPage)
	if n, ok := q.input[limitIn].(int64); ok {
		limit = n
	}
	start := 0
	if token, ok := q.input[tokenIn].(string); ok {
		after, valid := pageAfter(token, q.op.Name, q.region, scope)
		if !valid {
			return iotRequest("The pagination token does not belong to this request.")
		}
		start = len(items)
		for i, item := range items {
			if ascending && item.seq > after || !ascending && item.seq < after {
				start = i
				break
			}
		}
	}
	end := min(start+int(limit), len(items))
	values := make([]any, 0, end-start)
	for _, item := range items[start:end] {
		values = append(values, item.value)
	}
	out[member] = values
	if end < len(items) {
		out[tokenOut] = pageToken(q.op.Name, q.region, scope, items[end-1].seq)
	}
	return nil
}

func iotRows(db querier, query string, args ...any) ([]iotItem, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []iotItem
	for rows.Next() {
		var item iotItem
		var a, b string
		if err := rows.Scan(&item.seq, &a, &b); err != nil {
			return nil, err
		}
		item.value = [2]string{a, b}
		items = append(items, item)
	}
	return items, rows.Err()
}

func iotListCertificates(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	ascending, _ := q.input["ascendingOrder"].(bool)
	order := "DESC"
	if ascending {
		order = "ASC"
	}
	rows, err := q.e.store.db.Query("SELECT seq,id,status,mode,created FROM aws_iot_certificates WHERE region=? ORDER BY seq "+order, q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []iotItem
	for rows.Next() {
		var seq, created int64
		var id, status, mode string
		if err := rows.Scan(&seq, &id, &status, &mode, &created); err != nil {
			return nil, err
		}
		items = append(items, iotItem{seq, map[string]any{"certificateArn": q.iotCertARN(id), "certificateId": id, "status": status, "certificateMode": mode, "creationDate": iotMillis(created)}})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := q.iotPage(items, order, ascending, "marker", "pageSize", "certificates", "nextMarker", out); err != nil {
		return nil, err
	}
	return q.iotProject(out)
}

// iotUpdateCertificate sets ACTIVE, INACTIVE or REVOKED. REVOKED is final.
func iotUpdateCertificate(q *request) (map[string]any, error) {
	id := iotCertID(q.input)
	status, _ := q.input["newStatus"].(string)
	if status != "ACTIVE" && status != "INACTIVE" && status != "REVOKED" {
		return nil, iotRequest("newStatus must be ACTIVE, INACTIVE or REVOKED: PENDING_TRANSFER and PENDING_ACTIVATION are internal to AWS IoT and REGISTER_INACTIVE is deprecated.")
	}
	if err := q.authorize(q.iotCertARN(id)); err != nil {
		return nil, err
	}
	generation, err := iotGeneration()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		c, err := iotReadCert(tx, q.region, id)
		if err != nil {
			return err
		}
		if c.status == status {
			return nil
		}
		if c.status == "REVOKED" {
			return iotState("A revoked certificate's status cannot be changed.")
		}
		return exactlyOne(tx.Exec("UPDATE aws_iot_certificates SET status=?, updated=?, generation=? WHERE region=? AND id=? AND generation=?", status, q.now().UnixMilli(), generation, q.region, id, c.generation))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// iotDeleteCertificate deletes a certificate that is not ACTIVE and has no
// thing attached; forceDelete also detaches its policies.
func iotDeleteCertificate(q *request) (map[string]any, error) {
	id := iotCertID(q.input)
	force, _ := q.input["forceDelete"].(bool)
	if err := q.authorize(q.iotCertARN(id)); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		c, err := iotReadCert(tx, q.region, id)
		if err != nil {
			return err
		}
		if c.status == "ACTIVE" {
			return iotState("An ACTIVE certificate cannot be deleted; set it INACTIVE with UpdateCertificate first.")
		}
		var things, policies int
		if err := tx.QueryRow("SELECT (SELECT count(*) FROM aws_iot_thing_principals WHERE region=?1 AND certificate=?2),(SELECT count(*) FROM aws_iot_policy_targets WHERE region=?1 AND certificate=?2)", q.region, id).Scan(&things, &policies); err != nil {
			return err
		}
		if things > 0 {
			return iotConflict("The certificate is attached to a thing; detach it with DetachThingPrincipal first.")
		}
		if policies > 0 && !force {
			return iotConflict("The certificate has attached policies; detach them with DetachPolicy or use forceDelete.")
		}
		if _, err := tx.Exec("DELETE FROM aws_iot_policy_targets WHERE region=? AND certificate=?", q.region, id); err != nil {
			return err
		}
		return exactlyOne(tx.Exec("DELETE FROM aws_iot_certificates WHERE region=? AND id=? AND generation=?", q.region, id, c.generation))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// iotPolicyExists requires the named policy of this Region.
func (q *request) iotPolicyExists(db querier, name string) (string, error) {
	arn := q.iotNamedARN("policy", name)
	if _, err := findARN(db, "iot", arn); errors.Is(err, sql.ErrNoRows) {
		return "", iotNotFound("The policy " + name + " does not exist.")
	} else if err != nil {
		return "", err
	}
	return arn, nil
}

func iotAttachPolicy(q *request) (map[string]any, error) {
	name, _ := q.input["policyName"].(string)
	target, _ := q.input["target"].(string)
	id, local, err := q.iotCertTarget(target, "target")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	if !local {
		return nil, iotNotFound("The certificate " + target + " does not exist in this Region and account.")
	}
	err = q.commit(func(tx *sql.Tx) error {
		arn, err := q.iotPolicyExists(tx, name)
		if err != nil {
			return err
		}
		if _, err := iotReadCert(tx, q.region, id); err != nil {
			return err
		}
		var attached, n int
		if err := tx.QueryRow("SELECT (SELECT count(*) FROM aws_iot_policy_targets WHERE region=?1 AND certificate=?2 AND policy=?3),(SELECT count(*) FROM aws_iot_policy_targets WHERE region=?1 AND certificate=?2)", q.region, id, arn).Scan(&attached, &n); err != nil {
			return err
		}
		if attached > 0 {
			return nil
		}
		if n >= iotPoliciesPerCert {
			return &fault{kind: "limit", code: "LimitExceededException", message: "At most 10 policies can be attached to a certificate."}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_iot_policy_targets VALUES(?,?,?,?)", q.region, arn, id, seq))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func iotDetachPolicy(q *request) (map[string]any, error) {
	name, _ := q.input["policyName"].(string)
	target, _ := q.input["target"].(string)
	id, local, err := q.iotCertTarget(target, "target")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(target); err != nil {
		return nil, err
	}
	if local {
		err = q.commit(func(tx *sql.Tx) error {
			_, err := tx.Exec("DELETE FROM aws_iot_policy_targets WHERE region=? AND certificate=? AND policy=?", q.region, id, q.iotNamedARN("policy", name))
			return err
		})
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func iotListAttachedPolicies(q *request) (map[string]any, error) {
	target, _ := q.input["target"].(string)
	id, local, err := q.iotCertTarget(target, "target")
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if !local {
		return nil, iotNotFound("The certificate " + target + " does not exist in this Region and account.")
	}
	db := q.e.store.db
	if _, err := iotReadCert(db, q.region, id); err != nil {
		return nil, err
	}
	items, err := iotRows(db, "SELECT t.seq,r.name,r.arn FROM aws_iot_policy_targets t JOIN aws_catalog_resources r ON r.arn=t.policy WHERE t.region=? AND t.certificate=? ORDER BY t.seq", q.region, id)
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		pair := item.value.([2]string)
		items[i].value = map[string]any{"policyName": pair[0], "policyArn": pair[1]}
	}
	out := map[string]any{}
	if err := q.iotPage(items, id, true, "marker", "pageSize", "policies", "nextMarker", out); err != nil {
		return nil, err
	}
	return q.iotProject(out)
}

func iotListTargetsForPolicy(q *request) (map[string]any, error) {
	name, _ := q.input["policyName"].(string)
	arn := q.iotNamedARN("policy", name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	db := q.e.store.db
	if _, err := q.iotPolicyExists(db, name); err != nil {
		return nil, err
	}
	items, err := iotRows(db, "SELECT seq,certificate,'' FROM aws_iot_policy_targets WHERE region=? AND policy=? ORDER BY seq", q.region, arn)
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		items[i].value = q.iotCertARN(item.value.([2]string)[0])
	}
	out := map[string]any{}
	if err := q.iotPage(items, arn, true, "marker", "pageSize", "targets", "nextMarker", out); err != nil {
		return nil, err
	}
	return q.iotProject(out)
}

// iotThingRow requires the named thing of this Region; only the name
// identifies a thing in these operations.
func (q *request) iotThingRow(db querier, name string) (row, error) {
	r, err := findBy(db, "iot", q.region, "thing", "", name, "name")
	if errors.Is(err, sql.ErrNoRows) {
		return r, iotNotFound("The thing " + name + " does not exist.")
	}
	return r, err
}

func iotAttachThingPrincipal(q *request) (map[string]any, error) {
	name, _ := q.input["thingName"].(string)
	principal, _ := q.input["principal"].(string)
	exclusive := 0
	if kind, _ := q.input["thingPrincipalType"].(string); kind == "EXCLUSIVE_THING" {
		exclusive = 1
	}
	id, local, err := q.iotCertTarget(principal, "principal")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(principal); err != nil {
		return nil, err
	}
	if !local {
		return nil, iotNotFound("The certificate " + principal + " does not exist in this Region and account.")
	}
	err = q.commit(func(tx *sql.Tx) error {
		thing, err := q.iotThingRow(tx, name)
		if err != nil {
			return err
		}
		if _, err := iotReadCert(tx, q.region, id); err != nil {
			return err
		}
		var others, exclusiveOthers, total int
		if err := tx.QueryRow("SELECT count(*),COALESCE(sum(exclusive),0) FROM aws_iot_thing_principals WHERE region=? AND certificate=? AND thing<>?", q.region, id, thing.ARN).Scan(&others, &exclusiveOthers); err != nil {
			return err
		}
		if exclusiveOthers > 0 {
			return iotRequest("The certificate is attached exclusively to another thing; detach it from that thing first.")
		}
		if exclusive == 1 && others > 0 {
			return iotRequest("The certificate is attached to other things, so it cannot be attached exclusively.")
		}
		if err := tx.QueryRow("SELECT count(*) FROM aws_iot_thing_principals WHERE region=?", q.region).Scan(&total); err != nil {
			return err
		}
		if total >= iotMaxThingPrincipals {
			return iotRequest(fmt.Sprintf("The simulator stores at most %d thing-principal attachments per Region.", iotMaxThingPrincipals))
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO aws_iot_thing_principals VALUES(?,?,?,?,?) ON CONFLICT(region,thing,certificate) DO UPDATE SET exclusive=excluded.exclusive", q.region, thing.ARN, id, exclusive, seq)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func iotDetachThingPrincipal(q *request) (map[string]any, error) {
	name, _ := q.input["thingName"].(string)
	principal, _ := q.input["principal"].(string)
	id, local, err := q.iotCertTarget(principal, "principal")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(principal); err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		thing, err := q.iotThingRow(tx, name)
		if err != nil || !local {
			return err
		}
		_, err = tx.Exec("DELETE FROM aws_iot_thing_principals WHERE region=? AND thing=? AND certificate=?", q.region, thing.ARN, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func iotListThingPrincipals(q *request) (map[string]any, error) {
	name, _ := q.input["thingName"].(string)
	arn := q.iotNamedARN("thing", name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	db := q.e.store.db
	if _, err := q.iotThingRow(db, name); err != nil {
		return nil, err
	}
	items, err := iotRows(db, "SELECT seq,certificate,'' FROM aws_iot_thing_principals WHERE region=? AND thing=? ORDER BY seq", q.region, arn)
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		items[i].value = q.iotCertARN(item.value.([2]string)[0])
	}
	out := map[string]any{}
	if err := q.iotPage(items, arn, true, "nextToken", "maxResults", "principals", "nextToken", out); err != nil {
		return nil, err
	}
	return q.iotProject(out)
}

func iotListPrincipalThings(q *request) (map[string]any, error) {
	principal, _ := q.input["principal"].(string)
	id, local, err := q.iotCertTarget(principal, "principal")
	if err != nil {
		return nil, err
	}
	if err := q.authorize(principal); err != nil {
		return nil, err
	}
	if !local {
		return nil, iotNotFound("The certificate " + principal + " does not exist in this Region and account.")
	}
	db := q.e.store.db
	if _, err := iotReadCert(db, q.region, id); err != nil {
		return nil, err
	}
	items, err := iotRows(db, "SELECT p.seq,r.name,'' FROM aws_iot_thing_principals p JOIN aws_catalog_resources r ON r.arn=p.thing WHERE p.region=? AND p.certificate=? ORDER BY p.seq", q.region, id)
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		items[i].value = item.value.([2]string)[0]
	}
	out := map[string]any{}
	if err := q.iotPage(items, id, true, "nextToken", "maxResults", "things", "nextToken", out); err != nil {
		return nil, err
	}
	return q.iotProject(out)
}

// iotPolicyUnattached refuses deleting a policy that is attached to a
// certificate, as documented for DeletePolicy.
func iotPolicyUnattached(db querier, r row) error {
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_iot_policy_targets WHERE policy=?", r.ARN).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return iotConflict("The policy is attached to a certificate; detach it with DetachPolicy first.")
	}
	return nil
}

// iotThingUnattached refuses deleting a thing that still has principals.
// The API reference does not say what AWS does; the simulator refuses so
// that no attachment is lost silently.
func iotThingUnattached(db querier, r row) error {
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_iot_thing_principals WHERE thing=?", r.ARN).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return iotRequest("The thing has attached principals; detach them with DetachThingPrincipal first.")
	}
	return nil
}
