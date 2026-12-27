package kms

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

// service is an engine on a state file with a clock of its own.
type service struct {
	*testing.T
	engine *Engine
	db     *sql.DB
	serve  func(http.Handler, http.ResponseWriter, *http.Request)
	now    time.Time
	caller string
}

// start opens the state file, or without a path a new one that serves each
// request with the storage faults first.
func start(t *testing.T, path string, now time.Time) *service {
	t.Helper()
	s := &service{T: t, now: now, caller: "owner"}
	if path == "" {
		faults := storagefault.Open(t)
		s.db, s.serve = faults.DB, faults.Serve
	} else {
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		s.db, s.serve = store.Database(), http.Handler.ServeHTTP
	}
	var err error
	s.engine, err = New(s.db, Config{Project: "p", Owner: "owner", Locations: []string{"global", "us-east1"},
		Subject: func(context.Context) (string, bool) { return s.caller, true }, Now: func() time.Time { return s.now }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type object = map[string]any

func (s *service) call(want int, method, path string, body object) object {
	s.Helper()
	raw := []byte{}
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, Prefix+"projects/p/locations/global/"+path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.serve(s.engine, w, r)
	reply := object{}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != want {
		s.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	return reply
}

func (s *service) refused(status, method, path string, body object) string {
	s.Helper()
	code := map[string]int{"INVALID_ARGUMENT": 400, "FAILED_PRECONDITION": 400, "NOT_FOUND": 404, "ALREADY_EXISTS": 409, "PERMISSION_DENIED": 403, "UNIMPLEMENTED": 501}[status]
	failure := s.call(code, method, path, body)["error"].(object)
	if failure["status"] != status {
		s.Fatalf("%s %s: %v", method, path, failure)
	}
	return failure["message"].(string)
}

// key makes a key in the ring r and returns its path.
func (s *service) key(id, purpose, algorithm string, more object) string {
	s.Helper()
	body := object{"purpose": purpose}
	if algorithm != "" {
		body["versionTemplate"] = object{"algorithm": algorithm}
	}
	for name, value := range more {
		body[name] = value
	}
	s.call(200, "POST", "keyRings/r/cryptoKeys?cryptoKeyId="+id, body)
	return "keyRings/r/cryptoKeys/" + id
}

var begin = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

func TestEncryptWithVersions(t *testing.T) {
	s := start(t, "", begin)
	s.call(200, "POST", "keyRings?keyRingId=r", nil)
	k := s.key("k", "ENCRYPT_DECRYPT", "GOOGLE_SYMMETRIC_ENCRYPTION", nil)
	other := s.key("other", "ENCRYPT_DECRYPT", "GOOGLE_SYMMETRIC_ENCRYPTION", nil)
	data, more := []byte("a small secret"), []byte("order 7")
	sealed := s.call(200, "POST", k+":encrypt", object{"plaintext": data, "additionalAuthenticatedData": more, "plaintextCrc32c": sum(data)})
	if sealed["verifiedPlaintextCrc32c"] != true || sealed["verifiedAdditionalAuthenticatedDataCrc32c"] != false || !strings.HasSuffix(sealed["name"].(string), "/cryptoKeyVersions/1") {
		t.Fatal(sealed)
	}
	text := sealed["ciphertext"]
	message := s.refused("INVALID_ARGUMENT", "POST", k+":encrypt", object{"plaintext": data, "plaintextCrc32c": sum(more)})
	if message != "The checksum in field plaintext_crc32c did not match the data in field plaintext." {
		t.Fatal(message)
	}
	s.refused("INVALID_ARGUMENT", "POST", k+":encrypt", object{"plaintext": make([]byte, maxData+1)})
	s.refused("INVALID_ARGUMENT", "POST", k+":decrypt", object{"ciphertext": text})
	s.refused("INVALID_ARGUMENT", "POST", other+":decrypt", object{"ciphertext": text, "additionalAuthenticatedData": more})

	// A new primary version encrypts, and the old one still decrypts its own.
	s.call(200, "POST", k+"/cryptoKeyVersions", nil)
	s.call(200, "POST", k+":updatePrimaryVersion", object{"cryptoKeyVersionId": "2"})
	if name := s.call(200, "POST", k+":encrypt", object{"plaintext": data})["name"].(string); !strings.HasSuffix(name, "/2") {
		t.Fatal(name)
	}
	opened := s.call(200, "POST", k+":decrypt", object{"ciphertext": text, "additionalAuthenticatedData": more})
	if opened["plaintext"] != "YSBzbWFsbCBzZWNyZXQ=" || opened["usedPrimary"] != false {
		t.Fatal(opened)
	}
	s.call(200, "PATCH", k+"/cryptoKeyVersions/1?updateMask=state", object{"state": 2})
	s.refused("FAILED_PRECONDITION", "POST", k+":decrypt", object{"ciphertext": text, "additionalAuthenticatedData": more})

	bare := s.key("raw", "RAW_ENCRYPT_DECRYPT", "AES_256_GCM", nil) + "/cryptoKeyVersions/1"
	box := s.call(200, "POST", bare+":rawEncrypt", object{"plaintext": data, "additionalAuthenticatedData": more})
	open := object{"ciphertext": box["ciphertext"], "initializationVector": box["initializationVector"], "additionalAuthenticatedData": more}
	if s.call(200, "POST", bare+":rawDecrypt", open)["plaintext"] != "YSBzbWFsbCBzZWNyZXQ=" {
		t.Fatal("raw decryption")
	}
	open["initializationVector"] = make([]byte, nonceSize)
	s.refused("INVALID_ARGUMENT", "POST", bare+":rawDecrypt", open)
	s.refused("FAILED_PRECONDITION", "POST", bare+":macSign", object{"data": data})
}

func TestSignatures(t *testing.T) {
	s := start(t, "", begin)
	s.call(200, "POST", "keyRings?keyRingId=r", nil)
	data := []byte("signed text")
	short, long := sha256.Sum256(data), sha512.Sum384(data)
	for id, check := range map[string]func(public any, signature []byte) bool{
		"RSA_SIGN_PSS_2048_SHA256": func(public any, signature []byte) bool {
			return rsa.VerifyPSS(public.(*rsa.PublicKey), crypto.SHA256, short[:], signature, &rsa.PSSOptions{SaltLength: 32}) == nil
		},
		"RSA_SIGN_PKCS1_2048_SHA256": func(public any, signature []byte) bool {
			return rsa.VerifyPKCS1v15(public.(*rsa.PublicKey), crypto.SHA256, short[:], signature) == nil
		},
		"RSA_SIGN_RAW_PKCS1_2048": func(public any, signature []byte) bool {
			return rsa.VerifyPKCS1v15(public.(*rsa.PublicKey), 0, data, signature) == nil
		},
		"EC_SIGN_P256_SHA256": func(public any, signature []byte) bool {
			return ecdsa.VerifyASN1(public.(*ecdsa.PublicKey), short[:], signature)
		},
		"EC_SIGN_P384_SHA384": func(public any, signature []byte) bool {
			return ecdsa.VerifyASN1(public.(*ecdsa.PublicKey), long[:], signature)
		},
		"EC_SIGN_ED25519": func(public any, signature []byte) bool {
			return ed25519.Verify(public.(ed25519.PublicKey), data, signature)
		},
	} {
		v := s.key(id, "ASYMMETRIC_SIGN", id, nil) + "/cryptoKeyVersions/1"
		block, _ := pem.Decode([]byte(s.call(200, "GET", v+"/publicKey", nil)["pem"].(string)))
		public, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			t.Fatal(id, err)
		}
		if !check(public, decode(s, s.call(200, "POST", v+":asymmetricSign", object{"data": data})["signature"])) {
			t.Error(id, "does not verify a signature of data")
		}
		digest, kind := short[:], "sha256"
		if strings.HasSuffix(id, "384") {
			digest, kind = long[:], "sha384"
		}
		if algorithms[id].hash == 0 {
			s.refused("INVALID_ARGUMENT", "POST", v+":asymmetricSign", object{"digest": object{kind: digest}})
			continue
		}
		if !check(public, decode(s, s.call(200, "POST", v+":asymmetricSign", object{"digest": object{kind: digest}, "digestCrc32c": sum(digest)})["signature"])) {
			t.Error(id, "does not verify a signature of a digest")
		}
		s.refused("INVALID_ARGUMENT", "POST", v+":asymmetricSign", object{"digest": object{"sha512": make([]byte, 64)}})
		s.refused("INVALID_ARGUMENT", "POST", v+":asymmetricSign", object{"digest": object{kind: digest}, "data": data})
	}

	v := s.key("open", "ASYMMETRIC_DECRYPT", "RSA_DECRYPT_OAEP_2048_SHA256", nil) + "/cryptoKeyVersions/1"
	der := s.call(200, "GET", v+"/publicKey?publicKeyFormat=DER", nil)["publicKey"].(object)
	public, err := x509.ParsePKIXPublicKey(decode(s, der["data"]))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, public.(*rsa.PublicKey), data, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.call(200, "POST", v+":asymmetricDecrypt", object{"ciphertext": sealed}); !bytes.Equal(decode(s, got["plaintext"]), data) {
		t.Fatal(got)
	}
	s.refused("INVALID_ARGUMENT", "POST", v+":asymmetricDecrypt", object{"ciphertext": sealed[1:]})

	v = s.key("mac", "MAC", "HMAC_SHA256", nil) + "/cryptoKeyVersions/1"
	tag := s.call(200, "POST", v+":macSign", object{"data": data})["mac"]
	var secret []byte
	if err := s.db.QueryRow("SELECT data FROM gcp_kms_material ORDER BY version DESC LIMIT 1").Scan(&secret); err != nil {
		t.Fatal(err)
	}
	own := hmac.New(sha256.New, secret)
	own.Write(data)
	if !hmac.Equal(own.Sum(nil), decode(s, tag)) {
		t.Fatal("the tag is not an HMAC of the data")
	}
	for text, same := range map[string]bool{"signed text": true, "other text": false} {
		got := s.call(200, "POST", v+":macVerify", object{"data": []byte(text), "mac": tag})
		if got["success"] != same || got["verifiedSuccessIntegrity"] != same {
			t.Fatal(text, got)
		}
	}
}

func decode(s *service, value any) []byte {
	raw, _ := json.Marshal(value)
	var data []byte
	if err := json.Unmarshal(raw, &data); err != nil {
		s.Fatal(err)
	}
	return data
}

// The material of a destroyed version is in no byte of the state file, also when
// the simulator did not run at the time of the destruction.
func TestDestroyedMaterialLeavesTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	s := start(t, path, begin)
	s.call(200, "POST", "keyRings?keyRingId=r", nil)
	k := s.key("k", "ENCRYPT_DECRYPT", "", object{"destroyScheduledDuration": "86400s"})
	s.key("big", "ASYMMETRIC_SIGN", "RSA_SIGN_PSS_2048_SHA256", object{"destroyScheduledDuration": "86400s"})
	materials := [][]byte{}
	rows, err := s.db.Query("SELECT data FROM gcp_kms_material")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			t.Fatal(err)
		}
		materials = append(materials, data[len(data)/4:][:16], data[len(data)-16:])
	}
	rows.Close()
	kept := func() (n int) {
		file, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, data := range materials {
			n += bytes.Count(file, data)
		}
		return n
	}
	if len(materials) != 4 || kept() != 4 {
		t.Fatal(len(materials), kept())
	}
	sealed := s.call(200, "POST", k+":encrypt", object{"plaintext": []byte("x")})["ciphertext"]
	first := k + "/cryptoKeyVersions/1"
	if v := s.call(200, "POST", first+":destroy", object{}); v["state"] != "DESTROY_SCHEDULED" || v["destroyTime"] != "2026-03-02T00:00:00Z" {
		t.Fatal(v)
	}
	s.refused("FAILED_PRECONDITION", "POST", k+":decrypt", object{"ciphertext": sealed})
	s.refused("FAILED_PRECONDITION", "PATCH", first+"?updateMask=state", object{"state": "ENABLED"})
	s.call(200, "POST", k+":updatePrimaryVersion", object{"cryptoKeyVersionId": "1"})
	s.refused("FAILED_PRECONDITION", "POST", k+":encrypt", object{"plaintext": []byte("x")})
	if v := s.call(200, "POST", first+":restore", object{}); v["state"] != "DISABLED" || v["destroyTime"] != nil {
		t.Fatal(v)
	}
	s.call(200, "PATCH", first+"?updateMask=state", object{"state": "ENABLED"})
	s.call(200, "POST", k+":decrypt", object{"ciphertext": sealed})
	s.call(200, "POST", first+":destroy", object{})
	s.now = begin.Add(24*time.Hour - time.Second)
	s.call(200, "POST", first+":restore", object{})
	s.call(200, "POST", first+":destroy", object{})
	s.db.Close()

	s = start(t, path, begin.Add(48*time.Hour))
	if n := kept(); n != 2 {
		t.Fatalf("%d parts of the material are in the file, want those of the other key", n)
	}
	if v := s.call(200, "GET", first, nil); v["state"] != "DESTROYED" || v["destroyEventTime"] != "2026-03-03T00:00:00Z" {
		t.Fatal(v)
	}
	s.refused("FAILED_PRECONDITION", "POST", k+":decrypt", object{"ciphertext": sealed})
	// The first request after the time is refused, and still destroys.
	s.call(200, "POST", "keyRings/r/cryptoKeys/big/cryptoKeyVersions/1:destroy", object{})
	s.now = s.now.Add(24 * time.Hour)
	s.refused("FAILED_PRECONDITION", "POST", "keyRings/r/cryptoKeys/big/cryptoKeyVersions/1:restore", object{})
	if n := kept(); n != 0 {
		t.Fatalf("%d parts of destroyed material are in the file", n)
	}
}

func TestAutomaticRotation(t *testing.T) {
	s := start(t, "", begin)
	s.call(200, "POST", "keyRings?keyRingId=r", nil)
	k := s.key("k", "ENCRYPT_DECRYPT", "", object{"rotationPeriod": "86400s", "nextRotationTime": "2026-03-02T00:00:00Z"})
	// Two and a half periods pass while nobody calls: one rotation catches up.
	s.now = begin.Add(84 * time.Hour)
	got := s.call(200, "GET", k, nil)
	if got["nextRotationTime"] != "2026-03-05T00:00:00Z" || !strings.HasSuffix(got["primary"].(object)["name"].(string), "/2") {
		t.Fatal(got)
	}
	if list := s.call(200, "GET", k+"/cryptoKeyVersions?pageSize=1", nil); list["totalSize"] != 2.0 || list["nextPageToken"] == nil {
		t.Fatal(list)
	}
	s.call(200, "PATCH", k+"?updateMask=rotationPeriod,nextRotationTime,labels", object{"labels": object{"team": "red"}})
	s.now = begin.Add(1000 * time.Hour)
	if got = s.call(200, "GET", k, nil); got["nextRotationTime"] != nil || got["labels"].(object)["team"] != "red" || !strings.HasSuffix(got["primary"].(object)["name"].(string), "/2") {
		t.Fatal(got)
	}
}

func TestRefusals(t *testing.T) {
	s := start(t, "", begin)
	s.call(200, "POST", "keyRings?keyRingId=r", nil)
	s.refused("ALREADY_EXISTS", "POST", "keyRings?keyRingId=r", nil)
	s.refused("INVALID_ARGUMENT", "POST", "keyRings?keyRingId=a.b", nil)
	s.refused("NOT_FOUND", "POST", "keyRings/none/cryptoKeys?cryptoKeyId=k", object{"purpose": "MAC", "versionTemplate": object{"algorithm": "HMAC_SHA256"}})
	for _, body := range []object{
		{},
		{"purpose": "MAC"},
		{"purpose": "MAC", "versionTemplate": object{"algorithm": "EC_SIGN_P256_SHA256"}},
		{"purpose": "ENCRYPT_DECRYPT", "versionTemplate": object{"protectionLevel": "HSM"}},
		{"purpose": "ENCRYPT_DECRYPT", "importOnly": true},
		{"purpose": "ENCRYPT_DECRYPT", "rotationPeriod": "86400s"},
		{"purpose": "ENCRYPT_DECRYPT", "rotationPeriod": "3600s", "nextRotationTime": "2026-03-02T00:00:00Z"},
		{"purpose": "ENCRYPT_DECRYPT", "rotationPeriod": "3153600001s", "nextRotationTime": "2026-03-02T00:00:00Z"},
		{"purpose": "ENCRYPT_DECRYPT", "destroyScheduledDuration": "60s"},
	} {
		s.refused("INVALID_ARGUMENT", "POST", "keyRings/r/cryptoKeys?cryptoKeyId=k", body)
	}
	s.refused("UNIMPLEMENTED", "DELETE", "keyRings/r/cryptoKeys/k", nil)
	k := s.key("k", "ENCRYPT_DECRYPT", "", nil)
	s.refused("UNIMPLEMENTED", "GET", k+":getIamPolicy", nil)
	s.refused("INVALID_ARGUMENT", "PATCH", k+"?updateMask=purpose", object{"purpose": "MAC"})
	s.caller = "guest"
	s.refused("PERMISSION_DENIED", "GET", k, nil)
	s.refused("PERMISSION_DENIED", "POST", k+":encrypt", object{"plaintext": "eA=="})
}

// A key without a version needs no room for key material.
func TestKeyWithoutVersionFitsBesideFullMaterial(t *testing.T) {
	s := start(t, "", time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC))
	s.call(200, "POST", "keyRings?keyRingId=r", object{})
	s.key("k", "MAC", "HMAC_SHA256", nil)
	for _, statement := range []string{
		`WITH RECURSIVE n(i) AS (SELECT 2 UNION ALL SELECT i+1 FROM n WHERE i<` + strconv.Itoa(maxLive) + `)
			INSERT INTO gcp_kms_versions(key, number, algorithm, state, created) SELECT (SELECT max(seq) FROM gcp_kms_keys), i, 'HMAC_SHA256', 'ENABLED', 0 FROM n`,
		"INSERT OR IGNORE INTO " + string(keyMaterial) + "(version, data) SELECT seq, x'00' FROM gcp_kms_versions",
	} {
		if _, err := s.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	body := object{"purpose": "MAC", "versionTemplate": object{"algorithm": "HMAC_SHA256"}}
	s.call(429, "POST", "keyRings/r/cryptoKeys?cryptoKeyId=with", body)
	s.call(200, "POST", "keyRings/r/cryptoKeys?cryptoKeyId=without&skipInitialVersionCreation=true", body)
}
