package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type pcLab struct{ *harness }

// newPCLab serves both Payment Cryptography models. The clock has a
// millisecond part, so a timestamp cut to whole seconds would be noticed.
func newPCLab(t *testing.T) *pcLab {
	t.Helper()
	h := newHarness(t, paymentCryptography, paymentCryptographyData)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return &pcLab{h}
}

func (l *pcLab) cpIn(region, op string, input any) reply {
	l.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "PaymentCryptographyControlPlane."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(req, "payment-cryptography", region)
	return l.do(req)
}

func (l *pcLab) cp(op string, input any) reply { l.t.Helper(); return l.cpIn("us-east-1", op, input) }

func (l *pcLab) dpIn(region, path string, input any) reply {
	l.t.Helper()
	return l.in(region, pcDataModel, "POST", path, input)
}

func (l *pcLab) dp(path string, input any) reply {
	l.t.Helper()
	return l.dpIn("us-east-1", path, input)
}

func pcAttributes(usage, algorithm string, modes ...string) map[string]any {
	set := map[string]any{}
	for _, mode := range modes {
		set[mode] = true
	}
	return map[string]any{"KeyUsage": usage, "KeyClass": "SYMMETRIC_KEY", "KeyAlgorithm": algorithm, "KeyModesOfUse": set}
}

func (l *pcLab) keyIn(region, usage, algorithm string, modes ...string) string {
	l.t.Helper()
	r := l.cpIn(region, "CreateKey", map[string]any{"Exportable": true, "KeyAttributes": pcAttributes(usage, algorithm, modes...)})
	expect(l.t, r, 200, "")
	return str(r.body["Key"].(map[string]any)["KeyArn"])
}

func (l *pcLab) key(usage, algorithm string, modes ...string) string {
	l.t.Helper()
	return l.keyIn("us-east-1", usage, algorithm, modes...)
}

func (l *pcLab) dataKey() string {
	return l.key("TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY", "AES_128", "Encrypt", "Decrypt", "Wrap", "Unwrap")
}

// material replaces a key's stored material and check value with those of a
// published test key, so a request through the API can be checked against a
// published result.
func (l *pcLab) material(arn, hexKey string) {
	l.t.Helper()
	key, err := hex.DecodeString(strings.ReplaceAll(hexKey, " ", ""))
	if err != nil {
		l.t.Fatal(err)
	}
	var algorithm string
	if err := l.db.QueryRow("SELECT algorithm FROM aws_paymentcrypto_keys WHERE arn=?", arn).Scan(&algorithm); err != nil {
		l.t.Fatal(err)
	}
	kcv, err := pcKCV(algorithm, key)
	if err != nil {
		l.t.Fatal(err)
	}
	inject(l.t, l.db, "UPDATE aws_paymentcrypto_keys SET material=x'"+hex.EncodeToString(key)+"', kcv='"+kcv+"' WHERE arn='"+arn+"'")
}

func (l *pcLab) getKey(identifier string) map[string]any {
	l.t.Helper()
	r := l.cp("GetKey", map[string]any{"KeyIdentifier": identifier})
	expect(l.t, r, 200, "")
	return r.body["Key"].(map[string]any)
}

func (l *pcLab) count(query string, args ...any) int {
	l.t.Helper()
	var n int
	if err := l.db.QueryRow(query, args...).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

// dump renders every Payment Cryptography row, to prove a refusal wrote nothing.
func (l *pcLab) dump() string {
	l.t.Helper()
	var out []string
	for _, query := range []string{
		"SELECT seq||'|'||arn||'|'||enabled||'|'||ifnull(start_ms,'')||'|'||ifnull(stop_ms,'')||'|'||ifnull(delete_ms,'')||'|'||ifnull(hex(material),'') FROM aws_paymentcrypto_keys ORDER BY seq",
		"SELECT arn||'|'||tag||'|'||value FROM aws_paymentcrypto_tags ORDER BY arn, tag",
		"SELECT seq||'|'||region||'|'||name||'|'||ifnull(key_arn,'') FROM aws_paymentcrypto_aliases ORDER BY seq",
	} {
		rows, err := l.db.Query(query)
		if err != nil {
			l.t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				l.t.Fatal(err)
			}
			out = append(out, line)
		}
		rows.Close()
	}
	return strings.Join(out, "\n")
}

func pcKeyPath(identifier, verb string) string {
	return "/keys/" + url.PathEscape(identifier) + "/" + verb
}

func pcEpoch(t *testing.T, value any) time.Time {
	t.Helper()
	number, ok := value.(json.Number)
	if !ok {
		t.Fatalf("timestamp %v (%T) is not a JSON number of epoch seconds", value, value)
	}
	seconds, err := number.Float64()
	if err != nil {
		t.Fatal(err)
	}
	return time.UnixMilli(int64(seconds*1000 + 0.5)).UTC()
}

func TestPaymentCryptographyStartupStoresNoRows(t *testing.T) {
	l := newPCLab(t)
	if n := l.count("SELECT (SELECT count(*) FROM aws_catalog_resources)+(SELECT count(*) FROM aws_paymentcrypto_keys)+(SELECT count(*) FROM aws_paymentcrypto_tags)+(SELECT count(*) FROM aws_paymentcrypto_aliases)"); n != 0 {
		t.Fatal(n)
	}
}

func TestPaymentCryptographyCreateKeyWireShape(t *testing.T) {
	l := newPCLab(t)
	r := l.cp("CreateKey", map[string]any{"Exportable": false, "KeyAttributes": pcAttributes("TR31_C0_CARD_VERIFICATION_KEY", "TDES_2KEY", "Generate", "Verify"),
		"Tags": []any{map[string]any{"Key": "BIN", "Value": "20130622"}}})
	expect(t, r, 200, "")
	key := r.body["Key"].(map[string]any)
	arn := str(key["KeyArn"])
	if !regexpMatch(`^arn:aws:payment-cryptography:us-east-1:000000000000:key/[0-9a-z]{16}$`, arn) {
		t.Fatal(arn)
	}
	want := map[string]any{
		"KeyArn": arn, "KeyCheckValueAlgorithm": "ANSI_X9_24", "Enabled": true, "Exportable": false, "KeyState": "CREATE_COMPLETE", "KeyOrigin": "AWS_PAYMENT_CRYPTOGRAPHY",
		"KeyAttributes": map[string]any{"KeyUsage": "TR31_C0_CARD_VERIFICATION_KEY", "KeyClass": "SYMMETRIC_KEY", "KeyAlgorithm": "TDES_2KEY",
			"KeyModesOfUse": map[string]any{"Encrypt": false, "Decrypt": false, "Wrap": false, "Unwrap": false, "Generate": true, "Sign": false, "Verify": true, "DeriveKey": false, "NoRestrictions": false}},
	}
	for name, value := range want {
		if fmt.Sprint(key[name]) != fmt.Sprint(value) {
			t.Errorf("%s = %v, want %v", name, key[name], value)
		}
	}
	// Timestamps are epoch seconds with the clock's milliseconds.
	for _, name := range []string{"CreateTimestamp", "UsageStartTimestamp"} {
		if got := pcEpoch(t, key[name]); !got.Equal(l.now) {
			t.Errorf("%s = %v, want %v", name, got, l.now)
		}
	}
	for _, absent := range []string{"UsageStopTimestamp", "DeletePendingTimestamp", "DeleteTimestamp", "DeriveKeyUsage", "MultiRegionKeyType", "PrimaryRegion", "ReplicationStatus"} {
		if _, present := key[absent]; present {
			t.Errorf("%s is present: %v", absent, key[absent])
		}
	}
	// The check value is the one of the stored material, and no response
	// carries the material.
	var material []byte
	if err := l.db.QueryRow("SELECT material FROM aws_paymentcrypto_keys WHERE arn=?", arn).Scan(&material); err != nil || len(material) != 16 {
		t.Fatal(len(material), err)
	}
	if kcv, _ := pcKCV("TDES_2KEY", material); kcv != key["KeyCheckValue"] || len(kcv) != 6 {
		t.Fatalf("KeyCheckValue %v, stored material gives %s", key["KeyCheckValue"], kcv)
	}
	for _, encoded := range []string{hex.EncodeToString(material), strings.ToUpper(hex.EncodeToString(material))} {
		if strings.Contains(r.raw, encoded) || strings.Contains(l.cp("GetKey", map[string]any{"KeyIdentifier": arn}).raw, encoded) {
			t.Fatal("a response carries key material")
		}
	}
	if got := l.getKey(arn); fmt.Sprint(got) != fmt.Sprint(key) {
		t.Fatalf("GetKey %v differs from CreateKey %v", got, key)
	}
	// A key created disabled has no usage start.
	off := l.cp("CreateKey", map[string]any{"Exportable": true, "Enabled": false, "KeyAttributes": pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA512", "Generate", "Verify")})
	expect(t, off, 200, "")
	disabled := off.body["Key"].(map[string]any)
	if disabled["Enabled"] != false || disabled["UsageStartTimestamp"] != nil || disabled["KeyCheckValueAlgorithm"] != "HMAC" || disabled["Exportable"] != true {
		t.Fatal(disabled)
	}
	listed := l.cp("ListKeys", map[string]any{})
	expect(t, listed, 200, "")
	summaries := listed.body["Keys"].([]any)
	if len(summaries) != 2 {
		t.Fatal(listed.raw)
	}
	first := summaries[0].(map[string]any)
	if len(first) != 6 || first["KeyArn"] != arn || first["KeyState"] != "CREATE_COMPLETE" || first["KeyCheckValue"] != key["KeyCheckValue"] || first["Enabled"] != true || first["Exportable"] != false ||
		fmt.Sprint(first["KeyAttributes"]) != fmt.Sprint(key["KeyAttributes"]) {
		t.Fatal(first)
	}
	tags := l.cp("ListTagsForResource", map[string]any{"ResourceArn": arn})
	if fmt.Sprint(tags.body["Tags"]) != "[map[Key:BIN Value:20130622]]" {
		t.Fatal(tags.raw)
	}
}

func regexpMatch(pattern, text string) bool {
	return compiledPattern(strings.Trim(pattern, "^$")).MatchString(text)
}

// Every combination the user guide lists creates a key, and its check value
// algorithm follows from the key algorithm.
func TestPaymentCryptographyCreateKeyAcceptsEveryDocumentedCombination(t *testing.T) {
	l := newPCLab(t)
	created := 0
	for usage, allowed := range pcSymmetricUsages {
		for _, algorithm := range allowed.algorithms {
			for _, modes := range allowed.modes {
				r := l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": pcAttributes(usage, algorithm, modes...)})
				if r.status != 200 {
					t.Fatalf("%s %s %v: %d %s", usage, algorithm, modes, r.status, r.raw)
				}
				key := r.body["Key"].(map[string]any)
				if key["KeyCheckValueAlgorithm"] != pcDefaultKCVAlgorithm(algorithm) {
					t.Fatalf("%s: %v", algorithm, key["KeyCheckValueAlgorithm"])
				}
				created++
			}
		}
	}
	if len(pcSymmetricUsages) != 18 || created != l.count("SELECT count(*) FROM aws_paymentcrypto_keys") {
		t.Fatal(len(pcSymmetricUsages), created)
	}
}

func TestPaymentCryptographyCreateKeyRefusalsStoreNothing(t *testing.T) {
	l := newPCLab(t)
	d0 := func(algorithm string, modes ...string) map[string]any {
		return pcAttributes("TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY", algorithm, modes...)
	}
	asymmetric := pcAttributes("TR31_D1_ASYMMETRIC_KEY_FOR_DATA_ENCRYPTION", "RSA_2048", "Encrypt", "Decrypt", "Wrap", "Unwrap")
	asymmetric["KeyClass"] = "ASYMMETRIC_KEY_PAIR"
	public := d0("AES_128", "Encrypt", "Wrap")
	public["KeyClass"] = "PUBLIC_KEY"
	manyTags := []any{}
	for i := range 51 {
		manyTags = append(manyTags, map[string]any{"Key": fmt.Sprintf("k%02d", i), "Value": "v"})
	}
	for name, c := range map[string]struct {
		input map[string]any
		code  string
	}{
		"asymmetric key pair":           {map[string]any{"Exportable": true, "KeyAttributes": asymmetric}, "ValidationException"},
		"public key class":              {map[string]any{"Exportable": true, "KeyAttributes": public}, "ValidationException"},
		"asymmetric usage as symmetric": {map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_S0_ASYMMETRIC_KEY_FOR_DIGITAL_SIGNATURE", "AES_128", "Sign")}, "ValidationException"},
		"unused pin generation usage":   {map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_P1_PIN_GENERATION_KEY", "TDES_3KEY", "Encrypt", "Decrypt", "Wrap", "Unwrap")}, "ValidationException"},
		"RSA algorithm":                 {map[string]any{"Exportable": true, "KeyAttributes": d0("RSA_2048", "Encrypt", "Wrap")}, "ValidationException"},
		"HMAC algorithm for encryption": {map[string]any{"Exportable": true, "KeyAttributes": d0("HMAC_SHA256", "Encrypt", "Wrap")}, "ValidationException"},
		"AES for a retail MAC key":      {map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_M3_ISO_9797_3_MAC_KEY", "AES_128", "Generate")}, "ValidationException"},
		"no mode":                       {map[string]any{"Exportable": true, "KeyAttributes": d0("AES_128")}, "ValidationException"},
		"encrypt alone":                 {map[string]any{"Exportable": true, "KeyAttributes": d0("AES_128", "Encrypt")}, "ValidationException"},
		"encrypt and unwrap":            {map[string]any{"Exportable": true, "KeyAttributes": d0("AES_128", "Encrypt", "Unwrap")}, "ValidationException"},
		"no restrictions with another":  {map[string]any{"Exportable": true, "KeyAttributes": d0("AES_128", "Encrypt", "Wrap", "NoRestrictions")}, "ValidationException"},
		"generate on an encryption key": {map[string]any{"Exportable": true, "KeyAttributes": d0("AES_128", "Generate")}, "ValidationException"},
		"derive on a MAC key":           {map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_M6_ISO_9797_5_CMAC_KEY", "AES_128", "DeriveKey")}, "ValidationException"},
		"CMAC check value for TDES":     {map[string]any{"Exportable": true, "KeyCheckValueAlgorithm": "CMAC", "KeyAttributes": d0("TDES_2KEY", "Encrypt", "Wrap")}, "ValidationException"},
		"X9.24 check value for AES":     {map[string]any{"Exportable": true, "KeyCheckValueAlgorithm": "ANSI_X9_24", "KeyAttributes": d0("AES_128", "Encrypt", "Wrap")}, "ValidationException"},
		"SHA-1 check value":             {map[string]any{"Exportable": true, "KeyCheckValueAlgorithm": "SHA_1", "KeyAttributes": d0("AES_128", "Encrypt", "Wrap")}, "ValidationException"},
		"derive key usage":              {map[string]any{"Exportable": true, "DeriveKeyUsage": "TR31_P0_PIN_ENCRYPTION_KEY", "KeyAttributes": d0("AES_128", "Encrypt", "Wrap")}, "ValidationException"},
		"replication":                   {map[string]any{"Exportable": true, "ReplicationRegions": []any{"us-west-2"}, "KeyAttributes": d0("AES_128", "Encrypt", "Wrap")}, "ValidationException"},
		"repeated tag key":              {map[string]any{"Exportable": true, "Tags": []any{map[string]any{"Key": "a", "Value": "1"}, map[string]any{"Key": "a", "Value": "2"}}, "KeyAttributes": d0("AES_128", "Encrypt", "Wrap")}, "ValidationException"},
		"fifty-one tags":                {map[string]any{"Exportable": true, "Tags": manyTags, "KeyAttributes": d0("AES_128", "Encrypt", "Wrap")}, "ServiceQuotaExceededException"},
		"missing exportable":            {map[string]any{"KeyAttributes": d0("AES_128", "Encrypt", "Wrap")}, "ValidationException"},
		"unknown usage":                 {map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_M0_ISO_16609_MAC_KEY", "TDES_2KEY", "Generate")}, "ValidationException"},
		"empty tag value":               {map[string]any{"Exportable": true, "Tags": []any{map[string]any{"Key": "a", "Value": ""}}, "KeyAttributes": d0("AES_128", "Encrypt", "Wrap")}, "ValidationException"},
		"unknown member":                {map[string]any{"Exportable": true, "KeyAttributes": d0("AES_128", "Encrypt", "Wrap"), "KeyMaterial": "00"}, "ValidationException"},
	} {
		expectNamed(t, name, l.cp("CreateKey", c.input), 400, c.code)
	}
	if got := l.dump(); got != "" {
		t.Fatalf("refused CreateKey stored rows:\n%s", got)
	}
	// The matching check value algorithm and an empty replication list are accepted.
	for _, input := range []map[string]any{
		{"Exportable": true, "KeyCheckValueAlgorithm": "CMAC", "KeyAttributes": d0("AES_128", "Encrypt", "Wrap")},
		{"Exportable": true, "KeyCheckValueAlgorithm": "ANSI_X9_24", "ReplicationRegions": []any{}, "KeyAttributes": d0("TDES_3KEY", "Decrypt", "Unwrap")},
		{"Exportable": true, "KeyCheckValueAlgorithm": "HMAC", "KeyAttributes": pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA224", "NoRestrictions")},
	} {
		expect(t, l.cp("CreateKey", input), 200, "")
	}
}

func expectNamed(t *testing.T, name string, r reply, status int, code string) {
	t.Helper()
	if r.status != status || r.code() != code {
		t.Errorf("%s: want %d %s, got %d %s: %s", name, status, code, r.status, r.code(), r.raw)
	}
}

func TestPaymentCryptographyKeyLifecycleFollowsTheClock(t *testing.T) {
	l := newPCLab(t)
	arn := l.dataKey()
	created := l.now
	id := map[string]any{"KeyIdentifier": arn}

	// Stopping and starting use swap the two usage timestamps.
	l.now = l.now.Add(time.Hour)
	stopped := l.cp("StopKeyUsage", id)
	expect(t, stopped, 200, "")
	key := stopped.body["Key"].(map[string]any)
	if key["Enabled"] != false || key["UsageStartTimestamp"] != nil || !pcEpoch(t, key["UsageStopTimestamp"]).Equal(l.now) || !pcEpoch(t, key["CreateTimestamp"]).Equal(created) {
		t.Fatal(key)
	}
	stopAt := l.now
	l.now = l.now.Add(time.Hour)
	// Stopping a disabled key changes nothing.
	again := l.cp("StopKeyUsage", id)
	expect(t, again, 200, "")
	if !pcEpoch(t, again.body["Key"].(map[string]any)["UsageStopTimestamp"]).Equal(stopAt) {
		t.Fatal(again.raw)
	}
	started := l.cp("StartKeyUsage", id)
	expect(t, started, 200, "")
	key = started.body["Key"].(map[string]any)
	if key["Enabled"] != true || key["UsageStopTimestamp"] != nil || !pcEpoch(t, key["UsageStartTimestamp"]).Equal(l.now) {
		t.Fatal(key)
	}
	startAt := l.now
	l.now = l.now.Add(time.Hour)
	if again := l.cp("StartKeyUsage", id); !pcEpoch(t, again.body["Key"].(map[string]any)["UsageStartTimestamp"]).Equal(startAt) {
		t.Fatal(again.raw)
	}

	// RestoreKey needs a scheduled deletion.
	before := l.dump()
	expect(t, l.cp("RestoreKey", id), 400, "ConflictException")
	if l.dump() != before {
		t.Fatal("a refused RestoreKey wrote")
	}

	// DeleteKey disables the key and schedules deletion seven days ahead.
	deleted := l.cp("DeleteKey", id)
	expect(t, deleted, 200, "")
	key = deleted.body["Key"].(map[string]any)
	deadline := l.now.Add(7 * 24 * time.Hour)
	if key["KeyState"] != "DELETE_PENDING" || key["Enabled"] != false || !pcEpoch(t, key["DeletePendingTimestamp"]).Equal(deadline) || !pcEpoch(t, key["UsageStopTimestamp"]).Equal(l.now) || key["DeleteTimestamp"] != nil {
		t.Fatal(key)
	}
	before = l.dump()
	for _, op := range []string{"DeleteKey", "StartKeyUsage", "StopKeyUsage"} {
		expectNamed(t, op+" while pending", l.cp(op, id), 400, "ConflictException")
	}
	if l.dump() != before {
		t.Fatal("a refused lifecycle call wrote")
	}

	// One millisecond before the deadline the key is still pending and can be restored.
	l.now = deadline.Add(-time.Millisecond)
	if got := l.getKey(arn); got["KeyState"] != "DELETE_PENDING" {
		t.Fatal(got)
	}
	restored := l.cp("RestoreKey", id)
	expect(t, restored, 200, "")
	key = restored.body["Key"].(map[string]any)
	if key["KeyState"] != "CREATE_COMPLETE" || key["DeletePendingTimestamp"] != nil || key["Enabled"] != false {
		t.Fatal(key)
	}
	// The cancelled deadline never fires.
	l.now = deadline.Add(48 * time.Hour)
	if got := l.getKey(arn); got["KeyState"] != "CREATE_COMPLETE" {
		t.Fatal(got)
	}

	// A second deletion with the shortest period completes at its own deadline.
	expect(t, l.cp("StartKeyUsage", id), 200, "")
	second := l.cp("DeleteKey", map[string]any{"KeyIdentifier": arn, "DeleteKeyInDays": 3})
	expect(t, second, 200, "")
	deadline = l.now.Add(3 * 24 * time.Hour)
	if got := second.body["Key"].(map[string]any); !pcEpoch(t, got["DeletePendingTimestamp"]).Equal(deadline) {
		t.Fatal(got)
	}
	l.now = deadline
	key = l.getKey(arn)
	if key["KeyState"] != "DELETE_COMPLETE" || key["DeletePendingTimestamp"] != nil || !pcEpoch(t, key["DeleteTimestamp"]).Equal(deadline) || key["Enabled"] != false {
		t.Fatal(key)
	}
	before = l.dump()
	for _, op := range []string{"DeleteKey", "RestoreKey", "StartKeyUsage", "StopKeyUsage"} {
		r := l.cp(op, id)
		expectNamed(t, op+" on a deleted key", r, 400, "ResourceNotFoundException")
		if r.body["ResourceId"] != arn {
			t.Errorf("%s ResourceId %v", op, r.body["ResourceId"])
		}
	}
	expectNamed(t, "tags of a deleted key", l.cp("ListTagsForResource", map[string]any{"ResourceArn": arn}), 400, "ResourceNotFoundException")
	expectNamed(t, "tagging a deleted key", l.cp("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 400, "ResourceNotFoundException")
	if l.dump() != before {
		t.Fatal("a call on a deleted key wrote")
	}
	for _, c := range []struct {
		state string
		want  int
	}{{"", 1}, {"DELETE_COMPLETE", 1}, {"DELETE_PENDING", 0}, {"CREATE_COMPLETE", 0}, {"CREATE_IN_PROGRESS", 0}} {
		input := map[string]any{}
		if c.state != "" {
			input["KeyState"] = c.state
		}
		if got := l.cp("ListKeys", input).body["Keys"].([]any); len(got) != c.want {
			t.Errorf("ListKeys %q: %v", c.state, got)
		}
	}

	// The deleted key is reported for thirty days and then is gone.
	l.now = deadline.Add(pcDeletedRetention - time.Millisecond)
	if got := l.getKey(arn); got["KeyState"] != "DELETE_COMPLETE" {
		t.Fatal(got)
	}
	l.now = deadline.Add(pcDeletedRetention)
	expect(t, l.cp("GetKey", id), 400, "ResourceNotFoundException")
	if got := l.cp("ListKeys", map[string]any{}).body["Keys"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestPaymentCryptographyDeleteKeyPeriodBounds(t *testing.T) {
	l := newPCLab(t)
	arn := l.dataKey()
	for _, days := range []int{0, 2, 181} {
		expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": arn, "DeleteKeyInDays": days}), 400, "ValidationException")
	}
	if got := l.getKey(arn); got["KeyState"] != "CREATE_COMPLETE" {
		t.Fatal(got)
	}
	r := l.cp("DeleteKey", map[string]any{"KeyIdentifier": arn, "DeleteKeyInDays": 180})
	expect(t, r, 200, "")
	if got := pcEpoch(t, r.body["Key"].(map[string]any)["DeletePendingTimestamp"]); !got.Equal(l.now.Add(180 * 24 * time.Hour)) {
		t.Fatal(got)
	}
}

// The next CreateKey in a Region erases the material and tags of keys whose
// deletion has completed and removes the rows whose retention has ended. It
// touches no key that is still pending and no other Region.
func TestPaymentCryptographyCreateKeyErasesDeletedMaterial(t *testing.T) {
	l := newPCLab(t)
	doomed, pending, kept := l.dataKey(), l.dataKey(), l.dataKey()
	tokyo := l.keyIn("ap-northeast-1", "TR31_M6_ISO_9797_5_CMAC_KEY", "AES_128", "Generate", "Verify")
	expect(t, l.cp("TagResource", map[string]any{"ResourceArn": doomed, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 200, "")
	expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": doomed, "DeleteKeyInDays": 3}), 200, "")
	expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": pending, "DeleteKeyInDays": 30}), 200, "")
	expect(t, l.cpIn("ap-northeast-1", "DeleteKey", map[string]any{"KeyIdentifier": tokyo, "DeleteKeyInDays": 3}), 200, "")
	material := func(arn string) int {
		return l.count("SELECT ifnull(length(material), 0) FROM aws_paymentcrypto_keys WHERE arn=?", arn)
	}
	l.now = l.now.Add(3 * 24 * time.Hour)
	// Reads erase nothing.
	l.getKey(doomed)
	if material(doomed) != 16 || l.count("SELECT count(*) FROM aws_paymentcrypto_tags") != 1 {
		t.Fatal("a read erased material or tags")
	}
	l.dataKey()
	if material(doomed) != 0 || l.count("SELECT count(*) FROM aws_paymentcrypto_tags") != 0 {
		t.Fatal("CreateKey kept the material or the tags of a deleted key")
	}
	if material(pending) != 16 || material(kept) != 16 || material(tokyo) != 16 {
		t.Fatal("CreateKey erased the material of a live key or of another Region")
	}
	if got := l.getKey(doomed); got["KeyState"] != "DELETE_COMPLETE" {
		t.Fatal(got)
	}
	l.now = l.now.Add(pcDeletedRetention)
	l.dataKey()
	if l.count("SELECT count(*) FROM aws_paymentcrypto_keys WHERE arn=?", doomed) != 0 {
		t.Fatal("the row of a key past its retention remains")
	}
	// The key deleted in the other Region was not removed from here.
	if l.count("SELECT count(*) FROM aws_paymentcrypto_keys WHERE arn IN (?,?,?)", pending, kept, tokyo) != 3 {
		t.Fatal("CreateKey removed another key")
	}
}

func TestPaymentCryptographyAliases(t *testing.T) {
	l := newPCLab(t)
	first, second := l.dataKey(), l.dataKey()
	created := l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": first})
	expect(t, created, 200, "")
	if fmt.Sprint(created.body) != fmt.Sprintf("map[Alias:map[AliasName:alias/app KeyArn:%s]]", first) {
		t.Fatal(created.raw)
	}
	bare := l.cp("CreateAlias", map[string]any{"AliasName": "alias/bare"})
	expect(t, bare, 200, "")
	if fmt.Sprint(bare.body) != "map[Alias:map[AliasName:alias/bare]]" {
		t.Fatal(bare.raw)
	}
	before := l.dump()
	missing := "arn:aws:payment-cryptography:us-east-1:000000000000:key/abcdefghijklmnop"
	otherRegion := strings.Replace(first, "us-east-1", "ap-northeast-1", 1)
	otherAccount := strings.Replace(first, "000000000000", "111111111111", 1)
	for name, c := range map[string]struct {
		op    string
		input map[string]any
		code  string
	}{
		"duplicate name":              {"CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": second}, "ConflictException"},
		"duplicate name without key":  {"CreateAlias", map[string]any{"AliasName": "alias/bare"}, "ConflictException"},
		"unknown key":                 {"CreateAlias", map[string]any{"AliasName": "alias/new", "KeyArn": missing}, "ResourceNotFoundException"},
		"key of another Region":       {"CreateAlias", map[string]any{"AliasName": "alias/new", "KeyArn": otherRegion}, "ResourceNotFoundException"},
		"key of another account":      {"CreateAlias", map[string]any{"AliasName": "alias/new", "KeyArn": otherAccount}, "ResourceNotFoundException"},
		"name without prefix":         {"CreateAlias", map[string]any{"AliasName": "plain-name"}, "ValidationException"},
		"name with a space":           {"CreateAlias", map[string]any{"AliasName": "alias/has space"}, "ValidationException"},
		"alias ARN as KeyArn":         {"CreateAlias", map[string]any{"AliasName": "alias/new", "KeyArn": "arn:aws:payment-cryptography:us-east-1:000000000000:alias/app"}, "ValidationException"},
		"update of a missing alias":   {"UpdateAlias", map[string]any{"AliasName": "alias/none", "KeyArn": first}, "ResourceNotFoundException"},
		"update to an unknown key":    {"UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": missing}, "ResourceNotFoundException"},
		"get of a missing alias":      {"GetAlias", map[string]any{"AliasName": "alias/none"}, "ResourceNotFoundException"},
		"delete of a missing alias":   {"DeleteAlias", map[string]any{"AliasName": "alias/none"}, "ResourceNotFoundException"},
		"list for an unknown key":     {"ListAliases", map[string]any{"KeyArn": missing}, "ResourceNotFoundException"},
		"list for another Region key": {"ListAliases", map[string]any{"KeyArn": otherRegion}, "ResourceNotFoundException"},
	} {
		expectNamed(t, name, l.cp(c.op, c.input), 400, c.code)
	}
	if l.dump() != before {
		t.Fatal("a refused alias call wrote")
	}
	if r := l.cp("GetAlias", map[string]any{"AliasName": "alias/none"}); r.body["ResourceId"] != "alias/none" {
		t.Fatal(r.raw)
	}

	// The alias identifies its key by name and by ARN.
	for _, identifier := range []string{"alias/app", "arn:aws:payment-cryptography:us-east-1:000000000000:alias/app"} {
		if got := l.getKey(identifier); got["KeyArn"] != first {
			t.Fatal(identifier, got)
		}
	}
	expect(t, l.cp("GetKey", map[string]any{"KeyIdentifier": "alias/bare"}), 400, "ResourceNotFoundException")
	expect(t, l.cp("GetKey", map[string]any{"KeyIdentifier": "arn:aws:payment-cryptography:ap-northeast-1:000000000000:alias/app"}), 400, "ResourceNotFoundException")

	// UpdateAlias moves the alias, and without KeyArn removes the association.
	moved := l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": second})
	expect(t, moved, 200, "")
	if got := l.getKey("alias/app"); got["KeyArn"] != second || moved.body["Alias"].(map[string]any)["KeyArn"] != second {
		t.Fatal(got, moved.raw)
	}
	if got := l.cp("ListAliases", map[string]any{"KeyArn": first}).body["Aliases"].([]any); len(got) != 0 {
		t.Fatal(got)
	}
	if got := l.cp("ListAliases", map[string]any{"KeyArn": second}); fmt.Sprint(got.body) != fmt.Sprintf("map[Aliases:[map[AliasName:alias/app KeyArn:%s]]]", second) {
		t.Fatal(got.raw)
	}
	cleared := l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app"})
	expect(t, cleared, 200, "")
	if fmt.Sprint(cleared.body) != "map[Alias:map[AliasName:alias/app]]" || fmt.Sprint(l.cp("GetAlias", map[string]any{"AliasName": "alias/app"}).body) != "map[Alias:map[AliasName:alias/app]]" {
		t.Fatal(cleared.raw)
	}

	// An alias of a key pending deletion keeps its key; once the key is
	// deleted the alias is unassigned and no longer resolves.
	expect(t, l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": first}), 200, "")
	expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": "alias/app", "DeleteKeyInDays": 3}), 200, "")
	if got := l.cp("GetAlias", map[string]any{"AliasName": "alias/app"}).body["Alias"].(map[string]any); got["KeyArn"] != first {
		t.Fatal(got)
	}
	if got := l.getKey("alias/app"); got["KeyState"] != "DELETE_PENDING" {
		t.Fatal(got)
	}
	// A new alias may still name the pending key.
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/late", "KeyArn": first}), 200, "")
	l.now = l.now.Add(3 * 24 * time.Hour)
	for _, name := range []string{"alias/app", "alias/late"} {
		if got := l.cp("GetAlias", map[string]any{"AliasName": name}); fmt.Sprint(got.body) != "map[Alias:map[AliasName:"+name+"]]" {
			t.Fatal(got.raw)
		}
	}
	listed := l.cp("ListAliases", map[string]any{})
	if fmt.Sprint(listed.body) != "map[Aliases:[map[AliasName:alias/app] map[AliasName:alias/bare] map[AliasName:alias/late]]]" {
		t.Fatal(listed.raw)
	}
	// The deleted key is still reported by GetKey, but neither an alias nor a
	// new association reaches it.
	if got := l.getKey(first); got["KeyState"] != "DELETE_COMPLETE" {
		t.Fatal(got)
	}
	expect(t, l.cp("GetKey", map[string]any{"KeyIdentifier": "alias/app"}), 400, "ResourceNotFoundException")
	expect(t, l.cp("UpdateAlias", map[string]any{"AliasName": "alias/bare", "KeyArn": first}), 400, "ResourceNotFoundException")
	expect(t, l.cp("ListAliases", map[string]any{"KeyArn": first}), 400, "ResourceNotFoundException")

	deleted := l.cp("DeleteAlias", map[string]any{"AliasName": "alias/app"})
	expect(t, deleted, 200, "")
	if strings.TrimSpace(deleted.raw) != "{}" {
		t.Fatal(deleted.raw)
	}
	expect(t, l.cp("GetAlias", map[string]any{"AliasName": "alias/app"}), 400, "ResourceNotFoundException")
	// The name is free again.
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": second}), 200, "")
}

func TestPaymentCryptographyTags(t *testing.T) {
	l := newPCLab(t)
	arn, other := l.dataKey(), l.dataKey()
	tag := func(pairs ...string) []any {
		out := []any{}
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, map[string]any{"Key": pairs[i], "Value": pairs[i+1]})
		}
		return out
	}
	tagged := l.cp("TagResource", map[string]any{"ResourceArn": arn, "Tags": tag("b", "2", "a", "1", "c", "3")})
	expect(t, tagged, 200, "")
	if strings.TrimSpace(tagged.raw) != "{}" {
		t.Fatal(tagged.raw)
	}
	// An existing tag key takes the new value.
	expect(t, l.cp("TagResource", map[string]any{"ResourceArn": arn, "Tags": tag("a", "one")}), 200, "")
	list := func(input map[string]any) reply {
		input["ResourceArn"] = arn
		r := l.cp("ListTagsForResource", input)
		expect(t, r, 200, "")
		return r
	}
	if got := fmt.Sprint(list(map[string]any{}).body); got != "map[Tags:[map[Key:a Value:one] map[Key:b Value:2] map[Key:c Value:3]]]" {
		t.Fatal(got)
	}
	// Two pages of two and one, with a token bound to the key.
	page := list(map[string]any{"MaxResults": 2})
	token := str(page.body["NextToken"])
	if fmt.Sprint(page.body["Tags"]) != "[map[Key:a Value:one] map[Key:b Value:2]]" || token == "" {
		t.Fatal(page.raw)
	}
	last := list(map[string]any{"MaxResults": 2, "NextToken": token})
	if fmt.Sprint(last.body) != "map[Tags:[map[Key:c Value:3]]]" {
		t.Fatal(last.raw)
	}
	expect(t, l.cp("ListTagsForResource", map[string]any{"ResourceArn": other, "NextToken": token}), 400, "ValidationException")
	expect(t, l.cp("ListTagsForResource", map[string]any{"ResourceArn": arn, "NextToken": "not-a-token"}), 400, "ValidationException")
	if got := l.cp("ListTagsForResource", map[string]any{"ResourceArn": other}); fmt.Sprint(got.body) != "map[Tags:[]]" {
		t.Fatal(got.raw)
	}

	// Removing a tag that is not there is not an error.
	expect(t, l.cp("UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"b", "absent"}}), 200, "")
	if got := fmt.Sprint(list(map[string]any{}).body); got != "map[Tags:[map[Key:a Value:one] map[Key:c Value:3]]]" {
		t.Fatal(got)
	}

	before := l.dump()
	fill := []string{}
	for i := range 49 {
		fill = append(fill, fmt.Sprintf("n%02d", i), "v")
	}
	for name, c := range map[string]struct {
		op    string
		input map[string]any
		code  string
	}{
		"fifty-one tags in total": {"TagResource", map[string]any{"ResourceArn": arn, "Tags": tag(fill...)}, "ServiceQuotaExceededException"},
		"repeated tag key":        {"TagResource", map[string]any{"ResourceArn": arn, "Tags": tag("x", "1", "x", "2")}, "ValidationException"},
		"empty tag key":           {"TagResource", map[string]any{"ResourceArn": arn, "Tags": tag("", "1")}, "ValidationException"},
		"long tag key":            {"TagResource", map[string]any{"ResourceArn": arn, "Tags": tag(strings.Repeat("k", 129), "1")}, "ValidationException"},
		"long tag value":          {"TagResource", map[string]any{"ResourceArn": arn, "Tags": tag("k", strings.Repeat("v", 257))}, "ValidationException"},
		"alias as resource":       {"TagResource", map[string]any{"ResourceArn": "arn:aws:payment-cryptography:us-east-1:000000000000:alias/app", "Tags": tag("k", "v")}, "ValidationException"},
		"unknown key":             {"TagResource", map[string]any{"ResourceArn": "arn:aws:payment-cryptography:us-east-1:000000000000:key/abcdefghijklmnop", "Tags": tag("k", "v")}, "ResourceNotFoundException"},
		"untag of an unknown key": {"UntagResource", map[string]any{"ResourceArn": "arn:aws:payment-cryptography:us-east-1:000000000000:key/abcdefghijklmnop", "TagKeys": []any{"a"}}, "ResourceNotFoundException"},
		"tags of an unknown key":  {"ListTagsForResource", map[string]any{"ResourceArn": "arn:aws:payment-cryptography:us-east-1:000000000000:key/abcdefghijklmnop"}, "ResourceNotFoundException"},
		"page size zero":          {"ListTagsForResource", map[string]any{"ResourceArn": arn, "MaxResults": 0}, "ValidationException"},
		"page size over hundred":  {"ListTagsForResource", map[string]any{"ResourceArn": arn, "MaxResults": 101}, "ValidationException"},
	} {
		expectNamed(t, name, l.cp(c.op, c.input), 400, c.code)
	}
	if l.dump() != before {
		t.Fatal("a refused tag call wrote")
	}
	// Forty-eight more reach the limit of fifty exactly.
	expect(t, l.cp("TagResource", map[string]any{"ResourceArn": arn, "Tags": tag(fill[:96]...)}), 200, "")
	if n := l.count("SELECT count(*) FROM aws_paymentcrypto_tags WHERE arn=?", arn); n != 50 {
		t.Fatal(n)
	}
	// The default page holds fifty tags and no token.
	if all := list(map[string]any{}); len(all.body["Tags"].([]any)) != 50 || all.body["NextToken"] != nil {
		t.Fatal(all.raw)
	}

	// The tags of a key that is pending deletion cannot be changed, but can be read.
	expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": arn}), 200, "")
	before = l.dump()
	expect(t, l.cp("TagResource", map[string]any{"ResourceArn": arn, "Tags": tag("a", "again")}), 400, "ConflictException")
	expect(t, l.cp("UntagResource", map[string]any{"ResourceArn": arn, "TagKeys": []any{"a"}}), 400, "ConflictException")
	if l.dump() != before || len(list(map[string]any{}).body["Tags"].([]any)) != 50 {
		t.Fatal("a tag call on a pending key wrote")
	}
}

func TestPaymentCryptographyListPagination(t *testing.T) {
	l := newPCLab(t)
	var keys []string
	for range 5 {
		keys = append(keys, l.dataKey())
	}
	expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": keys[1]}), 200, "")
	walk := func(op, member string, input map[string]any, identity string) []string {
		var seen []string
		for {
			r := l.cp(op, input)
			expect(t, r, 200, "")
			for _, item := range r.body[member].([]any) {
				seen = append(seen, str(item.(map[string]any)[identity]))
			}
			token, more := r.body["NextToken"].(string)
			if !more {
				return seen
			}
			if len(r.body[member].([]any)) != int(input["MaxResults"].(int)) {
				t.Fatalf("%s returned a short page with a token: %s", op, r.raw)
			}
			input["NextToken"] = token
		}
	}
	if got := walk("ListKeys", "Keys", map[string]any{"MaxResults": 2}, "KeyArn"); !slices.Equal(got, keys) {
		t.Fatal(got)
	}
	// The filter applies before paging: four live keys in pages of three and one.
	live := []string{keys[0], keys[2], keys[3], keys[4]}
	if got := walk("ListKeys", "Keys", map[string]any{"MaxResults": 3, "KeyState": "CREATE_COMPLETE"}, "KeyArn"); !slices.Equal(got, live) {
		t.Fatal(got)
	}
	// An exact last page carries no token.
	if r := l.cp("ListKeys", map[string]any{"MaxResults": 5}); len(r.body["Keys"].([]any)) != 5 || r.body["NextToken"] != nil {
		t.Fatal(r.raw)
	}
	token := str(l.cp("ListKeys", map[string]any{"MaxResults": 2}).body["NextToken"])
	for name, input := range map[string]map[string]any{
		"token of another filter": {"NextToken": token, "KeyState": "CREATE_COMPLETE"},
		"garbage token":           {"NextToken": "0123456789abcdef0123456789abcdef"},
		"page size zero":          {"MaxResults": 0},
		"page size over hundred":  {"MaxResults": 101},
		"unknown state":           {"KeyState": "DELETED"},
	} {
		expectNamed(t, name, l.cp("ListKeys", input), 400, "ValidationException")
	}
	// A token of ListKeys is not a token of ListAliases, nor of another Region.
	expect(t, l.cp("ListAliases", map[string]any{"NextToken": token}), 400, "ValidationException")
	expect(t, l.cpIn("ap-northeast-1", "ListKeys", map[string]any{"NextToken": token}), 400, "ValidationException")

	var names []string
	for i := range 5 {
		name := fmt.Sprintf("alias/n%d", i)
		input := map[string]any{"AliasName": name}
		if i%2 == 0 {
			input["KeyArn"] = keys[0]
		}
		expect(t, l.cp("CreateAlias", input), 200, "")
		names = append(names, name)
	}
	if got := walk("ListAliases", "Aliases", map[string]any{"MaxResults": 2}, "AliasName"); !slices.Equal(got, names) {
		t.Fatal(got)
	}
	if got := walk("ListAliases", "Aliases", map[string]any{"MaxResults": 2, "KeyArn": keys[0]}, "AliasName"); !slices.Equal(got, []string{"alias/n0", "alias/n2", "alias/n4"}) {
		t.Fatal(got)
	}
	aliasToken := str(l.cp("ListAliases", map[string]any{"MaxResults": 2}).body["NextToken"])
	expect(t, l.cp("ListAliases", map[string]any{"NextToken": aliasToken, "KeyArn": keys[0]}), 400, "ValidationException")

	// Without MaxResults a page holds fifty items.
	for range 50 {
		l.dataKey()
	}
	first := l.cp("ListKeys", map[string]any{})
	if len(first.body["Keys"].([]any)) != 50 || first.body["NextToken"] == nil {
		t.Fatal(len(first.body["Keys"].([]any)))
	}
	rest := l.cp("ListKeys", map[string]any{"NextToken": first.body["NextToken"]})
	if len(rest.body["Keys"].([]any)) != 5 || rest.body["NextToken"] != nil {
		t.Fatal(rest.raw)
	}
}

func TestPaymentCryptographyQuotas(t *testing.T) {
	l := newPCLab(t)
	now := l.now.UnixMilli()
	// 1,998 live keys, one key pending deletion and one deleted key in
	// us-east-1, and one key in another Region.
	inject(t, l.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<2000)
		INSERT INTO aws_paymentcrypto_keys(region, arn, usage, class, algorithm, modes, kcv, kcv_algorithm, exportable, enabled, created_ms, delete_ms, material)
		SELECT 'us-east-1', 'arn:aws:payment-cryptography:us-east-1:000000000000:key/quota'||printf('%%011d', i), 'TR31_M7_HMAC_KEY', 'SYMMETRIC_KEY', 'HMAC_SHA256', '{"Generate":true}', '000000', 'HMAC', 1, 1, %d,
			CASE i WHEN 1999 THEN %d WHEN 2000 THEN %d END, zeroblob(32) FROM n`, now, now+1, now))
	l.keyIn("ap-northeast-1", "TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")
	// The deleted key does not count: one more key fits, the next does not.
	l.key("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")
	before := l.dump()
	expect(t, l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")}), 400, "ServiceQuotaExceededException")
	if l.dump() != before {
		t.Fatal("a CreateKey over the quota wrote")
	}
	// The other Region has its own count.
	l.keyIn("ap-northeast-1", "TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")
	// When the pending deletion completes, its place is free.
	l.now = l.now.Add(time.Millisecond)
	l.key("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")
	expect(t, l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")}), 400, "ServiceQuotaExceededException")

	inject(t, l.db, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<1999)
		INSERT INTO aws_paymentcrypto_aliases(region, name) SELECT 'us-east-1', 'alias/quota'||i FROM n`)
	expect(t, l.cpIn("ap-northeast-1", "CreateAlias", map[string]any{"AliasName": "alias/other"}), 200, "")
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/last"}), 200, "")
	before = l.dump()
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/over"}), 400, "ServiceQuotaExceededException")
	if l.dump() != before {
		t.Fatal("a CreateAlias over the quota wrote")
	}
	expect(t, l.cp("DeleteAlias", map[string]any{"AliasName": "alias/last"}), 200, "")
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/over"}), 200, "")
}

func TestPaymentCryptographyRegionsAreIsolated(t *testing.T) {
	l := newPCLab(t)
	virginia := l.dataKey()
	tokyo := l.keyIn("ap-northeast-1", "TR31_D0_SYMMETRIC_DATA_ENCRYPTION_KEY", "AES_128", "Encrypt", "Decrypt", "Wrap", "Unwrap")
	if !strings.Contains(tokyo, ":ap-northeast-1:") {
		t.Fatal(tokyo)
	}
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": virginia}), 200, "")
	expect(t, l.cpIn("ap-northeast-1", "CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": tokyo}), 200, "")
	for region, own := range map[string]string{"us-east-1": virginia, "ap-northeast-1": tokyo} {
		foreign := virginia
		if own == virginia {
			foreign = tokyo
		}
		keys := l.cpIn(region, "ListKeys", map[string]any{}).body["Keys"].([]any)
		if len(keys) != 1 || keys[0].(map[string]any)["KeyArn"] != own {
			t.Fatal(region, keys)
		}
		if got := l.cpIn(region, "GetKey", map[string]any{"KeyIdentifier": "alias/app"}).body["Key"].(map[string]any); got["KeyArn"] != own {
			t.Fatal(region, got)
		}
		for name, r := range map[string]reply{
			"GetKey":      l.cpIn(region, "GetKey", map[string]any{"KeyIdentifier": foreign}),
			"DeleteKey":   l.cpIn(region, "DeleteKey", map[string]any{"KeyIdentifier": foreign}),
			"TagResource": l.cpIn(region, "TagResource", map[string]any{"ResourceArn": foreign, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}),
			"UpdateAlias": l.cpIn(region, "UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": foreign}),
		} {
			expectNamed(t, region+" "+name, r, 400, "ResourceNotFoundException")
		}
		r := l.dpIn(region, pcKeyPath(foreign, "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": map[string]any{"Symmetric": map[string]any{"Mode": "ECB"}}})
		expectNamed(t, region+" EncryptData", r, 404, "ResourceNotFoundException")
		if r.body["ResourceId"] != foreign {
			t.Fatal(r.raw)
		}
	}
	// Deleting the alias in one Region leaves the other.
	expect(t, l.cp("DeleteAlias", map[string]any{"AliasName": "alias/app"}), 200, "")
	expect(t, l.cpIn("ap-northeast-1", "GetAlias", map[string]any{"AliasName": "alias/app"}), 200, "")
	expect(t, l.cpIn("eu-west-9", "ListKeys", map[string]any{}), 400, "ValidationException")
}

func TestPaymentCryptographyStateSurvivesRestart(t *testing.T) {
	l := newPCLab(t)
	arn := l.dataKey()
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": arn}), 200, "")
	expect(t, l.cp("TagResource", map[string]any{"ResourceArn": arn, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 200, "")
	pending := l.dataKey()
	expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": pending, "DeleteKeyInDays": 3}), 200, "")
	plain := "00112233445566778899AABBCCDDEEFF"
	attributes := map[string]any{"Symmetric": map[string]any{"Mode": "CBC", "InitializationVector": strings.Repeat("0F", 16)}}
	encrypted := l.dp(pcKeyPath(arn, "encrypt"), map[string]any{"PlainText": plain, "EncryptionAttributes": attributes})
	expect(t, encrypted, 200, "")
	before, keyBefore := l.dump(), l.getKey(arn)

	restarted, err := New(l.db, l.engine.cfg, []*Service{paymentCryptography, paymentCryptographyData})
	if err != nil {
		t.Fatal(err)
	}
	l.engine = restarted
	if l.dump() != before {
		t.Fatal("restart changed stored rows")
	}
	if got := l.getKey("alias/app"); fmt.Sprint(got) != fmt.Sprint(keyBefore) {
		t.Fatalf("after restart %v, before %v", got, keyBefore)
	}
	decrypted := l.dp(pcKeyPath("alias/app", "decrypt"), map[string]any{"CipherText": encrypted.body["CipherText"], "DecryptionAttributes": attributes})
	expect(t, decrypted, 200, "")
	if decrypted.body["PlainText"] != plain {
		t.Fatal(decrypted.raw)
	}
	if got := l.cp("ListTagsForResource", map[string]any{"ResourceArn": arn}); fmt.Sprint(got.body) != "map[Tags:[map[Key:a Value:b]]]" {
		t.Fatal(got.raw)
	}
	// The scheduled deletion still completes at its deadline after the restart.
	l.now = l.now.Add(3 * 24 * time.Hour)
	if got := l.getKey(pending); got["KeyState"] != "DELETE_COMPLETE" {
		t.Fatal(got)
	}
}

// Aliases stored by the previous release were shared catalog rows that named
// no key. They load as unassigned aliases; a row that release could not have
// written stays in place and does not stop start-up.
func TestPaymentCryptographyLoadsAliasesOfThePreviousRelease(t *testing.T) {
	l := newPCLab(t)
	legacy := func(region, name, document string, seq int) string {
		return fmt.Sprintf(`INSERT INTO aws_catalog_resources(service, region, kind, parent, id, name, arn, document, tags, seq, generation)
			VALUES('payment-cryptography','%s','alias','','%s','%s','arn:aws:payment-cryptography:%s:000000000000:%s','%s','{}',%d,1)`, region, name, name, region, name, document, seq)
	}
	inject(t, l.db,
		legacy("us-east-1", "alias/legacy_one", `{"AliasName":"alias/legacy_one"}`, 1),
		legacy("ap-northeast-1", "alias/legacy_one", `{"AliasName":"alias/legacy_one"}`, 2),
		legacy("us-east-1", "alias/legacy-two/x", `{"AliasName":"alias/legacy-two/x"}`, 3),
		legacy("us-east-1", "alias/corrupt", `{not json`, 4),
		legacy("us-east-1", "alias/mismatch", `{"AliasName":"alias/other"}`, 5),
		legacy("us-east-1", "not an alias", `{"AliasName":"not an alias"}`, 6),
		"UPDATE aws_catalog_sequence SET next=7")
	restart := func() {
		t.Helper()
		restarted, err := New(l.db, l.engine.cfg, []*Service{paymentCryptography, paymentCryptographyData})
		if err != nil {
			t.Fatal("start-up failed on stored rows:", err)
		}
		l.engine = restarted
	}
	restart()
	if got := l.cp("ListAliases", map[string]any{}); fmt.Sprint(got.body) != "map[Aliases:[map[AliasName:alias/legacy_one] map[AliasName:alias/legacy-two/x]]]" {
		t.Fatal(got.raw)
	}
	if got := l.cpIn("ap-northeast-1", "ListAliases", map[string]any{}); fmt.Sprint(got.body) != "map[Aliases:[map[AliasName:alias/legacy_one]]]" {
		t.Fatal(got.raw)
	}
	// The three rows that are not aliases of the previous release are untouched.
	if n := l.count("SELECT count(*) FROM aws_catalog_resources WHERE service='payment-cryptography' AND name IN ('alias/corrupt','alias/mismatch','not an alias')"); n != 3 || l.count("SELECT count(*) FROM aws_catalog_resources") != 3 {
		t.Fatal(n)
	}
	expect(t, l.cp("GetAlias", map[string]any{"AliasName": "alias/corrupt"}), 400, "ResourceNotFoundException")
	// A migrated alias behaves like any other: it takes a key and resolves.
	arn := l.dataKey()
	expect(t, l.cp("UpdateAlias", map[string]any{"AliasName": "alias/legacy_one", "KeyArn": arn}), 200, "")
	if got := l.getKey("alias/legacy_one"); got["KeyArn"] != arn {
		t.Fatal(got)
	}
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/legacy_one"}), 400, "ConflictException")
	// A second start moves nothing twice and keeps the association.
	before := l.dump()
	restart()
	if l.dump() != before {
		t.Fatal("a second start changed the aliases")
	}
}

func TestPaymentCryptographyUnboundOperationsAnswer501(t *testing.T) {
	l := newPCLab(t)
	for _, op := range []string{"ImportKey", "ExportKey", "GetParametersForImport", "GetParametersForExport", "GetPublicKeyCertificate", "GetCertificateSigningRequest",
		"AddKeyReplicationRegions", "RemoveKeyReplicationRegions", "EnableDefaultKeyReplicationRegions", "DisableDefaultKeyReplicationRegions", "GetDefaultKeyReplicationRegions"} {
		expectNamed(t, op, l.cp(op, map[string]any{}), 501, "UnknownOperationException")
	}
	// An operation the pinned model does not have is not an operation.
	expect(t, l.cp("PutResourcePolicy", map[string]any{}), 400, "UnknownOperationException")
	bound := map[string]bool{}
	for _, op := range paymentCryptography.Ops {
		bound[op.Name] = true
	}
	if routes := l.binding(pcModel).model.Routes; len(routes) != 26 || len(bound) != 15 {
		t.Fatal(len(routes), len(bound))
	}
	for path, op := range map[string]string{
		"/keys/alias%2Fapp/reencrypt": "ReEncryptData", "/keymaterial/translate": "TranslateKeyMaterial", "/pindata/generate": "GeneratePinData",
		"/pindata/translate": "TranslatePinData", "/pindata/verify": "VerifyPinData", "/macemvpinchange/generate": "GenerateMacEmvPinChange", "/cryptogram/verify": "VerifyAuthRequestCryptogram",
	} {
		r := l.dp(path, map[string]any{})
		expectNamed(t, op, r, 501, "UnknownOperationException")
		if !strings.Contains(r.raw, op) {
			t.Errorf("%s: %s", op, r.raw)
		}
	}
	if routes := l.binding(pcDataModel).model.Routes; len(routes) != 13 || len(paymentCryptographyData.Ops) != 6 {
		t.Fatal(len(routes))
	}
	expect(t, l.dp("/keys/alias%2Fapp/sign", map[string]any{}), 404, "UnknownOperationException")
	if l.dump() != "" {
		t.Fatal("an unbound operation wrote")
	}
}

// pcCalls returns the authorization checks made since the last call.
func (l *pcLab) pcCalls() []string {
	l.policy.mu.Lock()
	defer l.policy.mu.Unlock()
	calls := l.policy.calls
	l.policy.calls = nil
	return calls
}

// Each operation checks exactly the action of the service authorization
// reference on the resources it names, before it reads or writes anything.
func TestPaymentCryptographyAuthorizationPerOperation(t *testing.T) {
	l := newPCLab(t)
	key := l.dataKey()
	mac := l.key("TR31_M6_ISO_9797_5_CMAC_KEY", "AES_128", "Generate", "Verify")
	cvk := l.key("TR31_C0_CARD_VERIFICATION_KEY", "TDES_2KEY", "Generate", "Verify")
	doomed := l.dataKey()
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}), 200, "")
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/bare"}), 200, "")
	const prefix = "arn:aws:payment-cryptography:us-east-1:000000000000:"
	aliasARN, anyKey := prefix+"alias/app", prefix+"key/*"
	tags := []any{map[string]any{"Key": "a", "Value": "b"}}
	symmetric := map[string]any{"Symmetric": map[string]any{"Mode": "ECB"}}
	block := strings.Repeat("00", 16)
	algorithm := map[string]any{"Algorithm": "CMAC"}
	cvv2 := map[string]any{"CardVerificationValue2": map[string]any{"CardExpiryDate": "0127"}}
	for _, c := range []struct {
		name      string
		call      func() reply
		action    string
		resources []string
	}{
		{"CreateKey", func() reply {
			return l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")})
		}, "CreateKey", []string{"*"}},
		{"GetKey by ARN", func() reply { return l.cp("GetKey", map[string]any{"KeyIdentifier": key}) }, "GetKey", []string{key}},
		{"GetKey by alias", func() reply { return l.cp("GetKey", map[string]any{"KeyIdentifier": "alias/app"}) }, "GetKey", []string{key}},
		{"GetKey by an alias without key", func() reply { return l.cp("GetKey", map[string]any{"KeyIdentifier": "alias/bare"}) }, "GetKey", []string{anyKey}},
		{"GetKey by a missing alias", func() reply { return l.cp("GetKey", map[string]any{"KeyIdentifier": "alias/none"}) }, "GetKey", []string{anyKey}},
		{"ListKeys", func() reply { return l.cp("ListKeys", map[string]any{}) }, "ListKeys", []string{"*"}},
		{"StopKeyUsage", func() reply { return l.cp("StopKeyUsage", map[string]any{"KeyIdentifier": mac}) }, "StopKeyUsage", []string{mac}},
		{"StartKeyUsage", func() reply { return l.cp("StartKeyUsage", map[string]any{"KeyIdentifier": mac}) }, "StartKeyUsage", []string{mac}},
		{"DeleteKey", func() reply { return l.cp("DeleteKey", map[string]any{"KeyIdentifier": doomed}) }, "DeleteKey", []string{doomed}},
		{"RestoreKey", func() reply { return l.cp("RestoreKey", map[string]any{"KeyIdentifier": doomed}) }, "RestoreKey", []string{doomed}},
		{"TagResource", func() reply { return l.cp("TagResource", map[string]any{"ResourceArn": key, "Tags": tags}) }, "TagResource", []string{key}},
		{"UntagResource", func() reply { return l.cp("UntagResource", map[string]any{"ResourceArn": key, "TagKeys": []any{"a"}}) }, "UntagResource", []string{key}},
		{"ListTagsForResource", func() reply { return l.cp("ListTagsForResource", map[string]any{"ResourceArn": key}) }, "ListTagsForResource", []string{key}},
		{"CreateAlias with key", func() reply { return l.cp("CreateAlias", map[string]any{"AliasName": "alias/new", "KeyArn": mac}) }, "CreateAlias", []string{prefix + "alias/new", mac}},
		{"CreateAlias without key", func() reply { return l.cp("CreateAlias", map[string]any{"AliasName": "alias/new2"}) }, "CreateAlias", []string{prefix + "alias/new2"}},
		{"GetAlias", func() reply { return l.cp("GetAlias", map[string]any{"AliasName": "alias/app"}) }, "GetAlias", []string{aliasARN}},
		{"ListAliases", func() reply { return l.cp("ListAliases", map[string]any{"KeyArn": key}) }, "ListAliases", []string{"*"}},
		{"UpdateAlias with key", func() reply { return l.cp("UpdateAlias", map[string]any{"AliasName": "alias/new", "KeyArn": key}) }, "UpdateAlias", []string{prefix + "alias/new", key}},
		{"UpdateAlias without key", func() reply { return l.cp("UpdateAlias", map[string]any{"AliasName": "alias/new"}) }, "UpdateAlias", []string{prefix + "alias/new"}},
		{"DeleteAlias", func() reply { return l.cp("DeleteAlias", map[string]any{"AliasName": "alias/new"}) }, "DeleteAlias", []string{prefix + "alias/new"}},
		{"EncryptData by ARN", func() reply {
			return l.dp(pcKeyPath(key, "encrypt"), map[string]any{"PlainText": block, "EncryptionAttributes": symmetric})
		}, "EncryptData", []string{key}},
		{"EncryptData by alias", func() reply {
			return l.dp(pcKeyPath("alias/app", "encrypt"), map[string]any{"PlainText": block, "EncryptionAttributes": symmetric})
		}, "EncryptData", []string{aliasARN, key}},
		{"DecryptData by alias ARN", func() reply {
			return l.dp(pcKeyPath(aliasARN, "decrypt"), map[string]any{"CipherText": block, "DecryptionAttributes": symmetric})
		}, "DecryptData", []string{aliasARN, key}},
		{"GenerateMac", func() reply {
			return l.dp("/mac/generate", map[string]any{"KeyIdentifier": mac, "MessageData": "00", "GenerationAttributes": algorithm})
		}, "GenerateMac", []string{mac}},
		{"VerifyMac", func() reply {
			generated := l.dp("/mac/generate", map[string]any{"KeyIdentifier": mac, "MessageData": "00", "GenerationAttributes": algorithm})
			l.pcCalls()
			return l.dp("/mac/verify", map[string]any{"KeyIdentifier": mac, "MessageData": "00", "Mac": generated.body["Mac"], "VerificationAttributes": algorithm})
		}, "VerifyMac", []string{mac}},
		{"GenerateCardValidationData", func() reply {
			return l.dp("/cardvalidationdata/generate", map[string]any{"KeyIdentifier": cvk, "PrimaryAccountNumber": "4123456789012345", "GenerationAttributes": cvv2})
		}, "GenerateCardValidationData", []string{cvk}},
		{"VerifyCardValidationData", func() reply {
			generated := l.dp("/cardvalidationdata/generate", map[string]any{"KeyIdentifier": cvk, "PrimaryAccountNumber": "4123456789012345", "GenerationAttributes": cvv2})
			l.pcCalls()
			return l.dp("/cardvalidationdata/verify", map[string]any{"KeyIdentifier": cvk, "PrimaryAccountNumber": "4123456789012345", "VerificationAttributes": cvv2, "ValidationData": generated.body["ValidationData"]})
		}, "VerifyCardValidationData", []string{cvk}},
	} {
		l.pcCalls()
		r := c.call()
		var want []string
		for _, resource := range c.resources {
			want = append(want, "simulator-admin payment-cryptography:"+c.action+" "+resource)
		}
		if got := l.pcCalls(); !slices.Equal(got, want) {
			t.Errorf("%s (%d %s): checked %v, want %v", c.name, r.status, r.code(), got, want)
		}
		if r.status != 200 && !strings.Contains(c.name, "alias without key") && !strings.Contains(c.name, "missing alias") {
			t.Errorf("%s: %d %s", c.name, r.status, r.raw)
		}
		if r.header.Get("X-Simulator-IAM-Decision") != "allowed" {
			t.Errorf("%s: decision %q", c.name, r.header.Get("X-Simulator-IAM-Decision"))
		}
	}
}

// A denied caller gets AccessDeniedException whether or not the resource
// exists, and nothing is read back or written. The control plane answers
// with HTTP 400 and the data plane with HTTP 403, as their references list.
func TestPaymentCryptographyDeniedCallsDiscloseAndChangeNothing(t *testing.T) {
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		t.Run(decision, func(t *testing.T) {
			l := newPCLab(t)
			key := l.dataKey()
			mac := l.key("TR31_M6_ISO_9797_5_CMAC_KEY", "AES_128", "Generate", "Verify")
			cvk := l.key("TR31_C0_CARD_VERIFICATION_KEY", "TDES_2KEY", "Generate", "Verify")
			pending := l.dataKey()
			expect(t, l.cp("DeleteKey", map[string]any{"KeyIdentifier": pending}), 200, "")
			expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}), 200, "")
			expect(t, l.cp("TagResource", map[string]any{"ResourceArn": key, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 200, "")
			missing := "arn:aws:payment-cryptography:us-east-1:000000000000:key/abcdefghijklmnop"
			before := l.dump()
			l.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return decision, nil }
			tags := []any{map[string]any{"Key": "x", "Value": "y"}}
			symmetric := map[string]any{"Symmetric": map[string]any{"Mode": "ECB"}}
			cvv2 := map[string]any{"CardVerificationValue2": map[string]any{"CardExpiryDate": "0127"}}
			control := map[string]reply{
				"CreateKey":                  l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")}),
				"GetKey":                     l.cp("GetKey", map[string]any{"KeyIdentifier": key}),
				"GetKey missing":             l.cp("GetKey", map[string]any{"KeyIdentifier": missing}),
				"GetKey alias":               l.cp("GetKey", map[string]any{"KeyIdentifier": "alias/app"}),
				"GetKey missing alias":       l.cp("GetKey", map[string]any{"KeyIdentifier": "alias/none"}),
				"ListKeys":                   l.cp("ListKeys", map[string]any{}),
				"DeleteKey":                  l.cp("DeleteKey", map[string]any{"KeyIdentifier": key}),
				"DeleteKey missing":          l.cp("DeleteKey", map[string]any{"KeyIdentifier": missing}),
				"RestoreKey":                 l.cp("RestoreKey", map[string]any{"KeyIdentifier": pending}),
				"RestoreKey not pending":     l.cp("RestoreKey", map[string]any{"KeyIdentifier": key}),
				"StartKeyUsage":              l.cp("StartKeyUsage", map[string]any{"KeyIdentifier": key}),
				"StopKeyUsage":               l.cp("StopKeyUsage", map[string]any{"KeyIdentifier": key}),
				"TagResource":                l.cp("TagResource", map[string]any{"ResourceArn": key, "Tags": tags}),
				"TagResource missing":        l.cp("TagResource", map[string]any{"ResourceArn": missing, "Tags": tags}),
				"UntagResource":              l.cp("UntagResource", map[string]any{"ResourceArn": key, "TagKeys": []any{"a"}}),
				"ListTagsForResource":        l.cp("ListTagsForResource", map[string]any{"ResourceArn": key}),
				"CreateAlias":                l.cp("CreateAlias", map[string]any{"AliasName": "alias/new", "KeyArn": key}),
				"CreateAlias duplicate":      l.cp("CreateAlias", map[string]any{"AliasName": "alias/app"}),
				"GetAlias":                   l.cp("GetAlias", map[string]any{"AliasName": "alias/app"}),
				"GetAlias missing":           l.cp("GetAlias", map[string]any{"AliasName": "alias/none"}),
				"ListAliases":                l.cp("ListAliases", map[string]any{}),
				"ListAliases missing filter": l.cp("ListAliases", map[string]any{"KeyArn": missing}),
				"UpdateAlias":                l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": mac}),
				"UpdateAlias missing":        l.cp("UpdateAlias", map[string]any{"AliasName": "alias/none"}),
				"DeleteAlias":                l.cp("DeleteAlias", map[string]any{"AliasName": "alias/app"}),
				"DeleteAlias missing":        l.cp("DeleteAlias", map[string]any{"AliasName": "alias/none"}),
			}
			for name, r := range control {
				expectNamed(t, name, r, 400, "AccessDeniedException")
				if r.header.Get("X-Simulator-IAM-Decision") != decision || strings.Contains(r.raw, "KeyCheckValue") || strings.Contains(r.raw, "ResourceId") {
					t.Errorf("%s: %q %s", name, r.header.Get("X-Simulator-IAM-Decision"), r.raw)
				}
			}
			data := map[string]reply{
				"EncryptData":                l.dp(pcKeyPath(key, "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": symmetric}),
				"EncryptData missing":        l.dp(pcKeyPath(missing, "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": symmetric}),
				"EncryptData alias":          l.dp(pcKeyPath("alias/app", "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": symmetric}),
				"EncryptData missing alias":  l.dp(pcKeyPath("alias/none", "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": symmetric}),
				"EncryptData wrong usage":    l.dp(pcKeyPath(mac, "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": symmetric}),
				"EncryptData pending":        l.dp(pcKeyPath(pending, "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": symmetric}),
				"DecryptData":                l.dp(pcKeyPath(key, "decrypt"), map[string]any{"CipherText": strings.Repeat("00", 16), "DecryptionAttributes": symmetric}),
				"GenerateMac":                l.dp("/mac/generate", map[string]any{"KeyIdentifier": mac, "MessageData": "00", "GenerationAttributes": map[string]any{"Algorithm": "CMAC"}}),
				"VerifyMac":                  l.dp("/mac/verify", map[string]any{"KeyIdentifier": mac, "MessageData": "00", "Mac": "00000000", "VerificationAttributes": map[string]any{"Algorithm": "CMAC"}}),
				"GenerateCardValidationData": l.dp("/cardvalidationdata/generate", map[string]any{"KeyIdentifier": cvk, "PrimaryAccountNumber": "4123456789012345", "GenerationAttributes": cvv2}),
				"VerifyCardValidationData":   l.dp("/cardvalidationdata/verify", map[string]any{"KeyIdentifier": cvk, "PrimaryAccountNumber": "4123456789012345", "VerificationAttributes": cvv2, "ValidationData": "000"}),
			}
			for name, r := range data {
				expectNamed(t, name, r, 403, "AccessDeniedException")
				if r.header.Get("X-Simulator-IAM-Decision") != decision || strings.Contains(r.raw, "KeyCheckValue") || strings.Contains(r.raw, "ResourceId") {
					t.Errorf("%s: %q %s", name, r.header.Get("X-Simulator-IAM-Decision"), r.raw)
				}
			}
			if l.dump() != before {
				t.Fatal("a denied call wrote")
			}
		})
	}
}

// A deny on one resource of a two-resource operation refuses it, whichever
// of the two it is, and an allow on both lets it pass.
func TestPaymentCryptographyBothResourcesMustBeAllowed(t *testing.T) {
	l := newPCLab(t)
	key, other := l.dataKey(), l.dataKey()
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}), 200, "")
	const aliasARN = "arn:aws:payment-cryptography:us-east-1:000000000000:alias/app"
	encrypt := func(identifier string) reply {
		return l.dp(pcKeyPath(identifier, "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": map[string]any{"Symmetric": map[string]any{"Mode": "ECB"}}})
	}
	for name, c := range map[string]struct {
		deny string
		call func() reply
		want int
	}{
		"alias denied, used by alias":      {"payment-cryptography:EncryptData " + aliasARN, func() reply { return encrypt("alias/app") }, 403},
		"key denied, used by alias":        {"payment-cryptography:EncryptData " + key, func() reply { return encrypt("alias/app") }, 403},
		"alias denied, used by key ARN":    {"payment-cryptography:EncryptData " + aliasARN, func() reply { return encrypt(key) }, 200},
		"another key denied":               {"payment-cryptography:EncryptData " + other, func() reply { return encrypt("alias/app") }, 200},
		"another action denied":            {"payment-cryptography:DecryptData " + key, func() reply { return encrypt(key) }, 200},
		"update: alias denied":             {"payment-cryptography:UpdateAlias " + aliasARN, func() reply { return l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}) }, 400},
		"update: new key denied":           {"payment-cryptography:UpdateAlias " + key, func() reply { return l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}) }, 400},
		"update: unrelated key denied":     {"payment-cryptography:UpdateAlias " + other, func() reply { return l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}) }, 200},
		"create alias: key denied":         {"payment-cryptography:CreateAlias " + key, func() reply { return l.cp("CreateAlias", map[string]any{"AliasName": "alias/denied", "KeyArn": key}) }, 400},
		"get key: only that key is denied": {"payment-cryptography:GetKey " + key, func() reply { return l.cp("GetKey", map[string]any{"KeyIdentifier": other}) }, 200},
		"get key by alias: key denied":     {"payment-cryptography:GetKey " + key, func() reply { return l.cp("GetKey", map[string]any{"KeyIdentifier": "alias/app"}) }, 400},
	} {
		before := l.dump()
		l.policy.deny = map[string]bool{c.deny: true}
		r := c.call()
		l.policy.deny = map[string]bool{}
		if r.status != c.want || c.want != 200 && r.code() != "AccessDeniedException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
		if c.want != 200 && l.dump() != before {
			t.Errorf("%s: a denied call wrote", name)
		}
	}
	if l.count("SELECT count(*) FROM aws_paymentcrypto_aliases WHERE name='alias/denied'") != 0 {
		t.Fatal("a denied CreateAlias stored the alias")
	}
}

// An alias repointed, or deleted and created again, after the request was
// authorized makes the write fail as not found instead of acting on a key or
// an alias the caller was not authorized for.
func TestPaymentCryptographyWriteRechecksTheAuthorizedResource(t *testing.T) {
	l := newPCLab(t)
	first, second := l.dataKey(), l.dataKey()
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": first}), 200, "")
	during := func(action string, change func()) {
		l.engine.cfg.Authorize = func(_ context.Context, _, requested, _ string) (string, error) {
			if requested == "payment-cryptography:"+action && change != nil {
				run := change
				change = nil
				run()
			}
			return "allowed", nil
		}
	}
	repoint := func() {
		inject(t, l.db, "UPDATE aws_paymentcrypto_aliases SET key_arn='"+second+"' WHERE name='alias/app'")
	}
	for _, op := range []string{"DeleteKey", "StopKeyUsage"} {
		expect(t, l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": first}), 200, "")
		during(op, repoint)
		r := l.cp(op, map[string]any{"KeyIdentifier": "alias/app"})
		expectNamed(t, op, r, 400, "ResourceNotFoundException")
		for _, arn := range []string{first, second} {
			if got := l.getKey(arn); got["KeyState"] != "CREATE_COMPLETE" || got["Enabled"] != true {
				t.Fatalf("%s changed %s: %v", op, arn, got)
			}
		}
	}
	during("", nil)
	// A key purged after authorization is reported missing by the write.
	during("TagResource", func() { inject(t, l.db, "DELETE FROM aws_paymentcrypto_keys WHERE arn='"+first+"'") })
	expect(t, l.cp("TagResource", map[string]any{"ResourceArn": first, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 400, "ResourceNotFoundException")
	if l.count("SELECT count(*) FROM aws_paymentcrypto_tags") != 0 {
		t.Fatal("a tag was written for a key that is gone")
	}
}

func TestPaymentCryptographyConcurrentWritesNeverFailInternally(t *testing.T) {
	l := newPCLab(t)
	key, other := l.dataKey(), l.dataKey()
	expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}), 200, "")
	calls := []func(i int) reply{
		func(int) reply { return l.cp("StopKeyUsage", map[string]any{"KeyIdentifier": key}) },
		func(int) reply { return l.cp("StartKeyUsage", map[string]any{"KeyIdentifier": "alias/app"}) },
		func(int) reply { return l.cp("DeleteKey", map[string]any{"KeyIdentifier": key}) },
		func(int) reply { return l.cp("RestoreKey", map[string]any{"KeyIdentifier": key}) },
		func(i int) reply {
			return l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": []string{key, other}[i%2]})
		},
		func(i int) reply {
			return l.cp("TagResource", map[string]any{"ResourceArn": key, "Tags": []any{map[string]any{"Key": fmt.Sprintf("k%d", i%7), "Value": "v"}}})
		},
		func(i int) reply {
			return l.cp("CreateAlias", map[string]any{"AliasName": fmt.Sprintf("alias/c%d", i%5)})
		},
		func(i int) reply {
			return l.cp("DeleteAlias", map[string]any{"AliasName": fmt.Sprintf("alias/c%d", i%5)})
		},
		func(int) reply {
			return l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")})
		},
		func(int) reply {
			return l.dp(pcKeyPath("alias/app", "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": map[string]any{"Symmetric": map[string]any{"Mode": "ECB"}}})
		},
	}
	var wait sync.WaitGroup
	var mu sync.Mutex
	failures := []string{}
	for worker := range 16 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for i := range 12 {
				r := calls[(worker+i)%len(calls)](worker + i)
				if r.status >= 500 {
					mu.Lock()
					failures = append(failures, r.raw)
					mu.Unlock()
				}
			}
		}()
	}
	wait.Wait()
	if len(failures) != 0 {
		t.Fatalf("%d internal failures, first: %s", len(failures), failures[0])
	}
	// The key is in one consistent state.
	got := l.getKey(key)
	if (got["KeyState"] == "DELETE_PENDING") != (got["DeletePendingTimestamp"] != nil) || got["KeyState"] == "DELETE_PENDING" && got["Enabled"] != false || (got["Enabled"] == true) != (got["UsageStartTimestamp"] != nil) {
		t.Fatal(got)
	}
}

func TestPaymentCryptographyWritesAreAtomicUnderStorageFaults(t *testing.T) {
	var key string
	setup := func(call func(l *pcLab) reply) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := newHarnessOn(t, db)
			engine, err := New(db, h.engine.cfg, []*Service{paymentCryptography, paymentCryptographyData})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = engine
			l := &pcLab{h}
			key = l.dataKey()
			expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}), 200, "")
			expect(t, l.cp("TagResource", map[string]any{"ResourceArn": key, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 200, "")
			return func(context.Context) error {
				if r := call(l); r.status != 200 {
					return errors.New(r.raw)
				}
				return nil
			}
		}
	}
	for name, call := range map[string]func(l *pcLab) reply{
		"CreateKey": func(l *pcLab) reply {
			return l.cp("CreateKey", map[string]any{"Exportable": true, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}, map[string]any{"Key": "c", "Value": "d"}}, "KeyAttributes": pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")})
		},
		"DeleteKey":    func(l *pcLab) reply { return l.cp("DeleteKey", map[string]any{"KeyIdentifier": "alias/app"}) },
		"StopKeyUsage": func(l *pcLab) reply { return l.cp("StopKeyUsage", map[string]any{"KeyIdentifier": key}) },
		"TagResource": func(l *pcLab) reply {
			return l.cp("TagResource", map[string]any{"ResourceArn": key, "Tags": []any{map[string]any{"Key": "a", "Value": "z"}, map[string]any{"Key": "n", "Value": "1"}}})
		},
		"UntagResource": func(l *pcLab) reply {
			return l.cp("UntagResource", map[string]any{"ResourceArn": key, "TagKeys": []any{"a"}})
		},
		"CreateAlias": func(l *pcLab) reply {
			return l.cp("CreateAlias", map[string]any{"AliasName": "alias/two", "KeyArn": key})
		},
		"UpdateAlias": func(l *pcLab) reply { return l.cp("UpdateAlias", map[string]any{"AliasName": "alias/app"}) },
		"DeleteAlias": func(l *pcLab) reply { return l.cp("DeleteAlias", map[string]any{"AliasName": "alias/app"}) },
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, setup(call))
		})
	}
}

// A storage fault during a read is reported, never answered with partial data.
func TestPaymentCryptographyReadsReportStorageFaults(t *testing.T) {
	var tagged string
	for name, call := range map[string]func(l *pcLab) reply{
		"GetKey":              func(l *pcLab) reply { return l.cp("GetKey", map[string]any{"KeyIdentifier": "alias/app"}) },
		"ListKeys":            func(l *pcLab) reply { return l.cp("ListKeys", map[string]any{}) },
		"GetAlias":            func(l *pcLab) reply { return l.cp("GetAlias", map[string]any{"AliasName": "alias/app"}) },
		"ListAliases":         func(l *pcLab) reply { return l.cp("ListAliases", map[string]any{}) },
		"ListTagsForResource": func(l *pcLab) reply { return l.cp("ListTagsForResource", map[string]any{"ResourceArn": tagged}) },
		"EncryptData": func(l *pcLab) reply {
			return l.dp(pcKeyPath("alias/app", "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": map[string]any{"Symmetric": map[string]any{"Mode": "ECB"}}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := newHarnessOn(t, db)
				engine, err := New(db, h.engine.cfg, []*Service{paymentCryptography, paymentCryptographyData})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				l := &pcLab{h}
				key := l.dataKey()
				tagged = key
				expect(t, l.cp("CreateAlias", map[string]any{"AliasName": "alias/app", "KeyArn": key}), 200, "")
				expect(t, l.cp("TagResource", map[string]any{"ResourceArn": key, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 200, "")
				return func(context.Context) error {
					if r := call(l); r.status != 200 {
						if r.status != 500 {
							t.Errorf("a storage fault answered %d: %s", r.status, r.raw)
						}
						return errors.New(r.raw)
					}
					return nil
				}
			})
		})
	}
}

// A stored key the service did not write is refused with an internal error
// and left as it is.
func TestPaymentCryptographyDamagedRowsAreReportedNotRepaired(t *testing.T) {
	l := newPCLab(t)
	key := l.dataKey()
	hmacKey := l.key("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate", "Verify")
	inject(t, l.db, "UPDATE aws_paymentcrypto_keys SET material=x'0102' WHERE arn='"+key+"'", "UPDATE aws_paymentcrypto_keys SET material=x'0102' WHERE arn='"+hmacKey+"'")
	before := l.dump()
	expect(t, l.dp(pcKeyPath(key, "encrypt"), map[string]any{"PlainText": strings.Repeat("00", 16), "EncryptionAttributes": map[string]any{"Symmetric": map[string]any{"Mode": "ECB"}}}), 500, "InternalServerException")
	expect(t, l.dp("/mac/generate", map[string]any{"KeyIdentifier": hmacKey, "MessageData": "00", "GenerationAttributes": map[string]any{"Algorithm": "HMAC"}}), 500, "InternalServerException")
	inject(t, l.db, "UPDATE aws_paymentcrypto_keys SET modes='not json' WHERE arn='"+key+"'")
	expect(t, l.cp("GetKey", map[string]any{"KeyIdentifier": key}), 500, "InternalServerException")
	expect(t, l.cp("ListKeys", map[string]any{}), 500, "InternalServerException")
	inject(t, l.db, "UPDATE aws_paymentcrypto_keys SET modes='{\"Encrypt\":true,\"Wrap\":true}' WHERE arn='"+key+"'")
	if l.dump() != before {
		t.Fatal("a damaged row was changed")
	}
}

// The served API reference states the status the wire uses for a denied
// call: HTTP 400 on the control plane and HTTP 403 on the data plane.
func TestPaymentCryptographyServedReferenceMatchesDeniedStatus(t *testing.T) {
	l := newPCLab(t)
	l.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	control := l.cp("ListKeys", map[string]any{})
	data := l.dp("/mac/generate", map[string]any{"KeyIdentifier": "alias/app", "MessageData": "00", "GenerationAttributes": map[string]any{"Algorithm": "CMAC"}})
	encoded, err := json.Marshal(l.engine.OpenAPI())
	if err != nil {
		t.Fatal(err)
	}
	var reference map[string]struct {
		Paths map[string]map[string]struct {
			Responses map[string]any `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(encoded, &reference); err != nil {
		t.Fatal(err)
	}
	responses := func(model, path string) map[string]any {
		t.Helper()
		out := reference[model].Paths[path]["post"].Responses
		if out == nil {
			t.Fatalf("%s has no responses for %s", model, path)
		}
		return out
	}
	for _, c := range []struct {
		name      string
		r         reply
		responses map[string]any
	}{{"control plane", control, responses(pcModel, "/")}, {"data plane", data, responses(pcDataModel, "/mac/generate")}} {
		if c.r.code() != "AccessDeniedException" {
			t.Fatalf("%s: %s", c.name, c.r.raw)
		}
		described, _ := c.responses[fmt.Sprint(c.r.status)].(map[string]any)
		if !strings.Contains(fmt.Sprint(described["description"]), "AccessDeniedException") {
			t.Errorf("%s answers %d, which the served reference describes as %v", c.name, c.r.status, described)
		}
		other := map[int]string{400: "403", 403: "400"}[c.r.status]
		if text, _ := c.responses[other].(map[string]any); text != nil && strings.Contains(fmt.Sprint(text["description"]), "AccessDenied") {
			t.Errorf("%s: the served reference also lists AccessDenied under %s", c.name, other)
		}
	}
	if control.status != 400 || data.status != 403 {
		t.Fatal(control.status, data.status)
	}
}

// CreateKey with Tags is authorized with CreateKey on * and with TagResource
// on the new key, as the service authorization reference lists both actions
// for it. Without tags TagResource is not asked for.
func TestPaymentCryptographyCreateKeyWithTagsNeedsTagResource(t *testing.T) {
	attributes := pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")
	tagged := map[string]any{"Exportable": true, "KeyAttributes": attributes, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}
	plain := map[string]any{"Exportable": true, "KeyAttributes": attributes}
	tooMany := []any{}
	for i := range 51 {
		tooMany = append(tooMany, map[string]any{"Key": fmt.Sprintf("k%02d", i), "Value": "v"})
	}
	const keyPrefix = "simulator-admin payment-cryptography:TagResource arn:aws:payment-cryptography:us-east-1:000000000000:key/"

	l := newPCLab(t)
	l.pcCalls()
	created := l.cp("CreateKey", tagged)
	expect(t, created, 200, "")
	arn := str(created.body["Key"].(map[string]any)["KeyArn"])
	if got := l.pcCalls(); !slices.Equal(got, []string{"simulator-admin payment-cryptography:CreateKey *", keyPrefix + strings.TrimPrefix(arn, "arn:aws:payment-cryptography:us-east-1:000000000000:key/")}) {
		t.Fatalf("checked %v for key %s", got, arn)
	}
	expect(t, l.cp("CreateKey", plain), 200, "")
	if got := l.pcCalls(); !slices.Equal(got, []string{"simulator-admin payment-cryptography:CreateKey *"}) {
		t.Fatalf("an untagged CreateKey checked %v", got)
	}
	before := l.dump()

	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		// CreateKey is allowed; only TagResource is refused.
		l.engine.cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
			if action == "payment-cryptography:TagResource" {
				return decision, nil
			}
			return "allowed", nil
		}
		denied := l.cp("CreateKey", tagged)
		expectNamed(t, decision+" on TagResource", denied, 400, "AccessDeniedException")
		if denied.header.Get("X-Simulator-IAM-Decision") != decision {
			t.Errorf("%s: decision %q", decision, denied.header.Get("X-Simulator-IAM-Decision"))
		}
		// The quota of fifty tags is not disclosed before authorization.
		expectNamed(t, decision+" with too many tags", l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": attributes, "Tags": tooMany}), 400, "AccessDeniedException")
		if l.dump() != before {
			t.Fatalf("%s: a CreateKey denied TagResource stored a key or a tag", decision)
		}
		// The same caller creates a key without tags and may not tag it afterwards.
		untagged := l.cp("CreateKey", plain)
		expect(t, untagged, 200, "")
		own := str(untagged.body["Key"].(map[string]any)["KeyArn"])
		expectNamed(t, decision+" TagResource", l.cp("TagResource", map[string]any{"ResourceArn": own, "Tags": tagged["Tags"]}), 400, "AccessDeniedException")
		before = l.dump()
	}
	// A caller allowed both stores the key with its tag; too many tags are refused then.
	l.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "allowed", nil }
	expectNamed(t, "too many tags when allowed", l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": attributes, "Tags": tooMany}), 400, "ServiceQuotaExceededException")
	if l.dump() != before {
		t.Fatal("a CreateKey over the tag quota stored rows")
	}
	if got := l.cp("ListTagsForResource", map[string]any{"ResourceArn": arn}); fmt.Sprint(got.body) != "map[Tags:[map[Key:team Value:a]]]" {
		t.Fatal(got.raw)
	}
}

// Tag keys with the reserved aws: prefix and control characters in a tag key
// or value are refused on CreateKey and TagResource alike; other text is kept
// as sent.
func TestPaymentCryptographyTagKeysAndValuesAreChecked(t *testing.T) {
	l := newPCLab(t)
	arn := l.dataKey()
	before := l.dump()
	attributes := pcAttributes("TR31_M7_HMAC_KEY", "HMAC_SHA256", "Generate")
	for name, tag := range map[string][2]string{
		"reserved prefix":       {"aws:foo", "v"},
		"reserved prefix alone": {"aws:", "v"},
		"NUL in key":            {"a\u0000b", "v"},
		"newline at end of key": {"ab\n", "v"},
		"tab in key":            {"a\tb", "v"},
		"DEL in key":            {"a\u007fb", "v"},
		"control in value":      {"k", "x\u0001y"},
		"newline in value":      {"k", "line\nbreak"},
		"C1 control in value":   {"k", "x\u0085y"},
	} {
		tags := []any{map[string]any{"Key": tag[0], "Value": tag[1]}}
		expectNamed(t, name+" on TagResource", l.cp("TagResource", map[string]any{"ResourceArn": arn, "Tags": tags}), 400, "ValidationException")
		expectNamed(t, name+" on CreateKey", l.cp("CreateKey", map[string]any{"Exportable": true, "KeyAttributes": attributes, "Tags": tags}), 400, "ValidationException")
	}
	if l.dump() != before {
		t.Fatal("a refused tag was stored")
	}
	kept := []any{
		map[string]any{"Key": "AWS:upper", "Value": "v"}, map[string]any{"Key": "xaws:inside", "Value": "v"},
		map[string]any{"Key": "has space", "Value": "a b"}, map[string]any{"Key": "k@x_.:/=+-", "Value": "日本語"},
	}
	expect(t, l.cp("TagResource", map[string]any{"ResourceArn": arn, "Tags": kept}), 200, "")
	if got := l.cp("ListTagsForResource", map[string]any{"ResourceArn": arn}).body["Tags"].([]any); len(got) != 4 {
		t.Fatal(got)
	}
}
