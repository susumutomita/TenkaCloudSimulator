package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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

// a2iFake writes output.json into a table of the same database, so a refused
// completion is observed to leave nothing behind.
type a2iFake struct {
	mu     sync.Mutex
	refuse string
}

func (f *a2iFake) write(ctx context.Context, tx *sql.Tx, o A2IOutput) error {
	f.mu.Lock()
	refuse := f.refuse
	f.mu.Unlock()
	if _, err := tx.ExecContext(ctx, "INSERT INTO a2i_fake_objects(bucket,key,data,role) VALUES(?,?,?,?)", o.Bucket, o.Key, o.Data, o.Role); err != nil {
		return err
	}
	if refuse != "" {
		// Refused after writing, as a full store refuses: the caller must roll back.
		return &A2IProblem{Message: refuse}
	}
	return nil
}

type a2iHarness struct {
	*harness
	fake      *a2iFake
	decisions map[string]string
	mu        sync.Mutex
	noBridge  bool
}

func newA2IHarness(t *testing.T) *a2iHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return newA2IHarnessOn(t, store.Database())
}

func newA2IHarnessOn(t *testing.T, db *sql.DB) *a2iHarness {
	t.Helper()
	h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 12, 1, 12, 30, 45, 678e6, time.UTC)}
	if _, err := db.Exec("CREATE TABLE a2i_fake_objects(bucket TEXT NOT NULL, key TEXT NOT NULL, data BLOB NOT NULL, role TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	a := &a2iHarness{harness: h, fake: &a2iFake{}, decisions: map[string]string{}}
	a.open()
	return a
}

func (a *a2iHarness) authorize(ctx context.Context, principal, action, resource string) (string, error) {
	a.mu.Lock()
	decision, ok := a.decisions[action+" "+resource]
	if !ok {
		decision, ok = a.decisions[action]
	}
	a.mu.Unlock()
	if ok {
		return decision, nil
	}
	return a.policy.authorize(ctx, principal, action, resource)
}

func (a *a2iHarness) open() {
	cfg := Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: a.authorize, Now: func() time.Time { return a.now }}
	if !a.noBridge {
		cfg.A2IOutput = a.fake.write
	}
	engine, err := New(a.db, cfg, []*Service{sageMaker, augmentedAIRuntime})
	if err != nil {
		a.t.Fatal(err)
	}
	a.engine = engine
}

func (a *a2iHarness) restIn(region, method, path string, input any) reply {
	a.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "sagemaker", region)
	return a.do(req)
}

func (a *a2iHarness) start(name, flow, input string) reply {
	return a.restIn("us-east-1", "POST", "/human-loops", map[string]any{"HumanLoopName": name, "FlowDefinitionArn": flow, "HumanLoopInput": map[string]any{"InputContent": input}})
}

func (a *a2iHarness) describe(name string) reply {
	return a.restIn("us-east-1", "GET", "/human-loops/"+name, nil)
}

func (a *a2iHarness) list(query url.Values) reply {
	return a.restIn("us-east-1", "GET", "/human-loops?"+query.Encode(), nil)
}

func (a *a2iHarness) count(where string) int {
	var n int
	if err := a.db.QueryRow("SELECT count(*) FROM " + where).Scan(&n); err != nil {
		a.t.Fatal(err)
	}
	return n
}

const a2iRole = "arn:aws:iam::000000000000:role/a2i-flow"

// flow creates a task UI and a custom-task flow definition and returns its ARN.
func (a *a2iHarness) flow(name string, taskCount int, change func(map[string]any)) string {
	a.t.Helper()
	ui := a.json1("sagemaker", "DescribeHumanTaskUi", map[string]any{"HumanTaskUiName": "review-ui"})
	if ui.status != 200 {
		expect(a.t, a.json1("sagemaker", "CreateHumanTaskUi", map[string]any{"HumanTaskUiName": "review-ui", "UiTemplate": map[string]any{"Content": "<crowd-form></crowd-form>"}}), 200, "")
		ui = a.json1("sagemaker", "DescribeHumanTaskUi", map[string]any{"HumanTaskUiName": "review-ui"})
	}
	input := map[string]any{"FlowDefinitionName": name, "RoleArn": a2iRole, "OutputConfig": map[string]any{"S3OutputPath": "s3://a2i-out/reviews/"},
		"HumanLoopConfig": map[string]any{"WorkteamArn": "arn:aws:sagemaker:us-east-1:000000000000:workteam/private-crowd/team", "HumanTaskUiArn": ui.body["HumanTaskUiArn"],
			"TaskTitle": "Review", "TaskDescription": "Review the result.", "TaskCount": taskCount}}
	if change != nil {
		change(input)
	}
	r := a.json1("sagemaker", "CreateFlowDefinition", input)
	expect(a.t, r, 200, "")
	return str(r.body["FlowDefinitionArn"])
}

func answer(content string) A2IAnswer { return A2IAnswer{AnswerContent: json.RawMessage(content)} }

func TestA2IHumanLoopStartsCompletesAndIsDeleted(t *testing.T) {
	a := newA2IHarness(t)
	flow := a.flow("review-flow", 2, nil)
	started := a.start("loop-1", flow, `{"text":"hello"}`)
	expect(t, started, 200, "")
	arn := str(started.body["HumanLoopArn"])
	if arn != "arn:aws:sagemaker:us-east-1:000000000000:human-loop/loop-1" {
		t.Fatalf("arn %s", arn)
	}
	// An identical repeat is idempotent; any other reuse of the name conflicts.
	expect(t, a.start("loop-1", flow, `{"text":"hello"}`), 200, "")
	conflict := a.start("loop-1", flow, `{"text":"other"}`)
	expect(t, conflict, 409, "ConflictException")
	if !strings.Contains(conflict.raw, "already exists") {
		t.Fatalf("conflict body %s", conflict.raw)
	}
	if a.count("aws_a2i_human_loops") != 1 {
		t.Fatal("a repeated start stored another loop")
	}
	got := a.describe("loop-1")
	expect(t, got, 200, "")
	if got.body["HumanLoopStatus"] != "InProgress" || got.body["FlowDefinitionArn"] != flow || got.body["HumanLoopOutput"] != nil {
		t.Fatalf("describe %v", got.body)
	}
	// The model gives Timestamp the iso8601 format.
	if created, ok := got.body["CreationTime"].(string); !ok || created != "2026-12-01T12:30:45.678Z" {
		t.Fatalf("CreationTime wire value %#v", got.body["CreationTime"])
	}

	// The synthetic reviewer must answer for every worker of TaskCount.
	_, err := a.engine.A2ICompleteHumanLoop(t.Context(), "us-east-1", "loop-1", []A2IAnswer{answer(`{"ok":true}`)})
	var refused *A2IControlError
	if !errors.As(err, &refused) || refused.Status != 400 {
		t.Fatalf("one answer for TaskCount 2: %v", err)
	}
	a.now = a.now.Add(time.Hour)
	done, err := a.engine.A2ICompleteHumanLoop(t.Context(), "us-east-1", "loop-1", []A2IAnswer{answer(`{"ok":true}`), {WorkerID: "w2", AnswerContent: json.RawMessage(`{"ok":false}`)}})
	if err != nil {
		t.Fatal(err)
	}
	key := "reviews/review-flow/2026/12/01/12/30/45/loop-1/output.json"
	if done.OutputS3Uri != "s3://a2i-out/"+key || done.HumanLoopStatus != "Completed" {
		t.Fatalf("completion %+v", done)
	}
	var data []byte
	var role string
	if err := a.db.QueryRow("SELECT data,role FROM a2i_fake_objects WHERE bucket='a2i-out' AND key=?", key).Scan(&data, &role); err != nil || role != a2iRole {
		t.Fatalf("output %v %s", err, role)
	}
	var output map[string]any
	if err := json.Unmarshal(data, &output); err != nil {
		t.Fatal(err)
	}
	answers := output["humanAnswers"].([]any)
	first := answers[0].(map[string]any)
	if output["flowDefinitionArn"] != flow || output["humanLoopName"] != "loop-1" || output["inputContent"].(map[string]any)["text"] != "hello" || len(answers) != 2 ||
		first["workerId"] != "synthetic-reviewer-1" || first["submissionTime"] != "2026-12-01T13:30:45.678Z" || answers[1].(map[string]any)["workerId"] != "w2" {
		t.Fatalf("output.json %s", data)
	}
	got = a.describe("loop-1")
	if got.body["HumanLoopStatus"] != "Completed" || got.body["HumanLoopOutput"].(map[string]any)["OutputS3Uri"] != done.OutputS3Uri {
		t.Fatalf("completed %v", got.body)
	}
	// A completed loop is not completed again, not stopped, and can be deleted.
	_, err = a.engine.A2ICompleteHumanLoop(t.Context(), "us-east-1", "loop-1", []A2IAnswer{answer(`{}`), answer(`{}`)})
	if !errors.As(err, &refused) || refused.Status != 409 {
		t.Fatalf("second completion %v", err)
	}
	expect(t, a.restIn("us-east-1", "POST", "/human-loops/stop", map[string]any{"HumanLoopName": "loop-1"}), 400, "ValidationException")
	expect(t, a.start("loop-1", flow, `{"text":"hello"}`), 409, "ConflictException")
	deleted := a.restIn("us-east-1", "DELETE", "/human-loops/loop-1", nil)
	expect(t, deleted, 200, "")
	missing := a.describe("loop-1")
	expect(t, missing, 404, "ResourceNotFoundException")
	if !strings.Contains(missing.raw, "loop-1 does not exist") {
		t.Fatalf("not found body %s", missing.raw)
	}
	expect(t, a.restIn("us-east-1", "DELETE", "/human-loops/loop-1", nil), 404, "ResourceNotFoundException")
	expect(t, a.restIn("us-east-1", "POST", "/human-loops/stop", map[string]any{"HumanLoopName": "loop-1"}), 404, "ResourceNotFoundException")
	// The name is free again and the output stays in S3.
	expect(t, a.start("loop-1", flow, `{"text":"again"}`), 200, "")
	if a.count("a2i_fake_objects") != 1 {
		t.Fatal("deleting a loop removed its output")
	}
	// The loop survives a restart.
	a.open()
	if got := a.describe("loop-1"); got.body["HumanLoopStatus"] != "InProgress" {
		t.Fatalf("after restart %v", got.body)
	}
}

func TestA2IStopAndDeleteFollowTheLoopStatus(t *testing.T) {
	a := newA2IHarness(t)
	flow := a.flow("review-flow", 1, nil)
	expect(t, a.start("loop-2", flow, `[1,2]`), 200, "")
	expect(t, a.restIn("us-east-1", "DELETE", "/human-loops/loop-2", nil), 400, "ValidationException")
	expect(t, a.restIn("us-east-1", "POST", "/human-loops/stop", map[string]any{"HumanLoopName": "loop-2"}), 200, "")
	if got := a.describe("loop-2"); got.body["HumanLoopStatus"] != "Stopped" {
		t.Fatalf("stopped %v", got.body)
	}
	expect(t, a.restIn("us-east-1", "POST", "/human-loops/stop", map[string]any{"HumanLoopName": "loop-2"}), 200, "")
	_, err := a.engine.A2ICompleteHumanLoop(t.Context(), "us-east-1", "loop-2", []A2IAnswer{answer(`{}`)})
	var refused *A2IControlError
	if !errors.As(err, &refused) || refused.Status != 409 || a.count("a2i_fake_objects") != 0 {
		t.Fatalf("completing a stopped loop: %v", err)
	}
	expect(t, a.restIn("us-east-1", "DELETE", "/human-loops/loop-2", nil), 200, "")
}

func TestA2IStartRefusesWhatItCannotServeAndStoresNothing(t *testing.T) {
	a := newA2IHarness(t)
	flow := a.flow("review-flow", 1, nil)
	builtIn := a.flow("textract-flow", 1, func(in map[string]any) {
		in["HumanLoopRequestSource"] = map[string]any{"AwsManagedHumanLoopRequestSource": "AWS/Textract/AnalyzeDocument/Forms/V1"}
	})
	kms := a.flow("kms-flow", 1, func(in map[string]any) {
		in["OutputConfig"] = map[string]any{"S3OutputPath": "s3://a2i-out/x", "KmsKeyId": "key-1"}
	})
	https := a.flow("https-flow", 1, func(in map[string]any) {
		in["OutputConfig"] = map[string]any{"S3OutputPath": "https://a2i-out.s3.amazonaws.com/x"}
	})
	for name, c := range map[string]struct {
		flow, input string
		code        string
	}{
		"missing flow":   {strings.Replace(flow, "review-flow", "nope", 1), `{}`, "ValidationException"},
		"other region":   {strings.Replace(flow, "us-east-1", "ap-northeast-1", 1), `{}`, "ValidationException"},
		"other account":  {strings.Replace(flow, "000000000000", "111111111111", 1), `{}`, "ValidationException"},
		"built-in":       {builtIn, `{}`, "ValidationException"},
		"kms":            {kms, `{}`, "ValidationException"},
		"https output":   {https, `{}`, "ValidationException"},
		"not json":       {flow, `{"a":`, "ValidationException"},
		"trailing value": {flow, `{"a":1}]`, "ValidationException"},
		"empty input":    {flow, ``, "ValidationException"},
	} {
		if r := a.start("loop-x", c.flow, c.input); r.status != 400 || r.code() != c.code {
			t.Errorf("%s: %d %s %s", name, r.status, r.code(), r.raw)
		}
	}
	for _, name := range []string{"Upper", "-lead", "trail-", strings.Repeat("a", 64)} {
		if r := a.start(name, flow, `{}`); r.status != 400 {
			t.Errorf("name %q: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, a.restIn("us-east-1", "POST", "/human-loops", map[string]any{"HumanLoopName": "loop-x", "FlowDefinitionArn": flow,
		"HumanLoopInput": map[string]any{"InputContent": "{}"}, "DataAttributes": map[string]any{"ContentClassifiers": []any{"Unknown"}}}), 400, "ValidationException")
	if a.count("aws_a2i_human_loops") != 0 {
		t.Fatal("a refused start stored a loop")
	}
	accepted := a.restIn("us-east-1", "POST", "/human-loops", map[string]any{"HumanLoopName": "loop-x", "FlowDefinitionArn": flow,
		"HumanLoopInput": map[string]any{"InputContent": "{}"}, "DataAttributes": map[string]any{"ContentClassifiers": []any{"FreeOfPersonallyIdentifiableInformation"}}})
	expect(t, accepted, 200, "")
	// The data attributes are part of the idempotent request.
	expect(t, a.start("loop-x", flow, `{}`), 409, "ConflictException")
}

func TestA2IInFlightQuotaFollowsTheWorkTeam(t *testing.T) {
	a := newA2IHarness(t)
	private := a.flow("private-flow", 1, nil)
	public := a.flow("public-flow", 1, func(in map[string]any) {
		in["HumanLoopConfig"].(map[string]any)["WorkteamArn"] = "arn:aws:sagemaker:us-east-1:394669845002:workteam/public-crowd/default"
	})
	fill := func(flow string, n int, status string) {
		for i := 0; i < n; i++ {
			inject(t, a.db, fmt.Sprintf("INSERT INTO aws_a2i_human_loops(region,name,arn,flow_arn,status,created_ms,input) VALUES('us-east-1','%s-%d-%s','arn:%s-%d-%s','%s','%s',1,'{}')",
				status, i, flow[len(flow)-6:], status, i, flow[len(flow)-6:], flow, status))
		}
	}
	fill(public, a2iInFlightPublic-1, "InProgress")
	fill(public, 3, "Stopped")
	expect(t, a.start("last-public", public, `{}`), 200, "")
	expect(t, a.start("over-public", public, `{}`), 402, "ServiceQuotaExceededException")
	fill(private, a2iInFlightPrivate, "InProgress")
	expect(t, a.start("over-private", private, `{}`), 402, "ServiceQuotaExceededException")
	// A stopped loop no longer counts as in flight.
	expect(t, a.restIn("us-east-1", "POST", "/human-loops/stop", map[string]any{"HumanLoopName": "last-public"}), 200, "")
	expect(t, a.start("again-public", public, `{}`), 200, "")
}

func TestA2IListPagesFiltersAndSorts(t *testing.T) {
	a := newA2IHarness(t)
	flow := a.flow("review-flow", 1, nil)
	other := a.flow("other-flow", 1, nil)
	for i := 0; i < 5; i++ {
		expect(t, a.start(fmt.Sprintf("loop-%d", i), flow, `{}`), 200, "")
		a.now = a.now.Add(time.Minute)
	}
	expect(t, a.start("other-loop", other, `{}`), 200, "")
	names := func(r reply) []string {
		var out []string
		for _, item := range r.body["HumanLoopSummaries"].([]any) {
			out = append(out, str(item.(map[string]any)["HumanLoopName"]))
		}
		return out
	}
	q := url.Values{"FlowDefinitionArn": {flow}, "MaxResults": {"2"}}
	first := a.list(q)
	expect(t, first, 200, "")
	q.Set("NextToken", str(first.body["NextToken"]))
	second := a.list(q)
	q.Set("NextToken", str(second.body["NextToken"]))
	third := a.list(q)
	if fmt.Sprint(names(first), names(second), names(third)) != "[loop-0 loop-1] [loop-2 loop-3] [loop-4]" || third.body["NextToken"] != nil {
		t.Fatalf("pages %v %v %v", names(first), names(second), names(third))
	}
	summary := first.body["HumanLoopSummaries"].([]any)[0].(map[string]any)
	if summary["CreationTime"] != "2026-12-01T12:30:45.678Z" || summary["HumanLoopStatus"] != "InProgress" || summary["FlowDefinitionArn"] != flow {
		t.Fatalf("summary %v", summary)
	}
	desc := url.Values{"FlowDefinitionArn": {flow}, "MaxResults": {"3"}, "SortOrder": {"Descending"}}
	page := a.list(desc)
	desc.Set("NextToken", str(page.body["NextToken"]))
	if fmt.Sprint(names(page), names(a.list(desc))) != "[loop-4 loop-3 loop-2] [loop-1 loop-0]" {
		t.Fatal("descending order")
	}
	// A token is bound to its other parameters.
	tampered := url.Values{"FlowDefinitionArn": {other}, "NextToken": {str(first.body["NextToken"])}}
	expect(t, a.list(tampered), 400, "ValidationException")
	expect(t, a.list(url.Values{"FlowDefinitionArn": {flow}, "NextToken": {"garbage"}}), 400, "ValidationException")
	start := time.Date(2026, 12, 1, 12, 31, 45, 678e6, time.UTC)
	window := url.Values{"FlowDefinitionArn": {flow}, "CreationTimeAfter": {start.Format(time.RFC3339Nano)}, "CreationTimeBefore": {start.Add(2 * time.Minute).Format(time.RFC3339Nano)}}
	if got := names(a.list(window)); fmt.Sprint(got) != "[loop-1 loop-2]" {
		t.Fatalf("time window %v", got)
	}
	if got := names(a.list(url.Values{"FlowDefinitionArn": {other}})); fmt.Sprint(got) != "[other-loop]" {
		t.Fatalf("flow filter %v", got)
	}
	// Region isolation: the same flow ARN lists nothing in another Region.
	r := a.restIn("ap-northeast-1", "GET", "/human-loops?"+url.Values{"FlowDefinitionArn": {flow}}.Encode(), nil)
	expect(t, r, 200, "")
	if len(r.body["HumanLoopSummaries"].([]any)) != 0 {
		t.Fatal("another Region listed loops")
	}
	expect(t, a.restIn("ap-northeast-1", "GET", "/human-loops/loop-0", nil), 404, "ResourceNotFoundException")
	expect(t, a.list(url.Values{"FlowDefinitionArn": {flow}, "MaxResults": {"0"}}), 400, "ValidationException")
}

func TestA2IAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	a := newA2IHarness(t)
	flow := a.flow("review-flow", 1, nil)
	loopARN := "arn:aws:sagemaker:us-east-1:000000000000:human-loop/loop-1"
	for _, decision := range []string{"explicit-deny", "implicitDeny"} {
		a.decisions["sagemaker:StartHumanLoop "+flow] = decision
		expect(t, a.start("loop-1", flow, `{}`), 403, "AccessDeniedException")
		delete(a.decisions, "sagemaker:StartHumanLoop "+flow)
	}
	if a.count("aws_a2i_human_loops") != 0 {
		t.Fatal("a denied start stored a loop")
	}
	expect(t, a.start("loop-1", flow, `{}`), 200, "")
	for _, decision := range []string{"explicit-deny", "implicitDeny"} {
		for _, action := range []string{"DescribeHumanLoop", "StopHumanLoop", "DeleteHumanLoop"} {
			a.decisions["sagemaker:"+action] = decision
		}
		a.decisions["sagemaker:ListHumanLoops"] = decision
		// Denied alike whether the loop exists or not.
		expect(t, a.describe("loop-1"), 403, "AccessDeniedException")
		expect(t, a.describe("missing"), 403, "AccessDeniedException")
		expect(t, a.restIn("us-east-1", "POST", "/human-loops/stop", map[string]any{"HumanLoopName": "loop-1"}), 403, "AccessDeniedException")
		expect(t, a.restIn("us-east-1", "DELETE", "/human-loops/loop-1", nil), 403, "AccessDeniedException")
		expect(t, a.list(url.Values{"FlowDefinitionArn": {flow}}), 403, "AccessDeniedException")
		for _, action := range []string{"DescribeHumanLoop", "StopHumanLoop", "DeleteHumanLoop", "ListHumanLoops"} {
			delete(a.decisions, "sagemaker:"+action)
		}
	}
	if got := a.describe("loop-1"); got.body["HumanLoopStatus"] != "InProgress" {
		t.Fatal("a denied stop changed the loop")
	}
	// Allowed: each operation checks its documented action on its documented resource.
	a.policy.calls = nil
	a.describe("loop-1")
	a.restIn("us-east-1", "POST", "/human-loops/stop", map[string]any{"HumanLoopName": "loop-1"})
	a.restIn("us-east-1", "DELETE", "/human-loops/loop-1", nil)
	a.list(url.Values{"FlowDefinitionArn": {flow}})
	a.start("loop-2", flow, `{}`)
	want := []string{"simulator-admin sagemaker:DescribeHumanLoop " + loopARN, "simulator-admin sagemaker:StopHumanLoop " + loopARN,
		"simulator-admin sagemaker:DeleteHumanLoop " + loopARN, "simulator-admin sagemaker:ListHumanLoops *", "simulator-admin sagemaker:StartHumanLoop " + flow}
	if fmt.Sprint(a.policy.calls) != fmt.Sprint(want) {
		t.Fatalf("authorization calls %v", a.policy.calls)
	}
}

func TestA2ISageMakerChecksPassRoleAndTagsOnCreate(t *testing.T) {
	a := newA2IHarness(t)
	for _, decision := range []string{"explicit-deny", "implicitDeny"} {
		a.decisions["iam:PassRole "+a2iRole] = decision
		ui := map[string]any{"HumanTaskUiName": "ui", "UiTemplate": map[string]any{"Content": "<crowd-form></crowd-form>"}}
		expect(t, a.json1("sagemaker", "CreateHumanTaskUi", ui), 200, "")
		uiARN := str(a.json1("sagemaker", "DescribeHumanTaskUi", map[string]any{"HumanTaskUiName": "ui"}).body["HumanTaskUiArn"])
		flow := map[string]any{"FlowDefinitionName": "f", "RoleArn": a2iRole, "OutputConfig": map[string]any{"S3OutputPath": "s3://a2i-out/x"},
			"HumanLoopConfig": map[string]any{"WorkteamArn": "arn:aws:sagemaker:us-east-1:000000000000:workteam/private-crowd/team", "HumanTaskUiArn": uiARN,
				"TaskTitle": "Review", "TaskDescription": "Review.", "TaskCount": 1}}
		expect(t, a.json1("sagemaker", "CreateFlowDefinition", flow), 403, "AccessDeniedException")
		delete(a.decisions, "iam:PassRole "+a2iRole)
		// Tags need sagemaker:AddTags on the new resource.
		a.decisions["sagemaker:AddTags"] = decision
		flow["Tags"] = []any{map[string]any{"Key": "team", "Value": "a"}}
		expect(t, a.json1("sagemaker", "CreateFlowDefinition", flow), 403, "AccessDeniedException")
		ui["HumanTaskUiName"], ui["Tags"] = "ui-tagged", []any{map[string]any{"Key": "team", "Value": "a"}}
		expect(t, a.json1("sagemaker", "CreateHumanTaskUi", ui), 403, "AccessDeniedException")
		delete(flow, "Tags")
		expect(t, a.json1("sagemaker", "CreateFlowDefinition", flow), 200, "")
		delete(a.decisions, "sagemaker:AddTags")
		expect(t, a.json1("sagemaker", "DeleteFlowDefinition", map[string]any{"FlowDefinitionName": "f"}), 200, "")
		expect(t, a.json1("sagemaker", "DeleteHumanTaskUi", map[string]any{"HumanTaskUiName": "ui"}), 200, "")
	}
	if a.count("aws_catalog_resources") != 0 {
		t.Fatal("a refused create stored a resource")
	}
}

func TestA2ICompletionRefusalsChangeNothing(t *testing.T) {
	a := newA2IHarness(t)
	flow := a.flow("review-flow", 1, nil)
	expect(t, a.start("loop-1", flow, `{}`), 200, "")
	status := func(want int, region, name string, answers []A2IAnswer) {
		t.Helper()
		_, err := a.engine.A2ICompleteHumanLoop(t.Context(), region, name, answers)
		var refused *A2IControlError
		if !errors.As(err, &refused) || refused.Status != want {
			t.Fatalf("want %d, got %v", want, err)
		}
	}
	status(400, "eu-west-9", "loop-1", []A2IAnswer{answer(`{}`)})
	status(400, "us-east-1", "Loop-1", []A2IAnswer{answer(`{}`)})
	status(400, "us-east-1", "loop-1", []A2IAnswer{answer(`[1]`)})
	status(400, "us-east-1", "loop-1", []A2IAnswer{answer(`null`)})
	status(400, "us-east-1", "loop-1", []A2IAnswer{{WorkerID: "a\x00b", AnswerContent: json.RawMessage(`{}`)}})
	status(404, "us-east-1", "missing", []A2IAnswer{answer(`{}`)})
	status(404, "ap-northeast-1", "loop-1", []A2IAnswer{answer(`{}`)})
	// The bridge refuses after writing: the write is rolled back and the loop stays.
	a.fake.refuse = "Access denied: the flow definition role may not write."
	status(409, "us-east-1", "loop-1", []A2IAnswer{answer(`{}`)})
	a.fake.refuse = ""
	if a.count("a2i_fake_objects") != 0 || a.describe("loop-1").body["HumanLoopStatus"] != "InProgress" {
		t.Fatal("a refused completion changed state")
	}
	// A flow definition deleted after the start cannot take the output.
	expect(t, a.json1("sagemaker", "DeleteFlowDefinition", map[string]any{"FlowDefinitionName": "review-flow"}), 200, "")
	status(409, "us-east-1", "loop-1", []A2IAnswer{answer(`{}`)})
	// An output key over 1024 bytes is refused before anything is written.
	long := a.flow("long-flow", 1, func(in map[string]any) {
		in["OutputConfig"] = map[string]any{"S3OutputPath": "s3://a2i-out/" + strings.Repeat("p", 1000)}
	})
	expect(t, a.start("loop-long", long, `{}`), 200, "")
	status(409, "us-east-1", "loop-long", []A2IAnswer{answer(`{}`)})
	a.noBridge = true
	a.open()
	status(503, "us-east-1", "loop-1", []A2IAnswer{answer(`{}`)})
	// A damaged stored flow definition is an internal failure.
	a.noBridge = false
	a.open()
	other := a.flow("other-flow", 1, nil)
	expect(t, a.start("loop-2", other, `{}`), 200, "")
	inject(t, a.db, "UPDATE aws_catalog_resources SET document=json_remove(document,'$.HumanLoopConfig.TaskCount') WHERE arn='"+other+"'")
	if _, err := a.engine.A2ICompleteHumanLoop(t.Context(), "us-east-1", "loop-2", []A2IAnswer{answer(`{}`)}); err == nil || errors.As(err, new(*A2IControlError)) {
		t.Fatalf("damaged flow definition: %v", err)
	}
	expect(t, a.start("loop-3", other, `{}`), 500, "InternalServerException")
}

func TestA2IConcurrentStartsOfOneNameNeverFailInternally(t *testing.T) {
	a := newA2IHarness(t)
	flow := a.flow("review-flow", 1, nil)
	var wg sync.WaitGroup
	statuses := make([]int, 16)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			input := `{"same":true}`
			if i%2 == 1 {
				input = fmt.Sprintf(`{"n":%d}`, i)
			}
			statuses[i] = a.start("shared", flow, input).status
		}(i)
	}
	wg.Wait()
	for i, s := range statuses {
		if s != 200 && s != 409 {
			t.Fatalf("start %d answered %d", i, s)
		}
	}
	if a.count("aws_a2i_human_loops") != 1 {
		t.Fatal("concurrent starts stored more than one loop")
	}
}

func TestA2IStorageFaultsAreReportedWithoutPartialState(t *testing.T) {
	steps := map[string]func(a *a2iHarness, flow string) error{
		"start": func(a *a2iHarness, flow string) error { return a2iStatus(a.start("loop-new", flow, `{}`)) },
		"stop": func(a *a2iHarness, flow string) error {
			return a2iStatus(a.restIn("us-east-1", "POST", "/human-loops/stop", map[string]any{"HumanLoopName": "loop-1"}))
		},
		"delete": func(a *a2iHarness, flow string) error {
			return a2iStatus(a.restIn("us-east-1", "DELETE", "/human-loops/loop-0", nil))
		},
		"describe": func(a *a2iHarness, flow string) error { return a2iStatus(a.describe("loop-1")) },
		"list": func(a *a2iHarness, flow string) error {
			return a2iStatus(a.list(url.Values{"FlowDefinitionArn": {flow}}))
		},
		"complete": func(a *a2iHarness, flow string) error {
			_, err := a.engine.A2ICompleteHumanLoop(context.Background(), "us-east-1", "loop-1", []A2IAnswer{answer(`{}`)})
			if errors.As(err, new(*A2IControlError)) {
				a.t.Fatalf("storage fault reported as a refusal: %v", err)
			}
			return err
		},
	}
	for name, step := range steps {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				a := newA2IHarnessOn(t, db)
				flow := a.flow("review-flow", 1, nil)
				expect(t, a.start("loop-0", flow, `{}`), 200, "")
				expect(t, a.restIn("us-east-1", "POST", "/human-loops/stop", map[string]any{"HumanLoopName": "loop-0"}), 200, "")
				expect(t, a.start("loop-1", flow, `{}`), 200, "")
				return func(context.Context) error { return step(a, flow) }
			})
		})
	}
}

func a2iStatus(r reply) error {
	if r.status == 200 {
		return nil
	}
	if r.status != 500 {
		panic(fmt.Sprintf("storage fault misreported: %d %s", r.status, r.raw))
	}
	return errors.New(r.raw)
}
