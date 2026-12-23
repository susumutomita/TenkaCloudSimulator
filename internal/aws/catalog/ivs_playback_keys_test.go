package catalog

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
)

// ivsExampleKey is the public key of the AWS::IVS::PlaybackKeyPair example in
// the CloudFormation template reference.
const ivsExampleKey = `-----BEGIN PUBLIC KEY-----
MHYwEAYHKoZIzj0CAQYFK4EEACIDYgAEwOR43ETwEoWif1i14aL8GtDMNkT/kBQm
h4sas9P//bjCU988rmQQXVBfftKT9xngg+W6hzOEpeUlCRlAtz6b6U79naYYRaSk
K/UhYGWkXlbJlc9zn13imYWgVGe/BMFp
-----END PUBLIC KEY-----
`

// ivsExampleFingerprint is md5sum of the DER form of that key, computed with
// openssl and md5sum.
const ivsExampleFingerprint = "ad:7b:32:4a:7b:ab:88:f2:4c:17:36:a2:46:d5:a0:11"

func ivsPEM(t *testing.T, kind string, der []byte, err error) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

func ivsPublicPEM(t *testing.T, key crypto.PublicKey) string {
	der, err := x509.MarshalPKIXPublicKey(key)
	return ivsPEM(t, "PUBLIC KEY", der, err)
}

func (h *harness) ivsPost(op string, input map[string]any) reply {
	return h.rest("ivs", "POST", "/"+op, input)
}

// ivsTokyo sends one IVS request signed for another Region.
func (h *harness) ivsTokyo(op string, input map[string]any) reply {
	h.t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		h.t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/"+op, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	sign(req, "ivs", "ap-northeast-1")
	return h.do(req)
}

func TestIVSPlaybackKeyPairLifecycle(t *testing.T) {
	h := media2Harness(t)
	imported := h.ivsPost("ImportPlaybackKeyPair", map[string]any{"name": "viewer", "publicKeyMaterial": ivsExampleKey, "tags": map[string]any{"team": "a"}})
	expect(t, imported, 200, "")
	pair := member(t, imported.body, "keyPair")
	arn := str(pair["arn"])
	if !strings.HasPrefix(arn, "arn:aws:ivs:us-east-1:000000000000:playback-key/") || pair["name"] != "viewer" || pair["fingerprint"] != ivsExampleFingerprint || fmt.Sprint(pair["tags"]) != "map[team:a]" || len(pair) != 4 {
		t.Fatalf("imported %v", pair)
	}
	if got := member(t, h.ivsPost("GetPlaybackKeyPair", map[string]any{"arn": arn}).body, "keyPair"); fmt.Sprint(got) != fmt.Sprint(pair) {
		t.Fatalf("get %v, imported %v", got, pair)
	}
	// The list holds summaries: no fingerprint.
	list := h.ivsPost("ListPlaybackKeyPairs", map[string]any{})
	expect(t, list, 200, "")
	if got := fmt.Sprint(list.body["keyPairs"]); got != fmt.Sprintf("[map[arn:%s name:viewer tags:map[team:a]]]", arn) {
		t.Fatalf("list %s", got)
	}
	// The key is checked and dropped, not kept beside the record.
	var stored string
	if err := h.db.QueryRow("SELECT document FROM aws_catalog_resources WHERE arn=?", arn).Scan(&stored); err != nil || strings.Contains(stored, "MHYwEAYHKoZIzj0CAQYFK4EEACIDYgAE") {
		t.Fatalf("stored %s %v", stored, err)
	}
	// A name is optional and need not be unique, and an omitted one stays omitted.
	unnamed := h.ivsPost("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": ivsExampleKey})
	expect(t, unnamed, 200, "")
	if got := member(t, unnamed.body, "keyPair"); got["name"] != nil || got["fingerprint"] != ivsExampleFingerprint {
		t.Fatalf("unnamed %v", got)
	}
	expect(t, h.ivsPost("ImportPlaybackKeyPair", map[string]any{"name": "viewer", "publicKeyMaterial": ivsExampleKey}), 200, "")
	// "Playback authorization key pairs: 3" per Region.
	expect(t, h.ivsPost("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": ivsExampleKey}), 402, "ServiceQuotaExceededException")
	first := h.ivsPost("ListPlaybackKeyPairs", map[string]any{"maxResults": 2})
	next := h.ivsPost("ListPlaybackKeyPairs", map[string]any{"maxResults": 2, "nextToken": first.body["nextToken"]})
	if len(first.body["keyPairs"].([]any)) != 2 || len(next.body["keyPairs"].([]any)) != 1 || next.body["nextToken"] != nil {
		t.Fatalf("pages %v %v", first.body, next.body)
	}
	expect(t, h.ivsPost("DeletePlaybackKeyPair", map[string]any{"arn": arn}), 200, "")
	expect(t, h.ivsPost("GetPlaybackKeyPair", map[string]any{"arn": arn}), 404, "ResourceNotFoundException")
	expect(t, h.ivsPost("DeletePlaybackKeyPair", map[string]any{"arn": arn}), 404, "ResourceNotFoundException")
	expect(t, h.ivsPost("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": ivsExampleKey}), 200, "")
}

func TestIVSPlaybackKeyMaterialIsAPublicP384Key(t *testing.T) {
	h := media2Harness(t)
	private, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	small, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ed, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	good := ivsPublicPEM(t, &private.PublicKey)
	der, err := x509.MarshalPKCS8PrivateKey(private)
	secret := ivsPEM(t, "PRIVATE KEY", der, err)
	der, err = x509.MarshalECPrivateKey(private)
	ecSecret := ivsPEM(t, "EC PRIVATE KEY", der, err)
	for name, material := range map[string]string{
		"empty": "", "not PEM": "x", "bare base64": strings.Join(strings.Split(good, "\n")[1:4], ""), "P-256": ivsPublicPEM(t, &small.PublicKey), "RSA": ivsPublicPEM(t, &rsaKey.PublicKey),
		"Ed25519": ivsPublicPEM(t, ed), "private key": secret, "EC private key": ecSecret, "two blocks": good + good, "private key after the public one": good + secret,
		"cut private key before": secret[:strings.Index(secret, "-----END")] + good, "mislabeled private key before": strings.Replace(secret, "END PRIVATE", "END OTHER", 1) + good, "unread block before": "-----BEGIN junk\n" + good,
		"text before": "key:\n" + good, "another label": strings.ReplaceAll(good, "PUBLIC KEY", "CERTIFICATE"), "text after": good + "x", "damaged": ivsPEM(t, "PUBLIC KEY", []byte("damaged"), nil), "relabeled private key": strings.ReplaceAll(secret, "PRIVATE", "PUBLIC"),
		"headers": strings.Replace(good, "KEY-----\n", "KEY-----\nComment: x\n\n", 1),
	} {
		got := h.ivsPost("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": material})
		if got.status != 400 || !strings.Contains(fmt.Sprint(got.body), "publicKeyMaterial") {
			t.Errorf("%s: %d %v", name, got.status, got.body)
		}
		for _, line := range strings.Split(material, "\n") {
			if len(line) > 1 && strings.Contains(fmt.Sprint(got.body), line) {
				t.Errorf("%s: the answer repeats the material: %v", name, got.body)
			}
		}
	}
	expect(t, h.ivsPost("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": good, "tags": map[string]any{"AWS:x": "y"}}), 400, "ValidationException")
	expect(t, h.ivsPost("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": good, "name": "a b"}), 400, "ValidationException")
	expect(t, h.ivsPost("ImportPlaybackKeyPair", map[string]any{"name": "a"}), 400, "ValidationException")
	if got := h.ivsPost("ListPlaybackKeyPairs", map[string]any{}).body["keyPairs"].([]any); len(got) != 0 {
		t.Fatalf("a refused key was stored: %v", got)
	}
	expect(t, h.ivsPost("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": "\n" + good + "\n\n"}), 200, "")
}

func TestIVSPlaybackKeysAreAuthorizedAndStayInTheirRegion(t *testing.T) {
	h := media2Harness(t)
	arn := str(member(t, h.ivsPost("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": ivsExampleKey}).body, "keyPair")["arn"])
	expect(t, h.ivsTokyo("GetPlaybackKeyPair", map[string]any{"arn": arn}), 404, "ResourceNotFoundException")
	if got := h.ivsTokyo("ListPlaybackKeyPairs", map[string]any{}).body["keyPairs"].([]any); len(got) != 0 {
		t.Fatalf("another Region lists %v", got)
	}
	for range 3 {
		expect(t, h.ivsTokyo("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": ivsExampleKey}), 200, "")
	}
	expect(t, h.ivsTokyo("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": ivsExampleKey}), 402, "ServiceQuotaExceededException")
	missing := strings.Replace(arn, arn[len(arn)-12:], "missing00000", 1)
	h.policy.calls = nil
	expect(t, h.ivsPost("GetPlaybackKeyPair", map[string]any{"arn": arn}), 200, "")
	if got := strings.Join(h.policy.calls, "|"); got != "simulator-admin ivs:GetPlaybackKeyPair "+arn {
		t.Fatalf("authorization calls %s", got)
	}
	// A tagged import also needs TagResource on the new key.
	tagged := map[string]any{"publicKeyMaterial": ivsExampleKey, "tags": map[string]any{"team": "a"}}
	h.policy.deny = map[string]bool{"ivs:TagResource": true}
	expect(t, h.ivsPost("ImportPlaybackKeyPair", tagged), 403, "AccessDeniedException")
	h.policy.calls = nil
	untagged := str(member(t, h.ivsPost("ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": ivsExampleKey}).body, "keyPair")["arn"])
	if got := strings.Join(h.policy.calls, "|"); got != "simulator-admin ivs:ImportPlaybackKeyPair "+untagged {
		t.Fatalf("authorization calls %s", got)
	}
	h.policy.deny, h.policy.calls = nil, nil
	key := str(member(t, h.ivsPost("ImportPlaybackKeyPair", tagged).body, "keyPair")["arn"])
	if got := strings.Join(h.policy.calls, "|"); got != "simulator-admin ivs:ImportPlaybackKeyPair "+key+"|simulator-admin ivs:TagResource "+key {
		t.Fatalf("authorization calls %s", got)
	}
	for _, made := range []string{untagged, key} {
		expect(t, h.ivsPost("DeletePlaybackKeyPair", map[string]any{"arn": made}), 200, "")
	}
	for _, c := range []struct {
		op    string
		input map[string]any
	}{
		{"ImportPlaybackKeyPair", map[string]any{"publicKeyMaterial": ivsExampleKey}},
		{"GetPlaybackKeyPair", map[string]any{"arn": arn}},
		{"GetPlaybackKeyPair", map[string]any{"arn": missing}},
		{"DeletePlaybackKeyPair", map[string]any{"arn": arn}},
		{"DeletePlaybackKeyPair", map[string]any{"arn": missing}},
		{"ListPlaybackKeyPairs", map[string]any{}},
	} {
		h.policy.deny = map[string]bool{"ivs:" + c.op: true}
		expect(t, h.ivsPost(c.op, c.input), 403, "AccessDeniedException")
	}
	h.policy.deny = nil
	if got := h.ivsPost("ListPlaybackKeyPairs", map[string]any{}).body["keyPairs"].([]any); len(got) != 1 {
		t.Fatalf("a denied call changed the keys: %v", got)
	}
}

// Every resource type of the three IVS models takes tags at its own ARN. The
// low-latency and real-time services answer on the same route.
func TestIVSTagsFollowTheResourceType(t *testing.T) {
	// The order in which the services are registered decides nothing.
	t.Run("low latency first", func(t *testing.T) { ivsTagRoutes(t, newHarness(t, ivs, ivsChat, ivsRealtime)) })
	t.Run("real time first", func(t *testing.T) { ivsTagRoutes(t, newHarness(t, ivsRealtime, ivsChat, ivs)) })
}

func ivsTagRoutes(t *testing.T, h *harness) {
	arns := map[string]string{}
	add := func(service, op, wrapper string, input map[string]any) {
		input["tags"] = map[string]any{"aws:x": "y"}
		expect(t, h.rest(service, "POST", "/"+op, input), 400, "ValidationException")
		input["tags"] = map[string]any{"team": "a"}
		got := h.rest(service, "POST", "/"+op, input)
		expect(t, got, 200, "")
		body := got.body
		if wrapper != "" {
			body = member(t, body, wrapper)
		}
		arns[str(body["arn"])] = service
	}
	add("ivs", "ImportPlaybackKeyPair", "keyPair", map[string]any{"publicKeyMaterial": ivsExampleKey})
	add("ivs", "CreatePlaybackRestrictionPolicy", "playbackRestrictionPolicy", map[string]any{})
	add("ivs", "CreateRecordingConfiguration", "recordingConfiguration", map[string]any{"destinationConfiguration": map[string]any{"s3": map[string]any{"bucketName": "archive-bucket"}}})
	add("ivs", "CreateChannel", "channel", map[string]any{})
	add("ivs-realtime", "CreateEncoderConfiguration", "encoderConfiguration", map[string]any{})
	add("ivs-realtime", "CreateStorageConfiguration", "storageConfiguration", map[string]any{"s3": map[string]any{"bucketName": "recordings"}})
	add("ivs-realtime", "CreateStage", "stage", map[string]any{})
	add("ivschat", "CreateRoom", "", map[string]any{})
	add("ivschat", "CreateLoggingConfiguration", "", map[string]any{"destinationConfiguration": map[string]any{"s3": map[string]any{"bucketName": "chat-logs"}}})
	channel := ""
	for arn := range arns {
		if strings.Contains(arn, ":channel/") {
			channel = arn
		}
	}
	keys := h.ivsPost("ListStreamKeys", map[string]any{"channelArn": channel}).body["streamKeys"].([]any)
	arns[str(keys[0].(map[string]any)["arn"])] = "ivs"
	if len(arns) != 10 {
		t.Fatalf("resources %v", arns)
	}
	for arn, service := range arns {
		path := "/tags/" + escapeARN(arn)
		prefix := "ivs:"
		if service == "ivschat" {
			prefix = "ivschat:"
		}
		h.policy.calls = nil
		tagged := h.rest(service, "POST", path, map[string]any{"tags": map[string]any{"env": "dev", "team": "b"}})
		expect(t, tagged, 200, "")
		if len(tagged.body) != 0 {
			t.Errorf("%s: a tag answer has no body: %v", arn, tagged.body)
		}
		if got := strings.Join(h.policy.calls, "|"); got != "simulator-admin "+prefix+"TagResource "+arn {
			t.Errorf("authorization calls %s", got)
		}
		if got := fmt.Sprint(h.rest(service, "GET", path, nil).body["tags"]); got != "map[env:dev team:b]" {
			t.Errorf("%s: tags %s", arn, got)
		}
		expect(t, h.rest(service, "DELETE", path+"?tagKeys=team&tagKeys=none", nil), 200, "")
		if got := fmt.Sprint(h.rest(service, "GET", path, nil).body["tags"]); got != "map[env:dev]" {
			t.Errorf("%s: tags %s", arn, got)
		}
		expect(t, h.rest(service, "POST", path, map[string]any{"tags": map[string]any{"aws:x": "y"}}), 400, "ValidationException")
		many := map[string]any{}
		for i := range 50 {
			many[fmt.Sprint("k", i)] = ""
		}
		expect(t, h.rest(service, "POST", path, map[string]any{"tags": many}), 400, "ValidationException")
		if got := fmt.Sprint(h.rest(service, "GET", path, nil).body["tags"]); got != "map[env:dev]" {
			t.Errorf("%s: a refused tag request changed the tags to %s", arn, got)
		}
		cut := strings.LastIndex(arn, "/")
		expect(t, h.rest(service, "GET", "/tags/"+escapeARN(arn[:cut]+"/missing"), nil), 404, "ResourceNotFoundException")
		for action, call := range map[string]func() reply{
			"TagResource":         func() reply { return h.rest(service, "POST", path, map[string]any{"tags": map[string]any{"a": "b"}}) },
			"UntagResource":       func() reply { return h.rest(service, "DELETE", path+"?tagKeys=env", nil) },
			"ListTagsForResource": func() reply { return h.rest(service, "GET", path, nil) },
		} {
			h.policy.deny = map[string]bool{prefix + action: true}
			if got := call(); got.status < 400 {
				t.Errorf("%s: %s was not denied", arn, action)
			}
			h.policy.deny = nil
		}
	}
	// The tags are those of the resource itself.
	if got := member(t, h.ivsPost("GetChannel", map[string]any{"arn": channel}).body, "channel"); fmt.Sprint(got["tags"]) != "map[env:dev]" {
		t.Fatalf("channel %v", got)
	}
	expect(t, h.rest("ivs", "GET", "/tags/"+escapeARN("arn:aws:ivs:us-east-1:000000000000:channel"), nil), 400, "ValidationException")
	expect(t, h.rest("ivs", "GET", "/tags/"+escapeARN("arn:aws:ivs:us-east-1:000000000000:widget/abc"), nil), 404, "ResourceNotFoundException")
}
