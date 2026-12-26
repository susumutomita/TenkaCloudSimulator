package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// eventBridgeScheduler stores schedules and schedule groups. Creating or
// updating a schedule plans its next invocation, and Engine.RunSchedules
// (scheduler_invocations.go) invokes the target when that time comes.
var eventBridgeScheduler = &Service{
	Model: "scheduler", Title: "Amazon EventBridge Scheduler", IAMPrefix: "scheduler", Issues: []int{1078},
	Resources: []*Resource{
		{Kind: "scheduleGroup", Shape: "GetScheduleGroupOutput", Summary: "ScheduleGroupSummary", ID: "name",
			ARN:       "arn:{partition}:scheduler:{region}:{account}:schedule-group/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 500, Cascade: true, TagOnCreate: "TagResource", BuiltIn: []string{schedulerDefaultGroup},
			Generate: map[string]any{"ScheduleGroupArn": "$arn", "State": "ACTIVE", "CreationDate": "$now", "LastModificationDate": "$now"}},
		{Kind: "schedule", Shape: "GetScheduleOutput", Summary: "ScheduleSummary", Parent: "scheduleGroup", ParentMember: "GroupName", ID: "name",
			ARN:       "arn:{partition}:scheduler:{region}:{account}:schedule/{parentName}/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 1000, DeleteAction: "DeleteSchedule",
			Generate: map[string]any{"ScheduleArn": "$arn", "GroupName": "$parentName", "CreationDate": "$now", "LastModificationDate": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateScheduleGroup", Kind: Create, Resource: "scheduleGroup"},
		{Name: "GetScheduleGroup", Kind: Read, Resource: "scheduleGroup", Lookup: "Name"},
		{Name: "ListScheduleGroups", Kind: List, Resource: "scheduleGroup", ListRequiresWildcard: true, Accept: []string{"NamePrefix"}, Keep: schedulerNamePrefix},
		{Name: "DeleteScheduleGroup", Kind: Delete, Resource: "scheduleGroup", Lookup: "Name", Accept: []string{"ClientToken"}, Check: schedulerDeletedGroup},
		{Name: "CreateSchedule", Kind: Create, Resource: "schedule", Parent: "GroupName", Check: schedulerCheck, PassRoles: []string{"Target.RoleArn"}, Record: schedulerPlan},
		{Name: "GetSchedule", Kind: Read, Resource: "schedule", Lookup: "Name", Parent: "GroupName", Check: schedulerInGroup},
		{Name: "UpdateSchedule", Kind: Update, Resource: "schedule", Lookup: "Name", Parent: "GroupName", Accept: []string{"ClientToken"},
			Fields: []string{"ActionAfterCompletion", "Description", "EndDate", "FlexibleTimeWindow", "ScheduleExpression", "ScheduleExpressionTimezone", "StartDate", "State", "Target"},
			Check:  schedulerCheck, PassRoles: []string{"Target.RoleArn"}, Merged: schedulerReplaced, Touch: []string{"LastModificationDate"}, Record: schedulerPlan},
		{Name: "DeleteSchedule", Kind: Delete, Resource: "schedule", Lookup: "Name", Parent: "GroupName", Accept: []string{"ClientToken"}, Check: schedulerInGroup},
		{Name: "ListSchedules", Kind: List, Resource: "schedule", Parent: "GroupName", EveryParent: true, ListRequiresWildcard: true,
			Filters: map[string]string{"State": "State"}, Accept: []string{"NamePrefix"}, Keep: schedulerNamePrefix},
		{Name: "TagResource", Kind: Tag, Lookup: "ResourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "ResourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "ResourceArn"},
	},
	Bounds: []string{
		"Schedules run: while the simulator process runs, a worker checks once per second for schedules whose time has come and invokes the target with the execution role of the schedule, which must trust scheduler.amazonaws.com and allow the call. Every attempt is recorded as DELIVERED, FAILED or SKIPPED; the team operator reads the newest records with POST /_simulator/v1/scheduler/invocations.",
		"Expressions: at(yyyy-mm-ddThh:mm:ss), rate(value unit) and the six-field cron form with , - * ? / L W #, in the time zone of the schedule. A time that clocks skip in spring is not invoked, and one they show twice in autumn is invoked once, at the second. StartDate and EndDate are inclusive and at() ignores them. A rate schedule without StartDate is first invoked at its creation. An enabled at() schedule whose time already passed when it is created or updated is invoked at once. After its invocation an update invokes it again only when it enables the disabled schedule or changes the time to another one that has passed.",
		"A time that came while the simulator was stopped or its host suspended is not replayed: it is recorded as SKIPPED, and the schedule continues with its next time. A schedule whose last time was skipped is kept, whatever ActionAfterCompletion says, and updating a skipped one-time schedule invokes it at once. The worker makes at most 100 attempts per second, new times before retries (10 of the 100 are kept for retries); under more load times are invoked late, not skipped.",
		"Targets: Standard SQS queues, Standard SNS topics, unqualified Lambda functions and custom event buses of the same Region and account. Universal targets (arn:aws:scheduler:::aws-sdk:...), every other templated target, the default event bus, FIFO queues and topics, and the EcsParameters, KinesisParameters, SageMakerPipelineParameters and SqsParameters structures are refused by name. Without Input the target receives {}.",
		"Retries follow RetryPolicy (default 185 attempts within 86400 seconds) with a wait that doubles from 1 second to at most 10 minutes; a refused permission or a missing target is retried like any other failure. Exhausted invocations go to the DeadLetterConfig queue when the role allows sqs:SendMessage on it. A Lambda function counts as invoked once Lambda accepts the event: its own error is recorded but not retried. An accepted event is stored until its function has ended, so a function that a stop interrupts runs again at the next start; after 6 hours the event is discarded, and at most 1000 wait.",
		"KmsKeyArn is refused, because schedules are not encrypted with a customer key. A schedule is at most 64 KiB, a Region holds 500 groups and a group 1000 schedules. A group is deleted together with its schedules at once, without the DELETING state; the default group of every Region cannot be deleted. ClientToken replays creations only.",
	},
}

const schedulerDefaultGroup = "default"

// schedulerInGroup selects the default group when the request names none.
func schedulerInGroup(input map[string]any) error {
	if _, named := input["GroupName"]; !named {
		input["GroupName"] = schedulerDefaultGroup
	}
	return nil
}

func schedulerDeletedGroup(input map[string]any) error {
	if input["Name"] == schedulerDefaultGroup {
		return invalid("The default schedule group cannot be deleted.")
	}
	return nil
}

func schedulerNamePrefix(input, document map[string]any) bool {
	return strings.HasPrefix(dataText(document["Name"]), dataText(input["NamePrefix"]))
}

func schedulerRefuse(format string, args ...any) error {
	return &fault{kind: "unsupported", message: fmt.Sprintf(format, args...)}
}

// schedulerCheck completes a create or update request with the documented
// defaults and checks what the official shapes cannot express.
func schedulerCheck(input map[string]any) error {
	if err := schedulerInGroup(input); err != nil {
		return err
	}
	if _, sent := input["KmsKeyArn"]; sent {
		return schedulerRefuse("KmsKeyArn is not supported: the simulator does not encrypt schedules with a customer key.")
	}
	schedulerDefaults(input, map[string]any{"State": "ENABLED", "ScheduleExpressionTimezone": "UTC", "ActionAfterCompletion": "NONE"})
	window, _ := input["FlexibleTimeWindow"].(map[string]any)
	if _, bounded := window["MaximumWindowInMinutes"]; bounded != (window["Mode"] == "FLEXIBLE") {
		return invalid("FlexibleTimeWindow needs MaximumWindowInMinutes with the mode FLEXIBLE, and only then.")
	}
	target, _ := input["Target"].(map[string]any)
	if err := schedulerCheckTarget(target); err != nil {
		return err
	}
	document, _ := stored(input).(map[string]any)
	_, err := parseSchedule(document)
	return err
}

func schedulerDefaults(document, defaults map[string]any) {
	for member, value := range defaults {
		if _, sent := document[member]; !sent {
			document[member] = value
		}
	}
}

// schedulerSource is the official pattern of an event source without its
// lookaheads, which the general check of the shapes cannot express.
var schedulerSource = regexp.MustCompile(`^([/.\-_A-Za-z0-9].*|\$(\.[\w-]+(\[(\d+|\*)\])*)*)$`)

func schedulerCheckTarget(target map[string]any) error {
	for _, member := range []string{"EcsParameters", "KinesisParameters", "SageMakerPipelineParameters", "SqsParameters"} {
		if _, sent := target[member]; sent {
			return schedulerRefuse("Target.%s is not supported: the simulator invokes no Amazon ECS, Kinesis or SageMaker target and has no FIFO queue.", member)
		}
	}
	arn, input := dataText(target["Arn"]), schedulerInput(target)
	_, event := target["EventBridgeParameters"]
	if bus := strings.HasPrefix(arn, "arn:aws:events:"); bus != event {
		return invalid("Target.EventBridgeParameters is required for an event bus target and belongs to no other target.")
	}
	if event {
		if source := dataText(lookupPath(target, "EventBridgeParameters.Source")); !schedulerSource.MatchString(source) || strings.HasPrefix(source, "aws.") {
			return invalid("Target.EventBridgeParameters.Source must match the official pattern and not begin with aws., which is reserved for AWS services.")
		}
		if _, err := parseEventDocument(input); err != nil {
			return invalid("Target.Input of an event bus target must be one JSON object.")
		}
	}
	if strings.HasPrefix(arn, "arn:aws:lambda:") && !json.Valid([]byte(input)) {
		return invalid("Target.Input of a Lambda target must be well-formed JSON.")
	}
	policy, _ := target["RetryPolicy"].(map[string]any)
	if policy == nil {
		policy = map[string]any{}
		target["RetryPolicy"] = policy
	}
	schedulerDefaults(policy, map[string]any{"MaximumEventAgeInSeconds": int64(86400), "MaximumRetryAttempts": int64(185)})
	return nil
}

// schedulerInput is the text the target receives, before context attributes.
func schedulerInput(target map[string]any) string {
	if input, sent := target["Input"].(string); sent {
		return input
	}
	return "{}"
}

// schedulerReplaced drops the optional members that an update leaves out: an
// update replaces the whole schedule.
func schedulerReplaced(document, supplied map[string]any) error {
	for _, member := range []string{"Description", "StartDate", "EndDate"} {
		if _, sent := supplied[member]; !sent {
			delete(document, member)
		}
	}
	return nil
}

// schedulerTargets are the target ARNs the simulator can invoke, with the IAM
// action the execution role needs on them and the name Scheduler gives the
// call in a dead-letter message (arn:aws:scheduler:::aws-sdk:<call>).
var schedulerTargets = []struct {
	action, call string
	form         *regexp.Regexp
}{
	{"sqs:SendMessage", "sqs:sendMessage", regexp.MustCompile(`^arn:aws:sqs:([a-z0-9-]+):(\d{12}):([a-zA-Z0-9_-]{1,80})$`)},
	{"sns:Publish", "sns:publish", regexp.MustCompile(`^arn:aws:sns:([a-z0-9-]+):(\d{12}):([a-zA-Z0-9_-]{1,256})$`)},
	{"lambda:InvokeFunction", "lambda:invoke", regexp.MustCompile(`^arn:aws:lambda:([a-z0-9-]+):(\d{12}):function:([a-zA-Z0-9_-]{1,64})$`)},
	{"events:PutEvents", "eventbridge:putEvents", regexp.MustCompile(`^arn:aws:events:([a-z0-9-]+):(\d{12}):event-bus/([.\-_A-Za-z0-9]{1,256})$`)},
}

// schedulerTarget resolves an ARN of this Region and account to the action and
// call that invoke it and the name of the queue, topic, function or event bus.
func (e *Engine) schedulerTarget(region, arn string) (action, call, name string, err error) {
	for _, target := range schedulerTargets {
		parts := target.form.FindStringSubmatch(arn)
		if parts != nil && parts[1] == region && parts[2] == e.cfg.Account && !(target.action == "events:PutEvents" && parts[3] == "default") {
			return target.action, target.call, parts[3], nil
		}
	}
	kind := "Target"
	if strings.Contains(arn, ":scheduler:::aws-sdk:") {
		kind = "Universal target"
	}
	return "", "", "", schedulerRefuse("%s %s is not supported: the simulator invokes Standard SQS queues, Standard SNS topics, unqualified Lambda functions and custom event buses of this Region and account.", kind, arn)
}

// scheduleTimes are the times at which a schedule invokes its target: once, or
// every period from its start or else its creation, or by a cron expression.
type scheduleTimes struct {
	once                time.Time
	every               time.Duration
	cron                *cronSchedule
	zone                *time.Location
	created, start, end time.Time
}

var (
	scheduleAt    = regexp.MustCompile(`^at\((\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})\)$`)
	scheduleRate  = regexp.MustCompile(`^rate\(([0-9]{1,8}) (minute|hour|day)s?\)$`)
	scheduleUnits = map[string]time.Duration{"minute": time.Minute, "hour": time.Hour, "day": 24 * time.Hour}
)

// scheduleMaxRate bounds a period, so that no time leaves the range of the clock.
const scheduleMaxRate = 100 * 365 * 24 * time.Hour

// parseSchedule reads the times of a stored schedule document.
func parseSchedule(document map[string]any) (scheduleTimes, error) {
	times, expression := scheduleTimes{}, dataText(document["ScheduleExpression"])
	name := dataText(document["ScheduleExpressionTimezone"])
	zone, err := time.LoadLocation(name)
	// The names of the last two files say where the host is, like Local.
	if err != nil || zone == time.Local || name == "localtime" || name == "posixrules" {
		return times, invalid("ScheduleExpressionTimezone must be a time zone name of the IANA database.")
	}
	times.zone = zone
	for member, bound := range map[string]*time.Time{"StartDate": &times.start, "EndDate": &times.end, "CreationDate": &times.created} {
		if text, set := document[member].(string); set {
			if *bound, err = time.Parse(time.RFC3339Nano, text); err != nil {
				return times, errors.New("stored schedule date is corrupt; preserved for explicit repair")
			}
		}
	}
	// Invocation times are whole seconds.
	times.start, times.created = times.start.Truncate(time.Second), times.created.Truncate(time.Second)
	if at := scheduleAt.FindStringSubmatch(expression); at != nil {
		wall, err := time.Parse("2006-01-02T15:04:05", at[1])
		if err != nil {
			return times, invalid("ScheduleExpression %s is not a valid date and time.", expression)
		}
		once, exists := wallTime(wall, zone)
		if !exists {
			return times, invalid("ScheduleExpression %s does not exist in %s: clocks skip it.", expression, zone)
		}
		times.once = once.UTC()
		return times, nil
	}
	if !times.end.IsZero() && times.end.Before(times.start) {
		return times, invalid("EndDate must not be before StartDate.")
	}
	if rate := scheduleRate.FindStringSubmatch(expression); rate != nil {
		value, _ := strconv.Atoi(rate[1])
		unit := scheduleUnits[rate[2]]
		if value < 1 || time.Duration(value) > scheduleMaxRate/unit {
			return times, invalid("ScheduleExpression %s must be a period of 1 minute to 100 years.", expression)
		}
		times.every = time.Duration(value) * unit
		return times, nil
	}
	if times.cron, err = parseCron(expression); err != nil {
		if !strings.HasPrefix(expression, "cron(") {
			return times, invalid("ScheduleExpression must have the form at(yyyy-mm-ddThh:mm:ss), rate(value unit) or cron(fields).")
		}
		return times, invalid("ScheduleExpression %s: %v.", expression, err)
	}
	return times, nil
}

// next returns the first invocation time after a moment.
func (s scheduleTimes) next(after time.Time) (time.Time, bool) {
	if !s.once.IsZero() {
		return s.once, s.once.After(after)
	}
	at, found := s.created, true
	if !s.start.IsZero() {
		at = s.start
		if after.Before(at) {
			after = at.Add(-time.Nanosecond)
		}
	}
	if s.cron != nil {
		at, found = s.cron.next(after, s.zone)
	} else if passed := after.Sub(at); passed >= 0 {
		at = at.Add((passed/s.every + 1) * s.every)
	}
	return at.UTC(), found && (s.end.IsZero() || !at.After(s.end))
}
