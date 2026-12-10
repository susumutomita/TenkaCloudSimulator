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
// The simulator has no EBS volume, snapshot or AMI to act on, so a lifecycle
// policy never runs. What it can state truthfully is when each schedule of an
// enabled policy would be due. That is computed from the stored policy and the
// engine clock at read time; nothing is stored and no goroutine exists.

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
	dlmDigits   = regexp.MustCompile(`^[0-9]+$`)
	dlmClock    = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)
	dlmCronForm = regexp.MustCompile(`^cron\(([^\n]{11,100})\)$`)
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

// dlmOnly refuses every member of a structure that is not listed. The
// simulator creates no snapshot, image, copy or share, so a member that only
// configures one would be accepted and ignored.
func dlmOnly(where string, value map[string]any, allowed ...string) error {
	for _, key := range slices.Sorted(maps.Keys(value)) {
		if !slices.Contains(allowed, key) {
			return dlmRefuse("%s member %s is not supported by the simulator: no snapshot, image, copy or share is ever created.", where, key)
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
	schedules, _ := details["Schedules"].([]any)
	if len(schedules) == 0 {
		return dlmRefuse("PolicyDetails requires at least one schedule: a policy without a schedule has nothing to evaluate.")
	}
	for i, item := range schedules {
		schedule, _ := item.(map[string]any)
		if err := dlmValidateSchedule(i, schedule); err != nil {
			return err
		}
	}
	return nil
}

func dlmValidateSchedule(index int, schedule map[string]any) error {
	where := fmt.Sprintf("Schedules[%d]", index)
	if err := dlmOnly(where, schedule, "Name", "CreateRule", "RetainRule"); err != nil {
		return err
	}
	if rule, ok := schedule["RetainRule"].(map[string]any); ok {
		if err := dlmOnly(where+".RetainRule", rule, "Count", "Interval", "IntervalUnit"); err != nil {
			return err
		}
		_, count := rule["Count"]
		_, interval := rule["Interval"]
		_, unit := rule["IntervalUnit"]
		if count == (interval || unit) || interval != unit {
			return dlmRefuse("%s.RetainRule needs either Count or both Interval and IntervalUnit.", where)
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

// dlmCron is a parsed EventBridge six-field cron expression.
type dlmCron struct {
	minute              int
	hours, doms, months [32]bool
	dows                [8]bool
	years               func(int) bool
	domAny, dowAny      bool
}

var (
	dlmMonthNames = []string{"JAN", "FEB", "MAR", "APR", "MAY", "JUN", "JUL", "AUG", "SEP", "OCT", "NOV", "DEC"}
	dlmDayNames   = []string{"SUN", "MON", "TUE", "WED", "THU", "FRI", "SAT"}
)

// dlmField expands one cron field to the set of values it matches. The
// supported syntax is a comma list of *, a, a-b, */n, a/n and a-b/n; names are
// accepted for months and weekdays. L, W and # are refused.
func dlmField(text string, low, high int, names []string, nameBase int) ([]int, error) {
	value := func(s string) (int, error) {
		if dlmDigits.MatchString(s) {
			n, err := strconv.Atoi(s)
			return n, err
		}
		if i := slices.Index(names, strings.ToUpper(s)); i >= 0 {
			return i + nameBase, nil
		}
		return 0, fmt.Errorf("value %q is not supported", s)
	}
	var out []int
	for _, part := range strings.Split(text, ",") {
		step := 1
		body := part
		head, tail, stepped := strings.Cut(part, "/")
		if stepped {
			n, err := strconv.Atoi(tail)
			if !dlmDigits.MatchString(tail) || err != nil || n < 1 || n > high-low {
				return nil, fmt.Errorf("step %q is invalid", tail)
			}
			step, body = n, head
		}
		first, last := low, high
		switch {
		case body == "*":
		case strings.Contains(body, "-"):
			a, b, _ := strings.Cut(body, "-")
			var err error
			if first, err = value(a); err != nil {
				return nil, err
			}
			if last, err = value(b); err != nil {
				return nil, err
			}
		default:
			var err error
			if first, err = value(body); err != nil {
				return nil, err
			}
			last = first
			if stepped {
				last = high
			}
		}
		if first < low || last > high || first > last {
			return nil, fmt.Errorf("range %q is outside %d-%d or reversed", part, low, high)
		}
		for v := first; v <= last; v += step {
			out = append(out, v)
		}
	}
	return out, nil
}

// dlmParseCron checks the expression the way the simulator evaluates it. The
// schedule interval of an official expression must be between one hour and one
// year; two matching minutes in one hour would be closer than that, so exactly
// one minute is accepted. The one-year upper bound is not enforced.
func dlmParseCron(expression string) (*dlmCron, error) {
	m := dlmCronForm.FindStringSubmatch(expression)
	if m == nil {
		return nil, dlmRefuse("CronExpression must have the form cron(minutes hours day-of-month month day-of-week year).")
	}
	fields := strings.Fields(m[1])
	if len(fields) != 6 {
		return nil, dlmRefuse("CronExpression needs six fields: minutes hours day-of-month month day-of-week year.")
	}
	c := &dlmCron{}
	bad := func(name string, err error) error { return dlmRefuse("CronExpression %s: %v.", name, err) }
	minutes, err := dlmField(fields[0], 0, 59, nil, 0)
	if err != nil {
		return nil, bad("minutes", err)
	}
	if len(slices.Compact(slices.Sorted(slices.Values(minutes)))) != 1 {
		return nil, dlmRefuse("CronExpression must match exactly one minute: the schedule interval must be at least one hour.")
	}
	c.minute = minutes[0]
	hours, err := dlmField(fields[1], 0, 23, nil, 0)
	if err != nil {
		return nil, bad("hours", err)
	}
	for _, h := range hours {
		c.hours[h] = true
	}
	c.domAny, c.dowAny = fields[2] == "?", fields[4] == "?"
	if c.domAny == c.dowAny {
		return nil, dlmRefuse("CronExpression needs ? in exactly one of day-of-month and day-of-week.")
	}
	if !c.domAny {
		doms, err := dlmField(fields[2], 1, 31, nil, 0)
		if err != nil {
			return nil, bad("day-of-month", err)
		}
		for _, d := range doms {
			c.doms[d] = true
		}
	}
	months, err := dlmField(fields[3], 1, 12, dlmMonthNames, 1)
	if err != nil {
		return nil, bad("month", err)
	}
	for _, mo := range months {
		c.months[mo] = true
	}
	if !c.dowAny {
		dows, err := dlmField(fields[4], 1, 7, dlmDayNames, 1)
		if err != nil {
			return nil, bad("day-of-week", err)
		}
		for _, d := range dows {
			c.dows[d] = true
		}
	}
	years, err := dlmField(fields[5], 1970, 2199, nil, 0)
	if err != nil {
		return nil, bad("year", err)
	}
	set := map[int]bool{}
	for _, y := range years {
		set[y] = true
	}
	c.years = func(y int) bool { return set[y] }
	return c, nil
}

func (c *dlmCron) matchesDay(day time.Time) bool {
	if !c.years(day.Year()) || !c.months[int(day.Month())] {
		return false
	}
	if c.domAny {
		return c.dows[int(day.Weekday())+1]
	}
	return c.doms[day.Day()]
}

// dlmSchedule is one evaluated schedule.
type dlmSchedule struct {
	kind  string
	daily dlmClockTimes
	cron  *dlmCron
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
			for h := 0; h < 24; h++ {
				if s.cron.hours[h] {
					minutes = append(minutes, h*60+s.cron.minute)
				}
			}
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
	Executes    bool   `json:"executes"`
	Unsupported string `json:"unsupported,omitempty"`
	// SearchedUntil is the end of the bounded calendar search: the UTC
	// midnight dlmSearchDays whole days after the midnight that starts the
	// engine clock's day. A schedule with HorizonReached set has fewer start
	// times than requested because none lies between the last one listed and
	// this time.
	SearchedUntil string            `json:"searchedUntil"`
	Schedules     []DLMScheduleView `json:"schedules"`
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
	if err := dlmValidateDetails(r.Document["PolicyDetails"]); err != nil {
		// A row stored before schedules were validated is reported, not guessed.
		out.Unsupported = err.Error()
		return out, nil
	}
	if out.State != "ENABLED" {
		return out, nil
	}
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
