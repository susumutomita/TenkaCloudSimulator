package catalog

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Amazon Simple Workflow Service: domains, workflow and activity types, tags,
// workflow executions with a bounded decision and activity task lifecycle.
// Everything is owned by this file set: SQLite tables, no background worker.
// Time dependent state (task, execution and retention deadlines) is settled
// on access against the engine clock.

const swfSchema = `
CREATE TABLE IF NOT EXISTS swf_domains(
	region TEXT NOT NULL, name TEXT NOT NULL, status TEXT NOT NULL, description TEXT NOT NULL,
	retention TEXT NOT NULL, tags TEXT NOT NULL, created_ms INTEGER NOT NULL, deprecated_ms INTEGER,
	PRIMARY KEY(region, name));
CREATE TABLE IF NOT EXISTS swf_types(
	region TEXT NOT NULL, domain TEXT NOT NULL, kind TEXT NOT NULL, name TEXT NOT NULL, version TEXT NOT NULL,
	status TEXT NOT NULL, description TEXT NOT NULL, config TEXT NOT NULL, created_ms INTEGER NOT NULL, deprecated_ms INTEGER,
	PRIMARY KEY(region, domain, kind, name, version),
	FOREIGN KEY(region, domain) REFERENCES swf_domains(region, name) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS swf_executions(
	region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL, workflow_id TEXT NOT NULL,
	type_name TEXT NOT NULL, type_version TEXT NOT NULL, status TEXT NOT NULL, close_status TEXT NOT NULL,
	start_ms INTEGER NOT NULL, close_ms INTEGER NOT NULL, tags TEXT NOT NULL, config TEXT NOT NULL,
	cancel_requested INTEGER NOT NULL, last_activity_ms INTEGER NOT NULL, context TEXT NOT NULL,
	next_event INTEGER NOT NULL, pending INTEGER NOT NULL, deadline_ms INTEGER NOT NULL,
	PRIMARY KEY(region, domain, run_id),
	FOREIGN KEY(region, domain) REFERENCES swf_domains(region, name) ON DELETE CASCADE);
CREATE UNIQUE INDEX IF NOT EXISTS swf_open_workflow ON swf_executions(region, domain, workflow_id) WHERE status='OPEN';
DROP INDEX IF EXISTS swf_deadlines;
CREATE INDEX IF NOT EXISTS swf_due ON swf_executions(region, domain, deadline_ms, run_id) WHERE status='OPEN';
CREATE TABLE IF NOT EXISTS swf_events(
	region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL, event_id INTEGER NOT NULL,
	ts_ms INTEGER NOT NULL, type TEXT NOT NULL, attr_key TEXT NOT NULL, attrs TEXT NOT NULL,
	PRIMARY KEY(region, domain, run_id, event_id),
	FOREIGN KEY(region, domain, run_id) REFERENCES swf_executions(region, domain, run_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS swf_tasks(
	token TEXT PRIMARY KEY, region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL, kind TEXT NOT NULL,
	task_list TEXT NOT NULL, priority INTEGER NOT NULL, seq INTEGER NOT NULL, activity_id TEXT NOT NULL,
	activity_name TEXT NOT NULL, activity_version TEXT NOT NULL, input TEXT NOT NULL,
	scheduled_event INTEGER NOT NULL, started_event INTEGER NOT NULL, scheduled_ms INTEGER NOT NULL,
	started_ms INTEGER NOT NULL, heartbeat_ms INTEGER NOT NULL, heartbeat_details TEXT NOT NULL,
	to_start TEXT NOT NULL, to_close TEXT NOT NULL, start_to_close TEXT NOT NULL, heartbeat TEXT NOT NULL,
	FOREIGN KEY(region, domain, run_id) REFERENCES swf_executions(region, domain, run_id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS swf_task_queue ON swf_tasks(region, domain, kind, task_list, started_event, priority DESC, seq);
CREATE INDEX IF NOT EXISTS swf_task_run ON swf_tasks(region, domain, run_id, seq);
CREATE INDEX IF NOT EXISTS swf_task_seq ON swf_tasks(seq);
CREATE TABLE IF NOT EXISTS swf_timers(
	region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL, timer_id TEXT NOT NULL,
	started_event INTEGER NOT NULL, fire_ms INTEGER NOT NULL,
	PRIMARY KEY(region, domain, run_id, timer_id),
	FOREIGN KEY(region, domain, run_id) REFERENCES swf_executions(region, domain, run_id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS swf_activity_cancels(
	token TEXT PRIMARY KEY REFERENCES swf_tasks(token) ON DELETE CASCADE, requested_event INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS swf_children(
	region TEXT NOT NULL, domain TEXT NOT NULL, run_id TEXT NOT NULL,
	parent_workflow_id TEXT NOT NULL, parent_run_id TEXT NOT NULL, initiated_event INTEGER NOT NULL, started_event INTEGER NOT NULL,
	PRIMARY KEY(region, domain, run_id),
	FOREIGN KEY(region, domain, run_id) REFERENCES swf_executions(region, domain, run_id) ON DELETE CASCADE);
CREATE INDEX IF NOT EXISTS swf_children_of ON swf_children(region, domain, parent_run_id);
`

// Simulator bounds. They are local choices, not AWS quotas, except where the
// documentation names the limit.
const (
	swfMaxDomains              = 100
	swfMaxTypes                = 10000
	swfMaxExecutions           = 5000
	swfMaxEvents               = 25000
	swfMaxOpenActivities       = 1000
	swfMaxOpenTimers           = 1000
	swfMaxOpenChildren         = 1000
	swfMaxTags                 = 50
	swfPageDefault             = 1000
	swfTokenLifetime           = 24 * time.Hour
	swfYearSeconds       int64 = 31536000
)

var swfOperations = []string{
	"CountClosedWorkflowExecutions", "CountOpenWorkflowExecutions", "CountPendingActivityTasks", "CountPendingDecisionTasks",
	"DeleteActivityType", "DeleteWorkflowType", "DeprecateActivityType", "DeprecateDomain", "DeprecateWorkflowType",
	"DescribeActivityType", "DescribeDomain", "DescribeWorkflowExecution", "DescribeWorkflowType", "GetWorkflowExecutionHistory",
	"ListActivityTypes", "ListClosedWorkflowExecutions", "ListDomains", "ListOpenWorkflowExecutions", "ListTagsForResource", "ListWorkflowTypes",
	"PollForActivityTask", "PollForDecisionTask", "RecordActivityTaskHeartbeat", "RegisterActivityType", "RegisterDomain", "RegisterWorkflowType",
	"RequestCancelWorkflowExecution", "RespondActivityTaskCanceled", "RespondActivityTaskCompleted", "RespondActivityTaskFailed",
	"RespondDecisionTaskCompleted", "SignalWorkflowExecution", "StartWorkflowExecution", "TagResource", "TerminateWorkflowExecution",
	"UndeprecateActivityType", "UndeprecateDomain", "UndeprecateWorkflowType", "UntagResource",
}

func swfOps() []Op {
	ops := make([]Op, 0, len(swfOperations))
	for _, name := range swfOperations {
		name := name
		ops = append(ops, Op{Name: name, Kind: Native, Check: func(input map[string]any) error { return swfCheck(name, input) }, Handle: swfDispatch})
	}
	return ops
}

var simpleWorkflow = &Service{
	Model: "swf", Title: "Amazon Simple Workflow Service", IAMPrefix: "swf", Issues: []int{82},
	Ops: swfOps(),
	Bounds: []string{
		"All 39 official operations are bound. Domains, workflow types, activity types, domain tags, workflow executions, decision tasks and activity tasks are stored in the team's SQLite database, per Region, and survive a restart. There is no background worker: task, execution and retention deadlines are settled against the engine clock whenever the affected domain or execution is next read or written.",
		"PollForDecisionTask and PollForActivityTask answer at once. They never hold the connection for the documented 60 seconds: with no task queued they return the documented empty result (an empty taskToken). Decision tasks are matched to the polled task list by priority (higher first) and then in scheduling order.",
		"RespondDecisionTaskCompleted supports every decision type except ScheduleLambdaFunction: activity tasks and their cancellation, timers, markers, signals and cancel requests to another execution of the same domain, child workflow executions, continue-as-new, and the three close decisions. ScheduleLambdaFunction, a sticky taskList and taskListScheduleToStartTimeout are refused with ValidationException before anything is recorded, and a close decision must be the last decision.",
		"Timeouts and timers are applied when next observed: a timer, the execution timeout (at most one year), the decision task StartToClose timeout, and the activity ScheduleToStart, ScheduleToClose, StartToClose and heartbeat timeouts, each recorded as the documented history event at its deadline. The decision ScheduleToStart timeout is not enforced. A heartbeat timeout is applied only when one is set on the type or the decision.",
		"A closed execution is kept for the domain's workflowExecutionRetentionPeriodInDays (0 or NONE deletes it as soon as it closes) and is then removed on the next access. Events that arrive while a decision task is open are held and a new decision task is scheduled when it completes; a close decision made while such events are pending records the documented UNHANDLED_DECISION failure event instead of closing the execution.",
		"Deprecating a domain makes every type in it report DEPRECATED, and undeprecating it restores each type's own status (the official page does not say how types are restored; this is the simulator's choice). Registering a type in a deprecated domain answers ValidationException because the operation models no domain-deprecated fault. Starting an execution in a deprecated domain answers TypeDeprecatedFault.",
		"The domain is authorized on both published ARN forms, arn:aws:swf::ACCOUNT:/domain/NAME (the service authorization reference, no Region) and arn:aws:swf:REGION:ACCOUNT:/domain/NAME (the Developer Guide); an Allow on the Region form for the request's Region or on the Region-less form grants, and an explicit deny on either wins. The Region-less form names no Region, so an Allow on it grants the domain in every Region (the simulator's reading of the authorization reference, not verified against AWS), while the domains themselves are isolated per Region. Each operation is authorized as swf:<Operation> on the domain, RegisterDomain on the domain being registered and ListDomains on arn:aws:swf::ACCOUNT:/domain/* or on the model's form arn:aws:swf::ACCOUNT:domain/*. Task tokens are authorized on the domain that issued them. IAM condition keys (swf:name, swf:taskList.name, tag filters and similar) are not evaluated. An IAM denial answers OperationNotPermittedFault, which every operation models for a caller without sufficient permissions, with HTTP 400, the status the API reference lists for these faults. The same swf:<Decision> actions are evaluated for each decision of RespondDecisionTaskCompleted; a refused decision records the matching failed event with cause OPERATION_NOT_PERMITTED instead of running.",
		"The bounds are 100 domains per Region, 10000 workflow types and 10000 activity types per domain, 25000 history events per execution (at the 25000th event the execution is terminated with cause EVENT_LIMIT_EXCEEDED), 1000 open activity tasks, 1000 open timers and 1000 open child executions per execution (the failure causes OPEN_ACTIVITIES_LIMIT_EXCEEDED, OPEN_TIMERS_LIMIT_EXCEEDED and OPEN_CHILDREN_LIMIT_EXCEEDED) and 50 tags per domain (the TagResource documentation). AWS documents 100,000 open executions per domain; the simulator keeps at most 5000 executions per domain, retained closed ones included. How AWS answers the call that reaches the event limit is unverified: here that call returns success. Pagination tokens are bound to the operation, Region and filters, expire after 24 hours, are unsigned, and pages hold at most 1000 items (the model's maximum; also the default).",
		"The childPolicy of an execution that is terminated or times out is applied to its open child executions. The lambdaRole is stored and returned but has no effect, because no Lambda task can be scheduled. Visibility reads are exact rather than eventually consistent, counts are never truncated, and ListOpen/ListClosed accept at most one of the executionFilter, typeFilter, tagFilter and closeStatusFilter.",
	},
}

func swfDispatch(q *request) (map[string]any, error) {
	switch q.op.Name {
	case "RegisterDomain", "DescribeDomain", "ListDomains", "DeprecateDomain", "UndeprecateDomain", "TagResource", "UntagResource", "ListTagsForResource":
		return q.swfDomains()
	case "RegisterWorkflowType", "RegisterActivityType", "DescribeWorkflowType", "DescribeActivityType", "ListWorkflowTypes", "ListActivityTypes",
		"DeprecateWorkflowType", "DeprecateActivityType", "UndeprecateWorkflowType", "UndeprecateActivityType", "DeleteWorkflowType", "DeleteActivityType":
		return q.swfTypes()
	}
	return q.swfExecutions()
}

// ---- shared helpers ----

func swfNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "UnknownResourceFault", message: fmt.Sprintf(format, args...)}
}

func swfFault(code, kind, message string) error {
	return &fault{kind: kind, code: code, message: message}
}

func swfInvalid(format string, args ...any) error {
	return Failure("ValidationException", fmt.Sprintf(format, args...))
}

func (q *request) swfNow() int64 { return q.e.cfg.Now().UnixMilli() }

func swfTime(ms int64) float64 { return float64(ms) / 1000 }

func (q *request) swfDomainARN(name string) string {
	return "arn:aws:swf::" + q.e.cfg.Account + ":/domain/" + name
}

func swfRandom(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return base64.StdEncoding.EncodeToString(buf)
}

// swfName applies the documented naming rule shared by domains, types,
// task lists, workflow and activity identifiers.
func swfName(field, value string) error {
	if value == "arn" || strings.ContainsAny(value, ":/|") {
		return swfInvalid("%s must not contain a colon, slash or vertical bar and must not be the string arn.", field)
	}
	for _, r := range value {
		if r < 0x20 || r >= 0x7f && r <= 0x9f {
			return swfInvalid("%s must not contain control characters.", field)
		}
	}
	return nil
}

func swfDomainName(field, value string) error {
	if err := swfName(field, value); err != nil {
		return err
	}
	if strings.TrimSpace(value) != value {
		return swfInvalid("%s must not start or end with whitespace.", field)
	}
	return nil
}

// swfCheck validates the naming rules of every identifier the request carries.
func swfCheck(op string, input map[string]any) error {
	if value, ok := input["name"].(string); ok {
		check := swfName
		if strings.HasSuffix(op, "Domain") {
			check = swfDomainName
		}
		if op != "ListWorkflowTypes" && op != "ListActivityTypes" || value != "" {
			if err := check("name", value); err != nil {
				return err
			}
		}
	}
	if value, ok := input["version"].(string); ok {
		if err := swfName("version", value); err != nil {
			return err
		}
	}
	for _, key := range []string{"domain", "workflowId"} {
		if value, ok := input[key].(string); ok {
			check := swfName
			if key == "domain" {
				check = swfDomainName
			}
			if err := check(key, value); err != nil {
				return err
			}
		}
	}
	for _, key := range []string{"taskList", "defaultTaskList", "workflowType", "activityType"} {
		if object, ok := input[key].(map[string]any); ok {
			for _, member := range []string{"name", "version"} {
				if value, ok := object[member].(string); ok {
					if err := swfName(key+"."+member, value); err != nil {
						return err
					}
				}
			}
		}
	}
	if object, ok := input["execution"].(map[string]any); ok {
		if value, ok := object["workflowId"].(string); ok {
			if err := swfName("execution.workflowId", value); err != nil {
				return err
			}
		}
	}
	return nil
}

// swfDuration validates a documented duration: whole seconds or NONE.
func swfDuration(field, value string, none bool) error {
	if value == "NONE" && none {
		return nil
	}
	if value == "" || strings.Trim(value, "0123456789") != "" {
		if none {
			return swfInvalid("%s must be a whole number of seconds or NONE.", field)
		}
		return swfInvalid("%s must be a whole number of seconds.", field)
	}
	return nil
}

func swfSeconds(value string) int64 {
	n, _ := strconv.ParseInt(value, 10, 64)
	return n
}

func swfPriority(value string) error {
	if value == "" {
		return nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < -2147483648 || n > 2147483647 {
		return swfInvalid("taskPriority must be an integer between -2147483648 and 2147483647.")
	}
	return nil
}

// swfPage describes a bounded page request.
type swfPage struct {
	size    int
	after   string
	reverse bool
}

type swfTokenBody struct {
	Operation string `json:"o"`
	Region    string `json:"r"`
	Scope     string `json:"s"`
	Key       string `json:"k"`
	Issued    int64  `json:"t"`
}

func (q *request) swfPage(scope string) (swfPage, error) {
	page := swfPage{size: swfPageDefault}
	if n, ok := q.input["maximumPageSize"].(int64); ok && n > 0 {
		page.size = int(n)
	}
	page.reverse, _ = q.input["reverseOrder"].(bool)
	token, _ := q.input["nextPageToken"].(string)
	if token == "" {
		return page, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	var body swfTokenBody
	if err != nil || json.Unmarshal(raw, &body) != nil {
		return page, swfInvalid("The nextPageToken is not valid.")
	}
	if q.e.cfg.Now().Sub(time.UnixMilli(body.Issued)) > swfTokenLifetime {
		return page, swfInvalid("Specified token has exceeded its maximum lifetime")
	}
	if body.Operation != q.op.Name || body.Region != q.region || body.Scope != swfScope(scope) {
		return page, swfInvalid("The nextPageToken does not belong to this request.")
	}
	page.after = body.Key
	return page, nil
}

func swfScope(scope string) string {
	sum := sha256.Sum256([]byte(scope))
	return hex.EncodeToString(sum[:8])
}

func (q *request) swfToken(scope, key string) string {
	raw, _ := json.Marshal(swfTokenBody{Operation: q.op.Name, Region: q.region, Scope: swfScope(scope), Key: key, Issued: q.swfNow()})
	return base64.RawURLEncoding.EncodeToString(raw)
}

// swfARNForms returns the domain ARN in both published forms: without a Region
// (the service authorization reference) and with one (the Developer Guide).
func (q *request) swfARNForms(resource string) []string {
	rest := strings.TrimPrefix(resource, "arn:aws:swf:")
	if i := strings.Index(rest, ":"); i >= 0 {
		rest = rest[i:]
	}
	return []string{"arn:aws:swf:" + rest, "arn:aws:swf:" + q.region + rest}
}

// swfPolicy is one view of the caller's policy, taken once per request.
type swfPolicy func(action, resource string) (string, error)

func (q *request) swfPolicyView() (swfPolicy, error) {
	if q.e.cfg.AuthorizeSnapshot != nil {
		snapshot, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
		if err != nil {
			return nil, err
		}
		if snapshot == nil {
			return nil, errors.New("SWF authorization received an empty policy snapshot")
		}
		return func(action, resource string) (string, error) { return snapshot(action, resource), nil }, nil
	}
	return func(action, resource string) (string, error) {
		return q.e.cfg.Authorize(q.ctx, q.principal, action, resource)
	}, nil
}

// swfEvaluate grants the domain when an Allow matches the Region form of the
// request's Region (arn:aws:swf:REGION:ACCOUNT:/domain/NAME, as the Developer
// Guide writes it) or the Region-less form of the service authorization
// reference. The Region-less form names no Region, so an Allow on it grants the
// domain in every Region: that is the simulator's reading of the reference, not
// verified against AWS. An explicit deny on any form wins. ListDomains is also
// granted by an allow on the model's own form, arn:aws:swf::ACCOUNT:domain/*,
// and no other operation is.
func (q *request) swfEvaluate(view swfPolicy, action, resource string) (string, error) {
	forms := q.swfARNForms(resource)
	if q.op.Name == "ListDomains" && action == "swf:ListDomains" {
		forms = append(forms, "arn:aws:swf::"+q.e.cfg.Account+":domain/*")
	}
	allowed := false
	for _, arn := range forms {
		decision, err := view(action, arn)
		if err != nil {
			return "", err
		}
		switch decision {
		case "allowed":
			allowed = true
		case "implicitDeny", core.BoundaryDeny:
		default:
			return decision, nil
		}
	}
	if allowed {
		return "allowed", nil
	}
	return "implicitDeny", nil
}

func (q *request) swfAuthorize(resource string) error {
	view, err := q.swfPolicyView()
	if err != nil {
		return err
	}
	return q.swfAuthorizeWith(view, resource)
}

func (q *request) swfAuthorizeWith(view swfPolicy, resource string) error {
	decision, err := q.swfEvaluate(view, "swf:"+q.op.action(), resource)
	if err != nil {
		return err
	}
	return q.checkDecision(decision)
}

// swfRun authorizes the action on the resource, then runs the body in one
// transaction. A refused call rolls back.
func (q *request) swfRun(resource, settle string, body func(tx *sql.Tx) (map[string]any, error)) (map[string]any, error) {
	if err := q.swfAuthorize(resource); err != nil {
		return nil, err
	}
	return q.swfTransact(settle, body)
}

func (q *request) swfTransact(settle string, body func(tx *sql.Tx) (map[string]any, error)) (map[string]any, error) {
	if settle != "" {
		// Deadlines that passed are settled and persisted whether or not the
		// request itself is then refused: they follow the clock, not the request.
		err := q.commit(func(tx *sql.Tx) error {
			d, err := swfLoadDomain(tx, q.region, settle)
			var f *fault
			if errors.As(err, &f) && f.code == "UnknownResourceFault" {
				return nil
			}
			if err != nil {
				return err
			}
			return swfSettleDomain(tx, d, q.region, q.swfNow())
		})
		if err != nil {
			return nil, err
		}
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		var err error
		out, err = body(tx)
		return err
	})
	return out, err
}

// ---- domains and tags ----

type swfDomain struct {
	name, status, description, retention string
	tags                                 map[string]string
	created                              int64
	deprecated                           sql.NullInt64
}

func swfLoadDomain(tx *sql.Tx, region, name string) (*swfDomain, error) {
	d := &swfDomain{name: name}
	var tags string
	err := tx.QueryRow(`SELECT status, description, retention, tags, created_ms, deprecated_ms FROM swf_domains WHERE region=? AND name=?`, region, name).
		Scan(&d.status, &d.description, &d.retention, &tags, &d.created, &d.deprecated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, swfNotFound("Unknown domain: %s", name)
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(tags), &d.tags); err != nil {
		return nil, fmt.Errorf("stored SWF domain tags are damaged: %w", err)
	}
	return d, nil
}

func (d *swfDomain) retentionMs() int64 {
	if d.retention == "NONE" {
		return 0
	}
	return swfSeconds(d.retention) * 86400 * 1000
}

func (q *request) swfInfo(d *swfDomain) map[string]any {
	out := map[string]any{"name": d.name, "status": d.status, "arn": q.swfDomainARN(d.name)}
	if d.description != "" {
		out["description"] = d.description
	}
	return out
}

func swfSaveTags(tx *sql.Tx, region, name string, tags map[string]string) error {
	raw, _ := json.Marshal(tags)
	_, err := tx.Exec(`UPDATE swf_domains SET tags=? WHERE region=? AND name=?`, string(raw), region, name)
	return err
}

func swfTagList(tags map[string]string) []any {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, map[string]any{"key": k, "value": tags[k]})
	}
	return out
}

func swfTagChars(text string) bool {
	for _, r := range text {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsSpace(r) && !strings.ContainsRune("_.:/=+-@", r) {
			return false
		}
	}
	return true
}

func swfTags(list []any) (map[string]string, error) {
	out := map[string]string{}
	for _, item := range list {
		tag := item.(map[string]any)
		key, _ := tag["key"].(string)
		value, _ := tag["value"].(string)
		if !swfTagChars(key) || !swfTagChars(value) {
			return nil, swfInvalid("Tags may only contain unicode letters, digits, whitespace, or these symbols: _ . : / = + - @")
		}
		out[key] = value
	}
	return out, nil
}

// swfDomainFromARN returns the domain name of an SWF domain ARN in either
// published form. An ARN of another account or Region names no domain here.
func (q *request) swfDomainFromARN(arn string) (string, error) {
	rest, ok := strings.CutPrefix(arn, "arn:aws:swf:")
	if !ok {
		return "", swfInvalid("resourceArn must be the ARN of an SWF domain.")
	}
	region, rest, ok := strings.Cut(rest, ":")
	if !ok {
		return "", swfInvalid("resourceArn must be the ARN of an SWF domain.")
	}
	account, path, ok := strings.Cut(rest, ":/domain/")
	if !ok || account == "" || path == "" || strings.ContainsAny(path, ":/") {
		return "", swfInvalid("resourceArn must be the ARN of an SWF domain.")
	}
	if account != q.e.cfg.Account || region != "" && region != q.region {
		return "", nil
	}
	return path, nil
}

func (q *request) swfDomains() (map[string]any, error) {
	region := q.region
	switch q.op.Name {
	case "RegisterDomain":
		name, _ := q.input["name"].(string)
		retention, _ := q.input["workflowExecutionRetentionPeriodInDays"].(string)
		if err := swfDuration("workflowExecutionRetentionPeriodInDays", retention, true); err != nil {
			return nil, err
		}
		if retention != "NONE" && swfSeconds(retention) > 90 {
			return nil, swfInvalid("workflowExecutionRetentionPeriodInDays must be NONE or at most 90.")
		}
		list, _ := q.input["tags"].([]any)
		tags, err := swfTags(list)
		if err != nil {
			return nil, err
		}
		if len(tags) > swfMaxTags {
			return nil, swfFault("TooManyTagsFault", "tags", "A domain may carry at most 50 tags.")
		}
		description, _ := q.input["description"].(string)
		return q.swfRun(q.swfDomainARN(name), "", func(tx *sql.Tx) (map[string]any, error) {
			var exists int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM swf_domains WHERE region=? AND name=?`, region, name).Scan(&exists); err != nil {
				return nil, err
			}
			if exists > 0 {
				return nil, swfFault("DomainAlreadyExistsFault", "conflict", "Domain already exists: "+name)
			}
			var count int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM swf_domains WHERE region=?`, region).Scan(&count); err != nil {
				return nil, err
			}
			if count >= swfMaxDomains {
				return nil, swfFault("LimitExceededFault", "limit", "The simulator keeps at most 100 domains per Region.")
			}
			raw, _ := json.Marshal(tags)
			_, err := tx.Exec(`INSERT INTO swf_domains(region,name,status,description,retention,tags,created_ms) VALUES(?,?,?,?,?,?,?)`,
				region, name, "REGISTERED", description, retention, string(raw), q.swfNow())
			return nil, err
		})
	case "ListDomains":
		status, _ := q.input["registrationStatus"].(string)
		scope := status
		page, err := q.swfPage(scope)
		if err != nil {
			return nil, err
		}
		return q.swfRun("arn:aws:swf::"+q.e.cfg.Account+":/domain/*", "", func(tx *sql.Tx) (map[string]any, error) {
			order := "ASC"
			if page.reverse {
				order = "DESC"
			}
			rows, err := tx.Query(`SELECT name FROM swf_domains WHERE region=? AND status=? ORDER BY name `+order, region, status)
			if err != nil {
				return nil, err
			}
			var names []string
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					rows.Close()
					return nil, err
				}
				names = append(names, name)
			}
			if err := rows.Err(); err != nil {
				return nil, err
			}
			rows.Close()
			keys := names
			names, next := swfWindow(keys, func(k string) string { return k }, page, page.reverse)
			infos := make([]any, 0, len(names))
			for _, name := range names {
				d, err := swfLoadDomain(tx, region, name)
				if err != nil {
					return nil, err
				}
				infos = append(infos, q.swfInfo(d))
			}
			out := map[string]any{"domainInfos": infos}
			if next != "" {
				out["nextPageToken"] = q.swfToken(scope, next)
			}
			return out, nil
		})
	case "TagResource", "UntagResource", "ListTagsForResource":
		arn, _ := q.input["resourceArn"].(string)
		name, err := q.swfDomainFromARN(arn)
		if err != nil {
			return nil, err
		}
		var add map[string]string
		if q.op.Name == "TagResource" {
			list, _ := q.input["tags"].([]any)
			if add, err = swfTags(list); err != nil {
				return nil, err
			}
		}
		return q.swfRun(arn, "", func(tx *sql.Tx) (map[string]any, error) {
			if name == "" {
				return nil, swfNotFound("Unknown resource: %s", arn)
			}
			d, err := swfLoadDomain(tx, region, name)
			if err != nil {
				return nil, err
			}
			switch q.op.Name {
			case "ListTagsForResource":
				return map[string]any{"tags": swfTagList(d.tags)}, nil
			case "TagResource":
				for k, v := range add {
					d.tags[k] = v
				}
				if len(d.tags) > swfMaxTags {
					return nil, swfFault("TooManyTagsFault", "tags", "A domain may carry at most 50 tags.")
				}
			default:
				keys, _ := q.input["tagKeys"].([]any)
				for _, k := range keys {
					delete(d.tags, k.(string))
				}
			}
			return nil, swfSaveTags(tx, region, name, d.tags)
		})
	}
	name, _ := q.input["name"].(string)
	return q.swfRun(q.swfDomainARN(name), "", func(tx *sql.Tx) (map[string]any, error) {
		d, err := swfLoadDomain(tx, region, name)
		if err != nil {
			return nil, err
		}
		switch q.op.Name {
		case "DescribeDomain":
			return map[string]any{"domainInfo": q.swfInfo(d), "configuration": map[string]any{"workflowExecutionRetentionPeriodInDays": d.retention}}, nil
		case "DeprecateDomain":
			if d.status == "DEPRECATED" {
				return nil, swfFault("DomainDeprecatedFault", "conflict", "Domain already deprecated: "+name)
			}
			_, err = tx.Exec(`UPDATE swf_domains SET status='DEPRECATED', deprecated_ms=? WHERE region=? AND name=?`, q.swfNow(), region, name)
		default:
			if d.status == "REGISTERED" {
				return nil, swfFault("DomainAlreadyExistsFault", "conflict", "Domain is not deprecated: "+name)
			}
			_, err = tx.Exec(`UPDATE swf_domains SET status='REGISTERED', deprecated_ms=NULL WHERE region=? AND name=?`, region, name)
		}
		return nil, err
	})
}

// swfWindow cuts one page out of an ordered key list. after is the last key of
// the previous page in the same order; next is the token key of the last
// returned item when more remain.
func swfWindow[T any](items []T, key func(T) string, page swfPage, reverse bool) ([]T, string) {
	start := 0
	if page.after != "" {
		start = len(items)
		for i, item := range items {
			k := key(item)
			if (!reverse && k > page.after) || (reverse && k < page.after) {
				start = i
				break
			}
		}
	}
	end := start + page.size
	if end >= len(items) {
		return items[start:], ""
	}
	return items[start:end], key(items[end-1])
}

func swfParseInt(value string) (int64, error) { return strconv.ParseInt(value, 10, 64) }
