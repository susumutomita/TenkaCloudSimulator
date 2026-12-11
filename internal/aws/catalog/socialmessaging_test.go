package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// smIn sends one End User Messaging Social request signed for a Region.
func (h *harness) smIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if m, ok := input.(map[string]any); ok && m == nil {
		input = nil
	}
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "social-messaging", region)
	return h.do(req)
}

func (h *harness) sm(method, path string, input any) reply {
	h.t.Helper()
	return h.smIn("us-east-1", method, path, input)
}

func smWant(t *testing.T, r reply, status int, code string) {
	t.Helper()
	if r.status != status || code != "" && r.code() != code {
		t.Fatalf("wanted %d %s, got %d %s: %.600s", status, code, r.status, r.code(), r.raw)
	}
}

func smFixture(nn int) map[string]any {
	return map[string]any{"signupCallback": map[string]any{"accessToken": fmt.Sprintf("tcsim-local-whatsapp-signup-%02d", nn)}}
}

type smSignup struct {
	token, waba, phone, meta string
	detail                   map[string]any
}

func (h *harness) smSignupIn(region string, nn int) smSignup {
	h.t.Helper()
	r := h.smIn(region, "POST", "/v1/whatsapp/signup", smFixture(nn))
	smWant(h.t, r, 200, "")
	res := r.body["signupCallbackResult"].(map[string]any)
	var s smSignup
	s.token = res["associateInProgressToken"].(string)
	for meta, v := range res["linkedAccountsWithIncompleteSetup"].(map[string]any) {
		acct := v.(map[string]any)
		s.meta, s.waba = meta, acct["wabaId"].(string)
		s.detail = acct["unregisteredWhatsAppPhoneNumbers"].([]any)[0].(map[string]any)
		s.phone = s.detail["phoneNumberId"].(string)
	}
	return s
}

func smFinal(s smSignup, extra map[string]any) map[string]any {
	phone := map[string]any{"id": s.phone, "twoFactorPin": "123456"}
	final := map[string]any{"associateInProgressToken": s.token, "phoneNumbers": []any{phone}}
	for k, v := range extra {
		switch k {
		case "phone":
			for pk, pv := range v.(map[string]any) {
				phone[pk] = pv
			}
		default:
			final[k] = v
		}
	}
	return map[string]any{"setupFinalization": final}
}

// smLinkIn signs up and finalizes one fixture in a Region and returns the WABA id.
func (h *harness) smLinkIn(region string, nn int) smSignup {
	h.t.Helper()
	s := h.smSignupIn(region, nn)
	smWant(h.t, h.smIn(region, "POST", "/v1/whatsapp/signup", smFinal(s, nil)), 200, "")
	return s
}

func smState(t *testing.T, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	for _, table := range []string{"aws_social_signups", "aws_social_wabas", "aws_social_phones"} {
		rows, err := db.Query("SELECT * FROM " + table + " ORDER BY 1,2")
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintln(&b, table, vals)
		}
		rows.Close()
	}
	return b.String()
}

func smGet(id string) string { return "/v1/whatsapp/waba/details?id=" + url.QueryEscape(id) }
func smPhoneGet(id string) string {
	return "/v1/whatsapp/waba/phone/details?id=" + url.QueryEscape(id)
}
func smTagsGet(arn string) string { return "/v1/tags/list?resourceArn=" + url.QueryEscape(arn) }

func TestSocialMessagingSignupFinalizeReadAndDisassociate(t *testing.T) {
	h := newHarness(t, socialMessaging)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123e6, time.UTC)
	r := h.sm("POST", "/v1/whatsapp/signup", smFixture(42))
	smWant(t, r, 200, "")
	if r.body["statusCode"] != json.Number("200") {
		t.Fatal(r.raw)
	}
	s := h.smSignupIn("us-east-1", 7)
	if !strings.HasPrefix(s.meta, "local-waba-") || !strings.HasPrefix(s.waba, "waba-") || len(s.waba) != 37 || len(s.token) == 0 || len(s.token) > 50 {
		t.Fatal(s)
	}
	if s.detail["phoneNumber"] != "+12065550107" || s.detail["displayPhoneNumber"] != "+1 206-555-0107" || s.detail["qualityRating"] != "" || s.detail["displayPhoneNumberName"] != "" ||
		!strings.HasPrefix(s.detail["metaPhoneNumberId"].(string), "local-phone-") || s.detail["arn"] != "arn:aws:social-messaging:us-east-1:000000000000:phone-number-id/"+strings.TrimPrefix(s.phone, "phone-number-id-") {
		t.Fatal(s.detail)
	}
	// Nothing is linked before finalization.
	if got := h.sm("GET", "/v1/whatsapp/waba/list", nil); len(got.body["linkedAccounts"].([]any)) != 0 {
		t.Fatal(got.raw)
	}
	smWant(t, h.sm("GET", smGet(s.waba), nil), 404, "ResourceNotFoundException")
	final := smFinal(s, map[string]any{
		"phone": map[string]any{"dataLocalizationRegion": "JP", "tags": []any{map[string]any{"key": "line", "value": "support"}}},
		"waba": map[string]any{"id": s.waba, "tags": []any{map[string]any{"key": "team", "value": "a"}},
			"eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sns:us-east-1:000000000000:events", "roleArn": "arn:aws:iam::000000000000:role/social"}}},
	})
	r = h.sm("POST", "/v1/whatsapp/signup", final)
	smWant(t, r, 200, "")
	if r.body["statusCode"] != json.Number("200") || r.body["signupCallbackResult"] != nil {
		t.Fatal(r.raw)
	}
	if strings.Contains(smState(t, h.db), "123456") {
		t.Fatal("the two-step verification PIN was stored")
	}
	acct := h.sm("GET", smGet(s.waba), nil).body["account"].(map[string]any)
	if acct["registrationStatus"] != "COMPLETE" || acct["wabaId"] != s.meta || acct["wabaName"] != "" || acct["id"] != s.waba ||
		acct["linkDate"] != json.Number("1793966400.123") {
		t.Fatal(acct)
	}
	dest := acct["eventDestinations"].([]any)
	if len(dest) != 1 || dest[0].(map[string]any)["roleArn"] != "arn:aws:iam::000000000000:role/social" {
		t.Fatal(dest)
	}
	phones := acct["phoneNumbers"].([]any)
	if len(phones) != 1 || phones[0].(map[string]any)["dataLocalizationRegion"] != "JP" || phones[0].(map[string]any)["phoneNumberId"] != s.phone {
		t.Fatal(phones)
	}
	wabaARN := acct["arn"].(string)
	if byARN := h.sm("GET", smGet(wabaARN), nil); byARN.body["account"].(map[string]any)["id"] != s.waba {
		t.Fatal(byARN.raw)
	}
	p := h.sm("GET", smPhoneGet(s.phone), nil)
	smWant(t, p, 200, "")
	if p.body["linkedWhatsAppBusinessAccountId"] != s.waba || p.body["phoneNumber"].(map[string]any)["phoneNumber"] != "+12065550107" {
		t.Fatal(p.raw)
	}
	phoneARN := p.body["phoneNumber"].(map[string]any)["arn"].(string)
	smWant(t, h.sm("GET", smPhoneGet(phoneARN), nil), 200, "")
	list := h.sm("GET", "/v1/whatsapp/waba/list", nil).body["linkedAccounts"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["arn"] != wabaARN || list[0].(map[string]any)["phoneNumbers"] != nil {
		t.Fatal(list)
	}
	tags := func(arn string) string {
		raw, _ := json.Marshal(h.sm("GET", smTagsGet(arn), nil).body["tags"])
		return string(raw)
	}
	if tags(wabaARN) != `[{"key":"team","value":"a"}]` || tags(phoneARN) != `[{"key":"line","value":"support"}]` {
		t.Fatal(tags(wabaARN), tags(phoneARN))
	}
	r = h.sm("POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": wabaARN, "tags": []any{map[string]any{"key": "team", "value": "b"}, map[string]any{"key": "cost", "value": ""}}})
	smWant(t, r, 200, "")
	if r.body["statusCode"] != json.Number("200") || tags(wabaARN) != `[{"key":"cost","value":""},{"key":"team","value":"b"}]` {
		t.Fatal(r.raw, tags(wabaARN))
	}
	smWant(t, h.sm("POST", "/v1/tags/untag-resource", map[string]any{"resourceArn": wabaARN, "tagKeys": []any{"team", "absent"}}), 200, "")
	if tags(wabaARN) != `[{"key":"cost","value":""}]` {
		t.Fatal(tags(wabaARN))
	}
	connect := map[string]any{"id": s.waba, "eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:connect:us-east-1:000000000000:instance/0b1c2d3e"}}}
	smWant(t, h.sm("PUT", "/v1/whatsapp/waba/eventdestinations", connect), 200, "")
	dest = h.sm("GET", smGet(s.waba), nil).body["account"].(map[string]any)["eventDestinations"].([]any)
	if len(dest) != 1 || dest[0].(map[string]any)["eventDestinationArn"] != "arn:aws:connect:us-east-1:000000000000:instance/0b1c2d3e" || dest[0].(map[string]any)["roleArn"] != nil {
		t.Fatal(dest)
	}
	smWant(t, h.sm("PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": wabaARN, "eventDestinations": []any{}}), 200, "")
	if dest := h.sm("GET", smGet(s.waba), nil).body["account"].(map[string]any)["eventDestinations"].([]any); len(dest) != 0 {
		t.Fatal(dest)
	}
	smWant(t, h.sm("DELETE", "/v1/whatsapp/waba/disassociate?id="+s.waba, nil), 200, "")
	smWant(t, h.sm("GET", smGet(s.waba), nil), 404, "ResourceNotFoundException")
	smWant(t, h.sm("GET", smPhoneGet(s.phone), nil), 404, "ResourceNotFoundException")
	smWant(t, h.sm("GET", smTagsGet(phoneARN), nil), 400, "InvalidParametersException")
	smWant(t, h.sm("DELETE", "/v1/whatsapp/waba/disassociate?id="+s.waba, nil), 404, "ResourceNotFoundException")
	var phonesLeft int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_social_phones").Scan(&phonesLeft); err != nil || phonesLeft != 0 {
		t.Fatal(phonesLeft, err)
	}
	// The number can be linked again once released.
	h.smLinkIn("us-east-1", 7)
}

func TestSocialMessagingRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, socialMessaging)
	linked := h.smLinkIn("us-east-1", 1)
	s := h.smSignupIn("us-east-1", 2)
	other := h.smSignupIn("us-east-1", 3)
	manyTags := []any{}
	for i := 0; i < 51; i++ {
		manyTags = append(manyTags, map[string]any{"key": fmt.Sprintf("k%d", i)})
	}
	cases := []struct {
		name   string
		input  map[string]any
		status int
		code   string
	}{
		{"real meta token", map[string]any{"signupCallback": map[string]any{"accessToken": "EAAG-real-looking"}}, 400, "InvalidParametersException"},
		{"three digit fixture", map[string]any{"signupCallback": map[string]any{"accessToken": "tcsim-local-whatsapp-signup-100"}}, 400, "InvalidParametersException"},
		{"one digit fixture", map[string]any{"signupCallback": map[string]any{"accessToken": "tcsim-local-whatsapp-signup-1"}}, 400, "InvalidParametersException"},
		{"callback url", map[string]any{"signupCallback": map[string]any{"accessToken": "tcsim-local-whatsapp-signup-04", "callbackUrl": "https://example.test/cb"}}, 400, "InvalidParametersException"},
		{"linked number", smFixture(1), 400, "InvalidParametersException"},
		{"neither", map[string]any{}, 400, "InvalidParametersException"},
		{"both", map[string]any{"signupCallback": map[string]any{"accessToken": "tcsim-local-whatsapp-signup-05"}, "setupFinalization": smFinal(s, nil)["setupFinalization"]}, 400, "InvalidParametersException"},
		{"parent", smFinal(s, map[string]any{"phoneNumberParent": linked.waba}), 400, "InvalidParametersException"},
		{"two phones", map[string]any{"setupFinalization": map[string]any{"associateInProgressToken": s.token, "phoneNumbers": []any{map[string]any{"id": s.phone, "twoFactorPin": "1"}, map[string]any{"id": other.phone, "twoFactorPin": "1"}}}}, 400, "InvalidParametersException"},
		{"no phones", map[string]any{"setupFinalization": map[string]any{"associateInProgressToken": s.token, "phoneNumbers": []any{}}}, 400, "InvalidParametersException"},
		{"other phone", smFinal(s, map[string]any{"phone": map[string]any{"id": other.phone}}), 400, "InvalidParametersException"},
		{"other waba", smFinal(s, map[string]any{"waba": map[string]any{"id": other.waba}}), 400, "InvalidParametersException"},
		{"unknown token", smFinal(smSignup{token: "missing", phone: s.phone}, nil), 400, "InvalidParametersException"},
		{"pin too long", smFinal(s, map[string]any{"phone": map[string]any{"twoFactorPin": "1234567"}}), 400, "ValidationException"},
		{"undocumented country", smFinal(s, map[string]any{"phone": map[string]any{"dataLocalizationRegion": "US"}}), 400, "ValidationException"},
		{"repeated tag", smFinal(s, map[string]any{"waba": map[string]any{"tags": []any{map[string]any{"key": "a"}, map[string]any{"key": "a"}}}}), 400, "ValidationException"},
		{"repeated phone tag", smFinal(s, map[string]any{"phone": map[string]any{"tags": []any{map[string]any{"key": "a"}, map[string]any{"key": "a"}}}}), 400, "ValidationException"},
		{"too many tags", smFinal(s, map[string]any{"waba": map[string]any{"tags": manyTags}}), 400, "ValidationException"},
		{"queue destination", smFinal(s, map[string]any{"waba": map[string]any{"eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sqs:us-east-1:000000000000:q"}}}}), 400, "InvalidParametersException"},
		{"fifo topic destination", smFinal(s, map[string]any{"waba": map[string]any{"eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sns:us-east-1:000000000000:events.fifo"}}}}), 400, "InvalidParametersException"},
		{"reserved waba tag", smFinal(s, map[string]any{"waba": map[string]any{"tags": []any{map[string]any{"key": "aws:foo"}}}}), 400, "ValidationException"},
		{"reserved phone tag", smFinal(s, map[string]any{"phone": map[string]any{"tags": []any{map[string]any{"key": "AWS:Foo"}}}}), 400, "ValidationException"},
		{"two destinations", smFinal(s, map[string]any{"waba": map[string]any{"eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sns:us-east-1:000000000000:a"}, map[string]any{"eventDestinationArn": "arn:aws:sns:us-east-1:000000000000:b"}}}}), 400, "ValidationException"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := smState(t, h.db)
			smWant(t, h.sm("POST", "/v1/whatsapp/signup", c.input), c.status, c.code)
			if smState(t, h.db) != before {
				t.Fatal("a refused call changed state")
			}
		})
	}
	// Put and tag refusals.
	wabaARN := "arn:aws:social-messaging:us-east-1:000000000000:waba/" + strings.TrimPrefix(linked.waba, "waba-")
	for name, c := range map[string]struct {
		method, path string
		input        map[string]any
		code         string
	}{
		"sqs destination":    {"PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": linked.waba, "eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sqs:us-east-1:000000000000:q"}}}, "InvalidParametersException"},
		"topic name space":   {"PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": linked.waba, "eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sns:us-east-1:000000000000:a b"}}}, "InvalidParametersException"},
		"unknown waba put":   {"PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": "waba-0123456789abcdef0123456789abcdef", "eventDestinations": []any{}}, "InvalidParametersException"},
		"malformed waba put": {"PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": "waba-zz", "eventDestinations": []any{}}, "InvalidParametersException"},
		"tag unknown arn":    {"POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": "arn:aws:social-messaging:us-east-1:000000000000:waba/0123456789abcdef0123456789abcdef", "tags": []any{map[string]any{"key": "a"}}}, "InvalidParametersException"},
		"tag other service":  {"POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": "arn:aws:sns:us-east-1:000000000000:a", "tags": []any{map[string]any{"key": "a"}}}, "InvalidParametersException"},
		"tag other account":  {"POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": strings.Replace(wabaARN, "000000000000", "111111111111", 1), "tags": []any{map[string]any{"key": "a"}}}, "InvalidParametersException"},
		"fifo topic":         {"PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": linked.waba, "eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sns:us-east-1:000000000000:events.fifo"}}}, "InvalidParametersException"},
		"tag reserved key":   {"POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": wabaARN, "tags": []any{map[string]any{"key": "aws:bar"}}}, "ValidationException"},
		"tag reserved upper": {"POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": wabaARN, "tags": []any{map[string]any{"key": "Aws:Bar"}}}, "ValidationException"},
		"put empty waba id":  {"PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": "waba-", "eventDestinations": []any{}}, "ValidationException"},
		"tag repeated key":   {"POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": wabaARN, "tags": []any{map[string]any{"key": "a"}, map[string]any{"key": "a", "value": "b"}}}, "ValidationException"},
		"tag over limit":     {"POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": wabaARN, "tags": manyTags}, "ValidationException"},
		"untag unknown":      {"POST", "/v1/tags/untag-resource", map[string]any{"resourceArn": wabaARN + "0", "tagKeys": []any{"a"}}, "InvalidParametersException"},
	} {
		t.Run(name, func(t *testing.T) {
			before := smState(t, h.db)
			smWant(t, h.sm(c.method, c.path, c.input), 400, c.code)
			if smState(t, h.db) != before {
				t.Fatal("a refused call changed state")
			}
		})
	}
	smWant(t, h.sm("GET", smGet("waba-not-hex"), nil), 404, "ResourceNotFoundException")
	smWant(t, h.sm("GET", smGet("arn:aws:social-messaging:us-east-1:111111111111:waba/"+strings.TrimPrefix(linked.waba, "waba-")), nil), 404, "ResourceNotFoundException")
	smWant(t, h.sm("GET", smPhoneGet("phone-number-id-"), nil), 400, "ValidationException")
	smWant(t, h.sm("GET", smGet("waba"), nil), 400, "ValidationException")
	smWant(t, h.sm("GET", smGet("waba-"), nil), 400, "ValidationException")
	smWant(t, h.sm("DELETE", "/v1/whatsapp/waba/disassociate?id=waba-", nil), 400, "ValidationException")
	// A tag key that only contains aws: later in the key is an ordinary key.
	smWant(t, h.sm("POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": wabaARN, "tags": []any{map[string]any{"key": "team:aws:a"}}}), 200, "")
	// Only the aws: prefix is reserved: a key that starts with aws but not
	// with aws: is ordinary. A space before aws: or before the colon is not
	// the reserved prefix either (no AWS source either way; documented as
	// unverified).
	for _, key := range []string{"aws", "awsx", "aws-foo", "x:aws:y", " aws:z", "aws :z"} {
		smWant(t, h.sm("POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": wabaARN, "tags": []any{map[string]any{"key": key, "value": "v"}}}), 200, "")
	}
	r := h.sm("GET", smTagsGet(wabaARN), nil)
	for _, key := range []string{"aws", "awsx", "aws-foo", "x:aws:y", " aws:z", "aws :z"} {
		if !strings.Contains(r.raw, `"key":"`+key+`"`) {
			t.Fatalf("tag %q was not stored: %s", key, r.raw)
		}
	}
}

func TestSocialMessagingSignupTokensAreSingleUseAndExpire(t *testing.T) {
	h := newHarness(t, socialMessaging)
	s := h.smSignupIn("us-east-1", 10)
	twin := h.smSignupIn("us-east-1", 10)
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(s, nil)), 200, "")
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(s, nil)), 400, "InvalidParametersException")
	// A second pending signup for the same fixture number cannot link it twice.
	before := smState(t, h.db)
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(twin, nil)), 400, "InvalidParametersException")
	if smState(t, h.db) != before {
		t.Fatal("a refused finalization changed state")
	}
	late := h.smSignupIn("us-east-1", 11)
	h.now = h.now.Add(time.Hour - time.Millisecond)
	almost := h.smSignupIn("us-east-1", 12)
	h.now = h.now.Add(time.Millisecond)
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(late, nil)), 400, "InvalidParametersException")
	// Well past several lifetimes the newer token is also expired.
	h.now = h.now.Add(3 * time.Hour)
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(almost, nil)), 400, "InvalidParametersException")
	// A new signup purges expired rows.
	fresh := h.smSignupIn("us-east-1", 13)
	var pending int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_social_signups").Scan(&pending); err != nil || pending != 1 {
		t.Fatal(pending, err)
	}
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(fresh, nil)), 200, "")
}

func TestSocialMessagingPendingSignupLimit(t *testing.T) {
	h := newHarness(t, socialMessaging)
	for i := 0; i < smPendingLimit; i++ {
		h.smSignupIn("us-east-1", i)
	}
	before := smState(t, h.db)
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFixture(99)), 400, "LimitExceededException")
	if smState(t, h.db) != before {
		t.Fatal("refused signup changed state")
	}
	// Another Region keeps its own budget.
	h.smSignupIn("ap-northeast-1", 99)
	h.now = h.now.Add(time.Hour)
	h.smSignupIn("us-east-1", 99)
}

func TestSocialMessagingWABAQuotaAndPagination(t *testing.T) {
	h := newHarness(t, socialMessaging)
	var ids []string
	for i := 0; i < smWABAQuota; i++ {
		h.now = h.now.Add(time.Second)
		ids = append(ids, h.smLinkIn("us-east-1", i).waba)
	}
	extra := h.smSignupIn("us-east-1", 50)
	before := smState(t, h.db)
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(extra, nil)), 400, "LimitExceededException")
	if smState(t, h.db) != before {
		t.Fatal("refused finalization changed state")
	}
	var seen []string
	token := ""
	pages := 0
	for {
		path := "/v1/whatsapp/waba/list?maxResults=10"
		if token != "" {
			path += "&nextToken=" + url.QueryEscape(token)
		}
		r := h.sm("GET", path, nil)
		smWant(t, r, 200, "")
		pages++
		for _, a := range r.body["linkedAccounts"].([]any) {
			seen = append(seen, a.(map[string]any)["id"].(string))
		}
		next, ok := r.body["nextToken"].(string)
		if !ok {
			break
		}
		token = next
	}
	if pages != 3 || strings.Join(seen, ",") != strings.Join(ids, ",") {
		t.Fatal(pages, seen)
	}
	all := h.sm("GET", "/v1/whatsapp/waba/list", nil)
	if len(all.body["linkedAccounts"].([]any)) != 25 || all.body["nextToken"] != nil {
		t.Fatal(all.raw)
	}
	first := h.sm("GET", "/v1/whatsapp/waba/list?maxResults=1", nil).body["nextToken"].(string)
	for _, bad := range []string{first + "0", "1.2.3", strings.Replace(first, ".", ".0", 1), "x" + first, "-1." + strings.SplitN(first, ".", 2)[1]} {
		smWant(t, h.sm("GET", "/v1/whatsapp/waba/list?nextToken="+url.QueryEscape(bad), nil), 400, "ValidationException")
	}
	smWant(t, h.smIn("ap-northeast-1", "GET", "/v1/whatsapp/waba/list?nextToken="+url.QueryEscape(first), nil), 400, "ValidationException")
	smWant(t, h.sm("GET", "/v1/whatsapp/waba/list?maxResults=0", nil), 400, "")
	smWant(t, h.sm("GET", "/v1/whatsapp/waba/list?maxResults=101", nil), 400, "")
	// Disassociating one frees a quota slot.
	smWant(t, h.sm("DELETE", "/v1/whatsapp/waba/disassociate?id="+ids[3], nil), 200, "")
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(extra, nil)), 200, "")
}

func TestSocialMessagingRegionsAreIsolated(t *testing.T) {
	h := newHarness(t, socialMessaging)
	east := h.smLinkIn("us-east-1", 5)
	smWant(t, h.smIn("ap-northeast-1", "GET", smGet(east.waba), nil), 404, "ResourceNotFoundException")
	smWant(t, h.smIn("ap-northeast-1", "GET", smPhoneGet(east.phone), nil), 404, "ResourceNotFoundException")
	smWant(t, h.smIn("ap-northeast-1", "DELETE", "/v1/whatsapp/waba/disassociate?id="+east.waba, nil), 404, "ResourceNotFoundException")
	eastARN := "arn:aws:social-messaging:us-east-1:000000000000:waba/" + strings.TrimPrefix(east.waba, "waba-")
	smWant(t, h.smIn("ap-northeast-1", "GET", smTagsGet(eastARN), nil), 400, "InvalidParametersException")
	smWant(t, h.smIn("ap-northeast-1", "GET", smGet(eastARN), nil), 404, "ResourceNotFoundException")
	if l := h.smIn("ap-northeast-1", "GET", "/v1/whatsapp/waba/list", nil); len(l.body["linkedAccounts"].([]any)) != 0 {
		t.Fatal(l.raw)
	}
	// A signup token is bound to its Region.
	pending := h.smSignupIn("us-east-1", 6)
	smWant(t, h.smIn("ap-northeast-1", "POST", "/v1/whatsapp/signup", smFinal(pending, nil)), 400, "InvalidParametersException")
	// The same fictional number may be linked once per Region.
	west := h.smLinkIn("ap-northeast-1", 5)
	if west.waba == east.waba {
		t.Fatal("ids repeated")
	}
	smWant(t, h.sm("GET", smGet(east.waba), nil), 200, "")
	if l := h.sm("GET", "/v1/whatsapp/waba/list", nil); len(l.body["linkedAccounts"].([]any)) != 1 {
		t.Fatal(l.raw)
	}
}

func TestSocialMessagingAuthorization(t *testing.T) {
	h := newHarness(t, socialMessaging)
	linked := h.smLinkIn("us-east-1", 1)
	wabaARN := "arn:aws:social-messaging:us-east-1:000000000000:waba/" + strings.TrimPrefix(linked.waba, "waba-")
	phoneARN := "arn:aws:social-messaging:us-east-1:000000000000:phone-number-id/" + strings.TrimPrefix(linked.phone, "phone-number-id-")
	role := "arn:aws:iam::000000000000:role/social"
	// decisions returns implicit or explicit denials for chosen action/resource pairs.
	decisions := map[string]string{}
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		h.policy.authorize(ctx, principal, action, resource)
		if d, ok := decisions[action+" "+resource]; ok {
			return d, nil
		}
		if d, ok := decisions[action]; ok {
			return d, nil
		}
		return "allowed", nil
	}
	pending := h.smSignupIn("us-east-1", 2)
	tagged := smFinal(pending, map[string]any{"waba": map[string]any{"tags": []any{map[string]any{"key": "a"}}}})
	phoneTagged := smFinal(pending, map[string]any{"phone": map[string]any{"tags": []any{map[string]any{"key": "a"}}}})
	withRole := smFinal(pending, map[string]any{"waba": map[string]any{"eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sns:us-east-1:000000000000:t", "roleArn": role}}}})
	pendingWABA := "arn:aws:social-messaging:us-east-1:000000000000:waba/" + strings.TrimPrefix(pending.waba, "waba-")
	pendingPhone := "arn:aws:social-messaging:us-east-1:000000000000:phone-number-id/" + strings.TrimPrefix(pending.phone, "phone-number-id-")
	cases := []struct {
		name, deny, method, path string
		input                    map[string]any
	}{
		{"signup", "social-messaging:AssociateWhatsAppBusinessAccount *", "POST", "/v1/whatsapp/signup", smFixture(3)},
		{"finalize", "social-messaging:AssociateWhatsAppBusinessAccount *", "POST", "/v1/whatsapp/signup", smFinal(pending, nil)},
		{"finalize waba tags", "social-messaging:TagResource " + pendingWABA, "POST", "/v1/whatsapp/signup", tagged},
		{"finalize phone tags", "social-messaging:TagResource " + pendingPhone, "POST", "/v1/whatsapp/signup", phoneTagged},
		{"finalize pass role", "iam:PassRole " + role, "POST", "/v1/whatsapp/signup", withRole},
		{"list", "social-messaging:ListLinkedWhatsAppBusinessAccounts *", "GET", "/v1/whatsapp/waba/list", nil},
		{"get", "social-messaging:GetLinkedWhatsAppBusinessAccount " + wabaARN, "GET", smGet(linked.waba), nil},
		{"get missing", "social-messaging:GetLinkedWhatsAppBusinessAccount arn:aws:social-messaging:us-east-1:000000000000:waba/0123456789abcdef0123456789abcdef", "GET", smGet("waba-0123456789abcdef0123456789abcdef"), nil},
		{"phone", "social-messaging:GetLinkedWhatsAppBusinessAccountPhoneNumber " + phoneARN, "GET", smPhoneGet(linked.phone), nil},
		{"disassociate", "social-messaging:DisassociateWhatsAppBusinessAccount " + wabaARN, "DELETE", "/v1/whatsapp/waba/disassociate?id=" + linked.waba, nil},
		{"put", "social-messaging:PutWhatsAppBusinessAccountEventDestinations " + wabaARN, "PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": linked.waba, "eventDestinations": []any{}}},
		{"put pass role", "iam:PassRole " + role, "PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": linked.waba, "eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sns:us-east-1:000000000000:t", "roleArn": role}}}},
		{"tag", "social-messaging:TagResource " + phoneARN, "POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": phoneARN, "tags": []any{map[string]any{"key": "a"}}}},
		{"untag", "social-messaging:UntagResource " + wabaARN, "POST", "/v1/tags/untag-resource", map[string]any{"resourceArn": wabaARN, "tagKeys": []any{"a"}}},
		{"list tags", "social-messaging:ListTagsForResource " + wabaARN, "GET", smTagsGet(wabaARN), nil},
		{"tag missing", "social-messaging:TagResource arn:aws:sns:us-east-1:000000000000:a", "POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": "arn:aws:sns:us-east-1:000000000000:a", "tags": []any{map[string]any{"key": "a"}}}},
	}
	for _, c := range cases {
		for _, decision := range []string{"explicit-deny", "implicitDeny"} {
			t.Run(c.name+" "+decision, func(t *testing.T) {
				decisions[c.deny] = decision
				defer delete(decisions, c.deny)
				before := smState(t, h.db)
				smWant(t, h.sm(c.method, c.path, c.input), 403, "AccessDeniedException")
				if smState(t, h.db) != before {
					t.Fatal("a denied call changed state")
				}
			})
		}
	}
	// With every action allowed the role and tag checks are recorded and pass.
	h.policy.calls = nil
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(pending, map[string]any{
		"waba":  map[string]any{"tags": []any{map[string]any{"key": "a"}}, "eventDestinations": []any{map[string]any{"eventDestinationArn": "arn:aws:sns:us-east-1:000000000000:t", "roleArn": role}}},
		"phone": map[string]any{"tags": []any{map[string]any{"key": "b"}}},
	})), 200, "")
	want := []string{"simulator-admin social-messaging:AssociateWhatsAppBusinessAccount *", "simulator-admin social-messaging:TagResource " + pendingWABA, "simulator-admin social-messaging:TagResource " + pendingPhone, "simulator-admin iam:PassRole " + role}
	if strings.Join(h.policy.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls %q", h.policy.calls)
	}
	// A finalization without tags or roles checks only the association action.
	untagged := h.smSignupIn("us-east-1", 4)
	h.policy.calls = nil
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(untagged, nil)), 200, "")
	if len(h.policy.calls) != 1 {
		t.Fatalf("calls %q", h.policy.calls)
	}
}

func TestSocialMessagingFinalizationRechecksTheSignupItRead(t *testing.T) {
	h := newHarness(t, socialMessaging)
	pending := h.smSignupIn("us-east-1", 8)
	pendingWABA := "arn:aws:social-messaging:us-east-1:000000000000:waba/" + strings.TrimPrefix(pending.waba, "waba-")
	swapped := false
	h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "social-messaging:TagResource" && !swapped {
			swapped = true
			// Replace the signup row behind the token with another WABA id.
			if _, err := h.db.Exec("UPDATE aws_social_signups SET waba_id='ffffffffffffffffffffffffffffffff' WHERE token=?", pending.token); err != nil {
				t.Error(err)
			}
		}
		return "allowed", nil
	}
	_ = pendingWABA
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(pending, map[string]any{"waba": map[string]any{"tags": []any{map[string]any{"key": "a"}}}})), 400, "InvalidParametersException")
	var linked int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_social_wabas").Scan(&linked); err != nil || linked != 0 || !swapped {
		t.Fatal(linked, err, swapped)
	}
}

func TestSocialMessagingConcurrentWritesNeverFail(t *testing.T) {
	h := newHarness(t, socialMessaging)
	linked := h.smLinkIn("us-east-1", 1)
	wabaARN := "arn:aws:social-messaging:us-east-1:000000000000:waba/" + strings.TrimPrefix(linked.waba, "waba-")
	pending := h.smSignupIn("us-east-1", 2)
	var wg sync.WaitGroup
	var mu sync.Mutex
	statuses := map[int]int{}
	for i := 0; i < 16; i++ {
		wg.Add(3)
		go func(i int) {
			defer wg.Done()
			r := h.sm("POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": wabaARN, "tags": []any{map[string]any{"key": fmt.Sprintf("k%d", i)}}})
			mu.Lock()
			statuses[r.status]++
			mu.Unlock()
		}(i)
		go func() {
			defer wg.Done()
			r := h.sm("POST", "/v1/whatsapp/signup", smFinal(pending, nil))
			mu.Lock()
			statuses[r.status*10]++
			mu.Unlock()
		}()
		go func(i int) {
			defer wg.Done()
			r := h.sm("PUT", "/v1/whatsapp/waba/eventdestinations", map[string]any{"id": linked.waba, "eventDestinations": []any{map[string]any{"eventDestinationArn": fmt.Sprintf("arn:aws:sns:us-east-1:000000000000:t%d", i)}}})
			mu.Lock()
			statuses[r.status]++
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	if statuses[200] != 32 || statuses[2000] != 1 || statuses[4000] != 15 {
		t.Fatal(statuses)
	}
	var tags string
	if err := h.db.QueryRow("SELECT tags FROM aws_social_wabas WHERE id=?", strings.TrimPrefix(linked.waba, "waba-")).Scan(&tags); err != nil || strings.Count(tags, `"k`) != 16 {
		t.Fatal(tags, err)
	}
}

func TestSocialMessagingStateSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	open := func() (*harness, *core.Store) {
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		h := &harness{t: t, db: store.Database(), policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
		h.engine, err = New(store.Database(), Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{socialMessaging})
		if err != nil {
			t.Fatal(err)
		}
		return h, store
	}
	h, store := open()
	a := h.smLinkIn("us-east-1", 1)
	h.now = h.now.Add(time.Second)
	h.smLinkIn("us-east-1", 2)
	pending := h.smSignupIn("us-east-1", 3)
	token := h.sm("GET", "/v1/whatsapp/waba/list?maxResults=1", nil).body["nextToken"].(string)
	before := h.sm("GET", smGet(a.waba), nil).raw
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	h, store = open()
	defer store.Close()
	if after := h.sm("GET", smGet(a.waba), nil).raw; after != before {
		t.Fatal(before, after)
	}
	// Page tokens are signed with a per-process key.
	smWant(t, h.sm("GET", "/v1/whatsapp/waba/list?nextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
	smWant(t, h.sm("POST", "/v1/whatsapp/signup", smFinal(pending, nil)), 200, "")
	if l := h.sm("GET", "/v1/whatsapp/waba/list", nil); len(l.body["linkedAccounts"].([]any)) != 3 {
		t.Fatal(l.raw)
	}
}

func TestSocialMessagingUnboundOperationsAnswer501(t *testing.T) {
	h := newHarness(t, socialMessaging)
	for _, c := range [][2]string{{"POST", "/v1/whatsapp/send"}, {"GET", "/v1/whatsapp/template/list?id=waba-1"}, {"POST", "/v1/whatsapp/media"}, {"POST", "/v1/whatsapp/template/library"}} {
		r := h.sm(c[0], c[1], map[string]any{})
		smWant(t, r, 501, "UnknownOperationException")
	}
}

func TestSocialMessagingDamagedRowsFailWithoutChange(t *testing.T) {
	h := newHarness(t, socialMessaging)
	a := h.smLinkIn("us-east-1", 1)
	id := strings.TrimPrefix(a.waba, "waba-")
	for _, damage := range []string{
		"UPDATE aws_social_wabas SET destinations='[{},{}]' WHERE id='" + id + "'",
		"UPDATE aws_social_wabas SET destinations='null' WHERE id='" + id + "'",
		"UPDATE aws_social_wabas SET tags='[]' WHERE id='" + id + "'",
		"UPDATE aws_social_phones SET tags='x' WHERE waba='" + id + "'",
	} {
		t.Run(damage, func(t *testing.T) {
			if _, err := h.db.Exec(damage); err != nil {
				t.Fatal(err)
			}
			before := smState(t, h.db)
			if r := h.sm("GET", smGet(a.waba), nil); r.status != 500 {
				t.Fatal(r.raw)
			}
			if smState(t, h.db) != before {
				t.Fatal("a failed read changed state")
			}
			if _, err := h.db.Exec("UPDATE aws_social_wabas SET destinations='[]', tags='{}'; UPDATE aws_social_phones SET tags='{}'"); err != nil {
				t.Fatal(err)
			}
		})
	}
	if _, err := h.db.Exec("UPDATE aws_social_wabas SET destinations='x'"); err != nil {
		t.Fatal(err)
	}
	if r := h.sm("GET", "/v1/whatsapp/waba/list", nil); r.status != 500 {
		t.Fatal(r.raw)
	}
	if _, err := h.db.Exec("UPDATE aws_social_wabas SET destinations='[]', tags='x'"); err != nil {
		t.Fatal(err)
	}
	arn := "arn:aws:social-messaging:us-east-1:000000000000:waba/" + id
	before := smState(t, h.db)
	if r := h.sm("POST", "/v1/tags/tag-resource", map[string]any{"resourceArn": arn, "tags": []any{map[string]any{"key": "a"}}}); r.status != 500 {
		t.Fatal(r.raw)
	}
	if smState(t, h.db) != before {
		t.Fatal("a failed write changed state")
	}
}

func TestSocialMessagingFinalizationIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) }}, []*Service{socialMessaging})
		if err != nil {
			t.Fatal(err)
		}
		call := func(ctx context.Context, body any) (int, map[string]any) {
			raw, _ := json.Marshal(body)
			req := httptest.NewRequest("POST", "/v1/whatsapp/signup", bytes.NewReader(raw)).WithContext(ctx)
			sign(req, "social-messaging", "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			var out map[string]any
			_ = json.Unmarshal(recorder.Body.Bytes(), &out)
			return recorder.Code, out
		}
		status, out := call(context.Background(), smFixture(1))
		if status != 200 {
			t.Fatal(out)
		}
		res := out["signupCallbackResult"].(map[string]any)
		var s smSignup
		s.token = res["associateInProgressToken"].(string)
		for _, v := range res["linkedAccountsWithIncompleteSetup"].(map[string]any) {
			acct := v.(map[string]any)
			s.waba = acct["wabaId"].(string)
			s.phone = acct["unregisteredWhatsAppPhoneNumbers"].([]any)[0].(map[string]any)["phoneNumberId"].(string)
		}
		body := smFinal(s, map[string]any{"waba": map[string]any{"tags": []any{map[string]any{"key": "a"}}}})
		return func(ctx context.Context) error {
			if status, out := call(ctx, body); status != 200 {
				return fmt.Errorf("status %d: %v", status, out)
			}
			return nil
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}
