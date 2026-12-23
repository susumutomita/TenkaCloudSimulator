package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Amazon Data Lifecycle Manager schedule evaluation.
//
// When each schedule of an enabled policy is next due is computed from the
// stored policy and the engine clock at read time. dlm_runs.go runs the
// policies that snapshot EBS volumes.

// dlmMaxOccurrences bounds one evaluation. dlmSearchDays bounds the calendar
// search so a cron expression that never matches cannot loop for long.
const (
	dlmDefaultOccurrences = 5
	dlmMaxOccurrences     = 24
	dlmSearchDays         = 366 * 5
)

// dlmIntervals are the CreateRule intervals the official model documents:
// "The supported values are 1, 2, 3, 4, 6, 8, 12, and 24."
var dlmIntervals = []int64{1, 2, 3, 4, 6, 8, 12, 24}

var (
	dlmPolicyID = regexp.MustCompile(`^policy-[0-9a-f]{17}$`)
	dlmClock    = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)
)

func dlmInt(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	}
	return 0, false
}

func dlmRefuse(format string, args ...any) error {
	return Failure("InvalidRequestException", fmt.Sprintf(format, args...))
}

// dlmOnly refuses every member of a structure that is not listed: it would be
// accepted and ignored.
func dlmOnly(where string, value map[string]any, allowed ...string) error {
	for _, key := range slices.Sorted(maps.Keys(value)) {
		if !slices.Contains(allowed, key) {
			return dlmRefuse("%s member %s is not supported by the simulator for this policy.", where, key)
		}
	}
	return nil
}

// customLifecyclePolicy requires the PolicyDetails of a custom policy, refuses
// the default-policy form and validates the details.
func customLifecyclePolicy(input map[string]any) error {
	if _, ok := input["DefaultPolicy"]; ok {
		return Failure("InvalidRequestException", "Default policies are not supported by the simulator.")
	}
	details, ok := input["PolicyDetails"]
	if !ok {
		return Failure("InvalidRequestException", "A custom lifecycle policy requires PolicyDetails.")
	}
	return dlmValidateDetails(details)
}

// dlmPolicyShape is the policy type and resource type of stored details.
func dlmPolicyShape(document map[string]any) (string, any) {
	details, _ := document["PolicyDetails"].(map[string]any)
	kind, ok := details["PolicyType"].(string)
	if !ok {
		kind = "EBS_SNAPSHOT_MANAGEMENT"
	}
	return kind, details["ResourceTypes"]
}

// replacedLifecyclePolicy refuses a change of policy type or resource type:
// the pinned model documents "You cannot update the policy type or the
// resource type." PolicyDetails replaces the stored structure, so an omitted
// PolicyType means the default type.
func replacedLifecyclePolicy(previous, next map[string]any) error {
	oldKind, oldTypes := dlmPolicyShape(previous)
	newKind, newTypes := dlmPolicyShape(next)
	if oldKind != newKind || !reflect.DeepEqual(oldTypes, newTypes) {
		return Failure("InvalidRequestException", "You cannot update the policy type or the resource type.")
	}
	return nil
}

// updatedLifecyclePolicy validates PolicyDetails only when the request
// replaces it.
func updatedLifecyclePolicy(input map[string]any) error {
	if details, ok := input["PolicyDetails"]; ok {
		return dlmValidateDetails(details)
	}
	return nil
}

func dlmValidateDetails(raw any) error {
	details, ok := raw.(map[string]any)
	if !ok {
		return dlmRefuse("PolicyDetails must be a structure.")
	}
	if err := dlmOnly("PolicyDetails", details, "PolicyType", "PolicyLanguage", "ResourceTypes", "ResourceLocations", "TargetTags", "Schedules"); err != nil {
		return err
	}
	if language, ok := details["PolicyLanguage"]; ok && language != "STANDARD" {
		return dlmRefuse("PolicyLanguage %v is not supported: SIMPLIFIED creates a default policy.", language)
	}
	if t, ok := details["PolicyType"]; ok && t != "EBS_SNAPSHOT_MANAGEMENT" && t != "IMAGE_MANAGEMENT" {
		return dlmRefuse("PolicyType %v is not supported: only EBS_SNAPSHOT_MANAGEMENT and IMAGE_MANAGEMENT schedules can be evaluated.", t)
	}
	if locations, ok := details["ResourceLocations"].([]any); ok && (len(locations) != 1 || locations[0] != "CLOUD") {
		return dlmRefuse("ResourceLocations supports only CLOUD: the simulator has no Outpost or Local Zone.")
	}
	kind, types := dlmPolicyShape(map[string]any{"PolicyDetails": details})
	snapshots := dlmSnapshotsVolumes(kind, types)
	schedules, _ := details["Schedules"].([]any)
	if len(schedules) == 0 {
		return dlmRefuse("PolicyDetails requires at least one schedule: a policy without a schedule has nothing to evaluate.")
	}
	for i, item := range schedules {
		schedule, _ := item.(map[string]any)
		if err := dlmValidateSchedule(i, schedule, snapshots); err != nil {
			return err
		}
	}
	return nil
}

// dlmSnapshotsVolumes reports whether policies of this kind can run.
func dlmSnapshotsVolumes(kind string, types any) bool {
	return kind == "EBS_SNAPSHOT_MANAGEMENT" && reflect.DeepEqual(types, []any{"VOLUME"})
}

// dlmRetentionMax are the documented limits of an age: 100 years.
var dlmRetentionMax = map[string]int64{"DAYS": 36500, "WEEKS": 5200, "MONTHS": 1200, "YEARS": 100}

func dlmValidateSchedule(index int, schedule map[string]any, snapshots bool) error {
	where := fmt.Sprintf("Schedules[%d]", index)
	members := []string{"Name", "CreateRule", "RetainRule"}
	if snapshots {
		members = append(members, "TagsToAdd", "CopyTags")
	}
	if err := dlmOnly(where, schedule, members...); err != nil {
		return err
	}
	if added, ok := schedule["TagsToAdd"].([]any); ok {
		tags := dlmTags(added)
		for key := range tags {
			if strings.HasPrefix(strings.ToLower(key), "aws:") || key == dlmTagManaged {
				return dlmRefuse("%s.TagsToAdd: the tag key %s is reserved.", where, key)
			}
		}
		if err := CheckEBSTags(tags); err != nil || len(tags) != len(added) {
			return dlmRefuse("%s.TagsToAdd needs unique tag keys of 1 to 128 bytes and values of up to 256 bytes.", where)
		}
	}
	if rule, ok := schedule["RetainRule"].(map[string]any); ok {
		if err := dlmOnly(where+".RetainRule", rule, "Count", "Interval", "IntervalUnit"); err != nil {
			return err
		}
		_, count := rule["Count"]
		_, interval := rule["Interval"]
		unitName, unit := rule["IntervalUnit"]
		if count == (interval || unit) || interval != unit {
			return dlmRefuse("%s.RetainRule needs either Count or both Interval and IntervalUnit.", where)
		}
		if n, _ := dlmInt(rule["Interval"]); interval && n > dlmRetentionMax[dlmText(unitName)] {
			return dlmRefuse("%s.RetainRule cannot retain a snapshot for more than 100 years.", where)
		}
		if n, _ := dlmInt(rule["Count"]); count && n < 1 {
			return dlmRefuse("%s.RetainRule.Count must be at least 1: a count of 0 needs an ArchiveRule, which the simulator refuses.", where)
		}
		if n, _ := dlmInt(rule["Interval"]); interval && n < 1 {
			return dlmRefuse("%s.RetainRule.Interval must be at least 1: an interval of 0 needs an ArchiveRule, which the simulator refuses.", where)
		}
	}
	create, ok := schedule["CreateRule"].(map[string]any)
	if !ok {
		return dlmRefuse("%s requires CreateRule.", where)
	}
	where += ".CreateRule"
	if err := dlmOnly(where, create, "Interval", "IntervalUnit", "Times", "CronExpression", "Location"); err != nil {
		return err
	}
	if loc, ok := create["Location"]; ok && loc != "CLOUD" {
		return dlmRefuse("%s.Location supports only CLOUD: the simulator has no Outpost or Local Zone.", where)
	}
	_, cron := create["CronExpression"]
	_, interval := create["Interval"]
	if cron == interval {
		return dlmRefuse("%s needs either CronExpression or Interval with IntervalUnit and Times.", where)
	}
	if cron {
		if _, ok := create["IntervalUnit"]; ok {
			return dlmRefuse("%s: IntervalUnit cannot be combined with CronExpression.", where)
		}
		if _, ok := create["Times"]; ok {
			return dlmRefuse("%s: Times cannot be combined with CronExpression.", where)
		}
		_, err := dlmParseCron(dlmText(create["CronExpression"]))
		return err
	}
	_, err := dlmInterval(create)
	return err
}

func dlmText(v any) string { s, _ := v.(string); return s }

// dlmClockTimes is the daily set of start times (minutes after UTC midnight)
// of an interval schedule. Every supported interval divides 24 hours, so the
// cadence repeats every day.
type dlmClockTimes []int

func dlmInterval(create map[string]any) (dlmClockTimes, error) {
	n, _ := dlmInt(create["Interval"])
	if !slices.Contains(dlmIntervals, n) {
		return nil, dlmRefuse("CreateRule.Interval must be one of 1, 2, 3, 4, 6, 8, 12 or 24.")
	}
	if create["IntervalUnit"] != "HOURS" {
		return nil, dlmRefuse("CreateRule.Interval requires IntervalUnit HOURS.")
	}
	times, _ := create["Times"].([]any)
	if len(times) != 1 {
		return nil, dlmRefuse("CreateRule.Times is required with Interval: the simulator cannot choose the start time the service would select.")
	}
	m := dlmClock.FindStringSubmatch(dlmText(times[0]))
	if m == nil {
		return nil, dlmRefuse("CreateRule.Times must be hh:mm in UTC.")
	}
	hour, _ := strconv.Atoi(m[1])
	minute, _ := strconv.Atoi(m[2])
	start := hour*60 + minute
	var out dlmClockTimes
	for k := int64(0); k < 24/n; k++ {
		out = append(out, (start+int(k*n)*60)%1440)
	}
	slices.Sort(out)
	return out, nil
}

// dlmParseCron checks the expression the way the simulator evaluates it. The
// schedule interval of an official expression must be between one hour and one
// year; two matching minutes in one hour would be closer than that, so exactly
// one minute is accepted. The one-year upper bound is not enforced.
func dlmParseCron(expression string) (*cronSchedule, error) {
	c, err := parseCron(expression)
	if err != nil {
		return nil, dlmRefuse("CronExpression: %v.", err)
	}
	if c.special {
		return nil, dlmRefuse("CronExpression: L, W and # are not supported.")
	}
	if len(c.minutes) != 1 {
		return nil, dlmRefuse("CronExpression must match exactly one minute: the schedule interval must be at least one hour.")
	}
	return c, nil
}

// dlmSchedule is one evaluated schedule.
type dlmSchedule struct {
	kind  string
	daily dlmClockTimes
	cron  *cronSchedule
}

func dlmParseSchedule(schedule map[string]any) (dlmSchedule, error) {
	create, _ := schedule["CreateRule"].(map[string]any)
	if expression, ok := create["CronExpression"]; ok {
		c, err := dlmParseCron(dlmText(expression))
		return dlmSchedule{kind: "cron", cron: c}, err
	}
	times, err := dlmInterval(create)
	return dlmSchedule{kind: "interval", daily: times}, err
}

// dlmSearchStart is the UTC midnight that starts the calendar search for now.
// The search covers dlmSearchDays whole days from it, so it ends at
// dlmSearchStart(now).AddDate(0, 0, dlmSearchDays).
func dlmSearchStart(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

// after lists up to count start times strictly after now, in UTC.
func (s dlmSchedule) after(now time.Time, count int) []time.Time {
	now = now.UTC()
	day := dlmSearchStart(now)
	out := []time.Time{}
	for i := 0; i < dlmSearchDays && len(out) < count; i, day = i+1, day.AddDate(0, 0, 1) {
		var minutes []int
		switch s.kind {
		case "interval":
			minutes = s.daily
		default:
			if !s.cron.matchesDay(day) {
				continue
			}
			minutes = s.cron.clock()
		}
		for _, m := range minutes {
			if at := day.Add(time.Duration(m) * time.Minute); at.After(now) && len(out) < count {
				out = append(out, at)
			}
		}
	}
	return out
}

// DLMScheduleEvaluation is the simulator's own read of one policy. It is not
// an AWS Data Lifecycle Manager API member.
type DLMScheduleEvaluation struct {
	PolicyID    string `json:"policyId"`
	PolicyArn   string `json:"policyArn"`
	Region      string `json:"region"`
	State       string `json:"state"`
	EvaluatedAt string `json:"evaluatedAt"`
	// Executes tells whether the listed start times will really run, and
	// NotExecuted why an enabled policy will not.
	Executes    bool   `json:"executes"`
	NotExecuted string `json:"notExecuted,omitempty"`
	Unsupported string `json:"unsupported,omitempty"`
	// SearchedUntil is the end of the bounded calendar search: the UTC
	// midnight dlmSearchDays whole days after the midnight that starts the
	// engine clock's day. A schedule with HorizonReached set has fewer start
	// times than requested because none lies between the last one listed and
	// this time.
	SearchedUntil string            `json:"searchedUntil"`
	Schedules     []DLMScheduleView `json:"schedules"`
	// Runs are the newest runs of the policy, newest first.
	Runs []DLMRun `json:"runs"`
}

// DLMScheduleView lists the next start times of one schedule.
type DLMScheduleView struct {
	Index int    `json:"index"`
	Name  string `json:"name,omitempty"`
	Kind  string `json:"kind"`
	// WindowMinutes is how long after an interval slot the service may start
	// the run: the listed times are schedule slots, not run times. It is
	// absent for cron schedules, whose window is not stated by the model.
	WindowMinutes  int      `json:"windowMinutes,omitempty"`
	HorizonReached bool     `json:"horizonReached"`
	Occurrences    []string `json:"occurrences"`
}

// DLMScheduleEvaluation evaluates every schedule of an enabled policy against
// the engine clock. The caller must be allowed dlm:GetLifecyclePolicy on the
// policy, the action the official read uses.
func (e *Engine) DLMScheduleEvaluation(ctx context.Context, principal, region, policyID string, count int) (DLMScheduleEvaluation, error) {
	if !slices.Contains(e.cfg.Regions, region) || !dlmPolicyID.MatchString(policyID) || count < 1 || count > dlmMaxOccurrences {
		return DLMScheduleEvaluation{}, core.Fail("InvalidRequestException", "Supply a served Region, a policy id and a count of 1 to 24.")
	}
	arn := "arn:aws:dlm:" + region + ":" + e.cfg.Account + ":policy/" + policyID
	decision, err := e.cfg.Authorize(ctx, principal, "dlm:GetLifecyclePolicy", arn)
	if err != nil {
		return DLMScheduleEvaluation{}, err
	}
	if decision != "allowed" {
		return DLMScheduleEvaluation{}, core.Fail("AccessDeniedException", "Lifecycle policy access is denied.")
	}
	now := e.cfg.Now().UTC()
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return DLMScheduleEvaluation{}, err
	}
	defer tx.Rollback()
	r, err := findARN(tx, "dlm", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return DLMScheduleEvaluation{}, core.Fail("ResourceNotFoundException", "The lifecycle policy does not exist.")
	}
	if err != nil {
		return DLMScheduleEvaluation{}, err
	}
	out := DLMScheduleEvaluation{PolicyID: policyID, PolicyArn: arn, Region: region, State: dlmText(r.Document["State"]),
		EvaluatedAt: now.Format(time.RFC3339), SearchedUntil: dlmSearchStart(now).AddDate(0, 0, dlmSearchDays).Format(time.RFC3339), Schedules: []DLMScheduleView{}}
	if out.Runs, err = dlmRuns(tx, arn); err != nil {
		return DLMScheduleEvaluation{}, err
	}
	if err := dlmValidateDetails(r.Document["PolicyDetails"]); err != nil {
		// A row stored before schedules were validated is reported, not guessed.
		out.Unsupported = err.Error()
		return out, nil
	}
	if out.State != "ENABLED" {
		return out, nil
	}
	role, _, err := dlmSlot(tx, arn)
	if err != nil {
		return DLMScheduleEvaluation{}, err
	}
	if _, out.NotExecuted = dlmRunnable(r, role); e.cfg.DLMRole == nil {
		out.NotExecuted = "This simulator process cannot use execution roles."
	}
	out.Executes = out.NotExecuted == ""
	details, _ := r.Document["PolicyDetails"].(map[string]any)
	schedules, _ := details["Schedules"].([]any)
	for i, item := range schedules {
		schedule, _ := item.(map[string]any)
		parsed, err := dlmParseSchedule(schedule)
		if err != nil {
			return DLMScheduleEvaluation{}, err
		}
		view := DLMScheduleView{Index: i, Name: dlmText(schedule["Name"]), Kind: parsed.kind, Occurrences: []string{}}
		for _, at := range parsed.after(now, count) {
			view.Occurrences = append(view.Occurrences, at.Format(time.RFC3339))
		}
		view.HorizonReached = len(view.Occurrences) < count
		if parsed.kind == "interval" {
			view.WindowMinutes = 60
		}
		out.Schedules = append(out.Schedules, view)
	}
	return out, nil
}
