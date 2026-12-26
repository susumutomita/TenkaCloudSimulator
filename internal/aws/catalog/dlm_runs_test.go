package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// A policy snapshots its target volumes at each slot with its execution role,
// keeps the newest ones, and stops in the ERROR state when the role is refused.
func TestLifecyclePolicySnapshotsTargetVolumesAndKeepsTheNewest(t *testing.T) {
	h := newHarness(t, dataLifecycleManager, elasticBlockStore) // 2026-11-06 12:00 UTC
	denied := ""
	h.engine.cfg.DLMRole = func(_ context.Context, _ *sql.Tx, role string) (func(string, string) bool, error) {
		if role != dlmRole {
			return nil, &DLMRefusal{"no such role"}
		}
		return func(action, _ string) bool { return action != denied }, nil
	}
	volume := func(tags map[string]string) string {
		t.Helper()
		tx, err := h.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		v, err := CreateEBSVolume(tx, h.now, EBSVolume{ID: NewEBSID("volume"), Region: "us-east-1", Zone: "us-east-1a", Type: "gp2", SizeGiB: 1, Tags: tags}, "")
		if err != nil || tx.Commit() != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	full := map[string]string{"backup": "daily", "owner": "a"}
	for i := len(full); i < EBSTagLimit; i++ {
		full[fmt.Sprint("tag", i)] = ""
	}
	target := volume(full)
	volume(map[string]string{"backup": "Daily"})
	details := dlmDetails(dlmInterval6()) // 03:00, 09:00, 15:00, 21:00
	details["Schedules"] = []any{
		map[string]any{"Name": "often", "CreateRule": dlmInterval6(), "RetainRule": map[string]any{"Count": 2}, "CopyTags": true},
		map[string]any{"Name": "night", "CreateRule": map[string]any{"CronExpression": "cron(0 21 * * ? *)"}, "RetainRule": map[string]any{"Count": 3}, "TagsToAdd": []any{map[string]any{"Key": "tier", "Value": "night"}}},
	}
	h.policy.deny["iam:PassRole"] = true
	created := dlmCreate(h, details, "ENABLED")
	expect(t, created, 200, "")
	id := str(created.body["PolicyId"])
	if view, err := dlmEvaluate(h, "us-east-1", id, 1); err != nil || view.Executes || !strings.Contains(view.NotExecuted, "iam:PassRole") {
		t.Fatalf("a role nobody passed is used: %+v %v", view, err)
	}
	status := func(id, want string) {
		t.Helper()
		policy := h.rest("dlm", "GET", "/policies/"+id, nil).body["Policy"].(map[string]any)
		if got := str(policy["StatusMessage"]); policy["State"] != "ENABLED" || (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Fatalf("want StatusMessage %q: %v", want, policy)
		}
	}
	role := func(arn string, passed bool, want string) {
		t.Helper()
		h.policy.deny["iam:PassRole"] = !passed
		expect(t, h.rest("dlm", "PATCH", "/policies/"+id, map[string]any{"ExecutionRoleArn": arn}), 200, "")
		status(id, want)
	}
	status(id, "iam:PassRole")
	role(dlmRole, false, "iam:PassRole")
	role(dlmRole, true, "")
	role(dlmRole+"2", false, "iam:PassRole")
	role(dlmRole, false, "iam:PassRole") // The passed role was replaced.
	role(dlmRole, true, "")
	role(dlmRole, false, "") // It runs with this role already.
	delete(h.policy.deny, "iam:PassRole")
	for want, change := range map[string]func(d, first, second map[string]any){
		"TargetTags":     func(d, _, _ map[string]any) { delete(d, "TargetTags") },
		"RetainRule":     func(_, _, s map[string]any) { delete(s, "RetainRule") },
		"same Name":      func(_, f, s map[string]any) { s["Name"] = f["Name"] },
		"both have none": func(_, f, s map[string]any) { delete(f, "Name"); delete(s, "Name") },
		"retention type": func(_, _, s map[string]any) { s["RetainRule"] = map[string]any{"Interval": 1, "IntervalUnit": "DAYS"} },
		"no AMI":         func(d, _, _ map[string]any) { d["PolicyType"] = "IMAGE_MANAGEMENT" },
	} {
		d := dlmDetails(dlmInterval6())
		first := d["Schedules"].([]any)[0].(map[string]any)
		second := maps.Clone(first)
		second["Name"] = "second"
		d["Schedules"] = []any{first, second}
		change(d, first, second)
		never := dlmCreate(h, d, "ENABLED")
		expect(t, never, 200, "")
		status(str(never.body["PolicyId"]), want)
		if _, err := h.db.Exec("DELETE FROM aws_dlm_slots WHERE policy LIKE '%'||?", str(never.body["PolicyId"])); err != nil || h.engine.dlmAdopt() != nil {
			t.Fatal("a policy stored before is not adopted", err)
		}
		status(str(never.body["PolicyId"]), want)
		// An unreadable policy neither stops the start nor keeps others from it.
		for _, statement := range []string{
			"UPDATE aws_catalog_resources SET document='{' WHERE arn LIKE '%'||?",
			"DELETE FROM aws_dlm_slots WHERE policy LIKE '%'||?",
			"DELETE FROM aws_catalog_resources WHERE arn LIKE '%'||?",
		} {
			if err := errors.Join(h.engine.dlmAdopt(), exactlyOne(h.db.Exec(statement, str(never.body["PolicyId"])))); err != nil {
				t.Fatal(statement, err)
			}
		}
	}

	worker := &lifecycleWorker{e: h.engine}
	schedules := func(at string) string {
		t.Helper()
		if at != "" {
			h.now, _ = time.Parse(time.RFC3339, at)
		}
		worker.runDue(t.Context())
		worker.runDue(t.Context()) // A slot runs once.
		snapshots, err := EBSSnapshots(h.db, "us-east-1", h.now)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, s := range snapshots {
			if s.VolumeID != target || s.Tags[dlmTagPolicy] != id || s.Tags["owner"] != "a" || (s.Tags["tier"] == "night") != (s.Tags[dlmTagSchedule] == "night") {
				t.Fatalf("snapshot %+v", s)
			}
			names = append(names, s.Started.Format("15")+s.Tags[dlmTagSchedule])
		}
		return strings.Join(names, " ")
	}
	for _, step := range [][2]string{{"", ""}, {"2026-11-06T15:00:01Z", "15often"}, {"2026-11-06T21:00:00Z", "15often 21night"},
		{"2026-11-07T03:59:00Z", "15often 21night 03often"}, {"2026-11-07T09:00:00Z", "21night 03often 09often"},
		{"2026-11-07T17:30:00Z", "21night 03often 09often"}} { // The hour of 15:00 has passed.
		if got := schedules(step[0]); got != step[1] {
			t.Fatalf("%s: want %q, got %q", step[0], step[1], got)
		}
	}
	denied = "ec2:DeleteSnapshot"
	if got := schedules("2026-11-08T03:00:00Z"); got != "21night 03often 09often 03often" {
		t.Fatal("refused deletion", got)
	}
	view, err := dlmEvaluate(h, "us-east-1", id, 1)
	if err != nil || view.State != "ERROR" || view.Runs[0].Status != "FAILED" || view.Runs[0].Created != 1 || !strings.Contains(view.Runs[0].Detail, denied) ||
		!slices.ContainsFunc(view.Runs, func(r DLMRun) bool { return r.Status == "SKIPPED" && r.Slot == "2026-11-07T15:00:00Z" }) {
		t.Fatalf("%+v %v", view, err)
	}
	denied = ""
	if got := schedules("2026-11-08T09:00:00Z"); got != "21night 03often 09often 03often" {
		t.Fatal("a policy in the ERROR state runs", got)
	}
	expect(t, h.rest("dlm", "PATCH", "/policies/"+id, map[string]any{"State": "ENABLED"}), 200, "")
	if got := schedules("2026-11-08T15:00:00Z"); got != "21night 03often 15often" {
		t.Fatal("enabled again", got)
	}

	// The snapshot of the night has the 50 tags of its volume and two more.
	snapshots, err := EBSSnapshots(h.db, "us-east-1", h.now)
	if err != nil || ebsOwnTags(snapshots[0].Tags) != EBSTagLimit+2 {
		t.Fatal("copied tags", snapshots, err)
	}
	tag := func(change func(map[string]string)) error {
		tx, err := h.db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		return ChangeEBSTags(tx, "snapshot", "us-east-1", snapshots[0].ID, h.now, change)
	}
	if err := tag(func(tags map[string]string) { delete(tags, "owner") }); err != nil {
		t.Fatal("a tag above the limit cannot be deleted", err)
	}
	var refused *EBSFailure
	if err := tag(func(tags map[string]string) { tags["new"] = "" }); !errors.As(err, &refused) || refused.Code != "TagLimitExceeded" {
		t.Fatal("a tag above the limit is added", err)
	}
	for _, encrypted := range []bool{false, true} {
		expect(t, h.rest("ebs", "POST", "/snapshots", map[string]any{"VolumeSize": 1, "ParentSnapshotId": snapshots[0].ID, "Encrypted": encrypted}), 400, "ValidationException")
	}
	expect(t, h.rest("ebs", "POST", "/snapshots", map[string]any{"VolumeSize": 1, "Encrypted": false}), 201, "")

	age, now := dlmPolicy{id: id, rules: []dlmRule{{name: "old", age: 1, unit: "DAYS"}}}, h.now
	expired := map[string]string{dlmTagPolicy: id, dlmTagSchedule: "old", dlmTagExpires: now.Format(time.RFC3339)}
	kept := map[string]string{dlmTagPolicy: id, dlmTagSchedule: "old", dlmTagExpires: now.Add(time.Second).Format(time.RFC3339)}
	list := []EBSSnapshot{{ID: "0", VolumeID: "gone", Tags: expired, Released: true}, {ID: "1", VolumeID: "gone", Tags: expired}, {ID: "2", VolumeID: "gone", Tags: expired}, {ID: "3", VolumeID: "untagged", Tags: expired}, {ID: "4", VolumeID: "untagged", Tags: expired},
		{ID: "5", VolumeID: "live", Tags: expired}, {ID: "6", VolumeID: "live", Tags: kept}, {ID: "7", VolumeID: "live", Tags: expired}, {ID: "8", VolumeID: "live"}}
	if got := age.expired(list, map[string]bool{"untagged": true, "live": true}, map[string]bool{"live": true}, now); strings.Join(got, "") != "51" {
		t.Fatal("age retention", got)
	}
}
