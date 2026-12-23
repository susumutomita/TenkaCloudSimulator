package catalog

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"
)

// swfHistories digests every stored event and execution of the domain, except
// the generated run IDs, which it replaces by the order in which they appear.
func swfHistories(t *testing.T, h *harness) string {
	t.Helper()
	rows, err := h.db.Query(`SELECT e.workflow_id||'/'||e.status||'/'||e.close_status||'/'||e.close_ms||'/'||e.deadline_ms||'/'||v.event_id||'/'||v.ts_ms||'/'||v.type||'/'||v.attrs
		FROM swf_events v JOIN swf_executions e USING(region, domain, run_id) ORDER BY e.workflow_id, v.event_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	sum, n := sha256.New(), 0
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(sum, line)
		n++
	}
	return fmt.Sprintf("%d events %x", n, sum.Sum(nil)[:8])
}

func swfScale(t *testing.T, small int) int {
	if n, _ := strconv.Atoi(os.Getenv("SWF_SCALE")); n > 0 {
		return n
	}
	return small
}

func TestSWFManyDeadlinesOfOneExecution(t *testing.T) {
	n := swfScale(t, 200)
	h := swfHarness(t)
	swfSetup(h, "5")
	run := h.swfStart("w")
	started := h.now
	for i := 0; i < n; i += 50 {
		var decisions []any
		for j := i; j < i+50 && j < n; j++ {
			id := fmt.Sprintf("%04d", j)
			decisions = append(decisions, swfDo("StartTimer", m{"timerId": id, "startToFireTimeout": strconv.Itoa(100 + j%300)}),
				swfDo("ScheduleActivityTask", m{"activityId": id, "activityType": m{"name": "act", "version": "1"}, "scheduleToStartTimeout": strconv.Itoa(100 + j%500)}))
		}
		h.swfTurnOn("dl", decisions...)
		h.swfOK("SignalWorkflowExecution", m{"domain": "d", "workflowId": "w", "signalName": "s"})
	}
	h.now = started.Add(1000 * time.Second)
	begin := time.Now()
	h.swfOK("CountOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 0}})
	t.Logf("%d timers and %d activities: %s, %s", n, n, time.Since(begin).Round(time.Millisecond), swfHistories(t, h))
	if fired, late := swfCount(t, h, `SELECT COUNT(*) FROM swf_events WHERE type='TimerFired'`), swfCount(t, h, `SELECT COUNT(*) FROM swf_events WHERE type='ActivityTaskTimedOut'`); fired != n || late != n {
		t.Fatalf("%d timers fired and %d activities timed out", fired, late)
	}
	if swfCount(t, h, `SELECT COUNT(*) FROM swf_events a JOIN swf_events b ON a.run_id=b.run_id AND b.event_id=a.event_id+1 WHERE b.ts_ms<a.ts_ms`) != 0 {
		t.Fatal("the history is out of time order")
	}
	if left := swfCount(t, h, `SELECT (SELECT COUNT(*) FROM swf_timers)+(SELECT COUNT(*) FROM swf_tasks WHERE kind='activity')`); left != 0 {
		t.Fatalf("%d rows left of %s", left, run)
	}
}

func TestSWFManyExecutionsTimeOut(t *testing.T) {
	n := swfScale(t, 300)
	h := swfHarness(t)
	swfSetup(h, "5")
	swfKinds(h, "TERMINATE", "p", "c")
	parent := h.swfStartKind("p")
	started := h.now
	h.swfTurnOn("p", swfChild("c", m{"executionStartToCloseTimeout": "500"}))
	child := h.runOf("c")
	// Copies of the child, with its first events, task and link to the parent.
	inject(t, h.db, fmt.Sprintf(`CREATE TEMP TABLE nums AS WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<%d) SELECT i FROM c;
		INSERT INTO swf_executions SELECT region,domain,run_id||'-'||i,workflow_id||printf('%%05d',i),type_name,type_version,status,close_status,start_ms,close_ms,tags,config,cancel_requested,last_activity_ms,context,next_event,pending,deadline_ms FROM swf_executions, nums WHERE run_id='%[2]s';
		INSERT INTO swf_events SELECT region,domain,run_id||'-'||i,event_id,ts_ms,type,attr_key,attrs FROM swf_events, nums WHERE run_id='%[2]s';
		INSERT INTO swf_children SELECT region,domain,run_id||'-'||i,parent_workflow_id,parent_run_id,initiated_event,started_event FROM swf_children, nums WHERE run_id='%[2]s';`, n-1, child))
	h.now = started.Add(600 * time.Second)
	begin := time.Now()
	h.swfOK("CountOpenWorkflowExecutions", m{"domain": "d", "startTimeFilter": m{"oldestDate": 0}})
	t.Logf("%d children: %s", n, time.Since(begin).Round(time.Millisecond))
	if closed := swfCount(t, h, `SELECT COUNT(*) FROM swf_executions WHERE close_status='TIMED_OUT'`); closed != n {
		t.Fatalf("%d executions of %d timed out", closed, n)
	}
	if told := swfCount(t, h, `SELECT COUNT(*) FROM swf_events WHERE type='ChildWorkflowExecutionTimedOut' AND run_id='`+parent+`'`); told != n {
		t.Fatalf("the parent was told of %d children of %d", told, n)
	}
}
