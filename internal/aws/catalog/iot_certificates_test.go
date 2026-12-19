package catalog

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// iotCall sends one AWS IoT request signed for region with extra headers.
func (h *harness) iotCall(region, method, path string, input any, headers map[string]string) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "iot", region)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return h.do(req)
}

func (h *harness) iotCert(method, path string, input any) reply {
	h.t.Helper()
	return h.iotCall("us-east-1", method, path, input, nil)
}

func (h *harness) iotPrincipal(method, path, principal string) reply {
	h.t.Helper()
	return h.iotCall("us-east-1", method, path, nil, map[string]string{"x-amzn-principal": principal})
}

// iotTestCert generates a self-signed certificate at run time.
func iotTestCert(t *testing.T, key any, public any) string {
	t.Helper()
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "device"},
		NotBefore: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func iotECDSACert(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return iotTestCert(t, key, &key.PublicKey)
}

func (h *harness) iotRegister(region, status string) (string, string) {
	h.t.Helper()
	input := map[string]any{"certificatePem": iotECDSACert(h.t)}
	if status != "" {
		input["status"] = status
	}
	r := h.iotCall(region, "POST", "/certificate/register-no-ca", input, nil)
	expect(h.t, r, 200, "")
	return str(r.body["certificateId"]), str(r.body["certificateArn"])
}

func (h *harness) iotPolicy(name string) {
	h.t.Helper()
	expect(h.t, h.iotCert("POST", "/policies/"+name, map[string]any{"policyDocument": `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"iot:Connect","Resource":"*"}]}`}), 200, "")
}

func (h *harness) iotCount(table string) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func TestIoTCreateKeysAndCertificateWireShape(t *testing.T) {
	h := newHarness(t, iotCore)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123e6, time.UTC)
	created := h.iotCert("POST", "/keys-and-certificate?setAsActive=true", nil)
	expect(t, created, 200, "")
	id := str(created.body["certificateId"])
	block, _ := pem.Decode([]byte(str(created.body["certificatePem"])))
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(block.Bytes)
	if id != hex.EncodeToString(sum[:]) || created.body["certificateArn"] != "arn:aws:iot:us-east-1:000000000000:cert/"+id {
		t.Fatalf("identity %v", created.body)
	}
	keyPair := created.body["keyPair"].(map[string]any)
	private, _ := pem.Decode([]byte(str(keyPair["PrivateKey"])))
	key, err := x509.ParsePKCS1PrivateKey(private.Bytes)
	if err != nil || key.N.BitLen() != 2048 || key.PublicKey.N.Cmp(cert.PublicKey.(*rsa.PublicKey).N) != 0 {
		t.Fatalf("key pair does not match the certificate: %v", err)
	}
	if public, _ := pem.Decode([]byte(str(keyPair["PublicKey"]))); public == nil || public.Type != "PUBLIC KEY" {
		t.Fatalf("public key %v", keyPair["PublicKey"])
	}
	if strings.Contains(h.rawCert(id), "PRIVATE") {
		t.Fatal("the private key must not be stored")
	}
	described := h.iotCert("GET", "/certificates/"+id, nil)
	expect(t, described, 200, "")
	d := described.body["certificateDescription"].(map[string]any)
	if d["status"] != "ACTIVE" || d["certificateMode"] != "DEFAULT" || d["ownedBy"] != "000000000000" || d["certificatePem"] != created.body["certificatePem"] {
		t.Fatalf("description %v", d)
	}
	if n, ok := d["creationDate"].(json.Number); !ok || n.String() != fmt.Sprintf("%d.123", h.now.Unix()) {
		t.Fatalf("creationDate must be epoch seconds with milliseconds, got %T %v", d["creationDate"], d["creationDate"])
	}
	validity := d["validity"].(map[string]any)
	if n, ok := validity["notAfter"].(json.Number); !ok || n.String() != fmt.Sprint(iotCertNotAfter.Unix()) {
		t.Fatalf("validity %v", validity)
	}
	inactive := h.iotCert("POST", "/keys-and-certificate", nil)
	if h.iotCert("GET", "/certificates/"+str(inactive.body["certificateId"]), nil).body["certificateDescription"].(map[string]any)["status"] != "INACTIVE" {
		t.Fatal("setAsActive defaults to an INACTIVE certificate")
	}
}

func (h *harness) rawCert(id string) string {
	var text string
	if err := h.db.QueryRow("SELECT pem FROM aws_iot_certificates WHERE id=?", id).Scan(&text); err != nil {
		h.t.Fatal(err)
	}
	return text
}

func TestIoTRegisterCertificateWithoutCAValidatesTheCertificate(t *testing.T) {
	h := newHarness(t, iotCore)
	good := iotECDSACert(t)
	weak, _ := rsa.GenerateKey(rand.Reader, 1024)
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	p224, _ := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	cases := map[string]string{
		"text before":    "note\n" + good,
		"two blocks":     good + good,
		"nul":            good + "\x00",
		"not a cert":     string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")})),
		"private key":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("junk")})),
		"rsa 1024":       iotTestCert(t, weak, &weak.PublicKey),
		"ed25519":        iotTestCert(t, edKey, edKey.Public()),
		"p224":           iotTestCert(t, p224, &p224.PublicKey),
		"trailing bytes": good + "x",
	}
	for name, text := range cases {
		r := h.iotCert("POST", "/certificate/register-no-ca", map[string]any{"certificatePem": text})
		if r.status != 400 || r.code() != "CertificateValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, h.iotCert("POST", "/certificate/register-no-ca", map[string]any{"certificatePem": good, "status": "REVOKED"}), 400, "InvalidRequestException")
	if h.iotCount("aws_iot_certificates") != 0 {
		t.Fatal("refused registrations must store nothing")
	}
	r := h.iotCert("POST", "/certificate/register-no-ca", map[string]any{"certificatePem": "\n" + good + "\n"})
	expect(t, r, 200, "")
	d := h.iotCert("GET", "/certificates/"+str(r.body["certificateId"]), nil).body["certificateDescription"].(map[string]any)
	if d["status"] != "INACTIVE" || d["certificateMode"] != "SNI_ONLY" {
		t.Fatalf("registered %v", d)
	}
	if n := d["validity"].(map[string]any)["notBefore"].(json.Number).String(); n != fmt.Sprint(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Unix()) {
		t.Fatalf("notBefore %s", n)
	}
	dup := h.iotCert("POST", "/certificate/register-no-ca", map[string]any{"certificatePem": good, "status": "ACTIVE"})
	expect(t, dup, 409, "ResourceAlreadyExistsException")
	if dup.body["resourceId"] != r.body["certificateId"] {
		t.Fatalf("duplicate %s", dup.raw)
	}
	// The same certificate may be registered in another Region.
	expect(t, h.iotCall("ap-northeast-1", "POST", "/certificate/register-no-ca", map[string]any{"certificatePem": good}, nil), 200, "")
	upper := strings.ToUpper(str(r.body["certificateId"]))
	expect(t, h.iotCert("GET", "/certificates/0x"+upper[2:], nil), 404, "ResourceNotFoundException")
	expect(t, h.iotCert("GET", "/certificates/"+upper, nil), 200, "")
}

func TestIoTCertificateStatusAndDeletionRules(t *testing.T) {
	h := newHarness(t, iotCore)
	id, arn := h.iotRegister("us-east-1", "ACTIVE")
	h.iotPolicy("p1")
	expect(t, h.iotCert("POST", "/things/t1", map[string]any{}), 200, "")
	expect(t, h.iotCert("PUT", "/certificates/"+id+"?newStatus=PENDING_TRANSFER", nil), 400, "InvalidRequestException")
	expect(t, h.iotCert("PUT", "/certificates/"+id+"?newStatus=REGISTER_INACTIVE", nil), 400, "InvalidRequestException")
	expect(t, h.iotCert("DELETE", "/certificates/"+id, nil), 406, "CertificateStateException")
	before := h.iotCert("GET", "/certificates/"+id, nil).body["certificateDescription"].(map[string]any)
	h.now = h.now.Add(time.Hour)
	expect(t, h.iotCert("PUT", "/certificates/"+id+"?newStatus=ACTIVE", nil), 200, "")
	same := h.iotCert("GET", "/certificates/"+id, nil).body["certificateDescription"].(map[string]any)
	if same["lastModifiedDate"] != before["lastModifiedDate"] || same["generationId"] != before["generationId"] {
		t.Fatal("an update to the current status changes nothing")
	}
	expect(t, h.iotCert("PUT", "/certificates/"+id+"?newStatus=INACTIVE", nil), 200, "")
	changed := h.iotCert("GET", "/certificates/"+id, nil).body["certificateDescription"].(map[string]any)
	if changed["status"] != "INACTIVE" || changed["lastModifiedDate"] == before["lastModifiedDate"] || changed["generationId"] == before["generationId"] {
		t.Fatalf("update %v", changed)
	}
	expect(t, h.iotCert("PUT", "/target-policies/p1", map[string]any{"target": arn}), 200, "")
	expect(t, h.iotPrincipal("PUT", "/things/t1/principals", arn), 200, "")
	expect(t, h.iotCert("DELETE", "/policies/p1", nil), 409, "DeleteConflictException")
	expect(t, h.iotCert("DELETE", "/things/t1", nil), 400, "InvalidRequestException")
	expect(t, h.iotCert("DELETE", "/certificates/"+id+"?forceDelete=true", nil), 409, "DeleteConflictException")
	expect(t, h.iotPrincipal("DELETE", "/things/t1/principals", arn), 200, "")
	expect(t, h.iotCert("DELETE", "/certificates/"+id, nil), 409, "DeleteConflictException")
	if h.iotCount("aws_iot_certificates") != 1 || h.iotCount("aws_iot_policy_targets") != 1 {
		t.Fatal("refused deletions change nothing")
	}
	expect(t, h.iotCert("PUT", "/certificates/"+id+"?newStatus=REVOKED", nil), 200, "")
	for _, status := range []string{"ACTIVE", "INACTIVE"} {
		expect(t, h.iotCert("PUT", "/certificates/"+id+"?newStatus="+status, nil), 406, "CertificateStateException")
	}
	expect(t, h.iotCert("PUT", "/certificates/"+id+"?newStatus=REVOKED", nil), 200, "")
	expect(t, h.iotCert("DELETE", "/certificates/"+id+"?forceDelete=true", nil), 200, "")
	if h.iotCount("aws_iot_certificates") != 0 || h.iotCount("aws_iot_policy_targets") != 0 {
		t.Fatal("forceDelete removes the certificate and its policy attachments")
	}
	expect(t, h.iotCert("GET", "/certificates/"+id, nil), 404, "ResourceNotFoundException")
	expect(t, h.iotCert("PUT", "/certificates/"+id+"?newStatus=ACTIVE", nil), 404, "ResourceNotFoundException")
	expect(t, h.iotCert("DELETE", "/certificates/"+id, nil), 404, "ResourceNotFoundException")
	expect(t, h.iotCert("DELETE", "/policies/p1", nil), 200, "")
	expect(t, h.iotCert("DELETE", "/things/t1", nil), 200, "")
}

func TestIoTPolicyAttachmentsAndLimit(t *testing.T) {
	h := newHarness(t, iotCore)
	id, arn := h.iotRegister("us-east-1", "")
	for i := range 11 {
		h.iotPolicy(fmt.Sprintf("p%02d", i))
	}
	expect(t, h.iotCert("PUT", "/target-policies/missing", map[string]any{"target": arn}), 404, "ResourceNotFoundException")
	expect(t, h.iotCert("PUT", "/target-policies/p00", map[string]any{"target": "arn:aws:iot:us-east-1:000000000000:cert/" + strings.Repeat("a", 64)}), 404, "ResourceNotFoundException")
	expect(t, h.iotCert("PUT", "/target-policies/p00", map[string]any{"target": "arn:aws:iot:us-east-1:000000000000:thinggroup/g"}), 400, "InvalidRequestException")
	expect(t, h.iotCert("PUT", "/target-policies/p00", map[string]any{"target": "us-east-1:cognito-id"}), 400, "InvalidRequestException")
	for i := range 10 {
		expect(t, h.iotCert("PUT", fmt.Sprintf("/target-policies/p%02d", i), map[string]any{"target": arn}), 200, "")
	}
	expect(t, h.iotCert("PUT", "/target-policies/p00", map[string]any{"target": arn}), 200, "")
	limit := h.iotCert("PUT", "/target-policies/p10", map[string]any{"target": arn})
	expect(t, limit, 410, "LimitExceededException")
	if h.iotCount("aws_iot_policy_targets") != 10 {
		t.Fatal("the eleventh policy must not be attached")
	}
	page := h.iotCert("POST", "/attached-policies/"+url.PathEscape(arn)+"?pageSize=4", nil)
	expect(t, page, 200, "")
	var names []string
	for page.status == 200 {
		for _, p := range page.body["policies"].([]any) {
			policy := p.(map[string]any)
			names = append(names, str(policy["policyName"]))
			if policy["policyArn"] != "arn:aws:iot:us-east-1:000000000000:policy/"+str(policy["policyName"]) {
				t.Fatalf("policy %v", policy)
			}
		}
		marker := str(page.body["nextMarker"])
		if marker == "" {
			break
		}
		page = h.iotCert("POST", "/attached-policies/"+url.PathEscape(arn)+"?pageSize=4&marker="+marker, nil)
	}
	if strings.Join(names, ",") != "p00,p01,p02,p03,p04,p05,p06,p07,p08,p09" {
		t.Fatalf("attached %v", names)
	}
	expect(t, h.iotCert("POST", "/attached-policies/"+url.PathEscape(arn)+"?recursive=true", nil), 200, "")
	targets := h.iotCert("POST", "/policy-targets/p03", nil)
	if list := targets.body["targets"].([]any); len(list) != 1 || list[0] != arn {
		t.Fatalf("targets %s", targets.raw)
	}
	expect(t, h.iotCert("POST", "/policy-targets/missing", nil), 404, "ResourceNotFoundException")
	expect(t, h.iotCert("POST", "/target-policies/p03", map[string]any{"target": arn}), 200, "")
	expect(t, h.iotCert("POST", "/target-policies/p03", map[string]any{"target": arn}), 200, "")
	expect(t, h.iotCert("POST", "/target-policies/missing", map[string]any{"target": arn}), 200, "")
	if list := h.iotCert("POST", "/policy-targets/p03", nil).body["targets"].([]any); len(list) != 0 {
		t.Fatal("detached policy still lists its target")
	}
	expect(t, h.iotCert("PUT", "/target-policies/p10", map[string]any{"target": arn}), 200, "")
	expect(t, h.iotCert("DELETE", "/policies/p03", nil), 200, "")
	expect(t, h.iotCert("POST", "/attached-policies/"+url.PathEscape("arn:aws:iot:us-east-1:000000000000:cert/"+strings.Repeat("b", 64)), nil), 404, "ResourceNotFoundException")
	_ = id
}

func TestIoTThingPrincipalsAndExclusiveThings(t *testing.T) {
	h := newHarness(t, iotCore)
	_, a := h.iotRegister("us-east-1", "ACTIVE")
	_, b := h.iotRegister("us-east-1", "ACTIVE")
	for _, name := range []string{"t1", "t2", "t3"} {
		expect(t, h.iotCert("POST", "/things/"+name, map[string]any{}), 200, "")
	}
	expect(t, h.iotPrincipal("PUT", "/things/missing/principals", a), 404, "ResourceNotFoundException")
	expect(t, h.iotPrincipal("PUT", "/things/t1/principals", "arn:aws:iot:us-east-1:000000000000:cert/"+strings.Repeat("c", 64)), 404, "ResourceNotFoundException")
	expect(t, h.iotPrincipal("PUT", "/things/t1/principals", "us-east-1:identity"), 400, "InvalidRequestException")
	expect(t, h.iotPrincipal("PUT", "/things/t1/principals?thingPrincipalType=EXCLUSIVE_THING", a), 200, "")
	expect(t, h.iotPrincipal("PUT", "/things/t2/principals", a), 400, "InvalidRequestException")
	expect(t, h.iotPrincipal("PUT", "/things/t2/principals?thingPrincipalType=EXCLUSIVE_THING", a), 400, "InvalidRequestException")
	expect(t, h.iotPrincipal("PUT", "/things/t1/principals", b), 200, "")
	expect(t, h.iotPrincipal("PUT", "/things/t2/principals", b), 200, "")
	expect(t, h.iotPrincipal("PUT", "/things/t3/principals?thingPrincipalType=EXCLUSIVE_THING", b), 400, "InvalidRequestException")
	if h.iotCount("aws_iot_thing_principals") != 3 {
		t.Fatal("refused attachments must store nothing")
	}
	first := h.iotCert("GET", "/things/t1/principals?maxResults=1", nil)
	if list := first.body["principals"].([]any); len(list) != 1 || list[0] != a || str(first.body["nextToken"]) == "" {
		t.Fatalf("first page %s", first.raw)
	}
	second := h.iotCert("GET", "/things/t1/principals?maxResults=1&nextToken="+str(first.body["nextToken"]), nil)
	if list := second.body["principals"].([]any); len(list) != 1 || list[0] != b || second.body["nextToken"] != nil {
		t.Fatalf("second page %s", second.raw)
	}
	expect(t, h.iotCert("GET", "/things/t2/principals?nextToken="+str(first.body["nextToken"]), nil), 400, "InvalidRequestException")
	expect(t, h.iotCert("GET", "/things/missing/principals", nil), 404, "ResourceNotFoundException")
	things := h.iotPrincipal("GET", "/principals/things", b)
	if list := things.body["things"].([]any); len(list) != 2 || list[0] != "t1" || list[1] != "t2" {
		t.Fatalf("things %s", things.raw)
	}
	expect(t, h.iotPrincipal("GET", "/principals/things", "arn:aws:iot:us-east-1:000000000000:cert/"+strings.Repeat("d", 64)), 404, "ResourceNotFoundException")
	// Detaching the exclusive thing frees the certificate for another thing.
	expect(t, h.iotPrincipal("DELETE", "/things/t1/principals", a), 200, "")
	expect(t, h.iotPrincipal("DELETE", "/things/t1/principals", a), 200, "")
	expect(t, h.iotPrincipal("DELETE", "/things/missing/principals", a), 404, "ResourceNotFoundException")
	expect(t, h.iotPrincipal("PUT", "/things/t2/principals", a), 200, "")
	// A thing is identified by its name only, never by its generated id.
	id := str(h.iotCert("GET", "/things/t3", nil).body["thingId"])
	expect(t, h.iotCert("GET", "/things/"+id+"/principals", nil), 404, "ResourceNotFoundException")
}

func TestIoTCertificateOperationsAuthorizeBeforeDisclosure(t *testing.T) {
	h := newHarness(t, iotCore)
	id, arn := h.iotRegister("us-east-1", "INACTIVE")
	h.iotPolicy("p")
	expect(t, h.iotCert("POST", "/things/t", map[string]any{}), 200, "")
	thingARN := "arn:aws:iot:us-east-1:000000000000:thing/t"
	policyARN := "arn:aws:iot:us-east-1:000000000000:policy/p"
	escaped := url.PathEscape(arn)
	type call struct {
		action, resource string
		send             func() reply
	}
	calls := []call{
		{"iot:CreateKeysAndCertificate", "*", func() reply { return h.iotCert("POST", "/keys-and-certificate", nil) }},
		{"iot:RegisterCertificateWithoutCA", "*", func() reply {
			return h.iotCert("POST", "/certificate/register-no-ca", map[string]any{"certificatePem": iotECDSACert(t)})
		}},
		{"iot:DescribeCertificate", arn, func() reply { return h.iotCert("GET", "/certificates/"+id, nil) }},
		{"iot:ListCertificates", "*", func() reply { return h.iotCert("GET", "/certificates", nil) }},
		{"iot:UpdateCertificate", arn, func() reply { return h.iotCert("PUT", "/certificates/"+id+"?newStatus=REVOKED", nil) }},
		{"iot:DeleteCertificate", arn, func() reply { return h.iotCert("DELETE", "/certificates/"+id, nil) }},
		{"iot:AttachPolicy", arn, func() reply { return h.iotCert("PUT", "/target-policies/p", map[string]any{"target": arn}) }},
		{"iot:DetachPolicy", arn, func() reply { return h.iotCert("POST", "/target-policies/p", map[string]any{"target": arn}) }},
		{"iot:ListAttachedPolicies", "*", func() reply { return h.iotCert("POST", "/attached-policies/"+escaped, nil) }},
		{"iot:ListTargetsForPolicy", policyARN, func() reply { return h.iotCert("POST", "/policy-targets/p", nil) }},
		{"iot:AttachThingPrincipal", arn, func() reply { return h.iotPrincipal("PUT", "/things/t/principals", arn) }},
		{"iot:DetachThingPrincipal", arn, func() reply { return h.iotPrincipal("DELETE", "/things/t/principals", arn) }},
		{"iot:ListThingPrincipals", thingARN, func() reply { return h.iotCert("GET", "/things/t/principals", nil) }},
		{"iot:ListPrincipalThings", arn, func() reply { return h.iotPrincipal("GET", "/principals/things", arn) }},
	}
	state := func() string {
		var out []string
		for _, table := range []string{"aws_iot_certificates", "aws_iot_policy_targets", "aws_iot_thing_principals"} {
			rows, err := h.db.Query("SELECT * FROM " + table + " ORDER BY 1,2,3")
			if err != nil {
				t.Fatal(err)
			}
			columns, _ := rows.Columns()
			for rows.Next() {
				values := make([]any, len(columns))
				pointers := make([]any, len(columns))
				for i := range values {
					pointers[i] = &values[i]
				}
				_ = rows.Scan(pointers...)
				out = append(out, fmt.Sprint(values...))
			}
			rows.Close()
		}
		return strings.Join(out, "\n")
	}
	original := h.engine.cfg.Authorize
	for _, c := range calls {
		for _, decision := range []string{"explicit-deny", "implicit-deny"} {
			before := state()
			h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
				if action == c.action {
					return decision, nil
				}
				return original(ctx, principal, action, resource)
			}
			r := c.send()
			if r.status != 403 || r.code() != "AccessDeniedException" {
				t.Fatalf("%s %s: %d %s", c.action, decision, r.status, r.raw)
			}
			if state() != before {
				t.Fatalf("%s %s changed state", c.action, decision)
			}
		}
		h.engine.cfg.Authorize = original
		h.policy.calls = nil
		if r := c.send(); r.status >= 500 {
			t.Fatalf("%s allowed: %d %s", c.action, r.status, r.raw)
		}
		var checked []string
		for _, line := range h.policy.calls {
			checked = append(checked, strings.SplitN(line, " ", 2)[1])
		}
		if len(checked) != 1 || checked[0] != c.action+" "+c.resource {
			t.Fatalf("%s authorized %v, want exactly %s on %s", c.action, checked, c.action, c.resource)
		}
	}
	// A denied caller learns nothing about a certificate that does not exist.
	h.policy.deny["iot:DescribeCertificate"] = true
	expect(t, h.iotCert("GET", "/certificates/"+strings.Repeat("e", 64), nil), 403, "AccessDeniedException")
}

func TestIoTCertificatesAreIsolatedByRegion(t *testing.T) {
	h := newHarness(t, iotCore)
	id, arn := h.iotRegister("us-east-1", "ACTIVE")
	h.iotPolicy("p")
	expect(t, h.iotCall("ap-northeast-1", "POST", "/policies/p", map[string]any{"policyDocument": `{"Statement":[]}`}, nil), 200, "")
	expect(t, h.iotCall("ap-northeast-1", "POST", "/things/t", map[string]any{}, nil), 200, "")
	expect(t, h.iotCall("ap-northeast-1", "GET", "/certificates/"+id, nil, nil), 404, "ResourceNotFoundException")
	if list := h.iotCall("ap-northeast-1", "GET", "/certificates", nil, nil).body["certificates"].([]any); len(list) != 0 {
		t.Fatal("certificates of another Region are listed")
	}
	before := h.iotCount("aws_iot_policy_targets") + h.iotCount("aws_iot_thing_principals")
	expect(t, h.iotCall("ap-northeast-1", "PUT", "/target-policies/p", map[string]any{"target": arn}, nil), 404, "ResourceNotFoundException")
	expect(t, h.iotCall("ap-northeast-1", "PUT", "/things/t/principals", nil, map[string]string{"x-amzn-principal": arn}), 404, "ResourceNotFoundException")
	expect(t, h.iotCall("ap-northeast-1", "POST", "/attached-policies/"+url.PathEscape(arn), nil, nil), 404, "ResourceNotFoundException")
	expect(t, h.iotCall("ap-northeast-1", "GET", "/principals/things", nil, map[string]string{"x-amzn-principal": arn}), 404, "ResourceNotFoundException")
	expect(t, h.iotCall("ap-northeast-1", "POST", "/target-policies/p", map[string]any{"target": arn}, nil), 200, "")
	foreign := strings.Replace(arn, "000000000000", "111111111111", 1)
	expect(t, h.iotCert("PUT", "/target-policies/p", map[string]any{"target": foreign}), 404, "ResourceNotFoundException")
	if h.iotCount("aws_iot_policy_targets")+h.iotCount("aws_iot_thing_principals") != before {
		t.Fatal("a certificate of another Region or account was attached")
	}
	expect(t, h.iotCert("PUT", "/target-policies/p", map[string]any{"target": arn}), 200, "")
	expect(t, h.iotCall("ap-northeast-1", "POST", "/target-policies/p", map[string]any{"target": arn}, nil), 200, "")
	if h.iotCount("aws_iot_policy_targets") != 1 {
		t.Fatal("a detach in another Region removed this Region's attachment")
	}
	expect(t, h.iotCall("ap-northeast-1", "DELETE", "/policies/p", nil, nil), 200, "")
	expect(t, h.iotCert("DELETE", "/policies/p", nil), 409, "DeleteConflictException")
}

func TestIoTListCertificatesPagesInBothOrders(t *testing.T) {
	h := newHarness(t, iotCore)
	var ids []string
	for range 5 {
		id, _ := h.iotRegister("us-east-1", "")
		ids = append(ids, id)
	}
	read := func(query string) []string {
		var got []string
		marker := ""
		for {
			path := "/certificates?pageSize=2" + query
			if marker != "" {
				path += "&marker=" + marker
			}
			r := h.iotCert("GET", path, nil)
			expect(t, r, 200, "")
			for _, c := range r.body["certificates"].([]any) {
				cert := c.(map[string]any)
				if _, ok := cert["creationDate"].(json.Number); !ok || cert["certificateMode"] != "SNI_ONLY" || cert["status"] != "INACTIVE" {
					t.Fatalf("summary %v", cert)
				}
				got = append(got, str(cert["certificateId"]))
			}
			marker = str(r.body["nextMarker"])
			if marker == "" {
				return got
			}
		}
	}
	if got := read("&isAscendingOrder=true"); strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Fatalf("ascending %v", got)
	}
	descending := read("")
	for i := range ids {
		if descending[i] != ids[len(ids)-1-i] {
			t.Fatalf("descending %v", descending)
		}
	}
	first := h.iotCert("GET", "/certificates?pageSize=2", nil)
	expect(t, h.iotCert("GET", "/certificates?isAscendingOrder=true&marker="+str(first.body["nextMarker"]), nil), 400, "InvalidRequestException")
	expect(t, h.iotCert("GET", "/certificates?marker=00", nil), 400, "InvalidRequestException")
	if list := h.iotCert("GET", "/certificates", nil).body["certificates"].([]any); len(list) != 5 {
		t.Fatal("the default page holds 25 certificates")
	}
	// A token stays valid when the certificate it continues after is deleted.
	expect(t, h.iotCert("DELETE", "/certificates/"+ids[3], nil), 200, "")
	next := h.iotCert("GET", "/certificates?pageSize=2&marker="+str(first.body["nextMarker"]), nil)
	if list := next.body["certificates"].([]any); len(list) != 2 || list[0].(map[string]any)["certificateId"] != ids[2] {
		t.Fatalf("after delete %s", next.raw)
	}
}

func TestIoTCertificateStateSurvivesRestartAndUpgrade(t *testing.T) {
	h := newHarness(t, iotCore)
	// Rows the previous release stored: a thing and a policy, with no
	// certificate tables yet.
	h.iotPolicy("legacy")
	expect(t, h.iotCert("POST", "/things/legacy-thing", map[string]any{"attributePayload": map[string]any{"attributes": map[string]any{"a": "b"}}}), 200, "")
	for _, table := range []string{"aws_iot_thing_principals", "aws_iot_policy_targets", "aws_iot_certificates"} {
		if _, err := h.db.Exec("DROP TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	restart := func() {
		engine, err := New(h.db, h.engine.cfg, []*Service{iotCore})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
	}
	restart()
	_, arn := h.iotRegister("us-east-1", "ACTIVE")
	expect(t, h.iotCert("PUT", "/target-policies/legacy", map[string]any{"target": arn}), 200, "")
	expect(t, h.iotPrincipal("PUT", "/things/legacy-thing/principals", arn), 200, "")
	restart()
	if list := h.iotCert("GET", "/things/legacy-thing/principals", nil).body["principals"].([]any); len(list) != 1 || list[0] != arn {
		t.Fatal("thing principals did not survive a restart")
	}
	if list := h.iotCert("POST", "/policy-targets/legacy", nil).body["targets"].([]any); len(list) != 1 {
		t.Fatal("policy targets did not survive a restart")
	}
	if list := h.iotCert("GET", "/certificates", nil).body["certificates"].([]any); len(list) != 1 || list[0].(map[string]any)["status"] != "ACTIVE" {
		t.Fatal("certificates did not survive a restart")
	}
}

func TestIoTConcurrentAttachmentsRespectTheLimit(t *testing.T) {
	h := newHarness(t, iotCore)
	id, arn := h.iotRegister("us-east-1", "INACTIVE")
	for i := range 20 {
		h.iotPolicy(fmt.Sprintf("c%02d", i))
	}
	var wg sync.WaitGroup
	results := make(chan reply, 40)
	for i := range 20 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			results <- h.iotCert("PUT", fmt.Sprintf("/target-policies/c%02d", i), map[string]any{"target": arn})
		}()
		go func() {
			defer wg.Done()
			status := []string{"ACTIVE", "INACTIVE"}[i%2]
			results <- h.iotCert("PUT", "/certificates/"+id+"?newStatus="+status, nil)
		}()
	}
	wg.Wait()
	close(results)
	ok, limited := 0, 0
	for r := range results {
		switch {
		case r.status >= 500:
			t.Fatalf("concurrent request failed: %d %s", r.status, r.raw)
		case r.status == 410:
			limited++
		case r.status == 200:
			ok++
		}
	}
	if h.iotCount("aws_iot_policy_targets") != 10 || limited != 10 || ok != 30 {
		t.Fatalf("attached %d, limited %d, ok %d", h.iotCount("aws_iot_policy_targets"), limited, ok)
	}
}

func TestIoTUnboundCertificateOperationsAnswer501(t *testing.T) {
	h := newHarness(t, iotCore)
	expect(t, h.iotCert("POST", "/certificate/register", map[string]any{"certificatePem": "x"}), 501, "UnknownOperationException")
	expect(t, h.iotCert("POST", "/policies/p/version", map[string]any{"policyDocument": "{}"}), 501, "UnknownOperationException")
	expect(t, h.iotCert("POST", "/cacertificate", map[string]any{"caCertificate": "x"}), 501, "UnknownOperationException")
}

func TestIoTCreatePolicyWithTagsIsAuthorizedAsTagResource(t *testing.T) {
	h := newHarness(t, iotCore)
	document := `{"Statement":[{"Effect":"Allow","Action":"iot:Connect","Resource":"*"}]}`
	tagged := map[string]any{"policyDocument": document, "tags": []any{map[string]any{"Key": "team", "Value": "a"}}}
	h.policy.deny["iot:TagResource arn:aws:iot:us-east-1:000000000000:policy/denied"] = true
	expect(t, h.iotCert("POST", "/policies/denied", tagged), 403, "AccessDeniedException")
	expect(t, h.iotCert("GET", "/policies/denied", nil), 404, "ResourceNotFoundException")
	h.policy.calls = nil
	expect(t, h.iotCert("POST", "/policies/allowed", tagged), 200, "")
	if strings.Join(h.policy.calls, "|") != "simulator-admin iot:CreatePolicy arn:aws:iot:us-east-1:000000000000:policy/allowed|simulator-admin iot:TagResource arn:aws:iot:us-east-1:000000000000:policy/allowed" {
		t.Fatalf("calls %v", h.policy.calls)
	}
	h.policy.deny["iot:TagResource"] = true
	h.policy.calls = nil
	expect(t, h.iotCert("POST", "/policies/untagged", map[string]any{"policyDocument": document}), 200, "")
	if len(h.policy.calls) != 1 {
		t.Fatalf("a create without tags checks only iot:CreatePolicy: %v", h.policy.calls)
	}
}

func TestIoTRefusesUnsupportedSignatureAlgorithmsAndMalformedPrincipals(t *testing.T) {
	h := newHarness(t, iotCore)
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	template := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "sha1"}, SignatureAlgorithm: x509.SHA1WithRSA,
		NotBefore: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2036, 1, 1, 0, 0, 0, 0, time.UTC)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	sha1 := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	expect(t, h.iotCert("POST", "/certificate/register-no-ca", map[string]any{"certificatePem": sha1}), 400, "CertificateValidationException")
	h.iotPolicy("p")
	expect(t, h.iotCert("POST", "/things/t", map[string]any{}), 200, "")
	group := "arn:aws:iot:us-east-1:000000000000:thinggroup/g"
	expect(t, h.iotCert("POST", "/target-policies/p", map[string]any{"target": group}), 400, "InvalidRequestException")
	expect(t, h.iotCert("POST", "/attached-policies/"+url.PathEscape(group), nil), 400, "InvalidRequestException")
	expect(t, h.iotPrincipal("DELETE", "/things/t/principals", "us-east-1:identity"), 400, "InvalidRequestException")
	expect(t, h.iotPrincipal("GET", "/principals/things", "us-east-1:identity"), 400, "InvalidRequestException")
	if len(h.policy.calls) != 2 {
		t.Fatalf("malformed requests must be refused before authorization: %v", h.policy.calls)
	}
}

func TestIoTSimulatorBudgetsRefuseWithoutChange(t *testing.T) {
	h := newHarness(t, iotCore)
	expect(t, h.iotCert("POST", "/things/t", map[string]any{}), 200, "")
	// Fill the Region to the certificate and attachment budgets directly.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10000)
		INSERT INTO aws_iot_certificates SELECT 'us-east-1', printf('%064x', i), 'INACTIVE', 'SNI_ONLY', 'x', 0, 0, 0, 0, 'g', 1000000+i FROM n`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec(`INSERT INTO aws_iot_thing_principals SELECT region, 'arn:aws:iot:us-east-1:000000000000:thing/t', id, 0, seq FROM aws_iot_certificates`); err != nil {
		t.Fatal(err)
	}
	expect(t, h.iotCert("POST", "/certificate/register-no-ca", map[string]any{"certificatePem": iotECDSACert(t)}), 400, "InvalidRequestException")
	if h.iotCount("aws_iot_certificates") != 10000 {
		t.Fatal("a certificate beyond the budget was stored")
	}
	_, other := h.iotRegister("ap-northeast-1", "")
	expect(t, h.iotCall("ap-northeast-1", "POST", "/things/t", map[string]any{}, nil), 200, "")
	expect(t, h.iotCall("ap-northeast-1", "PUT", "/things/t/principals", nil, map[string]string{"x-amzn-principal": other}), 200, "")
	if _, err := h.db.Exec("DELETE FROM aws_iot_thing_principals WHERE region='us-east-1' AND certificate=?", fmt.Sprintf("%064x", 1)); err != nil {
		t.Fatal(err)
	}
	expect(t, h.iotCert("POST", "/things/u", map[string]any{}), 200, "")
	expect(t, h.iotPrincipal("PUT", "/things/u/principals", "arn:aws:iot:us-east-1:000000000000:cert/"+fmt.Sprintf("%064x", 1)), 200, "")
	expect(t, h.iotPrincipal("PUT", "/things/u/principals", "arn:aws:iot:us-east-1:000000000000:cert/"+fmt.Sprintf("%064x", 2)), 400, "InvalidRequestException")
	if h.iotCount("aws_iot_thing_principals") != 10001 {
		t.Fatal("an attachment beyond the budget was stored")
	}
}

func TestIoTListsRejectForeignPaginationTokens(t *testing.T) {
	h := newHarness(t, iotCore)
	_, arn := h.iotRegister("us-east-1", "ACTIVE")
	h.iotPolicy("p")
	expect(t, h.iotCert("PUT", "/target-policies/p", map[string]any{"target": arn}), 200, "")
	expect(t, h.iotCert("POST", "/things/t", map[string]any{}), 200, "")
	expect(t, h.iotPrincipal("PUT", "/things/t/principals", arn), 200, "")
	h.iotPolicy("q")
	expect(t, h.iotCert("PUT", "/target-policies/q", map[string]any{"target": arn}), 200, "")
	// A real marker from ListAttachedPolicies is foreign to the other two lists.
	foreign := str(h.iotCert("POST", "/attached-policies/"+url.PathEscape(arn)+"?pageSize=1", nil).body["nextMarker"])
	if foreign == "" {
		t.Fatal("the first page must carry a marker")
	}
	expect(t, h.iotCert("POST", "/attached-policies/"+url.PathEscape(arn)+"?marker=bogus", nil), 400, "InvalidRequestException")
	for _, token := range []string{"bogus", url.QueryEscape(foreign)} {
		expect(t, h.iotCert("POST", "/policy-targets/p?marker="+token, nil), 400, "InvalidRequestException")
		expect(t, h.iotPrincipal("GET", "/principals/things?nextToken="+token, arn), 400, "InvalidRequestException")
	}
}

func TestIoTCreateKeysAndCertificateRefusedOverBudget(t *testing.T) {
	for _, tc := range []struct {
		name, fill string
	}{
		{"count", `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10000)
			INSERT INTO aws_iot_certificates SELECT 'us-east-1', printf('%064x', i), 'INACTIVE', 'SNI_ONLY', 'x', 0, 0, 0, 0, 'g', 1000000+i FROM n`},
		// The PEM byte budget is per team, so another Region's bytes count too.
		{"bytes", `INSERT INTO aws_iot_certificates VALUES('ap-northeast-1', printf('%064x', 1), 'INACTIVE', 'SNI_ONLY', CAST(zeroblob(33554000) AS TEXT), 0, 0, 0, 0, 'g', 1000001)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, iotCore)
			if _, err := h.db.Exec(tc.fill); err != nil {
				t.Fatal(err)
			}
			before := h.iotCount("aws_iot_certificates")
			refused := h.iotCert("POST", "/keys-and-certificate?setAsActive=true", nil)
			expect(t, refused, 400, "InvalidRequestException")
			if _, leaked := refused.body["keyPair"]; leaked || h.iotCount("aws_iot_certificates") != before {
				t.Fatalf("a refused create stored a certificate or returned keys: %s", refused.raw)
			}
		})
	}
}
