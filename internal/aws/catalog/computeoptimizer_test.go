package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	coWeb   = "arn:aws:ec2:us-east-1:000000000000:instance/i-0123456789abcdef0"
	coBatch = "arn:aws:ec2:us-east-1:000000000000:instance/i-0123456789abcdef1"
	coCache = "arn:aws:ec2:us-east-1:000000000000:instance/i-0123456789abcdef2"
	coTokyo = "arn:aws:ec2:ap-northeast-1:000000000000:instance/i-0fedcba9"
)

// coEntry is one valid file entry; the mutate hook edits it for a refusal case.
func coEntry(arn string, mutate func(map[string]any)) map[string]any {
	entry := map[string]any{
		"instanceArn": arn, "instanceName": "web-1", "currentInstanceType": "m5.xlarge", "instanceState": "running",
		"finding": "Overprovisioned", "findingReasonCodes": []any{"CPUOverprovisioned", "MemoryOverprovisioned"},
		"currentPerformanceRisk": "VeryLow", "inferredWorkloadTypes": []any{"Nginx"}, "lookBackPeriodInDays": 14,
		"utilizationSamples": []any{
			map[string]any{"name": "Cpu", "values": []any{12.5, 40.125, 33}},
			map[string]any{"name": "NETWORK_IN_BYTES_PER_SECOND", "values": []any{1024, 123456.75}},
		},
		"recommendationOptions": []any{
			map[string]any{"instanceType": "m5.large", "rank": 1, "performanceRisk": 1.5, "migrationEffort": "VeryLow",
				"platformDifferences":         []any{},
				"projectedUtilizationSamples": []any{map[string]any{"name": "Cpu", "values": []any{25, 80.25}}}},
			map[string]any{"instanceType": "m6g.large", "rank": 2, "performanceRisk": 2, "migrationEffort": "Medium",
				"platformDifferences": []any{"Architecture"}},
		},
	}
	if mutate != nil {
		mutate(entry)
	}
	return entry
}

func coDocument(entries ...map[string]any) string {
	list := make([]any, len(entries))
	for i, e := range entries {
		list[i] = e
	}
	data, _ := json.Marshal(map[string]any{
		"provenance":              map[string]any{"source": "hand-written test data", "generatedBy": "catalog tests"},
		"instanceRecommendations": list,
	})
	return string(data)
}

// coStandard holds three us-east-1 instances with different findings and one in Tokyo.
func coStandard() string {
	return coDocument(
		coEntry(coWeb, nil),
		coEntry(coBatch, func(e map[string]any) {
			e["finding"], e["findingReasonCodes"] = "Underprovisioned", []any{"CPUUnderprovisioned", "MemoryOverprovisioned"}
			e["inferredWorkloadTypes"] = []any{"Kafka", "Redis"}
			delete(e, "instanceName")
			delete(e, "instanceState")
			delete(e, "currentPerformanceRisk")
		}),
		coEntry(coCache, func(e map[string]any) {
			e["finding"], e["findingReasonCodes"] = "Optimized", []any{}
			e["inferredWorkloadTypes"] = []any{}
		}),
		coEntry(coTokyo, nil),
	)
}

func coParse(t *testing.T, document string) *ComputeOptimizerFixture {
	t.Helper()
	fixture, err := ParseComputeOptimizerFixture([]byte(document))
	if err != nil {
		t.Fatal(err)
	}
	return fixture
}

// coRestart builds a new engine over the same database, as a process restart does.
func coRestart(t *testing.T, h *harness, document string) {
	t.Helper()
	cfg := h.engine.cfg
	cfg.ComputeOptimizer = nil
	if document != "" {
		cfg.ComputeOptimizer = coParse(t, document)
	}
	engine, err := New(h.db, cfg, []*Service{computeOptimizer})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
}

func coHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, computeOptimizer)
	// Milliseconds are not zero, so a timestamp cut to seconds is noticed.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 250e6, time.UTC)
	coRestart(t, h, coStandard())
	return h
}

func (h *harness) coRequest(ctx context.Context, region, op string, input map[string]any) reply {
	h.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
	req.Header.Set("X-Amz-Target", "ComputeOptimizerService."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	sign(req, "compute-optimizer", region)
	return h.do(req)
}

func (h *harness) coIn(region, op string, input map[string]any) reply {
	h.t.Helper()
	return h.coRequest(context.Background(), region, op, input)
}

func (h *harness) co(op string, input map[string]any) reply {
	h.t.Helper()
	return h.coIn("us-east-1", op, input)
}

func coOptIn(t *testing.T, h *harness, region string) {
	t.Helper()
	expect(t, h.coIn(region, "UpdateEnrollmentStatus", map[string]any{"status": "Active"}), 200, "")
}

// coRows is the whole stored state of the service.
func coRows(t *testing.T, h *harness) string {
	t.Helper()
	rows, err := h.db.Query("SELECT region,status,updated_ms FROM aws_co_enrollment ORDER BY region")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var region, status string
		var ms int64
		if err := rows.Scan(&region, &status, &ms); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprint(region, " ", status, " ", ms))
	}
	return strings.Join(out, ";")
}

func coARNs(t *testing.T, r reply) []string {
	t.Helper()
	expect(t, r, 200, "")
	items, ok := r.body["instanceRecommendations"].([]any)
	if !ok {
		t.Fatalf("no instanceRecommendations list: %s", r.raw)
	}
	out := []string{}
	for _, item := range items {
		out = append(out, str(item.(map[string]any)["instanceArn"]))
	}
	return out
}

func TestComputeOptimizerFileIsValidatedWhole(t *testing.T) {
	if got := coParse(t, coStandard()); len(got.InstanceRecommendations) != 4 || len(got.Digest()) != 64 {
		t.Fatalf("valid file: %d entries, digest %q", len(got.InstanceRecommendations), got.Digest())
	}
	if _, err := ParseComputeOptimizerFixture([]byte(`{"provenance":{"source":"s","generatedBy":"g"},"instanceRecommendations":[]}`)); err != nil {
		t.Fatalf("a file without recommendations is valid: %v", err)
	}
	option := func(mutate func(map[string]any)) func(map[string]any) {
		return func(e map[string]any) { mutate(e["recommendationOptions"].([]any)[0].(map[string]any)) }
	}
	samples := func(values ...any) func(map[string]any) {
		return func(e map[string]any) {
			e["utilizationSamples"] = []any{map[string]any{"name": "Cpu", "values": values}}
		}
	}
	many := make([]any, coMaxSamples+1)
	for i := range many {
		many[i] = 1
	}
	tooMany := make([]map[string]any, coMaxRecommendations+1)
	for i := range tooMany {
		tooMany[i] = coEntry(fmt.Sprintf("arn:aws:ec2:us-east-1:000000000000:instance/i-%08x", i), nil)
	}
	valid := coDocument(coEntry(coWeb, nil))
	cases := map[string]struct{ document, mention string }{
		"not JSON":             {`{`, "not valid"},
		"empty file":           {``, "not valid"},
		"cut inside a name":    {`{"prov`, "not valid"},
		"unknown member":       {strings.Replace(valid, `"finding"`, `"findings"`, 1), `"findings" is not a member`},
		"wrong letter case":    {strings.Replace(valid, `"instanceArn"`, `"InstanceArn"`, 1), `"InstanceArn" is not a member`},
		"member twice":         {`{"provenance":{"source":"a","source":"b","generatedBy":"g"},"instanceRecommendations":[]}`, "appears twice"},
		"trailing document":    {valid + `{}`, "exactly one JSON document"},
		"trailing bracket":     {valid + `]`, "exactly one JSON document"},
		"nested too deeply":    {`{"provenance":[[[[[[[[[1]]]]]]]]]}`, "nested too deeply"},
		"misplaced member":     {`{"provenance":{"source":"s","generatedBy":"g","rank":1},"instanceRecommendations":[]}`, "not valid"},
		"wrong type":           {strings.Replace(valid, `"rank":1`, `"rank":"1"`, 1), "not valid"},
		"null sample":          {strings.Replace(valid, `[12.5,40.125,33]`, `[12.5,null,33]`, 1), "null is not a value"},
		"null only sample":     {strings.Replace(valid, `[12.5,40.125,33]`, `[null]`, 1), "null is not a value"},
		"null risk":            {strings.Replace(valid, `"performanceRisk":1.5`, `"performanceRisk":null`, 1), "null is not a value"},
		"null optional member": {strings.Replace(valid, `"instanceName":"web-1"`, `"instanceName":null`, 1), "null is not a value"},
		"no provenance":        {`{"instanceRecommendations":[]}`, "provenance: source"},
		"no generatedBy":       {`{"provenance":{"source":"s"},"instanceRecommendations":[]}`, "provenance: generatedBy"},
		"provenance control":   {`{"provenance":{"source":"a\u0007","generatedBy":"g"},"instanceRecommendations":[]}`, "printable ASCII"},
		"provenance too long":  {`{"provenance":{"source":"` + strings.Repeat("s", coMaxTextLength+1) + `","generatedBy":"g"},"instanceRecommendations":[]}`, "1 to 255"},
		"too many entries":     {coDocument(tooMany...), "at most 200"},
		"ARN of a volume":      {coDocument(coEntry("arn:aws:ec2:us-east-1:000000000000:volume/vol-0123456789abcdef0", nil)), "instanceArn must be"},
		"ARN short account":    {coDocument(coEntry("arn:aws:ec2:us-east-1:00000000000:instance/i-0123456789abcdef0", nil)), "instanceArn must be"},
		"ARN upper-case id":    {coDocument(coEntry("arn:aws:ec2:us-east-1:000000000000:instance/i-0123456789ABCDEF0", nil)), "instanceArn must be"},
		"ARN nine-digit id":    {coDocument(coEntry("arn:aws:ec2:us-east-1:000000000000:instance/i-012345678", nil)), "instanceArn must be"},
		"ARN without Region":   {coDocument(coEntry("arn:aws:ec2::000000000000:instance/i-01234567", nil)), "instanceArn must be"},
		"ARN with suffix":      {coDocument(coEntry(coWeb+"/x", nil)), "instanceArn must be"},
		"ARN twice":            {coDocument(coEntry(coWeb, nil), coEntry(coWeb, nil)), "used twice"},
		"name not printable":   {coDocument(coEntry(coWeb, func(e map[string]any) { e["instanceName"] = "web\n1" })), "instanceName"},
		"instance type":        {coDocument(coEntry(coWeb, func(e map[string]any) { e["currentInstanceType"] = "m5" })), "currentInstanceType"},
		"instance type case":   {coDocument(coEntry(coWeb, func(e map[string]any) { e["currentInstanceType"] = "M5.large" })), "currentInstanceType"},
		"instance state":       {coDocument(coEntry(coWeb, func(e map[string]any) { e["instanceState"] = "rebooting" })), "instanceState"},
		"current risk":         {coDocument(coEntry(coWeb, func(e map[string]any) { e["currentPerformanceRisk"] = "None" })), "currentPerformanceRisk"},
		"finding of a group":   {coDocument(coEntry(coWeb, func(e map[string]any) { e["finding"] = "NotOptimized" })), "finding must be"},
		"no finding":           {coDocument(coEntry(coWeb, func(e map[string]any) { delete(e, "finding") })), "finding must be"},
		"unknown reason":       {coDocument(coEntry(coWeb, func(e map[string]any) { e["findingReasonCodes"] = []any{"CpuOverprovisioned"} })), "findingReasonCodes"},
		"reason twice":         {coDocument(coEntry(coWeb, func(e map[string]any) { e["findingReasonCodes"] = []any{"CPUOverprovisioned", "CPUOverprovisioned"} })), "findingReasonCodes"},
		"under without reason": {coDocument(coEntry(coWeb, func(e map[string]any) { e["finding"] = "Underprovisioned" })), "at least one under-provisioned reason code"},
		"over without reason":  {coDocument(coEntry(coWeb, func(e map[string]any) { e["findingReasonCodes"] = []any{} })), "needs an over-provisioned reason code"},
		"over with under": {coDocument(coEntry(coWeb, func(e map[string]any) {
			e["findingReasonCodes"] = []any{"CPUOverprovisioned", "MemoryUnderprovisioned"}
		})), "no under-provisioned one"},
		"optimized with reason": {coDocument(coEntry(coWeb, func(e map[string]any) { e["finding"] = "Optimized" })), "has no reason codes"},
		"unknown workload":      {coDocument(coEntry(coWeb, func(e map[string]any) { e["inferredWorkloadTypes"] = []any{"MySql"} })), "inferredWorkloadTypes"},
		"workload twice":        {coDocument(coEntry(coWeb, func(e map[string]any) { e["inferredWorkloadTypes"] = []any{"Redis", "Redis"} })), "inferredWorkloadTypes"},
		"look-back period":      {coDocument(coEntry(coWeb, func(e map[string]any) { e["lookBackPeriodInDays"] = 30 })), "14, 32 or 93"},
		"no look-back period":   {coDocument(coEntry(coWeb, func(e map[string]any) { delete(e, "lookBackPeriodInDays") })), "14, 32 or 93"},
		"no samples":            {coDocument(coEntry(coWeb, func(e map[string]any) { e["utilizationSamples"] = []any{} })), "at least one metric"},
		"unknown metric": {coDocument(coEntry(coWeb, func(e map[string]any) {
			e["utilizationSamples"] = []any{map[string]any{"name": "CPU", "values": []any{1}}}
		})), "must name each metric once"},
		"metric twice": {coDocument(coEntry(coWeb, func(e map[string]any) {
			e["utilizationSamples"] = []any{map[string]any{"name": "Cpu", "values": []any{1}}, map[string]any{"name": "Cpu", "values": []any{2}}}
		})), "must name each metric once"},
		"no values":            {coDocument(coEntry(coWeb, samples([]any{}...))), "needs 1 to 2232 values"},
		"too many values":      {coDocument(coEntry(coWeb, samples(many...))), "needs 1 to 2232 values"},
		"negative value":       {coDocument(coEntry(coWeb, samples(5, -0.5))), "must not be negative"},
		"percentage above 100": {coDocument(coEntry(coWeb, samples(100.5))), "at most 100"},
		"no options":           {coDocument(coEntry(coWeb, func(e map[string]any) { e["recommendationOptions"] = []any{} })), "needs 1 to 3 options"},
		"four options": {coDocument(coEntry(coWeb, func(e map[string]any) {
			var list []any
			for i := 1; i <= 4; i++ {
				list = append(list, map[string]any{"instanceType": "m5.large", "rank": i, "performanceRisk": 1})
			}
			e["recommendationOptions"] = list
		})), "needs 1 to 3 options"},
		"option type":      {coDocument(coEntry(coWeb, option(func(o map[string]any) { o["instanceType"] = "large" }))), "instanceType"},
		"rank from zero":   {coDocument(coEntry(coWeb, option(func(o map[string]any) { o["rank"] = 0 }))), "rank must be 1"},
		"rank repeated":    {coDocument(coEntry(coWeb, func(e map[string]any) { e["recommendationOptions"].([]any)[1].(map[string]any)["rank"] = 1 })), "rank must be 2"},
		"risk above four":  {coDocument(coEntry(coWeb, option(func(o map[string]any) { o["performanceRisk"] = 4.5 }))), "performanceRisk must be 0 to 4"},
		"negative risk":    {coDocument(coEntry(coWeb, option(func(o map[string]any) { o["performanceRisk"] = -1 }))), "performanceRisk must be 0 to 4"},
		"migration effort": {coDocument(coEntry(coWeb, option(func(o map[string]any) { o["migrationEffort"] = "VeryHigh" }))), "migrationEffort"},
		"platform unknown": {coDocument(coEntry(coWeb, option(func(o map[string]any) { o["platformDifferences"] = []any{"Kernel"} }))), "platformDifferences"},
		"platform twice":   {coDocument(coEntry(coWeb, option(func(o map[string]any) { o["platformDifferences"] = []any{"Hypervisor", "Hypervisor"} }))), "platformDifferences"},
		"projected network": {coDocument(coEntry(coWeb, option(func(o map[string]any) {
			o["projectedUtilizationSamples"] = []any{map[string]any{"name": "NETWORK_IN_BYTES_PER_SECOND", "values": []any{1}}}
		}))), "from Cpu, Memory"},
		"projected above": {coDocument(coEntry(coWeb, option(func(o map[string]any) {
			o["projectedUtilizationSamples"] = []any{map[string]any{"name": "Memory", "values": []any{101}}}
		}))), "at most 100"},
		"larger than 1 MiB":  {`{"provenance":{"source":"s","generatedBy":"g"},"instanceRecommendations":[]}` + strings.Repeat(" ", coFileLimit), "larger than"},
		"number as exponent": {strings.Replace(valid, `"lookBackPeriodInDays":14`, `"lookBackPeriodInDays":1.4e1`, 1), "not valid"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseComputeOptimizerFixture([]byte(tc.document))
			if err == nil || !strings.Contains(err.Error(), tc.mention) {
				t.Fatalf("want an error mentioning %q, got %v", tc.mention, err)
			}
		})
	}
	// The boundary values of each numeric rule are accepted.
	edge := coDocument(coEntry(coWeb, func(e map[string]any) {
		e["lookBackPeriodInDays"] = 93
		e["utilizationSamples"] = []any{map[string]any{"name": "Cpu", "values": append(many[:coMaxSamples-1:coMaxSamples-1], 100)},
			map[string]any{"name": "Memory", "values": []any{0}}}
		o := e["recommendationOptions"].([]any)
		o[0].(map[string]any)["performanceRisk"], o[1].(map[string]any)["performanceRisk"] = 0, 4
		e["recommendationOptions"] = append(o, map[string]any{"instanceType": "u-6tb1.metal", "rank": 3, "performanceRisk": 3})
	}))
	if _, err := ParseComputeOptimizerFixture([]byte(edge)); err != nil {
		t.Fatalf("boundary values were refused: %v", err)
	}
}

func TestComputeOptimizerFileMustBeARegularFileOfBoundedSize(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.json")
	if err := os.WriteFile(good, []byte(coStandard()), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture, err := LoadComputeOptimizerFixture(good)
	if err != nil {
		t.Fatal(err)
	}
	summary := fixture.Summary()
	for _, part := range []string{"4 synthetic operator-supplied", "not AWS findings", `"hand-written test data"`, `"catalog tests"`, fixture.Digest()} {
		if !strings.Contains(summary, part) {
			t.Fatalf("the start-up summary %q lacks %q", summary, part)
		}
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large.json")
	if err := os.WriteFile(large, bytes.Repeat([]byte(" "), coFileLimit+1), 0o600); err != nil {
		t.Fatal(err)
	}
	invalid := filepath.Join(dir, "invalid.json")
	if err := os.WriteFile(invalid, []byte(`{"provenance":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "unreadable.json")
	if err := os.WriteFile(secret, []byte(coStandard()), 0o000); err != nil {
		t.Fatal(err)
	}
	for path, mention := range map[string]string{
		link: "regular file", dir: "regular file", filepath.Join(dir, "none.json"): "no such file",
		large: "larger than", invalid: "provenance: source",
	} {
		if _, err := LoadComputeOptimizerFixture(path); err == nil || !strings.Contains(err.Error(), mention) {
			t.Errorf("%s: want an error mentioning %q, got %v", filepath.Base(path), mention, err)
		}
	}
	if os.Geteuid() != 0 {
		if _, err := LoadComputeOptimizerFixture(secret); err == nil {
			t.Error("an unreadable file was loaded")
		}
	}
}

func TestComputeOptimizerEngineRefusesAFileForAnotherAccountOrRegion(t *testing.T) {
	h := newHarness(t, computeOptimizer)
	for name, document := range map[string]string{
		"another account":   coDocument(coEntry("arn:aws:ec2:us-east-1:111111111111:instance/i-01234567", nil)),
		"unserved Region":   coDocument(coEntry("arn:aws:ec2:eu-west-1:000000000000:instance/i-01234567", nil)),
		"second entry only": coDocument(coEntry(coWeb, nil), coEntry("arn:aws:ec2:eu-west-1:000000000000:instance/i-01234567", nil)),
	} {
		cfg := h.engine.cfg
		cfg.ComputeOptimizer = coParse(t, document)
		if _, err := New(h.db, cfg, []*Service{computeOptimizer}); err == nil || !strings.Contains(err.Error(), "account 000000000000 and a Region the simulator serves") {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A value built in code is validated again, so an unchecked one cannot be served.
	cfg := h.engine.cfg
	cfg.ComputeOptimizer = &ComputeOptimizerFixture{InstanceRecommendations: []ComputeOptimizerInstance{{InstanceArn: "x"}}}
	if _, err := New(h.db, cfg, []*Service{computeOptimizer}); err == nil {
		t.Fatal("an engine accepted an invalid recommendations file")
	}
}

func TestComputeOptimizerEnrollmentWireShapeAndTimestamps(t *testing.T) {
	h := coHarness(t)
	fresh := h.co("GetEnrollmentStatus", nil)
	expect(t, fresh, 200, "")
	if fresh.raw != `{"memberAccountsEnrolled":false,"status":"Inactive"}` {
		t.Fatalf("a Region that never opted in: %s", fresh.raw)
	}
	in := h.co("UpdateEnrollmentStatus", map[string]any{"status": "Active", "includeMemberAccounts": false})
	expect(t, in, 200, "")
	if in.raw != `{"status":"Active"}` || in.header.Get("Content-Type") != "application/x-amz-json-1.0" {
		t.Fatalf("opt-in: %s %s", in.header.Get("Content-Type"), in.raw)
	}
	active := h.co("GetEnrollmentStatus", nil)
	// A JSON-protocol timestamp is epoch seconds as a number, with milliseconds.
	if active.raw != `{"lastUpdatedTimestamp":1793966400.25,"memberAccountsEnrolled":false,"status":"Active"}` {
		t.Fatalf("opted in: %s", active.raw)
	}
	// Repeating the current status is accepted and changes nothing.
	h.now = h.now.Add(time.Hour)
	before := coRows(t, h)
	expect(t, h.co("UpdateEnrollmentStatus", map[string]any{"status": "Active"}), 200, "")
	if coRows(t, h) != before || h.co("GetEnrollmentStatus", nil).raw != active.raw {
		t.Fatal("repeating the status rewrote the enrollment")
	}
	out := h.co("UpdateEnrollmentStatus", map[string]any{"status": "Inactive"})
	if out.raw != `{"status":"Inactive"}` {
		t.Fatalf("opt-out: %s", out.raw)
	}
	if got := h.co("GetEnrollmentStatus", nil).raw; got != `{"lastUpdatedTimestamp":1793970000.25,"memberAccountsEnrolled":false,"status":"Inactive"}` {
		t.Fatalf("opted out: %s", got)
	}
	// Opting out of a Region that never opted in stores nothing.
	expect(t, h.coIn("ap-northeast-1", "UpdateEnrollmentStatus", map[string]any{"status": "Inactive"}), 200, "")
	if strings.Contains(coRows(t, h), "ap-northeast-1") {
		t.Fatalf("an opt-out of a Region that never opted in stored a row: %s", coRows(t, h))
	}
}

func TestComputeOptimizerEnrollmentRefusalsChangeNothing(t *testing.T) {
	h := coHarness(t)
	coOptIn(t, h, "us-east-1")
	before := coRows(t, h)
	for name, tc := range map[string]struct {
		input map[string]any
		code  string
	}{
		"Pending":                {map[string]any{"status": "Pending"}, "InvalidParameterValueException"},
		"Failed":                 {map[string]any{"status": "Failed"}, "InvalidParameterValueException"},
		"members on opt-out":     {map[string]any{"status": "Inactive", "includeMemberAccounts": true}, "InvalidParameterValueException"},
		"members on opt-in":      {map[string]any{"status": "Active", "includeMemberAccounts": true}, "InvalidParameterValueException"},
		"no status":              {map[string]any{}, "InvalidParameterValueException"},
		"status not in the enum": {map[string]any{"status": "Enabled"}, "InvalidParameterValueException"},
		"unknown member":         {map[string]any{"status": "Inactive", "reason": "x"}, "InvalidParameterValueException"},
		"status of another type": {map[string]any{"status": true}, "InvalidParameterValueException"},
	} {
		r := h.co("UpdateEnrollmentStatus", tc.input)
		if r.status != 400 || r.code() != tc.code {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
		if coRows(t, h) != before {
			t.Fatalf("%s changed the enrollment", name)
		}
	}
	// The two includeMemberAccounts refusals state their own reason.
	if r := h.co("UpdateEnrollmentStatus", map[string]any{"status": "Inactive", "includeMemberAccounts": true}); !strings.Contains(r.raw, "when opting out") {
		t.Fatalf("opt-out refusal: %s", r.raw)
	}
	if r := h.co("UpdateEnrollmentStatus", map[string]any{"status": "Active", "includeMemberAccounts": true}); !strings.Contains(r.raw, "enrolls no organization member accounts") {
		t.Fatalf("opt-in refusal: %s", r.raw)
	}
	expect(t, h.co("GetEnrollmentStatus", map[string]any{"accountId": "000000000000"}), 400, "InvalidParameterValueException")
}

func TestComputeOptimizerRecommendationsRequireOptIn(t *testing.T) {
	h := coHarness(t)
	refused := h.co("GetEC2InstanceRecommendations", nil)
	// The API reference documents OptInRequiredException as HTTP 403.
	expect(t, refused, 403, "OptInRequiredException")
	if strings.Contains(refused.raw, "i-0123456789abcdef0") {
		t.Fatalf("a Region that is not opted in disclosed a recommendation: %s", refused.raw)
	}
	coOptIn(t, h, "us-east-1")
	if got := coARNs(t, h.co("GetEC2InstanceRecommendations", nil)); !slices.Equal(got, []string{coWeb, coBatch, coCache}) {
		t.Fatalf("opted in: %v", got)
	}
	expect(t, h.co("UpdateEnrollmentStatus", map[string]any{"status": "Inactive"}), 200, "")
	expect(t, h.co("GetEC2InstanceRecommendations", nil), 403, "OptInRequiredException")
	// Opting in again serves the file at once.
	coOptIn(t, h, "us-east-1")
	if got := coARNs(t, h.co("GetEC2InstanceRecommendations", nil)); len(got) != 3 {
		t.Fatalf("opted in again: %v", got)
	}
}

func TestComputeOptimizerRecommendationWireShape(t *testing.T) {
	h := coHarness(t)
	coOptIn(t, h, "us-east-1")
	r := h.co("GetEC2InstanceRecommendations", map[string]any{"instanceArns": []string{coWeb}})
	expect(t, r, 200, "")
	want := `{"errors":[],"instanceRecommendations":[{"accountId":"000000000000","currentInstanceType":"m5.xlarge","currentPerformanceRisk":"VeryLow",` +
		`"finding":"Overprovisioned","findingReasonCodes":["CPUOverprovisioned","MemoryOverprovisioned"],"inferredWorkloadTypes":["Nginx"],` +
		`"instanceArn":"` + coWeb + `","instanceName":"web-1","instanceState":"running","lookBackPeriodInDays":14,` +
		`"recommendationOptions":[{"instanceType":"m5.large","migrationEffort":"VeryLow","performanceRisk":1.5,"platformDifferences":[],` +
		`"projectedUtilizationMetrics":[{"name":"Cpu","statistic":"Maximum","value":80.25}],"rank":1},` +
		`{"instanceType":"m6g.large","migrationEffort":"Medium","performanceRisk":2,"platformDifferences":["Architecture"],"rank":2}],` +
		`"recommendationSources":[{"recommendationSourceArn":"` + coWeb + `","recommendationSourceType":"Ec2Instance"}],` +
		// Each metric reports the highest of its samples as the Maximum statistic.
		`"utilizationMetrics":[{"name":"Cpu","statistic":"Maximum","value":40.125},{"name":"NETWORK_IN_BYTES_PER_SECOND","statistic":"Maximum","value":123456.75}]}]}`
	if r.raw != want {
		t.Fatalf("wire shape:\n got %s\nwant %s", r.raw, want)
	}
	// Optional members the file leaves out are absent, not empty.
	batch := h.co("GetEC2InstanceRecommendations", map[string]any{"instanceArns": []string{coBatch}}).body["instanceRecommendations"].([]any)[0].(map[string]any)
	for _, member := range []string{"instanceName", "instanceState", "currentPerformanceRisk", "lastRefreshTimestamp", "tags", "effectiveRecommendationPreferences"} {
		if _, present := batch[member]; present {
			t.Errorf("%s is returned although nothing holds it", member)
		}
	}
	cache := h.co("GetEC2InstanceRecommendations", map[string]any{"instanceArns": []string{coCache}}).body["instanceRecommendations"].([]any)[0].(map[string]any)
	if _, present := cache["findingReasonCodes"]; present || cache["finding"] != "Optimized" {
		t.Fatalf("optimized instance: %v", cache)
	}
}

func TestComputeOptimizerRecommendationFilters(t *testing.T) {
	h := coHarness(t)
	coOptIn(t, h, "us-east-1")
	filter := func(name string, values ...string) map[string]any {
		return map[string]any{"name": name, "values": values}
	}
	for name, tc := range map[string]struct {
		input map[string]any
		want  []string
	}{
		"no restriction":          {nil, []string{coWeb, coBatch, coCache}},
		"empty lists":             {map[string]any{"instanceArns": []string{}, "filters": []any{}, "accountIds": []string{}, "recommendationPreferences": map[string]any{"cpuVendorArchitectures": []string{}}}, []string{coWeb, coBatch, coCache}},
		"own account":             {map[string]any{"accountIds": []string{"000000000000"}}, []string{coWeb, coBatch, coCache}},
		"one ARN":                 {map[string]any{"instanceArns": []string{coBatch}}, []string{coBatch}},
		"ARNs in file order once": {map[string]any{"instanceArns": []string{coCache, coWeb, coCache}}, []string{coWeb, coCache}},
		"ARN without an entry":    {map[string]any{"instanceArns": []string{"arn:aws:ec2:us-east-1:000000000000:instance/i-ffffffff", coWeb}}, []string{coWeb}},
		"ARN of another Region":   {map[string]any{"instanceArns": []string{coTokyo}}, []string{}},
		"finding":                 {map[string]any{"filters": []any{filter("Finding", "Underprovisioned")}}, []string{coBatch}},
		"finding values are ORed": {map[string]any{"filters": []any{filter("Finding", "Optimized", "Overprovisioned")}}, []string{coWeb, coCache}},
		"finding of groups":       {map[string]any{"filters": []any{filter("Finding", "NotOptimized")}}, []string{}},
		"reason code":             {map[string]any{"filters": []any{filter("FindingReasonCodes", "MemoryOverprovisioned")}}, []string{coWeb, coBatch}},
		"reason code of one":      {map[string]any{"filters": []any{filter("FindingReasonCodes", "CPUUnderprovisioned", "GPUOverprovisioned")}}, []string{coBatch}},
		"reason code of none":     {map[string]any{"filters": []any{filter("FindingReasonCodes", "DiskIOPSOverprovisioned")}}, []string{}},
		"workload":                {map[string]any{"filters": []any{filter("InferredWorkloadTypes", "Redis")}}, []string{coBatch}},
		"workload of none":        {map[string]any{"filters": []any{filter("InferredWorkloadTypes", "SQLServer")}}, []string{}},
		"source type instance":    {map[string]any{"filters": []any{filter("RecommendationSourceType", "Ec2Instance")}}, []string{coWeb, coBatch, coCache}},
		"source type group":       {map[string]any{"filters": []any{filter("RecommendationSourceType", "AutoScalingGroup")}}, []string{}},
		"filters are ANDed":       {map[string]any{"filters": []any{filter("FindingReasonCodes", "MemoryOverprovisioned"), filter("Finding", "Overprovisioned")}}, []string{coWeb}},
		"same name twice is ANDed": {map[string]any{"filters": []any{filter("FindingReasonCodes", "MemoryOverprovisioned"), filter("FindingReasonCodes", "CPUUnderprovisioned")}},
			[]string{coBatch}},
		"filter and ARNs": {map[string]any{"instanceArns": []string{coWeb, coCache}, "filters": []any{filter("Finding", "Optimized")}}, []string{coCache}},
	} {
		if got := coARNs(t, h.co("GetEC2InstanceRecommendations", tc.input)); !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
	for name, input := range map[string]map[string]any{
		"value of another filter":   {"filters": []any{filter("Finding", "CPUOverprovisioned")}},
		"unknown finding":           {"filters": []any{filter("Finding", "Idle")}},
		"unknown source type":       {"filters": []any{filter("RecommendationSourceType", "EbsVolume")}},
		"unknown reason":            {"filters": []any{filter("FindingReasonCodes", "CPU")}},
		"unknown workload":          {"filters": []any{filter("InferredWorkloadTypes", "MySql")}},
		"second value unknown":      {"filters": []any{filter("Finding", "Optimized", "optimized")}},
		"filter without values":     {"filters": []any{map[string]any{"name": "Finding"}}},
		"filter with empty values":  {"filters": []any{filter("Finding")}},
		"filter without a name":     {"filters": []any{map[string]any{"values": []string{"Optimized"}}}},
		"tag filter":                {"filters": []any{filter("tag:Owner", "TeamA")}},
		"two accounts":              {"accountIds": []string{"000000000000", "000000000000"}},
		"another account":           {"accountIds": []string{"111111111111"}},
		"architecture":              {"recommendationPreferences": map[string]any{"cpuVendorArchitectures": []string{"AWS_ARM64"}}},
		"current architecture":      {"recommendationPreferences": map[string]any{"cpuVendorArchitectures": []string{"CURRENT"}}},
		"maxResults above 1,000":    {"maxResults": 1001},
		"negative maxResults":       {"maxResults": -1},
		"unknown member":            {"instanceIds": []string{"i-01234567"}},
		"token of nothing":          {"nextToken": "0000000000000000" + "0000000000000001"},
		"token that is not a token": {"nextToken": "x"},
	} {
		r := h.co("GetEC2InstanceRecommendations", input)
		if r.status != 400 || r.code() != "InvalidParameterValueException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
}

func TestComputeOptimizerRecommendationPages(t *testing.T) {
	h := coHarness(t)
	coOptIn(t, h, "us-east-1")
	first := h.co("GetEC2InstanceRecommendations", map[string]any{"maxResults": 1})
	if got := coARNs(t, first); !slices.Equal(got, []string{coWeb}) {
		t.Fatalf("first page: %v", got)
	}
	token := str(first.body["nextToken"])
	second := h.co("GetEC2InstanceRecommendations", map[string]any{"maxResults": 1, "nextToken": token})
	if got := coARNs(t, second); !slices.Equal(got, []string{coBatch}) {
		t.Fatalf("second page: %v", got)
	}
	// A larger page size continues the same listing; the last page has no token.
	last := h.co("GetEC2InstanceRecommendations", map[string]any{"maxResults": 5, "nextToken": str(second.body["nextToken"])})
	if got := coARNs(t, last); !slices.Equal(got, []string{coCache}) || last.body["nextToken"] != nil {
		t.Fatalf("last page: %v %v", got, last.body["nextToken"])
	}
	// A page that ends exactly at the last entry has no token either.
	if exact := h.co("GetEC2InstanceRecommendations", map[string]any{"maxResults": 3}); len(coARNs(t, exact)) != 3 || exact.body["nextToken"] != nil {
		t.Fatalf("exact page: %s", exact.raw)
	}
	// A token is bound to its filters, its Region and the loaded file.
	finding := map[string]any{"name": "Finding", "values": []string{"Overprovisioned", "Underprovisioned"}}
	expect(t, h.co("GetEC2InstanceRecommendations", map[string]any{"nextToken": token, "filters": []any{finding}}), 400, "InvalidParameterValueException")
	expect(t, h.co("GetEC2InstanceRecommendations", map[string]any{"nextToken": token, "instanceArns": []string{coBatch}}), 400, "InvalidParameterValueException")
	coOptIn(t, h, "ap-northeast-1")
	expect(t, h.coIn("ap-northeast-1", "GetEC2InstanceRecommendations", map[string]any{"nextToken": token}), 400, "InvalidParameterValueException")
	filtered := h.co("GetEC2InstanceRecommendations", map[string]any{"maxResults": 1, "filters": []any{finding}})
	next := h.co("GetEC2InstanceRecommendations", map[string]any{"maxResults": 1, "filters": []any{finding}, "nextToken": str(filtered.body["nextToken"])})
	if got := coARNs(t, next); !slices.Equal(got, []string{coBatch}) || next.body["nextToken"] != nil {
		t.Fatalf("filtered second page: %v %v", got, next.body["nextToken"])
	}
	coRestart(t, h, coDocument(coEntry(coWeb, nil), coEntry(coBatch, nil), coEntry(coCache, nil)))
	expect(t, h.co("GetEC2InstanceRecommendations", map[string]any{"maxResults": 1, "nextToken": token}), 400, "InvalidParameterValueException")

	// Without maxResults, and with 0, a page holds 100 entries and the rest follows.
	entries := make([]map[string]any, 0, 130)
	for i := 0; i < 130; i++ {
		entries = append(entries, coEntry(fmt.Sprintf("arn:aws:ec2:us-east-1:000000000000:instance/i-%08x", i), nil))
	}
	coRestart(t, h, coDocument(entries...))
	for _, input := range []map[string]any{nil, {"maxResults": 0}} {
		page := h.co("GetEC2InstanceRecommendations", input)
		if len(coARNs(t, page)) != coDefaultPage {
			t.Fatalf("default page of %v holds %d entries", input, len(coARNs(t, page)))
		}
		rest := map[string]any{"nextToken": str(page.body["nextToken"])}
		if input != nil {
			rest["maxResults"] = 0
		}
		if got := coARNs(t, h.co("GetEC2InstanceRecommendations", rest)); len(got) != 30 || got[29] != "arn:aws:ec2:us-east-1:000000000000:instance/i-00000081" {
			t.Fatalf("second default page: %d entries", len(got))
		}
	}
	if all := h.co("GetEC2InstanceRecommendations", map[string]any{"maxResults": 1000}); len(coARNs(t, all)) != 130 || all.body["nextToken"] != nil {
		t.Fatal("maxResults 1,000 did not return every entry")
	}
}

func TestComputeOptimizerRegionsAreIsolated(t *testing.T) {
	h := coHarness(t)
	coOptIn(t, h, "ap-northeast-1")
	if got := h.co("GetEnrollmentStatus", nil).body["status"]; got != "Inactive" {
		t.Fatalf("opting in Tokyo changed us-east-1 to %v", got)
	}
	expect(t, h.co("GetEC2InstanceRecommendations", nil), 403, "OptInRequiredException")
	if got := coARNs(t, h.coIn("ap-northeast-1", "GetEC2InstanceRecommendations", nil)); !slices.Equal(got, []string{coTokyo}) {
		t.Fatalf("Tokyo lists %v", got)
	}
	h.now = h.now.Add(time.Minute)
	coOptIn(t, h, "us-east-1")
	expect(t, h.coIn("ap-northeast-1", "UpdateEnrollmentStatus", map[string]any{"status": "Inactive"}), 200, "")
	if got := h.co("GetEnrollmentStatus", nil).raw; got != `{"lastUpdatedTimestamp":1793966460.25,"memberAccountsEnrolled":false,"status":"Active"}` {
		t.Fatalf("opting out Tokyo changed us-east-1: %s", got)
	}
	if got := coARNs(t, h.co("GetEC2InstanceRecommendations", nil)); slices.Contains(got, coTokyo) || len(got) != 3 {
		t.Fatalf("us-east-1 lists %v", got)
	}
	// A Region the simulator does not serve is refused before any state is read.
	if r := h.coIn("eu-west-1", "GetEnrollmentStatus", nil); r.status != 400 {
		t.Fatalf("unserved Region: %d %s", r.status, r.raw)
	}
}

func TestComputeOptimizerEnrollmentSurvivesARestartAndStartUpStoresNothing(t *testing.T) {
	h := newHarness(t, computeOptimizer)
	var rows int
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_co_enrollment)+(SELECT count(*) FROM aws_catalog_resources)").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("start-up stored %d rows: %v", rows, err)
	}
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 250e6, time.UTC)
	coRestart(t, h, coStandard())
	coOptIn(t, h, "us-east-1")
	before := h.co("GetEnrollmentStatus", nil).raw
	stored := coRows(t, h)
	h.now = h.now.Add(48 * time.Hour)
	// A restart without the file keeps the enrollment and serves no recommendation.
	coRestart(t, h, "")
	if got := h.co("GetEnrollmentStatus", nil).raw; got != before || coRows(t, h) != stored {
		t.Fatalf("after a restart: %s", got)
	}
	if empty := h.co("GetEC2InstanceRecommendations", nil); empty.raw != `{"errors":[],"instanceRecommendations":[]}` {
		t.Fatalf("without the file: %s", empty.raw)
	}
	coRestart(t, h, coStandard())
	if got := coARNs(t, h.co("GetEC2InstanceRecommendations", nil)); len(got) != 3 {
		t.Fatalf("with the file again: %v", got)
	}
	expect(t, h.coIn("ap-northeast-1", "GetEC2InstanceRecommendations", nil), 403, "OptInRequiredException")
}

func TestComputeOptimizerAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := coHarness(t)
	calls := map[string]map[string]any{
		"GetEnrollmentStatus":           nil,
		"UpdateEnrollmentStatus":        {"status": "Active"},
		"GetEC2InstanceRecommendations": nil,
	}
	// Allowed: exactly one check per operation, on the action of that name and resource *.
	for op, input := range calls {
		h.policy.calls = nil
		r := h.co(op, input)
		want := []string{"simulator-admin compute-optimizer:" + op + " *"}
		if !slices.Equal(h.policy.calls, want) || r.header.Get("X-Simulator-IAM-Decision") != "allowed" {
			t.Fatalf("%s checked %v (%s)", op, h.policy.calls, r.header.Get("X-Simulator-IAM-Decision"))
		}
	}
	expect(t, h.co("UpdateEnrollmentStatus", map[string]any{"status": "Inactive"}), 200, "")
	for _, state := range []string{"Inactive", "Active"} {
		before := coRows(t, h)
		for op, input := range calls {
			// Explicit deny of this action only.
			h.policy.deny["compute-optimizer:"+op+" *"] = true
			denied := h.co(op, input)
			delete(h.policy.deny, "compute-optimizer:"+op+" *")
			if denied.status != 403 || denied.code() != "AccessDeniedException" || denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Fatalf("%s explicit deny while %s: %d %s", op, state, denied.status, denied.raw)
			}
			// No allowing statement.
			allow := h.engine.cfg.Authorize
			h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
			implicit := h.co(op, input)
			h.engine.cfg.Authorize = allow
			if implicit.status != 403 || implicit.code() != "AccessDeniedException" || implicit.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
				t.Fatalf("%s implicit deny while %s: %d %s", op, state, implicit.status, implicit.raw)
			}
			// A denied caller learns neither the enrollment status nor any recommendation.
			for _, r := range []reply{denied, implicit} {
				for _, leak := range []string{"Active", "Inactive", "OptIn", "i-0123456789abcdef0"} {
					if strings.Contains(r.raw, leak) {
						t.Fatalf("%s while %s disclosed %q to a denied caller: %s", op, state, leak, r.raw)
					}
				}
			}
			if coRows(t, h) != before {
				t.Fatalf("a denied %s changed the enrollment", op)
			}
		}
		// A denial of one action does not deny the others.
		h.policy.deny["compute-optimizer:GetEnrollmentStatus *"] = true
		expect(t, h.co("UpdateEnrollmentStatus", map[string]any{"status": "Active"}), 200, "")
		delete(h.policy.deny, "compute-optimizer:GetEnrollmentStatus *")
	}
	// An authorizer failure is an internal error, not an allow.
	h.policy.err = errors.New("policy store unavailable")
	expect(t, h.co("GetEC2InstanceRecommendations", nil), 500, "InternalServerException")
	h.policy.err = nil
}

func TestComputeOptimizerUnboundOperationsAnswer501(t *testing.T) {
	h := coHarness(t)
	coOptIn(t, h, "us-east-1")
	b := h.binding(coModel)
	bound := map[string]bool{}
	for _, op := range computeOptimizer.Ops {
		if _, official := b.model.Operations[op.Name]; !official || op.Handle == nil {
			t.Errorf("%s is not an official bound operation", op.Name)
		}
		bound[op.Name] = true
	}
	if len(b.model.Routes) != 28 || len(bound) != 3 {
		t.Fatalf("operations: model %d, bound %d", len(b.model.Operations), len(bound))
	}
	before := coRows(t, h)
	for name := range b.model.Routes {
		if bound[name] {
			continue
		}
		r := h.co(name, map[string]any{})
		if r.status != 501 || r.code() != "UnknownOperationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	// A name the official model does not have is not an unimplemented operation.
	expect(t, h.co("PutUtilizationSamples", nil), 400, "UnknownOperationException")
	if coRows(t, h) != before {
		t.Fatal("a refused operation changed the enrollment")
	}
}

func TestComputeOptimizerConcurrentUpdatesNeverFailWithServerErrors(t *testing.T) {
	h := coHarness(t)
	var wg sync.WaitGroup
	replies := make(chan reply, 120)
	for i := 0; i < 30; i++ {
		wg.Add(4)
		status := []string{"Active", "Inactive"}[i%2]
		go func() {
			defer wg.Done()
			replies <- h.co("UpdateEnrollmentStatus", map[string]any{"status": status})
		}()
		go func() {
			defer wg.Done()
			replies <- h.coIn("ap-northeast-1", "UpdateEnrollmentStatus", map[string]any{"status": "Active"})
		}()
		go func() { defer wg.Done(); replies <- h.co("GetEnrollmentStatus", nil) }()
		go func() { defer wg.Done(); replies <- h.co("GetEC2InstanceRecommendations", nil) }()
	}
	wg.Wait()
	close(replies)
	for r := range replies {
		if r.status != 200 && r.code() != "OptInRequiredException" {
			t.Fatalf("concurrent request failed: %d %s", r.status, r.raw)
		}
	}
	// Thirty identical opt-ins of Tokyo stored one row with one timestamp.
	if rows := coRows(t, h); strings.Count(rows, "ap-northeast-1 Active 1793966400250") != 1 || strings.Count(rows, ";") > 1 {
		t.Fatalf("stored rows: %s", rows)
	}
	expect(t, h.co("UpdateEnrollmentStatus", map[string]any{"status": "Active"}), 200, "")
	if got := h.co("GetEnrollmentStatus", nil).body["status"]; got != "Active" {
		t.Fatalf("final status %v", got)
	}
}

func TestComputeOptimizerStorageFailuresAreReportedAndChangeNothing(t *testing.T) {
	h := coHarness(t)
	coOptIn(t, h, "us-east-1")
	before := coRows(t, h)
	inject(t, h.db,
		"CREATE TRIGGER co_no_insert BEFORE INSERT ON aws_co_enrollment BEGIN SELECT RAISE(ABORT, 'injected'); END",
		"CREATE TRIGGER co_no_update BEFORE UPDATE ON aws_co_enrollment BEGIN SELECT RAISE(ABORT, 'injected'); END")
	expect(t, h.co("UpdateEnrollmentStatus", map[string]any{"status": "Inactive"}), 500, "InternalServerException")
	expect(t, h.coIn("ap-northeast-1", "UpdateEnrollmentStatus", map[string]any{"status": "Active"}), 500, "InternalServerException")
	if coRows(t, h) != before {
		t.Fatalf("a failed update changed the enrollment: %s", coRows(t, h))
	}
	if got := coARNs(t, h.co("GetEC2InstanceRecommendations", nil)); len(got) != 3 {
		t.Fatalf("after failed updates: %v", got)
	}
	inject(t, h.db, "DROP TRIGGER co_no_insert", "DROP TRIGGER co_no_update")

	// A fault at any storage step of an update leaves every table as it was.
	failed := sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
		s := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: h.now}
		engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: s.policy.authorize, Now: func() time.Time { return s.now }}, []*Service{computeOptimizer})
		if err != nil {
			t.Fatal(err)
		}
		s.engine = engine
		return func(context.Context) error {
			if r := s.co("UpdateEnrollmentStatus", map[string]any{"status": "Active"}); r.status != 200 {
				return errors.New(r.raw)
			}
			return nil
		}
	})
	if failed == 0 {
		t.Fatal("no storage fault reached the update")
	}
}

func TestComputeOptimizerDamagedRowsAreReportedNotRepaired(t *testing.T) {
	h := coHarness(t)
	coOptIn(t, h, "us-east-1")
	inject(t, h.db, "UPDATE aws_co_enrollment SET status='Pending'")
	before := coRows(t, h)
	for op, input := range map[string]map[string]any{
		"GetEnrollmentStatus": nil, "GetEC2InstanceRecommendations": nil,
		"UpdateEnrollmentStatus": {"status": "Active"},
	} {
		expect(t, h.co(op, input), 500, "InternalServerException")
	}
	if coRows(t, h) != before {
		t.Fatalf("a damaged row was rewritten: %s", coRows(t, h))
	}
	// The other Region is unaffected, and start-up never reads a row.
	expect(t, h.coIn("ap-northeast-1", "GetEnrollmentStatus", nil), 200, "")
	coRestart(t, h, coStandard())
	if coRows(t, h) != before {
		t.Fatal("a restart rewrote a damaged row")
	}
}

func TestComputeOptimizerCancelledUpdateChangesNothing(t *testing.T) {
	h := coHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := h.coRequest(ctx, "us-east-1", "UpdateEnrollmentStatus", map[string]any{"status": "Active"})
	if r.status == 200 || coRows(t, h) != "" {
		t.Fatalf("a cancelled update answered %d and stored %q", r.status, coRows(t, h))
	}
	if got := h.co("GetEnrollmentStatus", nil).body["status"]; got != "Inactive" {
		t.Fatalf("status after a cancelled update: %v", got)
	}
}

func TestComputeOptimizerServedReferenceStatesTheOptInStatus(t *testing.T) {
	h := coHarness(t)
	document := h.binding(coModel).openAPI()
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"403":{"description":"AccessDeniedException from local identity policy evaluation, or OptInRequiredException when the Region is not opted in."}`) {
		t.Fatalf("the served reference does not state HTTP 403 for OptInRequiredException")
	}
	if r := h.co("GetEC2InstanceRecommendations", nil); r.status != http.StatusForbidden {
		t.Fatalf("the wire answers %d", r.status)
	}
}
