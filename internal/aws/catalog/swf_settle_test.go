package catalog

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The deadlines of one execution and of many are applied once each and in time
// order, also when hundreds passed before the next request.
func TestSWFManyDeadlinesOfOneExecution(t *testing.T) {
	const n = 200
	h := swfHarness(t)
	swfSetup(h, "5")
	h.swfStart("w")
	started := h.now
	for i := 0; i < n; i += 50 {
		var decisions []any
		for j := i; j < i+50; j++ {
			id := strconv.Itoa(j)
			decisions = append(decisions, swfDo("StartTimer", m{"timerId": id, "startToFireTimeout": strconv.Itoa(100 + j*7%n)}),
				swfDo("ScheduleActivityTask", m{"activityId": id, "activityType": m{"name": "act", "version": "1"}, "scheduleToStartTimeout": strconv.Itoa(100 + j*13%n)}))
		}
		h.swfTurnOn("dl", decisions...)
		h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "w", "signalName": "s"})
	}
	h.now = started.Add(1000 * time.Second)
	h.swfOK("CountOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 0}})
	for _, typ := range []string{"TimerFired", "ActivityTaskTimedOut"} {
		if got := swfCount(t, h, `SELECT COUNT(*) FROM swf_events WHERE type='`+typ+`'`); got != n {
			t.Errorf("%d of %d %s events", got, n, typ)
		}
		// Every second from 100 to 100+n-1 holds one deadline of each kind.
		if got := swfCount(t, h, fmt.Sprintf(`SELECT COUNT(DISTINCT ts_ms) FROM swf_events WHERE type='%s' AND ts_ms BETWEEN %d AND %d`, typ,
			started.Add(100*time.Second).UnixMilli(), started.Add((100+n-1)*time.Second).UnixMilli())); got != n {
			t.Errorf("%s events have %d different times of %d", typ, got, n)
		}
	}
	if swfCount(t, h, `SELECT COUNT(*) FROM swf_events a JOIN swf_events b ON a.run_id=b.run_id AND b.event_id=a.event_id+1 WHERE b.ts_ms<a.ts_ms`) != 0 {
		t.Error("the history is out of time order")
	}
	if left := swfCount(t, h, `SELECT (SELECT COUNT(*) FROM swf_timers)+(SELECT COUNT(*) FROM swf_tasks WHERE kind='activity')`); left != 0 {
		t.Errorf("%d timers and activities are left", left)
	}
}

func TestSWFManyChildrenTimeOut(t *testing.T) {
	const n = 300
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "c")
	parent := h.swfStartKind("p")
	started := h.now
	h.swfTurnOn("p", swfChild("c", m{"executionStartToCloseTimeout": "500"}))
	// Copies of the child, with its first events and its link to the parent.
	inject(t, h.db, fmt.Sprintf(`CREATE TEMP TABLE nums AS WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<%d) SELECT i FROM c;
		INSERT INTO swf_executions SELECT region,domain,run_id||'-'||i,workflow_id||i,type_name,type_version,status,close_status,start_ms,close_ms,tags,config,
			cancel_requested,last_activity_ms,context,next_event,pending,deadline_ms FROM swf_executions, nums WHERE run_id='%[2]s';
		INSERT INTO swf_events SELECT region,domain,run_id||'-'||i,event_id,ts_ms,type,attr_key,attrs FROM swf_events, nums WHERE run_id='%[2]s';
		INSERT INTO swf_children SELECT region,domain,run_id||'-'||i,parent_workflow_id,parent_run_id,initiated_event,started_event FROM swf_children, nums WHERE run_id='%[2]s';`,
		n-1, h.runOf("c")))
	h.now = started.Add(600 * time.Second)
	h.swfOK("CountOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 0}})
	if closed := swfCount(t, h, `SELECT COUNT(*) FROM swf_executions WHERE close_status='TIMED_OUT'`); closed != n {
		t.Fatalf("%d executions of %d timed out", closed, n)
	}
	if swfCount(t, h, `SELECT COUNT(*) FROM swf_events a JOIN swf_events b ON a.run_id=b.run_id AND b.event_id>a.event_id
		WHERE a.type='ChildWorkflowExecutionTimedOut' AND b.type=a.type AND json_extract(a.attrs,'$.workflowExecution.runId')>json_extract(b.attrs,'$.workflowExecution.runId')`) != 0 {
		t.Error("children that end together are not told in the order of their runs")
	}
	if told := swfCount(t, h, `SELECT COUNT(*) FROM swf_events WHERE type='ChildWorkflowExecutionTimedOut' AND run_id='`+parent+`'`); told != n {
		t.Fatalf("the parent was told of %d children of %d", told, n)
	}
}

// One deadline costs the same few statements whatever else the execution
// holds: settle does not read its tasks and timers again for each.
func TestSWFSettleReadsTasksAndTimersOnce(t *testing.T) {
	statements := func(n int) int64 {
		db := newFaultDB(t)
		now := time.Unix(1700000000, 0)
		call := swfDirect(t, db.DB, &now, "")
		do := func(op string, in m) map[string]any {
			t.Helper()
			out, err := call(op, in)
			if err != nil {
				t.Fatal(op, err)
			}
			return out
		}
		do("RegisterDomain", m{"name": "d", "workflowExecutionRetentionPeriodInDays": "5"})
		do("RegisterWorkflowType", m{"domain": "d", "name": "wf", "version": "1", "defaultTaskList": m{"name": "dl"}, "defaultExecutionStartToCloseTimeout": "1000", "defaultTaskStartToCloseTimeout": "NONE", "defaultChildPolicy": "ABANDON"})
		do("StartWorkflowExecution", m{"domain": "d", "workflowId": "w", "workflowType": m{"name": "wf", "version": "1"}})
		var decisions []any
		for i := range n {
			decisions = append(decisions, swfDo("StartTimer", m{"timerId": strconv.Itoa(i), "startToFireTimeout": strconv.Itoa(i + 1)}))
		}
		token := do("PollForDecisionTask", m{"domain": "d", "taskList": m{"name": "dl"}})["taskToken"]
		do("RespondDecisionTaskCompleted", m{"taskToken": token, "decisions": decisions})
		now = now.Add(500 * time.Second)
		db.arm(1 << 62)
		defer db.disarm()
		do("CountOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 0}})
		return db.faults.seen.Load()
	}
	few, many := statements(20), statements(60)
	if each := float64(many-few) / 40; each > 5 {
		t.Fatalf("%.1f statements for each deadline (%d for 20, %d for 60)", each, few, many)
	}
}

// The queries that settle repeats find their rows through an index and need no
// sort.
func TestSWFSettleQueriesUseIndexes(t *testing.T) {
	h := swfHarness(t)
	for query, index := range map[string]string{
		swfDueExecution: "swf_due",
		swfRunTasks:     "swf_task_run",
		swfNextTaskSeq:  "swf_task_seq",
	} {
		rows, err := h.db.Query(`EXPLAIN QUERY PLAN `+query, []any{"r", "d", 5}[:strings.Count(query, "?")]...)
		if err != nil {
			t.Fatal(err)
		}
		plan := ""
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan += detail + "; "
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(plan, index) || strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s: %s", query, plan)
		}
	}
}

// Each time limit of an activity ends it at its own moment, whichever of the
// limits comes first.
func TestSWFEachActivityLimitApplies(t *testing.T) {
	limits := func(start, closing, work, beat string) m {
		return m{"scheduleToStartTimeout": start, "scheduleToCloseTimeout": closing, "startToCloseTimeout": work, "heartbeatTimeout": beat}
	}
	for name, c := range map[string]struct {
		limits  m
		started bool
		after   time.Duration
		want    string
	}{
		"waits too long":            {limits("30", "40", "40", "NONE"), false, 30, "SCHEDULE_TO_START"},
		"closes too late, waiting":  {limits("40", "30", "40", "NONE"), false, 30, "SCHEDULE_TO_CLOSE"},
		"works too long":            {limits("20", "200", "30", "40"), true, 35, "START_TO_CLOSE"},
		"closes too late, working":  {limits("20", "30", "40", "40"), true, 30, "SCHEDULE_TO_CLOSE"},
		"sends no heartbeat":        {limits("20", "200", "40", "30"), true, 35, "HEARTBEAT"},
		"starts and closes late":    {limits("30", "30", "40", "NONE"), false, 30, "SCHEDULE_TO_START"},
		"all limits while working":  {limits("20", "35", "30", "30"), true, 35, "START_TO_CLOSE"},
		"no heartbeat and closing":  {limits("20", "35", "40", "30"), true, 35, "HEARTBEAT"},
		"unlimited but for closing": {limits("NONE", "30", "NONE", "NONE"), false, 30, "SCHEDULE_TO_CLOSE"},
	} {
		t.Run(name, func(t *testing.T) {
			h := swfHarness(t)
			swfSetup(h, "5")
			run := h.swfStart("w")
			attrs := m{"activityId": "a", "activityType": m{"name": "act", "version": "1"}}
			for k, v := range c.limits {
				attrs[k] = v
			}
			h.swfTurnOn("dl", swfDo("ScheduleActivityTask", attrs))
			scheduled := h.now
			if c.started {
				h.now = h.now.Add(5 * time.Second)
				h.swfOK("PollForActivityTask", m{"domain": "d", "taskList": m{"name": "al"}})
			}
			due := scheduled.Add(c.after * time.Second)
			h.now = due.Add(-time.Millisecond)
			count := `SELECT COUNT(*) FROM swf_events WHERE type='ActivityTaskTimedOut'`
			if h.swfInfo("w", run); swfCount(t, h, count) != 0 {
				t.Fatal("the activity timed out early")
			}
			h.now = due.Add(time.Hour / 2)
			swfSame(t, h.swfTail("w", run, 2, "timeoutType"), "ActivityTaskTimedOut timeoutType="+c.want, "DecisionTaskScheduled")
			if swfCount(t, h, fmt.Sprintf(`%s AND ts_ms=%d`, count, due.UnixMilli())) != 1 {
				t.Fatal("the time-out was not recorded at the end of its limit")
			}
		})
	}
}

// Deadlines at the same moment keep one order: activities before timers, and
// each of them as they were scheduled.
func TestSWFDeadlinesAtTheSameMoment(t *testing.T) {
	h := swfHarness(t)
	swfSetup(h, "5")
	run := h.swfStart("w")
	activity := func(id string) m {
		return swfDo("ScheduleActivityTask", m{"activityId": id, "activityType": m{"name": "act", "version": "1"}, "scheduleToStartTimeout": "30"})
	}
	timer := func(id string) m { return swfDo("StartTimer", m{"timerId": id, "startToFireTimeout": "30"}) }
	h.swfTurnOn("dl", timer("z"), activity("z"), timer("a"), activity("a"))
	h.now = h.now.Add(time.Hour / 2)
	swfSame(t, h.swfTail("w", run, 9, "activityId", "timerId", "scheduledEventId"),
		`TimerStarted timerId=z`, `ActivityTaskScheduled activityId=z`, `TimerStarted timerId=a`, `ActivityTaskScheduled activityId=a`,
		`ActivityTaskTimedOut scheduledEventId=6`, `DecisionTaskScheduled`, `ActivityTaskTimedOut scheduledEventId=8`, `TimerFired timerId=z`, `TimerFired timerId=a`)
}
