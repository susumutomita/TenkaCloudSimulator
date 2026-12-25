package dlp

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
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
	s.engine, err = New(store.Database(), Config{Project: "p", Owner: "owner", Locations: []string{"global", "us-east1"},
		Subject: func(context.Context) (string, bool) { return s.caller, true }, Now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *service) call(want int, method, path string, body any) object {
	s.Helper()
	raw := []byte{}
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, Prefix+path, bytes.NewReader(raw))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.engine.ServeHTTP(w, r)
	reply := object{}
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != want {
		s.Fatalf("%s %s: %d %.2000s", method, path, w.Code, w.Body)
	}
	return reply
}

func (s *service) refused(want int, part, method, path string, body any) {
	s.Helper()
	failure := s.call(want, method, path, body)["error"].(object)
	if !strings.Contains(failure["message"].(string), part) {
		s.Fatalf("%s %s: %v", method, path, failure)
	}
}

func names(all ...string) list {
	types := list{}
	for _, name := range all {
		types = append(types, object{"name": name})
	}
	return types
}

// found lists the findings of a text or a table as "infoType quote likelihood".
func (s *service) found(item any, config object) []string {
	s.Helper()
	if text, ok := item.(string); ok {
		item = object{"value": text}
	}
	config["includeQuote"] = true
	result := s.call(200, "POST", "projects/p/content:inspect", object{"item": item, "inspectConfig": config})["result"].(object)
	lines := []string{}
	all, _ := result["findings"].(list)
	for _, one := range all {
		f := one.(object)
		lines = append(lines, fmt.Sprint(f["infoType"].(object)["name"], " ", f["quote"], " ", f["likelihood"]))
	}
	return lines
}

func (s *service) expect(got []string, want ...string) {
	s.Helper()
	if !slices.Equal(got, want) {
		s.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Each detector finds a valid value in Japanese text and not the same one with
// another check digit or form.
func TestDetectors(t *testing.T) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256"}`))
	s := start(t, filepath.Join(t.TempDir(), "state.db"))
	for _, one := range []struct{ kind, valid, invalid string }{
		{"BRAZIL_CPF_NUMBER", "529.982.247-25", "529.982.247-26"},
		{"CREDIT_CARD_NUMBER", "4111 1111 1111 1111", "4111 1111 1111 1112"},
		{"CREDIT_CARD_NUMBER", "378282246310005", "378282246310006"},
		{"EMAIL_ADDRESS", "a.b+c@example.co.jp", "a..b@example"},
		{"GCP_API_KEY", "AIza" + strings.Repeat("a1_-Z", 7), "AIza" + strings.Repeat("a", 34)},
		{"IBAN_CODE", "GB82 WEST 1234 5698 7654 32", "GB82 WEST 1234 5698 7654 33"},
		{"IBAN_CODE", "DE89370400440532013000", "DE8937040044053201300"},
		{"ICCID_NUMBER", "8981100022152967705", "8981100022152967706"},
		{"IMEI_HARDWARE_ID", "49-015420-323751-8", "49-015420-323751-9"},
		{"IP_ADDRESS", "192.0.2.255", "192.0.2.256"},
		{"IP_ADDRESS", "2001:db8::8a2e:370:7334", "2001:db8::8a2e::7334"},
		{"JAPAN_CORPORATE_NUMBER", "8700110005901", "7700110005901"},
		{"JAPAN_INDIVIDUAL_NUMBER", "1234-5678-9018", "1234-5678-9019"},
		{"JSON_WEB_TOKEN", header + ".e30.c2ln", header[:9] + ".e30.c2ln"},
		{"MAC_ADDRESS", "00:1a:2B:3c:4d:5e", "00:1a:2B:3c:4d"},
		{"MAC_ADDRESS_LOCAL", "02-1a-2b-3c-4d-5e", "00-1a-2b-3c-4d-5e"},
		{"MAC_ADDRESS_UNIVERSAL", "00-1a-2b-3c-4d-5e", "02-1a-2b-3c-4d-5e"},
		{"SPAIN_NIE_NUMBER", "X1234567L", "X1234567M"},
		{"SPAIN_NIF_NUMBER", "12345678Z", "12345678A"},
		{"URL", "https://example.com/a?b=c", "https:/example.com"},
		{"US_BANK_ROUTING_MICR", "021000021", "021000022"},
		{"US_DEA_NUMBER", "AB1234563", "AB1234564"},
		{"US_HEALTHCARE_NPI", "1234567893", "1234567894"},
		{"US_SOCIAL_SECURITY_NUMBER", "222-22-2222", "666-22-2222"},
		{"VEHICLE_IDENTIFICATION_NUMBER", "1M8GDM9AXKP042788", "1M8GDM9A1KP042788"},
	} {
		got := s.found("値は"+one.valid+"。次は "+one.invalid+" です", object{"infoTypes": names(one.kind)})
		if len(got) != 1 || !strings.HasPrefix(got[0], one.kind+" "+one.valid+" ") {
			t.Errorf("%s: %q", one.kind, got)
		}
	}
	// A number that is a part of a longer one is not a number of its own.
	s.expect(s.found("4111-1111-1111-1111-2222 1.2.3.4.5 a1234567893", object{}))
	if listed := s.call(200, "GET", "locations/us-east1/infoTypes?languageCode=ja", nil)["infoTypes"].(list); len(listed) != len(detectors) {
		t.Fatal(listed)
	}
	if !slices.IsSortedFunc(detectors, func(a, b *detector) int { return strings.Compare(a.name, b.name) }) {
		t.Fatal("detectors are not in the order of their names")
	}
	s.refused(400, "PERSON_NAME", "POST", "projects/p/content:inspect", object{"item": object{"value": "x"}, "inspectConfig": object{"infoTypes": names("PERSON_NAME")}})
}

// The examples of the documentation of dictionaries, regular expressions and rules.
func TestCustomInfoTypesAndRules(t *testing.T) {
	s := start(t, filepath.Join(t.TempDir(), "state.db"))
	dictionary := func(words ...any) object { return object{"wordList": object{"words": words}} }
	hotword := func(pattern string, before, after int) object {
		return object{"hotwordRegex": object{"pattern": pattern}, "proximity": object{"windowBefore": before, "windowAfter": after}}
	}
	rule := func(kind string, rules ...any) object {
		return object{"infoTypes": names("EMAIL_ADDRESS", "US_SOCIAL_SECURITY_NUMBER"), "ruleSet": list{object{"infoTypes": names(kind), "rules": rules}}}
	}
	room := object{"infoType": object{"name": "ROOM"}, "dictionary": dictionary("RM-Orange", "RM-Yellow", "Abi")}
	s.expect(s.found("in rm orange, RM (YELLOW) and Abi904, not Abigail", object{"customInfoTypes": list{room}}),
		"ROOM rm orange VERY_LIKELY", "ROOM RM (YELLOW VERY_LIKELY", "ROOM Abi VERY_LIKELY")
	record := func(pattern string, more object) object {
		custom := object{"infoType": object{"name": "MRN"}, "regex": object{"pattern": pattern}, "likelihood": "POSSIBLE"}
		for name, value := range more {
			custom[name] = value
		}
		return object{"customInfoTypes": list{custom}}
	}
	near := hotword("(?i)(mrn|medical)(?-i)", 10, 0)
	near["likelihoodAdjustment"] = object{"fixedLikelihood": "VERY_LIKELY"}
	s.expect(s.found("Patient's MRN 444-5-22222 and just a number 333-2-33333", record(`[1-9]{3}-[1-9]{1}-[1-9]{5}`, object{"detectionRules": list{object{"hotwordRule": near}}})),
		"MRN 444-5-22222 VERY_LIKELY", "MRN 333-2-33333 POSSIBLE")
	// What is before a match counts for \b and ^ in the search after it.
	s.expect(s.found("abab ab", record(`\bab`, nil)), "MRN ab POSSIBLE", "MRN ab POSSIBLE")
	s.expect(s.found("aab", record(`(?:^|x)a`, nil)), "MRN a POSSIBLE")
	grouped := record("", nil)
	grouped["customInfoTypes"].(list)[0].(object)["regex"] = object{"pattern": `id=(\d+)/(\w*)`, "groupIndexes": list{1, 2}}
	s.expect(s.found("id=12/ id=3/x", grouped), "MRN 12 POSSIBLE", "MRN 3 POSSIBLE", "MRN x POSSIBLE")

	exclude := func(matching string, by string, with any) object {
		return object{"exclusionRule": object{by: with, "matchingType": "MATCHING_TYPE_" + matching}}
	}
	mails := "some email addresses: gary@example.com, bob@example.org"
	s.expect(s.found(mails, rule("EMAIL_ADDRESS", exclude("FULL_MATCH", "dictionary", dictionary("gary@example.com")))), "EMAIL_ADDRESS bob@example.org LIKELY")
	s.expect(s.found(mails, rule("EMAIL_ADDRESS", exclude("PARTIAL_MATCH", "dictionary", dictionary("bob")))), "EMAIL_ADDRESS gary@example.com LIKELY")
	s.expect(s.found(mails, rule("EMAIL_ADDRESS", exclude("INVERSE_MATCH", "dictionary", dictionary("bob")))), "EMAIL_ADDRESS bob@example.org LIKELY")
	s.expect(s.found(mails, rule("EMAIL_ADDRESS", exclude("FULL_MATCH", "regex", object{"pattern": `.+@example.com`}))), "EMAIL_ADDRESS bob@example.org LIKELY")
	s.expect(s.found(mails, rule("EMAIL_ADDRESS", exclude("FULL_MATCH", "regex", object{"pattern": `example.com`}))), "EMAIL_ADDRESS gary@example.com LIKELY", "EMAIL_ADDRESS bob@example.org LIKELY")
	s.expect(s.found("222-22-2222@example.org 333-22-2222", rule("US_SOCIAL_SECURITY_NUMBER", exclude("PARTIAL_MATCH", "excludeInfoTypes", object{"infoTypes": names("EMAIL_ADDRESS")}))),
		"EMAIL_ADDRESS 222-22-2222@example.org LIKELY", "US_SOCIAL_SECURITY_NUMBER 333-22-2222 LIKELY")
	s.expect(s.found("The customer sent the product SKU 222-22-2222", rule("US_SOCIAL_SECURITY_NUMBER", exclude("FULL_MATCH", "excludeByHotword", hotword("(SKU)", 10, 10)))))
	s.expect(s.found("The customer sent the product SKU 222-22-2222", rule("US_SOCIAL_SECURITY_NUMBER", exclude("FULL_MATCH", "excludeByHotword", hotword("(SKU)", 3, 10)))), "US_SOCIAL_SECURITY_NUMBER 222-22-2222 LIKELY")
	table := object{"table": object{"headers": names("Fake Social Security Number", "Real Social Security Number"), "rows": list{object{"values": list{object{"stringValue": "111-11-1111"}, object{"stringValue": "222-22-2222"}}}}}}
	s.expect(s.found(table, rule("US_SOCIAL_SECURITY_NUMBER", exclude("FULL_MATCH", "excludeByHotword", hotword("(Fake Social Security Number)", 1, 0)))), "US_SOCIAL_SECURITY_NUMBER 222-22-2222 LIKELY")
	adjust := object{"adjustmentRule": object{"adjustByMatchingInfoTypes": object{"infoTypes": names("URL"), "minLikelihood": "LIKELY", "matchingType": "MATCHING_TYPE_PARTIAL_MATCH"}, "likelihoodAdjustment": object{"relativeLikelihood": -3}}}
	s.expect(s.found("https://example.com/222-22-2222", rule("US_SOCIAL_SECURITY_NUMBER", adjust)))

	limits := object{"infoTypes": names("EMAIL_ADDRESS"), "limits": object{"maxFindingsPerRequest": 1}}
	reply := s.call(200, "POST", "projects/p/locations/us-east1/content:inspect", object{"item": object{"value": "あ " + mails}, "inspectConfig": limits})["result"].(object)
	location := reply["findings"].(list)[0].(object)["location"].(object)
	if reply["findingsTruncated"] != true || location["byteRange"].(object)["start"] != "26" || location["codepointRange"].(object)["start"] != "24" {
		t.Fatal(reply)
	}
	for part, config := range map[string]object{
		"missing closing": record("(a", nil), "too large": record("(?:abcdefghij){999}", nil), "different groups": record("a", object{"regex": object{"pattern": "a", "groupIndexes": list{1}}}),
		"one of dictionary": record("a", object{"surrogateType": object{}}), "at least 2": {"customInfoTypes": list{object{"infoType": object{"name": "A"}, "dictionary": dictionary("a")}}},
		"itself": rule("EMAIL_ADDRESS", exclude("PARTIAL_MATCH", "excludeInfoTypes", object{"infoTypes": names("EMAIL_ADDRESS")})), "matchingType": rule("EMAIL_ADDRESS", exclude("UNSPECIFIED", "dictionary", dictionary("ab"))),
		"storedType is not supported": {"customInfoTypes": list{object{"infoType": object{"name": "A"}, "storedType": object{"name": "x"}}}}, "at most 1000": rule("EMAIL_ADDRESS", exclude("FULL_MATCH", "excludeByHotword", hotword("a", 1000, 1))),
	} {
		s.refused(400, part, "POST", "projects/p/content:inspect", object{"item": object{"value": "a"}, "inspectConfig": config})
	}
}

// An expression whose every match reads all of the rest of the text must end at
// the budget, not after a quadratic time.
func TestWorkIsBounded(t *testing.T) {
	s := start(t, filepath.Join(t.TempDir(), "state.db"))
	custom := func(regex string) object {
		return object{"customInfoTypes": list{object{"infoType": object{"name": "A"}, "regex": object{"pattern": regex}}}}
	}
	slow, err := (&plan{}).compile("regex", "a(?:.*b)?")
	if err != nil {
		t.Fatal(err)
	}
	w, cancel := newWork(t.Context())
	defer cancel()
	w.steps = maxSteps / 20 // so that a busy machine does not reach the time before the budget
	matches := 0
	err = slow.each(strings.Repeat("a", 400_000), w, func([]int) bool { matches++; return true })
	if err == nil || !strings.Contains(err.Error(), "more work") || matches == 0 || matches > 20 {
		t.Fatal(matches, err)
	}
	ended, stop := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer stop()
	w, cancel = newWork(ended)
	defer cancel()
	if w.spend(betweenLook); w.spend(1) || !strings.Contains(w.err.Error(), "longer than") {
		t.Fatal(w.err)
	}
	s.refused(429, "may be findings", "POST", "projects/p/content:inspect", object{"item": object{"value": strings.Repeat("a", 400_000)}, "inspectConfig": custom("a")})
	s.refused(400, "Too many findings", "POST", "projects/p/content:deidentify", object{"item": object{"value": strings.Repeat("a", 3001)}, "inspectConfig": custom("a"), "deidentifyConfig": redact("A")})
	long := object{"infoTypeTransformations": object{"transformations": list{object{"primitiveTransformation": object{"replaceConfig": object{"newValue": object{"stringValue": strings.Repeat("x", 100_000)}}}}}}}
	s.refused(429, "The reply", "POST", "projects/p/content:deidentify", object{"item": object{"value": strings.Repeat("a", 3000)}, "inspectConfig": custom("a"), "deidentifyConfig": long})
}

func redact(kind string) object {
	return object{"infoTypeTransformations": object{"transformations": list{object{"infoTypes": names(kind), "primitiveTransformation": object{"redactConfig": object{}}}}}}
}

func fields(transformation object, columns ...string) object {
	return object{"recordTransformations": object{"fieldTransformations": list{object{"fields": names(columns...), "primitiveTransformation": transformation}}}}
}

// one sends a table of one row and returns the row of the reply.
func (s *service) one(verb string, config object, cells ...any) list {
	s.Helper()
	headers, values := []string{}, list{}
	for i, cell := range cells {
		if text, ok := cell.(string); ok {
			cell = object{"stringValue": text}
		}
		headers, values = append(headers, string(rune('a'+i))), append(values, cell)
	}
	reply := s.call(200, "POST", "projects/p/content:"+verb, object{verb + "Config": config, "item": object{"table": object{"headers": names(headers...), "rows": list{object{"values": values}}}}})
	return reply["item"].(object)["table"].(object)["rows"].(list)[0].(object)["values"].(list)
}

const unwrapped = "YWJjZGVmZ2hpamtsbW5vcA=="

func deterministic(more object) object {
	config := object{"cryptoKey": object{"unwrapped": object{"key": unwrapped}}}
	for name, value := range more {
		config[name] = value
	}
	return object{"cryptoDeterministicConfig": config}
}

func newBlock(key []byte) cipher.Block {
	b, _ := aes.NewCipher(key)
	return b
}

func TestSIVOfRFC5297(t *testing.T) {
	// The tokens of the documentation of Google for this key and these texts.
	s := start(t, filepath.Join(t.TempDir(), "state.db"))
	row := s.one("deidentify", fields(deterministic(nil), "a", "b"), "Example string 1", "Example string 2", "x")
	if row[0].(object)["stringValue"] != "AWttmGlln6Z2MFOMqcOzDdNJS52XFxOOZsg0ckDeZzfc" || row[1].(object)["stringValue"] != "AUBTE+sQB6eKZ5iD3Y0Ss682zANXbijuFl9KL9ExVOTF" || row[2].(object)["stringValue"] != "x" {
		t.Fatal(row)
	}
	// The texts of RFC 4493, which cmac must know in all lengths.
	key, _ := hex.DecodeString("2b7e151628aed2a6abf7158809cf4f3c")
	text, _ := hex.DecodeString("6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e5130c81c46a35ce411e5fbc1191a0a52eff69f2445df4f9b17ad2b417be66c3710")
	for size, want := range map[int]string{0: "bb1d6929e95937287fa37d129b756746", 16: "070a16b46b4d4144f79bdd9dd04a287c", 40: "dfa66747de9ae63030ca32611497c827", 64: "51f0bebf7e3b9d92fc49741779363cfe"} {
		one := &siv{mac: newBlock(key)}
		if got := one.cmac(text[:size]); hex.EncodeToString(got[:]) != want {
			t.Errorf("%d: %x", size, got)
		}
	}
}

func TestTransformationsOfCells(t *testing.T) {
	s := start(t, filepath.Join(t.TempDir(), "state.db"))
	mask := func(more object) object { return object{"characterMaskConfig": more} }
	skip := func(text string) list { return list{object{"charactersToSkip": text}} }
	number := func(text string) object { return object{"integerValue": text} }
	day := func(y, m, d int) object { return object{"dateValue": object{"year": y, "month": m, "day": d}} }
	part := func(name string) object { return object{"timePartConfig": object{"partToExtract": name}} }
	sizes := object{"fixedSizeBucketingConfig": object{"lowerBound": number("10"), "upperBound": number("89"), "bucketSize": 10}}
	buckets := object{"bucketingConfig": object{"buckets": list{object{"min": number("0"), "max": number("25"), "replacementValue": object{"stringValue": "Low"}}, object{"min": number("25"), "replacementValue": object{"stringValue": "High"}}}}}
	for i, c := range []struct {
		config   object
		in, want any
	}{
		{mask(object{"numberToMask": 5, "charactersToIgnore": skip("-")}), "555-555-5555", "***-**5-5555"},
		{mask(object{"numberToMask": -4, "charactersToIgnore": skip("-")}), "1234-5678-9012-3456", "****-****-****-3456"},
		{mask(object{"numberToMask": -4, "reverseOrder": true, "charactersToIgnore": skip("-")}), "1234-5678-9012-3456", "1234-****-****-****"},
		{mask(object{"numberToMask": 14, "maskingCharacter": "0"}), "1234-5678-9012-3456", "00000000000000-3456"},
		{mask(object{"numberToMask": 3, "reverseOrder": true}), "12345", "12***"},
		{mask(object{"maskingCharacter": "#", "charactersToIgnore": list{object{"commonCharactersToIgnore": "PUNCTUATION"}}}), "aabernathy@example.com", "##########@#######.###"},
		{mask(object{"numberToMask": 2}), number("12345"), number("345")},
		{object{"redactConfig": object{}}, "x", ""},
		{sizes, "9", "-10"}, {sizes, number("10"), "10-20"}, {sizes, object{"floatValue": 88.5}, "80-89"}, {sizes, "89", "89+"},
		{buckets, number("24"), "Low"}, {buckets, "25", "High"},
		{part("YEAR"), "9/21/1976", "1976"}, {part("DAY_OF_WEEK"), day(2026, 1, 4), number("7")}, {part("WEEK_OF_YEAR"), day(2026, 1, 1), number("1")},
		{part("HOUR_OF_DAY"), object{"timestampValue": "2026-01-02T03:04:05Z"}, number("3")},
		{object{"dateShiftConfig": object{"lowerBoundDays": 3, "upperBoundDays": 3}}, "12/30/2025", "1/2/2026"},
		{object{"dateShiftConfig": object{"lowerBoundDays": -1, "upperBoundDays": -1}}, day(2026, 1, 1), day(2025, 12, 31)},
	} {
		if text, ok := c.want.(string); ok {
			c.want = object{"stringValue": text}
		}
		got, _ := json.Marshal(s.one("deidentify", fields(c.config, "a"), c.in)[0])
		if want, _ := json.Marshal(c.want); string(got) != string(want) {
			t.Errorf("%d: %s, not %s", i, got, want)
		}
	}
	shift := object{"dateShiftConfig": object{"lowerBoundDays": -300, "upperBoundDays": 300, "context": object{"name": "b"}, "cryptoKey": object{"unwrapped": object{"key": unwrapped}}}}
	if first, second := s.one("deidentify", fields(shift, "a"), "2026-01-02", "user"), s.one("deidentify", fields(shift, "a"), "2026-01-02", "user"); first[0].(object)["stringValue"] != second[0].(object)["stringValue"] {
		t.Error("the shift of a context changed", first, second)
	}
	transient := object{"cryptoHashConfig": object{"cryptoKey": object{"transient": object{"name": "k"}}}}
	row := s.one("deidentify", fields(transient, "a", "b"), "x", "x")
	if again := s.one("deidentify", fields(transient, "a"), "x"); row[0].(object)["stringValue"] != row[1].(object)["stringValue"] || again[0].(object)["stringValue"] == row[0].(object)["stringValue"] {
		t.Error("a transient key must be the same in one request only")
	}
	send := func(config object) object {
		return object{"deidentifyConfig": config, "item": object{"table": object{"headers": names("a"), "rows": list{object{"values": list{object{"stringValue": "secret text"}}}}}}}
	}
	for part, config := range map[string]object{
		"not a number": fields(sizes, "a"), "does not have": fields(sizes, "z"), "kmsWrapped is not supported": fields(object{"cryptoHashConfig": object{"cryptoKey": object{"kmsWrapped": object{}}}}, "a"),
		"these lengths": fields(object{"cryptoHashConfig": object{"cryptoKey": object{"unwrapped": object{"key": unwrapped}}}}, "a"), "Google recommends": fields(object{"cryptoReplaceFfxFpeConfig": object{}}, "a"),
		"must have one transformation": fields(object{}, "a"), "requires a finding": fields(object{"replaceWithInfoTypeConfig": object{}}, "a"), "must be set together": fields(object{"dateShiftConfig": object{"context": object{"name": "a"}}}, "a"),
		"must not overlap": fields(object{"bucketingConfig": object{"buckets": list{object{"min": number("0"), "replacementValue": number("1")}, object{"min": number("5"), "max": number("6"), "replacementValue": number("1")}}}}, "a"),
	} {
		s.refused(400, part, "POST", "projects/p/content:deidentify", send(config))
	}
	kept := fields(sizes, "a")
	kept["transformationErrorHandling"] = object{"leaveUntransformed": object{}}
	reply := s.call(200, "POST", "projects/p/content:deidentify", send(kept))
	result := reply["overview"].(object)["transformationSummaries"].(list)[0].(object)["results"].(list)[0].(object)
	if result["code"] != "ERROR" || strings.Contains(fmt.Sprint(reply["overview"]), "secret") {
		t.Error(reply)
	}
}

func TestDeidentifyAndReidentify(t *testing.T) {
	s := start(t, filepath.Join(t.TempDir(), "state.db"))
	const text = "My name is Alicia Abernathy, and my email address is aabernathy@example.com."
	token := object{"infoTypeTransformations": object{"transformations": list{object{"infoTypes": names("EMAIL_ADDRESS"), "primitiveTransformation": deterministic(object{"surrogateInfoType": object{"name": "EMAIL_TOKEN"}})}}}}
	reply := s.call(200, "POST", "projects/p/content:deidentify", object{"item": object{"value": text}, "inspectConfig": object{"infoTypes": names("EMAIL_ADDRESS")}, "deidentifyConfig": token})
	hidden := reply["item"].(object)["value"].(string)
	summary := reply["overview"].(object)["transformationSummaries"].(list)[0].(object)
	if !strings.Contains(hidden, "address is EMAIL_TOKEN(52):A") || reply["overview"].(object)["transformedBytes"] != "22" || summary["infoType"].(object)["name"] != "EMAIL_ADDRESS" || summary["results"].(list)[0].(object)["count"] != "1" {
		t.Fatal(reply)
	}
	back := func(value string) object {
		return object{"item": object{"value": value}, "inspectConfig": object{"customInfoTypes": list{object{"infoType": object{"name": "EMAIL_TOKEN"}, "surrogateType": object{}}}},
			"reidentifyConfig": object{"infoTypeTransformations": object{"transformations": list{object{"infoTypes": names("EMAIL_TOKEN"), "primitiveTransformation": deterministic(object{"surrogateInfoType": object{"name": "EMAIL_TOKEN"}})}}}}}
	}
	if again := s.call(200, "POST", "projects/p/content:reidentify", back(hidden+" EMAIL_TOKEN(99):short"))["item"].(object)["value"]; again != text+" EMAIL_TOKEN(99):short" {
		t.Fatal(again)
	}
	changed := strings.Replace(hidden, "):A", "):B", 1)
	s.refused(400, "not made with this key", "POST", "projects/p/content:reidentify", back(changed))
	s.refused(400, "can be reversed", "POST", "projects/p/content:reidentify", object{"item": object{"value": text}, "reidentifyConfig": redact("EMAIL_ADDRESS")})
	s.refused(400, "not an infoType of inspectConfig", "POST", "projects/p/content:deidentify", object{"item": object{"value": text}, "inspectConfig": object{"infoTypes": names("URL")}, "deidentifyConfig": redact("EMAIL_ADDRESS")})

	// A context belongs to the token.
	context := fields(deterministic(object{"context": object{"name": "b"}}), "a")
	row := s.one("deidentify", context, "x", "one")
	if other := s.one("deidentify", context, "x", "two"); other[0].(object)["stringValue"] == row[0].(object)["stringValue"] {
		t.Fatal("the context changed nothing")
	}
	if again := s.one("reidentify", context, row[0], "one"); again[0].(object)["stringValue"] != "x" {
		t.Fatal(again)
	}

	// Of two findings that overlap, no part stays. An uncovered one stays.
	custom := func(name, pattern string) object {
		return object{"infoType": object{"name": name}, "regex": object{"pattern": pattern}}
	}
	overlap := object{"item": object{"byteItem": object{"type": "TEXT_UTF8", "data": base64.StdEncoding.EncodeToString([]byte("abcdef gh"))}}, "inspectConfig": object{"customInfoTypes": list{custom("A", "abcd"), custom("B", "cdef"), custom("C", "gh")}},
		"deidentifyConfig": object{"infoTypeTransformations": object{"transformations": list{object{"infoTypes": names("A", "B"), "primitiveTransformation": object{"replaceWithInfoTypeConfig": object{}}}}}}}
	data := s.call(200, "POST", "projects/p/content:deidentify", overlap)["item"].(object)["byteItem"].(object)["data"].(string)
	if raw, _ := base64.StdEncoding.DecodeString(data); string(raw) != "[A][B] gh" {
		t.Fatal(string(raw))
	}

	// A row is suppressed and a field is changed by conditions on the values of the request.
	when := func(field, operator string, value object) object {
		return object{"expressions": object{"conditions": object{"conditions": list{object{"field": object{"name": field}, "operator": operator, "value": value}}}}}
	}
	table := object{"headers": names("age", "mail"), "rows": list{
		object{"values": list{object{"integerValue": "101"}, object{"stringValue": "a@example.com"}}}, object{"values": list{object{"stringValue": "22"}, object{"stringValue": "to b@example.com"}}},
		object{"values": list{object{"integerValue": "5"}, object{"stringValue": "to c@example.com"}}}, object{"values": list{object{}, object{"stringValue": "d"}}}}}
	reply = s.call(200, "POST", "projects/p/content:deidentify", object{"item": object{"table": table}, "deidentifyConfig": object{"recordTransformations": object{
		"recordSuppressions": list{object{"condition": when("age", "GREATER_THAN", object{"integerValue": "89"})}},
		"fieldTransformations": list{object{"fields": names("age"), "primitiveTransformation": object{"replaceConfig": object{"newValue": object{"integerValue": "0"}}}},
			object{"fields": names("mail"), "condition": when("age", "GREATER_THAN_OR_EQUALS", object{"integerValue": "20"}), "infoTypeTransformations": object{"transformations": list{object{"primitiveTransformation": object{"replaceWithInfoTypeConfig": object{}}}}}}}}}})
	rows, _ := json.Marshal(reply["item"].(object)["table"].(object)["rows"])
	if string(rows) != `[{"values":[{"integerValue":"0"},{"stringValue":"to [EMAIL_ADDRESS]"}]},{"values":[{"integerValue":"0"},{"stringValue":"to c@example.com"}]},{"values":[{},{"stringValue":"d"}]}]` {
		t.Fatal(string(rows))
	}
	if summaries := reply["overview"].(object)["transformationSummaries"].(list); len(summaries) != 3 || summaries[0].(object)["recordSuppress"] == nil || summaries[2].(object)["field"].(object)["name"] != "mail" {
		t.Fatal(summaries)
	}
}

func TestTemplatesAndAccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s := start(t, path)
	const base = "projects/p/inspectTemplates"
	made := s.call(200, "POST", base, object{"templateId": "mail", "inspectTemplate": object{"displayName": "Mail", "inspectConfig": object{"infoTypes": names("EMAIL_ADDRESS"), "minLikelihood": "VERY_LIKELY"}}})
	if made["name"] != "projects/p/inspectTemplates/mail" || made["createTime"] != "2026-01-02T03:04:05Z" {
		t.Fatal(made)
	}
	s.refused(409, "already exists", "POST", "projects/p/locations/global/inspectTemplates", object{"templateId": "mail", "inspectTemplate": object{"inspectConfig": object{}}})
	s.refused(400, "PERSON_NAME", "POST", base, object{"inspectTemplate": object{"inspectConfig": object{"infoTypes": names("PERSON_NAME")}}})
	// Single fields of a request replace those of the template, repeated ones are added.
	send := object{"item": object{"value": "a@example.com 222-22-2222"}, "inspectTemplateName": base + "/mail", "inspectConfig": object{"infoTypes": names("US_SOCIAL_SECURITY_NUMBER"), "minLikelihood": "LIKELY"}}
	if all := s.call(200, "POST", "projects/p/content:inspect", send)["result"].(object)["findings"].(list); len(all) != 2 {
		t.Fatal(all)
	}
	changed := s.call(200, "PATCH", base+"/mail", object{"updateMask": "description,inspectConfig.minLikelihood", "inspectTemplate": object{"description": "d", "inspectConfig": object{"minLikelihood": "LIKELY"}}})
	if changed["displayName"] != "Mail" || changed["description"] != "d" || changed["inspectConfig"].(object)["minLikelihood"] != "LIKELY" || changed["inspectConfig"].(object)["infoTypes"] == nil {
		t.Fatal(changed)
	}
	s.refused(400, "updateMask", "PATCH", base+"/mail", object{"inspectTemplate": object{}})
	hidden := s.call(200, "POST", "projects/p/locations/us-east1/deidentifyTemplates", object{"deidentifyTemplate": object{"deidentifyConfig": redact("EMAIL_ADDRESS")}})
	s.refused(400, "does not store keys", "POST", "projects/p/deidentifyTemplates", object{"deidentifyTemplate": object{"deidentifyConfig": fields(deterministic(nil), "a")}})

	s.store.Close()
	s = start(t, path)
	reply := s.call(200, "POST", "projects/p/content:deidentify", object{"item": object{"value": "to a@example.com"}, "inspectTemplateName": base + "/mail", "deidentifyTemplateName": hidden["name"]})
	if reply["item"].(object)["value"] != "to " {
		t.Fatal(reply)
	}
	if all := s.call(200, "GET", "projects/p/locations/global/inspectTemplates?pageSize=5", nil)["inspectTemplates"].(list); len(all) != 1 || all[0].(object)["name"] != "projects/p/locations/global/inspectTemplates/mail" {
		t.Fatal(all)
	}
	s.call(200, "DELETE", base+"/mail", nil)
	s.refused(404, "does not exist", "GET", base+"/mail", nil)
	s.refused(404, "does not exist", "POST", "projects/p/content:inspect", send)
	s.refused(501, "not storage", "POST", "projects/p/dlpJobs", object{})
	s.refused(501, "does not serve", "GET", "projects/p/infoTypes", nil)
	s.refused(400, "one of value", "POST", "projects/p/content:inspect", object{"item": object{}})
	s.caller = "other"
	for _, path := range []string{"infoTypes", "locations/global/infoTypes", "projects/p/inspectTemplates", "projects/other/inspectTemplates"} {
		s.refused(403, "owner", "GET", path, nil)
	}
}
