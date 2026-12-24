package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	hlAccount = "000000000000"
	hlOther   = "111111111111"
	// The harness clock is 2026-11-06T12:00:00Z.
	hlMaintenance = "arn:aws:health:us-east-1::event/EC2/AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED/AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED_ONE"
	hlOutage      = "arn:aws:health:ap-northeast-1::event/RDS/AWS_RDS_OPERATIONAL_ISSUE/AWS_RDS_OPERATIONAL_ISSUE_TWO"
	hlForeign     = "arn:aws:health:us-east-1::event/EC2/AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED/AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED_FOREIGN"
	hlBilling     = "arn:aws:health:us-east-1::event/BILLING/AWS_BILLING_NOTIFICATION/AWS_BILLING_NOTIFICATION_THREE"
)

// hlCatalogJSON is operator-supplied synthetic data written the way the
// documented file is.
func hlCatalogJSON() string {
	return `{
 "eventTypes": [
  {"service": "EC2", "code": "AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED", "category": "scheduledChange", "actionability": "ACTION_REQUIRED", "personas": ["OPERATIONS"]},
  {"service": "RDS", "code": "AWS_RDS_OPERATIONAL_ISSUE", "category": "issue", "actionability": "INFORMATIONAL", "personas": ["OPERATIONS", "SECURITY"]},
  {"service": "BILLING", "code": "AWS_BILLING_NOTIFICATION", "category": "accountNotification"}
 ],
 "events": [
  {"arn": "` + hlMaintenance + `", "availabilityZone": "us-east-1a",
   "startTime": "2026-11-10T00:00:00Z", "endTime": "2026-11-11T00:00:00Z", "lastUpdatedTime": "2026-11-01T00:00:00.250Z",
   "eventScopeCode": "ACCOUNT_SPECIFIC", "affectedAccounts": ["` + hlAccount + `", "` + hlOther + `"],
   "description": "Synthetic retirement", "metadata": {"deprecated_versions": "none"},
   "entities": [
    {"entityValue": "i-0aaaaaaaaaaaaaaa1", "awsAccountId": "` + hlAccount + `", "statusCode": "IMPAIRED", "lastUpdatedTime": "2026-11-01T00:00:00Z", "entityUrl": "https://example.invalid/i-1", "metadata": {"k": "v"}},
    {"entityValue": "i-0aaaaaaaaaaaaaaa2", "awsAccountId": "` + hlAccount + `", "statusCode": "UNIMPAIRED", "lastUpdatedTime": "2026-11-02T00:00:00Z"},
    {"entityValue": "i-0bbbbbbbbbbbbbbb1", "awsAccountId": "` + hlOther + `", "statusCode": "IMPAIRED", "lastUpdatedTime": "2026-11-01T00:00:00Z"}
   ]},
  {"arn": "` + hlOutage + `", "startTime": "2026-11-05T00:00:00Z", "endTime": "2026-11-06T06:00:00Z", "lastUpdatedTime": "2026-11-05T01:00:00Z",
   "eventScopeCode": "PUBLIC", "description": "Synthetic public issue",
   "entities": [{"entityValue": "UNKNOWN", "awsAccountId": "` + hlAccount + `", "statusCode": "UNKNOWN", "lastUpdatedTime": "2026-11-05T01:00:00Z"}]},
  {"arn": "` + hlForeign + `", "startTime": "2026-11-01T00:00:00Z", "lastUpdatedTime": "2026-11-01T00:00:00Z",
   "eventScopeCode": "ACCOUNT_SPECIFIC", "affectedAccounts": ["` + hlOther + `"],
   "entities": [{"entityValue": "i-0ccccccccccccccc1", "awsAccountId": "` + hlOther + `", "statusCode": "IMPAIRED", "lastUpdatedTime": "2026-11-01T00:00:00Z"}]},
  {"arn": "` + hlBilling + `", "startTime": "2026-11-02T00:00:00Z", "lastUpdatedTime": "2026-11-03T00:00:00Z",
   "eventScopeCode": "ACCOUNT_SPECIFIC", "affectedAccounts": ["` + hlAccount + `"]}
 ]
}`
}

func hlParse(t *testing.T, text string) *HealthEventsCatalog {
	t.Helper()
	c, err := ParseHealthEventsCatalog([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// hlRestart builds a new engine over the same database, as a process restart does.
func hlRestart(t *testing.T, h *harness, catalog *HealthEventsCatalog) {
	t.Helper()
	cfg := h.engine.cfg
	cfg.HealthEvents = catalog
	engine, err := New(h.db, cfg, []*Service{health})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

func hlHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, health)
	hlRestart(t, h, hlParse(t, hlCatalogJSON()))
	return h
}

func (h *harness) hl(op string, input map[string]any) reply {
	h.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	return h.json1("health", op, input)
}

func hlARNs(t *testing.T, r reply, member, key string) []string {
	t.Helper()
	expect(t, r, 200, "")
	items, _ := r.body[member].([]any)
	out := []string{}
	for _, item := range items {
		out = append(out, str(item.(map[string]any)[key]))
	}
	return out
}

func hlEvent(t *testing.T, h *harness, arn string) map[string]any {
	t.Helper()
	r := h.hl("DescribeEvents", map[string]any{"filter": map[string]any{"eventArns": []string{arn}}})
	expect(t, r, 200, "")
	events, _ := r.body["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("event %s: %s", arn, r.raw)
	}
	return events[0].(map[string]any)
}

func hlEpoch(t *testing.T, value any) float64 {
	t.Helper()
	n, ok := value.(json.Number)
	if !ok {
		t.Fatalf("timestamp %v is %T, not epoch seconds", value, value)
	}
	f, err := n.Float64()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func epochOf(text string) float64 {
	return float64(healthMustTime(text).UnixMilli()) / 1000
}

func TestHealthEventsFileIsValidatedWhole(t *testing.T) {
	good := hlCatalogJSON()
	c := hlParse(t, good)
	if len(c.Events) != 4 || len(c.EventTypes) != 3 {
		t.Fatalf("parsed %d events and %d types", len(c.Events), len(c.EventTypes))
	}
	if c, err := ParseHealthEventsCatalog([]byte(`{"eventTypes":[],"events":[]}`)); err != nil || len(c.Events) != 0 {
		t.Fatalf("an empty file holds no events: %v", err)
	}
	replace := func(old, replacement string) string {
		if !strings.Contains(good, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return strings.Replace(good, old, replacement, 1)
	}
	bad := map[string]string{
		"two documents":                good + "{}",
		"trailing bracket":             good + "]",
		"repeated key":                 `{"events":[],"events":[]}`,
		"repeated metadata key":        replace(`{"deprecated_versions": "none"}`, `{"a": "1", "a": "2"}`),
		"key in another letter case":   replace(`"eventTypes"`, `"EventTypes"`),
		"unknown member":               replace(`"description": "Synthetic retirement"`, `"descriptions": "x"`),
		"member of another object":     replace(`"category": "accountNotification"`, `"category": "accountNotification", "arn": "x"`),
		"investigation category":       replace(`"category": "accountNotification"`, `"category": "investigation"`),
		"unknown category":             replace(`"category": "accountNotification"`, `"category": "other"`),
		"unknown actionability":        replace(`"actionability": "INFORMATIONAL"`, `"actionability": "LATER"`),
		"repeated persona":             replace(`["OPERATIONS", "SECURITY"]`, `["OPERATIONS", "OPERATIONS"]`),
		"unknown persona":              replace(`["OPERATIONS", "SECURITY"]`, `["OPERATIONS", "FINANCE"]`),
		"type code used twice":         replace(`"code": "AWS_BILLING_NOTIFICATION"`, `"code": "AWS_RDS_OPERATIONAL_ISSUE"`),
		"service with a colon":         replace(`"service": "BILLING"`, `"service": "BILL:ING"`),
		"one-letter service":           replace(`"service": "BILLING"`, `"service": "B"`),
		"short type code":              replace(`"service": "BILLING", "code": "AWS_BILLING_NOTIFICATION"`, `"service": "BILLING", "code": "AW"`),
		"arn of another partition":     strings.ReplaceAll(good, "arn:aws:health:ap-northeast-1", "arn:aws-cn:health:ap-northeast-1"),
		"arn with an account":          strings.ReplaceAll(good, "arn:aws:health:ap-northeast-1::", "arn:aws:health:ap-northeast-1:000000000000:"),
		"arn without an id":            strings.ReplaceAll(good, "/AWS_RDS_OPERATIONAL_ISSUE_TWO", ""),
		"arn of an unknown type":       strings.ReplaceAll(good, "event/RDS/AWS_RDS_OPERATIONAL_ISSUE/", "event/RDS/AWS_RDS_OTHER/"),
		"arn of another service":       strings.ReplaceAll(good, "event/RDS/AWS_RDS_OPERATIONAL_ISSUE/", "event/EC2/AWS_RDS_OPERATIONAL_ISSUE/"),
		"arn used twice":               strings.ReplaceAll(good, hlForeign, hlMaintenance),
		"zone of another Region":       replace(`"availabilityZone": "us-east-1a"`, `"availabilityZone": "us-west-2a"`),
		"zone equal to the Region":     replace(`"availabilityZone": "us-east-1a"`, `"availabilityZone": "us-east-1"`),
		"missing startTime":            replace(`"startTime": "2026-11-02T00:00:00Z", `, ``),
		"startTime without a zone":     replace(`"startTime": "2026-11-02T00:00:00Z"`, `"startTime": "2026-11-02T00:00:00"`),
		"end equal to start in ms":     replace(`"startTime": "2026-11-05T00:00:00Z", "endTime": "2026-11-06T06:00:00Z"`, `"startTime": "2026-11-05T00:00:00.1231Z", "endTime": "2026-11-05T00:00:00.1239Z"`),
		"end before start":             replace(`"endTime": "2026-11-06T06:00:00Z"`, `"endTime": "2026-11-05T00:00:00Z"`),
		"missing lastUpdatedTime":      replace(`, "lastUpdatedTime": "2026-11-03T00:00:00Z"`, ``),
		"PUBLIC with accounts":         replace(`"eventScopeCode": "PUBLIC"`, `"eventScopeCode": "PUBLIC", "affectedAccounts": ["`+hlAccount+`"]`),
		"NONE scope":                   replace(`"eventScopeCode": "PUBLIC"`, `"eventScopeCode": "NONE"`),
		"ACCOUNT_SPECIFIC no account":  replace(`"affectedAccounts": ["`+hlAccount+`"]}`, `"affectedAccounts": []}`),
		"short account":                replace(`"affectedAccounts": ["`+hlAccount+`"]}`, `"affectedAccounts": ["12345"]}`),
		"repeated account":             replace(`"affectedAccounts": ["`+hlAccount+`"]}`, `"affectedAccounts": ["`+hlAccount+`", "`+hlAccount+`"]}`),
		"entity of an unaffected acct": replace(`"entityValue": "i-0ccccccccccccccc1", "awsAccountId": "`+hlOther+`"`, `"entityValue": "i-0ccccccccccccccc1", "awsAccountId": "`+hlAccount+`"`),
		"entity listed twice":          replace(`"entityValue": "i-0aaaaaaaaaaaaaaa2"`, `"entityValue": "i-0aaaaaaaaaaaaaaa1"`),
		"empty entity value":           replace(`"entityValue": "UNKNOWN"`, `"entityValue": ""`),
		"unknown entity status":        replace(`"statusCode": "UNIMPAIRED"`, `"statusCode": "BROKEN"`),
		"entity without update time":   replace(`, "lastUpdatedTime": "2026-11-02T00:00:00Z"}`, `}`),
		"entity with a bad account":    replace(`"awsAccountId": "`+hlAccount+`", "statusCode": "UNKNOWN"`, `"awsAccountId": "abc", "statusCode": "UNKNOWN"`),
		"long entity metadata value":   replace(`{"k": "v"}`, `{"k": "`+strings.Repeat("v", healthEntityMetaLength+1)+`"}`),
		"empty metadata key":           replace(`{"k": "v"}`, `{"": "v"}`),
		"long entity url":              replace(`"https://example.invalid/i-1"`, `"`+strings.Repeat("u", healthMaxEntityURL+1)+`"`),
		"long description":             replace(`"Synthetic public issue"`, `"`+strings.Repeat("d", healthMaxDescription+1)+`"`),
		"deep nesting":                 replace(`{"k": "v"}`, `{"k": [[[[[[[["v"]]]]]]]]}`),
		"metadata value not a string":  replace(`{"k": "v"}`, `{"k": 1}`),
	}
	for name, text := range bad {
		if _, err := ParseHealthEventsCatalog([]byte(text)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	many := func(member string, count int, item func(int) string) string {
		parts := make([]string, count)
		for i := range parts {
			parts[i] = item(i)
		}
		if member == "eventTypes" {
			return `{"eventTypes":[` + strings.Join(parts, ",") + `],"events":[]}`
		}
		return `{"eventTypes":[{"service":"EC2","code":"AWS_X","category":"issue"}],"events":[` + strings.Join(parts, ",") + `]}`
	}
	typeAt := func(i int) string {
		return fmt.Sprintf(`{"service":"EC2","code":"AWS_X_%d","category":"issue"}`, i)
	}
	eventAt := func(i int) string {
		return fmt.Sprintf(`{"arn":"arn:aws:health:us-east-1::event/EC2/AWS_X/E%d","startTime":"2026-11-01T00:00:00Z","lastUpdatedTime":"2026-11-01T00:00:00Z","eventScopeCode":"PUBLIC"}`, i)
	}
	if _, err := ParseHealthEventsCatalog([]byte(many("eventTypes", healthMaxEventTypes, typeAt))); err != nil {
		t.Fatalf("%d event types are allowed: %v", healthMaxEventTypes, err)
	}
	if _, err := ParseHealthEventsCatalog([]byte(many("eventTypes", healthMaxEventTypes+1, typeAt))); err == nil {
		t.Fatal("too many event types accepted")
	}
	if _, err := ParseHealthEventsCatalog([]byte(many("events", healthMaxEvents, eventAt))); err != nil {
		t.Fatalf("%d events are allowed: %v", healthMaxEvents, err)
	}
	if _, err := ParseHealthEventsCatalog([]byte(many("events", healthMaxEvents+1, eventAt))); err == nil {
		t.Fatal("too many events accepted")
	}
	entities := make([]string, healthMaxEntities+1)
	for i := range entities {
		entities[i] = fmt.Sprintf(`{"entityValue":"v%d","awsAccountId":"%s","statusCode":"UNKNOWN","lastUpdatedTime":"2026-11-01T00:00:00Z"}`, i, hlAccount)
	}
	withEntities := func(n int) string {
		return `{"eventTypes":[{"service":"EC2","code":"AWS_X","category":"issue"}],"events":[{"arn":"arn:aws:health:us-east-1::event/EC2/AWS_X/E","startTime":"2026-11-01T00:00:00Z","lastUpdatedTime":"2026-11-01T00:00:00Z","eventScopeCode":"PUBLIC","entities":[` + strings.Join(entities[:n], ",") + `]}]}`
	}
	if _, err := ParseHealthEventsCatalog([]byte(withEntities(healthMaxEntities))); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseHealthEventsCatalog([]byte(withEntities(healthMaxEntities + 1))); err == nil {
		t.Fatal("too many entities accepted")
	}
	metadata := make([]string, healthMaxMetadata+1)
	for i := range metadata {
		metadata[i] = fmt.Sprintf(`"k%d":"v"`, i)
	}
	if _, err := ParseHealthEventsCatalog([]byte(strings.Replace(good, `{"deprecated_versions": "none"}`, "{"+strings.Join(metadata, ",")+"}", 1))); err == nil {
		t.Fatal("too many metadata entries accepted")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "events.json")
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadHealthEventsCatalog(path); err != nil || len(c.Events) != 4 {
		t.Fatalf("load: %v", err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHealthEventsCatalog(link); err == nil {
		t.Fatal("a symbolic link was loaded")
	}
	if _, err := LoadHealthEventsCatalog(dir); err == nil {
		t.Fatal("a directory was loaded")
	}
	if _, err := LoadHealthEventsCatalog(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("a missing file was loaded")
	}
	large := filepath.Join(dir, "large.json")
	if err := os.WriteFile(large, bytes.Repeat([]byte(" "), healthFileLimit+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHealthEventsCatalog(large); err == nil {
		t.Fatal("an oversized file was loaded")
	}
	if _, err := ParseHealthEventsCatalog(bytes.Repeat([]byte(" "), healthFileLimit+1)); err == nil {
		t.Fatal("an oversized document was parsed")
	}
}

func TestHealthStartRefusesEventsOfUnservedRegionsAndWritesNothing(t *testing.T) {
	h := newHarness(t, health)
	cfg := h.engine.cfg
	cfg.HealthEvents = hlParse(t, strings.ReplaceAll(hlCatalogJSON(), "arn:aws:health:ap-northeast-1", "arn:aws:health:eu-west-1"))
	if _, err := New(h.db, cfg, []*Service{health}); err == nil || !strings.Contains(err.Error(), "event 2: its Region is not a Region the simulator serves") {
		t.Fatalf("an event of an unserved Region was loaded: %v", err)
	}
	// A catalog changed after parsing is validated again.
	cfg.HealthEvents = hlParse(t, hlCatalogJSON())
	cfg.HealthEvents.Events[0].EventScopeCode = "NONE"
	if _, err := New(h.db, cfg, []*Service{health}); err == nil {
		t.Fatal("an invalid catalog was loaded")
	}
	hlRestart(t, h, hlParse(t, hlCatalogJSON()))
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("start-up stored %d rows: %v", rows, err)
	}
}

func TestHealthEventsAreVisibleByAccountAndEvaluatedAgainstTheClock(t *testing.T) {
	h := hlHarness(t)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	list := h.hl("DescribeEvents", nil)
	if got := hlARNs(t, list, "events", "arn"); strings.Join(got, ",") != strings.Join([]string{hlOutage, hlBilling, hlMaintenance}, ",") {
		t.Fatalf("visible events, most recent first: %v", got)
	}
	if list.header.Get("Content-Type") != "application/x-amz-json-1.1" {
		t.Fatalf("content type %q", list.header.Get("Content-Type"))
	}
	maintenance := hlEvent(t, h, hlMaintenance)
	want := map[string]any{"service": "EC2", "eventTypeCode": "AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED", "eventTypeCategory": "scheduledChange",
		"region": "us-east-1", "availabilityZone": "us-east-1a", "statusCode": "upcoming", "eventScopeCode": "ACCOUNT_SPECIFIC", "actionability": "ACTION_REQUIRED"}
	for k, v := range want {
		if maintenance[k] != v {
			t.Fatalf("%s = %v, want %v: %v", k, maintenance[k], v, maintenance)
		}
	}
	if personas, _ := maintenance["personas"].([]any); len(personas) != 1 || personas[0] != "OPERATIONS" {
		t.Fatalf("personas %v", maintenance["personas"])
	}
	// Timestamps are epoch seconds with milliseconds on the JSON wire.
	if hlEpoch(t, maintenance["startTime"]) != epochOf("2026-11-10T00:00:00Z") || hlEpoch(t, maintenance["endTime"]) != epochOf("2026-11-11T00:00:00Z") ||
		hlEpoch(t, maintenance["lastUpdatedTime"]) != epochOf("2026-11-01T00:00:00.250Z") {
		t.Fatalf("timestamps %v", maintenance)
	}
	billing := hlEvent(t, h, hlBilling)
	if _, has := billing["endTime"]; has || billing["statusCode"] != "open" || billing["actionability"] != nil || billing["personas"] != nil || billing["availabilityZone"] != nil {
		t.Fatalf("billing event %v", billing)
	}
	// lastUpdatedTime is the latest of the file value and the reached start and end.
	outage := hlEvent(t, h, hlOutage)
	if outage["statusCode"] != "closed" || hlEpoch(t, outage["lastUpdatedTime"]) != epochOf("2026-11-06T06:00:00Z") || outage["eventScopeCode"] != "PUBLIC" {
		t.Fatalf("closed public event %v", outage)
	}
	// The event of another account is never disclosed.
	if r := h.hl("DescribeEvents", map[string]any{"filter": map[string]any{"eventArns": []string{hlForeign}}}); len(hlARNs(t, r, "events", "arn")) != 0 {
		t.Fatalf("foreign event disclosed: %s", r.raw)
	}

	// The clock moves the scheduled change through open and closed.
	h.now = time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	if e := hlEvent(t, h, hlMaintenance); e["statusCode"] != "open" || hlEpoch(t, e["lastUpdatedTime"]) != epochOf("2026-11-10T00:00:00Z") {
		t.Fatalf("started event %v", e)
	}
	if got := hlARNs(t, h.hl("DescribeEvents", nil), "events", "arn"); got[0] != hlMaintenance {
		t.Fatalf("the started event is the most recent: %v", got)
	}
	h.now = time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)
	if e := hlEvent(t, h, hlMaintenance); e["statusCode"] != "closed" || hlEpoch(t, e["lastUpdatedTime"]) != epochOf("2026-11-11T00:00:00Z") {
		t.Fatalf("ended event %v", e)
	}
	// A closed event is reported for 90 days after its end, then no longer.
	h.now = time.Date(2027, 2, 4, 6, 0, 0, 0, time.UTC).Add(-time.Millisecond)
	if got := hlARNs(t, h.hl("DescribeEvents", nil), "events", "arn"); len(got) != 3 {
		t.Fatalf("within 90 days of the outage end: %v", got)
	}
	h.now = time.Date(2027, 2, 4, 6, 0, 0, 0, time.UTC)
	if got := hlARNs(t, h.hl("DescribeEvents", nil), "events", "arn"); strings.Join(got, ",") != hlMaintenance+","+hlBilling {
		t.Fatalf("90 days after the outage end: %v", got)
	}
	h.now = time.Date(2027, 2, 9, 0, 0, 0, 0, time.UTC)
	if got := hlARNs(t, h.hl("DescribeEvents", nil), "events", "arn"); strings.Join(got, ",") != hlBilling {
		t.Fatalf("after 90 days only the open event remains: %v", got)
	}
	h.now = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	if e := hlEvent(t, h, hlBilling); e["statusCode"] != "open" {
		t.Fatalf("an event without end stays open: %v", e)
	}
}

func TestHealthEventFiltersCombineMembersWithAnd(t *testing.T) {
	h := hlHarness(t)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		filter map[string]any
		want   []string
	}{
		{"arn", map[string]any{"eventArns": []string{hlBilling, hlForeign}}, []string{hlBilling}},
		{"type code", map[string]any{"eventTypeCodes": []string{"AWS_RDS_OPERATIONAL_ISSUE"}}, []string{hlOutage}},
		{"service", map[string]any{"services": []string{"EC2", "BILLING"}}, []string{hlBilling, hlMaintenance}},
		{"region", map[string]any{"regions": []string{"ap-northeast-1"}}, []string{hlOutage}},
		{"zone", map[string]any{"availabilityZones": []string{"us-east-1a"}}, []string{hlMaintenance}},
		{"category", map[string]any{"eventTypeCategories": []string{"issue", "accountNotification"}}, []string{hlOutage, hlBilling}},
		{"investigation", map[string]any{"eventTypeCategories": []string{"investigation"}}, []string{}},
		{"status", map[string]any{"eventStatusCodes": []string{"upcoming", "closed"}}, []string{hlOutage, hlMaintenance}},
		{"actionability", map[string]any{"actionabilities": []string{"INFORMATIONAL"}}, []string{hlOutage}},
		{"persona", map[string]any{"personas": []string{"SECURITY"}}, []string{hlOutage}},
		{"start range", map[string]any{"startTimes": []any{map[string]any{"from": "2026-11-05T00:00:00Z", "to": "2026-11-05T00:00:00Z"}}}, []string{hlOutage}},
		{"start ranges or", map[string]any{"startTimes": []any{map[string]any{"to": "2026-11-02T00:00:00Z"}, map[string]any{"from": "2026-11-10T00:00:00Z"}}}, []string{hlBilling, hlMaintenance}},
		{"end range", map[string]any{"endTimes": []any{map[string]any{"from": "2026-11-01T00:00:00Z"}}}, []string{hlOutage, hlMaintenance}},
		{"update range", map[string]any{"lastUpdatedTimes": []any{map[string]any{"from": "2026-11-02T00:00:00Z"}}}, []string{hlOutage, hlBilling}},
		{"entity value", map[string]any{"entityValues": []string{"i-0aaaaaaaaaaaaaaa2"}}, []string{hlMaintenance}},
		{"foreign entity value", map[string]any{"entityValues": []string{"i-0bbbbbbbbbbbbbbb1", "i-0ccccccccccccccc1"}}, []string{}},
		{"and", map[string]any{"services": []string{"EC2", "RDS"}, "regions": []string{"us-east-1"}}, []string{hlMaintenance}},
	}
	for _, c := range cases {
		got := hlARNs(t, h.hl("DescribeEvents", map[string]any{"filter": c.filter}), "events", "arn")
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
	// An entity ARN reported by DescribeAffectedEntities finds its event.
	entities := h.hl("DescribeAffectedEntities", map[string]any{"filter": map[string]any{"eventArns": []string{hlOutage}}})
	entityARN := hlARNs(t, entities, "entities", "entityArn")[0]
	if got := hlARNs(t, h.hl("DescribeEvents", map[string]any{"filter": map[string]any{"entityArns": []string{entityARN}}}), "events", "arn"); strings.Join(got, ",") != hlOutage {
		t.Fatalf("entity ARN filter %v", got)
	}
	for name, filter := range map[string]map[string]any{
		"tags":          {"tags": []any{map[string]any{"team": "a"}}},
		"empty range":   {"startTimes": []any{map[string]any{}}},
		"empty end":     {"endTimes": []any{map[string]any{}}},
		"empty update":  {"lastUpdatedTimes": []any{map[string]any{}}},
		"unknown state": {"eventStatusCodes": []string{"pending"}},
	} {
		r := h.hl("DescribeEvents", map[string]any{"filter": filter})
		expect(t, r, 400, "ValidationException")
		_ = name
	}
	expect(t, h.hl("DescribeEventAggregates", map[string]any{"aggregateField": "eventTypeCategory", "filter": map[string]any{"tags": []any{map[string]any{"a": "b"}}}}), 400, "ValidationException")
}

func TestHealthEventsArePagedWithBoundTokens(t *testing.T) {
	h := newHarness(t, health)
	events := make([]string, 25)
	for i := range events {
		events[i] = fmt.Sprintf(`{"arn":"arn:aws:health:us-east-1::event/EC2/AWS_X/E%02d","startTime":"2026-11-01T00:00:00Z","lastUpdatedTime":"2026-11-01T00:%02d:00Z","eventScopeCode":"PUBLIC",
			"entities":[{"entityValue":"v%02d","awsAccountId":"%s","statusCode":"IMPAIRED","lastUpdatedTime":"2026-11-01T00:00:00Z"}]}`, i, i/2, i, hlAccount)
	}
	types := make([]string, 35)
	for i := range types {
		types[i] = fmt.Sprintf(`{"service":"EC2","code":"AWS_T%02d","category":"issue"}`, i)
	}
	types[0] = `{"service":"EC2","code":"AWS_X","category":"issue"}`
	hlRestart(t, h, hlParse(t, `{"eventTypes":[`+strings.Join(types, ",")+`],"events":[`+strings.Join(events, ",")+`]}`))
	seen := []string{}
	input := map[string]any{"maxResults": 10, "filter": map[string]any{"services": []string{"EC2"}}}
	pages := 0
	for {
		r := h.hl("DescribeEvents", input)
		page := hlARNs(t, r, "events", "arn")
		seen = append(seen, page...)
		pages++
		token := str(r.body["nextToken"])
		if token == "" {
			break
		}
		if len(page) != 10 {
			t.Fatalf("page %d has %d events", pages, len(page))
		}
		// A token is bound to the filter and to the operation.
		expect(t, h.hl("DescribeEvents", map[string]any{"maxResults": 10, "nextToken": token}), 400, "InvalidPaginationToken")
		expect(t, h.hl("DescribeEventTypes", map[string]any{"maxResults": 10, "nextToken": token}), 400, "InvalidPaginationToken")
		input["nextToken"] = token
	}
	if pages != 3 || len(seen) != 25 || seen[0] != "arn:aws:health:us-east-1::event/EC2/AWS_X/E24" || seen[1] != "arn:aws:health:us-east-1::event/EC2/AWS_X/E22" || seen[2] != "arn:aws:health:us-east-1::event/EC2/AWS_X/E23" ||
		seen[24] != "arn:aws:health:us-east-1::event/EC2/AWS_X/E01" {
		t.Fatalf("%d pages: %v", pages, seen)
	}
	unique := map[string]bool{}
	for _, arn := range seen {
		unique[arn] = true
	}
	if len(unique) != 25 {
		t.Fatal("pages repeated an event")
	}
	expect(t, h.hl("DescribeEvents", map[string]any{"nextToken": "not-a-token"}), 400, "InvalidPaginationToken")
	expect(t, h.hl("DescribeEvents", map[string]any{"nextToken": pageToken("DescribeEvents", "", fingerprint(map[string]any{})+h.engine.health.digest, 99)}), 400, "InvalidPaginationToken")
	expect(t, h.hl("DescribeEvents", map[string]any{"maxResults": 9}), 400, "ValidationException")
	expect(t, h.hl("DescribeEvents", map[string]any{"maxResults": 101}), 400, "ValidationException")
	if got := hlARNs(t, h.hl("DescribeEvents", nil), "events", "arn"); len(got) != 25 {
		t.Fatalf("default page holds %d", len(got))
	}
	// A token of a previous file is refused after a restart with another file.
	first := h.hl("DescribeEvents", map[string]any{"maxResults": 10})
	token := str(first.body["nextToken"])
	hlRestart(t, h, hlParse(t, `{"eventTypes":[`+strings.Join(types, ",")+`],"events":[`+strings.Join(events[:20], ",")+`]}`))
	expect(t, h.hl("DescribeEvents", map[string]any{"maxResults": 10, "nextToken": token}), 400, "InvalidPaginationToken")

	// DescribeEventTypes defaults to 30 as documented.
	typesPage := h.hl("DescribeEventTypes", nil)
	if got := hlARNs(t, typesPage, "eventTypes", "code"); len(got) != 30 || got[0] != "AWS_X" || str(typesPage.body["nextToken"]) == "" {
		t.Fatalf("event types default page: %d %s", len(got), typesPage.raw)
	}
	rest := h.hl("DescribeEventTypes", map[string]any{"nextToken": str(typesPage.body["nextToken"])})
	if got := hlARNs(t, rest, "eventTypes", "code"); len(got) != 5 || rest.body["nextToken"] != nil {
		t.Fatalf("event types second page: %s", rest.raw)
	}
	// Entities of several events page across events.
	arns := []string{}
	for i := 0; i < 10; i++ {
		arns = append(arns, fmt.Sprintf("arn:aws:health:us-east-1::event/EC2/AWS_X/E%02d", i))
	}
	entityInput := map[string]any{"maxResults": 10, "filter": map[string]any{"eventArns": arns[:10]}}
	r := h.hl("DescribeAffectedEntities", entityInput)
	if got := hlARNs(t, r, "entities", "entityValue"); len(got) != 10 || got[0] != "v00" || r.body["nextToken"] != nil {
		t.Fatalf("entities page %s", r.raw)
	}
	entityInput["nextToken"] = "0000000000000000000000000000000a"
	expect(t, h.hl("DescribeAffectedEntities", entityInput), 400, "InvalidPaginationToken")
}

func TestHealthDetailsEntitiesAndAggregatesDiscloseOnlyTheAccount(t *testing.T) {
	h := hlHarness(t)
	details := h.hl("DescribeEventDetails", map[string]any{"eventArns": []string{hlMaintenance, hlForeign, "arn:aws:health:us-east-1::event/EC2/AWS_X/MISSING"}})
	expect(t, details, 200, "")
	ok, _ := details.body["successfulSet"].([]any)
	failed, _ := details.body["failedSet"].([]any)
	if len(ok) != 1 || len(failed) != 2 {
		t.Fatalf("details %s", details.raw)
	}
	detail := ok[0].(map[string]any)
	if detail["event"].(map[string]any)["arn"] != hlMaintenance || detail["eventDescription"].(map[string]any)["latestDescription"] != "Synthetic retirement" ||
		detail["eventMetadata"].(map[string]any)["deprecated_versions"] != "none" {
		t.Fatalf("detail %v", detail)
	}
	for i, arn := range []string{hlForeign, "arn:aws:health:us-east-1::event/EC2/AWS_X/MISSING"} {
		item := failed[i].(map[string]any)
		if item["eventArn"] != arn || item["errorName"] != "ResourceNotFoundException" || str(item["errorMessage"]) == "" {
			t.Fatalf("failed item %v", item)
		}
	}
	if d := h.hl("DescribeEventDetails", map[string]any{"eventArns": []string{hlBilling}}); d.body["successfulSet"].([]any)[0].(map[string]any)["eventMetadata"] != nil {
		t.Fatalf("an event without metadata reports none: %s", d.raw)
	}
	expect(t, h.hl("DescribeEventDetails", map[string]any{}), 400, "ValidationException")

	entities := h.hl("DescribeAffectedEntities", map[string]any{"filter": map[string]any{"eventArns": []string{hlMaintenance, hlForeign, hlMaintenance}}})
	values := hlARNs(t, entities, "entities", "entityValue")
	if strings.Join(values, ",") != "i-0aaaaaaaaaaaaaaa1,i-0aaaaaaaaaaaaaaa2" {
		t.Fatalf("only the account's entities, once: %v", values)
	}
	first := entities.body["entities"].([]any)[0].(map[string]any)
	if first["eventArn"] != hlMaintenance || first["awsAccountId"] != hlAccount || first["statusCode"] != "IMPAIRED" ||
		first["entityUrl"] != "https://example.invalid/i-1" || first["entityMetadata"].(map[string]any)["k"] != "v" ||
		!strings.HasPrefix(str(first["entityArn"]), "arn:aws:health:us-east-1:"+hlAccount+":entity/") || len(str(first["entityArn"])) != len("arn:aws:health:us-east-1:"+hlAccount+":entity/")+32 ||
		hlEpoch(t, first["lastUpdatedTime"]) != epochOf("2026-11-01T00:00:00Z") {
		t.Fatalf("entity %v", first)
	}
	if _, tags := first["tags"]; tags {
		t.Fatal("tags are not supported and must not be reported")
	}
	filtered := func(filter map[string]any) []string {
		filter["eventArns"] = []string{hlMaintenance}
		return hlARNs(t, h.hl("DescribeAffectedEntities", map[string]any{"filter": filter}), "entities", "entityValue")
	}
	if got := filtered(map[string]any{"statusCodes": []string{"UNIMPAIRED"}}); strings.Join(got, ",") != "i-0aaaaaaaaaaaaaaa2" {
		t.Fatalf("status filter %v", got)
	}
	if got := filtered(map[string]any{"entityValues": []string{"i-0aaaaaaaaaaaaaaa1", "i-0bbbbbbbbbbbbbbb1"}}); strings.Join(got, ",") != "i-0aaaaaaaaaaaaaaa1" {
		t.Fatalf("value filter %v", got)
	}
	if got := filtered(map[string]any{"entityArns": []string{str(first["entityArn"])}}); strings.Join(got, ",") != "i-0aaaaaaaaaaaaaaa1" {
		t.Fatalf("ARN filter %v", got)
	}
	if got := filtered(map[string]any{"lastUpdatedTimes": []any{map[string]any{"from": "2026-11-01T12:00:00Z"}}}); strings.Join(got, ",") != "i-0aaaaaaaaaaaaaaa2" {
		t.Fatalf("time filter %v", got)
	}
	expect(t, h.hl("DescribeAffectedEntities", map[string]any{"filter": map[string]any{"eventArns": []string{hlMaintenance}, "tags": []any{map[string]any{"a": "b"}}}}), 400, "ValidationException")
	expect(t, h.hl("DescribeAffectedEntities", map[string]any{"filter": map[string]any{"eventArns": []string{hlMaintenance}, "lastUpdatedTimes": []any{map[string]any{}}}}), 400, "ValidationException")
	expect(t, h.hl("DescribeAffectedEntities", map[string]any{"filter": map[string]any{}}), 400, "ValidationException")

	aggregates := h.hl("DescribeEntityAggregates", map[string]any{"eventArns": []string{hlMaintenance, hlForeign, hlBilling}})
	expect(t, aggregates, 200, "")
	items := aggregates.body["entityAggregates"].([]any)
	if len(items) != 2 {
		t.Fatalf("aggregates %s", aggregates.raw)
	}
	m := items[0].(map[string]any)
	statuses := m["statuses"].(map[string]any)
	if m["eventArn"] != hlMaintenance || m["count"] != json.Number("2") || statuses["IMPAIRED"] != json.Number("1") || statuses["UNIMPAIRED"] != json.Number("1") || len(statuses) != 2 {
		t.Fatalf("aggregate %v", m)
	}
	if b := items[1].(map[string]any); b["eventArn"] != hlBilling || b["count"] != json.Number("0") {
		t.Fatalf("aggregate of an event without entities %v", b)
	}
	if all := h.hl("DescribeEntityAggregates", nil); len(all.body["entityAggregates"].([]any)) != 3 {
		t.Fatalf("every visible event: %s", all.raw)
	}

	counts := h.hl("DescribeEventAggregates", map[string]any{"aggregateField": "eventTypeCategory"})
	expect(t, counts, 200, "")
	if got := fmt.Sprint(counts.body["eventAggregates"]); got != "[map[aggregateValue:issue count:1] map[aggregateValue:accountNotification count:1] map[aggregateValue:scheduledChange count:1]]" {
		t.Fatalf("event aggregates %s", got)
	}
	issues := h.hl("DescribeEventAggregates", map[string]any{"aggregateField": "eventTypeCategory", "filter": map[string]any{"regions": []string{"us-east-1"}}})
	if got := fmt.Sprint(issues.body["eventAggregates"]); got != "[map[aggregateValue:accountNotification count:1] map[aggregateValue:scheduledChange count:1]]" {
		t.Fatalf("filtered event aggregates %s", got)
	}
	expect(t, h.hl("DescribeEventAggregates", nil), 400, "ValidationException")

	typeFilter := func(filter map[string]any) []string {
		return hlARNs(t, h.hl("DescribeEventTypes", map[string]any{"filter": filter}), "eventTypes", "code")
	}
	if got := typeFilter(map[string]any{}); len(got) != 3 {
		t.Fatalf("types %v", got)
	}
	for name, c := range map[string]struct {
		filter map[string]any
		want   string
	}{
		"code":          {map[string]any{"eventTypeCodes": []string{"AWS_BILLING_NOTIFICATION"}}, "AWS_BILLING_NOTIFICATION"},
		"service":       {map[string]any{"services": []string{"RDS"}}, "AWS_RDS_OPERATIONAL_ISSUE"},
		"category":      {map[string]any{"eventTypeCategories": []string{"scheduledChange"}}, "AWS_EC2_INSTANCE_RETIREMENT_SCHEDULED"},
		"actionability": {map[string]any{"actionabilities": []string{"INFORMATIONAL"}}, "AWS_RDS_OPERATIONAL_ISSUE"},
		"persona":       {map[string]any{"personas": []string{"SECURITY"}}, "AWS_RDS_OPERATIONAL_ISSUE"},
	} {
		if got := strings.Join(typeFilter(c.filter), ","); got != c.want {
			t.Errorf("type filter %s: %s", name, got)
		}
	}
	typed := h.hl("DescribeEventTypes", map[string]any{"filter": map[string]any{"eventTypeCodes": []string{"AWS_RDS_OPERATIONAL_ISSUE"}}})
	if v := typed.body["eventTypes"].([]any)[0].(map[string]any); v["service"] != "RDS" || v["category"] != "issue" || v["actionability"] != "INFORMATIONAL" || len(v["personas"].([]any)) != 2 {
		t.Fatalf("type view %v", v)
	}
}

func TestHealthLocaleRegionAndUnboundOperations(t *testing.T) {
	h := hlHarness(t)
	for _, op := range []struct {
		name  string
		input map[string]any
	}{
		{"DescribeEvents", nil},
		{"DescribeEventTypes", nil},
		{"DescribeEventDetails", map[string]any{"eventArns": []string{hlMaintenance}}},
		{"DescribeAffectedEntities", map[string]any{"filter": map[string]any{"eventArns": []string{hlMaintenance}}}},
	} {
		input := map[string]any{"locale": "en"}
		for k, v := range op.input {
			input[k] = v
		}
		expect(t, h.hl(op.name, input), 200, "")
		input["locale"] = "ja"
		expect(t, h.hl(op.name, input), 400, "UnsupportedLocale")
	}
	for _, op := range []string{"DescribeEventsForOrganization", "EnableHealthServiceAccessForOrganization", "DisableHealthServiceAccessForOrganization",
		"DescribeHealthServiceStatusForOrganization", "DescribeAffectedAccountsForOrganization", "DescribeAffectedEntitiesForOrganization",
		"DescribeEntityAggregatesForOrganization", "DescribeEventDetailsForOrganization"} {
		expect(t, h.hl(op, nil), 501, "UnknownOperationException")
	}
	signed := func(region string) reply {
		req := httptest.NewRequest("POST", "/", strings.NewReader("{}"))
		req.Header.Set("X-Amz-Target", "AWSHealth_20160804.DescribeEvents")
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		sign(req, "health", region)
		return h.do(req)
	}
	expect(t, signed("ap-northeast-1"), 400, "ValidationException")
	// us-east-2 is the documented passive endpoint; it is served only when
	// the simulator serves that Region.
	cfg := h.engine.cfg
	cfg.Regions = []string{"us-east-1", "us-east-2", "ap-northeast-1"}
	engine, err := New(h.db, cfg, []*Service{health})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if got := hlARNs(t, signed("us-east-2"), "events", "arn"); len(got) != 3 {
		t.Fatalf("passive endpoint %v", got)
	}
	expect(t, signed("ap-northeast-1"), 400, "ValidationException")
}

func TestHealthAuthorizationPrecedesDisclosure(t *testing.T) {
	h := hlHarness(t)
	missing := "arn:aws:health:us-east-1::event/EC2/AWS_X/MISSING"
	for _, op := range []struct {
		name     string
		input    map[string]any
		resource string
	}{
		{"DescribeEvents", nil, "*"},
		{"DescribeEventTypes", nil, "*"},
		{"DescribeEventAggregates", map[string]any{"aggregateField": "eventTypeCategory"}, "*"},
		{"DescribeEntityAggregates", map[string]any{"eventArns": []string{hlMaintenance}}, "*"},
		{"DescribeEventDetails", map[string]any{"eventArns": []string{hlMaintenance, missing}}, hlMaintenance},
		{"DescribeAffectedEntities", map[string]any{"filter": map[string]any{"eventArns": []string{hlMaintenance, missing}}}, hlMaintenance},
	} {
		h.policy.calls = nil
		expect(t, h.hl(op.name, op.input), 200, "")
		if len(h.policy.calls) == 0 || h.policy.calls[0] != "simulator-admin health:"+op.name+" "+op.resource {
			t.Fatalf("%s authorized %v", op.name, h.policy.calls)
		}
		// An explicit deny on the action or on the named resource refuses the request.
		for _, key := range []string{"health:" + op.name, "health:" + op.name + " " + op.resource} {
			h.policy.deny = map[string]bool{key: true}
			r := h.hl(op.name, op.input)
			expect(t, r, 403, "AccessDeniedException")
			if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || strings.Contains(r.raw, "Synthetic") || strings.Contains(r.raw, "i-0a") {
				t.Fatalf("%s denied: %s", op.name, r.raw)
			}
		}
		h.policy.deny = map[string]bool{}
	}
	// A deny on a second named ARN refuses the whole request, whether or not the event exists.
	for _, arn := range []string{missing, hlForeign} {
		h.policy.deny = map[string]bool{"health:DescribeEventDetails " + arn: true, "health:DescribeAffectedEntities " + arn: true}
		expect(t, h.hl("DescribeEventDetails", map[string]any{"eventArns": []string{hlMaintenance, arn}}), 403, "AccessDeniedException")
		expect(t, h.hl("DescribeAffectedEntities", map[string]any{"filter": map[string]any{"eventArns": []string{hlMaintenance, arn}}}), 403, "AccessDeniedException")
		expect(t, h.hl("DescribeEventDetails", map[string]any{"eventArns": []string{hlMaintenance}}), 200, "")
	}
	h.policy.deny = map[string]bool{}
	// An implicit deny (no allowing statement) refuses as well.
	cfg := h.engine.cfg
	cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		if resource == hlOutage {
			return "implicit-deny", nil
		}
		return "allowed", nil
	}
	engine, err := New(h.db, cfg, []*Service{health})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	r := h.hl("DescribeEventDetails", map[string]any{"eventArns": []string{hlOutage}})
	expect(t, r, 403, "AccessDeniedException")
	if r.header.Get("X-Simulator-IAM-Decision") != "implicit-deny" {
		t.Fatalf("decision %q", r.header.Get("X-Simulator-IAM-Decision"))
	}
	expect(t, h.hl("DescribeEventDetails", map[string]any{"eventArns": []string{hlMaintenance}}), 200, "")
}

func TestHealthEventsSurviveRestartAndOnlyComeFromTheFile(t *testing.T) {
	h := hlHarness(t)
	before := h.hl("DescribeEvents", nil).raw
	hlRestart(t, h, hlParse(t, hlCatalogJSON()))
	if after := h.hl("DescribeEvents", nil).raw; after != before {
		t.Fatalf("restart changed the events:\n%s\n%s", before, after)
	}
	// The clock keeps running across a restart.
	h.now = time.Date(2026, 11, 10, 1, 0, 0, 0, time.UTC)
	hlRestart(t, h, hlParse(t, hlCatalogJSON()))
	if e := hlEvent(t, h, hlMaintenance); e["statusCode"] != "open" {
		t.Fatalf("after restart %v", e)
	}
	// Without the file a fresh process has no events.
	hlRestart(t, h, nil)
	if got := hlARNs(t, h.hl("DescribeEvents", nil), "events", "arn"); len(got) != 0 {
		t.Fatalf("events without a file: %v", got)
	}
	if got := hlARNs(t, h.hl("DescribeEventTypes", nil), "eventTypes", "code"); len(got) != 0 {
		t.Fatalf("event types without a file: %v", got)
	}
	details := h.hl("DescribeEventDetails", map[string]any{"eventArns": []string{hlMaintenance}})
	if len(details.body["failedSet"].([]any)) != 1 || len(details.body["successfulSet"].([]any)) != 0 {
		t.Fatalf("details without a file: %s", details.raw)
	}
	if got := h.hl("DescribeEntityAggregates", nil); len(got.body["entityAggregates"].([]any)) != 0 {
		t.Fatalf("aggregates without a file: %s", got.raw)
	}
	if got := h.hl("DescribeEventAggregates", map[string]any{"aggregateField": "eventTypeCategory"}); len(got.body["eventAggregates"].([]any)) != 0 {
		t.Fatalf("event aggregates without a file: %s", got.raw)
	}
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("reads stored %d rows: %v", rows, err)
	}
}

func TestHealthConcurrentReadsNeverFail(t *testing.T) {
	h := hlHarness(t)
	h.faults = nil // Requests run at the same time.
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			op, input := "DescribeEvents", map[string]any{}
			if i%2 == 1 {
				op, input = "DescribeAffectedEntities", map[string]any{"filter": map[string]any{"eventArns": []string{hlMaintenance}}}
			}
			data, _ := json.Marshal(input)
			req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
			req.Header.Set("X-Amz-Target", "AWSHealth_20160804."+op)
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			sign(req, "health", "us-east-1")
			recorder := httptest.NewRecorder()
			h.engine.ServeHTTP(recorder, req)
			if recorder.Code != 200 {
				failures <- fmt.Sprintf("%s: %d %s", op, recorder.Code, recorder.Body.String())
			}
		}(i)
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
}

// A file time finer than a millisecond is read back at wire precision and a
// time-range filter built from a response matches the event it came from.
func TestHealthFileTimesAreTruncatedToWirePrecision(t *testing.T) {
	h := newHarness(t, health)
	text := strings.Replace(hlCatalogJSON(), `"startTime": "2026-11-05T00:00:00Z"`, `"startTime": "2026-11-05T00:00:00.1234567Z"`, 1)
	text = strings.Replace(text, `"lastUpdatedTime": "2026-11-02T00:00:00Z"}`, `"lastUpdatedTime": "2026-11-02T00:00:00.0009999Z"}`, 1)
	hlRestart(t, h, hlParse(t, text))
	outage := hlEvent(t, h, hlOutage)
	if start := outage["startTime"].(json.Number); start.String() != "1793836800.123" {
		t.Fatalf("startTime on the wire %s", start)
	}
	for member, field := range map[string]string{"startTimes": "startTime", "lastUpdatedTimes": "lastUpdatedTime"} {
		value := outage[field]
		filter := map[string]any{member: []any{map[string]any{"from": value, "to": value}}, "eventArns": []string{hlOutage}}
		if got := hlARNs(t, h.hl("DescribeEvents", map[string]any{"filter": filter}), "events", "arn"); strings.Join(got, ",") != hlOutage {
			t.Fatalf("%s filter built from the response matched %v", member, got)
		}
	}
	entities := h.hl("DescribeAffectedEntities", map[string]any{"filter": map[string]any{"eventArns": []string{hlMaintenance}}})
	updated := entities.body["entities"].([]any)[1].(map[string]any)["lastUpdatedTime"]
	if updated.(json.Number).String() != "1793577600" {
		t.Fatalf("entity lastUpdatedTime on the wire %v", updated)
	}
	filter := map[string]any{"eventArns": []string{hlMaintenance}, "lastUpdatedTimes": []any{map[string]any{"from": updated, "to": updated}}}
	if got := hlARNs(t, h.hl("DescribeAffectedEntities", map[string]any{"filter": filter}), "entities", "entityValue"); strings.Join(got, ",") != "i-0aaaaaaaaaaaaaaa2" {
		t.Fatalf("entity time filter built from the response matched %v", got)
	}
}
