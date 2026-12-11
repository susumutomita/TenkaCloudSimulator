package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// shEnv serves Security Hub from a file-backed store that can be reopened,
// with a settable clock and an authorizer the test can replace.
type shEnv struct {
	t      *testing.T
	path   string
	store  *core.Store
	engine *Engine
	now    time.Time
	mu     sync.Mutex
	calls  []string
	decide func(action, resource string) string
}

func newSecurityHub(t *testing.T) *shEnv {
	t.Helper()
	// The clock has non-zero milliseconds so a loss of precision shows.
	e := &shEnv{t: t, path: filepath.Join(t.TempDir(), "state.db"), now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
	e.open()
	t.Cleanup(func() { _ = e.store.Close() })
	return e
}

func (e *shEnv) open() {
	e.t.Helper()
	store, err := core.New(e.path)
	if err != nil {
		e.t.Fatal(err)
	}
	e.store = store
	e.serve(store.Database())
}

func (e *shEnv) serve(db *sql.DB) {
	e.t.Helper()
	engine, err := New(db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: e.authorize, Now: func() time.Time { return e.now }}, []*Service{securityHub})
	if err != nil {
		e.t.Fatal(err)
	}
	e.engine = engine
}

func (e *shEnv) restart() {
	e.t.Helper()
	if err := e.store.Close(); err != nil {
		e.t.Fatal(err)
	}
	e.open()
}

func (e *shEnv) authorize(_ context.Context, _, action, resource string) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, action+" "+resource)
	if e.decide != nil {
		return e.decide(action, resource), nil
	}
	return "allowed", nil
}

func (e *shEnv) in(region, method, path string, input any) reply {
	e.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "securityhub", region)
	recorder := httptest.NewRecorder()
	e.engine.ServeHTTP(recorder, req)
	out := reply{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.String()}
	decoder := json.NewDecoder(bytes.NewReader(recorder.Body.Bytes()))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	return out
}

func (e *shEnv) call(method, path string, input any) reply {
	e.t.Helper()
	return e.in("us-east-1", method, path, input)
}

func (e *shEnv) ok(method, path string, input any) reply {
	e.t.Helper()
	r := e.call(method, path, input)
	if r.status != 200 {
		e.t.Fatalf("%s %s: %d %s", method, path, r.status, r.raw)
	}
	return r
}

func (e *shEnv) enable(input map[string]any) {
	e.t.Helper()
	if input == nil {
		input = map[string]any{"EnableDefaultStandards": false}
	}
	e.ok("POST", "/accounts", input)
}

// dump renders every Security Hub table, to compare state before and after a refusal.
func (e *shEnv) dump() string {
	e.t.Helper()
	var out strings.Builder
	for _, table := range []string{"aws_securityhub_hub", "aws_securityhub_standard", "aws_securityhub_control", "aws_securityhub_member", "aws_securityhub_finding", "aws_securityhub_finding_field", "aws_catalog_resources"} {
		rows, err := e.store.Database().Query("SELECT * FROM " + table + " ORDER BY 1,2,3")
		if err != nil {
			e.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			for i := range values {
				values[i] = new(any)
			}
			if err := rows.Scan(values...); err != nil {
				e.t.Fatal(err)
			}
			fmt.Fprint(&out, table)
			for _, value := range values {
				fmt.Fprintf(&out, "|%v", *(value.(*any)))
			}
			fmt.Fprintln(&out)
		}
		rows.Close()
	}
	return out.String()
}

// refused asserts a failure and that it changed nothing.
func (e *shEnv) refused(status int, code, method, path string, input any) reply {
	e.t.Helper()
	before := e.dump()
	r := e.call(method, path, input)
	if r.status != status || r.code() != code {
		e.t.Fatalf("%s %s: want %d %s, got %d %s %s", method, path, status, code, r.status, r.code(), r.raw)
	}
	if after := e.dump(); after != before {
		e.t.Fatalf("%s %s was refused but changed state:\n%s\n---\n%s", method, path, before, after)
	}
	return r
}

func shList(r reply, member string) []map[string]any {
	var out []map[string]any
	for _, item := range anyList(r.body[member]) {
		object, _ := item.(map[string]any)
		out = append(out, object)
	}
	return out
}

const (
	shTestHub     = "arn:aws:securityhub:us-east-1:000000000000:hub/default"
	shTestProduct = "arn:aws:securityhub:us-east-1:000000000000:product/000000000000/default"
	shTestSub     = "arn:aws:securityhub:us-east-1:000000000000:subscription/"
	shFSBP        = "arn:aws:securityhub:us-east-1::standards/aws-foundational-security-best-practices/v/1.0.0"
	shCIS         = "arn:aws:securityhub:::ruleset/cis-aws-foundations-benchmark/v/1.2.0"
	shPCI         = "arn:aws:securityhub:us-east-1::standards/pci-dss/v/3.2.1"
)

func TestSecurityHubHubLifecycleIsPerRegionAndRefusalsChangeNothing(t *testing.T) {
	e := newSecurityHub(t)
	e.refused(401, "InvalidAccessException", "GET", "/accounts", nil)
	e.refused(401, "InvalidAccessException", "DELETE", "/accounts", nil)
	e.ok("POST", "/accounts", map[string]any{})
	hub := e.ok("GET", "/accounts", nil)
	want := map[string]any{"HubArn": shTestHub, "SubscribedAt": "2026-11-06T12:00:00.123Z", "AutoEnableControls": true, "ControlFindingGenerator": "SECURITY_CONTROL"}
	if fmt.Sprint(hub.body) != fmt.Sprint(want) {
		t.Fatalf("DescribeHub = %v, want %v", hub.body, want)
	}
	if got := e.ok("GET", "/accounts?HubArn="+shTestHub, nil); got.body["HubArn"] != shTestHub {
		t.Fatal(got.raw)
	}
	e.refused(404, "ResourceNotFoundException", "GET", "/accounts?HubArn=arn:aws:securityhub:us-east-1:000000000000:hub/other", nil)
	e.refused(409, "ResourceConflictException", "POST", "/accounts", map[string]any{})
	// EnableSecurityHub enables the two standards its documentation names.
	enabled := shList(e.ok("POST", "/standards/get", map[string]any{}), "StandardsSubscriptions")
	if len(enabled) != 2 || enabled[0]["StandardsArn"] != shFSBP || enabled[1]["StandardsArn"] != shCIS {
		t.Fatalf("default standards = %v", enabled)
	}
	// The other Region has no hub and is not touched by this one.
	if r := e.in("ap-northeast-1", "GET", "/accounts", nil); r.status != 401 || r.code() != "InvalidAccessException" {
		t.Fatalf("peer Region: %d %s", r.status, r.raw)
	}
	if r := e.in("ap-northeast-1", "POST", "/accounts", map[string]any{"EnableDefaultStandards": false, "ControlFindingGenerator": "STANDARD_CONTROL"}); r.status != 200 {
		t.Fatal(r.raw)
	}
	peer := e.in("ap-northeast-1", "GET", "/accounts", nil)
	if peer.body["HubArn"] != "arn:aws:securityhub:ap-northeast-1:000000000000:hub/default" || peer.body["ControlFindingGenerator"] != "STANDARD_CONTROL" {
		t.Fatal(peer.raw)
	}
	if got := shList(e.in("ap-northeast-1", "POST", "/standards/get", map[string]any{}), "StandardsSubscriptions"); len(got) != 0 {
		t.Fatalf("EnableDefaultStandards false enabled %v", got)
	}
	e.ok("DELETE", "/accounts", nil)
	e.refused(401, "InvalidAccessException", "GET", "/accounts", nil)
	e.refused(401, "InvalidAccessException", "DELETE", "/accounts", nil)
	if peer := e.in("ap-northeast-1", "GET", "/accounts", nil); peer.status != 200 {
		t.Fatalf("disabling us-east-1 disabled the peer Region: %s", peer.raw)
	}
	// Disabling removed the standards; enabling again starts from the request.
	e.enable(nil)
	if got := shList(e.ok("POST", "/standards/get", map[string]any{}), "StandardsSubscriptions"); len(got) != 0 {
		t.Fatalf("standards survived DisableSecurityHub: %v", got)
	}
}

func TestSecurityHubHubTagsFollowTheOfficialKeyPattern(t *testing.T) {
	e := newSecurityHub(t)
	tagPath := "/tags/" + strings.ReplaceAll(shTestHub, "/", "%2F")
	e.refused(404, "ResourceNotFoundException", "GET", tagPath, nil)
	for _, key := range []string{"has space", "k@x", "aws:reserved", "日本"} {
		e.refused(400, "ValidationException", "POST", "/accounts", map[string]any{"Tags": map[string]any{key: "v"}})
	}
	e.ok("POST", "/accounts", map[string]any{"EnableDefaultStandards": false, "Tags": map[string]any{"team": "blue", "a+b-c=d._:/9": ""}})
	if got := e.ok("GET", tagPath, nil).body["Tags"]; fmt.Sprint(got) != fmt.Sprint(map[string]any{"team": "blue", "a+b-c=d._:/9": ""}) {
		t.Fatalf("tags = %v", got)
	}
	for _, key := range []string{"has space", "k@x", "aws:reserved"} {
		e.refused(400, "InvalidInputException", "POST", tagPath, map[string]any{"Tags": map[string]any{key: "v"}})
	}
	e.ok("POST", tagPath, map[string]any{"Tags": map[string]any{"team": "red", "stage": "prod"}})
	e.ok("DELETE", tagPath+"?tagKeys=a%2Bb-c%3Dd._%3A%2F9&tagKeys=absent", nil)
	if got := e.ok("GET", tagPath, nil).body["Tags"]; fmt.Sprint(got) != fmt.Sprint(map[string]any{"team": "red", "stage": "prod"}) {
		t.Fatalf("tags = %v", got)
	}
	e.refused(400, "InvalidInputException", "DELETE", tagPath+"?tagKeys=has%20space", nil)
	many := map[string]any{}
	for i := 0; i < 49; i++ {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	e.refused(400, "InvalidInputException", "POST", tagPath, map[string]any{"Tags": many})
	delete(many, "k0")
	e.ok("POST", tagPath, map[string]any{"Tags": many})
	// Only the hub of this account and Region is taggable.
	for _, arn := range []string{"arn:aws:securityhub:ap-northeast-1:000000000000:hub/default", "arn:aws:securityhub:us-east-1:000000000000:action/custom/x"} {
		other := "/tags/" + strings.ReplaceAll(arn, "/", "%2F")
		e.refused(404, "ResourceNotFoundException", "GET", other, nil)
		e.refused(404, "ResourceNotFoundException", "POST", other, map[string]any{"Tags": map[string]any{"k": "v"}})
	}
	e.ok("DELETE", "/accounts", nil)
	e.refused(404, "ResourceNotFoundException", "POST", tagPath, map[string]any{"Tags": map[string]any{"k": "v"}})
	e.enable(nil)
	if got := e.ok("GET", tagPath, nil).body["Tags"]; fmt.Sprint(got) != "map[]" {
		t.Fatalf("tags survived DisableSecurityHub: %v", got)
	}
}

func TestSecurityHubStandardsCatalogueSubscriptionsAndPaging(t *testing.T) {
	e := newSecurityHub(t)
	e.refused(401, "InvalidAccessException", "GET", "/standards", nil)
	e.refused(401, "InvalidAccessException", "POST", "/standards/register", map[string]any{"StandardsSubscriptionRequests": []any{map[string]any{"StandardsArn": shPCI}}})
	e.refused(401, "InvalidAccessException", "POST", "/standards/get", map[string]any{})
	e.refused(401, "InvalidAccessException", "POST", "/standards/deregister", map[string]any{"StandardsSubscriptionArns": []any{shTestSub + "pci-dss/v/3.2.1"}})
	e.enable(nil)
	standards := shList(e.ok("GET", "/standards", nil), "Standards")
	if len(standards) != 3 || standards[0]["StandardsArn"] != shFSBP || standards[1]["StandardsArn"] != shCIS || standards[2]["StandardsArn"] != shPCI ||
		standards[0]["EnabledByDefault"] != true || standards[2]["EnabledByDefault"] != false || standards[2]["Name"] != "PCI DSS v3.2.1" ||
		!strings.HasPrefix(standards[1]["Description"].(string), "The Center for Internet Security") {
		t.Fatalf("standards = %v", standards)
	}
	first := e.ok("GET", "/standards?MaxResults=2", nil)
	token, _ := first.body["NextToken"].(string)
	if len(shList(first, "Standards")) != 2 || token == "" {
		t.Fatal(first.raw)
	}
	rest := e.ok("GET", "/standards?MaxResults=2&NextToken="+token, nil)
	if got := shList(rest, "Standards"); len(got) != 1 || got[0]["StandardsArn"] != shPCI || rest.body["NextToken"] != nil {
		t.Fatal(rest.raw)
	}
	e.refused(400, "InvalidInputException", "GET", "/standards?NextToken="+strings.Repeat("0", 32), nil)
	e.refused(400, "InvalidInputException", "POST", "/standards/get", map[string]any{"NextToken": token})

	register := func(arns ...string) map[string]any {
		requests := []any{}
		for _, arn := range arns {
			requests = append(requests, map[string]any{"StandardsArn": arn})
		}
		return map[string]any{"StandardsSubscriptionRequests": requests}
	}
	// A request with one unknown standard enables none of its standards.
	e.refused(400, "InvalidInputException", "POST", "/standards/register", register(shPCI, "arn:aws:securityhub:us-east-1::standards/nist-800-53/v/5.0.0"))
	e.refused(400, "InvalidInputException", "POST", "/standards/register", register("arn:aws:securityhub:ap-northeast-1::standards/pci-dss/v/3.2.1"))
	e.refused(400, "InvalidInputException", "POST", "/standards/register", register(shPCI, shPCI))
	e.refused(400, "InvalidInputException", "POST", "/standards/register", map[string]any{"StandardsSubscriptionRequests": []any{map[string]any{"StandardsArn": shPCI, "StandardsInput": map[string]any{"k": "v"}}}})
	got := shList(e.ok("POST", "/standards/register", register(shPCI, shCIS)), "StandardsSubscriptions")
	wantPCI := map[string]any{"StandardsSubscriptionArn": shTestSub + "pci-dss/v/3.2.1", "StandardsArn": shPCI, "StandardsInput": map[string]any{}, "StandardsStatus": "READY", "StandardsControlsUpdatable": "READY_FOR_UPDATES"}
	if len(got) != 2 || fmt.Sprint(got[0]) != fmt.Sprint(wantPCI) || got[1]["StandardsSubscriptionArn"] != shTestSub+"cis-aws-foundations-benchmark/v/1.2.0" {
		t.Fatalf("BatchEnableStandards = %v", got)
	}
	// Enabling an enabled standard keeps the subscription and its enable time.
	before := e.dump()
	e.now = e.now.Add(time.Hour)
	e.ok("POST", "/standards/register", register(shPCI))
	if e.dump() != before {
		t.Fatal("re-enabling a standard changed its subscription")
	}
	all := shList(e.ok("POST", "/standards/get", map[string]any{}), "StandardsSubscriptions")
	if len(all) != 2 || all[0]["StandardsArn"] != shCIS || all[1]["StandardsArn"] != shPCI || all[1]["StandardsStatus"] != "READY" {
		t.Fatalf("GetEnabledStandards = %v", all)
	}
	one := shList(e.ok("POST", "/standards/get", map[string]any{"StandardsSubscriptionArns": []any{shTestSub + "pci-dss/v/3.2.1", shTestSub + "aws-foundational-security-best-practices/v/1.0.0"}}), "StandardsSubscriptions")
	if len(one) != 1 || one[0]["StandardsArn"] != shPCI {
		t.Fatalf("filtered GetEnabledStandards = %v", one)
	}
	page := e.ok("POST", "/standards/get", map[string]any{"MaxResults": 1})
	next, _ := page.body["NextToken"].(string)
	if got := shList(page, "StandardsSubscriptions"); len(got) != 1 || got[0]["StandardsArn"] != shCIS || next == "" {
		t.Fatal(page.raw)
	}
	if got := shList(e.ok("POST", "/standards/get", map[string]any{"MaxResults": 1, "NextToken": next}), "StandardsSubscriptions"); len(got) != 1 || got[0]["StandardsArn"] != shPCI {
		t.Fatalf("second page = %v", got)
	}
	// The token of one filter does not continue another.
	e.refused(400, "InvalidInputException", "POST", "/standards/get", map[string]any{"NextToken": next, "StandardsSubscriptionArns": []any{shTestSub + "pci-dss/v/3.2.1"}})
	// The peer Region sees its own catalogue ARNs and no subscription.
	e.in("ap-northeast-1", "POST", "/accounts", map[string]any{"EnableDefaultStandards": false})
	if peer := shList(e.in("ap-northeast-1", "GET", "/standards", nil), "Standards"); peer[0]["StandardsArn"] != "arn:aws:securityhub:ap-northeast-1::standards/aws-foundational-security-best-practices/v/1.0.0" || peer[1]["StandardsArn"] != shCIS {
		t.Fatalf("peer standards = %v", peer)
	}
	if peer := shList(e.in("ap-northeast-1", "POST", "/standards/get", map[string]any{}), "StandardsSubscriptions"); len(peer) != 0 {
		t.Fatalf("peer Region sees %v", peer)
	}
	deregister := func(paths ...string) map[string]any {
		arns := []any{}
		for _, path := range paths {
			arns = append(arns, shTestSub+path)
		}
		return map[string]any{"StandardsSubscriptionArns": arns}
	}
	// FSBP is not enabled: the request removes neither standard.
	e.refused(400, "InvalidInputException", "POST", "/standards/deregister", deregister("pci-dss/v/3.2.1", "aws-foundational-security-best-practices/v/1.0.0"))
	e.refused(400, "InvalidInputException", "POST", "/standards/deregister", deregister("pci-dss/v/3.2.1", "pci-dss/v/3.2.1"))
	e.refused(400, "InvalidInputException", "POST", "/standards/deregister", deregister("unknown/v/1"))
	gone := shList(e.ok("POST", "/standards/deregister", deregister("pci-dss/v/3.2.1")), "StandardsSubscriptions")
	if len(gone) != 1 || gone[0]["StandardsStatus"] != "DELETING" || gone[0]["StandardsArn"] != shPCI || gone[0]["StandardsControlsUpdatable"] != nil {
		t.Fatalf("BatchDisableStandards = %v", gone)
	}
	if left := shList(e.ok("POST", "/standards/get", map[string]any{}), "StandardsSubscriptions"); len(left) != 1 || left[0]["StandardsArn"] != shCIS {
		t.Fatalf("after disable = %v", left)
	}
}

func shControlPath(arn string) string { return "/standards/controls/" + arn }

func TestSecurityHubControlsAreListedFromTheCatalogueAndKeepTheirStatus(t *testing.T) {
	e := newSecurityHub(t)
	cis := shTestSub + "cis-aws-foundations-benchmark/v/1.2.0"
	fsbp := shTestSub + "aws-foundational-security-best-practices/v/1.0.0"
	e.refused(401, "InvalidAccessException", "GET", shControlPath(cis), nil)
	e.enable(nil)
	e.refused(404, "ResourceNotFoundException", "GET", shControlPath(cis), nil)
	e.refused(404, "ResourceNotFoundException", "GET", shControlPath(shTestSub+"unknown/v/1"), nil)
	e.ok("POST", "/standards/register", map[string]any{"StandardsSubscriptionRequests": []any{map[string]any{"StandardsArn": shCIS}, map[string]any{"StandardsArn": shFSBP}}})
	controls := shList(e.ok("GET", shControlPath(cis), nil), "Controls")
	if len(controls) != 43 {
		t.Fatalf("CIS v1.2.0 lists %d controls", len(controls))
	}
	want := map[string]any{"StandardsControlArn": "arn:aws:securityhub:us-east-1:000000000000:control/cis-aws-foundations-benchmark/v/1.2.0/1.1", "ControlStatus": "ENABLED",
		"ControlStatusUpdatedAt": "2026-11-06T12:00:00.123Z", "ControlId": "1.1", "Title": "Avoid the use of the root user", "SeverityRating": "LOW"}
	if fmt.Sprint(controls[0]) != fmt.Sprint(want) {
		t.Fatalf("first control = %v", controls[0])
	}
	// FSBP is longer than one page: every control is listed once.
	seen, token, pages := map[string]bool{}, "", 0
	for {
		path := shControlPath(fsbp) + "?MaxResults=100"
		if token != "" {
			path += "&NextToken=" + token
		}
		page := e.ok("GET", path, nil)
		for _, control := range shList(page, "Controls") {
			id := control["ControlId"].(string)
			if seen[id] || !regexp.MustCompile(`^(LOW|MEDIUM|HIGH|CRITICAL)$`).MatchString(control["SeverityRating"].(string)) || control["Title"] == "" {
				t.Fatalf("control %v is repeated or incomplete", control)
			}
			seen[id] = true
		}
		pages++
		if token, _ = page.body["NextToken"].(string); token == "" {
			break
		}
	}
	if len(seen) != 368 || pages != 4 || !seen["ACM.1"] || !seen["IAM.6"] {
		t.Fatalf("FSBP: %d controls in %d pages", len(seen), pages)
	}
	if page := shList(e.ok("GET", shControlPath(fsbp), nil), "Controls"); len(page) != 100 {
		t.Fatalf("default page holds %d controls", len(page))
	}
	// A token of one subscription does not continue another.
	first := e.ok("GET", shControlPath(fsbp)+"?MaxResults=5", nil)
	e.refused(400, "InvalidInputException", "GET", shControlPath(cis)+"?NextToken="+first.body["NextToken"].(string), nil)

	control := "/standards/control/arn:aws:securityhub:us-east-1:000000000000:control/cis-aws-foundations-benchmark/v/1.2.0/1.10"
	e.refused(400, "InvalidInputException", "PATCH", control, map[string]any{})
	e.refused(400, "InvalidInputException", "PATCH", control, map[string]any{"DisabledReason": "no status"})
	e.refused(400, "InvalidInputException", "PATCH", control, map[string]any{"ControlStatus": "DISABLED"})
	e.refused(404, "ResourceNotFoundException", "PATCH", control+"0", map[string]any{"ControlStatus": "ENABLED"})
	e.refused(404, "ResourceNotFoundException", "PATCH", "/standards/control/arn:aws:securityhub:us-east-1:000000000000:control/pci-dss/v/3.2.1/PCI.CW.1", map[string]any{"ControlStatus": "ENABLED"})
	e.refused(404, "ResourceNotFoundException", "PATCH", strings.Replace(control, "us-east-1", "ap-northeast-1", 1), map[string]any{"ControlStatus": "ENABLED"})
	e.now = e.now.Add(90 * time.Minute)
	if r := e.ok("PATCH", control, map[string]any{"ControlStatus": "DISABLED", "DisabledReason": "Not applicable"}); r.raw != "{}" {
		t.Fatalf("UpdateStandardsControl body %q", r.raw)
	}
	find := func(id string) map[string]any {
		for _, c := range shList(e.ok("GET", shControlPath(cis), nil), "Controls") {
			if c["ControlId"] == id {
				return c
			}
		}
		t.Fatalf("control %s is not listed", id)
		return nil
	}
	if c := find("1.10"); c["ControlStatus"] != "DISABLED" || c["DisabledReason"] != "Not applicable" || c["ControlStatusUpdatedAt"] != "2026-11-06T13:30:00.123Z" {
		t.Fatalf("disabled control = %v", c)
	}
	if c := find("1.11"); c["ControlStatus"] != "ENABLED" || c["DisabledReason"] != nil || c["ControlStatusUpdatedAt"] != "2026-11-06T12:00:00.123Z" {
		t.Fatalf("untouched control = %v", c)
	}
	// The reason is the reason of the most recent change, whatever the status.
	e.ok("PATCH", control, map[string]any{"ControlStatus": "ENABLED", "DisabledReason": "Back in scope"})
	if c := find("1.10"); c["ControlStatus"] != "ENABLED" || c["DisabledReason"] != "Back in scope" {
		t.Fatalf("re-enabled control = %v", c)
	}
	e.ok("PATCH", control, map[string]any{"ControlStatus": "DISABLED", "DisabledReason": "Again"})
	// The same control ID in the peer Region is another control.
	e.in("ap-northeast-1", "POST", "/accounts", map[string]any{})
	peer := shList(e.in("ap-northeast-1", "GET", shControlPath(strings.Replace(cis, "us-east-1", "ap-northeast-1", 1)), nil), "Controls")
	if len(peer) != 43 || peer[1]["ControlId"] != "1.10" || peer[1]["ControlStatus"] != "ENABLED" {
		t.Fatalf("peer control = %v", peer[1])
	}
	// Disabling the standard forgets the control settings.
	e.ok("POST", "/standards/deregister", map[string]any{"StandardsSubscriptionArns": []any{cis}})
	e.refused(404, "ResourceNotFoundException", "PATCH", control, map[string]any{"ControlStatus": "ENABLED"})
	e.ok("POST", "/standards/register", map[string]any{"StandardsSubscriptionRequests": []any{map[string]any{"StandardsArn": shCIS}}})
	if c := find("1.10"); c["ControlStatus"] != "ENABLED" || c["DisabledReason"] != nil {
		t.Fatalf("control after re-enabling the standard = %v", c)
	}
}

func TestSecurityHubControlCatalogueIsConsistent(t *testing.T) {
	for _, standard := range shStandards {
		seen := map[string]bool{}
		for _, control := range shControls[standard.key] {
			if seen[control.id] || control.title == "" || strings.ContainsAny(control.id, "/ ") {
				t.Fatalf("%s control %q is repeated, untitled or not usable in an ARN", standard.key, control.id)
			}
			seen[control.id] = true
		}
		if len(seen) == 0 {
			t.Fatalf("standard %s has no control", standard.key)
		}
	}
	if len(shControls) != len(shStandards) {
		t.Fatal("a control list has no standard")
	}
}

func TestSecurityHubMembersAreRecordsThatAreNeverInvited(t *testing.T) {
	e := newSecurityHub(t)
	create := func(accounts ...any) map[string]any {
		details := []any{}
		for _, account := range accounts {
			if text, plain := account.(string); plain {
				account = map[string]any{"AccountId": text}
			}
			details = append(details, account)
		}
		return map[string]any{"AccountDetails": details}
	}
	e.refused(401, "InvalidAccessException", "POST", "/members", create("111111111111"))
	e.refused(401, "InvalidAccessException", "GET", "/members", nil)
	e.refused(401, "InvalidAccessException", "POST", "/members/get", map[string]any{"AccountIds": []any{"111111111111"}})
	e.refused(401, "InvalidAccessException", "POST", "/members/delete", map[string]any{"AccountIds": []any{"111111111111"}})
	e.enable(nil)
	for _, bad := range []string{"11111111111", "1111111111111", "11111111111a", "１２３４５６７８９０１２"} {
		e.refused(400, "InvalidInputException", "POST", "/members", create("222222222222", bad))
		e.refused(400, "InvalidInputException", "POST", "/members/get", map[string]any{"AccountIds": []any{bad}})
		e.refused(400, "InvalidInputException", "POST", "/members/delete", map[string]any{"AccountIds": []any{bad}})
	}
	e.refused(400, "InvalidInputException", "POST", "/members/get", map[string]any{"AccountIds": []any{}})
	created := e.ok("POST", "/members", create("111111111111", map[string]any{"AccountId": "222222222222", "Email": "sec@example.com"}, "000000000000", "111111111111"))
	unprocessed := shList(created, "UnprocessedAccounts")
	if len(unprocessed) != 2 || unprocessed[0]["AccountId"] != "000000000000" || unprocessed[1]["AccountId"] != "111111111111" || unprocessed[1]["ProcessingResult"] == "" {
		t.Fatalf("UnprocessedAccounts = %v", unprocessed)
	}
	e.now = e.now.Add(time.Minute)
	if again := shList(e.ok("POST", "/members", create("222222222222")), "UnprocessedAccounts"); len(again) != 1 || again[0]["AccountId"] != "222222222222" {
		t.Fatalf("second CreateMembers = %v", again)
	}
	got := e.ok("POST", "/members/get", map[string]any{"AccountIds": []any{"222222222222", "333333333333", "222222222222"}})
	want := map[string]any{"AccountId": "222222222222", "Email": "sec@example.com", "MasterId": "000000000000", "AdministratorId": "000000000000", "MemberStatus": "Created", "UpdatedAt": "2026-11-06T12:00:00.123Z"}
	if members := shList(got, "Members"); len(members) != 1 || fmt.Sprint(members[0]) != fmt.Sprint(want) {
		t.Fatalf("GetMembers = %s", got.raw)
	}
	if missing := shList(got, "UnprocessedAccounts"); len(missing) != 1 || missing[0]["AccountId"] != "333333333333" {
		t.Fatalf("GetMembers unprocessed = %s", got.raw)
	}
	// The default lists only associated members, and no member is associated.
	for _, path := range []string{"/members", "/members?OnlyAssociated=true"} {
		if listed := e.ok("GET", path, nil); listed.raw != `{"Members":[]}` {
			t.Fatalf("%s = %s", path, listed.raw)
		}
	}
	all := shList(e.ok("GET", "/members?OnlyAssociated=false", nil), "Members")
	if len(all) != 2 || all[0]["AccountId"] != "111111111111" || all[0]["Email"] != nil || all[1]["AccountId"] != "222222222222" {
		t.Fatalf("ListMembers = %v", all)
	}
	e.ok("POST", "/members", create("333333333333"))
	var listed []string
	var tokens []string
	token := ""
	for {
		path := "/members?OnlyAssociated=false&MaxResults=1"
		if token != "" {
			path += "&NextToken=" + token
		}
		page := e.ok("GET", path, nil)
		for _, member := range shList(page, "Members") {
			listed = append(listed, member["AccountId"].(string))
		}
		if token, _ = page.body["NextToken"].(string); token == "" {
			break
		}
		tokens = append(tokens, token)
	}
	if strings.Join(listed, ",") != "111111111111,222222222222,333333333333" || len(tokens) != 2 {
		t.Fatalf("paged members = %v with %d tokens", listed, len(tokens))
	}
	e.refused(400, "InvalidInputException", "GET", "/members?NextToken="+tokens[0], nil)
	e.refused(400, "InvalidInputException", "GET", "/members?OnlyAssociated=false&NextToken=nonsense", nil)
	// The peer Region has its own members.
	e.in("ap-northeast-1", "POST", "/accounts", map[string]any{"EnableDefaultStandards": false})
	if peer := e.in("ap-northeast-1", "GET", "/members?OnlyAssociated=false", nil); peer.raw != `{"Members":[]}` {
		t.Fatalf("peer members = %s", peer.raw)
	}
	deleted := shList(e.ok("POST", "/members/delete", map[string]any{"AccountIds": []any{"111111111111", "444444444444", "111111111111"}}), "UnprocessedAccounts")
	if len(deleted) != 1 || deleted[0]["AccountId"] != "444444444444" {
		t.Fatalf("DeleteMembers = %v", deleted)
	}
	if left := shList(e.ok("GET", "/members?OnlyAssociated=false", nil), "Members"); len(left) != 2 || left[0]["AccountId"] != "222222222222" {
		t.Fatalf("after delete = %v", left)
	}
	e.ok("DELETE", "/accounts", nil)
	e.enable(nil)
	if left := e.ok("GET", "/members?OnlyAssociated=false", nil); left.raw != `{"Members":[]}` {
		t.Fatalf("members survived DisableSecurityHub: %s", left.raw)
	}
}

func TestSecurityHubMemberQuotaIsCountedInTheWriteTransaction(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	tx, err := e.store.Database().Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < shMemberQuota-1; i++ {
		if _, err := tx.Exec("INSERT INTO aws_securityhub_member(region,account_id,email,updated_ms) VALUES('us-east-1',?,'',0)", fmt.Sprintf("9%011d", i)); err != nil {
			t.Fatal(err)
		}
	}
	// Members of another Region do not count.
	if _, err := tx.Exec("INSERT INTO aws_securityhub_member(region,account_id,email,updated_ms) VALUES('ap-northeast-1','111111111111','',0)"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	two := map[string]any{"AccountDetails": []any{map[string]any{"AccountId": "111111111111"}, map[string]any{"AccountId": "222222222222"}}}
	e.refused(429, "LimitExceededException", "POST", "/members", two)
	e.ok("POST", "/members", map[string]any{"AccountDetails": []any{map[string]any{"AccountId": "111111111111"}}})
	e.refused(429, "LimitExceededException", "POST", "/members", map[string]any{"AccountDetails": []any{map[string]any{"AccountId": "222222222222"}}})
}

// shOperation is one bound native operation with a valid request.
type shOperation struct {
	name, method, path string
	input              any
	resource           string
}

func shOperations() []shOperation {
	cis := shTestSub + "cis-aws-foundations-benchmark/v/1.2.0"
	tagPath := "/tags/" + strings.ReplaceAll(shTestHub, "/", "%2F")
	return []shOperation{
		{"DescribeHub", "GET", "/accounts", nil, shTestHub},
		{"ListTagsForResource", "GET", tagPath, nil, shTestHub},
		{"TagResource", "POST", tagPath, map[string]any{"Tags": map[string]any{"k": "v"}}, shTestHub},
		{"UntagResource", "DELETE", tagPath + "?tagKeys=k", nil, shTestHub},
		{"DescribeStandards", "GET", "/standards", nil, shTestHub},
		{"BatchEnableStandards", "POST", "/standards/register", map[string]any{"StandardsSubscriptionRequests": []any{map[string]any{"StandardsArn": shPCI}}}, shTestHub},
		{"GetEnabledStandards", "POST", "/standards/get", map[string]any{}, shTestHub},
		{"DescribeStandardsControls", "GET", shControlPath(cis), nil, shTestHub},
		{"UpdateStandardsControl", "PATCH", "/standards/control/arn:aws:securityhub:us-east-1:000000000000:control/cis-aws-foundations-benchmark/v/1.2.0/1.1", map[string]any{"ControlStatus": "DISABLED", "DisabledReason": "r"}, shTestHub},
		{"BatchDisableStandards", "POST", "/standards/deregister", map[string]any{"StandardsSubscriptionArns": []any{cis}}, shTestHub},
		{"CreateMembers", "POST", "/members", map[string]any{"AccountDetails": []any{map[string]any{"AccountId": "111111111111"}}}, shTestHub},
		{"GetMembers", "POST", "/members/get", map[string]any{"AccountIds": []any{"111111111111"}}, shTestHub},
		{"ListMembers", "GET", "/members?OnlyAssociated=false", nil, shTestHub},
		{"DeleteMembers", "POST", "/members/delete", map[string]any{"AccountIds": []any{"111111111111"}}, shTestHub},
		{"BatchImportFindings", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("f-1")}}, shTestProduct},
		{"GetFindings", "POST", "/findings", map[string]any{}, shTestHub},
		{"BatchUpdateFindings", "PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": []any{map[string]any{"Id": "f-1", "ProductArn": shTestProduct}}, "Confidence": 1}, shTestHub},
		{"DisableSecurityHub", "DELETE", "/accounts", nil, shTestHub},
	}
}

func TestSecurityHubAuthorizesEachOperationBeforeDisclosureOrChange(t *testing.T) {
	operations := append([]shOperation{{"EnableSecurityHub", "POST", "/accounts", map[string]any{}, shTestHub}}, shOperations()...)
	bound := map[string]bool{"CreateActionTarget": true, "DescribeActionTargets": true, "UpdateActionTarget": true, "DeleteActionTarget": true,
		"CreateInsight": true, "GetInsights": true, "UpdateInsight": true, "DeleteInsight": true}
	for _, op := range operations {
		bound[op.name] = true
	}
	for i := range securityHub.Ops {
		if !bound[securityHub.Ops[i].Name] {
			t.Fatalf("operation %s has no authorization case", securityHub.Ops[i].Name)
		}
	}
	// Allowed: each operation asks exactly once, for its own action on the
	// resource the service authorization reference lists.
	e := newSecurityHub(t)
	for _, op := range operations {
		e.calls = nil
		if r := e.call(op.method, op.path, op.input); r.status != 200 {
			t.Fatalf("%s: %d %s", op.name, r.status, r.raw)
		}
		if want := "securityhub:" + op.name + " " + op.resource; len(e.calls) != 1 || e.calls[0] != want {
			t.Fatalf("%s authorized %v, want [%s]", op.name, e.calls, want)
		}
	}
	for _, decision := range []string{"implicitDeny", "explicit-deny"} {
		for _, hub := range []bool{false, true} {
			for _, op := range operations {
				e := newSecurityHub(t)
				if hub {
					e.ok("POST", "/accounts", map[string]any{})
					e.ok("POST", "/members", map[string]any{"AccountDetails": []any{map[string]any{"AccountId": "111111111111"}}})
					e.ok("POST", "/findings/import", map[string]any{"Findings": []any{shFinding("f-1")}})
				}
				e.decide = func(action, _ string) string {
					if action == "securityhub:"+op.name {
						return decision
					}
					return "allowed"
				}
				// The denial is the same whether or not the hub, the member or
				// the finding exists, so it discloses none of them.
				r := e.refused(403, "AccessDeniedException", op.method, op.path, op.input)
				if got := r.header.Get("X-Simulator-IAM-Decision"); got != decision {
					t.Fatalf("%s decision header %q", op.name, got)
				}
			}
		}
	}
}

func TestSecurityHubImportAuthorizesEveryProductARNOfTheRequest(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	foreign := "arn:aws:securityhub:us-east-1::product/aws/guardduty"
	batch := map[string]any{"Findings": []any{shFinding("a"), shFinding("b", "ProductArn", foreign), shFinding("c")}}
	e.calls = nil
	e.ok("POST", "/findings/import", batch)
	if len(e.calls) != 2 || e.calls[0] != "securityhub:BatchImportFindings "+shTestProduct || e.calls[1] != "securityhub:BatchImportFindings "+foreign {
		t.Fatalf("authorized %v", e.calls)
	}
	// A denial on one product ARN refuses the whole request, also the findings
	// of the allowed product.
	e.decide = func(_, resource string) string {
		if resource == foreign {
			return "explicit-deny"
		}
		return "allowed"
	}
	e.refused(403, "AccessDeniedException", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("new"), shFinding("d", "ProductArn", foreign)}})
}

func TestSecurityHubStateSurvivesRestart(t *testing.T) {
	e := newSecurityHub(t)
	tagPath := "/tags/" + strings.ReplaceAll(shTestHub, "/", "%2F")
	e.ok("POST", "/accounts", map[string]any{"Tags": map[string]any{"team": "blue"}, "ControlFindingGenerator": "STANDARD_CONTROL"})
	control := "/standards/control/arn:aws:securityhub:us-east-1:000000000000:control/cis-aws-foundations-benchmark/v/1.2.0/1.10"
	e.ok("PATCH", control, map[string]any{"ControlStatus": "DISABLED", "DisabledReason": "kept"})
	e.ok("POST", "/members", map[string]any{"AccountDetails": []any{map[string]any{"AccountId": "111111111111", "Email": "a@example.com"}}})
	e.ok("POST", "/findings/import", map[string]any{"Findings": []any{shFinding("kept", "Confidence", 10)}})
	e.ok("PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": []any{map[string]any{"Id": "kept", "ProductArn": shTestProduct}}, "Confidence": 77, "Note": map[string]any{"Text": "n", "UpdatedBy": "me"}})
	e.in("ap-northeast-1", "POST", "/accounts", map[string]any{"EnableDefaultStandards": false})
	e.in("ap-northeast-1", "DELETE", "/accounts", nil)
	paths := []string{"GET /accounts", "GET " + tagPath, "POST /standards/get", "GET " + shControlPath(shTestSub+"cis-aws-foundations-benchmark/v/1.2.0"), "GET /members?OnlyAssociated=false", "POST /findings"}
	read := func() string {
		var out []string
		for _, path := range paths {
			method, target, _ := strings.Cut(path, " ")
			var input any
			if method == "POST" {
				input = map[string]any{}
			}
			out = append(out, e.ok(method, target, input).raw)
		}
		return strings.Join(out, "\n")
	}
	before, state := read(), e.dump()
	e.restart()
	if after := read(); after != before {
		t.Fatalf("responses changed across a restart:\n%s\n---\n%s", before, after)
	}
	if e.dump() != state {
		t.Fatal("start-up changed stored state")
	}
	if r := e.in("ap-northeast-1", "GET", "/accounts", nil); r.status != 401 {
		t.Fatalf("a disabled hub came back enabled: %s", r.raw)
	}
	// The customer's change still shields Confidence from the provider.
	e.ok("POST", "/findings/import", map[string]any{"Findings": []any{shFinding("kept", "Confidence", 20, "UpdatedAt", "2026-11-06T11:30:00Z")}})
	if f := shFindings(e, nil)[0]; fmt.Sprint(f["Confidence"]) != "77" || fmt.Sprint(lookupPath(f, "FindingProviderFields.Confidence")) != "20" {
		t.Fatalf("after restart and re-import: %v", f)
	}
}

func TestSecurityHubLeavesUnboundOperationsUnimplementedAndOldRowsReadable(t *testing.T) {
	e := newSecurityHub(t)
	for _, request := range [][2]string{{"POST", "/members/invite"}, {"POST", "/members/disassociate"}, {"POST", "/findingHistory/get"}, {"POST", "/findingsv2"},
		{"POST", "/hubv2"}, {"GET", "/products"}, {"PATCH", "/accounts"}, {"GET", "/securityControls/definitions"}, {"GET", "/insights/results/arn:aws:securityhub:us-east-1:000000000000:insight/x"},
		{"POST", "/automationrules/create"}, {"PATCH", "/findings"}, {"GET", "/invitations"}, {"POST", "/productSubscriptions"}} {
		if r := e.call(request[0], request[1], map[string]any{}); r.status != 501 || r.code() != "UnknownOperationException" {
			t.Fatalf("%s %s: %d %s", request[0], request[1], r.status, r.raw)
		}
	}
	if e.dump() != "" {
		t.Fatal("start-up or an unimplemented operation stored a row")
	}
	// Rows as the previous version of the service stored them: a custom action
	// target and a custom insight, written without any hub.
	inject(t, e.store.Database(), `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES
		('securityhub','us-east-1','actionTarget','','ticket','ticket','arn:aws:securityhub:us-east-1:000000000000:action/custom/ticket','{"ActionTargetArn":"arn:aws:securityhub:us-east-1:000000000000:action/custom/ticket","Description":"Open a ticket","Id":"ticket","Name":"Ticket"}','{}',1,1),
		('securityhub','us-east-1','insight','','5f6c1b6e-3c1d-4b8e-9a51-0d6b1f2f3a4b','Open','arn:aws:securityhub:us-east-1:000000000000:insight/000000000000/custom/5f6c1b6e-3c1d-4b8e-9a51-0d6b1f2f3a4b','{"Filters":{"SeverityLabel":[{"Comparison":"EQUALS","Value":"HIGH"}]},"GroupByAttribute":"ResourceId","InsightArn":"arn:aws:securityhub:us-east-1:000000000000:insight/000000000000/custom/5f6c1b6e-3c1d-4b8e-9a51-0d6b1f2f3a4b","Name":"Open"}','{}',2,1)`)
	inject(t, e.store.Database(), "UPDATE aws_catalog_sequence SET next=3 WHERE id=1")
	e.restart()
	targets := shList(e.ok("POST", "/actionTargets/get", map[string]any{}), "ActionTargets")
	if len(targets) != 1 || targets[0]["ActionTargetArn"] != "arn:aws:securityhub:us-east-1:000000000000:action/custom/ticket" || targets[0]["Name"] != "Ticket" {
		t.Fatalf("stored action target = %v", targets)
	}
	insights := shList(e.ok("POST", "/insights/get", map[string]any{}), "Insights")
	if len(insights) != 1 || insights[0]["Name"] != "Open" || insights[0]["GroupByAttribute"] != "ResourceId" {
		t.Fatalf("stored insight = %v", insights)
	}
	// They stay usable with and without a hub, as before.
	e.ok("PATCH", "/actionTargets/arn:aws:securityhub:us-east-1:000000000000:action/custom/ticket", map[string]any{"Name": "Renamed"})
	e.enable(nil)
	e.ok("DELETE", "/accounts", nil)
	if targets := shList(e.ok("POST", "/actionTargets/get", map[string]any{}), "ActionTargets"); len(targets) != 1 || targets[0]["Name"] != "Renamed" {
		t.Fatalf("action target after hub changes = %v", targets)
	}
}

func TestSecurityHubConcurrentWritesNeverFailInternally(t *testing.T) {
	e := newSecurityHub(t)
	e.enable(nil)
	e.ok("POST", "/standards/register", map[string]any{"StandardsSubscriptionRequests": []any{map[string]any{"StandardsArn": shCIS}}})
	control := "/standards/control/arn:aws:securityhub:us-east-1:000000000000:control/cis-aws-foundations-benchmark/v/1.2.0/1.10"
	var wg sync.WaitGroup
	failures := make(chan string, 400)
	for worker := 0; worker < 16; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			requests := []shOperation{
				{"", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("shared", "UpdatedAt", fmt.Sprintf("2026-11-06T11:00:%02dZ", worker)), shFinding(fmt.Sprintf("own-%d", worker))}}, ""},
				{"", "PATCH", "/findings/batchupdate", map[string]any{"FindingIdentifiers": []any{map[string]any{"Id": "shared", "ProductArn": shTestProduct}}, "Confidence": worker}, ""},
				{"", "PATCH", control, map[string]any{"ControlStatus": "DISABLED", "DisabledReason": fmt.Sprint(worker)}, ""},
				{"", "POST", "/members", map[string]any{"AccountDetails": []any{map[string]any{"AccountId": "111111111111"}}}, ""},
				{"", "POST", "/members/delete", map[string]any{"AccountIds": []any{"111111111111"}}, ""},
				{"", "POST", "/findings", map[string]any{}, ""},
				{"", "POST", "/standards/register", map[string]any{"StandardsSubscriptionRequests": []any{map[string]any{"StandardsArn": shPCI}}}, ""},
			}
			for _, request := range requests {
				if r := e.call(request.method, request.path, request.input); r.status != 200 {
					failures <- fmt.Sprintf("%s %s: %d %s", request.method, request.path, r.status, r.raw)
				}
			}
		}()
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	if found := shFindings(e, nil); len(found) != 17 {
		t.Fatalf("%d findings after concurrent imports, want 17", len(found))
	}
	// Enabling a hub from many requests succeeds exactly once.
	e.ok("DELETE", "/accounts", nil)
	statuses := make(chan int, 16)
	for worker := 0; worker < 16; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- e.call("POST", "/accounts", map[string]any{}).status
		}()
	}
	wg.Wait()
	close(statuses)
	count := map[int]int{}
	for status := range statuses {
		count[status]++
	}
	if count[200] != 1 || count[409] != 15 {
		t.Fatalf("concurrent EnableSecurityHub statuses = %v", count)
	}
}

func TestSecurityHubWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for _, op := range shOperations() {
		if op.method == "GET" || op.name == "GetEnabledStandards" || op.name == "GetMembers" || op.name == "GetFindings" {
			continue
		}
		t.Run(op.name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				e := &shEnv{t: t, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
				e.serve(db)
				for _, setup := range []shOperation{
					{"", "POST", "/accounts", map[string]any{"Tags": map[string]any{"k": "v"}}, ""},
					{"", "POST", "/members", map[string]any{"AccountDetails": []any{map[string]any{"AccountId": "111111111111"}}}, ""},
					{"", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("f-1", "UpdatedAt", "2026-11-06T10:00:00Z")}}, ""},
				} {
					if op.name == "CreateMembers" && setup.path == "/members" {
						continue
					}
					if r := e.call(setup.method, setup.path, setup.input); r.status != 200 {
						t.Fatal(r.raw)
					}
				}
				return func(context.Context) error {
					if r := e.call(op.method, op.path, op.input); r.status != 200 {
						return fmt.Errorf("%d %s", r.status, r.raw)
					}
					return nil
				}
			})
		})
	}
}

func TestSecurityHubReEnablingIsAtomicUnderStorageFaults(t *testing.T) {
	sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
		e := &shEnv{t: t, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
		e.serve(db)
		for _, setup := range []shOperation{
			{"", "POST", "/accounts", map[string]any{}, ""},
			{"", "POST", "/findings/import", map[string]any{"Findings": []any{shFinding("old", "RecordState", "ARCHIVED")}}, ""},
			{"", "DELETE", "/accounts", nil, ""},
		} {
			if r := e.call(setup.method, setup.path, setup.input); r.status != 200 {
				t.Fatal(r.raw)
			}
		}
		e.now = e.now.Add(40 * 24 * time.Hour)
		return func(context.Context) error {
			if r := e.call("POST", "/accounts", map[string]any{"Tags": map[string]any{"k": "v"}}); r.status != 200 {
				return fmt.Errorf("%d %s", r.status, r.raw)
			}
			return nil
		}
	})
}

// The service authorization reference lists securityhub:TagResource as the
// dependent action of EnableSecurityHub: it is evaluated on the hub ARN when
// the request carries tags, and only then.
func TestSecurityHubEnableWithTagsAuthorizesTagResource(t *testing.T) {
	tagPath := "/tags/" + strings.ReplaceAll(shTestHub, "/", "%2F")
	e := newSecurityHub(t)
	e.calls = nil
	e.ok("POST", "/accounts", map[string]any{"EnableDefaultStandards": false, "Tags": map[string]any{"team": "blue"}})
	if want := []string{"securityhub:EnableSecurityHub " + shTestHub, "securityhub:TagResource " + shTestHub}; fmt.Sprint(e.calls) != fmt.Sprint(want) {
		t.Fatalf("authorized %v, want %v", e.calls, want)
	}
	if tags := e.ok("GET", tagPath, nil).body["Tags"].(map[string]any); tags["team"] != "blue" {
		t.Fatalf("tags %v", tags)
	}
	// Without tags TagResource is not asked (the model refuses an empty map).
	for _, input := range []map[string]any{{"EnableDefaultStandards": false}} {
		e := newSecurityHub(t)
		e.decide = func(action, _ string) string {
			if action == "securityhub:TagResource" {
				return "explicit-deny"
			}
			return "allowed"
		}
		e.calls = nil
		e.ok("POST", "/accounts", input)
		if len(e.calls) != 1 {
			t.Fatalf("authorized %v", e.calls)
		}
	}
	// A denied TagResource refuses the request and enables nothing.
	for _, decision := range []string{"implicitDeny", "explicit-deny"} {
		e := newSecurityHub(t)
		e.decide = func(action, _ string) string {
			if action == "securityhub:TagResource" {
				return decision
			}
			return "allowed"
		}
		r := e.refused(403, "AccessDeniedException", "POST", "/accounts", map[string]any{"Tags": map[string]any{"a": "b"}})
		if got := r.header.Get("X-Simulator-IAM-Decision"); got != decision {
			t.Fatalf("decision header %q", got)
		}
		e.decide = nil
		e.refused(401, "InvalidAccessException", "GET", "/accounts", nil)
	}
}

// The served reference lists, for each bound operation, the status of every
// exception the wire answers: 401 InvalidAccessException, 409
// ResourceConflictException and 429 LimitExceededException included.
func TestSecurityHubServedReferenceListsTheWireStatuses(t *testing.T) {
	e := newSecurityHub(t)
	document := e.engine.OpenAPI()["securityhub"]
	model := e.engine.bindings[0].model
	operations := map[string]map[string]any{}
	for _, item := range document["paths"].(map[string]any) {
		for _, entry := range item.(map[string]any) {
			if operation, ok := entry.(map[string]any); ok {
				if summary, ok := operation["summary"].(string); ok {
					operations[summary] = operation["responses"].(map[string]any)
				}
			}
		}
	}
	for i := range securityHub.Ops {
		name := securityHub.Ops[i].Name
		responses := operations[name]
		if responses == nil {
			t.Fatalf("%s is not in the served reference", name)
		}
		for _, status := range []string{"200", "400", "403"} {
			if responses[status] == nil {
				t.Errorf("%s lists no %s", name, status)
			}
		}
		for _, exception := range model.Operations[name].Errors {
			if code := model.shape(exception).Error.HTTPStatus; code < 500 && responses[fmt.Sprint(code)] == nil {
				t.Errorf("%s lists no %d for %s", name, code, exception)
			}
		}
	}
	for name, status := range map[string]string{"DescribeHub": "401", "EnableSecurityHub": "409", "CreateMembers": "429"} {
		if operations[name][status] == nil {
			t.Errorf("%s lists no %s", name, status)
		}
	}
	// The wire answers those statuses.
	e.refused(401, "InvalidAccessException", "GET", "/accounts", nil)
	e.enable(nil)
	e.refused(409, "ResourceConflictException", "POST", "/accounts", map[string]any{})
}
