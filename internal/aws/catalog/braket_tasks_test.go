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

// braketS3 stands in for the local S3 store behind the result hook.
type braketS3 struct {
	mu      sync.Mutex
	objects map[string][]byte
	buckets map[string]string // bucket -> Region
	fail    error
}

func (f *braketS3) hook(_ context.Context, tx *sql.Tx, r BraketResultRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	if r.Bucket == "probe-results" {
		// A write through the request's transaction followed by a refusal.
		if _, err := tx.Exec("INSERT INTO braket_probe(key) VALUES(?)", r.Key); err != nil {
			return err
		}
		return &BraketResultError{"probe refusal"}
	}
	if f.buckets[r.Bucket] != r.Region {
		return &BraketResultError{"Bucket " + r.Bucket + " does not exist in " + r.Region + "."}
	}
	f.objects[r.Bucket+"/"+r.Key] = append([]byte(nil), r.Data...)
	return nil
}

func (f *braketS3) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.objects)
}

type braketHarness struct {
	*harness
	s3 *braketS3
}

func newBraketHarness(t *testing.T) *braketHarness {
	t.Helper()
	store, err := core.New(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	b := &braketHarness{s3: &braketS3{objects: map[string][]byte{}, buckets: map[string]string{"amazon-braket-results": "us-east-1", "west-results": "us-west-2"}}}
	b.harness = &harness{t: t, db: store.Database(), policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
	b.open()
	return b
}

func (b *braketHarness) open() {
	b.t.Helper()
	engine, err := New(b.db, Config{Regions: []string{"us-east-1", "us-west-2", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: b.policy.authorize, Now: func() time.Time { return b.now }, BraketResult: b.s3.hook}, []*Service{braket})
	if err != nil {
		b.t.Fatal(err)
	}
	b.engine = engine
}

func (b *braketHarness) in(region, method, path string, input any) reply {
	b.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "braket", region)
	return b.do(req)
}

const braketBell = "OPENQASM 3;\nqubit[2] q;\nbit[2] b;\nh q[0];\ncnot q[0], q[1];\nb = measure q;\n"

func braketProgram(source string) string {
	data, _ := json.Marshal(map[string]any{"braketSchemaHeader": map[string]any{"name": "braket.ir.openqasm.program", "version": "1"}, "source": source})
	return string(data)
}

func braketTaskInput(extra map[string]any) map[string]any {
	input := map[string]any{"clientToken": fmt.Sprintf("t-%d", time.Now().UnixNano()), "deviceArn": braketSV1, "shots": 100,
		"outputS3Bucket": "amazon-braket-results", "outputS3KeyPrefix": "tasks", "action": braketProgram(braketBell),
		"deviceParameters": `{"braketSchemaHeader":{"name":"braket.device_schema.simulators.gate_model_simulator_device_parameters","version":"1"},"paradigmParameters":{"braketSchemaHeader":{"name":"braket.device_schema.gate_model_parameters","version":"1"},"qubitCount":2}}`}
	for k, v := range extra {
		if v == nil {
			delete(input, k)
		} else {
			input[k] = v
		}
	}
	return input
}

func (b *braketHarness) create(extra map[string]any) string {
	b.t.Helper()
	r := b.rest("braket", "POST", "/quantum-task", braketTaskInput(extra))
	expect(b.t, r, 201, "")
	return str(r.body["quantumTaskArn"])
}

func (b *braketHarness) tasks() int {
	b.t.Helper()
	var n int
	if err := b.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='braket' AND kind='quantumTask'").Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return n
}

func TestBraketDeviceCatalogServesTheLocalSV1(t *testing.T) {
	b := newBraketHarness(t)
	got := b.rest("braket", "GET", "/device/"+escape(braketSV1), nil)
	expect(t, got, 200, "")
	if got.body["deviceName"] != "SV1" || got.body["deviceType"] != "SIMULATOR" || got.body["deviceStatus"] != "ONLINE" || got.body["providerName"] != "Amazon Braket" {
		t.Fatalf("device %v", got.body)
	}
	var capabilities map[string]any
	if err := json.Unmarshal([]byte(str(got.body["deviceCapabilities"])), &capabilities); err != nil {
		t.Fatal(err)
	}
	if capabilities["paradigm"].(map[string]any)["qubitCount"] != float64(braketMaxQubits) ||
		len(capabilities["action"].(map[string]any)["braket.ir.openqasm.program"].(map[string]any)["supportedOperations"].([]any)) != len(braketGateArity) {
		t.Fatalf("capabilities %v", capabilities)
	}
	if shots := capabilities["service"].(map[string]any)["shotsRange"].([]any); shots[0] != float64(1) || shots[1] != float64(50000) {
		t.Fatalf("shots %v", shots)
	}
	for _, arn := range []string{"arn:aws:braket:::device/quantum-simulator/amazon/dm1", "arn:aws:braket:us-east-1::device/qpu/ionq/Forte-1"} {
		expect(t, b.rest("braket", "GET", "/device/"+escape(arn), nil), 404, "ResourceNotFoundException")
	}
	expect(t, b.in("ap-northeast-1", "GET", "/device/"+escape(braketSV1), nil), 404, "ResourceNotFoundException")
	search := func(region string, input map[string]any) []any {
		r := b.in(region, "POST", "/devices", input)
		expect(t, r, 200, "")
		return r.body["devices"].([]any)
	}
	if d := search("us-west-2", map[string]any{"filters": []any{}}); len(d) != 1 || d[0].(map[string]any)["deviceArn"] != braketSV1 {
		t.Fatalf("devices %v", d)
	}
	if d := search("us-east-1", map[string]any{"filters": []any{map[string]any{"name": "deviceArn", "values": []any{braketSV1}}}}); len(d) != 1 {
		t.Fatalf("filtered %v", d)
	}
	if d := search("us-east-1", map[string]any{"filters": []any{map[string]any{"name": "deviceArn", "values": []any{"arn:aws:braket:::device/quantum-simulator/amazon/dm1"}}}}); len(d) != 0 {
		t.Fatalf("other device %v", d)
	}
	if d := search("ap-northeast-1", map[string]any{"filters": []any{}}); len(d) != 0 {
		t.Fatalf("other Region %v", d)
	}
	expect(t, b.rest("braket", "POST", "/devices", map[string]any{"filters": []any{map[string]any{"name": "deviceType", "values": []any{"SIMULATOR"}}}}), 400, "ValidationException")
	expect(t, b.rest("braket", "POST", "/devices", map[string]any{"filters": []any{}, "nextToken": "x"}), 400, "ValidationException")
}

func TestBraketQuantumTaskRunsAndWritesTheResultFile(t *testing.T) {
	b := newBraketHarness(t)
	arn := b.create(map[string]any{"tags": map[string]any{"team": "a"}, "outputS3KeyPrefix": "runs/"})
	if !strings.HasPrefix(arn, "arn:aws:braket:us-east-1:000000000000:quantum-task/") {
		t.Fatalf("arn %s", arn)
	}
	id := strings.TrimPrefix(arn, "arn:aws:braket:us-east-1:000000000000:quantum-task/")
	got := b.rest("braket", "GET", "/quantum-task/"+escape(arn), nil)
	expect(t, got, 200, "")
	if got.body["status"] != "COMPLETED" || got.body["shots"] != json.Number("100") || got.body["numSuccessfulShots"] != json.Number("100") ||
		got.body["outputS3Directory"] != "runs/"+id || got.body["outputS3Bucket"] != "amazon-braket-results" || got.body["deviceArn"] != braketSV1 ||
		got.body["tags"].(map[string]any)["team"] != "a" || !strings.Contains(str(got.body["deviceParameters"]), "qubitCount") {
		t.Fatalf("task %v", got.body)
	}
	for _, member := range []string{"createdAt", "endedAt"} {
		if got.body[member] != "2026-11-06T12:00:00.123Z" {
			t.Fatalf("%s %#v", member, got.body[member])
		}
	}
	data, ok := b.s3.objects["amazon-braket-results/runs/"+id+"/results.json"]
	if !ok {
		t.Fatalf("objects %v", b.s3.objects)
	}
	var result struct {
		Header       map[string]any `json:"braketSchemaHeader"`
		Measurements [][]int        `json:"measurements"`
		Measured     []int          `json:"measuredQubits"`
		Metadata     map[string]any `json:"taskMetadata"`
		Additional   map[string]any `json:"additionalMetadata"`
		Extra        map[string]any `json:"-"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	if result.Header["name"] != "braket.task_result.gate_model_task_result" || len(result.Measurements) != 100 || fmt.Sprint(result.Measured) != "[0 1]" ||
		result.Metadata["id"] != arn || result.Metadata["shots"] != float64(100) || result.Metadata["deviceId"] != braketSV1 ||
		result.Additional["action"].(map[string]any)["source"] != braketBell {
		t.Fatalf("result %s", data)
	}
	zeros := 0
	for _, shot := range result.Measurements {
		if shot[0] != shot[1] {
			t.Fatalf("a Bell pair measured %v", shot)
		}
		zeros += 1 - shot[0]
	}
	if zeros == 0 || zeros == 100 {
		t.Fatalf("all shots measured the same value: %d zeros", zeros)
	}
	// The same task replayed by token returns the same ARN and writes nothing new.
	input := braketTaskInput(map[string]any{"clientToken": "fixed"})
	first := b.rest("braket", "POST", "/quantum-task", input)
	second := b.rest("braket", "POST", "/quantum-task", input)
	if first.body["quantumTaskArn"] != second.body["quantumTaskArn"] || b.s3.count() != 2 || b.tasks() != 2 {
		t.Fatalf("replay %v %v objects %d", first.body, second.body, b.s3.count())
	}
	expect(t, b.rest("braket", "POST", "/quantum-task", braketTaskInput(map[string]any{"clientToken": "fixed", "shots": 7})), 400, "ValidationException")
	b.now = b.now.Add(25 * time.Hour)
	expect(t, b.rest("braket", "POST", "/quantum-task", input), 201, "")
	if b.tasks() != 3 {
		t.Fatal("a token older than a day replayed")
	}
	// A program without measure statements measures every qubit; deviceParameters default to {}.
	plain := b.create(map[string]any{"action": braketProgram("OPENQASM 3; qubit[3] q; x q[2];"), "deviceParameters": nil, "shots": 5})
	plainID := plain[strings.LastIndex(plain, "/")+1:]
	if err := json.Unmarshal(b.s3.objects["amazon-braket-results/tasks/"+plainID+"/results.json"], &result); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(result.Measured) != "[0 1 2]" || fmt.Sprint(result.Measurements[0]) != "[0 0 1]" {
		t.Fatalf("plain %v %v", result.Measured, result.Measurements)
	}
	if got := b.rest("braket", "GET", "/quantum-task/"+escape(plain), nil); got.body["deviceParameters"] != "{}" {
		t.Fatalf("default parameters %v", got.body["deviceParameters"])
	}
}

func TestBraketCreateRefusesBeforeStoringAnything(t *testing.T) {
	b := newBraketHarness(t)
	bad := map[string]map[string]any{
		"other device":      {"deviceArn": "arn:aws:braket:::device/quantum-simulator/amazon/dm1"},
		"zero shots":        {"shots": 0},
		"too many shots":    {"shots": 50001},
		"jaqcd":             {"action": `{"braketSchemaHeader":{"name":"braket.ir.jaqcd.program","version":"1"},"instructions":[]}`},
		"version":           {"action": `{"braketSchemaHeader":{"name":"braket.ir.openqasm.program","version":"2"},"source":"OPENQASM 3; qubit q;"}`},
		"no source":         {"action": `{"braketSchemaHeader":{"name":"braket.ir.openqasm.program","version":"1"}}`},
		"inputs":            {"action": `{"braketSchemaHeader":{"name":"braket.ir.openqasm.program","version":"1"},"source":"OPENQASM 3; qubit q;","inputs":{"t":1}}`},
		"trailing json":     {"action": braketProgram(braketBell) + "]"},
		"not json":          {"action": "OPENQASM 3;"},
		"bad program":       {"action": braketProgram("OPENQASM 3; qubit[2] q; iswap q[0], q[1];")},
		"big program":       {"action": braketProgram("OPENQASM 3; qubit[2] q;" + strings.Repeat(" ", 5*1000*1000))},
		"parameters":        {"deviceParameters": "[1]"},
		"parameters schema": {"deviceParameters": `{"braketSchemaHeader":{"name":"braket.device_schema.ionq.ionq_device_parameters","version":"1"}}`},
		"parameters tail":   {"deviceParameters": `{} {}`},
		"bucket name":       {"outputS3Bucket": "Bad_Bucket"},
		"missing bucket":    {"outputS3Bucket": "no-such-bucket"},
		"bucket elsewhere":  {"outputS3Bucket": "west-results"},
		"dot dot prefix":    {"outputS3KeyPrefix": "a/../b"},
		"dot prefix":        {"outputS3KeyPrefix": "a/./b"},
		"brace prefix":      {"outputS3KeyPrefix": "a{b"},
		"hash prefix":       {"outputS3KeyPrefix": "a#b"},
		"quote prefix":      {"outputS3KeyPrefix": `a"b`},
		"control prefix":    {"outputS3KeyPrefix": "a\x01b"},
		"long prefix":       {"outputS3KeyPrefix": strings.Repeat("p", 1000)},
		"job token":         {"jobToken": "job"},
		"associations":      {"associations": []any{map[string]any{"arn": "arn:aws:braket:us-east-1:000000000000:reservation/x", "type": "RESERVATION_TIME_WINDOW_ARN"}}},
		"experimental":      {"experimentalCapabilities": map[string]any{"enabled": "ALL"}},
		"tag control":       {"tags": map[string]any{"k\x00": "v"}},
	}
	tags := map[string]any{}
	for i := 0; i < 51; i++ {
		tags[fmt.Sprintf("k%d", i)] = "v"
	}
	bad["too many tags"] = map[string]any{"tags": tags}
	for name, extra := range bad {
		r := b.rest("braket", "POST", "/quantum-task", braketTaskInput(extra))
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, b.in("ap-northeast-1", "POST", "/quantum-task", braketTaskInput(nil)), 400, "ValidationException")
	if b.tasks() != 0 || b.s3.count() != 0 {
		t.Fatalf("a refused create stored %d tasks and %d objects", b.tasks(), b.s3.count())
	}
	// experimentalCapabilities NONE is accepted.
	b.create(map[string]any{"experimentalCapabilities": map[string]any{"enabled": "NONE"}})
	// Without a bound S3 store nothing runs.
	b.engine.cfg.BraketResult = nil
	expect(t, b.rest("braket", "POST", "/quantum-task", braketTaskInput(nil)), 400, "ValidationException")
}

func TestBraketAuthorizesDeviceTaskAndTagsBeforeAnything(t *testing.T) {
	b := newBraketHarness(t)
	tagged := braketTaskInput(map[string]any{"tags": map[string]any{"team": "a"}})
	for _, denied := range []string{"braket:CreateQuantumTask " + braketSV1, "braket:CreateQuantumTask", "braket:TagResource"} {
		b.policy.deny = map[string]bool{denied: true}
		expect(t, b.rest("braket", "POST", "/quantum-task", tagged), 403, "AccessDeniedException")
	}
	if b.tasks() != 0 || b.s3.count() != 0 {
		t.Fatal("a denied create stored something")
	}
	b.policy.deny = map[string]bool{}
	b.policy.calls = nil
	arn := b.create(nil)
	if len(b.policy.calls) != 2 || b.policy.calls[0] != "simulator-admin braket:CreateQuantumTask "+braketSV1 || b.policy.calls[1] != "simulator-admin braket:CreateQuantumTask "+arn {
		t.Fatalf("calls %v", b.policy.calls)
	}
	// A denied read gets the same answer whether or not the task exists.
	missing := "arn:aws:braket:us-east-1:000000000000:quantum-task/00000000-0000-4000-8000-000000000000"
	for _, target := range []string{arn, missing} {
		b.policy.deny = map[string]bool{"braket:GetQuantumTask " + target: true, "braket:CancelQuantumTask " + target: true}
		expect(t, b.rest("braket", "GET", "/quantum-task/"+escape(target), nil), 403, "AccessDeniedException")
		expect(t, b.rest("braket", "PUT", "/quantum-task/"+escape(target)+"/cancel", map[string]any{"clientToken": "c"}), 403, "AccessDeniedException")
	}
	b.policy.deny = map[string]bool{"braket:GetDevice " + braketSV1: true, "braket:SearchDevices *": true, "braket:SearchQuantumTasks *": true}
	expect(t, b.rest("braket", "GET", "/device/"+escape(braketSV1), nil), 403, "AccessDeniedException")
	expect(t, b.rest("braket", "POST", "/devices", map[string]any{"filters": []any{}}), 403, "AccessDeniedException")
	expect(t, b.rest("braket", "POST", "/quantum-tasks", map[string]any{"filters": []any{}}), 403, "AccessDeniedException")
	// Real policy text: an implicit deny and an explicit deny of the task ARN.
	use := func(document string) {
		parsed, err := core.ParsePolicy([]byte(document))
		if err != nil {
			t.Fatal(err)
		}
		b.engine.cfg.Authorize = func(_ context.Context, _ string, action, resource string) (string, error) {
			return core.Evaluate(parsed, action, resource), nil
		}
	}
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"braket:CreateQuantumTask","Resource":"` + braketSV1 + `"}]}`)
	expect(t, b.rest("braket", "POST", "/quantum-task", braketTaskInput(nil)), 403, "AccessDeniedException")
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"braket:*","Resource":"*"},{"Effect":"Deny","Action":"braket:CreateQuantumTask","Resource":"arn:aws:braket:*:*:quantum-task/*"}]}`)
	expect(t, b.rest("braket", "POST", "/quantum-task", braketTaskInput(nil)), 403, "AccessDeniedException")
	use(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"braket:*","Resource":"*"}]}`)
	b.create(nil)
	if b.tasks() != 2 {
		t.Fatalf("tasks %d", b.tasks())
	}
}

func TestBraketCancelGetAndRegionIsolation(t *testing.T) {
	b := newBraketHarness(t)
	arn := b.create(nil)
	expect(t, b.rest("braket", "PUT", "/quantum-task/"+escape(arn)+"/cancel", map[string]any{"clientToken": "c"}), 409, "ConflictException")
	missing := "arn:aws:braket:us-east-1:000000000000:quantum-task/00000000-0000-4000-8000-000000000000"
	expect(t, b.rest("braket", "GET", "/quantum-task/"+escape(missing), nil), 404, "ResourceNotFoundException")
	expect(t, b.rest("braket", "PUT", "/quantum-task/"+escape(missing)+"/cancel", map[string]any{"clientToken": "c"}), 404, "ResourceNotFoundException")
	queued := b.rest("braket", "GET", "/quantum-task/"+escape(arn)+"?additionalAttributeNames=QueueInfo", nil)
	expect(t, queued, 200, "")
	if info := queued.body["queueInfo"].(map[string]any); info["position"] != "None" || info["queuePriority"] != "Normal" || info["queue"] != "QUANTUM_TASKS_QUEUE" || !strings.Contains(str(info["message"]), "COMPLETED") {
		t.Fatalf("queue info %v", info)
	}
	if plain := b.rest("braket", "GET", "/quantum-task/"+escape(arn), nil); plain.body["queueInfo"] != nil {
		t.Fatalf("queue info without the attribute %v", plain.body)
	}
	// Another Region sees nothing of the task, also through the tag operations.
	expect(t, b.in("us-west-2", "GET", "/quantum-task/"+escape(arn), nil), 404, "ResourceNotFoundException")
	expect(t, b.in("us-west-2", "PUT", "/quantum-task/"+escape(arn)+"/cancel", map[string]any{"clientToken": "c"}), 404, "ResourceNotFoundException")
	expect(t, b.in("us-west-2", "POST", "/tags/"+escape(arn), map[string]any{"tags": map[string]any{"x": "y"}}), 404, "ResourceNotFoundException")
	if r := b.in("us-west-2", "POST", "/quantum-tasks", map[string]any{"filters": []any{}}); len(r.body["quantumTasks"].([]any)) != 0 {
		t.Fatalf("other Region listed %v", r.body)
	}
	west := b.in("us-west-2", "POST", "/quantum-task", braketTaskInput(map[string]any{"outputS3Bucket": "west-results"}))
	expect(t, west, 201, "")
	if !strings.HasPrefix(str(west.body["quantumTaskArn"]), "arn:aws:braket:us-west-2:") {
		t.Fatalf("west %v", west.body)
	}
	// Tags work on a task ARN.
	expect(t, b.rest("braket", "POST", "/tags/"+escape(arn), map[string]any{"tags": map[string]any{"x": "y"}}), 200, "")
	if tags := b.rest("braket", "GET", "/tags/"+escape(arn), nil).body["tags"].(map[string]any); tags["x"] != "y" {
		t.Fatalf("tags %v", tags)
	}
	// State survives a restart.
	b.open()
	if got := b.rest("braket", "GET", "/quantum-task/"+escape(arn), nil); got.status != 200 || got.body["status"] != "COMPLETED" || got.body["tags"].(map[string]any)["x"] != "y" {
		t.Fatalf("after restart %v", got.body)
	}
}

func TestBraketSearchQuantumTasksFiltersPagesAndExpires(t *testing.T) {
	b := newBraketHarness(t)
	var arns []string
	for i := 0; i < 3; i++ {
		b.now = b.now.Add(time.Minute)
		arns = append(arns, b.create(nil))
	}
	search := func(input map[string]any) reply {
		if _, ok := input["filters"]; !ok {
			input["filters"] = []any{}
		}
		return b.rest("braket", "POST", "/quantum-tasks", input)
	}
	arnsOf := func(r reply) []string {
		var out []string
		for _, item := range r.body["quantumTasks"].([]any) {
			out = append(out, str(item.(map[string]any)["quantumTaskArn"]))
		}
		return out
	}
	p1 := search(map[string]any{"maxResults": 1})
	p2 := search(map[string]any{"maxResults": 1, "nextToken": p1.body["nextToken"]})
	p3 := search(map[string]any{"maxResults": 1, "nextToken": p2.body["nextToken"]})
	if fmt.Sprint(arnsOf(p1), arnsOf(p2), arnsOf(p3)) != fmt.Sprint(arns[:1], arns[1:2], arns[2:]) || p3.body["nextToken"] != nil {
		t.Fatalf("pages %v %v %v", arnsOf(p1), arnsOf(p2), arnsOf(p3))
	}
	if item := p1.body["quantumTasks"].([]any)[0].(map[string]any); item["createdAt"] != "2026-11-06T12:01:00.123Z" || item["status"] != "COMPLETED" {
		t.Fatalf("summary %v", item)
	}
	filter := func(name, operator string, values ...any) map[string]any {
		return map[string]any{"filters": []any{map[string]any{"name": name, "operator": operator, "values": values}}}
	}
	expect(t, search(map[string]any{"maxResults": 1, "nextToken": p1.body["nextToken"], "filters": filter("status", "EQUAL", "COMPLETED")["filters"]}), 400, "ValidationException")
	second := "2026-11-06T12:02:00.123Z"
	for want, input := range map[string]map[string]any{
		fmt.Sprint(arns[1:2]): filter("quantumTaskArn", "EQUAL", arns[1]),
		fmt.Sprint(arns):      filter("deviceArn", "EQUAL", braketSV1),
		"[]":                  filter("jobArn", "EQUAL", "arn:aws:braket:us-east-1:000000000000:job/x"),
		fmt.Sprint(arns[:1]):  filter("createdAt", "LT", second),
		fmt.Sprint(arns[:2]):  filter("createdAt", "LTE", second),
		fmt.Sprint(arns[1:2]): filter("createdAt", "EQUAL", second),
		fmt.Sprint(arns[2:]):  filter("createdAt", "GT", second),
		fmt.Sprint(arns[1:]):  filter("createdAt", "GTE", second),
		fmt.Sprint(arns[:2]):  filter("createdAt", "BETWEEN", "2026-11-06T12:00:00Z", second),
		fmt.Sprint(arns[2:]):  {"filters": []any{filter("status", "EQUAL", "COMPLETED", "FAILED")["filters"].([]any)[0], filter("createdAt", "GT", second)["filters"].([]any)[0]}},
		"[] ":                 filter("status", "EQUAL", "FAILED"),
	} {
		r := search(input)
		expect(t, r, 200, "")
		if got := fmt.Sprint(arnsOf(r)); got != strings.TrimSpace(want) {
			t.Fatalf("%v: got %s want %s", input, got, want)
		}
	}
	for _, input := range []map[string]any{
		filter("status", "GT", "COMPLETED"),
		filter("shots", "EQUAL", "1"),
		filter("createdAt", "BETWEEN", second),
		filter("createdAt", "LT", second, second),
		filter("createdAt", "LT", "yesterday"),
		{"filters": []any{}, "nextToken": "garbage"},
	} {
		expect(t, search(input), 400, "ValidationException")
	}
	// Tasks expire 90 days after createdAt, at every later period too.
	b.now = b.now.Add(braketTaskKeep - 2*time.Minute)
	if n := len(arnsOf(search(map[string]any{}))); n != 3 {
		t.Fatalf("exactly 90 days old: %d tasks", n)
	}
	b.now = b.now.Add(time.Millisecond)
	if n := len(arnsOf(search(map[string]any{}))); n != 2 {
		t.Fatalf("after 90 days %d tasks", n)
	}
	expect(t, b.rest("braket", "GET", "/quantum-task/"+escape(arns[0]), nil), 404, "ResourceNotFoundException")
	if b.tasks() != 3 {
		t.Fatal("a read purged a task")
	}
	b.create(nil)
	if b.tasks() != 3 {
		t.Fatalf("the next create did not purge the expired task: %d", b.tasks())
	}
	b.now = b.now.Add(2 * braketTaskKeep)
	if n := len(arnsOf(search(map[string]any{}))); n != 0 {
		t.Fatalf("after two periods %d tasks", n)
	}
}

func TestBraketTaskCapAndFailedWritesStoreNothing(t *testing.T) {
	b := newBraketHarness(t)
	created := b.now.Format(time.RFC3339Nano)
	for i := 0; i < braketTaskCap; i++ {
		inject(t, b.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('braket','us-east-1','quantumTask','','x%d','x%d','arn:aws:braket:us-east-1:000000000000:quantum-task/x%d','{"createdAt":"%s"}','{}',%d,1)`, i, i, i, created, 9000+i))
	}
	expect(t, b.rest("braket", "POST", "/quantum-task", braketTaskInput(nil)), 402, "ServiceQuotaExceededException")
	if b.s3.count() != 0 {
		t.Fatal("a refused task wrote a result")
	}
	b.in("us-west-2", "POST", "/quantum-task", braketTaskInput(map[string]any{"outputS3Bucket": "west-results"}))
	if _, err := b.db.Exec("DELETE FROM aws_catalog_resources WHERE service='braket'"); err != nil {
		t.Fatal(err)
	}
	// A result refusal after a write through the transaction leaves nothing.
	if _, err := b.db.Exec("CREATE TABLE braket_probe(key TEXT)"); err != nil {
		t.Fatal(err)
	}
	expect(t, b.rest("braket", "POST", "/quantum-task", braketTaskInput(map[string]any{"outputS3Bucket": "probe-results"})), 400, "ValidationException")
	var probes int
	if err := b.db.QueryRow("SELECT count(*) FROM braket_probe").Scan(&probes); err != nil || probes != 0 || b.tasks() != 0 {
		t.Fatalf("probe rows %d tasks %d %v", probes, b.tasks(), err)
	}
	// An internal storage failure is HTTP 500 and stores nothing.
	b.s3.fail = errors.New("disk failure")
	expect(t, b.rest("braket", "POST", "/quantum-task", braketTaskInput(nil)), 500, "")
	if b.tasks() != 0 {
		t.Fatal("a failed write stored a task")
	}
}

func TestBraketSpendingLimitRowsOfThePreviousReleaseStillLoad(t *testing.T) {
	b := newBraketHarness(t)
	limit := "arn:aws:braket:us-east-1:000000000000:spending-limit/11111111-1111-4111-8111-111111111111"
	inject(t, b.db, `INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('braket','us-east-1','spendingLimit','','11111111-1111-4111-8111-111111111111','11111111-1111-4111-8111-111111111111','`+limit+`','{"spendingLimitArn":"`+limit+`","deviceArn":"arn:aws:braket:us-east-1::device/qpu/ionq/Forte-1","spendingLimit":"10","queuedSpend":"0","totalSpend":"0","createdAt":"2026-11-01T00:00:00Z","updatedAt":"2026-11-01T00:00:00Z"}','{"team":"a"}',5,1)`)
	b.open()
	limits := b.rest("braket", "POST", "/spending-limits", map[string]any{}).body["spendingLimits"].([]any)
	if len(limits) != 1 || limits[0].(map[string]any)["spendingLimit"] != "10" {
		t.Fatalf("limits %v", limits)
	}
	if r := b.rest("braket", "POST", "/quantum-tasks", map[string]any{"filters": []any{}}); len(r.body["quantumTasks"].([]any)) != 0 {
		t.Fatalf("a spending limit was listed as a task: %v", r.body)
	}
	expect(t, b.rest("braket", "DELETE", "/spending-limit/"+escape(limit)+"/delete", nil), 200, "")
	expect(t, b.rest("braket", "POST", "/jobs", map[string]any{"filters": []any{}}), 501, "UnknownOperationException")
	expect(t, b.rest("braket", "GET", "/job/"+escape("arn:aws:braket:us-east-1:000000000000:job/x"), nil), 501, "UnknownOperationException")
}

func TestBraketConcurrentCreatesNeverAnswer500(t *testing.T) {
	b := newBraketHarness(t)
	var wg sync.WaitGroup
	statuses := make([]int, 20)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			token := fmt.Sprintf("c-%d", i%4)
			statuses[i] = b.rest("braket", "POST", "/quantum-task", braketTaskInput(map[string]any{"clientToken": token})).status
		}(i)
	}
	wg.Wait()
	for i, status := range statuses {
		if status != 201 {
			t.Fatalf("request %d answered %d", i, status)
		}
	}
	if b.tasks() != 4 {
		t.Fatalf("four client tokens created %d tasks", b.tasks())
	}
}

func TestBraketTaskCreationIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		s3 := &braketS3{objects: map[string][]byte{}, buckets: map[string]string{"amazon-braket-results": "us-east-1"}}
		now := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return now }, BraketResult: s3.hook}, []*Service{braket})
		if err != nil {
			t.Fatal(err)
		}
		call := func(method, path string, input any) (int, string) {
			data, _ := json.Marshal(input)
			req := httptest.NewRequest(method, path, bytes.NewReader(data))
			sign(req, "braket", "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			return recorder.Code, recorder.Body.String()
		}
		// An expired task makes the counted create purge it.
		if status, body := call("POST", "/quantum-task", braketTaskInput(map[string]any{"clientToken": "old"})); status != 201 {
			t.Fatal(body)
		}
		now = now.Add(100 * 24 * time.Hour)
		return func(context.Context) error {
			if status, body := call("POST", "/quantum-task", braketTaskInput(map[string]any{"clientToken": "new", "tags": map[string]any{"k": "v"}})); status != 201 {
				return fmt.Errorf("%d %s", status, body)
			}
			return nil
		}
	}
	t.Run("create leaves nothing partial", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("create recovers", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}
