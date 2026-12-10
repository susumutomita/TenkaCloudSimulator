package catalog

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// AWS Signer keeps one local software key pair per Notation signing profile
// and one row per signing job. The private key is read only to sign; no
// operation returns it. Every row follows its profile row. A job row stores
// no payload and no signature: the signature is returned once to the caller,
// who verifies it with the certificate carried in the envelope.
const signerSchema = `
CREATE TABLE IF NOT EXISTS aws_signer_keys(
 profile_arn TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 pkcs8 BLOB NOT NULL CHECK(typeof(pkcs8)='blob' AND length(pkcs8)>0),
 certificate BLOB NOT NULL CHECK(typeof(certificate)='blob' AND length(certificate)>0));
CREATE TABLE IF NOT EXISTS aws_signer_jobs(
 job_id TEXT PRIMARY KEY,
 region TEXT NOT NULL,
 profile_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 profile_name TEXT NOT NULL, profile_version TEXT NOT NULL, platform_id TEXT NOT NULL,
 seq INTEGER NOT NULL,
 created_ms INTEGER NOT NULL, expires_ms INTEGER NOT NULL, visible_until_ms INTEGER NOT NULL,
 requested_by TEXT NOT NULL,
 revoked_ms INTEGER, revoked_by TEXT, reason TEXT,
 CHECK((revoked_ms IS NULL) = (reason IS NULL) AND (revoked_ms IS NULL) = (revoked_by IS NULL)));
CREATE INDEX IF NOT EXISTS aws_signer_jobs_region ON aws_signer_jobs(region, seq);`

const (
	signerNotation        = "Notation-OCI-SHA384-ECDSA"
	signerPayloadType     = "application/vnd.cncf.notary.payload.v1+json"
	signerAgent           = "TenkaCloud Simulator local signer"
	signerJobsPerRegion   = 1000 // simulator limit, not an AWS quota
	signerDefaultPage     = 25   // simulator choice: the model states no default page size
	signerKeyLifetimeYear = 30
	// The developer guide deletes signing jobs six months after their signature expires.
	signerRetentionMonths = 6
	// The developer guide gives 135 months as the maximum validity supported. The day limit is
	// the simulator's conversion of those months at 365.25 days a year.
	signerMaxValidityMonths = 135
	signerMaxValidityYears  = 11
	signerMaxValidityDays   = 4109
)

// signerDisplayNames are the display names the developer guide lists for the two platforms.
var signerDisplayNames = map[string]string{"AWSLambda-SHA384-ECDSA": "AWS Lambda", signerNotation: "Notation for container registries"}

// signerPeriod checks a signature validity period against the supported range.
func signerPeriod(value float64, ok bool, unit string) error {
	limit := map[string]float64{"DAYS": signerMaxValidityDays, "MONTHS": signerMaxValidityMonths, "YEARS": signerMaxValidityYears}[unit]
	if !ok || limit == 0 || value != float64(int64(value)) || value < 1 || value > limit {
		return signerInvalid("signatureValidityPeriod needs a whole value of at least 1 and a type of DAYS, MONTHS or YEARS, and may not exceed 135 months (11 years or 4109 days).")
	}
	return nil
}

var signerPlatformIDs = []string{"AWSLambda-SHA384-ECDSA", signerNotation}

func signerNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

func signerInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...)}
}

// signerPayloadFormat refuses a request the signer would otherwise sign under a
// content type it does not describe.
func signerPayloadFormat(input map[string]any) error {
	if format, _ := input["payloadFormat"].(string); format != signerPayloadType {
		return Failure("ValidationException", "payloadFormat must be "+signerPayloadType+".")
	}
	return nil
}

func (q *request) signerProfileARN() string {
	name := dataText(q.input["profileName"])
	return q.formatARN(q.b.spec.resource("signingProfile"), name, name, nil)
}

func (q *request) signerJobARN(id string) string {
	return "arn:aws:signer:" + q.region + ":" + q.e.cfg.Account + ":/signing-jobs/" + id
}

// signerProfile reads a stored profile and refuses a row that is not a
// profile this version can interpret, rather than guessing its state.
func signerProfile(db querier, arn string) (row, error) {
	profile, err := findARN(db, "signer", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, signerNotFound("The signing profile does not exist.")
	}
	if err != nil {
		return row{}, err
	}
	status, _ := profile.Document["status"].(string)
	platform, _ := profile.Document["platformId"].(string)
	version, _ := profile.Document["profileVersion"].(string)
	if status != "Active" && status != "Canceled" && status != "Revoked" || version == "" || !signerKnownPlatform(platform) {
		return row{}, errors.New("stored signing profile is not valid; preserved for explicit repair")
	}
	return profile, nil
}

func signerKnownPlatform(id string) bool {
	for _, known := range signerPlatformIDs {
		if known == id {
			return true
		}
	}
	return false
}

// signerValidity adds the profile's signature validity period to the signing
// time. A missing period is the documented default of 135 months. A period an
// earlier release stored outside the supported range is refused with a
// ValidationException, because the profile can no longer sign truthfully.
func signerValidity(profile row, from time.Time) (time.Time, error) {
	period, _ := profile.Document["signatureValidityPeriod"].(map[string]any)
	value, kind := float64(signerMaxValidityMonths), "MONTHS"
	if profile.Document["signatureValidityPeriod"] != nil {
		n, ok := Number(period["value"])
		unit, _ := period["type"].(string)
		if err := signerPeriod(n, ok, unit); err != nil {
			return time.Time{}, signerInvalid("The stored signature validity period of this profile is outside the range the simulator supports; create a new profile.")
		}
		value, kind = n, unit
	}
	switch kind {
	case "DAYS":
		return from.AddDate(0, 0, int(value)), nil
	case "MONTHS":
		return from.AddDate(0, int(value), 0), nil
	}
	return from.AddDate(int(value), 0, 0), nil
}

type signerKey struct {
	key  *ecdsa.PrivateKey
	cert []byte
}

func signerNewKey(name string, now time.Time) (signerKey, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return signerKey{}, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return signerKey{}, nil, err
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{Organization: []string{"TenkaCloud Simulator local signer (not a trusted certificate)"},
			CommonName: "Simulator signing profile " + name},
		NotBefore: now.Add(-time.Hour), NotAfter: now.AddDate(signerKeyLifetimeYear, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return signerKey{}, nil, err
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return signerKey{}, nil, err
	}
	return signerKey{key, der}, pkcs8, nil
}

// signerLoadKey returns the profile's key, creating and storing it with the
// first signature. A stored key that does not parse is an error, never
// replaced: replacing it would change what earlier signatures verify against.
func signerLoadKey(tx *sql.Tx, profile row, now time.Time) (signerKey, error) {
	var pkcs8, cert []byte
	err := tx.QueryRow("SELECT pkcs8, certificate FROM aws_signer_keys WHERE profile_arn=?", profile.ARN).Scan(&pkcs8, &cert)
	if errors.Is(err, sql.ErrNoRows) {
		created, stored, err := signerNewKey(profile.Name, now)
		if err != nil {
			return signerKey{}, err
		}
		if _, err := tx.Exec("INSERT INTO aws_signer_keys(profile_arn, pkcs8, certificate) VALUES(?,?,?)", profile.ARN, stored, created.cert); err != nil {
			return signerKey{}, err
		}
		return created, nil
	}
	if err != nil {
		return signerKey{}, err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(pkcs8)
	key, ok := parsed.(*ecdsa.PrivateKey)
	if err != nil || !ok || key.Curve != elliptic.P384() {
		return signerKey{}, errors.New("stored signing key is not valid; preserved for explicit repair")
	}
	if _, err := x509.ParseCertificate(cert); err != nil {
		return signerKey{}, errors.New("stored signing certificate is not valid; preserved for explicit repair")
	}
	return signerKey{key, cert}, nil
}

// signerEnvelope builds a JWS JSON serialization with the layout of a Notary
// Project signature: the payload, the protected header, an unprotected header
// that carries the certificate chain, and an ES384 signature.
func signerEnvelope(key signerKey, payload []byte, signedAt, expires time.Time) ([]byte, error) {
	protected, err := json.Marshal(map[string]any{
		"alg": "ES384", "cty": signerPayloadType,
		"crit":                         []string{"io.cncf.notary.signingScheme", "io.cncf.notary.expiry"},
		"io.cncf.notary.signingScheme": "notary.x509",
		"io.cncf.notary.signingTime":   signedAt.UTC().Format(time.RFC3339),
		"io.cncf.notary.expiry":        expires.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return nil, err
	}
	encode := base64.RawURLEncoding.EncodeToString
	signing := encode(protected) + "." + encode(payload)
	digest := sha512.Sum384([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key.key, digest[:])
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 96)
	r.FillBytes(raw[:48])
	s.FillBytes(raw[48:])
	return json.Marshal(map[string]any{
		"payload": encode(payload), "protected": encode(protected),
		"header":    map[string]any{"x5c": []string{base64.StdEncoding.EncodeToString(key.cert)}, "io.cncf.notary.signingAgent": signerAgent},
		"signature": encode(raw),
	})
}

func signerSignPayload(q *request) (map[string]any, error) {
	arn := q.signerProfileARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	profile, err := signerProfile(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	if status, _ := profile.Document["status"].(string); status != "Active" {
		return nil, signerInvalid("The signing profile is %s and cannot sign.", status)
	}
	if platform, _ := profile.Document["platformId"].(string); platform != signerNotation {
		return nil, signerInvalid("SignPayload requires a profile of the %s platform.", signerNotation)
	}
	if profile.Document["overrides"] != nil {
		return nil, signerInvalid("The signing profile has overrides, which the simulator does not apply; create a profile without them.")
	}
	payload, _ := q.input["payload"].([]byte)
	now := q.now()
	expires, err := signerValidity(profile, now)
	if err != nil {
		return nil, err
	}
	id, err := signerJobID()
	if err != nil {
		return nil, err
	}
	var envelope []byte
	err = q.commit(func(tx *sql.Tx) error {
		current, err := signerProfile(tx, arn)
		if err != nil {
			return err
		}
		if current.Seq != profile.Seq || current.Generation != profile.Generation {
			return &fault{kind: "conflict", message: "The signing profile changed concurrently; read it again before retrying."}
		}
		if _, err := tx.Exec("DELETE FROM aws_signer_jobs WHERE region=? AND visible_until_ms<=?", q.region, now.UnixMilli()); err != nil {
			return err
		}
		var held int
		if err := tx.QueryRow("SELECT count(*) FROM aws_signer_jobs WHERE region=?", q.region).Scan(&held); err != nil {
			return err
		}
		if held >= signerJobsPerRegion {
			return &fault{kind: "limit", code: "TooManyRequestsException", message: "The simulator keeps at most 1000 signing jobs per Region."}
		}
		key, err := signerLoadKey(tx, profile, now)
		if err != nil {
			return err
		}
		if envelope, err = signerEnvelope(key, payload, now, expires); err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO aws_signer_jobs(job_id, region, profile_arn, profile_name, profile_version, platform_id, seq,
 created_ms, expires_ms, visible_until_ms, requested_by) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			id, q.region, arn, profile.Name, dataText(profile.Document["profileVersion"]), signerNotation, seq,
			now.UnixMilli(), expires.UnixMilli(), expires.AddDate(0, signerRetentionMonths, 0).UnixMilli(), q.principal)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"jobId": id, "jobOwner": q.e.cfg.Account, "signature": base64.StdEncoding.EncodeToString(envelope)}, nil
}

func signerJobID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	raw[6], raw[8] = raw[6]&0x0f|0x40, raw[8]&0x3f|0x80
	h := hex.EncodeToString(raw)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

type signerJob struct {
	id, arn, profileARN, name, version, platform, requestedBy string
	seq, created, expires                                     int64
	revoked                                                   sql.NullInt64
	revokedBy, reason                                         sql.NullString
}

const signerJobColumns = "job_id, profile_arn, profile_name, profile_version, platform_id, seq, created_ms, expires_ms, requested_by, revoked_ms, revoked_by, reason"

func (j *signerJob) scan(s scanner) error {
	return s.Scan(&j.id, &j.profileARN, &j.name, &j.version, &j.platform, &j.seq, &j.created, &j.expires, &j.requestedBy, &j.revoked, &j.revokedBy, &j.reason)
}

func signerTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func (q *request) signerJobMembers(j *signerJob) map[string]any {
	out := map[string]any{
		"jobId": j.id, "platformId": j.platform, "profileName": j.name, "profileVersion": j.version,
		"createdAt": signerTime(j.created), "signatureExpiresAt": signerTime(j.expires), "status": "Succeeded",
		"jobOwner": q.e.cfg.Account, "jobInvoker": q.e.cfg.Account, "platformDisplayName": signerDisplayNames[j.platform],
	}
	return out
}

func (q *request) signerReadJob(db querier, id string, now time.Time) (*signerJob, error) {
	j := &signerJob{}
	err := j.scan(db.QueryRow("SELECT "+signerJobColumns+" FROM aws_signer_jobs WHERE job_id=? AND region=? AND visible_until_ms>?", id, q.region, now.UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, signerNotFound("The signing job does not exist.")
	}
	return j, err
}

func signerDescribeJob(q *request) (map[string]any, error) {
	id := dataText(q.input["jobId"])
	if err := q.authorize(q.signerJobARN(id)); err != nil {
		return nil, err
	}
	j, err := q.signerReadJob(q.e.store.db, id, q.now())
	if err != nil {
		return nil, err
	}
	out := q.signerJobMembers(j)
	out["completedAt"], out["requestedBy"] = out["createdAt"], j.requestedBy
	if j.revoked.Valid {
		out["revocationRecord"] = map[string]any{"reason": j.reason.String, "revokedAt": signerTime(j.revoked.Int64), "revokedBy": j.revokedBy.String}
	}
	return q.signerProject(out)
}

func (q *request) signerProject(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("invalid signer output")
	}
	return value.(map[string]any), nil
}

func signerListJobs(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit := signerDefaultPage
	if n, sent := q.input["maxResults"]; sent {
		v, _ := Number(n)
		limit = int(v)
	}
	status, byStatus := q.input["status"].(string)
	platform, byPlatform := q.input["platformId"].(string)
	requestedBy, byRequester := q.input["requestedBy"].(string)
	invoker, byInvoker := q.input["jobInvoker"].(string)
	revoked, byRevoked := q.input["isRevoked"].(bool)
	before, byBefore := q.input["signatureExpiresBefore"].(time.Time)
	after, byAfter := q.input["signatureExpiresAfter"].(time.Time)
	scope := fingerprint(q.input, "nextToken", "maxResults")
	cursor := int64(0)
	if token, sent := q.input["nextToken"].(string); sent {
		var bound bool
		if cursor, bound = pageAfter(token, q.op.Name, q.region, scope); !bound {
			return nil, &fault{kind: "token", code: "ValidationException", message: "The nextToken does not belong to this ListSigningJobs request."}
		}
	}
	now := q.now()
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+signerJobColumns+" FROM aws_signer_jobs WHERE region=? AND seq>? AND visible_until_ms>? ORDER BY seq", q.region, cursor, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs, out := []any{}, map[string]any{}
	for rows.Next() {
		j := &signerJob{}
		if err := j.scan(rows); err != nil {
			return nil, err
		}
		if byStatus && status != "Succeeded" || byPlatform && platform != j.platform || byRequester && requestedBy != j.requestedBy ||
			byInvoker && invoker != q.e.cfg.Account || byRevoked && revoked != j.revoked.Valid ||
			byBefore && !time.UnixMilli(j.expires).Before(before) || byAfter && !time.UnixMilli(j.expires).After(after) {
			continue
		}
		if len(jobs) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, cursor)
			break
		}
		item := q.signerJobMembers(j)
		item["isRevoked"] = j.revoked.Valid
		jobs, cursor = append(jobs, item), j.seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["jobs"] = jobs
	return q.signerProject(out)
}

func signerRevokeSignature(q *request) (map[string]any, error) {
	id := dataText(q.input["jobId"])
	if err := q.authorize(q.signerJobARN(id)); err != nil {
		return nil, err
	}
	reason, now := dataText(q.input["reason"]), q.now()
	err := q.commit(func(tx *sql.Tx) error {
		j, err := q.signerReadJob(tx, id, now)
		if err != nil {
			return err
		}
		if j.revoked.Valid {
			return signerInvalid("The signature of this signing job is already revoked.")
		}
		return exactlyOne(tx.Exec("UPDATE aws_signer_jobs SET revoked_ms=?, revoked_by=?, reason=? WHERE job_id=? AND revoked_ms IS NULL", now.UnixMilli(), q.principal, reason, id))
	})
	return map[string]any{}, err
}

func signerRevokeProfile(q *request) (map[string]any, error) {
	arn := q.signerProfileARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	profile, err := signerProfile(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	if version := dataText(q.input["profileVersion"]); version != dataText(profile.Document["profileVersion"]) {
		return nil, signerNotFound("The signing profile has no version %s.", version)
	}
	effective, _ := q.input["effectiveTime"].(time.Time)
	now := q.now()
	// The developer guide requires an effective start time that is not in the future.
	if effective.After(now) {
		return nil, signerInvalid("The effective time of a revocation cannot be in the future.")
	}
	status, _ := profile.Document["status"].(string)
	var first map[string]any
	switch status {
	case "Active":
	case "Revoked":
		// The guide allows repeating a revocation to move its effective time earlier, never later.
		first, _ = profile.Document["revocationRecord"].(map[string]any)
		stored, err := time.Parse(time.RFC3339Nano, dataText(first["revocationEffectiveFrom"]))
		if err != nil {
			return nil, errors.New("stored signing profile revocation is not valid; preserved for explicit repair")
		}
		if effective.After(stored) {
			return nil, signerInvalid("A repeated revocation can move the effective time earlier, not later.")
		}
	default:
		return nil, signerInvalid("Only an Active signing profile can be revoked; this one is %s.", status)
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		current, err := signerProfile(tx, arn)
		if err != nil {
			return err
		}
		if current.Seq != profile.Seq || current.Generation != profile.Generation {
			return &fault{kind: "conflict", message: "The signing profile changed concurrently; read it again before retrying."}
		}
		next := map[string]any{}
		for k, v := range current.Document {
			next[k] = v
		}
		next["status"], next["statusReason"] = "Revoked", dataText(q.input["reason"])
		record := map[string]any{"revokedAt": now.Format(time.RFC3339Nano), "revokedBy": q.principal}
		if first != nil {
			// A repeat keeps who revoked the profile and when; only the effective time and reason change.
			record["revokedAt"], record["revokedBy"] = first["revokedAt"], first["revokedBy"]
		}
		record["revocationEffectiveFrom"] = effective.UTC().Format(time.RFC3339Nano)
		next["revocationRecord"] = record
		current.Document = next
		return updateRow(tx, current)
	})
}

// signerARNPart returns the segment after the signer resource marker of an ARN
// that belongs to this account and Region, or an error naming the member.
func (q *request) signerARNPart(member, marker string, parts int) ([]string, error) {
	prefix := "arn:aws:signer:" + q.region + ":" + q.e.cfg.Account + ":/" + marker + "/"
	text := dataText(q.input[member])
	rest, ok := strings.CutPrefix(text, prefix)
	segments := strings.Split(rest, "/")
	if !ok || len(segments) != parts || segments[0] == "" || parts == 2 && segments[1] == "" {
		return nil, signerInvalid("%s must be an ARN of this account and Region that ends in /%s/...", member, marker)
	}
	return segments, nil
}

// signerRevocationStatus reports which of the named profile version and job
// are revoked. Certificates are never revoked locally, so a certificate hash
// is read for its shape only. An entity that does not exist is not revoked:
// the operation models no not-found error.
func signerRevocationStatus(q *request) (map[string]any, error) {
	if platform := dataText(q.input["platformId"]); !signerKnownPlatform(platform) {
		return nil, signerInvalid("The simulator supports only the %s platforms.", strings.Join(signerPlatformIDs, " and "))
	}
	profileParts, err := q.signerARNPart("profileVersionArn", "signing-profiles", 2)
	if err != nil {
		return nil, err
	}
	jobParts, err := q.signerARNPart("jobArn", "signing-jobs", 1)
	if err != nil {
		return nil, err
	}
	profileARN := q.formatARN(q.b.spec.resource("signingProfile"), profileParts[0], profileParts[0], nil)
	jobARN := q.signerJobARN(jobParts[0])
	for _, resource := range []string{profileARN, jobARN} {
		if err := q.authorize(resource); err != nil {
			return nil, err
		}
	}
	at, _ := q.input["signatureTimestamp"].(time.Time)
	now := q.now()
	revoked := []any{}
	profile, err := findARN(q.e.store.db, "signer", profileARN)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil && dataText(profile.Document["profileVersion"]) == profileParts[1] && dataText(profile.Document["status"]) == "Revoked" {
		record, _ := profile.Document["revocationRecord"].(map[string]any)
		from, err := time.Parse(time.RFC3339Nano, dataText(record["revocationEffectiveFrom"]))
		if err != nil {
			return nil, errors.New("stored signing profile revocation is not valid; preserved for explicit repair")
		}
		if at.After(from) {
			revoked = append(revoked, q.input["profileVersionArn"])
		}
	}
	if j, err := q.signerReadJob(q.e.store.db, jobParts[0], now); err == nil {
		if j.revoked.Valid {
			revoked = append(revoked, q.input["jobArn"])
		}
	} else if !isNotFound(err) {
		return nil, err
	}
	return q.signerProject(map[string]any{"revokedEntities": revoked})
}

func isNotFound(err error) bool {
	var f *fault
	return errors.As(err, &f) && f.kind == "notfound"
}
