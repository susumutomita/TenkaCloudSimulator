package catalog

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"
)

// A policy snapshots its target volumes at each slot with its execution role,
// keeps the newest ones, and stops in the ERROR state when the role is refused.
func TestLifecyclePolicySnapshotsTargetVolumesAndKeepsTheNewest(t *testing.T) {
	h := newHarness(t, dataLifecycleManager) // 2026-11-06 12:00 UTC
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
	target := volume(map[string]string{"backup": "daily", "owner": "a"})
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
	delete(h.policy.deny, "iam:PassRole")
	expect(t, h.rest("dlm", "PATCH", "/policies/"+id, map[string]any{"ExecutionRoleArn": dlmRole}), 200, "")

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

	age, now := dlmPolicy{id: id, rules: []dlmRule{{name: "old", age: 1, unit: "DAYS"}}}, h.now
	expired := map[string]string{dlmTagPolicy: id, dlmTagSchedule: "old", dlmTagExpires: now.Format(time.RFC3339)}
	kept := map[string]string{dlmTagPolicy: id, dlmTagSchedule: "old", dlmTagExpires: now.Add(time.Second).Format(time.RFC3339)}
	list := []EBSSnapshot{{ID: "1", VolumeID: "gone", Tags: expired}, {ID: "2", VolumeID: "gone", Tags: expired}, {ID: "3", VolumeID: "untagged", Tags: expired}, {ID: "4", VolumeID: "untagged", Tags: expired},
		{ID: "5", VolumeID: "live", Tags: expired}, {ID: "6", VolumeID: "live", Tags: kept}, {ID: "7", VolumeID: "live", Tags: expired}, {ID: "8", VolumeID: "live"}}
	if got := age.expired(list, map[string]bool{"untagged": true, "live": true}, map[string]bool{"live": true}, now); strings.Join(got, "") != "51" {
		t.Fatal("age retention", got)
	}
}
