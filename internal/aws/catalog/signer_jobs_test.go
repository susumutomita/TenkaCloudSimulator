package catalog

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha512"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const (
	signerAccount = "000000000000"
	notation      = "Notation-OCI-SHA384-ECDSA"
	lambdaSigner  = "AWSLambda-SHA384-ECDSA"
	payloadType   = "application/vnd.cncf.notary.payload.v1+json"
)

// signerLab drives the Signer engine over HTTP with a settable clock, a
// per-request principal and Region, and a policy that can answer implicitDeny.
type signerLab struct {
	t      *testing.T
	db     *sql.DB
	engine *Engine
	now    time.Time
	deny   map[string]string // action or "action resource" -> decision
	calls  []string
}

func newSignerLab(t *testing.T) *signerLab {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	l := &signerLab{t: t, db: store.Database(), now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC), deny: map[string]string{}}
	l.restart()
	return l
}

func (l *signerLab) authorize(_ context.Context, principal, action, resource string) (string, error) {
	l.calls = append(l.calls, action+" "+resource)
	if d, ok := l.deny[action+" "+resource]; ok {
		return d, nil
	}
	if d, ok := l.deny[action]; ok {
		return d, nil
	}
	return "allowed", nil
}

func (l *signerLab) restart() {
	l.t.Helper()
	engine, err := New(l.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: signerAccount, DefaultPrincipal: "simulator-admin",
		Authorize: l.authorize, Now: func() time.Time { return l.now }}, []*Service{signer})
	if err != nil {
		l.t.Fatal(err)
	}
	l.engine = engine
}

func (l *signerLab) call(region, principal, method, path string, input any) reply {
	l.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/"+region+"/signer/aws4_request, SignedHeaders=host, Signature=0")
	if principal != "" {
		req.Header.Set("X-Simulator-Principal", principal)
	}
	if !l.engine.Owns(req) {
		l.t.Fatalf("engine does not own %s %s", method, path)
	}
	rec := httptest.NewRecorder()
	l.engine.ServeHTTP(rec, req)
	out := reply{status: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	decoder := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	return out
}

func (l *signerLab) rest(method, path string, input any) reply {
	l.t.Helper()
	return l.call("us-east-1", "", method, path, input)
}

func (l *signerLab) profile(name, platform string, extra map[string]any) map[string]any {
	l.t.Helper()
	input := map[string]any{"platformId": platform}
	for k, v := range extra {
		input[k] = v
	}
	r := l.rest("PUT", "/signing-profiles/"+name, input)
	expect(l.t, r, 200, "")
	return r.body
}

func (l *signerLab) sign(profile string, payload []byte) reply {
	l.t.Helper()
	return l.rest("POST", "/signing-jobs/with-payload", map[string]any{"profileName": profile, "payload": payload, "payloadFormat": payloadType})
}

func (l *signerLab) signed(profile string, payload []byte) (id string, signature []byte) {
	l.t.Helper()
	r := l.sign(profile, payload)
	expect(l.t, r, 200, "")
	raw, err := base64.StdEncoding.DecodeString(str(r.body["signature"]))
	if err != nil {
		l.t.Fatal(err)
	}
	return str(r.body["jobId"]), raw
}

// snapshot reads every table the Signer state lives in, so a refused request
// can be shown to have changed nothing.
func (l *signerLab) snapshot() string {
	l.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT service,region,kind,id,document,tags,generation FROM aws_catalog_resources ORDER BY arn",
		"SELECT hex(profile_arn),length(pkcs8),hex(certificate) FROM aws_signer_keys ORDER BY profile_arn",
		"SELECT * FROM aws_signer_jobs ORDER BY job_id",
		"SELECT next FROM aws_catalog_sequence",
	} {
		rows, err := l.db.Query(query)
		if err != nil {
			l.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				l.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
		out.WriteString("--\n")
	}
	return out.String()
}

// verifyEnvelope checks a Signer signature the way any caller would: only the
// envelope and the certificate it carries are used.
func verifyEnvelope(t *testing.T, raw []byte, payload []byte) (map[string]any, *x509.Certificate) {
	t.Helper()
	var env struct {
		Payload   string `json:"payload"`
		Protected string `json:"protected"`
		Header    struct {
			X5C   []string `json:"x5c"`
			Agent string   `json:"io.cncf.notary.signingAgent"`
		} `json:"header"`
		Signature string `json:"signature"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	got, err := base64.RawURLEncoding.DecodeString(env.Payload)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("payload %v %v", got, err)
	}
	if len(env.Header.X5C) != 1 || env.Header.Agent == "" {
		t.Fatalf("header %+v", env.Header)
	}
	der, err := base64.StdEncoding.DecodeString(env.Header.X5C[0])
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve.Params().Name != "P-384" {
		t.Fatalf("certificate key %T", cert.PublicKey)
	}
	sig, err := base64.RawURLEncoding.DecodeString(env.Signature)
	if err != nil || len(sig) != 96 {
		t.Fatalf("signature %d %v", len(sig), err)
	}
	digest := sha512.Sum384([]byte(env.Protected + "." + env.Payload))
	if !ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:48]), new(big.Int).SetBytes(sig[48:])) {
		t.Fatal("signature does not verify with the certificate in the envelope")
	}
	if err := cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature); err != nil {
		t.Fatalf("certificate is not self-signed: %v", err)
	}
	headerJSON, err := base64.RawURLEncoding.DecodeString(env.Protected)
	if err != nil {
		t.Fatal(err)
	}
	var protected map[string]any
	if err := json.Unmarshal(headerJSON, &protected); err != nil {
		t.Fatal(err)
	}
	return protected, cert
}

func TestSignerSignPayloadProducesAVerifiableLocalSignature(t *testing.T) {
	l := newSignerLab(t)
	l.profile("notation_profile", notation, nil)
	payload := []byte(`{"targetArtifact":{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:abc","size":42}}`)
	r := l.sign("notation_profile", payload)
	expect(t, r, 200, "")
	if !strings.HasPrefix(r.header.Get("Content-Type"), "application/json") || r.body["jobOwner"] != signerAccount || len(str(r.body["jobId"])) != 36 || r.body["metadata"] != nil {
		t.Fatalf("response %v", r.body)
	}
	raw, _ := base64.StdEncoding.DecodeString(str(r.body["signature"]))
	protected, cert := verifyEnvelope(t, raw, payload)
	want := map[string]any{"alg": "ES384", "cty": payloadType, "io.cncf.notary.signingScheme": "notary.x509",
		"io.cncf.notary.signingTime": "2026-11-06T12:00:00Z", "io.cncf.notary.expiry": "2038-02-06T12:00:00Z"}
	for k, v := range want {
		if protected[k] != v {
			t.Errorf("protected %s = %v, want %v", k, protected[k], v)
		}
	}
	if !strings.Contains(cert.Subject.String(), "not a trusted certificate") || cert.NotAfter.Before(l.now.AddDate(29, 0, 0)) || cert.NotBefore.After(l.now) {
		t.Fatalf("certificate %v %v %v", cert.Subject, cert.NotBefore, cert.NotAfter)
	}
	// A second job reuses the profile's key.
	_, second := l.signed("notation_profile", []byte("another payload"))
	_, cert2 := verifyEnvelope(t, second, []byte("another payload"))
	if !cert.Equal(cert2) {
		t.Fatal("a profile must keep one key and certificate")
	}
	var keys int
	_ = l.db.QueryRow("SELECT count(*) FROM aws_signer_keys").Scan(&keys)
	if keys != 1 {
		t.Fatalf("%d keys", keys)
	}
	// Another profile signs with a different key; a signature does not verify under it.
	l.profile("other_profile", notation, nil)
	_, other := l.signed("other_profile", payload)
	_, cert3 := verifyEnvelope(t, other, payload)
	if cert.Equal(cert3) {
		t.Fatal("profiles must not share a key")
	}
	pub := cert3.PublicKey.(*ecdsa.PublicKey)
	var env map[string]string
	_ = json.Unmarshal(raw, &env)
	sig, _ := base64.RawURLEncoding.DecodeString(env["signature"])
	digest := sha512.Sum384([]byte(env["protected"] + "." + env["payload"]))
	if ecdsa.Verify(pub, digest[:], new(big.Int).SetBytes(sig[:48]), new(big.Int).SetBytes(sig[48:])) {
		t.Fatal("a signature must not verify under another profile's certificate")
	}
}

func TestSignerValidityPeriodsUseTheProfileUnit(t *testing.T) {
	l := newSignerLab(t)
	for _, c := range []struct {
		unit string
		n    int
		want string
	}{{"DAYS", 10, "2026-11-16T12:00:00Z"}, {"MONTHS", 3, "2027-02-06T12:00:00Z"}, {"YEARS", 2, "2028-11-06T12:00:00Z"}} {
		name := "period_" + strings.ToLower(c.unit)
		l.profile(name, notation, map[string]any{"signatureValidityPeriod": map[string]any{"value": c.n, "type": c.unit}})
		id, _ := l.signed(name, []byte("x"))
		d := l.rest("GET", "/signing-jobs/"+id, nil)
		expect(t, d, 200, "")
		if got := time.Unix(int64(asFloat(d.body["signatureExpiresAt"])), 0).UTC().Format(time.RFC3339); got != c.want {
			t.Errorf("%s: expires %s, want %s", c.unit, got, c.want)
		}
	}
}

func asFloat(v any) float64 {
	n, _ := Number(v)
	return n
}

func TestSignerSignPayloadRefusalsChangeNothing(t *testing.T) {
	l := newSignerLab(t)
	l.profile("ok_profile", notation, nil)
	l.profile("lambda_profile", lambdaSigner, nil)
	l.profile("canceled_profile", notation, nil)
	expect(t, l.rest("DELETE", "/signing-profiles/canceled_profile", nil), 200, "")
	l.profile("revoked_profile", notation, nil)
	version := str(l.rest("GET", "/signing-profiles/revoked_profile", nil).body["profileVersion"])
	expect(t, l.rest("PUT", "/signing-profiles/revoked_profile/revoke", map[string]any{"profileVersion": version, "reason": "key lost", "effectiveTime": 1700000000}), 200, "")
	before := l.snapshot()
	good := map[string]any{"profileName": "ok_profile", "payload": []byte("x"), "payloadFormat": payloadType}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for key, value := range good {
			m[key] = value
		}
		if v == nil {
			delete(m, k)
		} else {
			m[k] = v
		}
		return m
	}
	for _, c := range []struct {
		name   string
		input  map[string]any
		status int
		code   string
	}{
		{"wrong payload format", with("payloadFormat", "application/json"), 400, "ValidationException"},
		{"missing payload format", with("payloadFormat", nil), 400, "ValidationException"},
		{"empty payload", with("payload", []byte{}), 400, "ValidationException"},
		{"payload over 4096 bytes", with("payload", bytes.Repeat([]byte("a"), 4097)), 400, "ValidationException"},
		{"missing payload", with("payload", nil), 400, "ValidationException"},
		{"payload that is not base64", with("payload", "***"), 400, "ValidationException"},
		{"profile name too short", with("profileName", "a"), 400, "ValidationException"},
		{"unknown profile", with("profileName", "no_such_profile"), 404, "ResourceNotFoundException"},
		{"lambda platform profile", with("profileName", "lambda_profile"), 400, "ValidationException"},
		{"canceled profile", with("profileName", "canceled_profile"), 400, "ValidationException"},
		{"revoked profile", with("profileName", "revoked_profile"), 400, "ValidationException"},
		{"profile of another account", with("profileOwner", "111111111111"), 400, "ValidationException"},
		{"malformed profile owner", with("profileOwner", "abc"), 400, "ValidationException"},
		{"member the operation does not have", with("platformId", notation), 400, "ValidationException"},
	} {
		r := l.rest("POST", "/signing-jobs/with-payload", c.input)
		if r.status != c.status || c.code != "" && r.code() != c.code {
			t.Errorf("%s: got %d %s %s", c.name, r.status, r.code(), r.raw)
		}
	}
	if after := l.snapshot(); after != before {
		t.Fatalf("refused requests changed state:\n%s\n%s", before, after)
	}
	var keys, jobs int
	_ = l.db.QueryRow("SELECT (SELECT count(*) FROM aws_signer_keys),(SELECT count(*) FROM aws_signer_jobs)").Scan(&keys, &jobs)
	if keys != 0 || jobs != 0 {
		t.Fatalf("keys %d jobs %d", keys, jobs)
	}
}

func TestSignerJobsAreDescribedListedAndPaged(t *testing.T) {
	l := newSignerLab(t)
	l.profile("page_profile", notation, map[string]any{"signingParameters": map[string]any{"team": "alpha"}})
	var ids []string
	for i := 0; i < 5; i++ {
		l.now = l.now.Add(time.Minute)
		r := l.call("us-east-1", fmt.Sprintf("user-%d", i%2), "POST", "/signing-jobs/with-payload", map[string]any{"profileName": "page_profile", "payload": []byte{byte(i + 1)}, "payloadFormat": payloadType})
		expect(t, r, 200, "")
		ids = append(ids, str(r.body["jobId"]))
	}
	d := l.rest("GET", "/signing-jobs/"+ids[1], nil)
	expect(t, d, 200, "")
	for k, v := range map[string]string{"jobId": ids[1], "status": "Succeeded", "platformId": notation, "profileName": "page_profile", "jobOwner": signerAccount, "jobInvoker": signerAccount, "requestedBy": "user-1"} {
		if d.body[k] != v {
			t.Errorf("%s = %v, want %s", k, d.body[k], v)
		}
	}
	if len(str(d.body["profileVersion"])) != 10 || d.body["platformDisplayName"] != "Notation for container registries" || d.body["createdAt"] != d.body["completedAt"] {
		t.Fatalf("job %v", d.body)
	}
	for _, absent := range []string{"source", "signedObject", "signingMaterial", "revocationRecord", "statusReason", "overrides", "signingParameters"} {
		if _, ok := d.body[absent]; ok {
			t.Errorf("%s must not be reported", absent)
		}
	}
	expect(t, l.rest("GET", "/signing-jobs/unknown-job", nil), 404, "ResourceNotFoundException")
	expect(t, l.call("ap-northeast-1", "", "GET", "/signing-jobs/"+ids[1], nil), 404, "ResourceNotFoundException")

	var seen []string
	token := ""
	pages := 0
	for {
		path := "/signing-jobs?maxResults=2"
		if token != "" {
			path += "&nextToken=" + url.QueryEscape(token)
		}
		r := l.rest("GET", path, nil)
		expect(t, r, 200, "")
		pages++
		for _, j := range r.body["jobs"].([]any) {
			job := j.(map[string]any)
			if job["isRevoked"] != false || job["profileName"] != "page_profile" {
				t.Fatalf("summary %v", job)
			}
			seen = append(seen, str(job["jobId"]))
		}
		token, _ = r.body["nextToken"].(string)
		if token == "" {
			break
		}
	}
	if pages != 3 || strings.Join(seen, ",") != strings.Join(ids, ",") {
		t.Fatalf("pages %d seen %v want %v", pages, seen, ids)
	}
	first := l.rest("GET", "/signing-jobs?maxResults=2", nil)
	tok := str(first.body["nextToken"])
	expect(t, l.rest("GET", "/signing-jobs?maxResults=2&status=Succeeded&nextToken="+url.QueryEscape(tok), nil), 400, "ValidationException")
	expect(t, l.call("ap-northeast-1", "", "GET", "/signing-jobs?maxResults=2&nextToken="+url.QueryEscape(tok), nil), 400, "ValidationException")
	expect(t, l.rest("GET", "/signing-jobs?nextToken=garbage", nil), 400, "ValidationException")
	for _, bad := range []string{"maxResults=0", "maxResults=26", "status=Done", "isRevoked=maybe", "signatureExpiresBefore=soon", "jobInvoker=1"} {
		expect(t, l.rest("GET", "/signing-jobs?"+bad, nil), 400, "ValidationException")
	}
	if all := l.rest("GET", "/signing-jobs", nil); len(all.body["jobs"].([]any)) != 5 || all.body["nextToken"] != nil {
		t.Fatalf("default page %v", all.body)
	}
	count := func(query string) int {
		r := l.rest("GET", "/signing-jobs?"+query, nil)
		expect(t, r, 200, "")
		return len(r.body["jobs"].([]any))
	}
	expires := func(i int) string {
		return fmt.Sprint(l.now.Add(-time.Duration(4-i)*time.Minute).AddDate(0, 135, 0).Unix())
	}
	for query, want := range map[string]int{
		"status=Succeeded": 5, "status=Failed": 0, "status=InProgress": 0, "platformId=" + notation: 5, "platformId=" + lambdaSigner: 0,
		"requestedBy=user-0": 3, "requestedBy=user-1": 2, "isRevoked=true": 0, "isRevoked=false": 5, "jobInvoker=" + signerAccount: 5, "jobInvoker=111111111111": 0,
		"signatureExpiresBefore=" + expires(2): 2, "signatureExpiresAfter=" + expires(2): 2,
		"requestedBy=user-0&status=Succeeded&isRevoked=false": 3,
	} {
		if got := count(query); got != want {
			t.Errorf("%s: %d jobs, want %d", query, got, want)
		}
	}
	expect(t, l.rest("PUT", "/signing-jobs/"+ids[0]+"/revoke", map[string]any{"reason": "bad build"}), 200, "")
	if count("isRevoked=true") != 1 || count("isRevoked=false") != 4 {
		t.Fatal("revocation filter")
	}
	d = l.rest("GET", "/signing-jobs/"+ids[0], nil)
	record := d.body["revocationRecord"].(map[string]any)
	if record["reason"] != "bad build" || record["revokedBy"] != "simulator-admin" || record["revokedAt"] == nil {
		t.Fatalf("revocation record %v", record)
	}
}

func TestSignerRevokeSignatureIsOnceAndExact(t *testing.T) {
	l := newSignerLab(t)
	l.profile("revoke_profile", notation, nil)
	id, _ := l.signed("revoke_profile", []byte("x"))
	before := l.snapshot()
	for _, c := range []struct {
		name   string
		path   string
		body   map[string]any
		status int
		code   string
	}{
		{"missing reason", "/signing-jobs/" + id + "/revoke", map[string]any{}, 400, "ValidationException"},
		{"empty reason", "/signing-jobs/" + id + "/revoke", map[string]any{"reason": ""}, 400, "ValidationException"},
		{"501 character reason", "/signing-jobs/" + id + "/revoke", map[string]any{"reason": strings.Repeat("r", 501)}, 400, "ValidationException"},
		{"unknown job", "/signing-jobs/nope/revoke", map[string]any{"reason": "r"}, 404, "ResourceNotFoundException"},
		{"job of another account", "/signing-jobs/" + id + "/revoke", map[string]any{"reason": "r", "jobOwner": "111111111111"}, 400, "ValidationException"},
		{"unmodeled member", "/signing-jobs/" + id + "/revoke", map[string]any{"reason": "r", "extra": 1}, 400, "ValidationException"},
	} {
		if r := l.rest("PUT", c.path, c.body); r.status != c.status || r.code() != c.code {
			t.Errorf("%s: got %d %s %s", c.name, r.status, r.code(), r.raw)
		}
	}
	expect(t, l.call("ap-northeast-1", "", "PUT", "/signing-jobs/"+id+"/revoke", map[string]any{"reason": "r"}), 404, "ResourceNotFoundException")
	if l.snapshot() != before {
		t.Fatal("refused revocations changed state")
	}
	expect(t, l.rest("PUT", "/signing-jobs/"+id+"/revoke", map[string]any{"reason": strings.Repeat("r", 500), "jobOwner": signerAccount}), 200, "")
	revoked := l.snapshot()
	expect(t, l.rest("PUT", "/signing-jobs/"+id+"/revoke", map[string]any{"reason": "again"}), 400, "ValidationException")
	if l.snapshot() != revoked {
		t.Fatal("a second revocation changed the record")
	}
}

func TestSignerProfileRevocationDrivesRevocationStatus(t *testing.T) {
	l := newSignerLab(t)
	created := l.profile("status_profile", notation, nil)
	version, profileARN, versionARN := str(created["profileVersion"]), str(created["arn"]), str(created["profileVersionArn"])
	id, _ := l.signed("status_profile", []byte("x"))
	jobARN := "arn:aws:signer:us-east-1:" + signerAccount + ":/signing-jobs/" + id
	effective := l.now.Add(-2 * time.Hour)
	status := func(at time.Time, profile, job string) []any {
		t.Helper()
		r := l.rest("GET", "/revocations?platformId="+notation+"&signatureTimestamp="+fmt.Sprint(at.Unix())+"&profileVersionArn="+url.QueryEscape(profile)+"&jobArn="+url.QueryEscape(job)+"&certificateHashes=abc&certificateHashes=def", nil)
		expect(t, r, 200, "")
		return r.body["revokedEntities"].([]any)
	}
	if got := status(l.now, versionARN, jobARN); len(got) != 0 {
		t.Fatalf("nothing is revoked yet: %v", got)
	}
	revoke := func(version string, extra map[string]any) reply {
		body := map[string]any{"profileVersion": version, "reason": "key compromise", "effectiveTime": effective.Unix()}
		for k, v := range extra {
			body[k] = v
		}
		return l.rest("PUT", "/signing-profiles/status_profile/revoke", body)
	}
	before := l.snapshot()
	expect(t, revoke("0000000000", nil), 404, "ResourceNotFoundException")
	expect(t, revoke("short", nil), 400, "ValidationException")
	expect(t, l.rest("PUT", "/signing-profiles/status_profile/revoke", map[string]any{"profileVersion": version, "reason": "r"}), 400, "ValidationException")
	expect(t, revoke(version, map[string]any{"reason": ""}), 400, "ValidationException")
	expect(t, revoke(version, map[string]any{"effectiveTime": "yesterday"}), 400, "ValidationException")
	// The engine clock and decoded timestamps have millisecond precision, so one
	// millisecond after now is the nearest future effective time.
	nextMilli := l.now.UnixMilli() + 1
	expect(t, revoke(version, map[string]any{"effectiveTime": json.Number(fmt.Sprintf("%d.%03d", nextMilli/1000, nextMilli%1000))}), 400, "ValidationException")
	expect(t, l.rest("PUT", "/signing-profiles/missing_profile/revoke", map[string]any{"profileVersion": version, "reason": "r", "effectiveTime": 1}), 404, "ResourceNotFoundException")
	expect(t, l.call("ap-northeast-1", "", "PUT", "/signing-profiles/status_profile/revoke", map[string]any{"profileVersion": version, "reason": "r", "effectiveTime": 1}), 404, "ResourceNotFoundException")
	if l.snapshot() != before {
		t.Fatal("refused profile revocations changed state")
	}
	expect(t, revoke(version, nil), 200, "")
	got := l.rest("GET", "/signing-profiles/status_profile", nil)
	record := got.body["revocationRecord"].(map[string]any)
	if got.body["status"] != "Revoked" || got.body["statusReason"] != "key compromise" || record["revokedBy"] != "simulator-admin" || asFloat(record["revocationEffectiveFrom"]) != float64(effective.Unix()) || record["revokedAt"] == nil {
		t.Fatalf("revoked profile %v", got.body)
	}
	if listed := l.rest("GET", "/signing-profiles", nil).body["profiles"].([]any); len(listed) != 1 || listed[0].(map[string]any)["status"] != "Revoked" {
		t.Fatalf("listing %v", listed)
	}
	revoked := l.snapshot()
	// A repeated revocation may move the effective time earlier or keep it, never later.
	expect(t, revoke(version, map[string]any{"effectiveTime": effective.Add(time.Second).Unix()}), 400, "ValidationException")
	expect(t, revoke("0000000000", nil), 404, "ResourceNotFoundException")
	if l.snapshot() != revoked {
		t.Fatal("refused repeats changed the revocation")
	}
	l.now = l.now.Add(time.Hour)
	l.call("us-east-1", "second-admin", "PUT", "/signing-profiles/status_profile/revoke", map[string]any{"profileVersion": version, "reason": "earlier", "effectiveTime": effective.Unix()})
	if g := l.rest("GET", "/signing-profiles/status_profile", nil); asFloat(g.body["revocationRecord"].(map[string]any)["revocationEffectiveFrom"]) != float64(effective.Unix()) || g.body["statusReason"] != "earlier" || g.body["revocationRecord"].(map[string]any)["revokedBy"] != "simulator-admin" {
		t.Fatalf("an equal effective time must keep the first revoker and replace the reason: %v", g.body)
	}
	earlier := effective.Add(-time.Hour)
	expect(t, revoke(version, map[string]any{"effectiveTime": earlier.Unix(), "reason": "moved"}), 200, "")
	g := l.rest("GET", "/signing-profiles/status_profile", nil)
	record = g.body["revocationRecord"].(map[string]any)
	if asFloat(record["revocationEffectiveFrom"]) != float64(earlier.Unix()) || g.body["statusReason"] != "moved" || record["revokedBy"] != "simulator-admin" || asFloat(record["revokedAt"]) != float64(l.now.Add(-time.Hour).Unix()) {
		t.Fatalf("moved revocation %v", g.body)
	}
	effective = earlier
	revoked = l.snapshot()
	expect(t, l.rest("DELETE", "/signing-profiles/status_profile", nil), 404, "ResourceNotFoundException")
	expect(t, l.sign("status_profile", []byte("y")), 400, "ValidationException")
	if l.snapshot() != revoked {
		t.Fatal("operations on a revoked profile changed it")
	}
	if g := l.rest("GET", "/signing-profiles/status_profile", nil); g.body["status"] != "Revoked" {
		t.Fatal("cancel must not move a revoked profile")
	}
	if got := status(effective.Add(time.Second), versionARN, jobARN); len(got) != 1 || got[0] != versionARN {
		t.Fatalf("signature after the effective time: %v", got)
	}
	for _, at := range []time.Time{effective, effective.Add(-time.Hour)} {
		if got := status(at, versionARN, jobARN); len(got) != 0 {
			t.Fatalf("signature not after the effective time must be trusted: %v", got)
		}
	}
	other := strings.TrimSuffix(versionARN, version) + "9999999999"
	if got := status(effective.Add(time.Hour), other, jobARN); len(got) != 0 {
		t.Fatalf("another version is not revoked: %v", got)
	}
	expect(t, l.rest("PUT", "/signing-jobs/"+id+"/revoke", map[string]any{"reason": "r"}), 200, "")
	if got := status(effective.Add(time.Hour), versionARN, jobARN); len(got) != 2 || got[0] != versionARN || got[1] != jobARN {
		t.Fatalf("profile and job: %v", got)
	}
	if got := status(effective.Add(time.Hour), strings.Replace(versionARN, "status_profile", "unknown_profile", 1), strings.Replace(jobARN, id, "unknown", 1)); len(got) != 0 {
		t.Fatalf("unknown entities are not revoked: %v", got)
	}
	_ = profileARN
	for name, query := range map[string]string{
		"platform":                   "platformId=" + url.QueryEscape("AWSIoT-X") + "&profileVersionArn=" + url.QueryEscape(versionARN) + "&jobArn=" + url.QueryEscape(jobARN),
		"profile ARN kind":           "platformId=" + notation + "&profileVersionArn=" + url.QueryEscape(jobARN) + "&jobArn=" + url.QueryEscape(jobARN),
		"profile without version":    "platformId=" + notation + "&profileVersionArn=" + url.QueryEscape(profileARN) + "&jobArn=" + url.QueryEscape(jobARN),
		"job ARN kind":               "platformId=" + notation + "&profileVersionArn=" + url.QueryEscape(versionARN) + "&jobArn=" + url.QueryEscape(versionARN),
		"other Region":               "platformId=" + notation + "&profileVersionArn=" + url.QueryEscape(strings.Replace(versionARN, "us-east-1", "ap-northeast-1", 1)) + "&jobArn=" + url.QueryEscape(jobARN),
		"other account":              "platformId=" + notation + "&profileVersionArn=" + url.QueryEscape(strings.Replace(versionARN, signerAccount, "111111111111", 1)) + "&jobArn=" + url.QueryEscape(jobARN),
		"empty job":                  "platformId=" + notation + "&profileVersionArn=" + url.QueryEscape(versionARN) + "&jobArn=" + url.QueryEscape("arn:aws:signer:us-east-1:"+signerAccount+":/signing-jobs/"),
		"job with a subpath":         "platformId=" + notation + "&profileVersionArn=" + url.QueryEscape(versionARN) + "&jobArn=" + url.QueryEscape(jobARN+"/x"),
		"profile with empty version": "platformId=" + notation + "&profileVersionArn=" + url.QueryEscape(profileARN+"/") + "&jobArn=" + url.QueryEscape(jobARN),
	} {
		r := l.rest("GET", "/revocations?signatureTimestamp=1700000000&certificateHashes=a&"+query, nil)
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: got %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	expect(t, l.rest("GET", "/revocations?platformId="+notation+"&profileVersionArn="+url.QueryEscape(versionARN)+"&jobArn="+url.QueryEscape(jobARN)+"&certificateHashes=a", nil), 400, "ValidationException")
}

func TestSignerOperationsAreAuthorizedBeforeAnythingIsRead(t *testing.T) {
	l := newSignerLab(t)
	created := l.profile("auth_profile", notation, nil)
	version, versionARN := str(created["profileVersion"]), str(created["profileVersionArn"])
	profileARN := str(created["arn"])
	id, _ := l.signed("auth_profile", []byte("x"))
	jobARN := "arn:aws:signer:us-east-1:" + signerAccount + ":/signing-jobs/" + id
	l.calls = nil
	signBody := map[string]any{"profileName": "auth_profile", "payload": []byte("p"), "payloadFormat": payloadType}
	revocation := "/revocations?platformId=" + notation + "&signatureTimestamp=1700000000&certificateHashes=a&profileVersionArn=" + url.QueryEscape(versionARN) + "&jobArn=" + url.QueryEscape(jobARN)
	type op struct {
		action, resource, method, path string
		body                           any
		missing                        func() reply
	}
	ops := []op{
		{"signer:SignPayload", profileARN, "POST", "/signing-jobs/with-payload", signBody, func() reply {
			return l.rest("POST", "/signing-jobs/with-payload", map[string]any{"profileName": "missing_profile", "payload": []byte("p"), "payloadFormat": payloadType})
		}},
		{"signer:DescribeSigningJob", jobARN, "GET", "/signing-jobs/" + id, nil, func() reply { return l.rest("GET", "/signing-jobs/missing", nil) }},
		{"signer:ListSigningJobs", "*", "GET", "/signing-jobs", nil, nil},
		{"signer:RevokeSignature", jobARN, "PUT", "/signing-jobs/" + id + "/revoke", map[string]any{"reason": "r"}, func() reply {
			return l.rest("PUT", "/signing-jobs/missing/revoke", map[string]any{"reason": "r"})
		}},
		{"signer:RevokeSigningProfile", profileARN, "PUT", "/signing-profiles/auth_profile/revoke", map[string]any{"profileVersion": version, "reason": "r", "effectiveTime": 1700000000}, func() reply {
			return l.rest("PUT", "/signing-profiles/missing_profile/revoke", map[string]any{"profileVersion": version, "reason": "r", "effectiveTime": 1700000000})
		}},
		{"signer:GetRevocationStatus", profileARN, "GET", revocation, nil, nil},
	}
	for _, o := range ops {
		// The caller is checked against the exact action and resource the service reference lists.
		before := l.snapshot()
		for _, decision := range []string{"implicitDeny", "explicit-deny"} {
			l.deny = map[string]string{o.action: decision}
			l.calls = nil
			r := l.rest(o.method, o.path, o.body)
			if r.status != 403 && r.status != 400 || r.code() != "AccessDeniedException" || r.header.Get("X-Simulator-IAM-Decision") != decision {
				t.Fatalf("%s %s: got %d %s %s", o.action, decision, r.status, r.code(), r.raw)
			}
			if !contains(l.calls, o.action+" "+o.resource) {
				t.Fatalf("%s was not checked against %s: %v", o.action, o.resource, l.calls)
			}
			if o.missing != nil {
				if r := o.missing(); r.code() != "AccessDeniedException" {
					t.Fatalf("%s discloses that a resource is missing before authorization: %s", o.action, r.raw)
				}
			}
		}
		if l.snapshot() != before {
			t.Fatalf("%s denied but changed state", o.action)
		}
		l.deny = map[string]string{}
	}
	// GetRevocationStatus needs both resources: allowing one is not enough.
	for _, resource := range []string{profileARN, jobARN} {
		l.deny = map[string]string{"signer:GetRevocationStatus " + resource: "explicit-deny"}
		if r := l.rest("GET", revocation, nil); r.code() != "AccessDeniedException" {
			t.Fatalf("denied %s still answered: %s", resource, r.raw)
		}
	}
	l.deny = map[string]string{}
	l.calls = nil
	expect(t, l.rest("GET", revocation, nil), 200, "")
	if !contains(l.calls, "signer:GetRevocationStatus "+profileARN) || !contains(l.calls, "signer:GetRevocationStatus "+jobARN) {
		t.Fatalf("calls %v", l.calls)
	}
	// Allowed: every operation works with exactly its action allowed and nothing else.
	l.deny = map[string]string{}
	for _, o := range ops[:3] {
		if r := l.rest(o.method, o.path, o.body); r.status != 200 {
			t.Fatalf("%s: %s", o.action, r.raw)
		}
	}
}

func contains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func TestSignerStateSurvivesARestartAndRegionsStayApart(t *testing.T) {
	l := newSignerLab(t)
	l.profile("restart_profile", notation, nil)
	version := str(l.rest("GET", "/signing-profiles/restart_profile", nil).body["profileVersion"])
	id, sig := l.signed("restart_profile", []byte("one"))
	_, cert := verifyEnvelope(t, sig, []byte("one"))
	revoked, _ := l.signed("restart_profile", []byte("two"))
	expect(t, l.rest("PUT", "/signing-jobs/"+revoked+"/revoke", map[string]any{"reason": "r"}), 200, "")
	before := l.snapshot()

	l.restart()
	if l.snapshot() != before {
		t.Fatal("reopening the database changed Signer state")
	}
	if d := l.rest("GET", "/signing-jobs/"+id, nil); d.status != 200 || d.body["status"] != "Succeeded" {
		t.Fatal(d.raw)
	}
	if list := l.rest("GET", "/signing-jobs?isRevoked=true", nil).body["jobs"].([]any); len(list) != 1 || list[0].(map[string]any)["jobId"] != revoked {
		t.Fatalf("revocation after restart %v", list)
	}
	_, after := l.signed("restart_profile", []byte("three"))
	_, cert2 := verifyEnvelope(t, after, []byte("three"))
	if !cert.Equal(cert2) {
		t.Fatal("the stored key must keep signing after a restart")
	}
	if len(l.engine.bindings) != 1 {
		t.Fatal("unexpected bindings")
	}
	expect(t, l.rest("PUT", "/signing-profiles/restart_profile/revoke", map[string]any{"profileVersion": version, "reason": "r", "effectiveTime": 1}), 200, "")
	l.restart()
	expect(t, l.sign("restart_profile", []byte("four")), 400, "ValidationException")

	// A profile with the same name in another Region is another profile with another key.
	tokyo := l.call("ap-northeast-1", "", "PUT", "/signing-profiles/restart_profile", map[string]any{"platformId": notation})
	expect(t, tokyo, 200, "")
	if !strings.Contains(str(tokyo.body["arn"]), ":ap-northeast-1:") {
		t.Fatal(tokyo.body)
	}
	tid := l.call("ap-northeast-1", "", "POST", "/signing-jobs/with-payload", map[string]any{"profileName": "restart_profile", "payload": []byte("t"), "payloadFormat": payloadType})
	expect(t, tid, 200, "")
	tsig, _ := base64.StdEncoding.DecodeString(str(tid.body["signature"]))
	_, tcert := verifyEnvelope(t, tsig, []byte("t"))
	if tcert.Equal(cert) {
		t.Fatal("Regions must not share keys")
	}
	if l.call("ap-northeast-1", "", "GET", "/signing-jobs", nil).body["jobs"].([]any)[0].(map[string]any)["jobId"] != tid.body["jobId"] || len(l.call("ap-northeast-1", "", "GET", "/signing-jobs", nil).body["jobs"].([]any)) != 1 {
		t.Fatal("Tokyo must list only its own job")
	}
	if len(l.rest("GET", "/signing-jobs", nil).body["jobs"].([]any)) != 3 {
		t.Fatal("us-east-1 must list only its own jobs")
	}
}

func TestSignerJobsAreKeptSixMonthsAfterTheSignatureExpiresAndEvaluatedOnRead(t *testing.T) {
	l := newSignerLab(t)
	// The signature of this profile expires one month after signing, so its job is visible for seven.
	l.profile("clock_profile", notation, map[string]any{"signatureValidityPeriod": map[string]any{"value": 1, "type": "MONTHS"}})
	first, _ := l.signed("clock_profile", []byte("a"))
	l.now = time.Date(2027, 6, 6, 11, 59, 59, 0, time.UTC)
	if r := l.rest("GET", "/signing-jobs/"+first, nil); r.status != 200 {
		t.Fatalf("a job is visible until six months after its signature expires: %s", r.raw)
	}
	l.now = time.Date(2027, 6, 6, 12, 0, 0, 0, time.UTC)
	expect(t, l.rest("GET", "/signing-jobs/"+first, nil), 404, "ResourceNotFoundException")
	expect(t, l.rest("PUT", "/signing-jobs/"+first+"/revoke", map[string]any{"reason": "r"}), 404, "ResourceNotFoundException")
	if jobs := l.rest("GET", "/signing-jobs", nil).body["jobs"].([]any); len(jobs) != 0 {
		t.Fatalf("expired job listed: %v", jobs)
	}
	var rows int
	_ = l.db.QueryRow("SELECT count(*) FROM aws_signer_jobs").Scan(&rows)
	if rows != 1 {
		t.Fatal("reading must not delete the expired row")
	}
	// The next signature removes the expired row, and the rule holds for a second period too.
	second, _ := l.signed("clock_profile", []byte("b"))
	_ = l.db.QueryRow("SELECT count(*) FROM aws_signer_jobs").Scan(&rows)
	if rows != 1 {
		t.Fatalf("%d rows", rows)
	}
	l.now = time.Date(2028, 1, 6, 11, 59, 59, 0, time.UTC)
	expect(t, l.rest("GET", "/signing-jobs/"+second, nil), 200, "")
	l.now = time.Date(2028, 1, 6, 12, 0, 0, 0, time.UTC)
	expect(t, l.rest("GET", "/signing-jobs/"+second, nil), 404, "ResourceNotFoundException")
	third, _ := l.signed("clock_profile", []byte("c"))
	expect(t, l.rest("GET", "/signing-jobs/"+third, nil), 200, "")
	l.now = l.now.AddDate(5, 0, 0)
	expect(t, l.rest("GET", "/signing-jobs/"+third, nil), 404, "ResourceNotFoundException")
	// The key outlives the jobs: the same certificate signs in the third period.
	_, sig := l.signed("clock_profile", []byte("d"))
	verifyEnvelope(t, sig, []byte("d"))
}

func TestSignerDefaultValidityKeepsAJobFor141Months(t *testing.T) {
	l := newSignerLab(t)
	l.profile("default_clock", notation, nil)
	id, _ := l.signed("default_clock", []byte("a"))
	l.now = time.Date(2038, 8, 6, 11, 59, 59, 0, time.UTC)
	expect(t, l.rest("GET", "/signing-jobs/"+id, nil), 200, "")
	l.now = time.Date(2038, 8, 6, 12, 0, 0, 0, time.UTC)
	expect(t, l.rest("GET", "/signing-jobs/"+id, nil), 404, "ResourceNotFoundException")
}

func TestSignerValidityPeriodsAndOverridesAreCheckedAtCreation(t *testing.T) {
	l := newSignerLab(t)
	for name, input := range map[string]map[string]any{
		"zero days":          {"signatureValidityPeriod": map[string]any{"value": 0, "type": "DAYS"}},
		"negative months":    {"signatureValidityPeriod": map[string]any{"value": -5, "type": "MONTHS"}},
		"missing value":      {"signatureValidityPeriod": map[string]any{"type": "YEARS"}},
		"missing type":       {"signatureValidityPeriod": map[string]any{"value": 3}},
		"empty period":       {"signatureValidityPeriod": map[string]any{}},
		"136 months":         {"signatureValidityPeriod": map[string]any{"value": 136, "type": "MONTHS"}},
		"12 years":           {"signatureValidityPeriod": map[string]any{"value": 12, "type": "YEARS"}},
		"4110 days":          {"signatureValidityPeriod": map[string]any{"value": 4110, "type": "DAYS"}},
		"2000000 days":       {"signatureValidityPeriod": map[string]any{"value": 2000000, "type": "DAYS"}},
		"100000 years":       {"signatureValidityPeriod": map[string]any{"value": 100000, "type": "YEARS"}},
		"fractional months":  {"signatureValidityPeriod": map[string]any{"value": 1.5, "type": "MONTHS"}},
		"unknown unit":       {"signatureValidityPeriod": map[string]any{"value": 1, "type": "HOURS"}},
		"override algorithm": {"overrides": map[string]any{"signingConfiguration": map[string]any{"encryptionAlgorithm": "RSA", "hashAlgorithm": "SHA1"}}},
		"override image":     {"overrides": map[string]any{"signingImageFormat": "JSONDetached"}},
		"empty override":     {"overrides": map[string]any{}},
		"override on lambda": {"platformId": lambdaSigner, "overrides": map[string]any{"signingImageFormat": "JSON"}},
	} {
		input["platformId"] = notation
		if p, ok := input["platformId"]; ok && name == "override on lambda" {
			input["platformId"] = lambdaSigner
			_ = p
		}
		before := l.snapshot()
		if r := l.rest("PUT", "/signing-profiles/refused_profile", input); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: got %d %s %s", name, r.status, r.code(), r.raw)
		}
		if l.snapshot() != before {
			t.Fatalf("%s: a refused profile changed state", name)
		}
	}
	for name, period := range map[string]map[string]any{"135 months": {"value": 135, "type": "MONTHS"}, "11 years": {"value": 11, "type": "YEARS"},
		"4109 days": {"value": 4109, "type": "DAYS"}, "1 day": {"value": 1, "type": "DAYS"}} {
		profile := "ok_" + strings.ReplaceAll(name, " ", "_")
		l.profile(profile, notation, map[string]any{"signatureValidityPeriod": period})
		id, _ := l.signed(profile, []byte("x"))
		d := l.rest("GET", "/signing-jobs/"+id, nil)
		if d.body["signatureExpiresAt"] == nil || asFloat(d.body["signatureExpiresAt"]) <= float64(l.now.Unix()) {
			t.Errorf("%s: no representable expiry in %v", name, d.body)
		}
	}
	g := l.rest("GET", "/signing-profiles/ok_1_day", nil)
	if g.body["platformDisplayName"] != "Notation for container registries" || g.body["overrides"] != nil {
		t.Fatal(g.body)
	}
	l.profile("lambda_display", lambdaSigner, nil)
	if l.rest("GET", "/signing-profiles/lambda_display", nil).body["platformDisplayName"] != "AWS Lambda" {
		t.Fatal("the Lambda display name is documented")
	}
}

func TestSignerProfilesStoredByAnEarlierReleaseAreRefusedForSigningNotFailed(t *testing.T) {
	// The earlier release accepted any period and any overrides. Such rows stay readable;
	// signing with them answers ValidationException instead of 500 or a silent wrong result.
	for name, statement := range map[string]string{
		"zero value":                `UPDATE aws_catalog_resources SET document=json_set(document,'$.signatureValidityPeriod.value',0) WHERE name='legacy_profile'`,
		"negative value":            `UPDATE aws_catalog_resources SET document=json_set(document,'$.signatureValidityPeriod.value',-5) WHERE name='legacy_profile'`,
		"unknown unit":              `UPDATE aws_catalog_resources SET document=json_set(document,'$.signatureValidityPeriod.type','HOURS') WHERE name='legacy_profile'`,
		"missing type":              `UPDATE aws_catalog_resources SET document=json_remove(document,'$.signatureValidityPeriod.type') WHERE name='legacy_profile'`,
		"missing value":             `UPDATE aws_catalog_resources SET document=json_remove(document,'$.signatureValidityPeriod.value') WHERE name='legacy_profile'`,
		"empty period":              `UPDATE aws_catalog_resources SET document=json_set(document,'$.signatureValidityPeriod',json('{}')) WHERE name='legacy_profile'`,
		"huge days":                 `UPDATE aws_catalog_resources SET document=json_set(document,'$.signatureValidityPeriod',json('{"value":2000000,"type":"DAYS"}')) WHERE name='legacy_profile'`,
		"huge years":                `UPDATE aws_catalog_resources SET document=json_set(document,'$.signatureValidityPeriod',json('{"value":100000,"type":"YEARS"}')) WHERE name='legacy_profile'`,
		"fractional value":          `UPDATE aws_catalog_resources SET document=json_set(document,'$.signatureValidityPeriod',json('{"value":1.5,"type":"MONTHS"}')) WHERE name='legacy_profile'`,
		"applied-looking overrides": `UPDATE aws_catalog_resources SET document=json_set(document,'$.overrides',json('{"signingConfiguration":{"encryptionAlgorithm":"RSA","hashAlgorithm":"SHA1"}}')) WHERE name='legacy_profile'`,
	} {
		t.Run(name, func(t *testing.T) {
			l := newSignerLab(t)
			l.profile("legacy_profile", notation, nil)
			inject(t, l.db, statement)
			before := l.snapshot()
			if r := l.sign("legacy_profile", []byte("y")); r.status != 400 || r.code() != "ValidationException" {
				t.Fatalf("got %d %s", r.status, r.raw)
			}
			if l.snapshot() != before {
				t.Fatal("a refused signature changed state")
			}
			if r := l.rest("GET", "/signing-profiles/legacy_profile", nil); r.status != 200 {
				t.Fatalf("the profile stays readable: %s", r.raw)
			}
		})
	}
}

func TestSignerProfileRevocationTakesNowAsTheLatestEffectiveTime(t *testing.T) {
	l := newSignerLab(t)
	l.now = l.now.Add(250 * time.Millisecond)
	version := str(l.profile("edge_profile", notation, nil)["profileVersion"])
	revoke := func(millis int64) reply {
		t.Helper()
		at := json.Number(fmt.Sprintf("%d.%03d", millis/1000, millis%1000))
		return l.rest("PUT", "/signing-profiles/edge_profile/revoke", map[string]any{"profileVersion": version, "reason": "edge", "effectiveTime": at})
	}
	before := l.snapshot()
	expect(t, revoke(l.now.UnixMilli()+1), 400, "ValidationException")
	if l.snapshot() != before {
		t.Fatal("a refused revocation changed state")
	}
	// The developer guide refuses only a future time, so now itself is accepted.
	expect(t, revoke(l.now.UnixMilli()), 200, "")
	if g := l.rest("GET", "/signing-profiles/edge_profile", nil); g.body["status"] != "Revoked" {
		t.Fatalf("revoked at now: %v", g.body)
	}
}

func TestSignerJobLimitIsPerRegionAndIgnoresExpiredJobs(t *testing.T) {
	l := newSignerLab(t)
	created := l.profile("limit_profile", notation, nil)
	arn := str(created["arn"])
	for i := 0; i < signerJobsPerRegion; i++ {
		visible := l.now.AddDate(2, 0, 0).UnixMilli()
		if i < 10 {
			visible = l.now.Add(-time.Hour).UnixMilli() // already expired
		}
		if _, err := l.db.Exec("INSERT INTO aws_signer_jobs(job_id,region,profile_arn,profile_name,profile_version,platform_id,seq,created_ms,expires_ms,visible_until_ms,requested_by) VALUES(?,?,?,?,?,?,?,?,?,?,?)",
			fmt.Sprintf("job-%04d", i), "us-east-1", arn, "limit_profile", "0123456789", notation, i+10, l.now.UnixMilli(), l.now.UnixMilli(), visible, "x"); err != nil {
			t.Fatal(err)
		}
	}
	// Ten expired rows are dropped first, so one more job fits and the 991st over the line is refused.
	for i := 0; i < 10; i++ {
		expect(t, l.sign("limit_profile", []byte("x")), 200, "")
	}
	before := l.snapshot()
	expect(t, l.sign("limit_profile", []byte("x")), 429, "TooManyRequestsException")
	if l.snapshot() != before {
		t.Fatal("a refused job changed state")
	}
	l.profile("tokyo_limit", notation, nil)
	if r := l.call("ap-northeast-1", "", "PUT", "/signing-profiles/tokyo_limit", map[string]any{"platformId": notation}); r.status != 200 {
		t.Fatal(r.raw)
	}
	expect(t, l.call("ap-northeast-1", "", "POST", "/signing-jobs/with-payload", map[string]any{"profileName": "tokyo_limit", "payload": []byte("x"), "payloadFormat": payloadType}), 200, "")
}

func TestSignerRowsOfThePreviousVersionAreReadAndDamageIsReported(t *testing.T) {
	l := newSignerLab(t)
	// The previous version stored only the profile row; it had no key or job table.
	if _, err := l.db.Exec("DROP TABLE aws_signer_jobs; DROP TABLE aws_signer_keys"); err != nil {
		t.Fatal(err)
	}
	l.profile("legacy_profile", notation, nil)
	l.profile("legacy_lambda", lambdaSigner, nil)
	l.profile("legacy_canceled", notation, nil)
	expect(t, l.rest("DELETE", "/signing-profiles/legacy_canceled", nil), 200, "")
	l.restart()
	if r := l.rest("GET", "/signing-profiles/legacy_profile", nil); r.status != 200 || r.body["status"] != "Active" {
		t.Fatal(r.raw)
	}
	_, sig := l.signed("legacy_profile", []byte("legacy"))
	verifyEnvelope(t, sig, []byte("legacy"))
	expect(t, l.sign("legacy_lambda", []byte("x")), 400, "ValidationException")
	expect(t, l.sign("legacy_canceled", []byte("x")), 400, "ValidationException")
	if list := l.rest("GET", "/signing-profiles", nil).body["profiles"].([]any); len(list) != 3 {
		t.Fatalf("old profiles must stay listed: %v", list)
	}

	// A damaged row is reported and left as it was, never replaced or promoted.
	for name, statement := range map[string]string{
		"key":              "UPDATE aws_signer_keys SET pkcs8=x'0102'",
		"certificate":      "UPDATE aws_signer_keys SET certificate=x'0102'",
		"profile status":   `UPDATE aws_catalog_resources SET document=json_set(document,'$.status','Weird') WHERE name='legacy_profile'`,
		"profile platform": `UPDATE aws_catalog_resources SET document=json_set(document,'$.platformId','Other') WHERE name='legacy_profile'`,
		"profile version":  `UPDATE aws_catalog_resources SET document=json_remove(document,'$.profileVersion') WHERE name='legacy_profile'`,
	} {
		t.Run(name, func(t *testing.T) {
			l := newSignerLab(t)
			l.profile("legacy_profile", notation, nil)
			l.signed("legacy_profile", []byte("x"))
			inject(t, l.db, statement)
			before := l.snapshot()
			if r := l.sign("legacy_profile", []byte("y")); r.status != 500 {
				t.Fatalf("got %d %s", r.status, r.raw)
			}
			if l.snapshot() != before {
				t.Fatal("a damaged row was changed")
			}
		})
	}
	t.Run("profile revocation", func(t *testing.T) {
		l := newSignerLab(t)
		created := l.profile("legacy_profile", notation, nil)
		inject(t, l.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.status','Revoked','$.revocationRecord',json('{"revocationEffectiveFrom":"never"}')) WHERE name='legacy_profile'`)
		before := l.snapshot()
		r := l.rest("GET", "/revocations?platformId="+notation+"&signatureTimestamp=1&certificateHashes=a&profileVersionArn="+url.QueryEscape(str(created["profileVersionArn"]))+"&jobArn="+url.QueryEscape("arn:aws:signer:us-east-1:"+signerAccount+":/signing-jobs/x"), nil)
		if r.status != 500 || l.snapshot() != before {
			t.Fatalf("got %d %s", r.status, r.raw)
		}
	})
}

func TestSignerUnboundOperationsStayUnimplemented(t *testing.T) {
	l := newSignerLab(t)
	l.profile("unbound_profile", notation, nil)
	for _, c := range []struct{ method, path string }{
		{"POST", "/signing-jobs"},
		{"GET", "/signing-platforms"},
		{"GET", "/signing-platforms/" + notation},
		{"POST", "/signing-profiles/unbound_profile/permissions"},
		{"GET", "/signing-profiles/unbound_profile/permissions"},
		{"DELETE", "/signing-profiles/unbound_profile/permissions/statement"},
	} {
		body := any(nil)
		if c.method == "POST" {
			body = map[string]any{}
		}
		if r := l.rest(c.method, c.path, body); r.status != 501 || r.code() != "UnknownOperationException" {
			t.Errorf("%s %s: got %d %s", c.method, c.path, r.status, r.raw)
		}
	}
}

func TestSignerStartupStoresNoRows(t *testing.T) {
	l := newSignerLab(t)
	var resources, jobs, keys int
	_ = l.db.QueryRow("SELECT (SELECT count(*) FROM aws_catalog_resources),(SELECT count(*) FROM aws_signer_jobs),(SELECT count(*) FROM aws_signer_keys)").Scan(&resources, &jobs, &keys)
	if resources+jobs+keys != 0 {
		t.Fatal(resources, jobs, keys)
	}
}

func TestSignerWritesSurviveStorageFaults(t *testing.T) {
	var jobID, profileVersion string
	setup := func(call func(l *signerLab) reply) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			l := &signerLab{t: t, db: db, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC), deny: map[string]string{}}
			l.restart()
			l.profile("fault_profile", notation, nil)
			jobID, _ = l.signed("fault_profile", []byte("seed"))
			profileVersion = str(l.rest("GET", "/signing-profiles/fault_profile", nil).body["profileVersion"])
			return func(context.Context) error {
				if r := call(l); r.status != 200 {
					return errors.New(r.raw)
				}
				return nil
			}
		}
	}
	version := func(*signerLab) string { return profileVersion }
	for name, call := range map[string]func(l *signerLab) reply{
		"SignPayload": func(l *signerLab) reply { return l.sign("fault_profile", []byte("x")) },
		"RevokeSigningProfile": func(l *signerLab) reply {
			return l.rest("PUT", "/signing-profiles/fault_profile/revoke", map[string]any{"profileVersion": version(l), "reason": "r", "effectiveTime": 1})
		},
		"RevokeSignature": func(l *signerLab) reply {
			return l.rest("PUT", "/signing-jobs/"+jobID+"/revoke", map[string]any{"reason": "r"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, setup(call))
			sweepFaultsMode(t, faultRecover, setup(call))
		})
	}
}

func TestSignerRequesterIsTheAuthenticatedPrincipal(t *testing.T) {
	l := newSignerLab(t)
	l.profile("who_profile", notation, nil)
	r := l.call("us-east-1", "arn:aws:iam::000000000000:user/alice", "POST", "/signing-jobs/with-payload", map[string]any{"profileName": "who_profile", "payload": []byte("x"), "payloadFormat": payloadType})
	expect(t, r, 200, "")
	d := l.rest("GET", "/signing-jobs/"+str(r.body["jobId"]), nil)
	if d.body["requestedBy"] != "arn:aws:iam::000000000000:user/alice" {
		t.Fatal(d.body)
	}
	if got := l.rest("GET", "/signing-jobs?requestedBy="+url.QueryEscape("arn:aws:iam::000000000000:user/alice"), nil).body["jobs"].([]any); len(got) != 1 {
		t.Fatal(got)
	}
}
