package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// mwaaDouble takes the place of the DAG folder and of the interpreter: a run
// answers what the test wants of its event.
type mwaaDouble struct {
	*mwaaTest
	folder    MWAAFiles
	denied    string // why the folder cannot be read
	untrusted string // why Amazon MWAA cannot assume the role
	parsed    mwaaParsed
	stops     string // the file whose code stops the interpreter
	event     string // the last one, as it was sent
	answer    func(event map[string]any) (any, error)
	worker    *mwaaWorker
}

func newMWAADouble(t *testing.T, parsed mwaaParsed) *mwaaDouble {
	d := &mwaaDouble{mwaaTest: newMWAATest(t), folder: MWAAFiles{State: "1", Code: []byte("zip"), Dags: []string{"etl.py"}}, parsed: parsed}
	cfg := d.engine.cfg
	cfg.MWAA = &MWAARunner{
		Ready: func(context.Context) error { return nil },
		Folder: func(_ context.Context, _ *sql.Tx, _ MWAAFolder, known string) (MWAAFiles, error) {
			if d.denied != "" {
				return MWAAFiles{}, &MWAARefusal{Message: d.denied}
			}
			if known == d.folder.State {
				return MWAAFiles{State: known}, nil
			}
			return d.folder, nil
		},
		Trust: func(context.Context, *sql.Tx, MWAARole) error {
			if d.untrusted != "" {
				return &MWAARefusal{Message: d.untrusted}
			}
			return nil
		},
		Run: func(_ context.Context, run MWAARun) (MWAAOutput, error) {
			d.event = string(run.Event)
			event := map[string]any{}
			if err := json.Unmarshal(run.Event, &event); err != nil {
				return MWAAOutput{}, err
			}
			var answer any = d.parsed
			if files, _ := event["files"].([]any); slices.Contains(files, any(d.stops)) {
				return MWAAOutput{Logs: "x\n" + mwaaReading + "etl.py\n" + mwaaReading + d.stops + "\n"}, context.DeadlineExceeded
			}
			if event["task"] != nil {
				if err := run.Begin(); err != nil {
					return MWAAOutput{}, err
				}
				var err error
				if answer, err = d.answer(event); err != nil {
					return MWAAOutput{Logs: "it's gone"}, err
				}
			}
			payload, err := json.Marshal(answer)
			return MWAAOutput{Payload: payload, Logs: "ran"}, err
		},
	}
	d.restart(cfg)
	d.wake()
	return d
}

// wake is a new process for the worker.
func (d *mwaaDouble) wake() {
	d.worker = &mwaaWorker{Engine: d.engine, synced: map[int64]time.Time{}}
}

func (d *mwaaDouble) settle() {
	d.t.Helper()
	for range 50 {
		worked, err := d.worker.step(context.Background())
		if err != nil {
			d.t.Fatal(err)
		}
		if !worked {
			return
		}
	}
	d.t.Fatal("the worker does not come to rest")
}

func (d *mwaaDouble) rest(method, path string, body any) reply {
	d.t.Helper()
	input := map[string]any{"Method": method, "Path": path}
	if body != nil {
		input["Body"] = body
	}
	return d.call("us-east-1", "POST", "/restapi/etl", input)
}

// states are the states of the task instances of a run, after its own state.
func (d *mwaaDouble) states(run string) string {
	d.t.Helper()
	of := func(path string) map[string]any {
		r := d.rest("GET", path, nil)
		expect(d.t, r, 200, "")
		return r.body["RestApiResponse"].(map[string]any)
	}
	out := []string{fmt.Sprint(of("/dags/d/dagRuns/" + run)["state"])}
	for _, i := range of("/dags/d/dagRuns/" + run + "/taskInstances")["task_instances"].([]any) {
		instance := i.(map[string]any)
		out = append(out, fmt.Sprintf("%v=%v/%v", instance["task_id"], instance["state"], instance["try_number"]))
	}
	return strings.Join(out, " ")
}

func mwaaTestDag(schedule mwaaSchedule, tasks ...mwaaTask) mwaaParsed {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for n := range tasks {
		tasks[n].Weight = 1
	}
	return mwaaParsed{Dags: []mwaaDag{{ID: "d", File: "etl.py", Schedule: schedule, Start: &start, MaxTasks: 1, MaxRuns: 1, Tasks: tasks}}}
}

// mwaaPair is a DAG in which b runs after a.
func mwaaPair() mwaaParsed {
	return mwaaTestDag(mwaaSchedule{Kind: "none"}, mwaaTask{ID: "a", Rule: "all_success", Down: []string{"b"}}, mwaaTask{ID: "b", Rule: "all_success", Up: []string{"a"}})
}

func (d *mwaaDouble) create(extra map[string]any) {
	d.t.Helper()
	input := map[string]any{"AirflowVersion": "2.10.3"}
	maps.Copy(input, extra)
	expect(d.t, d.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(input)), 200, "")
	d.settle()
}

func TestMWAARunFollowsItsTasksThroughRetryStopAndRestart(t *testing.T) {
	d := newMWAADouble(t, mwaaTestDag(mwaaSchedule{Kind: "none"},
		mwaaTask{ID: "a", Rule: "all_success", Retries: 1, RetryDelay: 60, Down: []string{"b", "c"}},
		mwaaTask{ID: "b", Rule: "all_success", Up: []string{"a"}, Down: []string{"end"}},
		mwaaTask{ID: "c", Rule: "all_success", Up: []string{"a"}, Down: []string{"end"}},
		mwaaTask{ID: "end", Rule: "none_failed_min_one_success", Empty: true, Up: []string{"b", "c"}}))
	expect(t, d.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(map[string]any{"AirflowVersion": "2.10.3"})), 200, "")
	expect(t, d.rest("GET", "/dags", nil), 404, "ResourceNotFoundException")
	d.settle()
	if got := d.get("us-east-1", "etl")["Status"]; got != "AVAILABLE" {
		t.Fatalf("status %v", got)
	}
	start := func(run string) {
		expect(t, d.rest("POST", "/dags/d/dagRuns", map[string]any{"dag_run_id": run}), 200, "")
	}

	// The first try fails and the next one waits for its delay. c is skipped by a.
	d.answer = func(event map[string]any) (any, error) {
		if event["task"] == "a" && event["try"] == 1.0 {
			return map[string]any{"state": "failed", "xcoms": []any{map[string]any{"key": "k", "value": "[0]", "shown": "[0]"}}}, nil
		}
		if event["task"] == "a" {
			if len(event["xcoms"].([]any)) != 0 {
				t.Errorf("the retry got the XComs of the first try: %v", event["xcoms"])
			}
			return map[string]any{"state": "success", "skip": []string{"c"}, "xcoms": []any{map[string]any{"key": "k", "value": "[1]", "shown": "[1]"}}}, nil
		}
		return map[string]any{"state": "success"}, nil
	}
	start("one")
	d.settle()
	if got := d.states("one"); got != "running a=up_for_retry/1 b=<nil>/0 c=<nil>/0 end=<nil>/0" {
		t.Fatalf("before the retry: %s", got)
	}
	d.now = d.now.Add(time.Minute)
	d.settle()
	if got := d.states("one"); got != "success a=success/2 b=success/1 c=skipped/0 end=success/0" {
		t.Fatalf("after the retry: %s", got)
	}

	// A request that fails the run during its task keeps the answer of the task out.
	d.answer = func(map[string]any) (any, error) {
		expect(t, d.rest("PATCH", "/dags/d/dagRuns/two", map[string]any{"state": "failed"}), 200, "")
		return map[string]any{"state": "success"}, nil
	}
	d.now = d.now.Add(time.Minute)
	start("two")
	d.settle()
	if got := d.states("two"); got != "failed a=failed/1 b=skipped/0 c=skipped/0 end=skipped/0" {
		t.Fatalf("after the stop: %s", got)
	}

	// A process that ends during a try leaves it running; the next one fails it.
	d.now = d.now.Add(time.Minute)
	start("three")
	d.answer = func(map[string]any) (any, error) {
		inject(t, d.db, `CREATE TRIGGER lost BEFORE INSERT ON mwaa_logs BEGIN SELECT RAISE(ABORT,'lost'); END`)
		return map[string]any{"state": "success"}, nil
	}
	if _, err := d.worker.step(context.Background()); err == nil {
		t.Fatal("the end of the try was not lost")
	}
	inject(t, d.db, `DROP TRIGGER lost`)
	if got := d.states("three"); !strings.Contains(got, "a=running/1") {
		t.Fatalf("while it runs: %s", got)
	}
	d.wake()
	d.answer = func(map[string]any) (any, error) { return nil, errors.New("stopped") }
	d.settle()
	d.now = d.now.Add(time.Minute)
	d.settle()
	if got := d.states("three"); got != "failed a=failed/2 b=upstream_failed/0 c=upstream_failed/0 end=upstream_failed/0" {
		t.Fatalf("after the restart: %s", got)
	}
	log := d.rest("GET", "/dags/d/dagRuns/three/taskInstances/a/logs/1", nil)
	if !strings.Contains(log.raw, "The simulator stopped during this try") {
		t.Fatalf("log %s", log.raw)
	}

	// Nothing of the environment stays when it is deleted, and only then its code stops.
	stopped := false
	d.engine.mwaaGuest.current.Store(&containerGuest{arn: str(d.get("us-east-1", "etl")["Arn"]), stop: func() { stopped = true }})
	inject(t, d.db, `CREATE TRIGGER kept BEFORE DELETE ON aws_catalog_resources BEGIN SELECT RAISE(ABORT,'kept'); END`)
	if r := d.call("us-east-1", "DELETE", "/environments/etl", nil); r.status == 200 || stopped {
		t.Fatalf("a deletion that failed: %d, stopped %t", r.status, stopped)
	}
	inject(t, d.db, `DROP TRIGGER kept`)
	defer func() {
		if !stopped {
			t.Error("the code of the environment goes on")
		}
	}()
	expect(t, d.call("us-east-1", "DELETE", "/environments/etl", nil), 200, "")
	for _, table := range []string{"folders", "dags", "import_errors", "runs", "instances", "logs", "xcoms"} {
		var left int
		if err := d.db.QueryRow("SELECT count(*) FROM mwaa_" + table).Scan(&left); err != nil || left != 0 {
			t.Fatalf("%s keeps %d rows: %v", table, left, err)
		}
	}
}

// b does not wait for a, so it is queued when a skips it.
func TestMWAASkipsQueuedTasks(t *testing.T) {
	d := newMWAADouble(t, mwaaTestDag(mwaaSchedule{Kind: "none"},
		mwaaTask{ID: "a", Rule: "all_success", Down: []string{"b"}}, mwaaTask{ID: "b", Rule: "always", Up: []string{"a"}}))
	d.create(nil)
	d.answer = func(event map[string]any) (any, error) {
		return map[string]any{"state": "success", "skip": []string{"b"}}, nil
	}
	expect(t, d.rest("POST", "/dags/d/dagRuns", map[string]any{"dag_run_id": "one"}), 200, "")
	d.settle()
	if got := d.states("one"); got != "success a=success/1 b=skipped/0" {
		t.Fatal(got)
	}
}

// b can no longer run when a, at its second try, decides that it is skipped.
func TestMWAASkipsTasksThatCannotRun(t *testing.T) {
	d := newMWAADouble(t, mwaaTestDag(mwaaSchedule{Kind: "none"},
		mwaaTask{ID: "a", Rule: "all_success", Retries: 1, RetryDelay: 60, Down: []string{"b"}}, mwaaTask{ID: "x", Rule: "all_success", Down: []string{"b"}},
		mwaaTask{ID: "b", Rule: "all_success", Up: []string{"a", "x"}}))
	d.create(nil)
	d.answer = func(event map[string]any) (any, error) {
		if event["task"] == "x" || event["try"] == 1.0 {
			return map[string]any{"state": "failed"}, nil
		}
		return map[string]any{"state": "success", "skip": []string{"b"}}, nil
	}
	expect(t, d.rest("POST", "/dags/d/dagRuns", map[string]any{"dag_run_id": "one"}), 200, "")
	d.settle()
	if got := d.states("one"); got != "running a=up_for_retry/1 x=failed/1 b=upstream_failed/0" {
		t.Fatal(got)
	}
	d.now = d.now.Add(time.Minute)
	d.settle()
	if got := d.states("one"); got != "success a=success/2 x=failed/1 b=skipped/0" {
		t.Fatal(got)
	}
	for _, body := range []any{[]any{}, "{}", 1.0} {
		expect(t, d.rest("POST", "/dags/d/dagRuns", body), 400, "RestApiClientException")
	}
}

func TestMWAAEnvironmentStatusFollowsItsFolder(t *testing.T) {
	d := newMWAADouble(t, mwaaTestDag(mwaaSchedule{Kind: "none"}))
	status := func(want, code string) {
		t.Helper()
		env := d.get("us-east-1", "etl")
		last, _ := env["LastUpdate"].(map[string]any)
		if env["Status"] != want || code != fmt.Sprint(last["Status"]) || (code == "FAILED") != (last["Error"] != nil) {
			t.Fatalf("status %v, last update %v", env["Status"], last)
		}
	}
	update := func(path string) reply {
		return d.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"DagS3Path": path})
	}
	// Airflow 3 and a folder that the role cannot read are refused.
	expect(t, d.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(nil)), 200, "")
	d.settle()
	status("CREATE_FAILED", "FAILED")
	expect(t, update("new"), 400, "ValidationException")
	expect(t, d.call("us-east-1", "DELETE", "/environments/etl", nil), 200, "")

	expect(t, d.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(map[string]any{"AirflowVersion": "2.10.3"})), 200, "")
	d.settle()
	status("AVAILABLE", "<nil>")
	expect(t, update("new"), 200, "")
	status("UPDATING", "PENDING")
	expect(t, update("newer"), 400, "ValidationException")
	d.settle()
	status("AVAILABLE", "SUCCESS")
	d.denied = "no access"
	expect(t, update("newer"), 200, "")
	d.settle()
	status("UPDATE_FAILED", "FAILED")
	if got := d.get("us-east-1", "etl")["DagS3Path"]; got != "new" {
		t.Fatalf("a failed update restores the previous values, not %v", got)
	}
	// The environment keeps its DAGs while the folder cannot be read.
	d.now = d.now.Add(time.Minute)
	d.settle()
	errors, dags := d.rest("GET", "/importErrors", nil), d.rest("GET", "/dags/d", nil)
	if !strings.Contains(errors.raw, "no access") {
		t.Fatalf("import errors %s", errors.raw)
	}
	expect(t, dags, 200, "")
}

func TestMWAASchedulesTheLatestIntervalOnly(t *testing.T) {
	at := func(text string) time.Time {
		moment, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		return moment
	}
	start := at("2026-01-01T00:00:00Z")
	for _, c := range []struct {
		schedule            mwaaSchedule
		last, now, from, to string
	}{
		{mwaaSchedule{Kind: "cron", Cron: "0 0 * * *"}, "", "2026-01-05T10:00:00Z", "2026-01-04T00:00:00Z", "2026-01-05T00:00:00Z"},
		{mwaaSchedule{Kind: "cron", Cron: "0 0 * * *"}, "2026-01-05T00:00:00Z", "2026-01-05T10:00:00Z", "2026-01-05T00:00:00Z", "2026-01-06T00:00:00Z"},
		{mwaaSchedule{Kind: "cron", Cron: "0 0 * * *"}, "", "2025-06-01T00:00:00Z", "2026-01-01T00:00:00Z", "2026-01-02T00:00:00Z"},
		{mwaaSchedule{Kind: "cron", Cron: "30 6 13 * FRI"}, "", "2026-02-12T00:00:00Z", "2026-01-30T06:30:00Z", "2026-02-06T06:30:00Z"},
		{mwaaSchedule{Kind: "delta", Seconds: 5400}, "", "2026-01-02T01:00:00Z", "2026-01-01T22:30:00Z", "2026-01-02T00:00:00Z"},
		{mwaaSchedule{Kind: "once"}, "", "2026-01-05T10:00:00Z", "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z"},
	} {
		var last time.Time
		if c.last != "" {
			last = at(c.last)
		}
		dag := mwaaDag{Schedule: c.schedule, Start: &start}
		if from, to, due := dag.next(last, at(c.now)); !due || !from.Equal(at(c.from)) || !to.Equal(at(c.to)) {
			t.Errorf("%+v after %q at %s: %s to %s, %t", c.schedule, c.last, c.now, from, to, due)
		}
	}

	// A DAG that was paused for days gets one run, and the next one when it is due.
	d := newMWAADouble(t, mwaaTestDag(mwaaSchedule{Kind: "cron", Cron: "0 0 * * *"}))
	d.parsed.Dags[0].Paused = true
	expect(t, d.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(map[string]any{"AirflowVersion": "2.10.3"})), 200, "")
	d.settle()
	total := func(want int) {
		t.Helper()
		d.settle()
		if got := d.rest("GET", "/dags/d/dagRuns", nil); fmt.Sprint(got.body["RestApiResponse"].(map[string]any)["total_entries"]) != fmt.Sprint(want) {
			t.Fatalf("want %d runs: %s", want, got.raw)
		}
	}
	d.now = d.now.Add(72 * time.Hour)
	total(0)
	expect(t, d.rest("PATCH", "/dags/d", map[string]any{"is_paused": false}), 200, "")
	total(1)
	d.now = d.now.Add(24 * time.Hour)
	total(2)

	// A run that waited for days for another one to end has the latest interval too.
	expect(t, d.rest("POST", "/dags/d/dagRuns", map[string]any{"dag_run_id": "long"}), 200, "")
	inject(t, d.db, `UPDATE mwaa_runs SET state='running', look_us=1<<60 WHERE run_id='long'`)
	d.now = d.now.Add(72 * time.Hour)
	total(3)
	inject(t, d.db, `UPDATE mwaa_runs SET state='success' WHERE run_id='long'`)
	total(4)
	want := "scheduled__" + mwaaISO(d.now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -1))
	expect(t, d.rest("GET", "/dags/d/dagRuns/"+want, nil), 200, "")
}

func TestMWAARestAPIUsesTheAirflowRoleOfThePolicy(t *testing.T) {
	d := newMWAADouble(t, mwaaTestDag(mwaaSchedule{Kind: "none"}))
	expect(t, d.call("us-east-1", "PUT", "/environments/etl", mwaaEnvironment(map[string]any{"AirflowVersion": "2.10.3"})), 200, "")
	d.settle()
	allowed := ""
	cfg := d.engine.cfg
	cfg.Authorize = func(_ context.Context, _, _, resource string) (string, error) {
		if strings.HasSuffix(resource, ":role/etl/"+allowed) {
			return "allowed", nil
		}
		return "implicitDeny", nil
	}
	d.restart(cfg)
	expect(t, d.rest("GET", "/dags", nil), 403, "AccessDeniedException")
	for role, want := range map[string][2]int{"Viewer": {200, 403}, "User": {200, 200}, "Public": {403, 403}} {
		allowed = role
		for n, r := range []reply{d.rest("GET", "/dags", nil), d.rest("PATCH", "/dags/d", map[string]any{"is_paused": true})} {
			if got := fmt.Sprint(r.body["RestApiStatusCode"]); got != fmt.Sprint(want[n]) || (want[n] == 403) != (r.code() == "RestApiClientException") {
				t.Errorf("%s, request %d: %s", role, n, r.raw)
			}
		}
	}
}

// The Python of a user decides what the interpreter answers.
func TestMWAAUsesNoAnswerThatItCannotFollow(t *testing.T) {
	for name, change := range map[string]func(*mwaaDag){
		"an unknown task before": func(d *mwaaDag) { d.Tasks[1].Up = append(d.Tasks[1].Up, "typo") },
		"a renamed task":         func(d *mwaaDag) { d.Tasks[0].ID = "c" },
		"a link of one side":     func(d *mwaaDag) { d.Tasks[1].Up = nil },
		"two tasks of one ID":    func(d *mwaaDag) { d.Tasks = append(d.Tasks, mwaaTask{ID: "a", Rule: "always", Weight: 1}) },
		"no trigger rule":        func(d *mwaaDag) { d.Tasks[0].Rule = "never" },
		"too many retries":       func(d *mwaaDag) { d.Tasks[0].Retries = mwaaRetriesMax + 1 },
		"a negative delay":       func(d *mwaaDag) { d.Tasks[0].RetryDelay = -1 },
		"no run at a time":       func(d *mwaaDag) { d.MaxRuns = 0 },
		"a path as its ID":       func(d *mwaaDag) { d.ID = "a/b" },
		"no interval":            func(d *mwaaDag) { d.Schedule = mwaaSchedule{Kind: "delta"} },
		"an endless interval":    func(d *mwaaDag) { d.Schedule = mwaaSchedule{Kind: "delta", Seconds: 1e10} },
		"no schedule":            func(d *mwaaDag) { d.Schedule = mwaaSchedule{Kind: "often"} },
		"a start without a next interval": func(d *mwaaDag) {
			late := time.Date(mwaaLastYear+1, 1, 1, 0, 0, 0, 0, time.UTC)
			d.Start = &late
		},
		"a start that is long ago": func(d *mwaaDag) { d.Start = &time.Time{} },
	} {
		parsed := mwaaPair()
		change(&parsed.Dags[0])
		payload, err := json.Marshal(parsed)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := MWAAAnswer(payload).folder([]string{"etl.py"}); err != nil || len(got.Dags) != 0 || len(got.Errors) != 1 || got.Errors[0].File != "etl.py" {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	for _, payload := range []string{`null`, `{"dags":1}`, `{"dags":[{"file":"other.py"}]}`, `{"dags":[],"errors":[{"file":"","trace":""}]}`} {
		if got, err := MWAAAnswer(payload).folder([]string{"etl.py"}); !errors.Is(err, errMWAAAnswer) {
			t.Errorf("%s: %+v, %v", payload, got, err)
		}
	}
	for _, payload := range []string{`{}`, `{"state":"queued"}`, `{"state":"up_for_retry"}`, `{"state":"success","skip":["typo"]}`, `{"state":"success","xcoms":[{"key":"k","value":"["}]}`,
		`{"state":"success","xcoms":[{"key":"k","value":"1"},{"key":"k","value":"1"}]}`} {
		if got, err := MWAAAnswer(payload).try([]string{"a"}); !errors.Is(err, errMWAAAnswer) {
			t.Errorf("%s: %+v, %v", payload, got, err)
		}
	}

	// SQLite reads no JSON that is this deep, and a value can be long only as text.
	deep := mwaaPair()
	deep.Dags[0].Params = map[string]json.RawMessage{"deep": json.RawMessage(strings.Repeat("[", 1500) + strings.Repeat("]", 1500))}
	d := newMWAADouble(t, deep)
	d.create(nil)
	var long []any
	for n := range 9 {
		long = append(long, map[string]any{"key": fmt.Sprint(n), "value": "1", "shown": strings.Repeat("x", mwaaXComBytes)})
	}
	for run, answer := range map[string]any{"one": map[string]any{"state": "queued"}, "two": map[string]any{"state": "success", "xcoms": long}} {
		d.answer = func(map[string]any) (any, error) { return answer, nil }
		d.now = d.now.Add(time.Minute)
		expect(t, d.rest("POST", "/dags/d/dagRuns", map[string]any{"dag_run_id": run}), 200, "")
		d.settle()
		if got := d.states(run); got != "failed a=failed/1 b=upstream_failed/0" {
			t.Fatal(run, got)
		}
	}
}

// A fault of the simulator takes one environment out of use, not the process.
func TestMWAAFaultMakesOneEnvironmentUnavailable(t *testing.T) {
	d := newMWAADouble(t, mwaaPair())
	d.create(nil)
	expect(t, d.call("us-east-1", "PUT", "/environments/other", mwaaEnvironment(map[string]any{"AirflowVersion": "2.10.3"})), 200, "")
	d.settle()
	calls := 0
	d.answer = func(event map[string]any) (any, error) {
		if calls++; event["run"].(map[string]any)["id"] == "bad" {
			panic("a fault")
		}
		return map[string]any{"state": "success"}, nil
	}
	start := func(name, run string) {
		expect(t, d.call("us-east-1", "POST", "/restapi/"+name, map[string]any{"Method": "POST", "Path": "/dags/d/dagRuns", "Body": map[string]any{"dag_run_id": run}}), 200, "")
	}
	start("etl", "bad")
	start("other", "good")
	if _, err := d.worker.step(context.Background()); err == nil || !strings.Contains(err.Error(), "a fault") {
		t.Fatalf("the fault is not reported: %v", err)
	}
	d.wake()
	d.settle()
	if got := d.get("us-east-1", "etl")["Status"]; got != "UNAVAILABLE" || calls != 3 {
		t.Fatalf("status %v after %d tries", got, calls)
	}
	expect(t, d.rest("GET", "/dags", nil), 404, "ResourceNotFoundException")
	expect(t, d.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"DagS3Path": "new"}), 200, "")
	d.settle()
	if got := d.states("bad"); got != "failed a=failed/1 b=upstream_failed/0" {
		t.Fatal(got)
	}
}

func TestMWAAStartsNoTaskThatItMayNot(t *testing.T) {
	d := newMWAADouble(t, mwaaPair())
	d.create(nil)
	start := func(run string) {
		d.now = d.now.Add(time.Minute)
		expect(t, d.rest("POST", "/dags/d/dagRuns", map[string]any{"dag_run_id": run}), 200, "")
	}
	pause := func(paused bool) {
		expect(t, d.rest("PATCH", "/dags/d", map[string]any{"is_paused": paused}), 200, "")
	}
	// The task after one that ends while its DAG is paused waits.
	d.answer = func(event map[string]any) (any, error) {
		if event["task"] == "a" {
			pause(true)
		}
		return map[string]any{"state": "success"}, nil
	}
	start("paused")
	d.settle()
	if got := d.states("paused"); got != "running a=success/1 b=<nil>/0" {
		t.Fatal(got)
	}
	pause(false)
	d.settle()
	if got := d.states("paused"); got != "success a=success/1 b=success/1" {
		t.Fatal(got)
	}
	// A role that lost its trust runs nothing.
	d.untrusted = "no trust"
	d.answer = func(map[string]any) (any, error) {
		t.Error("a task ran with a role that is not trusted")
		return nil, nil
	}
	start("untrusted")
	d.settle()
	if got := d.states("untrusted"); got != "failed a=failed/1 b=upstream_failed/0" {
		t.Fatal(got)
	}
	if log := d.rest("GET", "/dags/d/dagRuns/untrusted/taskInstances/a/logs/1", nil); !strings.Contains(log.raw, "no trust") {
		t.Fatal(log.raw)
	}
	// Neither does a role that nobody was seen to pass.
	inject(t, d.db, `UPDATE aws_catalog_resources SET document=json_set(json_remove(document,'$._passed'),'$.Status','CREATING') WHERE service='mwaa'`)
	d.settle()
	env := d.get("us-east-1", "etl")
	if raw := fmt.Sprint(env["LastUpdate"]); env["Status"] != "CREATING" || !strings.Contains(raw, "iam:PassRole") || strings.Contains(fmt.Sprint(env), mwaaPassed) {
		t.Fatalf("%v", env)
	}
	expect(t, d.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"MaxWorkers": 3}), 200, "")
	d.settle()
	if got := d.get("us-east-1", "etl")["Status"]; got != "CREATING" {
		t.Fatal(got)
	}
	expect(t, d.call("us-east-1", "PATCH", "/environments/etl", map[string]any{"ExecutionRoleArn": env["ExecutionRoleArn"]}), 200, "")
	d.settle()
	if got := d.get("us-east-1", "etl")["Status"]; got != "AVAILABLE" {
		t.Fatal(got)
	}
}

func TestMWAAKeepsItsRunsAndTheirInput(t *testing.T) {
	d := newMWAADouble(t, mwaaPair())
	d.create(nil)
	d.answer = func(map[string]any) (any, error) {
		return map[string]any{"state": "success", "xcoms": []any{map[string]any{"key": "k", "value": `"<"`, "shown": "<"}}}, nil
	}
	const conf = `{"id":9007199254740993,"one":1.0}`
	body := `{"Method":"POST","Path":"/dags/d/dagRuns","Body":{"dag_run_id":"first","conf":` + conf + `}}`
	expect(t, d.call("us-east-1", "POST", "/restapi/etl", json.RawMessage(body)), 200, "")
	if got := d.rest("GET", "/dags/d/dagRuns/first", nil); !strings.Contains(got.raw, conf) {
		t.Fatal(got.raw)
	}
	d.settle()
	if !strings.Contains(d.event, conf) || !strings.Contains(d.event, `"value":"\"<\""`) {
		t.Fatal(d.event)
	}
	add := func(env int64, name string) error {
		tx, err := d.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Commit()
		d.now = d.now.Add(time.Second)
		return mwaaAddRun(tx, &mwaaRun{env: env, dag: "d", name: name, logical: d.now, Conf: json.RawMessage("{}")}, mwaaDag{}, d.now)
	}
	count := func(where string) (n int) {
		if err := d.db.QueryRow("SELECT count(*) FROM mwaa_runs WHERE " + where).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Only ended runs of the same environment make room.
	var env int64
	if err := d.db.QueryRow("SELECT env FROM mwaa_runs").Scan(&env); err != nil {
		t.Fatal(err)
	}
	for n := range mwaaRunsStored - 1 {
		if err := add(env+1+int64(n/mwaaRunsKept), fmt.Sprint(n)); err != nil {
			t.Fatal(n, err)
		}
	}
	if err := add(env, "second"); err != nil || count("run_id='first'") != 0 || count("1") != mwaaRunsStored {
		t.Fatalf("%d runs: %v", count("1"), err)
	}
	if err := add(env, "third"); !errors.Is(err, errMWAARunsFull) || count("1") != mwaaRunsStored {
		t.Fatalf("%d runs: %v", count("1"), err)
	}
}

func TestMWAAReadsTheFilesBesideOneThatStops(t *testing.T) {
	d := newMWAADouble(t, mwaaPair())
	d.folder.Dags, d.stops = []string{"endless.py", "etl.py"}, "endless.py"
	d.create(nil)
	expect(t, d.rest("GET", "/dags/d", nil), 200, "")
	if got := d.rest("GET", "/importErrors", nil); !strings.Contains(got.raw, "endless.py") || !strings.Contains(got.raw, "ran over the limit") || strings.Contains(got.raw, "etl.py") {
		t.Fatal(got.raw)
	}
}

// The DAGs of files that do not load any more stay only while there is room.
func TestMWAAKeepsAtMostFiftyDAGs(t *testing.T) {
	folder := func(file string, count int, broken bool) mwaaParsed {
		var parsed mwaaParsed
		for n := range count {
			dag := mwaaPair().Dags[0]
			dag.ID, dag.File = fmt.Sprintf("%s-%d", file, n), file
			parsed.Dags = append(parsed.Dags, dag)
		}
		if broken {
			parsed.Errors = []mwaaImportError{{File: file, Trace: "cycle"}}
		}
		return parsed
	}
	d := newMWAADouble(t, folder("a.py", 30, false))
	d.folder.Dags = []string{"a.py", "b.py", "c.py"}
	d.create(nil)
	read := func(state string, parsed mwaaParsed, want map[string]int) {
		t.Helper()
		d.folder.State, d.parsed, d.now = state, parsed, d.now.Add(time.Minute)
		d.settle()
		got := map[string]int{}
		rows, err := d.engine.store.db.Query("SELECT file FROM mwaa_dags WHERE active=1")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var file string
			if err := rows.Scan(&file); err != nil {
				t.Fatal(err)
			}
			got[file]++
		}
		if !maps.Equal(got, want) {
			t.Fatalf("%s: %v, want %v", state, got, want)
		}
	}
	broken := func(file string, parsed mwaaParsed) mwaaParsed {
		parsed.Errors = append(parsed.Errors, mwaaImportError{File: file, Trace: "syntax"})
		return parsed
	}
	read("2", broken("a.py", folder("b.py", 15, false)), map[string]int{"a.py": 30, "b.py": 15})
	read("3", broken("a.py", broken("b.py", folder("c.py", 25, false))), map[string]int{"a.py": 10, "b.py": 15, "c.py": 25})
	// One DAG of the file is refused, and its others have new names.
	some := folder("c.py", 40, true)
	for n := range some.Dags {
		some.Dags[n].ID += "-new"
	}
	read("4", some, map[string]int{"c.py": 40})
	read("5", folder("a.py", mwaaDagsRead+1, false), map[string]int{"a.py": mwaaDagsMax})
	if errors := d.rest("GET", "/importErrors", nil); !strings.Contains(errors.raw, "at most 50 DAGs") {
		t.Fatal(errors.raw)
	}
	many := folder("a.py", mwaaDagsRead+1, false)
	many.Dags[mwaaDagsRead].MaxTasks = 0
	answer, err := json.Marshal(map[string]any{"dags": many.Dags, "errors": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	if parsed, err := MWAAAnswer(answer).folder(d.folder.Dags); err != nil || len(parsed.Dags) != mwaaDagsRead || !strings.Contains(parsed.Errors[0].Trace, "at most 200 DAGs") {
		t.Fatal(err, len(parsed.Dags), parsed.Errors)
	}
}
