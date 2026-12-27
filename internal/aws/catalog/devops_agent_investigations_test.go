package catalog

import (
	"context"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cloudwatchmetrics"
)

func TestDevOpsAgentInvestigationRollback(t *testing.T) {
	d := newDevOpsAgent(t)
	metrics, err := cloudwatchmetrics.NewStore(d.db)
	if err != nil {
		t.Fatal(err)
	}
	alarm := url.Values{"Action": {"PutMetricAlarm"}, "Version": {"2010-08-01"}, "AlarmName": {"latency"}, "Namespace": {"Training"}, "MetricName": {"Time"}, "Unit": {"Count"}, "Statistic": {"Average"}, "Period": {"60"}, "EvaluationPeriods": {"1"}, "Threshold": {"4"}, "ComparisonOperator": {"GreaterThanThreshold"}}
	req := httptest.NewRequest("POST", "/", strings.NewReader(alarm.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	metrics.ServeQuery(w, req, "us-east-1", func(string, string) (bool, error) { return true, nil })
	if w.Code != 200 {
		t.Fatal(w.Body)
	}
	space := d.space("ops")
	path := "/backlog/agent-space/" + space + "/tasks"
	const source = "arn:aws:cloudwatch:us-east-1:000000000000:alarm:latency"
	body := daIn{"title": "Check latency", "description": "Investigate " + source, "taskType": "INVESTIGATION", "priority": "HIGH", "clientToken": "source-check"}
	empty := func() {
		t.Helper()
		for _, table := range []string{"aws_devops_investigations", "aws_catalog_resources WHERE kind='backlogTask'", "aws_catalog_idempotency WHERE operation='CreateBacklogTask'"} {
			if d.count(table) != 0 {
				t.Fatalf("unexpected rows in %s", table)
			}
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	for _, ctx := range []context.Context{canceled, expired} {
		d.ctx = ctx
		if out := d.rest(daModel, "POST", path, body); out.status/100 == 2 {
			t.Fatalf("canceled request committed %+v", out)
		}
		d.ctx = nil
		empty()
	}
	// The observation exists inside the transaction by the time the task is
	// inserted. Fail that insert and verify the same token remains usable.
	if _, err := d.db.Exec(`CREATE TRIGGER fail_task BEFORE INSERT ON aws_catalog_resources
 WHEN NEW.kind='backlogTask' AND EXISTS(SELECT 1 FROM aws_devops_investigations WHERE task=NEW.arn)
 BEGIN SELECT RAISE(ABORT,'write interrupted'); END`); err != nil {
		t.Fatal(err)
	}
	if out := d.rest(daModel, "POST", path, body); out.status != 500 {
		t.Fatalf("interrupted write: %d %s", out.status, out.raw)
	}
	empty()
	if _, err := d.db.Exec("DROP TRIGGER fail_task"); err != nil {
		t.Fatal(err)
	}
	task := d.ok("POST", path, body)["task"].(daIn)
	if task["status"] != "COMPLETED" || task["executionId"] == nil {
		t.Fatal(task)
	}
	journal := "/journal/agent-space/" + space + "/journalRecords"
	read := daIn{"executionId": task["executionId"]}
	permission := "cloudwatch:DescribeAlarms " + source
	d.policy.deny[permission] = true
	d.refused(403, "AccessDeniedException", "POST", path, body)
	d.refused(403, "AccessDeniedException", "POST", journal, read)
	delete(d.policy.deny, permission)
	records := d.ok("POST", journal, read)["records"].([]any)
	if len(records) != 2 || lookupPath(records[0].(daIn), "content.state") != "INSUFFICIENT_DATA" {
		t.Fatal(records)
	}
	d.ok("DELETE", "/v1/agentspaces/"+space, nil)
	if d.count("aws_devops_investigations") != 0 {
		t.Fatal("orphaned journal")
	}
}
