package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const medicalRole = "arn:aws:iam::000000000000:role/comprehend-medical"

type medicalTest struct{ *harness }

// newMedicalTest binds the service in two Regions that have an endpoint and
// one (ap-northeast-1) that has none. The clock has non-zero milliseconds.
func newMedicalTest(t *testing.T) *medicalTest {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := &harness{t: t, db: store.Database(), policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
	h.engine, err = New(h.db, h.medicalConfig(), []*Service{comprehendMedical})
	if err != nil {
		t.Fatal(err)
	}
	return &medicalTest{h}
}

func (h *harness) medicalConfig() Config {
	return Config{Regions: []string{"us-east-1", "us-west-2", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}
}

func (m *medicalTest) in(region, op string, input any) reply {
	m.t.Helper()
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", "ComprehendMedical_20181030."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, "comprehendmedical", region)
	return m.do(req)
}

func (m *medicalTest) call(op string, input any) reply {
	m.t.Helper()
	return m.in("us-east-1", op, input)
}

func medicalStart(extra map[string]any) map[string]any {
	input := map[string]any{"InputDataConfig": map[string]any{"S3Bucket": "clinical-notes", "S3Key": "in/"},
		"OutputDataConfig": map[string]any{"S3Bucket": "clinical-results"}, "DataAccessRoleArn": medicalRole, "LanguageCode": "en"}
	for k, v := range extra {
		if v == nil {
			delete(input, k)
			continue
		}
		input[k] = v
	}
	return input
}

func (m *medicalTest) start(jobType string, extra map[string]any) string {
	m.t.Helper()
	r := m.call("Start"+jobType+"Job", medicalStart(extra))
	expect(m.t, r, 200, "")
	id := str(r.body["JobId"])
	if len(id) != 32 {
		m.t.Fatalf("JobId %q is not 32 characters", id)
	}
	return id
}

func (m *medicalTest) jobs() int {
	m.t.Helper()
	var n int
	if err := m.db.QueryRow("SELECT count(*) FROM aws_comprehendmedical_jobs").Scan(&n); err != nil {
		m.t.Fatal(err)
	}
	return n
}

func (m *medicalTest) dump() string {
	m.t.Helper()
	rows, err := m.db.Query("SELECT * FROM aws_comprehendmedical_jobs ORDER BY seq")
	if err != nil {
		m.t.Fatal(err)
	}
	defer rows.Close()
	columns, _ := rows.Columns()
	var out strings.Builder
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			m.t.Fatal(err)
		}
		fmt.Fprintln(&out, values...)
	}
	return out.String()
}

func medicalList(r reply) []any {
	list, _ := r.body["ComprehendMedicalAsyncJobPropertiesList"].([]any)
	return list
}

func medicalIDs(r reply) []string {
	ids := []string{}
	for _, item := range medicalList(r) {
		ids = append(ids, str(item.(map[string]any)["JobId"]))
	}
	return ids
}

func TestComprehendMedicalJobLifecycleOverTheWire(t *testing.T) {
	m := newMedicalTest(t)
	for _, jobType := range medicalJobTypes {
		t.Run(jobType, func(t *testing.T) {
			id := m.start(jobType, map[string]any{"JobName": "notes batch", "KMSKey": "alias/results", "ClientRequestToken": "token-" + jobType})
			r := m.call("Describe"+jobType+"Job", map[string]any{"JobId": id})
			expect(t, r, 200, "")
			job := r.body["ComprehendMedicalAsyncJobProperties"].(map[string]any)
			want := map[string]any{"JobId": id, "JobName": "notes batch", "JobStatus": "FAILED", "Message": medicalFailure, "LanguageCode": "en",
				"DataAccessRoleArn": medicalRole, "KMSKey": "alias/results"}
			if jobType == "PHIDetection" {
				want["Message"] = medicalNoKMS
			}
			for k, v := range want {
				if job[k] != v {
					t.Fatalf("%s = %v, want %v", k, job[k], v)
				}
			}
			if in := job["InputDataConfig"].(map[string]any); in["S3Bucket"] != "clinical-notes" || in["S3Key"] != "in/" {
				t.Fatalf("InputDataConfig %v", in)
			}
			if out := job["OutputDataConfig"].(map[string]any); out["S3Bucket"] != "clinical-results" || out["S3Key"] != nil {
				t.Fatalf("OutputDataConfig %v", out)
			}
			// Timestamps are JSON numbers in epoch seconds with milliseconds.
			for _, member := range []string{"SubmitTime", "EndTime"} {
				n, ok := job[member].(json.Number)
				if !ok || n.String() != "1793966400.123" {
					t.Fatalf("%s = %#v, want the epoch number 1793966400.123", member, job[member])
				}
			}
			for _, absent := range []string{"ManifestFilePath", "ModelVersion", "ExpirationTime"} {
				if _, ok := job[absent]; ok {
					t.Fatalf("%s must not be reported: %v", absent, job)
				}
			}
			list := m.call("List"+jobType+"Jobs", map[string]any{})
			expect(t, list, 200, "")
			if ids := medicalIDs(list); len(ids) != 1 || ids[0] != id {
				t.Fatalf("list %v", ids)
			}
			before := m.dump()
			expect(t, m.call("Stop"+jobType+"Job", map[string]any{"JobId": id}), 400, "InvalidRequestException")
			expect(t, m.call("Stop"+jobType+"Job", map[string]any{"JobId": "0123456789abcdef0123456789abcdef"}), 400, "ResourceNotFoundException")
			expect(t, m.call("Describe"+jobType+"Job", map[string]any{"JobId": "missing"}), 400, "ResourceNotFoundException")
			if m.dump() != before {
				t.Fatal("a refused stop changed state")
			}
		})
	}
	if m.jobs() != len(medicalJobTypes) {
		t.Fatalf("stored %d jobs", m.jobs())
	}
}

func TestComprehendMedicalJobIsFoundOnlyUnderItsOwnType(t *testing.T) {
	m := newMedicalTest(t)
	id := m.start("PHIDetection", nil)
	expect(t, m.call("DescribeEntitiesDetectionV2Job", map[string]any{"JobId": id}), 400, "ResourceNotFoundException")
	expect(t, m.call("StopICD10CMInferenceJob", map[string]any{"JobId": id}), 400, "ResourceNotFoundException")
	if ids := medicalIDs(m.call("ListRxNormInferenceJobs", map[string]any{})); len(ids) != 0 {
		t.Fatalf("another type listed %v", ids)
	}
}

func TestComprehendMedicalSynchronousAnalysisIsNotImplemented(t *testing.T) {
	m := newMedicalTest(t)
	for _, op := range []string{"DetectEntities", "DetectEntitiesV2", "InferICD10CM", "InferRxNorm", "InferSNOMEDCT"} {
		expect(t, m.call(op, map[string]any{"Text": "synthetic note"}), 501, "UnknownOperationException")
	}
	if m.jobs() != 0 {
		t.Fatal("an unimplemented operation stored a job")
	}
}

func TestComprehendMedicalRefusesInvalidStartsWithoutStoring(t *testing.T) {
	m := newMedicalTest(t)
	cases := []struct {
		name  string
		extra map[string]any
		code  string
	}{
		{"language", map[string]any{"LanguageCode": "es"}, ""},
		{"no role", map[string]any{"DataAccessRoleArn": nil}, ""},
		{"role pattern", map[string]any{"DataAccessRoleArn": "arn:aws:iam::000000000000:user/someone"}, ""},
		{"uppercase bucket", map[string]any{"InputDataConfig": map[string]any{"S3Bucket": "Clinical"}}, "InvalidRequestException"},
		{"bucket with space", map[string]any{"OutputDataConfig": map[string]any{"S3Bucket": "has space"}}, "InvalidRequestException"},
		{"bucket with at", map[string]any{"OutputDataConfig": map[string]any{"S3Bucket": "k@xy"}}, "InvalidRequestException"},
		{"short bucket", map[string]any{"OutputDataConfig": map[string]any{"S3Bucket": "ab"}}, ""},
		{"double slash input", map[string]any{"InputDataConfig": map[string]any{"S3Bucket": "notes", "S3Key": "a//b"}}, "InvalidRequestException"},
		{"double slash output", map[string]any{"OutputDataConfig": map[string]any{"S3Bucket": "notes", "S3Key": "out//"}}, "InvalidRequestException"},
		{"token pattern", map[string]any{"ClientRequestToken": "bad token"}, ""},
		{"job name pattern", map[string]any{"JobName": "name#1"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := m.call("StartEntitiesDetectionV2Job", medicalStart(c.extra))
			expect(t, r, 400, c.code)
			if m.jobs() != 0 {
				t.Fatal("a refused start stored a job")
			}
		})
	}
	// The character class admits every documented character, and a trailing
	// period, which the official pattern's lookahead does not exclude.
	id := m.start("EntitiesDetectionV2", map[string]any{"InputDataConfig": map[string]any{"S3Bucket": "a.b-c_9."}, "JobName": "Notes 2026: batch/1 =+-%@",
		"OutputDataConfig": map[string]any{"S3Bucket": "results", "S3Key": "out/run/"}})
	job := m.call("DescribeEntitiesDetectionV2Job", map[string]any{"JobId": id}).body["ComprehendMedicalAsyncJobProperties"].(map[string]any)
	if out := job["OutputDataConfig"].(map[string]any); out["S3Key"] != "out/run/" || job["InputDataConfig"].(map[string]any)["S3Bucket"] != "a.b-c_9." {
		t.Fatalf("stored locations %v", job)
	}
}

func TestComprehendMedicalAuthorizationPrecedesStateAndPassRole(t *testing.T) {
	for _, deny := range []string{"comprehendmedical:StartPHIDetectionJob", "iam:PassRole", "iam:PassRole " + medicalRole} {
		t.Run(deny, func(t *testing.T) {
			m := newMedicalTest(t)
			m.policy.deny[deny] = true
			r := m.call("StartPHIDetectionJob", medicalStart(nil))
			expect(t, r, 403, "AccessDeniedException")
			if m.jobs() != 0 {
				t.Fatal("a denied start stored a job")
			}
		})
	}
	m := newMedicalTest(t)
	m.start("PHIDetection", nil)
	calls := strings.Join(m.policy.calls, "\n")
	if calls != "simulator-admin comprehendmedical:StartPHIDetectionJob *\nsimulator-admin iam:PassRole "+medicalRole {
		t.Fatalf("authorization calls:\n%s", calls)
	}
	// A denial for another role does not refuse this one.
	m.policy.deny["iam:PassRole arn:aws:iam::000000000000:role/other"] = true
	m.start("PHIDetection", nil)
}

func TestComprehendMedicalDeniedReadsDiscloseNothing(t *testing.T) {
	m := newMedicalTest(t)
	id := m.start("SNOMEDCTInference", nil)
	for _, op := range []string{"DescribeSNOMEDCTInferenceJob", "StopSNOMEDCTInferenceJob", "ListSNOMEDCTInferenceJobs"} {
		m.policy.deny["comprehendmedical:"+op] = true
		for _, job := range []string{id, "missing"} {
			r := m.call(op, map[string]any{"JobId": job})
			if op == "ListSNOMEDCTInferenceJobs" {
				r = m.call(op, map[string]any{})
			}
			expect(t, r, 403, "AccessDeniedException")
			if strings.Contains(r.raw, id) {
				t.Fatalf("a denied %s disclosed the job: %s", op, r.raw)
			}
		}
	}
	m.policy.calls = nil
	expect(t, m.call("DescribeRxNormInferenceJob", map[string]any{"JobId": id}), 400, "ResourceNotFoundException")
	if len(m.policy.calls) != 1 || !strings.HasSuffix(m.policy.calls[0], "comprehendmedical:DescribeRxNormInferenceJob *") {
		t.Fatalf("describe authorization: %v", m.policy.calls)
	}
}

func TestComprehendMedicalClientRequestTokenReplays(t *testing.T) {
	m := newMedicalTest(t)
	token := map[string]any{"ClientRequestToken": "replay-1"}
	first := m.start("ICD10CMInference", token)
	m.now = m.now.Add(time.Hour)
	if again := m.start("ICD10CMInference", token); again != first {
		t.Fatalf("a replay started %s, want %s", again, first)
	}
	before := m.dump()
	expect(t, m.call("StartICD10CMInferenceJob", medicalStart(map[string]any{"ClientRequestToken": "replay-1", "JobName": "other"})), 400, "InvalidRequestException")
	if m.dump() != before {
		t.Fatal("a reused token changed state")
	}
	// The token is scoped to the job type.
	if other := m.start("RxNormInference", token); other == first {
		t.Fatal("another job type replayed the token")
	}
	// Without a token every start is a new job.
	if m.start("ICD10CMInference", nil) == m.start("ICD10CMInference", nil) {
		t.Fatal("starts without a token were merged")
	}
	if m.jobs() != 4 {
		t.Fatalf("stored %d jobs, want 4", m.jobs())
	}
}

// A job started without ClientRequestToken stores no token. The text
// "generated-<JobId>" matches the model's token pattern, so a client can send
// it: it must be an unused token, not the key of the tokenless job.
func TestComprehendMedicalStartWithoutATokenStoresNoTokenAClientCanSend(t *testing.T) {
	m := newMedicalTest(t)
	first := m.start("PHIDetection", nil)
	if claimed := m.start("PHIDetection", map[string]any{"ClientRequestToken": "generated-" + first}); claimed == first {
		t.Fatalf("the client token generated-%s returned the job started without a token", first)
	}
	second := m.start("PHIDetection", nil)
	r := m.call("StartPHIDetectionJob", medicalStart(map[string]any{"ClientRequestToken": "generated-" + second, "JobName": "other"}))
	expect(t, r, 200, "")
	if id := str(r.body["JobId"]); id == first || id == second {
		t.Fatalf("an unused client token returned an existing job %s", id)
	}
	if m.jobs() != 4 {
		t.Fatalf("stored %d jobs, want 4", m.jobs())
	}
	var tokenless int
	if err := m.db.QueryRow("SELECT count(*) FROM aws_comprehendmedical_jobs WHERE token IS NULL AND job_id IN (?,?)", first, second).Scan(&tokenless); err != nil {
		t.Fatal(err)
	}
	if tokenless != 2 {
		t.Fatalf("%d of the 2 jobs started without a token store none", tokenless)
	}
	// The supplied tokens still replay.
	if again := m.start("PHIDetection", map[string]any{"ClientRequestToken": "generated-" + second, "JobName": "other"}); again != str(r.body["JobId"]) {
		t.Fatalf("a replay started %s, want %s", again, str(r.body["JobId"]))
	}
}

// A denied List is refused before its NextToken is looked at.
func TestComprehendMedicalDeniedListDoesNotJudgeItsToken(t *testing.T) {
	m := newMedicalTest(t)
	m.start("PHIDetection", nil)
	m.start("PHIDetection", nil)
	token := str(m.call("ListPHIDetectionJobs", map[string]any{"MaxResults": 1}).body["NextToken"])
	if token == "" {
		t.Fatal("the first page carried no NextToken")
	}
	m.policy.deny["comprehendmedical:ListPHIDetectionJobs"] = true
	for _, sent := range []string{"not-a-token", token} {
		expect(t, m.call("ListPHIDetectionJobs", map[string]any{"NextToken": sent}), 403, "AccessDeniedException")
	}
	delete(m.policy.deny, "comprehendmedical:ListPHIDetectionJobs")
	expect(t, m.call("ListPHIDetectionJobs", map[string]any{"NextToken": "not-a-token"}), 400, "InvalidRequestException")
	expect(t, m.call("ListPHIDetectionJobs", map[string]any{"NextToken": token}), 200, "")
}

// DataAccessRoleArn is authorized as iam:PassRole and recorded, and nothing
// else: a role of another account, which no store of this account holds,
// starts a job.
func TestComprehendMedicalRoleIsRecordedButNotLookedUp(t *testing.T) {
	m := newMedicalTest(t)
	const elsewhere = "arn:aws:iam::999999999999:role/does-not-exist"
	id := m.start("RxNormInference", map[string]any{"DataAccessRoleArn": elsewhere})
	r := m.call("DescribeRxNormInferenceJob", map[string]any{"JobId": id})
	expect(t, r, 200, "")
	if job := r.body["ComprehendMedicalAsyncJobProperties"].(map[string]any); job["DataAccessRoleArn"] != elsewhere || job["JobStatus"] != "FAILED" {
		t.Fatalf("job %v", job)
	}
	if last := m.policy.calls[len(m.policy.calls)-2]; last != "simulator-admin iam:PassRole "+elsewhere {
		t.Fatalf("the role was authorized as %q", last)
	}
}

func TestComprehendMedicalListPagesAndFilters(t *testing.T) {
	m := newMedicalTest(t)
	base := m.now
	ids := []string{}
	for i := range 5 {
		m.now = base.Add(time.Duration(i) * time.Minute)
		name := "even"
		if i%2 == 1 {
			name = "odd"
		}
		ids = append(ids, m.start("EntitiesDetectionV2", map[string]any{"JobName": name}))
	}
	page := func(input map[string]any) []string {
		t.Helper()
		got := []string{}
		pages := 0
		for {
			r := m.call("ListEntitiesDetectionV2Jobs", input)
			expect(t, r, 200, "")
			got = append(got, medicalIDs(r)...)
			pages++
			token, ok := r.body["NextToken"].(string)
			if !ok {
				return got
			}
			if pages > 10 {
				t.Fatal("pagination does not end")
			}
			input["NextToken"] = token
		}
	}
	if got := page(map[string]any{"MaxResults": 2}); strings.Join(got, ",") != strings.Join(ids, ",") {
		t.Fatalf("pages %v, want %v", got, ids)
	}
	first := m.call("ListEntitiesDetectionV2Jobs", map[string]any{"MaxResults": 5})
	if _, ok := first.body["NextToken"]; ok || len(medicalIDs(first)) != 5 {
		t.Fatalf("an exact page must carry no token: %s", first.raw)
	}
	if got := page(map[string]any{"MaxResults": 1, "Filter": map[string]any{"JobName": "odd"}}); strings.Join(got, ",") != ids[1]+","+ids[3] {
		t.Fatalf("name filter %v", got)
	}
	if got := page(map[string]any{"Filter": map[string]any{"JobStatus": "SUBMITTED"}}); len(got) != 0 {
		t.Fatalf("status filter %v", got)
	}
	if got := page(map[string]any{"Filter": map[string]any{"JobStatus": "FAILED"}}); len(got) != 5 {
		t.Fatalf("status filter %v", got)
	}
	// SubmitTimeBefore is strict and ascending; SubmitTimeAfter is strict and descending.
	at := float64(base.Add(2*time.Minute).UnixMilli()) / 1000
	if got := page(map[string]any{"MaxResults": 1, "Filter": map[string]any{"SubmitTimeBefore": at}}); strings.Join(got, ",") != ids[0]+","+ids[1] {
		t.Fatalf("before filter %v", got)
	}
	if got := page(map[string]any{"MaxResults": 1, "Filter": map[string]any{"SubmitTimeAfter": at}}); strings.Join(got, ",") != ids[4]+","+ids[3] {
		t.Fatalf("after filter %v", got)
	}
	// One filter at a time, and a token only for its own operation, Region and filter.
	expect(t, m.call("ListEntitiesDetectionV2Jobs", map[string]any{"Filter": map[string]any{"JobName": "odd", "JobStatus": "FAILED"}}), 400, "ValidationException")
	token := str(m.call("ListEntitiesDetectionV2Jobs", map[string]any{"MaxResults": 1}).body["NextToken"])
	expect(t, m.call("ListEntitiesDetectionV2Jobs", map[string]any{"NextToken": token, "Filter": map[string]any{"JobName": "odd"}}), 400, "InvalidRequestException")
	expect(t, m.call("ListPHIDetectionJobs", map[string]any{"NextToken": token}), 400, "InvalidRequestException")
	expect(t, m.in("us-west-2", "ListEntitiesDetectionV2Jobs", map[string]any{"NextToken": token}), 400, "InvalidRequestException")
	expect(t, m.call("ListEntitiesDetectionV2Jobs", map[string]any{"NextToken": "not-a-token"}), 400, "InvalidRequestException")
	expect(t, m.call("ListEntitiesDetectionV2Jobs", map[string]any{"NextToken": token}), 200, "")
	for _, size := range []int{0, 501} {
		expect(t, m.call("ListEntitiesDetectionV2Jobs", map[string]any{"MaxResults": size}), 400, "")
	}
}

func TestComprehendMedicalListDefaultsToOneHundred(t *testing.T) {
	m := newMedicalTest(t)
	for range 101 {
		m.start("PHIDetection", nil)
	}
	r := m.call("ListPHIDetectionJobs", map[string]any{})
	if len(medicalList(r)) != 100 || str(r.body["NextToken"]) == "" {
		t.Fatalf("default page held %d jobs: %v", len(medicalList(r)), r.body["NextToken"])
	}
	next := m.call("ListPHIDetectionJobs", map[string]any{"NextToken": r.body["NextToken"]})
	if len(medicalList(next)) != 1 || next.body["NextToken"] != nil {
		t.Fatalf("second page %s", next.raw)
	}
}

func TestComprehendMedicalJobLimitPerTypeAndRegion(t *testing.T) {
	m := newMedicalTest(t)
	m.start("RxNormInference", nil)
	if _, err := m.db.Exec(`INSERT INTO aws_comprehendmedical_jobs(region,job_type,job_id,seq,status,message,submit_ms,input_bucket,output_bucket,role,language,token,fingerprint)
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<998)
		SELECT 'us-east-1','RxNormInference',printf('%032d',i),100000+i,'FAILED','m',0,'b1b','b2b','r','en','t'||i,'f' FROM n`); err != nil {
		t.Fatal(err)
	}
	m.start("RxNormInference", nil)
	before := m.dump()
	expect(t, m.call("StartRxNormInferenceJob", medicalStart(nil)), 400, "TooManyRequestsException")
	if m.dump() != before {
		t.Fatal("a refused start changed state")
	}
	// Another type and another Region have their own limit.
	m.start("PHIDetection", nil)
	expect(t, m.in("us-west-2", "StartRxNormInferenceJob", medicalStart(nil)), 200, "")
}

func TestComprehendMedicalJobsSurviveARestart(t *testing.T) {
	m := newMedicalTest(t)
	id := m.start("SNOMEDCTInference", map[string]any{"ClientRequestToken": "keep"})
	before := m.call("DescribeSNOMEDCTInferenceJob", map[string]any{"JobId": id}).raw
	engine, err := New(m.db, m.medicalConfig(), []*Service{comprehendMedical})
	if err != nil {
		t.Fatal(err)
	}
	m.engine = engine
	if after := m.call("DescribeSNOMEDCTInferenceJob", map[string]any{"JobId": id}).raw; after != before {
		t.Fatalf("after restart %s, before %s", after, before)
	}
	if again := m.start("SNOMEDCTInference", map[string]any{"ClientRequestToken": "keep"}); again != id {
		t.Fatal("the token was forgotten across a restart")
	}
}

func TestComprehendMedicalRegionsAreIsolatedAndUnofferedRegionsRefused(t *testing.T) {
	m := newMedicalTest(t)
	id := m.start("EntitiesDetectionV2", map[string]any{"ClientRequestToken": "same"})
	expect(t, m.in("us-west-2", "DescribeEntitiesDetectionV2Job", map[string]any{"JobId": id}), 400, "ResourceNotFoundException")
	if ids := medicalIDs(m.in("us-west-2", "ListEntitiesDetectionV2Jobs", map[string]any{})); len(ids) != 0 {
		t.Fatalf("us-west-2 listed %v", ids)
	}
	other := m.in("us-west-2", "StartEntitiesDetectionV2Job", medicalStart(map[string]any{"ClientRequestToken": "same"}))
	expect(t, other, 200, "")
	if str(other.body["JobId"]) == id {
		t.Fatal("a token replayed across Regions")
	}
	before := m.dump()
	for _, op := range []string{"StartEntitiesDetectionV2Job", "ListEntitiesDetectionV2Jobs"} {
		r := m.in("ap-northeast-1", op, medicalStart(nil))
		expect(t, r, 400, "")
		if !strings.Contains(r.raw, "no endpoint in ap-northeast-1") {
			t.Fatalf("refusal %s", r.raw)
		}
	}
	if m.dump() != before {
		t.Fatal("a refused Region changed state")
	}
}

func TestComprehendMedicalConcurrentStartsNeverFail(t *testing.T) {
	m := newMedicalTest(t)
	m.faults = nil // Requests run at the same time.
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			input := medicalStart(nil)
			if i%2 == 0 {
				input["ClientRequestToken"] = "shared"
			}
			data, _ := json.Marshal(input)
			req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
			req.Header.Set("X-Amz-Target", "ComprehendMedical_20181030.StartPHIDetectionJob")
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			sign(req, "comprehendmedical", "us-east-1")
			w := httptest.NewRecorder()
			m.engine.ServeHTTP(w, req)
			statuses <- w.Code
		}()
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 200 {
			t.Fatalf("a concurrent start answered %d", status)
		}
	}
	if m.jobs() != 21 {
		t.Fatalf("stored %d jobs, want 20 distinct and one shared", m.jobs())
	}
}

func TestComprehendMedicalStartIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC) },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{comprehendMedical})
		if err != nil {
			t.Fatal(err)
		}
		return func(ctx context.Context) error {
			data, _ := json.Marshal(medicalStart(nil))
			req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
			req.Header.Set("X-Amz-Target", "ComprehendMedical_20181030.StartEntitiesDetectionV2Job")
			req.Header.Set("Content-Type", "application/x-amz-json-1.1")
			sign(req, "comprehendmedical", "us-east-1")
			w := httptest.NewRecorder()
			e.ServeHTTP(w, req)
			if w.Code != 200 {
				return errors.New(w.Body.String())
			}
			return nil
		}
	}
	sweepFaultsMode(t, faultAtomic, setup)
	sweepFaultsMode(t, faultRecover, setup)
}

func TestComprehendMedicalStartStoresNoRowAtStartUp(t *testing.T) {
	m := newMedicalTest(t)
	var n int
	if err := m.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&n); err != nil || n != 0 || m.jobs() != 0 {
		t.Fatalf("start-up stored rows: %d %v", n, err)
	}
}

func TestComprehendMedicalDamagedRowIsAnErrorNotAnAnswer(t *testing.T) {
	m := newMedicalTest(t)
	id := m.start("PHIDetection", nil)
	if _, err := m.db.Exec("UPDATE aws_comprehendmedical_jobs SET submit_ms='damaged' WHERE job_id=?", id); err != nil {
		t.Fatal(err)
	}
	before := m.dump()
	expect(t, m.call("DescribePHIDetectionJob", map[string]any{"JobId": id}), 500, "")
	expect(t, m.call("ListPHIDetectionJobs", map[string]any{}), 500, "")
	if m.dump() != before {
		t.Fatal("reading a damaged row changed it")
	}
}
