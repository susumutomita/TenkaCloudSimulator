package keyvault

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/datatest"
)

const (
	management = "2026-05-15"
	api        = "?api-version=" + APIVersion
	site       = "https://vault-1.vault.azure.net/"
	day        = 24 * time.Hour
)

func properties(more map[string]any) map[string]any {
	p := map[string]any{"tenantId": "00000000-0000-4000-8000-000000000000", "sku": map[string]any{"family": "A", "name": "standard"}, "accessPolicies": []any{}}
	for name, value := range more {
		p[name] = value
	}
	return map[string]any{"location": "eastus", "properties": p}
}

func newHost(t *testing.T) *datatest.Host {
	t.Helper()
	h := datatest.New(t, ResourceType, func(db *sql.DB, cfg dataplane.Config) (http.Handler, error) { return New(db, cfg) })
	h.Resource(management, "vault-1", properties(nil))
	return h
}

type answer struct {
	ID, Value string
	Key       map[string]any
}

// read returns the members of a response that a test goes on with.
func read(t *testing.T, w *httptest.ResponseRecorder) answer {
	t.Helper()
	var a answer
	if err := json.Unmarshal(w.Body.Bytes(), &a); err != nil {
		t.Fatal(err, w.Body)
	}
	return a
}

// version is the last part of an identifier.
func version(id any) string {
	text, _ := id.(string)
	return text[strings.LastIndex(text, "/")+1:]
}

func rows(t *testing.T, h *datatest.Host) int {
	t.Helper()
	var n int
	if err := h.DB().QueryRow("SELECT (SELECT count(*) FROM azure_keyvault_objects)+(SELECT count(*) FROM azure_keyvault_versions)").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Only the owner calls a vault that exists, with a served version and operation.
func TestVaultsBelongToTheOwner(t *testing.T) {
	h := newHost(t)
	h.Want("PUT /vault-1/secrets/password"+api, `{"value":"dummy"}`, 200)
	for subject, status := range map[string]int{"": 401, "other": 403} {
		h.Subject = subject
		for _, path := range []string{"/vault-1/secrets/password", "/vault-2/secrets/password", "/vault-1/none"} {
			if w := h.Want("GET "+path+api, "", status, "owner"); w.Header().Get("WWW-Authenticate") != "" {
				t.Fatal("a refused caller is asked to try again")
			}
		}
	}
	h.Subject = "owner"
	for request, want := range map[string]int{
		"GET /vault-2/secrets/password" + api: 404, "GET /vault-1/none" + api: 404, "GET /vault-1" + api: 404, "GET /vault-1/secrets/password/a/b" + api: 404,
		"GET /vault-1/secrets/password": 400, "GET /vault-1/secrets/password?api-version=7.5": 400, "GET /vault-1/secrets/password" + api + "&why=1": 400,
		"GET /vault-1/secrets/a_b" + api: 400, "GET /vault-1/secrets/" + strings.Repeat("a", 128) + api: 400,
		"DELETE /vault-1/secrets/password/versions" + api: 405, "POST /vault-1/secrets" + api: 405,
		"POST /vault-1/secrets/password/backup" + api: 501, "GET /vault-1/keys/k/rotationpolicy" + api: 501, "POST /vault-1/rng" + api: 501, "GET /vault-1/certificates" + api: 501,
	} {
		h.Want(request, "", want, `"code":`)
	}
	for _, path := range []string{"/vault-1/secrets/password", "/VAULT-1/Secrets/PASSWORD/"} {
		for _, v := range versions {
			h.Want("GET "+path+"?api-version="+v, "", 200, site+"secrets/password/", `"value":"dummy"`)
		}
	}
	// The first request of an official client has neither its body nor a token.
	probe := h.Want("PUT /vault-1/secrets/password"+api, "", 401)
	if got := probe.Header().Get("WWW-Authenticate"); got != `Bearer authorization="https://login.invalid/00000000-0000-4000-8000-000000000000", resource="https://vault.azure.net"` {
		t.Fatal(got)
	}
	datatest.Check(t, "no body", h.Call("PUT /vault-1/secrets/password"+api, "", "Authorization: Bearer x"), 400, "BadParameter")
	datatest.Check(t, "text", h.Call("PUT /vault-1/secrets/password"+api, "x", "Content-Type: text/plain"), 415)
	h.Want("DELETE /vault-1/secrets/password"+api, "{}", 400)
	h.Restart()
	h.Want("GET /vault-1/secrets/password"+api, "", 200, "dummy")
	h.Delete(management, "vault-1")
	if n := rows(t, h); n != 0 {
		t.Fatal(n, "rows outlive the vault")
	}
	h.Resource(management, "vault-1", properties(nil))
	h.Want("GET /vault-1/secrets"+api, "", 200, `"value":[]`)
	h.Want("GET /vaults%2Fvault-1/secrets"+api, "", 404, "VaultNotFound")

	// Every caller comes over the public endpoint, which these settings close.
	for inner, settings := range map[string]map[string]any{
		"ForbiddenByConnection": {"publicNetworkAccess": "Disabled"},
		"ForbiddenByFirewall":   {"networkAcls": map[string]any{"defaultAction": "Deny", "ipRules": []any{map[string]any{"value": "127.0.0.1"}}}},
	} {
		h.Resource(management, "vault-1", properties(settings))
		h.Want("GET /vault-1/secrets"+api, "", 403, `"code":"Forbidden"`, `"code":"`+inner+`"`)
		h.Want("PUT /vault-1/secrets/password"+api, "", 403, inner)
	}
	h.Resource(management, "vault-1", properties(map[string]any{"publicNetworkAccess": "enabled", "networkAcls": map[string]any{"defaultAction": "Allow"}}))
	h.Want("GET /vault-1/secrets"+api, "", 200)
}

func TestSecrets(t *testing.T) {
	h := newHost(t)
	const address = "/vault-1/secrets/Pass-Word"
	first := h.Want("PUT "+address+api, `{"value":"<one>","contentType":"text/plain","tags":{"env":"test"},"attributes":{"enabled":true,"nbf":1,"exp":2}}`, 200,
		`"created":1800000000,"enabled":true,"exp":2,"nbf":1,"recoverableDays":90,"recoveryLevel":"Recoverable+Purgeable","updated":1800000000`,
		`"contentType":"text/plain"`, site+"secrets/Pass-Word/", `"tags":{"env":"test"}`)
	if first.Header().Get("Cache-Control") != "no-store" || first.Header().Get("X-Simulator-Encryption") != "none" {
		t.Fatal(first.Header())
	}
	one := version(read(t, first).ID)
	h.Now = h.Now.Add(time.Second)
	two := version(read(t, h.Want("PUT /vault-1/secrets/pass-word"+api, `{"value":""}`, 200, "Pass-Word", `"value":""`)).ID)
	if one == two || len(one) != 32 {
		t.Fatal(one, two)
	}
	if got := read(t, h.Want("GET "+address+"/"+strings.ToUpper(one)+api, "", 200)).Value; got != "<one>" { // the times do not hide it
		t.Fatal(got)
	}
	h.Want("GET "+address+api, "", 200, two, `"value":""`)
	h.Want("GET "+address+"/"+strings.Repeat("0", 32)+api, "", 404, "SecretNotFound")
	h.Want("GET "+address+"/x"+api, "", 404, "SecretNotFound")
	h.Want("GET /vault-1/keys/pass-word"+api, "", 404, "KeyNotFound")

	h.Now = h.Now.Add(time.Second)
	changed := h.Want("PATCH "+address+"/"+one+api, `{"attributes":{"enabled":false},"contentType":"x"}`, 200, `"created":1800000000,"enabled":false,"exp":2`, `"updated":1800000002`, `"contentType":"x"`, one, `"env":"test"`)
	if strings.Contains(changed.Body.String(), "value") {
		t.Fatal("an update shows the value")
	}
	h.Want("GET "+address+"/"+one+api, "", 403, "Forbidden", "SecretDisabled")
	h.Want("PATCH "+address+api, `{"tags":{"a":"b"}}`, 200, two, `"a":"b"`)
	list := h.Want("GET "+address+"/versions"+api, "", 200, `"nextLink":null`, one, two)
	if strings.Contains(list.Body.String(), "<one>") || strings.Contains(list.Body.String(), `\u003cone`) {
		t.Fatal("a list shows a value")
	}
	h.Want("GET /vault-1/secrets/none/versions"+api, "", 404)

	long := strings.Repeat("é", 513)
	many := strings.Repeat(`"%d":"",`, 16)
	numbers := make([]any, 16)
	for i := range numbers {
		numbers[i] = i
	}
	for _, body := range []string{`{}`, `{"value":null}`, `{"value":1}`, `{"value":"a","Value":"b"}`, `{"value":"canary","unknown":1}`, `[]`, `{"value":"` + strings.Repeat("v", maxValue+1) + `"}`,
		`{"value":"canary","contentType":"` + strings.Repeat("c", 256) + `"}`, `{"value":"canary","tags":{"` + long + `":""}}`, `{"value":"canary","tags":{"a":"` + long + `"}}`, `{"value":"canary","tags":{"a":null}}`,
		`{"value":"canary","tags":{` + strings.TrimSuffix(fmt.Sprintf(many, numbers...), ",") + `}}`, `{"value":"canary","attributes":{"exp":-1}}`, `{"value":"canary","attributes":{"nbf":253402300800}}`,
		`{"value":"canary","attributes":{"exportable":false}}`} {
		if w := h.Want("PUT "+address+api, body, 400, "BadParameter"); strings.Contains(w.Body.String(), "canary") {
			t.Fatal("an error shows the value", w.Body)
		}
	}
	// What a client read can be sent back. The attributes that are only shown do nothing.
	h.Want("PATCH "+address+api, `{"attributes":{"enabled":true,"created":1,"updated":1,"recoveryLevel":"Purgeable","recoverableDays":0}}`, 200, `"created":1800000001`, `"recoverableDays":90,"recoveryLevel":"Recoverable+Purgeable"`)
	h.Want("PATCH "+address+api, `{"key_ops":["sign"]}`, 400)
	h.Want("PUT "+address+api, `{"value":"`+strings.Repeat("v", maxValue)+`"}`, 200)
	h.Want("PUT "+address+api, strings.Repeat(" ", maxRequest+1), 413)

	for i := range 30 {
		h.Want(fmt.Sprintf("PUT /vault-1/secrets/s%02d%s", i, api), `{"value":"dummy"}`, 200)
	}
	next := listed(t, h, "/secrets"+api, 25, "Pass-Word", "s23")
	if !strings.HasPrefix(next, site+"secrets?") {
		t.Fatal(next)
	}
	if last := listed(t, h, strings.TrimPrefix(next, site[:len(site)-1]), 6, "s24", "s29"); last != "" {
		t.Fatal(last)
	}
	next = listed(t, h, "/secrets/pass-word/versions"+api+"&maxresults=2", 2, one, two)
	listed(t, h, strings.TrimPrefix(next, site[:len(site)-1]), 1)
	for _, query := range []string{"&maxresults=0", "&maxresults=26", "&maxresults=x", "&maxresults=", "&%24skiptoken=x", "&%24skiptoken=-1", "&maxresults=1&maxresults=2"} {
		h.Want("GET /vault-1/secrets"+api+query, "", 400)
	}
}

// listed checks the number of items of a page and parts of it. It returns the
// link to the next page.
func listed(t *testing.T, h *datatest.Host, path string, count int, parts ...string) string {
	t.Helper()
	var page struct {
		Value    []any
		NextLink string
	}
	w := h.Want("GET /vault-1"+path, "", 200, parts...)
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Value) != count {
		t.Fatal(path, len(page.Value), "items, want", count, err)
	}
	return page.NextLink
}

// A deleted object can be recovered or purged until its time is over.
func TestSoftDelete(t *testing.T) {
	h := newHost(t)
	const secret, deleted = "/vault-1/secrets/password" + api, "/vault-1/deletedsecrets/password" + api
	h.Want("PUT "+secret, `{"value":"dummy"}`, 200)
	h.Want("GET "+deleted, "", 404)
	gone := h.Want("DELETE "+secret, "", 200, `"deletedDate":1800000000`, site+"secrets/password/", `"recoveryId":"`+site+`deletedsecrets/password"`, `"scheduledPurgeDate":1807776000`)
	if strings.Contains(gone.Body.String(), "dummy") {
		t.Fatal("a deletion shows the value")
	}
	h.Want("DELETE "+secret, "", 404)
	for _, request := range []string{"GET " + secret, "PATCH " + secret, "GET /vault-1/secrets/password/versions" + api} {
		body := ""
		if strings.HasPrefix(request, "PATCH") {
			body = "{}"
		}
		h.Want(request, body, 404, "SecretNotFound")
	}
	h.Want("PUT "+secret, `{"value":"new"}`, 409, "Conflict", "ObjectIsDeletedButRecoverable")
	h.Want("GET /vault-1/secrets"+api, "", 200, `"value":[]`)
	h.Want("GET /vault-1/deletedsecrets"+api, "", 200, `"id":"`+site+`secrets/password"`, "recoveryId")
	h.Want("GET "+deleted, "", 200, "scheduledPurgeDate")
	h.Want("POST /vault-1/deletedsecrets/password/recover"+api, "", 200, site+"secrets/password/")
	h.Want("GET "+secret, "", 200, "dummy")
	h.Want("DELETE "+secret, "", 200)
	h.Want("DELETE "+deleted, "", 204)
	h.Want("POST /vault-1/deletedsecrets/password/recover"+api, "", 404)
	if n := rows(t, h); n != 0 {
		t.Fatal(n, "rows after the purge")
	}

	// With purge protection only the time purges, also over a restart.
	h.Resource(management, "vault-2", properties(map[string]any{"softDeleteRetentionInDays": 7, "enablePurgeProtection": true}))
	h.Want("PUT /vault-2/secrets/password"+api, `{"value":"dummy"}`, 200, `"recoverableDays":7,"recoveryLevel":"CustomizedRecoverable"`)
	h.Want("DELETE /vault-2/secrets/password"+api, "", 200, `"scheduledPurgeDate":1800604800`)
	h.Want("DELETE /vault-2/deletedsecrets/password"+api, "", 403, "Forbidden", "purge protection")
	h.Now = h.Now.Add(7*day - time.Second)
	h.Want("GET /vault-2/deletedsecrets/password"+api, "", 200)
	h.Now = h.Now.Add(time.Second)
	h.Want("GET /vault-2/deletedsecrets/password"+api, "", 404) // a refused request purges too
	if n := rows(t, h); n != 0 {
		t.Fatal(n, "rows after the retention period")
	}
	h.Want("PUT /vault-2/secrets/password"+api, `{"value":"dummy"}`, 200)
	h.Want("DELETE /vault-2/secrets/password"+api, "", 200)
	h.Now = h.Now.Add(7 * day)
	h.Restart()
	if n := rows(t, h); n != 0 {
		t.Fatal(n, "rows after the retention period and a restart")
	}

	// An earlier version stored purge protection without soft delete.
	if _, err := h.DB().Exec("UPDATE azure_arm_resources SET document=json_set(document,'$.properties.enableSoftDelete',json('false')) WHERE key LIKE '%/vault-2'"); err != nil {
		t.Fatal(err)
	}
	h.Want("PUT /vault-2/secrets/password"+api, `{"value":"dummy"}`, 200)
	h.Want("DELETE /vault-2/secrets/password"+api, "", 200, "recoveryId")
	h.Want("DELETE /vault-2/deletedsecrets/password"+api, "", 403)

	h.Resource(management, "vault-3", properties(map[string]any{"enableSoftDelete": false}))
	h.Want("PUT /vault-3/secrets/password"+api, `{"value":"dummy"}`, 200, `"recoverableDays":0,"recoveryLevel":"Purgeable"`)
	if w := h.Want("DELETE /vault-3/secrets/password"+api, "", 200); strings.Contains(w.Body.String(), "recoveryId") || rows(t, h) != 2 {
		t.Fatal("a vault without soft delete keeps a deleted secret", w.Body)
	}
}

func field(t *testing.T, key map[string]any, name string) []byte {
	t.Helper()
	text, _ := key[name].(string)
	data, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil || len(data) == 0 {
		t.Fatal(name, key)
	}
	return data
}

// The signatures and ciphertexts are those that the public key of the answer
// fits, checked here with the standard library and not with the service.
func TestKeys(t *testing.T) {
	h := newHost(t)
	const address = "/vault-1/keys/signer"
	created := h.Want("POST "+address+"/create"+api, `{"kty":"RSA","tags":{"a":"b"},"attributes":{"nbf":1800000000,"exp":1800000100}}`, 200, `"exportable":false`, `"key_ops":["encrypt","decrypt","sign","verify","wrapKey","unwrapKey"]`, site+"keys/signer/", `"kty":"RSA"`)
	if text := created.Body.String(); strings.Contains(text, `"d"`) || strings.Contains(text, `"p"`) {
		t.Fatal("the private key is shown")
	}
	key := read(t, created).Key
	first := version(key["kid"])
	public := &rsa.PublicKey{N: new(big.Int).SetBytes(field(t, key, "n")), E: int(new(big.Int).SetBytes(field(t, key, "e")).Int64())}
	if public.N.BitLen() != 2048 {
		t.Fatal(public.N.BitLen())
	}
	digest := sha256.Sum256([]byte("message"))
	run := func(operation, algorithm string, value []byte, status int, more string) []byte {
		t.Helper()
		w := h.Want("POST "+address+"/"+first+"/"+operation+api, `{"alg":"`+algorithm+`","value":"`+base64URL(value)+`"`+more+`}`, status)
		if status != 200 || operation == "verify" {
			return w.Body.Bytes()
		}
		data, err := base64.RawURLEncoding.DecodeString(read(t, w).Value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if err := rsa.VerifyPKCS1v15(public, crypto.SHA256, digest[:], run("sign", "RS256", digest[:], 200, "")); err != nil {
		t.Fatal(err)
	}
	signed := run("sign", "PS256", digest[:], 200, "")
	if err := rsa.VerifyPSS(public, crypto.SHA256, digest[:], signed, nil); err != nil {
		t.Fatal(err)
	}
	for _, alg := range []string{"RS384", "RS512", "PS384", "PS512", "RSNULL"} {
		long := make([]byte, 48)
		if strings.HasSuffix(alg, "512") {
			long = make([]byte, 64)
		}
		out := run("verify", alg, run("sign", alg, long, 200, ""), 200, `,"digest":"`+base64URL(long)+`"`)
		if string(out) != "{\"value\":true}\n" {
			t.Fatal(alg, string(out))
		}
		if out := run("verify", alg, make([]byte, 256), 200, `,"digest":"`+base64URL(long)+`"`); string(out) != "{\"value\":false}\n" {
			t.Fatal(alg, string(out))
		}
	}
	sealed, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, public, []byte("data"), nil)
	if err != nil || string(run("decrypt", "RSA-OAEP-256", sealed, 200, "")) != "data" {
		t.Fatal("decrypt", err)
	}
	for _, alg := range []string{"RSA-OAEP-256", "RSA-OAEP", "RSA1_5"} {
		if got := run("unwrapkey", alg, run("wrapkey", alg, []byte("key"), 200, ""), 200, ""); string(got) != "key" {
			t.Fatal(alg, got)
		}
	}
	run("sign", "RS256", digest[:31], 400, "")
	run("sign", "ES256", digest[:], 400, "")
	run("sign", "none", digest[:], 400, "")
	run("sign", "RS256", digest[:], 400, `,"digest":""`)
	run("encrypt", "RS256", digest[:], 400, "")
	run("encrypt", "RSA-OAEP", make([]byte, 215), 400, "")
	run("encrypt", "RSA-OAEP", nil, 400, `,"iv":""`)
	run("decrypt", "RSA-OAEP", sealed, 400, "")
	run("verify", "RS256", signed, 400, "")
	if text := run("sign", "RSNULL", make([]byte, 800), 400, ""); !strings.Contains(string(text), "is too long") {
		t.Fatal("the value was decoded", string(text))
	}

	// Rotation adds a version of the same kind. The old one still works.
	rotated := h.Want("POST "+address+"/rotate"+api, "", 200, `"kty":"RSA"`, `"a":"b"`)
	if read(t, rotated).Key["n"] == key["n"] || strings.Contains(rotated.Body.String(), `"exp"`) {
		t.Fatal("the key was not rotated", rotated.Body)
	}
	h.Want("GET "+address+"/versions"+api, "", 200, first, version(read(t, rotated).Key["kid"]))

	h.Now = h.Now.Add(100 * time.Second)
	run("sign", "RS256", digest[:], 403, "")
	run("wrapkey", "RSA-OAEP", digest[:], 403, "")
	run("decrypt", "RSA-OAEP-256", sealed, 200, "")
	h.Now = h.Now.Add(-101 * time.Second)
	run("encrypt", "RSA-OAEP", digest[:], 403, "")
	h.Now = h.Now.Add(time.Second)
	h.Want("PATCH "+address+"/"+first+api, `{"key_ops":["decrypt"]}`, 200, `"key_ops":["decrypt"]`)
	run("sign", "RS256", digest[:], 403, "")
	run("decrypt", "RSA-OAEP-256", sealed, 200, "")
	h.Want("PATCH "+address+"/"+first+api, `{"attributes":{"enabled":false}}`, 200)
	run("decrypt", "RSA-OAEP-256", sealed, 403, "")
	h.Want("GET "+address+"/"+first+api, "", 200, `"enabled":false`)
	h.Want("DELETE "+address+api, "", 200, `"kty":"RSA"`, "deletedkeys/signer")
	run("decrypt", "RSA-OAEP-256", sealed, 404, "")
	h.Want("GET /vault-1/deletedkeys"+api, "", 200, `"kid":"`+site+`keys/signer"`)
	h.Want("POST "+address+"/create"+api, `{"kty":"RSA"}`, 409)

	for curve, alg := range map[string]string{"P-256": "ES256", "P-384": "ES384", "P-521": "ES512"} {
		key := read(t, h.Want("POST /vault-1/keys/"+curve+"/create"+api, `{"kty":"EC","crv":"`+curve+`"}`, 200, `"crv":"`+curve+`"`, `"key_ops":["sign","verify"]`)).Key
		long := make([]byte, map[string]int{"P-256": 32, "P-384": 48, "P-521": 64}[curve])
		w := h.Want("POST /vault-1/keys/"+curve+"/sign"+api, `{"alg":"`+alg+`","value":"`+base64URL(long)+`"}`, 200) // without a version
		signed, err := base64.RawURLEncoding.DecodeString(read(t, w).Value)
		point, bad := ecdsa.ParseUncompressedPublicKey(curves[curve], append(append([]byte{4}, field(t, key, "x")...), field(t, key, "y")...))
		if err != nil || bad != nil || !ecdsa.Verify(point, long, new(big.Int).SetBytes(signed[:len(signed)/2]), new(big.Int).SetBytes(signed[len(signed)/2:])) {
			t.Fatal(curve, err, bad)
		}
		h.Want("POST /vault-1/keys/"+curve+"/verify"+api, `{"alg":"`+alg+`","digest":"`+base64URL(long)+`","value":"`+base64URL(signed)+`"}`, 200, "true")
		h.Want("POST /vault-1/keys/"+curve+"/verify"+api, `{"alg":"`+alg+`","digest":"`+base64URL(long)+`","value":"AAAA"}`, 200, "false")
		h.Want("POST /vault-1/keys/"+curve+"/sign"+api, `{"alg":"`+alg+`","value":"`+base64URL(long[1:])+`"}`, 400) // ECDSA itself takes any length
		h.Want("POST /vault-1/keys/"+curve+"/encrypt"+api, `{"alg":"RSA-OAEP","value":"AAAA"}`, 403)
		h.Want("POST /vault-1/keys/"+curve+"/rotate"+api, "", 200, `"crv":"`+curve+`"`)
	}
	for _, body := range []string{`{}`, `{"kty":"oct"}`, `{"kty":"RSA-HSM"}`, `{"kty":"EC-HSM"}`, `{"kty":"RSA","key_size":1024}`, `{"kty":"RSA","key_size":2049}`, `{"kty":"RSA","crv":"P-256"}`, `{"kty":"RSA","public_exponent":3}`,
		`{"kty":"EC","crv":"P-256K"}`, `{"kty":"EC","key_size":256}`, `{"kty":"EC","key_ops":["encrypt"]}`, `{"kty":"RSA","key_ops":["sign","sign"]}`, `{"kty":"RSA","key_ops":["export"]}`, `{"kty":"RSA","release_policy":{}}`, `{"kty":"RSA","attributes":{"exportable":true}}`,
		`{"kty":"EC","tags":{"` + strings.Repeat("a", 257) + `":""}}`} {
		h.Want("POST /vault-1/keys/other/create"+api, body, 400, "BadParameter")
	}
	h.Want("GET /vault-1/keys/other"+api, "", 404)
}

func TestImport(t *testing.T) {
	h := newHost(t)
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	number := func(n *big.Int) string { return base64URL(n.Bytes()) }
	rsaKey := func() map[string]any {
		return map[string]any{"kty": "RSA", "n": number(k.N), "e": "AQAB", "d": number(k.D), "p": number(k.Primes[0]), "q": number(k.Primes[1]),
			"dp": number(k.Precomputed.Dp), "dq": number(k.Precomputed.Dq), "qi": number(k.Precomputed.Qinv)}
	}
	point := func(d int64) map[string]any {
		data := big.NewInt(d).FillBytes(make([]byte, 32))
		key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), data)
		if err != nil {
			t.Fatal(err)
		}
		public, _ := key.PublicKey.Bytes()
		return map[string]any{"kty": "EC", "crv": "P-256", "x": base64URL(public[1:33]), "y": base64URL(public[33:]), "d": number(big.NewInt(d))} // d without its zeros
	}
	put := func(key map[string]any, status int, parts ...string) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"key": key})
		return h.Want("PUT /vault-1/keys/imported"+api, string(body), status, parts...).Body.String()
	}
	if text := put(rsaKey(), 200, number(k.N)); strings.Contains(text, number(k.D)) {
		t.Fatal("the private key is shown")
	}
	digest := sha256.Sum256([]byte("message"))
	w := h.Want("POST /vault-1/keys/imported/sign"+api, `{"alg":"RS256","value":"`+base64URL(digest[:])+`"}`, 200)
	signed, _ := base64.RawURLEncoding.DecodeString(read(t, w).Value)
	if err := rsa.VerifyPKCS1v15(&k.PublicKey, crypto.SHA256, digest[:], signed); err != nil {
		t.Fatal(err)
	}
	short := rsaKey()
	delete(short, "dp")
	delete(short, "dq")
	delete(short, "qi")
	put(short, 200)
	put(point(7), 200, `"crv":"P-256"`, point(7)["x"].(string))
	for name, value := range map[string]any{"n": number(new(big.Int).Add(k.N, big.NewInt(2))), "d": "AQAB", "p": "AQ", "q": "", "e": "AAAAAAAAAAAA", "dp": "AQAB", "crv": "P-256", "k": "AQAB", "key_hsm": "AQAB", "x5c": "", "kty": "oct", "key_ops": []string{"import"}} {
		broken := rsaKey()
		broken[name] = value
		if text := put(broken, 400, "BadParameter"); strings.Contains(text, number(k.D)) {
			t.Fatal("an error shows the key")
		}
	}
	small, err := rsa.GenerateKey(rand.Reader, 2050)
	if err != nil {
		t.Fatal(err)
	}
	put(map[string]any{"kty": "RSA", "n": number(small.N), "e": "AQAB", "d": number(small.D), "p": number(small.Primes[0]), "q": number(small.Primes[1])}, 400, "2048")
	for name, value := range map[string]any{"x": point(8)["x"], "y": "AQ", "d": "CA", "crv": "P-256K", "n": "AQ"} {
		broken := point(7)
		broken[name] = value
		put(broken, 400, "BadParameter")
	}
	hsm, _ := json.Marshal(map[string]any{"key": point(7), "Hsm": true})
	h.Want("PUT /vault-1/keys/imported"+api, string(hsm), 400)
	h.Want("PUT /vault-1/keys/imported"+api, `{}`, 400)
	listed(t, h, "/keys/imported/versions"+api, 3)
}

// The bounds hold, and a failure of the storage is not an answer about the data.
func TestBounds(t *testing.T) {
	var handler *Handler
	h := datatest.New(t, ResourceType, func(db *sql.DB, cfg dataplane.Config) (_ http.Handler, err error) {
		handler, err = New(db, cfg)
		return handler, err
	})
	h.Resource(management, "vault-1", properties(nil))
	fill := func(query string, args ...any) {
		t.Helper()
		if _, err := h.DB().Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	h.Want("PUT /vault-1/secrets/first"+api, `{"value":"dummy"}`, 200)
	const versions = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO azure_keyvault_versions(object,size,version,enabled,created,updated,operations,tags,public,material)
 SELECT o.id,?,lower(hex(randomblob(16))),1,1,1,'[]','{}','{}',x'00' FROM n,azure_keyvault_objects o WHERE o.name=?`
	fill(versions, maxVersions-1, 1, "first")
	h.Want("PUT /vault-1/secrets/first"+api, `{"value":"dummy"}`, 409, "QuotaExceeded", "100 versions")
	fill(`WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<?) INSERT INTO azure_keyvault_objects(vault,kind,name,deleted,purge)
 SELECT vault,kind,'s'||i,1,9000000000 FROM n,azure_keyvault_objects`, maxObjects)
	h.Want("PUT /vault-1/secrets/more"+api, `{"value":"dummy"}`, 409, "QuotaExceeded", "Purge")
	h.Want("POST /vault-1/keys/apart/create"+api, `{"kty":"EC"}`, 200) // keys are counted apart
	h.Want("DELETE /vault-1/secrets/first"+api, "", 200)
	h.Want("DELETE /vault-1/deletedsecrets/first"+api, "", 204)
	h.Want("PUT /vault-1/secrets/more"+api, `{"value":"dummy"}`, 200)

	// A full vault does not stop another one before all of them are full.
	fill(versions, 1, maxVaultBytes, "more")
	h.Want("PUT /vault-1/secrets/more"+api, `{"value":"dummy"}`, 409, "8 MiB")
	h.Resource(management, "vault-2", properties(nil))
	h.Want("PUT /vault-2/secrets/other"+api, `{"value":"dummy"}`, 200)
	fill("UPDATE azure_keyvault_versions SET size=? WHERE size=?", maxStoredBytes, maxVaultBytes)
	h.Want("PUT /vault-2/secrets/other"+api, `{"value":"dummy"}`, 409, "32 MiB")
	h.Want("PATCH /vault-2/secrets/other"+api, `{"tags":{"a":"b"}}`, 409, "32 MiB")
	listed(t, h, "/secrets/more/versions"+api, 2)

	// The simulator makes one key at a time, and nobody waits for long.
	h.Want("DELETE /vault-1/secrets/more"+api, "", 200)
	h.Want("DELETE /vault-1/deletedsecrets/more"+api, "", 204)
	defer func(wait time.Duration) { maxWait = wait }(maxWait)
	maxWait = time.Millisecond
	handler.making <- struct{}{}
	h.Want("POST /vault-1/keys/late/create"+api, `{"kty":"EC"}`, 429, "Throttled")
	<-handler.making
	h.Want("POST /vault-1/keys/late/create"+api, `{"kty":"EC"}`, 200)

	fill("ALTER TABLE azure_keyvault_versions RENAME COLUMN material TO gone")
	h.Want("GET /vault-1/keys/late"+api, "", 200) // does not touch the private key
	for _, request := range []string{"GET /vault-2/secrets/other" + api, "PUT /vault-2/secrets/new" + api} {
		body := ""
		if strings.HasPrefix(request, "PUT") {
			body = `{"value":"canary"}`
		}
		if w := h.Want(request, body, 500, "Local storage operation failed"); strings.Contains(w.Body.String(), "canary") || strings.Contains(w.Body.String(), "column") {
			t.Fatal(w.Body)
		}
	}
}
