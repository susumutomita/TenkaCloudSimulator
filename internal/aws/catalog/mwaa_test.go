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
	"strings"
	"testing"
	"time"
)

const mwaaKeyID = "1234abcd-12ab-34cd-56ef-1234567890ab"

// mwaaTest drives the Amazon MWAA service in two Regions with a native KMS double.
type mwaaTest struct {
	*harness
	keys map[string]string // "<region>/<key id>" -> Enabled or Disabled
}

func newMWAATest(t *testing.T) *mwaaTest {
	t.Helper()
	m := &mwaaTest{harness: newHarness(t, mwaa), keys: map[string]string{}}
	cfg := m.engine.cfg
	cfg.KMSKey = func(_ context.Context, tx *sql.Tx, region, key string) (string, bool, bool, error) {
		if tx == nil {
			t.Error("the KMS key must be read inside the environment transaction")
		}
		id := strings.TrimPrefix(key, "arn:aws:kms:"+region+":000000000000:key/")
		state, ok := m.keys[region+"/"+id]
		return "arn:aws:kms:" + region + ":000000000000:key/" + id, ok, state == "Enabled", nil
	}
	m.restart(cfg)
	return m
}

func (m *mwaaTest) restart(cfg Config) {
	m.t.Helper()
	engine, err := New(m.db, cfg, []*Service{mwaa})
	if err != nil {
		m.t.Fatal(err)
	}
	m.engine = engine
}

func (m *mwaaTest) call(region, method, path string, input any) reply {
	m.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "airflow", region)
	return m.do(req)
}

// environment returns a valid CreateEnvironment body; extra members replace or add.
func mwaaEnvironment(extra map[string]any) map[string]any {
	body := map[string]any{"ExecutionRoleArn": "arn:aws:iam::000000000000:role/mwaa", "SourceBucketArn": "arn:aws:s3:::dags", "DagS3Path": "dags",
		"NetworkConfiguration": map[string]any{"SubnetIds": []any{"subnet-1", "subnet-2"}, "SecurityGroupIds": []any{"sg-1"}}}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func (m *mwaaTest) snapshot() string {
	m.t.Helper()
	var out strings.Builder
	rows, err := m.db.Query("SELECT region||' '||arn||' '||document||' '||tags||' '||generation||' '||seq FROM aws_catalog_resources WHERE service='mwaa' ORDER BY arn")
	if err != nil {
		m.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			m.t.Fatal(err)
		}
		out.WriteString(line + "\n")
	}
	var seq int64
	if err := m.db.QueryRow("SELECT COALESCE(MAX(seq),0) FROM aws_catalog_resources").Scan(&seq); err != nil {
		m.t.Fatal(err)
	}
	return out.String() + fmt.Sprint(seq)
}

func (m *mwaaTest) refused(what, before string, r reply, status int, code string) {
	m.t.Helper()
	if r.status != status || r.code() != code {
		m.t.Fatalf("%s: want %d %s, got %d %s: %s", what, status, code, r.status, r.code(), r.raw)
	}
	if after := m.snapshot(); after != before {
		m.t.Fatalf("%s changed state:\nbefore %s\nafter  %s", what, before, after)
	}
}

func (m *mwaaTest) get(region, name string) map[string]any {
	m.t.Helper()
	r := m.call(region, "GET", "/environments/"+name, nil)
	expect(m.t, r, 200, "")
	return r.body["Environment"].(map[string]any)
}

func TestMWAAEnvironmentWireShapeAndDefaults(t *testing.T) {
	m := newMWAATest(t)
	created := m.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(map[string]any{"Tags": map[string]any{"team": "a"}}))
	expect(t, created, 200, "")
	if len(created.body) != 1 || created.body["Arn"] != "arn:aws:airflow:us-east-1:000000000000:environment/etl" {
		t.Fatalf("CreateEnvironment returns only the Arn: %v", created.body)
	}
	env := m.get("us-east-1", "etl")
	if env["Status"] != "CREATING" || env["AirflowVersion"] != "3.0.6" || env["Name"] != "etl" || env["Tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("environment %v", env)
	}
	for _, absent := range []string{"WebserverUrl", "ServiceRoleArn", "LastUpdate", "Schedulers", "EnvironmentClass", "WebserverVpcEndpointService", "DatabaseVpcEndpointService", "CeleryExecutorQueue"} {
		if _, ok := env[absent]; ok {
			t.Fatalf("%s must be absent until something provides it: %v", absent, env)
		}
	}
	// The scheduler count follows the documented rule once the size or version decides it.
	for name, tc := range map[string]struct {
		extra map[string]any
		want  string
	}{
		"micro": {map[string]any{"EnvironmentClass": "mw1.micro"}, "1"},
		"small": {map[string]any{"EnvironmentClass": "mw1.small"}, "2"},
		"given": {map[string]any{"EnvironmentClass": "mw1.large", "Schedulers": 4}, "4"},
	} {
		expect(t, m.call("us-east-1", "PUT", "/environments/"+name, mwaaEnvironment(tc.extra)), 200, "")
		if got := fmt.Sprint(m.get("us-east-1", name)["Schedulers"]); got != tc.want {
			t.Fatalf("%s schedulers %s, want %s", name, got, tc.want)
		}
	}
}

func TestMWAARefusesInputTheDocumentationForbids(t *testing.T) {
	m := newMWAATest(t)
	expect(t, m.call("us-east-1", "PUT", "/environments/base", mwaaEnvironment(map[string]any{"EnvironmentClass": "mw1.small"})), 200, "")
	before := m.snapshot()
	for name, extra := range map[string]map[string]any{
		"an unknown Airflow version":      {"AirflowVersion": "3.0.0"},
		"an unknown environment class":    {"EnvironmentClass": "mw1.huge"},
		"workers above the quota":         {"MaxWorkers": 26},
		"a minimum above the quota":       {"MinWorkers": 26},
		"web servers above the quota":     {"MaxWebservers": 6, "EnvironmentClass": "mw1.small"},
		"one web server on a small class": {"MinWebservers": 1, "EnvironmentClass": "mw1.small"},
		"inverted workers":                {"MinWorkers": 3, "MaxWorkers": 2},
		"inverted web servers":            {"MinWebservers": 4, "MaxWebservers": 3, "EnvironmentClass": "mw1.small"},
		"a deprecated Airflow version":    {"AirflowVersion": "1.10.12"},
		"negative schedulers":             {"Schedulers": -3},
		"zero schedulers on micro":        {"EnvironmentClass": "mw1.micro", "Schedulers": 0},
		"two schedulers on micro":         {"EnvironmentClass": "mw1.micro", "Schedulers": 2},
		"auto-scaling workers on micro":   {"EnvironmentClass": "mw1.micro", "MaxWorkers": 20},
		"two web servers on micro":        {"EnvironmentClass": "mw1.micro", "MaxWebservers": 5},
		"one scheduler on a small class":  {"EnvironmentClass": "mw1.small", "Schedulers": 1},
		"six schedulers":                  {"Schedulers": 6},
		"one subnet":                      {"NetworkConfiguration": map[string]any{"SubnetIds": []any{"subnet-1"}, "SecurityGroupIds": []any{"sg-1"}}},
		"no security group id":            {"NetworkConfiguration": map[string]any{"SubnetIds": []any{"subnet-1", "subnet-2"}, "SecurityGroupIds": []any{}}},
		"an unknown member":               {"Unknown": "x"},
		"a bad maintenance window":        {"WeeklyMaintenanceWindowStart": "MON:03:15"},
		"a bad access mode":               {"WebserverAccessMode": "BOTH"},
		"an empty tag map":                {"Tags": map[string]any{}},
	} {
		m.refused(name, before, m.call("us-east-1", "PUT", "/environments/bad", mwaaEnvironment(extra)), 400, "ValidationException")
	}
	m.refused("a name starting with a digit", before, m.call("us-east-1", "PUT", "/environments/1bad", mwaaEnvironment(nil)), 400, "ValidationException")
	m.refused("a duplicate name", before, m.call("us-east-1", "PUT", "/environments/base", mwaaEnvironment(nil)), 400, "ValidationException")
	// The boundary values of every limit are accepted.
	expect(t, m.call("us-east-1", "PUT", "/environments/edge", mwaaEnvironment(map[string]any{"EnvironmentClass": "mw1.small", "MinWorkers": 25, "MaxWorkers": 25, "MinWebservers": 2, "MaxWebservers": 5, "Schedulers": 5})), 200, "")
	expect(t, m.call("us-east-1", "PUT", "/environments/v3", mwaaEnvironment(map[string]any{"AirflowVersion": "3.0.6", "EnvironmentClass": "mw1.large", "Schedulers": 3})), 200, "")
	expect(t, m.call("us-east-1", "PUT", "/environments/micro", mwaaEnvironment(map[string]any{"EnvironmentClass": "mw1.micro", "MinWebservers": 1, "MaxWebservers": 1})), 200, "")
}

func TestMWAAUpdateValidatesTheMergedEnvironmentAndRecordsLastUpdate(t *testing.T) {
	m := newMWAATest(t)
	expect(t, m.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(map[string]any{"AirflowVersion": "2.10.3", "EnvironmentClass": "mw1.small", "MinWorkers": 2, "MaxWorkers": 4})), 200, "")
	expect(t, m.call("us-east-1", "PUT", "/environments/tiny", mwaaEnvironment(map[string]any{"EnvironmentClass": "mw1.micro"})), 200, "")
	expect(t, m.call("us-east-1", "PUT", "/environments/solo", mwaaEnvironment(map[string]any{"EnvironmentClass": "mw1.micro", "MinWebservers": 1, "MaxWebservers": 1})), 200, "")
	inject(t, m.db, `UPDATE aws_catalog_resources SET document=json_remove(document,'$.Schedulers') WHERE service='mwaa' AND name='solo'`)
	before := m.snapshot()
	m.refused("micro to small with the stored one web server", before, m.call("us-east-1", "PATCH", "/environments/solo", map[string]any{"EnvironmentClass": "mw1.small"}), 400, "ValidationException")
	// Only the class changes: the stored scheduler count and worker range decide.
	m.refused("micro to small with the stored one scheduler", before, m.call("us-east-1", "PATCH", "/environments/tiny", map[string]any{"EnvironmentClass": "mw1.small"}), 400, "ValidationException")
	m.refused("small to micro with the stored workers", before, m.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"EnvironmentClass": "mw1.micro"}), 400, "ValidationException")
	for name, body := range map[string]map[string]any{
		"a minimum above the stored maximum":     {"MinWorkers": 5},
		"a maximum below the stored minimum":     {"MaxWorkers": 1},
		"a move to another major version":        {"AirflowVersion": "3.0.6"},
		"a deprecated version":                   {"AirflowVersion": "1.10.12"},
		"micro with the stored workers":          {"EnvironmentClass": "mw1.micro", "MaxWorkers": 4},
		"zero schedulers":                        {"Schedulers": 0},
		"web servers of one on the stored class": {"MinWebservers": 1},
		"workers above the quota":                {"MaxWorkers": 26},
		"an unsupported network change":          {"NetworkConfiguration": map[string]any{"SecurityGroupIds": []any{"sg-2"}}},
		"an unsupported member":                  {"KmsKey": mwaaKeyID},
		"a bad strategy":                         {"WorkerReplacementStrategy": "SOON"},
	} {
		m.refused(name, before, m.call("us-east-1", "PATCH", "/environments/etl", body), 400, "ValidationException")
	}
	// A version moves freely inside its major version, up or down.
	expect(t, m.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"AirflowVersion": "2.9.2"}), 200, "")
	expect(t, m.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"AirflowVersion": "2.11.0"}), 200, "")
	before = m.snapshot()
	m.refused("a move to another major version", before, m.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"AirflowVersion": "3.0.6"}), 400, "ValidationException")
	m.refused("a missing environment", before, m.call("us-east-1", "PATCH", "/environments/none", map[string]any{"MaxWorkers": 3}), 404, "ResourceNotFoundException")
	m.now = m.now.Add(36 * 24 * time.Hour)
	expect(t, m.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"MaxWorkers": 8, "WorkerReplacementStrategy": "GRACEFUL"}), 200, "")
	env := m.get("us-east-1", "etl")
	last := env["LastUpdate"].(map[string]any)
	if last["WorkerReplacementStrategy"] != "GRACEFUL" || last["CreatedAt"] == nil || last["Status"] != nil {
		t.Fatalf("LastUpdate %v", last)
	}
	if fmt.Sprint(env["MaxWorkers"]) != "8" || fmt.Sprint(env["MinWorkers"]) != "2" || env["Status"] != "CREATING" || env["WorkerReplacementStrategy"] != nil {
		t.Fatalf("update %v", env)
	}
	// The status is a stored fact: it never reaches AVAILABLE with time because nothing provisions an environment.
	if env["Status"] != "CREATING" {
		t.Fatalf("status %v", env["Status"])
	}
}

func TestMWAARowsOfTheEarlierReleaseStayReadableAndUpdatable(t *testing.T) {
	m := newMWAATest(t)
	expect(t, m.call("us-east-1", "PUT", "/environments/old", mwaaEnvironment(map[string]any{"MinWorkers": 1, "MaxWorkers": 2})), 200, "")
	// The earlier release stored neither defaults nor quota checks.
	inject(t, m.db, `UPDATE aws_catalog_resources SET document=json_remove(json_set(document,'$.MaxWorkers',30,'$.MaxWebservers',9,'$.EnvironmentClass','mw1.small','$.Schedulers',1),'$.AirflowVersion') WHERE service='mwaa'`)
	cfg := m.engine.cfg
	m.restart(cfg)
	env := m.get("us-east-1", "old")
	if _, ok := env["AirflowVersion"]; ok || fmt.Sprint(env["MaxWorkers"]) != "30" {
		t.Fatalf("a stored row is returned as it was written: %v", env)
	}
	if got := m.call("us-east-1", "GET", "/environments", nil); fmt.Sprint(got.body["Environments"]) != "[old]" {
		t.Fatalf("list %s", got.raw)
	}
	// A row with no stored version cannot be judged for a major-version move.
	expect(t, m.call("us-east-1", "PATCH", "/environments/old", map[string]any{"AirflowVersion": "2.10.3"}), 200, "")
	expect(t, m.call("us-east-1", "PATCH", "/environments/old", map[string]any{"DagS3Path": "other"}), 200, "")
	expect(t, m.call("us-east-1", "PATCH", "/environments/old", map[string]any{"MinWorkers": 3}), 200, "")
	before := m.snapshot()
	m.refused("a supplied value above the quota", before, m.call("us-east-1", "PATCH", "/environments/old", map[string]any{"MaxWorkers": 31}), 400, "ValidationException")
	m.refused("a stored maximum below a new minimum", before, m.call("us-east-1", "PATCH", "/environments/old", map[string]any{"MinWorkers": 31}), 400, "ValidationException")
	expect(t, m.call("us-east-1", "DELETE", "/environments/old", nil), 200, "")
}

func TestMWAAEnvironmentsAreIsolatedByRegionAndSurviveRestart(t *testing.T) {
	m := newMWAATest(t)
	expect(t, m.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(nil)), 200, "")
	expect(t, m.call("ap-northeast-1", "PUT", "/environments/etl", mwaaEnvironment(map[string]any{"DagS3Path": "tokyo"})), 200, "")
	expect(t, m.call("ap-northeast-1", "PUT", "/environments/only-tokyo", mwaaEnvironment(nil)), 200, "")
	if got := m.get("ap-northeast-1", "etl")["DagS3Path"]; got != "tokyo" {
		t.Fatalf("tokyo %v", got)
	}
	expect(t, m.call("us-east-1", "GET", "/environments/only-tokyo", nil), 404, "ResourceNotFoundException")
	if got := m.call("us-east-1", "GET", "/environments", nil); fmt.Sprint(got.body["Environments"]) != "[etl]" {
		t.Fatalf("us-east-1 list %s", got.raw)
	}
	expect(t, m.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"DagS3Path": "virginia"}), 200, "")
	m.restart(m.engine.cfg)
	if m.get("us-east-1", "etl")["DagS3Path"] != "virginia" || m.get("ap-northeast-1", "etl")["DagS3Path"] != "tokyo" {
		t.Fatal("state must survive a restart in both Regions")
	}
	expect(t, m.call("us-east-1", "DELETE", "/environments/etl", nil), 200, "")
	expect(t, m.call("us-east-1", "GET", "/environments/etl", nil), 404, "ResourceNotFoundException")
	expect(t, m.call("us-east-1", "DELETE", "/environments/etl", nil), 404, "ResourceNotFoundException")
	if m.get("ap-northeast-1", "etl")["DagS3Path"] != "tokyo" {
		t.Fatal("deleting in one Region must not touch the other")
	}
}

func TestMWAAListPaginatesWithTokens(t *testing.T) {
	m := newMWAATest(t)
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		expect(t, m.call("us-east-1", "PUT", "/environments/"+name, mwaaEnvironment(nil)), 200, "")
	}
	var seen []string
	token := ""
	pages := 0
	for {
		path := "/environments?MaxResults=2"
		if token != "" {
			path += "&NextToken=" + token
		}
		page := m.call("us-east-1", "GET", path, nil)
		expect(t, page, 200, "")
		for _, name := range page.body["Environments"].([]any) {
			seen = append(seen, name.(string))
		}
		pages++
		next, _ := page.body["NextToken"].(string)
		if next == "" {
			break
		}
		token = next
	}
	if strings.Join(seen, ",") != "a,b,c,d,e" || pages != 3 {
		t.Fatalf("pages %d seen %v", pages, seen)
	}
	expect(t, m.call("us-east-1", "GET", "/environments?MaxResults=26", nil), 400, "ValidationException")
	expect(t, m.call("us-east-1", "GET", "/environments?MaxResults=0", nil), 400, "ValidationException")
	expect(t, m.call("us-east-1", "GET", "/environments?NextToken=not-a-token", nil), 400, "ValidationException")
	if got := m.call("us-east-1", "GET", "/environments", nil); len(got.body["Environments"].([]any)) != 5 || got.body["NextToken"] != nil {
		t.Fatalf("an unpaged list returns every environment: %s", got.raw)
	}
}

func TestMWAAEnvironmentLimitPerRegion(t *testing.T) {
	m := newMWAATest(t)
	for i := 0; i < 10; i++ {
		expect(t, m.call("us-east-1", "PUT", fmt.Sprintf("/environments/env-%d", i), mwaaEnvironment(nil)), 200, "")
	}
	before := m.snapshot()
	r := m.call("us-east-1", "PUT", "/environments/env-10", mwaaEnvironment(nil))
	m.refused("the eleventh environment", before, r, 400, "ValidationException")
	expect(t, m.call("ap-northeast-1", "PUT", "/environments/env-10", mwaaEnvironment(nil)), 200, "")
	expect(t, m.call("us-east-1", "DELETE", "/environments/env-0", nil), 200, "")
	expect(t, m.call("us-east-1", "PUT", "/environments/env-10", mwaaEnvironment(nil)), 200, "")
}

func TestMWAACustomerManagedKeyMustBeAnEnabledNativeKMSKey(t *testing.T) {
	m := newMWAATest(t)
	keyARN := "arn:aws:kms:us-east-1:000000000000:key/" + mwaaKeyID
	m.keys["us-east-1/"+mwaaKeyID] = "Enabled"
	m.keys["us-east-1/aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"] = "Disabled"
	expect(t, m.call("us-east-1", "PUT", "/environments/keyed", mwaaEnvironment(map[string]any{"KmsKey": keyARN})), 200, "")
	expect(t, m.call("us-east-1", "PUT", "/environments/keypath", mwaaEnvironment(map[string]any{"KmsKey": "key/" + mwaaKeyID})), 200, "")
	expect(t, m.call("us-east-1", "PUT", "/environments/keyid", mwaaEnvironment(map[string]any{"KmsKey": mwaaKeyID})), 200, "")
	before := m.snapshot()
	for name, key := range map[string]string{
		"a key that does not exist":     "00000000-0000-0000-0000-000000000000",
		"a disabled key":                "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		"an alias":                      "alias/app",
		"an alias ARN":                  "arn:aws:kms:us-east-1:000000000000:alias/app",
		"the key ARN of another Region": "arn:aws:kms:us-west-2:000000000000:key/" + mwaaKeyID,
	} {
		m.refused(name, before, m.call("us-east-1", "PUT", "/environments/bad", mwaaEnvironment(map[string]any{"KmsKey": key})), 400, "ValidationException")
	}
	m.refused("a key of another Region", before, m.call("ap-northeast-1", "PUT", "/environments/bad", mwaaEnvironment(map[string]any{"KmsKey": mwaaKeyID})), 400, "ValidationException")
	cfg := m.engine.cfg
	cfg.KMSKey = nil
	m.restart(cfg)
	before = m.snapshot()
	m.refused("a customer managed key without native KMS", before, m.call("us-east-1", "PUT", "/environments/bad", mwaaEnvironment(map[string]any{"KmsKey": mwaaKeyID})), 400, "ValidationException")
	expect(t, m.call("us-east-1", "PUT", "/environments/plain", mwaaEnvironment(nil)), 200, "")
	// A failing key lookup is a server fault, not a statement about the key.
	cfg = m.engine.cfg
	cfg.KMSKey = func(context.Context, *sql.Tx, string, string) (string, bool, bool, error) {
		return "", false, false, errors.New("key store unavailable")
	}
	m.restart(cfg)
	before = m.snapshot()
	m.refused("a failing key lookup", before, m.call("us-east-1", "PUT", "/environments/bad", mwaaEnvironment(map[string]any{"KmsKey": mwaaKeyID})), 500, "InternalServerException")
}

func TestMWAAAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	m := newMWAATest(t)
	expect(t, m.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(nil)), 200, "")
	before := m.snapshot()
	var denied string
	for _, call := range m.policy.calls {
		if strings.Contains(call, "CreateEnvironment") {
			denied = strings.Fields(call)[1]
		}
	}
	if denied == "" {
		t.Fatalf("the create action was never evaluated: %v", m.policy.calls)
	}
	m.policy.deny = map[string]bool{denied: true}
	// An invalid body is refused as denied first: no validation detail leaks.
	m.refused("a denied create", before, m.call("us-east-1", "PUT", "/environments/new", mwaaEnvironment(nil)), 403, "AccessDeniedException")
	m.refused("a denied invalid create", before, m.call("us-east-1", "PUT", "/environments/new", mwaaEnvironment(map[string]any{"KmsKey": "00000000-0000-0000-0000-000000000000"})), 403, "AccessDeniedException")
	for _, op := range []struct{ name, method, path string }{
		{"GetEnvironment", "GET", "/environments/etl"}, {"GetEnvironment", "GET", "/environments/missing"},
		{"UpdateEnvironment", "PATCH", "/environments/etl"}, {"DeleteEnvironment", "DELETE", "/environments/etl"},
		{"DeleteEnvironment", "DELETE", "/environments/missing"}, {"ListEnvironments", "GET", "/environments"},
	} {
		m.policy.deny = map[string]bool{strings.Replace(denied, "CreateEnvironment", op.name, 1): true}
		var body any
		if op.method == "PATCH" {
			body = map[string]any{"MaxWorkers": 2}
		}
		m.refused(op.name+" "+op.path, before, m.call("us-east-1", op.method, op.path, body), 403, "AccessDeniedException")
	}
	// An implicit deny is refused the same way.
	m.policy.deny = map[string]bool{}
	cfg := m.engine.cfg
	cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	m.restart(cfg)
	m.refused("an implicit deny", before, m.call("us-east-1", "GET", "/environments/etl", nil), 403, "AccessDeniedException")
	m.refused("an implicit deny of create", before, m.call("us-east-1", "PUT", "/environments/new", mwaaEnvironment(nil)), 403, "AccessDeniedException")
}

func TestMWAAUnboundOperationsAnswerNotImplemented(t *testing.T) {
	m := newMWAATest(t)
	expect(t, m.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(nil)), 200, "")
	before := m.snapshot()
	for _, op := range []struct{ method, path string }{
		{"POST", "/clitoken/etl"}, {"POST", "/webtoken/etl"}, {"POST", "/restapi/etl"}, {"POST", "/metrics/environments/etl"},
	} {
		m.refused(op.method+" "+op.path, before, m.call("us-east-1", op.method, op.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestMWAATagsAreBoundedAndIsolated(t *testing.T) {
	m := newMWAATest(t)
	arn := url.PathEscape("arn:aws:airflow:us-east-1:000000000000:environment/etl")
	expect(t, m.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(map[string]any{"Tags": map[string]any{"team": "a"}})), 200, "")
	expect(t, m.call("us-east-1", "POST", "/tags/"+arn, map[string]any{"Tags": map[string]any{"stage": "dev"}}), 200, "")
	if got := m.call("us-east-1", "GET", "/tags/"+arn, nil); fmt.Sprint(got.body["Tags"]) != "map[stage:dev team:a]" {
		t.Fatalf("tags %s", got.raw)
	}
	many := map[string]any{}
	for i := 0; i < 50; i++ {
		many[fmt.Sprintf("k%d", i)] = "v"
	}
	before := m.snapshot()
	r := m.call("us-east-1", "POST", "/tags/"+arn, map[string]any{"Tags": many})
	if r.status != 400 || m.snapshot() != before {
		t.Fatalf("more than 50 tags: %d %s", r.status, r.raw)
	}
	expect(t, m.call("us-east-1", "DELETE", "/tags/"+arn+"?tagKeys=stage", nil), 200, "")
	if got := m.call("us-east-1", "GET", "/tags/"+arn, nil); fmt.Sprint(got.body["Tags"]) != "map[team:a]" {
		t.Fatalf("tags %s", got.raw)
	}
	expect(t, m.call("ap-northeast-1", "GET", "/tags/"+arn, nil), 404, "ResourceNotFoundException")
}
