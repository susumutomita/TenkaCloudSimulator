package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const dlmRole = "arn:aws:iam::000000000000:role/AWSDataLifecycleManagerDefaultRole"

func dlmDetails(create map[string]any) map[string]any {
	return map[string]any{"PolicyType": "EBS_SNAPSHOT_MANAGEMENT", "ResourceTypes": []any{"VOLUME"},
		"TargetTags": []any{map[string]any{"Key": "backup", "Value": "daily"}},
		"Schedules":  []any{map[string]any{"Name": "daily", "CreateRule": create, "RetainRule": map[string]any{"Count": int64(7)}}}}
}

func dlmInterval6() map[string]any {
	return map[string]any{"Interval": int64(6), "IntervalUnit": "HOURS", "Times": []any{"03:00"}}
}

func dlmCreate(h *harness, details any, state string) reply {
	return h.rest("dlm", "POST", "/policies", map[string]any{"ExecutionRoleArn": dlmRole, "Description": "schedule", "State": state, "PolicyDetails": details})
}

func dlmPolicyCount(h *harness) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM aws_catalog_resources WHERE service='dlm'").Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func dlmEvaluate(h *harness, region, id string, count int) (DLMScheduleEvaluation, error) {
	return h.engine.DLMScheduleEvaluation(context.Background(), "simulator-admin", region, id, count)
}

func times(v DLMScheduleView) string { return strings.Join(v.Occurrences, " ") }

func TestDLMRefusesPolicyDetailsTheSimulatorWouldIgnore(t *testing.T) {
	h := newHarness(t, dataLifecycleManager)
	mutate := func(f func(d, schedule, create map[string]any)) map[string]any {
		create := dlmInterval6()
		d := dlmDetails(create)
		schedule := d["Schedules"].([]any)[0].(map[string]any)
		f(d, schedule, create)
		return d
	}
	cases := map[string]map[string]any{
		"parameters":          mutate(func(d, _, _ map[string]any) { d["Parameters"] = map[string]any{"ExcludeBootVolume": true} }),
		"event policy":        mutate(func(d, _, _ map[string]any) { d["PolicyType"] = "EVENT_BASED_POLICY" }),
		"outpost location":    mutate(func(d, _, _ map[string]any) { d["ResourceLocations"] = []any{"OUTPOST"} }),
		"simplified language": mutate(func(d, _, _ map[string]any) { d["PolicyLanguage"] = "SIMPLIFIED" }),
		"zero retain count":   mutate(func(_, s, _ map[string]any) { s["RetainRule"] = map[string]any{"Count": 0} }),
		"tags to add": mutate(func(d, s, _ map[string]any) {
			d["PolicyType"], s["TagsToAdd"] = "IMAGE_MANAGEMENT", []any{map[string]any{"Key": "a", "Value": "b"}}
		}),
		"copy tags":         mutate(func(d, s, _ map[string]any) { d["ResourceTypes"], s["CopyTags"] = []any{"INSTANCE"}, true }),
		"cross region copy": mutate(func(_, s, _ map[string]any) { s["CrossRegionCopyRules"] = []any{} }),
		"fast restore": mutate(func(_, s, _ map[string]any) {
			s["FastRestoreRule"] = map[string]any{"AvailabilityZones": []any{"us-east-1a"}, "Count": 1}
		}),
		"share rules":      mutate(func(_, s, _ map[string]any) { s["ShareRules"] = []any{} }),
		"scripts":          mutate(func(_, _, c map[string]any) { c["Scripts"] = []any{} }),
		"local zone":       mutate(func(_, _, c map[string]any) { c["Location"] = "LOCAL_ZONE" }),
		"no schedules":     mutate(func(d, _, _ map[string]any) { delete(d, "Schedules") }),
		"no create rule":   mutate(func(_, s, _ map[string]any) { delete(s, "CreateRule") }),
		"no times":         mutate(func(_, _, c map[string]any) { delete(c, "Times") }),
		"unsupported step": mutate(func(_, _, c map[string]any) { c["Interval"] = 5 }),
		"times with cron": mutate(func(_, _, c map[string]any) {
			c["CronExpression"] = "cron(0 18 ? * MON-FRI *)"
			delete(c, "Interval")
			delete(c, "IntervalUnit")
		}),
		"cron and interval": mutate(func(_, _, c map[string]any) { c["CronExpression"] = "cron(0 18 ? * MON-FRI *)" }),
		"both retain forms": mutate(func(_, s, _ map[string]any) {
			s["RetainRule"] = map[string]any{"Count": 3, "Interval": 1, "IntervalUnit": "DAYS"}
		}),
		"retain without unit": mutate(func(_, s, _ map[string]any) { s["RetainRule"] = map[string]any{"Interval": 3} }),
		"zero retain interval": mutate(func(_, s, _ map[string]any) {
			s["RetainRule"] = map[string]any{"Interval": 0, "IntervalUnit": "DAYS"}
		}),
	}
	for _, expression := range []string{"cron(0/1 12 * * ? *)", "cron(+0 12 * * ? *)", "cron(*/60 12 * * ? *)", "cron(0/30 * * * ? *)", "cron(0 18 * * * *)", "cron(0 18 ? * MON-FRI#2 *)", "cron(0 18 L * ? *)", "cron(0 18 ? * FRI-MON *)", "cron(0 25 * * ? *)", "cron(0 18 ? * * *"} {
		cases[expression] = mutate(func(_, _, c map[string]any) {
			c["CronExpression"] = expression
			delete(c, "Interval")
			delete(c, "IntervalUnit")
			delete(c, "Times")
		})
	}
	// Each refusal must come from the simulator's own guard, which names the
	// member, and not from the generic shape decoder.
	named := map[string]string{"parameters": "Parameters", "tags to add": "TagsToAdd", "copy tags": "CopyTags",
		"cross region copy": "CrossRegionCopyRules", "fast restore": "FastRestoreRule", "share rules": "ShareRules", "scripts": "Scripts",
		"local zone": "Location", "simplified language": "SIMPLIFIED", "zero retain count": "Count must be at least 1", "event policy": "EVENT_BASED_POLICY",
		"zero retain interval": "Interval must be at least 1"}
	for name, details := range cases {
		r := dlmCreate(h, details, "ENABLED")
		if r.status != 400 || r.code() != "InvalidRequestException" {
			t.Errorf("%s: want InvalidRequestException, got %d %s", name, r.status, r.raw)
		}
		if want := named[name]; want != "" && !strings.Contains(r.raw, want) {
			t.Errorf("%s: refused by something other than the simulator guard: %s", name, r.raw)
		}
	}
	custom := dlmDetails(dlmInterval6())
	custom["PolicyLanguage"] = "STANDARD"
	stored := dlmCreate(h, custom, "ENABLED")
	expect(t, stored, 200, "")
	expect(t, h.rest("dlm", "DELETE", "/policies/"+str(stored.body["PolicyId"]), nil), 200, "")
	if n := dlmPolicyCount(h); n != 0 {
		t.Fatalf("refused calls stored %d rows", n)
	}
	expect(t, h.rest("dlm", "POST", "/policies", map[string]any{"ExecutionRoleArn": dlmRole, "Description": "d", "State": "ENABLED", "PolicyDetails": map[string]any{}}), 400, "InvalidRequestException")
}

func TestDLMUpdateValidatesAndRefusalChangesNothing(t *testing.T) {
	h := newHarness(t, dataLifecycleManager)
	created := dlmCreate(h, dlmDetails(dlmInterval6()), "ENABLED")
	expect(t, created, 200, "")
	id := str(created.body["PolicyId"])
	before := h.rest("dlm", "GET", "/policies/"+id, nil).raw
	bad := dlmDetails(dlmInterval6())
	bad["Parameters"] = map[string]any{"NoReboot": true}
	expect(t, h.rest("dlm", "PATCH", "/policies/"+id, map[string]any{"PolicyDetails": bad, "State": "DISABLED"}), 400, "InvalidRequestException")
	if after := h.rest("dlm", "GET", "/policies/"+id, nil).raw; after != before {
		t.Fatalf("refused update changed the policy:\n%s\n%s", before, after)
	}
	good := dlmDetails(map[string]any{"CronExpression": "cron(30 18 ? * MON-FRI *)"})
	expect(t, h.rest("dlm", "PATCH", "/policies/"+id, map[string]any{"PolicyDetails": good}), 200, "")
	view, err := dlmEvaluate(h, "us-east-1", id, 1)
	if err != nil || view.Schedules[0].Kind != "cron" {
		t.Fatalf("%+v %v", view, err)
	}
	expect(t, h.rest("dlm", "PATCH", "/policies/"+id, map[string]any{"State": "DISABLED"}), 200, "")
}

func TestDLMUpdateCannotChangePolicyTypeOrResourceType(t *testing.T) {
	h := newHarness(t, dataLifecycleManager)
	id := str(dlmCreate(h, dlmDetails(dlmInterval6()), "ENABLED").body["PolicyId"])
	before := h.rest("dlm", "GET", "/policies/"+id, nil).raw
	image := dlmDetails(dlmInterval6())
	image["PolicyType"] = "IMAGE_MANAGEMENT"
	image["ResourceTypes"] = []any{"INSTANCE"}
	instance := dlmDetails(dlmInterval6())
	instance["ResourceTypes"] = []any{"INSTANCE"}
	omitted := dlmDetails(dlmInterval6())
	delete(omitted, "ResourceTypes")
	for name, details := range map[string]map[string]any{"both": image, "resource type": instance, "omitted resource type": omitted} {
		r := h.rest("dlm", "PATCH", "/policies/"+id, map[string]any{"PolicyDetails": details})
		if r.status != 400 || !strings.Contains(r.raw, "cannot update the policy type or the resource type") {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if after := h.rest("dlm", "GET", "/policies/"+id, nil).raw; after != before {
		t.Fatalf("a refused update changed the policy:\n%s\n%s", before, after)
	}
	same := dlmDetails(map[string]any{"CronExpression": "cron(30 18 ? * MON-FRI *)"})
	expect(t, h.rest("dlm", "PATCH", "/policies/"+id, map[string]any{"PolicyDetails": same}), 200, "")
	typed := dlmDetails(dlmInterval6())
	typed["PolicyType"] = "IMAGE_MANAGEMENT"
	typed["ResourceTypes"] = []any{"INSTANCE"}
	imageID := str(dlmCreate(h, typed, "ENABLED").body["PolicyId"])
	dropped := dlmDetails(dlmInterval6())
	dropped["ResourceTypes"] = []any{"INSTANCE"}
	expect(t, h.rest("dlm", "PATCH", "/policies/"+imageID, map[string]any{"PolicyDetails": dropped}), 400, "InvalidRequestException")
}

func TestDLMCronStepsAndHorizon(t *testing.T) {
	h := newHarness(t, dataLifecycleManager) // 2026-11-06 12:00 UTC
	id := str(dlmCreate(h, dlmDetails(map[string]any{"CronExpression": "cron(0 5/1 * * ? *)"}), "ENABLED").body["PolicyId"])
	view, err := dlmEvaluate(h, "us-east-1", id, 3)
	if err != nil || times(view.Schedules[0]) != "2026-11-06T13:00:00Z 2026-11-06T14:00:00Z 2026-11-06T15:00:00Z" {
		t.Fatalf("5/1 must run every hour from 05:00: %+v %v", view, err)
	}
	if view.Schedules[0].HorizonReached || view.Schedules[0].WindowMinutes != 0 {
		t.Fatalf("%+v", view.Schedules[0])
	}
	leapID := str(dlmCreate(h, dlmDetails(map[string]any{"CronExpression": "cron(0 0 29 FEB ? *)"}), "ENABLED").body["PolicyId"])
	view, _ = dlmEvaluate(h, "us-east-1", leapID, 3)
	if got := view.Schedules[0]; len(got.Occurrences) != 1 || !got.HorizonReached || view.SearchedUntil != "2031-11-10T00:00:00Z" {
		t.Fatalf("a short list must say the horizon was reached: %+v until %s", got, view.SearchedUntil)
	}
	intervalID := str(dlmCreate(h, dlmDetails(dlmInterval6()), "ENABLED").body["PolicyId"])
	view, _ = dlmEvaluate(h, "us-east-1", intervalID, 2)
	if got := view.Schedules[0]; got.WindowMinutes != 60 || got.HorizonReached {
		t.Fatalf("%+v", got)
	}
}

func TestDLMSearchedUntilIsTheEndOfTheSearchedDays(t *testing.T) {
	h := newHarness(t, dataLifecycleManager) // 2026-11-06 12:00 UTC
	// The search covers 1830 whole UTC days from 2026-11-06T00:00Z, so its
	// last searched day is 2031-11-09 and it ends at 2031-11-10T00:00Z.
	lastDay := str(dlmCreate(h, dlmDetails(map[string]any{"CronExpression": "cron(0 23 9 NOV ? 2031)"}), "ENABLED").body["PolicyId"])
	view, err := dlmEvaluate(h, "us-east-1", lastDay, 2)
	if err != nil || times(view.Schedules[0]) != "2031-11-09T23:00:00Z" || !view.Schedules[0].HorizonReached {
		t.Fatalf("the last searched day must be listed: %+v %v", view, err)
	}
	beyond := str(dlmCreate(h, dlmDetails(map[string]any{"CronExpression": "cron(0 6 10 NOV ? 2031)"}), "ENABLED").body["PolicyId"])
	view, err = dlmEvaluate(h, "us-east-1", beyond, 2)
	if err != nil || len(view.Schedules[0].Occurrences) != 0 || !view.Schedules[0].HorizonReached {
		t.Fatalf("a slot after the searched days must not be listed: %+v %v", view, err)
	}
	// horizonReached claims no slot lies before searchedUntil, so the bound
	// must not pass the unsearched 2031-11-10T06:00Z slot.
	if view.SearchedUntil != "2031-11-10T00:00:00Z" {
		t.Fatalf("searchedUntil %s is not the end of the searched days", view.SearchedUntil)
	}
}

func TestDLMEvaluatesIntervalAndCronAgainstTheEngineClock(t *testing.T) {
	h := newHarness(t, dataLifecycleManager) // 2026-11-06 12:00 UTC, a Friday
	details := dlmDetails(dlmInterval6())
	details["Schedules"] = append(details["Schedules"].([]any),
		map[string]any{"Name": "weekdays", "CreateRule": map[string]any{"CronExpression": "cron(30 18 ? * MON-FRI *)"}},
		map[string]any{"Name": "monthly", "CreateRule": map[string]any{"CronExpression": "cron(0 0 1 JAN,JUL ? *)"}})
	created := dlmCreate(h, details, "ENABLED")
	expect(t, created, 200, "")
	id := str(created.body["PolicyId"])
	view, err := dlmEvaluate(h, "us-east-1", id, 5)
	if err != nil {
		t.Fatal(err)
	}
	if view.Executes || view.State != "ENABLED" || view.EvaluatedAt != "2026-11-06T12:00:00Z" || len(view.Schedules) != 3 {
		t.Fatalf("%+v", view)
	}
	want := []string{
		"2026-11-06T15:00:00Z 2026-11-06T21:00:00Z 2026-11-07T03:00:00Z 2026-11-07T09:00:00Z 2026-11-07T15:00:00Z",
		"2026-11-06T18:30:00Z 2026-11-09T18:30:00Z 2026-11-10T18:30:00Z 2026-11-11T18:30:00Z 2026-11-12T18:30:00Z",
		"2027-01-01T00:00:00Z 2027-07-01T00:00:00Z 2028-01-01T00:00:00Z 2028-07-01T00:00:00Z 2029-01-01T00:00:00Z",
	}
	for i, schedule := range view.Schedules {
		if times(schedule) != want[i] {
			t.Errorf("schedule %d %s: got %s", i, schedule.Name, times(schedule))
		}
	}
	// The same read later answers from the new clock: nothing is stored.
	h.now = time.Date(2026, 11, 6, 15, 0, 0, 0, time.UTC)
	view, _ = dlmEvaluate(h, "us-east-1", id, 1)
	if got := times(view.Schedules[0]); got != "2026-11-06T21:00:00Z" {
		t.Fatalf("an occurrence at the clock is not strictly after it: %s", got)
	}
	if view.Schedules[1].Occurrences[0] != "2026-11-06T18:30:00Z" {
		t.Fatalf("%+v", view.Schedules[1])
	}
	// Bounded count and a cron expression with no occurrence in the horizon.
	view, _ = dlmEvaluate(h, "us-east-1", id, 24)
	if len(view.Schedules[0].Occurrences) != 24 {
		t.Fatal(len(view.Schedules[0].Occurrences))
	}
	past := dlmDetails(map[string]any{"CronExpression": "cron(0 0 ? * MON 1999)"})
	pastID := str(dlmCreate(h, past, "ENABLED").body["PolicyId"])
	view, err = dlmEvaluate(h, "us-east-1", pastID, 3)
	if err != nil || len(view.Schedules[0].Occurrences) != 0 {
		t.Fatalf("%+v %v", view, err)
	}
}

func TestDLMDisabledPolicyHasNoDueRunAndEnablingStartsEvaluation(t *testing.T) {
	h := newHarness(t, dataLifecycleManager)
	id := str(dlmCreate(h, dlmDetails(dlmInterval6()), "DISABLED").body["PolicyId"])
	view, err := dlmEvaluate(h, "us-east-1", id, 3)
	if err != nil || view.State != "DISABLED" || len(view.Schedules) != 0 {
		t.Fatalf("%+v %v", view, err)
	}
	expect(t, h.rest("dlm", "PATCH", "/policies/"+id, map[string]any{"State": "ENABLED"}), 200, "")
	if view, _ = dlmEvaluate(h, "us-east-1", id, 3); len(view.Schedules) != 1 || len(view.Schedules[0].Occurrences) != 3 {
		t.Fatalf("%+v", view)
	}
}

func TestDLMEvaluationAuthorizationRegionsAndInputs(t *testing.T) {
	h := newHarness(t, dataLifecycleManager)
	id := str(dlmCreate(h, dlmDetails(dlmInterval6()), "ENABLED").body["PolicyId"])
	missing := "policy-0123456789abcdef0"
	if _, err := dlmEvaluate(h, "ap-northeast-1", id, 1); !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("a policy of another Region must not be readable: %v", err)
	}
	if _, err := dlmEvaluate(h, "us-east-1", missing, 1); !strings.Contains(err.Error(), "does not exist") {
		t.Fatal(err)
	}
	for _, c := range []struct {
		region, id string
		count      int
	}{{"eu-west-9", id, 1}, {"us-east-1", "policy-XYZ", 1}, {"us-east-1", id, 0}, {"us-east-1", id, 25}} {
		if _, err := dlmEvaluate(h, c.region, c.id, c.count); err == nil || !strings.Contains(err.Error(), "Supply") {
			t.Errorf("%+v: %v", c, err)
		}
	}
	h.policy.calls = nil
	h.policy.deny["dlm:GetLifecyclePolicy"] = true
	for _, target := range []string{id, missing} {
		if _, err := dlmEvaluate(h, "us-east-1", target, 1); err == nil || !strings.Contains(err.Error(), "denied") {
			t.Fatalf("denied caller learned about %s: %v", target, err)
		}
	}
	if len(h.policy.calls) != 2 || !strings.HasSuffix(h.policy.calls[0], "dlm:GetLifecyclePolicy arn:aws:dlm:us-east-1:000000000000:policy/"+id) {
		t.Fatalf("%v", h.policy.calls)
	}
	delete(h.policy.deny, "dlm:GetLifecyclePolicy")
	h.policy.deny["dlm:GetLifecyclePolicy arn:aws:dlm:us-east-1:000000000000:policy/"+id] = true
	if _, err := dlmEvaluate(h, "us-east-1", id, 1); err == nil {
		t.Fatal("a resource-specific deny must apply")
	}
}

func TestDLMDeleteLeavesNothingBehindAndRowsFromBeforeAreReported(t *testing.T) {
	h := newHarness(t, dataLifecycleManager)
	keep := str(dlmCreate(h, dlmDetails(dlmInterval6()), "ENABLED").body["PolicyId"])
	drop := str(dlmCreate(h, dlmDetails(map[string]any{"CronExpression": "cron(0 6 * * ? *)"}), "ENABLED").body["PolicyId"])
	arn := "arn:aws:dlm:us-east-1:000000000000:policy/" + drop
	expect(t, h.rest("dlm", "POST", "/tags/"+strings.ReplaceAll(arn, "/", "%2F"), map[string]any{"Tags": map[string]any{"k": "v"}}), 200, "")
	expect(t, h.rest("dlm", "DELETE", "/policies/"+drop, nil), 200, "")
	if _, err := dlmEvaluate(h, "us-east-1", drop, 1); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatal(err)
	}
	if n := dlmPolicyCount(h); n != 1 {
		t.Fatalf("%d rows remain for one policy", n)
	}
	if view, err := dlmEvaluate(h, "us-east-1", keep, 1); err != nil || len(view.Schedules) != 1 {
		t.Fatalf("the other policy was disturbed: %+v %v", view, err)
	}
	// A row accepted by the previous version, with no schedule, is reported.
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.PolicyDetails',json('{"ResourceTypes":["VOLUME"],"Parameters":{"NoReboot":true}}')) WHERE service='dlm'`)
	view, err := dlmEvaluate(h, "us-east-1", keep, 1)
	if err != nil || view.Unsupported == "" || len(view.Schedules) != 0 {
		t.Fatalf("%+v %v", view, err)
	}
	inject(t, h.db, `UPDATE aws_catalog_resources SET document='{' WHERE service='dlm'`)
	if _, err := dlmEvaluate(h, "us-east-1", keep, 1); err == nil || strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("a damaged row must be an error, not a missing policy: %v", err)
	}
}

func TestDLMEvaluationSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	open := func() (*Engine, func()) {
		store, err := core.New(path)
		if err != nil {
			t.Fatal(err)
		}
		engine, err := New(store.Database(), Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return now }}, []*Service{dataLifecycleManager})
		if err != nil {
			t.Fatal(err)
		}
		return engine, func() { _ = store.Close() }
	}
	first, closeFirst := open()
	body, _ := json.Marshal(map[string]any{"ExecutionRoleArn": dlmRole, "Description": "kept", "State": "ENABLED", "PolicyDetails": dlmDetails(dlmInterval6())})
	req := httptest.NewRequest("POST", "/policies", bytes.NewReader(body))
	sign(req, "dlm", "us-east-1")
	recorder := httptest.NewRecorder()
	first.ServeHTTP(recorder, req)
	var created struct{ PolicyId string }
	if recorder.Code != 200 || json.Unmarshal(recorder.Body.Bytes(), &created) != nil {
		t.Fatal(recorder.Body.String())
	}
	closeFirst()
	// A new process opens the same file with a later clock: the policy is
	// still there and the evaluation follows the new clock.
	now = now.Add(7 * time.Hour)
	second, closeSecond := open()
	defer closeSecond()
	view, err := second.DLMScheduleEvaluation(context.Background(), "simulator-admin", "us-east-1", created.PolicyId, 2)
	if err != nil || times(view.Schedules[0]) != "2026-11-06T21:00:00Z 2026-11-07T03:00:00Z" {
		t.Fatalf("%+v %v", view, err)
	}
	var rows int
	if err := second.store.db.QueryRow("SELECT COUNT(*) FROM aws_catalog_resources WHERE service='dlm'").Scan(&rows); err != nil || rows != 1 {
		t.Fatal(rows, err)
	}
}

func TestDLMEvaluationOverTheWireOfAnotherRegion(t *testing.T) {
	h := newHarness(t, dataLifecycleManager)
	body, _ := json.Marshal(map[string]any{"ExecutionRoleArn": dlmRole, "Description": "tokyo", "State": "ENABLED", "PolicyDetails": dlmDetails(dlmInterval6())})
	req := httptest.NewRequest("POST", "/policies", bytes.NewReader(body))
	sign(req, "dlm", "ap-northeast-1")
	created := h.do(req)
	expect(t, created, 200, "")
	id := str(created.body["PolicyId"])
	if _, err := dlmEvaluate(h, "us-east-1", id, 1); err == nil {
		t.Fatal("us-east-1 read a Tokyo policy")
	}
	if view, err := dlmEvaluate(h, "ap-northeast-1", id, 1); err != nil || view.Region != "ap-northeast-1" {
		t.Fatalf("%+v %v", view, err)
	}
	if list := h.rest("dlm", "GET", "/policies", nil); len(list.body["Policies"].([]any)) != 0 {
		t.Fatal("us-east-1 lists a Tokyo policy")
	}
}

func TestDLMCronFields(t *testing.T) {
	for _, ok := range []string{"cron(0 12 * * ? *)", "cron(15 10 ? * SAT *)", "cron(0 8-17/3 ? * 2-6 2027-2030)", "cron(0 0 29 FEB ? *)", "cron(0 */6 * * ? *)"} {
		if _, err := dlmParseCron(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	c, _ := dlmParseCron("cron(0 0 29 FEB ? *)")
	// The search is bounded to five years: the next leap day is found, the one
	// after it (2032) is beyond the horizon and is not reported.
	got := dlmSchedule{kind: "cron", cron: c}.after(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), 2)
	if len(got) != 1 || got[0].Year() != 2028 {
		t.Fatalf("leap-day search %v", got)
	}
}
