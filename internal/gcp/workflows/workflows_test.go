package workflows

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/test/storagefault"
)

const (
	base   = Prefix + "projects/demo/locations/us-central1/"
	runs   = ExecutionsPrefix + "projects/demo/locations/us-central1/workflows/"
	answer = `[{"r": {"return": "${sys.get_env(\"COLOR\")}"}}]`
)

type fixture struct {
	*testing.T
	db      *storagefault.DB
	working bool // the engine writes in the background
	subject string
	*Engine
}

func newFixture(t *testing.T) *fixture {
	db := storagefault.Open(t)
	f := &fixture{T: t, db: db, subject: "owner"}
	f.restart()
	return f
}

// restart makes the engine of a new process with the same state.
func (f *fixture) restart() {
	f.Helper()
	var err error
	f.Engine, err = New(f.db.DB, Config{Number: "42", Project: "demo", Owner: "owner", Locations: []string{"us-central1", "us-east1"},
		Subject: func(context.Context) (string, bool) { return f.subject, true }})
	if err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) call(code int, method, path string, body any) map[string]any {
	f.Helper()
	text := ""
	if body != nil {
		text = toJSON(body)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(text))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	if h := f.Handler(path); f.working {
		h.ServeHTTP(w, r)
	} else {
		f.db.Serve(h, w, r)
	}
	var reply map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != code {
		f.Fatalf("%s %s: %d %s, want %d", method, path, w.Code, w.Body, code)
	}
	return reply
}

type dict = map[string]any

func (f *fixture) create(id, source string) {
	f.Helper()
	body := dict{"sourceContents": source, "labels": dict{"team": "a"}}
	if strings.Contains(source, "COLOR") { // Most workflows have no variables of their own.
		body["userEnvVars"] = dict{"COLOR": "blue"}
	}
	reply := f.call(200, "POST", base+"workflows?workflowId="+id, body)
	if reply["done"] != true || reply["response"].(dict)["state"] != "ACTIVE" {
		f.Fatal(reply)
	}
}

// start begins an execution and returns its path.
func (f *fixture) start(id string, body dict) string {
	f.Helper()
	name := f.call(200, "POST", runs+id+"/executions", body)["name"].(string)
	return ExecutionsPrefix + name
}

func (f *fixture) until(path, state string) dict {
	f.Helper()
	for range 400 {
		if x := f.call(200, "GET", path, nil); x["state"] == state {
			return x
		} else if x["endTime"] != nil {
			f.Fatalf("%s: %v, want %s", path, x, state)
		}
		time.Sleep(25 * time.Millisecond)
	}
	f.Fatalf("%s did not become %s", path, state)
	return nil
}

// work runs the engine until the returned function stops it, as a stop of the
// process does.
func (f *fixture) work() (stop func()) {
	ctx, cancel := context.WithCancel(f.Context())
	done, e := make(chan struct{}), f.Engine
	f.working = true
	go func() { defer close(done); e.Run(ctx) }()
	return func() { cancel(); <-done; f.working = false }
}

// A stop in a wait changes nothing: the next process repeats what the last one
// did, without a second effect, and goes on.
func TestAnExecutionGoesOnAfterARestart(t *testing.T) {
	f := newFixture(t)
	f.create("sleeper", `
main:
  params: [args]
  steps:
    - first:
        assign:
          - id: ${uuid.generate()}
          - began: ${sys.now()}
    - short:
        call: sys.sleep
        args: {seconds: 0.2}
    - two:
        parallel:
          branches:
            - long: {call: sys.sleep, args: {seconds: 1.5}}
            - quick: {assign: [{x: 1}]}
    - r:
        return: {id: "${id}", waited: "${sys.now() - began >= 1.7}", name: "${args.name}"}
`)
	stop := f.work()
	path := f.start("sleeper", dict{"argument": `{"name":"a<b"}`})
	for saved := 0; saved < 2; time.Sleep(10 * time.Millisecond) { // The second wait began.
		if err := f.db.QueryRow("SELECT saved FROM gcp_workflows_executions").Scan(&saved); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	before := f.call(200, "GET", path+"/stepEntries", nil)["stepEntries"].([]any)
	if x := f.call(200, "GET", path, nil); x["state"] != "ACTIVE" || len(before) != 7 {
		t.Fatal(x, before)
	}
	f.restart()
	defer f.work()()
	x := f.until(path, "SUCCEEDED")
	var got struct {
		ID     string
		Waited bool
		Name   string
	}
	if err := json.Unmarshal([]byte(x["result"].(string)), &got); err != nil || !executionID.MatchString(got.ID) || !got.Waited || got.Name != "a<b" {
		t.Fatal(x["result"], err)
	}
	if x["workflowRevisionId"] == nil || x["duration"] == nil || fmt.Sprint(x["labels"]) != "map[team:a]" || fmt.Sprint(x["status"]) != "map[currentSteps:[map[routine:main step:r]]]" {
		t.Fatal(x)
	}
	reply := f.call(200, "GET", path+"/stepEntries", nil)
	after := reply["stepEntries"].([]any)
	if len(after) != 8 || reply["totalSize"] != 8.0 {
		t.Fatal(after)
	}
	for i, s := range before {
		if a, b := s.(dict), after[i].(dict); a["step"] != b["step"] || a["createTime"] != b["createTime"] {
			t.Errorf("the restart changed the history: %v, %v", a, b)
		}
	}
	if two := after[2].(dict); two["stepType"] != "STEP_PARALLEL_BRANCH" || fmt.Sprint(two["navigationInfo"]) != "map[children:[4 6] next:4 previous:2]" {
		t.Error(two)
	}
	f.call(200, "GET", path+"/stepEntries/1", nil)
	f.call(404, "GET", path+"/stepEntries/77", nil)
	f.call(200, "POST", path+":deleteExecutionHistory", dict{})
	if left := f.call(200, "GET", path+"/stepEntries", nil); len(left) != 0 {
		t.Error(left)
	}
}

func TestCancelQueueAndDelete(t *testing.T) {
	f := newFixture(t)
	f.create("sleeper", `[{"s": {"call": "sys.sleep", "args": {"seconds": 1000}}}]`)
	f.create("quick", answer)
	defer f.work()()
	active := []string{}
	for range maxActive {
		active = append(active, f.start("sleeper", nil))
	}
	waiting := f.start("quick", nil)
	time.Sleep(200 * time.Millisecond) // Run has seen it.
	if x := f.call(200, "GET", waiting, nil); x["state"] != "QUEUED" || x["startTime"] != nil {
		t.Fatal(x)
	}
	f.call(429, "POST", runs+"quick/executions", dict{"disableConcurrencyQuotaOverflowBuffering": true})
	if x := f.call(200, "POST", active[0]+":cancel", dict{}); x["state"] != "CANCELLED" || x["endTime"] == nil {
		t.Fatal(x)
	}
	f.call(400, "POST", active[0]+":cancel", nil)
	if x := f.until(waiting, "SUCCEEDED"); x["result"] != `"blue"` {
		t.Fatal(x)
	}
	f.call(200, "DELETE", base+"workflows/sleeper", nil)
	f.call(404, "GET", active[1], nil)
	for _, table := range []string{"gcp_workflows_executions", "gcp_workflows_revisions"} {
		var left int
		if err := f.db.QueryRow("SELECT COUNT(*) FROM " + table + " WHERE workflow='sleeper'").Scan(&left); err != nil || left != 0 {
			t.Error(table, left, err)
		}
	}
	for range 200 {
		f.mu.Lock()
		left := len(f.running)
		f.mu.Unlock()
		if left == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Error("the runs of a deleted workflow did not stop")
}

func TestWorkflowsHaveRevisions(t *testing.T) {
	f := newFixture(t)
	f.create("one", answer)
	path := base + "workflows/one"
	first := f.call(200, "GET", path, nil)["revisionId"].(string)
	if labels := f.call(200, "PATCH", path+"?updateMask=labels,description", dict{"description": "d"})["response"].(dict); labels["labels"] != nil || labels["revisionId"] != first || labels["sourceContents"] != answer {
		t.Fatal(labels)
	}
	second := f.call(200, "PATCH", path+"?updateMask=source_contents", dict{"sourceContents": `[{"r": {"return": 2}}]`})["response"].(dict)["revisionId"].(string)
	if !strings.HasPrefix(first, "000001-") || !strings.HasPrefix(second, "000002-") {
		t.Fatal(first, second)
	}
	if old := f.call(200, "GET", path+"?revisionId="+first, nil); old["sourceContents"] != answer || old["description"] != "d" {
		t.Fatal(old)
	}
	page := f.call(200, "GET", path+":listRevisions?pageSize=1", nil)
	if page["workflows"].([]any)[0].(dict)["revisionId"] != second || page["nextPageToken"] == nil {
		t.Fatal(page)
	}
	for i := range maxRevisions + 5 {
		f.call(200, "PATCH", path+"?updateMask=sourceContents", dict{"sourceContents": fmt.Sprintf(`[{"r": {"return": %d}}]`, i)})
	}
	if all := f.call(200, "GET", path+":listRevisions", nil)["workflows"].([]any); len(all) != maxRevisions {
		t.Error(len(all))
	}
	operations := f.call(200, "GET", base+"operations", nil)["operations"].([]any)
	name := operations[0].(dict)["name"].(string)
	if got := f.call(200, "GET", Prefix+name, nil); got["metadata"].(dict)["verb"] != "update" {
		t.Error(got)
	}
	big := dict{"sourceContents": answer + strings.Repeat(" ", maxSource-len(answer))}
	for i := 0; ; i++ {
		text := toJSON(big)
		r := httptest.NewRequest("POST", fmt.Sprintf("%sworkflows?workflowId=big%d", base, i), strings.NewReader(text))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.Handler(base).ServeHTTP(w, r)
		if w.Code != 200 {
			if w.Code != 429 || i < maxSources/maxSource-1 {
				t.Fatal(i, w.Code, w.Body)
			}
			break
		}
	}
	f.call(200, "GET", path, nil) // The current revision of a workflow never makes room.
}

func TestRefusals(t *testing.T) {
	f := newFixture(t)
	f.create("one", answer)
	variables := dict{}
	for i := range maxVariables + 1 {
		variables[fmt.Sprintf("V%d", i)] = "x"
	}
	for _, c := range []struct {
		code         int
		method, path string
		body         any
		want         string
	}{
		{409, "POST", base + "workflows?workflowId=one", dict{"sourceContents": answer}, "already exists"},
		{400, "POST", base + "workflows?workflowId=1a", dict{"sourceContents": answer}, "workflowId"},
		{400, "POST", base + "workflows?workflowId=a", dict{}, "sourceContents is required"},
		{400, "POST", base + "workflows?workflowId=a", dict{"sourceContents": "- a:\n    call: http.get\n    args: {url: x}"}, "failed to build: error in step a: The simulator makes no HTTP requests"},
		{400, "POST", base + "workflows?workflowId=a", dict{"sourceContents": answer, "serviceAccount": "a@b"}, "no service accounts"},
		{400, "POST", base + "workflows?workflowId=a", dict{"sourceContents": answer, "callLogLevel": "LOG_ALL_CALLS"}, "no Cloud Logging"},
		{400, "POST", base + "workflows?workflowId=a", dict{"sourceContents": answer, "userEnvVars": dict{"GOOGLE_X": "1"}}, "GOOGLE"},
		{400, "POST", base + "workflows?workflowId=a", dict{"sourceContents": answer, "description": strings.Repeat("é", maxDescription+1)}, "more than 1000 characters"},
		{400, "POST", base + "workflows?workflowId=a", dict{"sourceContents": answer, "userEnvVars": dict{"A": strings.Repeat("x", maxVariable-1)}}, "at most 4096 bytes with its name"},
		{400, "POST", base + "workflows?workflowId=a", dict{"sourceContents": answer, "userEnvVars": variables}, "at most 20 environment variables"},
		{404, "GET", base + "workflows/none", nil, "does not exist"},
		{400, "PATCH", base + "workflows/one?updateMask=name", dict{}, "cannot be changed"},
		{400, "PATCH", base + "workflows/one", dict{"description": "x"}, "sourceContents is required"},
		{400, "POST", runs + "one/executions", dict{"argument": "{"}, "must be a JSON text"},
		{400, "POST", runs + "one/executions", dict{"argument": `"` + strings.Repeat("x", maxData) + `"`}, "larger than"},
		{400, "POST", runs + "one/executions", dict{"argument": `"` + strings.Repeat("x", maxString+1) + `"`}, "The string is larger than"},
		{400, "POST", runs + "one/executions", dict{"argument": strings.Repeat("[", 200) + strings.Repeat("]", 200)}, "at most 100 lists and maps"},
		{404, "POST", runs + "none/executions", dict{}, "does not exist"},
		{501, "GET", runs + "one/executions/00000000-0000-0000-0000-000000000000:exportData", nil, "export"},
		{400, "GET", base + "workflows?filter=x", nil, "filter"},
	} {
		if got := toJSON(f.call(c.code, c.method, c.path, c.body)); !strings.Contains(got, c.want) {
			t.Errorf("%s %s: %s, want %s", c.method, c.path, got, c.want)
		}
	}
	f.subject = "someone"
	for _, path := range []string{base + "workflows/none", runs + "one/executions"} {
		if got := toJSON(f.call(403, "GET", path, nil)); !strings.Contains(got, "PERMISSION_DENIED") {
			t.Error(got)
		}
	}
	var count int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM gcp_workflows").Scan(&count); err != nil || count != 1 {
		t.Error(count, err)
	}
}

// What waits and what is stored is bounded, and a refused request stores nothing.
func TestTheStoreIsBounded(t *testing.T) {
	f := newFixture(t)
	f.create("one", answer)
	argument := `"` + strings.Repeat("x", maxString) + `"`
	fits := maxArguments / len(argument)
	for range fits {
		f.start("one", dict{"argument": argument})
	}
	if got := toJSON(f.call(429, "POST", runs+"one/executions", dict{"argument": argument})); !strings.Contains(got, "are larger than the limit") {
		t.Error(got)
	}
	for range maxActive + maxQueued - fits {
		f.start("one", nil)
	}
	if got := toJSON(f.call(429, "POST", runs+"one/executions", nil)); !strings.Contains(got, "100 executions wait") {
		t.Error(got)
	}
	f.call(200, "DELETE", base+"workflows/one", nil)

	large := answer + strings.Repeat("\n#"+strings.Repeat("x", 99), maxSource/101-1)
	for i := range maxSources / len(large) {
		f.create(fmt.Sprintf("large%d", i), large)
	}
	if got := toJSON(f.call(429, "POST", base+"workflows?workflowId=more", dict{"sourceContents": large})); !strings.Contains(got, "bytes of source and environment variables in all") {
		t.Error(got)
	}
	f.call(200, "DELETE", base+"workflows/large0", nil) // It leaves room for the variables of the small ones.
	for i := range maxWorkflows - maxSources/len(large) + 1 {
		f.create(fmt.Sprintf("small%d", i), answer)
	}
	if got := toJSON(f.call(429, "POST", base+"workflows?workflowId=more", dict{"sourceContents": answer})); !strings.Contains(got, "at most 100 workflows") {
		t.Error(got)
	}
	f.call(404, "GET", base+"workflows/more", nil)
}

// An execution whose runs all stop, as when it brings down the process, fails.
// The budget of work ends a run after seconds. A cancellation, a stop and the
// clock must not wait for that.
func TestARunThatComputesCanBeStopped(t *testing.T) {
	f := newFixture(t)
	names := make([]string, 8000)
	for i := range names {
		names[i] = fmt.Sprintf(`"p%d":1`, i)
	}
	f.create("busy", `[{"a":{"assign":[{"m":{`+strings.Join(names, ",")+`}}]}},{"b":{"try":{"steps":[{"k":{"assign":[{"l":"${keys(m)}"}]}}]},"except":{"as":"e","steps":[{"n":{"next":"b"}}]},"next":"b"}}]`)
	idle := func() {
		t.Helper()
		began := time.Now()
		for {
			f.mu.Lock()
			left := len(f.running)
			f.mu.Unlock()
			if left == 0 {
				return
			}
			if time.Since(began) > time.Second {
				t.Fatal("the run went on")
			}
			time.Sleep(time.Millisecond)
		}
	}
	computes := func(path string) {
		t.Helper()
		f.until(path, "ACTIVE")
		time.Sleep(100 * time.Millisecond)
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.running) != 1 {
			t.Fatal("the run ended by itself")
		}
	}
	stop := f.work()
	path := f.start("busy", nil)
	computes(path)
	f.call(200, "POST", path+":cancel", nil)
	idle()

	path = f.start("busy", nil)
	computes(path)
	began := time.Now()
	stop()
	if took := time.Since(began); took > time.Second {
		t.Error("the stop took", took)
	}
	f.until(path, "ACTIVE")
	f.most = 50 * time.Millisecond
	defer f.work()()
	if x := toJSON(f.until(path, "FAILED")); !strings.Contains(x, "computed for more than 50ms") {
		t.Error(x)
	}
}

// Waits do not give an execution more time to compute.
func TestTheTimeOfAllComputationsCounts(t *testing.T) {
	f := newFixture(t)
	names := make([]string, 8000)
	for i := range names {
		names[i] = fmt.Sprintf(`"p%d":1`, i)
	}
	f.create("one", `[{"a":{"assign":[{"m":{`+strings.Join(names, ",")+`}}]}},{"b":{"for":{"value":"i","range":[1,75],"steps":[{"k":{"assign":[{"l":"${keys(m)}"}]}},{"s":{"call":"sys.sleep","args":{"seconds":0.01}}}]}}}]`)
	f.most = 60 * time.Millisecond
	defer f.work()()
	if x := toJSON(f.until(f.start("one", nil), "FAILED")); !strings.Contains(x, "computed for more than 60ms") {
		t.Error(x)
	}
}

func TestManyWaitsTakeLonger(t *testing.T) {
	f := newFixture(t)
	f.compute <- struct{}{}
	for waits, least := range map[int]time.Duration{manyWaits: minWait, manyWaits + 1: longWait} {
		began := time.Now()
		if _, err := f.doze(t.Context(), began, waits); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took < least || least == minWait && took >= longWait {
			t.Errorf("wait %d took %s, want %s", waits, took, least)
		}
	}
}

func TestTheSizeOfAnExecutionCountsItsTexts(t *testing.T) {
	f := newFixture(t)
	defer f.work()()
	f.create("one", `[{"l":{"for":{"value":"i","range":[1,20],"steps":[{"t":{"try":{"raise":"`+strings.Repeat("é", 700)+`"},"except":{"as":"e","steps":[{"n":{"assign":[{"x":1}]}}]}}}]}}}]`)
	f.until(f.start("one", nil), "SUCCEEDED")
	var size, texts int
	if err := f.db.QueryRow(`SELECT size, (SELECT SUM(octet_length(exception)+octet_length(step)+octet_length(routine)) FROM gcp_workflows_steps) FROM gcp_workflows_executions`).Scan(&size, &texts); err != nil {
		t.Fatal(err)
	}
	if texts < 20*1400 || size < texts {
		t.Error(size, texts)
	}
	if text := (&raised{payload: strings.Repeat("\x01", 1900), text: "short"}).brief(); text != `"short"` {
		t.Errorf("%.100s", text)
	}

	// The variables of a revision count like its source.
	large := dict{}
	for i := range maxVariables {
		large[fmt.Sprintf("V%d", i)] = strings.Repeat("x", 4000)
	}
	made := 0
	for ; made < maxWorkflows; made++ {
		r := httptest.NewRequest("POST", fmt.Sprintf("%sworkflows?workflowId=v%d", base, made), strings.NewReader(toJSON(dict{"sourceContents": answer, "userEnvVars": large})))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		f.Handler(base).ServeHTTP(w, r)
		if w.Code == 429 {
			break
		}
	}
	if want := maxSources / 80000; made > want+1 || made < want-3 {
		t.Errorf("the simulator took %d workflows, want about %d", made, want)
	}
}

func TestAnExecutionDoesNotStopTheSimulatorForever(t *testing.T) {
	f := newFixture(t)
	f.create("one", answer)
	path := f.start("one", nil)
	for range maxAttempts {
		if x, err := f.take(t.Context()); err != nil || x == nil {
			t.Fatal(x, err)
		}
	}
	defer f.work()()
	if x := toJSON(f.until(path, "FAILED")); !strings.Contains(x, "in each of 10 runs") {
		t.Error(x)
	}
}

// The history has room for new executions, however many ended before.
func TestTheHistoryIsBounded(t *testing.T) {
	f := newFixture(t)
	f.create("one", answer)
	for i := range maxExecutions + 3 {
		if err := f.region.Transact(t.Context(), func(tx *sql.Tx) error {
			x, err := f.Start(tx, "us-central1", "one", Execution{Argument: fmt.Sprint(i)})
			if err != nil {
				return err
			}
			var seq int64
			if err := tx.QueryRow("SELECT seq FROM gcp_workflows_executions WHERE id=?", x.id).Scan(&seq); err != nil {
				return err
			}
			result := "1"
			if i > maxExecutions {
				result = strings.Repeat("1", maxHistory*2/3)
			}
			return f.finish(tx, seq, outcome{state: "SUCCEEDED", result: result})
		}); err != nil {
			t.Fatal(i, err)
		}
	}
	page := f.call(200, "GET", runs+"one/executions?view=FULL", nil)["executions"].([]any)
	if len(page) != 1 || page[0].(dict)["argument"] != fmt.Sprint(maxExecutions+2) {
		t.Error(len(page))
	}
}

// An execution that took long is not the oldest one of the history when it ends.
func TestAnOldExecutionThatEndsStays(t *testing.T) {
	f := newFixture(t)
	f.create("one", answer)
	old := []string{}
	for range 3 {
		old = append(old, f.start("one", nil))
	}
	// The newer ones end at the same time, which their texts write in two ways.
	if _, err := f.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO gcp_workflows_executions(project,location,workflow,id,revision,revision_id,state,argument,labels,log_level,history_level,unbuffered,created,started,ended,seed,size)
		SELECT project,location,workflow,'copy-'||i,revision,revision_id,'SUCCEEDED',argument,labels,log_level,history_level,unbuffered,created,started,
		'2026-01-02T03:04:05'||iif(i%2,'Z','.500Z'),seed,1 FROM (SELECT * FROM gcp_workflows_executions LIMIT 1), n`, maxExecutions); err != nil {
		t.Fatal(err)
	}
	for _, path := range old[:2] {
		if x := f.call(200, "POST", path+":cancel", nil); x["state"] != "CANCELLED" {
			t.Fatal(x)
		}
	}
	f.call(200, "GET", old[0], nil)
	var ended, early int
	if err := f.db.QueryRow("SELECT TOTAL(ended<>''), TOTAL(ended LIKE '%:05Z') FROM gcp_workflows_executions").Scan(&ended, &early); err != nil || ended != maxExecutions || early != maxExecutions/2-2 {
		t.Error(ended, early, err)
	}
	// The same when the others take all the room and the clock went back since.
	if _, err := f.db.Exec("UPDATE gcp_workflows_executions SET size=?, ended='2999-01-02T03:04:05Z' WHERE id='copy-200'", maxHistory); err != nil {
		t.Fatal(err)
	}
	f.call(200, "POST", old[2]+":cancel", nil)
	f.call(200, "GET", old[2], nil)
}
