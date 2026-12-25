package binaryauthorization

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type object = map[string]any
type list = []any

type service struct {
	*testing.T
	engine *Engine
	store  *core.Store
	caller string
}

func start(t *testing.T, path string) *service {
	t.Helper()
	store, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	s := &service{T: t, store: store, caller: "owner"}
	s.engine, err = New(store.Database(), Config{Project: "p", Owner: "owner",
		Subject: func(context.Context) (string, bool) { return s.caller, true }, Now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// call sends a request. The path is one of Container Analysis when it is about
// notes or occurrences.
func (s *service) call(want int, method, path string, body any) object {
	s.Helper()
	raw, isText := body.(string)
	if !isText && body != nil {
		encoded, _ := json.Marshal(body)
		raw = string(encoded)
	}
	prefix := Prefix
	if strings.HasPrefix(path, "notes") || strings.HasPrefix(path, "occurrences") {
		prefix = AnalysisPrefix
	}
	r := httptest.NewRequest(method, prefix+"projects/p/"+path, bytes.NewReader([]byte(raw)))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, r)
	reply := object{}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != want {
		s.Fatalf("%s %s: %d %.2000s", method, path, w.Code, w.Body)
	}
	return reply
}

func (s *service) refused(want int, text, method, path string, body any) {
	s.Helper()
	reply := s.call(want, method, path, body)
	if message := reply["error"].(object)["message"].(string); !strings.Contains(message, text) {
		s.Fatalf("%s %s is refused with %q, not with %q", method, path, message, text)
	}
}

func same(t *testing.T, got, want any) {
	t.Helper()
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if !bytes.Equal(a, b) {
		t.Fatalf("got  %s\nwant %s", a, b)
	}
}

func publicPEM(t *testing.T, key crypto.Signer) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func sign(t *testing.T, key crypto.Signer, message []byte, options crypto.SignerOpts) []byte {
	t.Helper()
	h := options.HashFunc().New()
	h.Write(message)
	made, err := key.Sign(rand.Reader, h.Sum(nil), options)
	if err != nil {
		t.Fatal(err)
	}
	return made
}

func payload(digest string) []byte {
	return fmt.Appendf(nil, `{"critical":{"identity":{"docker-reference":"gcr.io/p/app"},"image":{"docker-manifest-digest":%q},"type":"Google Cloud BinAuthz container signature"}}`, digest)
}

func attest(id string, payload, signature []byte) object {
	return object{"serializedPayload": payload, "signatures": list{object{"publicKeyId": id, "signature": signature}}}
}

var (
	digest = "sha256:" + strings.Repeat("ab", 32)
	other  = "sha256:" + strings.Repeat("cd", 32)
)

const imageName = "gcr.io/p/app"

// Every algorithm verifies its own signatures and nothing else. The first key
// and its ID are from a guide of Google.
func TestAlgorithms(t *testing.T) {
	documented := publicKey{PEM: "-----BEGIN PUBLIC KEY-----\nMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEXnpuYEfvLl1kj4fjxViFRwY1a+zC\n5qzlf9LJIK+rnjq42tiKGyyXMbnZKJiYPPdMDGyltnkrABnztg2jJ48aYQ==\n-----END PUBLIC KEY-----\n", Algorithm: "ECDSA_P256_SHA256"}
	if _, id, err := documented.parse("key"); err != nil || id != "ni:///sha-256;EwVxs8fNUAHq9FI2AMfh8WNIXVBuuTMeGtPH72U-I70" {
		t.Fatal(id, err)
	}
	signers := map[string]crypto.Signer{}
	for name, curve := range map[string]elliptic.Curve{"256": elliptic.P256(), "384": elliptic.P384(), "521": elliptic.P521()} {
		key, err := ecdsa.GenerateKey(curve, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		signers[name] = key
	}
	for _, bits := range []int{2048, 3072, 4096} {
		key, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			t.Fatal(err)
		}
		signers[fmt.Sprint(bits)] = key
	}
	message := []byte("message")
	for _, s := range schemes {
		signer := signers[fmt.Sprint(s.bits+s.curve)]
		key := publicKey{PEM: publicPEM(t, signer), Algorithm: s.name}
		v, _, err := key.parse("key")
		if err != nil {
			t.Fatal(s.name, err)
		}
		var options crypto.SignerOpts = s.hash
		if s.pss {
			options = &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: s.hash}
		}
		made := sign(t, signer, message, options)
		if !v.verify(message, made) || v.verify([]byte("messagf"), made) || v.verify(message, made[:len(made)-1]) || v.verify(message, nil) {
			t.Fatal(s.name, "does not verify exactly its own signature")
		}
		key.PEM = publicPEM(t, signers[map[bool]string{true: "384", false: "256"}[s.curve == 256]])
		if _, _, err := key.parse("key"); err == nil {
			t.Fatal(s.name, "takes a key of another size or kind")
		}
	}
}

func TestPatterns(t *testing.T) {
	for _, c := range []struct {
		pattern, image string
		want           bool
	}{
		{"gcr.io/p/nginx*", "gcr.io/p/nginx:latest", true}, {"gcr.io/p/nginx*", "gcr.io/p/nginx-images/nginx", false},
		{"gcr.io/p/nginx**", "gcr.io/p/nginx-1.14.2/image:latest", true}, {"gcr.io/p/app", "gcr.io/p/app", true},
		{"gcr.io/p/app", "gcr.io/p/app:v1", false}, {"gcr.io/p/app@*", imageName + "@" + digest, true}, {"gcr.io/p/**", "gcr.io/px/app", false},
	} {
		if matches(c.pattern, c.image) != c.want {
			t.Error("exempt", c)
		}
	}
	for _, c := range []struct {
		pattern, image string
		want           bool
	}{
		{"gcr.io/p/repo", "gcr.io/p/repo/app:1", true}, {"gcr.io/p/repo/", "gcr.io/p/repo/app@" + digest, true}, {"gcr.io/p/repo", "gcr.io/p/repo/sub/app", false},
		{"gcr.io/p/repo", "gcr.io/p/repository/app", false}, {"gcr.io/p/*", "gcr.io/p/repo/app", true}, {"gcr.io/p/*", "gcr.io/p/repo/sub/app", false},
		{"gcr.io/p/**", "gcr.io/p/repo/sub/app", true}, {"*-docker.pkg.dev/p/repo", "us-docker.pkg.dev/p/repo/app", true},
		{"*.gcr.io/p", "gcr.io/p/app", false}, {"*.gcr.io/p", "eu.gcr.io/p/app", true}, {"*-docker.pkg.dev/p/repo", "example.com/us-docker.pkg.dev/p/repo/app", false},
		{"gcr.io/p", "app", false},
	} {
		if !directory.MatchString(c.pattern) || contains(c.pattern, c.image) != c.want {
			t.Error("directory", c)
		}
	}
	for _, bad := range []string{"gcr.i*", "sub*domain.gcr.io/nginx", "*pkg.dev/p/repo", "**-docker.pkg.dev", "gcr/p", "gcr.io/p*/x"} {
		if directory.MatchString(bad) {
			t.Error("directory", bad, "is accepted")
		}
	}
	for _, bad := range []string{"", "*", "gcr.io*", "gcr.io/n*x", "gcr.io/p/***"} {
		if checkPattern("pattern", bad) == nil {
			t.Error("pattern", bad, "is accepted")
		}
	}
}

// An attestation passes only with the key, the note and the digest that it is for.
func TestAttestorsAndPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.sqlite")
	s := start(t, path)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	// The guides write the original names of the members and a slash at the end.
	s.call(200, "POST", "notes/?noteId=qa", `{"name":"projects/p/notes/qa","attestation":{"hint":{"human_readable_name":"QA"}}}`)
	s.refused(400, "requires an attestation", "POST", "notes?noteId=build", object{"shortDescription": "Build"})
	s.refused(400, "is not supported", "POST", "notes?noteId=build", object{"vulnerability": object{}})
	given := object{"userOwnedGrafeasNote": object{"noteReference": "projects/p/notes/qa", "publicKeys": list{object{"pkixPublicKey": object{"publicKeyPem": publicPEM(t, key), "signatureAlgorithm": "ecdsa_p256_sha256"}}}}}
	made := s.call(200, "POST", "attestors?attestorId=qa", given)
	stored := made["userOwnedGrafeasNote"].(object)["publicKeys"].(list)[0].(object)
	id := stored["id"].(string)
	if !strings.HasPrefix(id, "ni:///sha-256;") || stored["pkixPublicKey"].(object)["signatureAlgorithm"] != "ECDSA_P256_SHA256" {
		t.Fatal(made)
	}
	s.refused(409, "already exists", "POST", "attestors?attestorId=qa", given)
	s.refused(400, "is not supported", "POST", "attestors?attestorId=pgp", object{"userOwnedGrafeasNote": object{"noteReference": "projects/p/notes/qa", "publicKeys": list{object{"asciiArmoredPgpPublicKey": "x"}}}})

	good := attest(id, payload(digest), sign(t, key, payload(digest), crypto.SHA256))
	verdict := func(a object, note, uri string) string {
		t.Helper()
		reply := s.call(200, "POST", "attestors/qa:validateAttestationOccurrence", object{"attestation": a, "occurrenceNote": note, "occurrenceResourceUri": uri})
		if reply["result"] == "VERIFIED" && reply["denialReason"] == nil {
			return ""
		}
		return reply["denialReason"].(string)
	}
	for _, c := range []struct {
		attestation object
		note, uri   string
		reason      string
	}{
		{good, "projects/p/notes/qa", "https://" + imageName + "@" + digest, ""},
		{good, "projects/p/notes/qa", "example.com/copy:v1@" + digest, ""}, // only the digest counts
		{attest(id, payload(digest), sign(t, key, preAuthenticated(payload(digest)), crypto.SHA256)), "projects/p/notes/qa", imageName + "@" + digest, ""},
		{good, "projects/p/notes/build", imageName + "@" + digest, "note"},
		{good, "projects/p/notes/qa", imageName + "@" + other, "another digest"},
		{good, "projects/p/notes/qa", imageName + ":v1", "no sha256 digest"},
		{attest(id, payload(other), sign(t, key, payload(digest), crypto.SHA256)), "projects/p/notes/qa", imageName + "@" + other, "not one of its public key"},
		{attest("ni:///sha-256;other", payload(digest), sign(t, key, payload(digest), crypto.SHA256)), "projects/p/notes/qa", imageName + "@" + digest, "No signature has the ID"},
		{attest(id, []byte("text"), sign(t, key, []byte("text"), crypto.SHA256)), "projects/p/notes/qa", imageName + "@" + digest, "not a container signature"},
	} {
		if reason := verdict(c.attestation, c.note, c.uri); c.reason == "" && reason != "" || !strings.Contains(reason, c.reason) {
			t.Errorf("%s: %q, not %q", c.uri, reason, c.reason)
		}
	}
	changed := object{"etag": made["etag"], "description": "changed", "userOwnedGrafeasNote": object{"noteReference": "projects/p/notes/qa"}}
	s.call(200, "PUT", "attestors/qa", changed)
	s.refused(409, "etag", "PUT", "attestors/qa", changed)
	s.refused(400, "cannot change", "PUT", "attestors/qa", object{"userOwnedGrafeasNote": object{"noteReference": "projects/p/notes/build"}})
	if reason := verdict(good, "projects/p/notes/qa", imageName+"@"+digest); reason == "" {
		t.Error("an attestor without keys verifies")
	}

	same(t, s.call(200, "GET", "policy", nil), object{"name": "projects/p/policy", "globalPolicyEvaluationMode": "ENABLE", "defaultAdmissionRule": object{"evaluationMode": "ALWAYS_ALLOW", "enforcementMode": "ENFORCED_BLOCK_AND_AUDIT_LOG"}})
	rule := func(names ...string) object {
		return object{"evaluationMode": "REQUIRE_ATTESTATION", "enforcementMode": 1, "requireAttestationsBy": names}
	}
	deny := object{"evaluationMode": "ALWAYS_DENY", "enforcementMode": "DRYRUN_AUDIT_LOG_ONLY"}
	wanted := object{"admissionWhitelistPatterns": list{object{"namePattern": "gcr.io/p/*"}}, "clusterAdmissionRules": object{"us-central1-a.prod": rule("projects/p/attestors/qa")}, "defaultAdmissionRule": deny}
	for reason, body := range map[string]object{
		"requires an evaluationMode": {"defaultAdmissionRule": object{"evaluationMode": "ALWAYS_DENY"}},
		"and only then":              {"defaultAdmissionRule": rule()},
		"does not exist":             {"defaultAdmissionRule": rule("projects/p/attestors/none")},
		"one of this project":        {"defaultAdmissionRule": rule("projects/other/attestors/qa")},
		"does not have the form":     {"defaultAdmissionRule": deny, "clusterAdmissionRules": object{"prod": deny}},
		"only one of":                {"defaultAdmissionRule": deny, "clusterAdmissionRules": object{"us-central1-a.prod": deny}, "kubernetesNamespaceAdmissionRules": object{"a": deny}},
		"is not supported":           {"defaultAdmissionRule": deny, "clusterAdmissionRules": object{"us-central1-a.prod": object{"EvaluationMode": "ALWAYS_DENY"}}},
	} {
		s.refused(400, reason, "PUT", "policy", body)
	}
	s.call(200, "PUT", "policy", wanted)
	s.caller = "someone"
	s.refused(403, "binaryauthorization.policy.update", "PUT", "policy", wanted)
	s.caller = "owner"

	// Everything is still there after a restart.
	s.store.Close()
	s = start(t, path)
	read := s.call(200, "GET", "policy", nil)
	if read["clusterAdmissionRules"].(object)["us-central1-a.prod"].(object)["enforcementMode"] != "ENFORCED_BLOCK_AND_AUDIT_LOG" || read["etag"] == "" || read["updateTime"] == nil {
		t.Fatal(read)
	}
	same(t, s.call(200, "GET", "attestors/", nil)["attestors"].(list)[0].(object)["description"], "changed")
	s.call(200, "DELETE", "attestors/qa", nil)
	s.refused(404, "does not exist", "GET", "attestors/qa", nil)
}

// The verdict of a Pod changes with the attestations that are stored, and with
// the scope and the exemptions of the policy.
func TestPlatformPolicy(t *testing.T) {
	s := start(t, filepath.Join(t.TempDir(), "state.sqlite"))
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyID := "//cloudkms.googleapis.com/v1/projects/p/locations/global/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"
	signed := object{"simpleSigningAttestationCheck": object{"attestationAuthenticators": list{object{"pkixPublicKeySet": object{"pkixPublicKeys": list{
		object{"publicKeyPem": publicPEM(t, key), "signatureAlgorithm": 9, "keyId": keyID}}}}}}}
	trusted := object{"displayName": "place", "trustedDirectoryCheck": object{"trustedDirPatterns": list{"gcr.io/p"}}}
	policy := func(sets ...any) object {
		return object{"gkePolicy": object{"imageAllowlist": object{"allowPattern": list{"gcr.io/system/**"}}, "checkSets": sets}}
	}
	for reason, sets := range map[string]list{
		"must have no scope": {object{"scope": object{"kubernetesNamespace": "a"}}},
		"never matches":      {object{"scope": object{"kubernetesNamespace": "a"}}, object{"scope": object{"kubernetesServiceAccount": "a:b"}}, object{}},
		"cannot be false":    {object{"checks": list{object{"alwaysDeny": false}}}},
		"requires one of":    {object{"checks": list{object{"alwaysDeny": true, "trustedDirectoryCheck": trusted["trustedDirectoryCheck"]}}}},
		"is not supported":   {object{"checks": list{object{"vulnerabilityCheck": object{}}}}},
	} {
		s.refused(400, reason, "POST", "platforms/gke/policies?policyId=x", policy(sets...))
	}
	s.refused(400, "platform", "GET", "platforms/run/policies", nil)
	made := s.call(200, "POST", "platforms/gke/policies?policyId=x", policy(
		object{"displayName": "deny", "scope": object{"kubernetesServiceAccount": "prod:robot"}, "checks": list{object{"alwaysDeny": true, "imageAllowlist": object{"allowPattern": list{"gcr.io/p/tool"}}}}},
		object{"displayName": "all", "checks": list{trusted, signed}}))
	if made["name"] != "projects/p/platforms/gke/policies/x" {
		t.Fatal(made)
	}

	pod := func(namespace, account string, images ...string) object {
		containers := list{}
		for _, image := range images {
			containers = append(containers, object{"name": "c", "image": image})
		}
		return object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": "web", "namespace": namespace}, "spec": object{"serviceAccountName": account, "containers": containers}}
	}
	evaluate := func(resource any) object {
		t.Helper()
		return s.call(200, "POST", "platforms/gke/policies/x:evaluate", object{"resource": resource})
	}
	app := imageName + "@" + digest
	result := func(resource object) string {
		t.Helper()
		reply := evaluate(resource)
		one := reply["results"].(list)[0].(object)["imageResults"].(list)[0].(object)
		if one["verdict"] != reply["verdict"] {
			t.Fatal(reply)
		}
		raw, _ := json.Marshal(one)
		return string(raw)
	}
	if got := result(pod("", "", app)); !strings.Contains(got, `"verdict":"NON_CONFORMANT"`) || !strings.Contains(got, "has no attestation") || !strings.Contains(got, "Image is in a trusted directory") {
		t.Fatal(got)
	}
	s.refused(404, "notes/qa", "POST", "occurrences", object{"noteName": "projects/p/notes/qa", "resourceUri": app, "attestation": attest(keyID, payload(digest), []byte("x"))})
	s.call(200, "POST", "notes?noteId=qa", object{"attestation": object{}})
	bad := s.call(200, "POST", "occurrences", object{"noteName": "projects/p/notes/qa", "resourceUri": app, "attestation": attest(keyID, payload(digest), sign(t, key, payload(other), crypto.SHA256))})
	if got := result(pod("", "", app)); !strings.Contains(got, "None of the 1 attestations") {
		t.Fatal(got)
	}
	good := s.call(200, "POST", "occurrences/", fmt.Sprintf(`{"resourceUri":"https://%s","note_name":"projects/p/notes/qa","attestation":{"serialized_payload":%q,"signatures":[{"public_key_id":%q,"signature":%q}]}}`,
		app, base64.StdEncoding.EncodeToString(payload(digest)), keyID, base64.StdEncoding.EncodeToString(sign(t, key, payload(digest), crypto.SHA256))))
	if got := result(pod("", "", app)); !strings.Contains(got, `"verdict":"CONFORMANT"`) || strings.Contains(got, "NON_CONFORMANT") {
		t.Fatal(got)
	}
	for _, c := range []struct {
		resource object
		verdict  string
		text     string
	}{
		{pod("", "", imageName+":v1"), nonConformant, "has no sha256 digest"},
		{pod("", "", "example.com/app@"+digest), nonConformant, "isn't in a trusted directory"},
		{pod("prod", "robot", app), nonConformant, "The check denies every image"},
		{pod("prod", "robot", "gcr.io/p/tool"), conformant, "exempt from the check"},
		{pod("prod", "robot", "gcr.io/system/a/b"), conformant, "exempt from the policy"},
	} {
		if got := result(c.resource); !strings.Contains(got, c.text) || evaluate(c.resource)["verdict"] != c.verdict {
			t.Errorf("%s: %s", c.text, got)
		}
	}
	// One bad image makes the Pod, and one bad Pod the request, not conformant.
	deployment := object{"kind": "Deployment", "metadata": object{"name": "d"}, "spec": object{"template": pod("", "", app, imageName+"@"+other)}}
	reply := evaluate(object{"kind": "List", "items": list{pod("", "", app), deployment}})
	verdicts := list{reply["verdict"]}
	for _, one := range reply["results"].(list) {
		verdicts = append(verdicts, one.(object)["podName"], one.(object)["kubernetesNamespace"], one.(object)["verdict"])
	}
	same(t, verdicts, list{"NON_CONFORMANT", "web", "default", "CONFORMANT", "d", "default", "NON_CONFORMANT"})
	hidden := pod("", "", "example.com/bad")
	hidden["spec"].(object)["Containers"] = list{object{"image": app}}
	if got := result(hidden); !strings.Contains(got, "example.com/bad") {
		t.Fatal(got)
	}
	for _, broken := range []any{nil, "text", object{"kind": "Service"}, object{"kind": "Pod"}, object{"kind": "Pod", "spec": object{"containers": list{object{}}}}, object{"kind": "Pod", "spec": object{"containers": object{}}},
		object{"kind": "Pod", "metadata": object{"namespace": 1}, "spec": object{"containers": list{object{"image": "a"}}}}, object{"kind": "List", "items": list{object{"kind": "List", "items": list{}}}}} {
		s.refused(400, "resource", "POST", "platforms/gke/policies/x:evaluate", object{"resource": broken})
	}

	listed := func(want int, path string) {
		t.Helper()
		if all, _ := s.call(200, "GET", path, nil)["occurrences"].(list); len(all) != want {
			t.Errorf("%s has %d occurrences", path, len(all))
		}
	}
	listed(2, "occurrences")
	listed(2, "notes/qa/occurrences")
	listed(1, "occurrences?filter=%28kind%3D%22ATTESTATION%22%20AND%20resourceUrl%3D%22https%3A//gcr.io/p/app%40"+strings.ReplaceAll(digest, ":", "%3A")+"%22%29")
	s.refused(400, "only the kind ATTESTATION", "GET", "occurrences?filter=kind%3D%22VULNERABILITY%22", nil)
	s.refused(400, "reads a filter only", "GET", "occurrences?filter=createTime%3E1", nil)
	same(t, s.call(200, "GET", strings.TrimPrefix(good["name"].(string), "projects/p/")+"/notes", nil)["name"], "projects/p/notes/qa")

	// Without its attestation the image does not conform any more.
	s.call(200, "DELETE", strings.TrimPrefix(good["name"].(string), "projects/p/"), nil)
	s.call(200, "DELETE", strings.TrimPrefix(bad["name"].(string), "projects/p/"), nil)
	if got := result(pod("", "", app)); !strings.Contains(got, "has no attestation") {
		t.Fatal(got)
	}
	s.refused(409, "etag", "DELETE", "platforms/gke/policies/x?etag=old", nil)
	s.call(200, "DELETE", "platforms/gke/policies/x?etag="+made["etag"].(string), nil)
	s.refused(404, "does not exist", "POST", "platforms/gke/policies/x:evaluate", object{"resource": pod("", "", app)})
}

// A request cannot make the engine verify without an end.
func TestEvaluationIsBounded(t *testing.T) {
	w := &work{Context: t.Context()}
	if err := w.spend(maxVerified, maxBytes); err != nil {
		t.Fatal(err)
	}
	if err := w.spend(1, 0); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatal(err)
	}
	ended, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	if err := (&work{Context: ended}).spend(1, 0); err == nil || !strings.Contains(err.Error(), "takes longer") {
		t.Fatal(err)
	}
}
