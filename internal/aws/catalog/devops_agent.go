package catalog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// AWS DevOps Agent (devops-agent, now called AWS Ops Agent): the configuration
// of an agent space. An agent space, its assets, its triggers and its backlog
// tasks are records. No agent runs here: nothing is investigated or evaluated,
// no trigger fires and no task starts. What only an agent could produce
// (executions, journal records, goals and recommendations) is an empty list,
// and the operations that would need an agent or a connected service answer
// UnknownOperationException with HTTP 501.
// docs/aws-devops-agent.md lists the rules and where they come from.
const daModel = "devops-agent"

const (
	// The quotas of the user guide.
	daSpaceLimit = 100
	// Bounds of the simulator.
	daTriggerLimit = 100
	daTaskLimit    = 1000

	daSpaceKind   = "agentSpace"
	daAssetKind   = "asset"
	daTriggerKind = "trigger"
	daTaskKind    = "backlogTask"

	daSpaceARN = "arn:{partition}:aidevops:{region}:{account}:agentspace/"
	// A new task waits for an agent, and there is none.
	daWaiting  = "PENDING_START"
	daCanceled = "CANCELED"
	// No trigger fires, so none has the status Active.
	daPaused = "Inactive"
)

// daRegions are the Regions of "Supported Regions" in the user guide.
var daRegions = map[string]bool{"us-east-1": true, "us-east-2": true, "us-west-2": true, "ca-central-1": true, "sa-east-1": true, "ap-south-1": true,
	"ap-southeast-1": true, "ap-southeast-2": true, "ap-northeast-1": true, "ap-northeast-2": true, "eu-central-1": true, "eu-west-1": true, "eu-west-2": true,
	"eu-west-3": true, "eu-north-1": true, "us-gov-west-1": true}

var daCustomAgent = regexp.MustCompile(`^custom:([a-zA-Z0-9_.-]{1,128})$`)

var devopsAgent = &Service{
	Model: daModel, Title: "AWS DevOps Agent", IAMPrefix: "aidevops", Issues: []int{197},
	Resources: []*Resource{
		{Kind: daSpaceKind, Shape: "AgentSpace", ARN: daSpaceARN + "{id}", ID: "uuid", IDMember: "agentSpaceId", NameMember: "name", IdentityOnly: true, Limit: daSpaceLimit, Cascade: true, TagOnCreate: "TagResource",
			Generate: map[string]any{"createdAt": "$now", "updatedAt": "$now"}},
		// An operation inside a space is authorized on the space.
		{Kind: daAssetKind, Shape: "Asset", ARN: daSpaceARN + "{parent}/asset/{id}", ID: "uuid", IDMember: "assetId", Parent: daSpaceKind, IdentityOnly: true, Limit: daAssetLimit},
		{Kind: daTriggerKind, Shape: "Trigger", ARN: daSpaceARN + "{parent}/trigger/{id}", ID: "uuid", IDMember: "triggerId", Parent: daSpaceKind, ParentMember: "agentSpaceId", IdentityOnly: true, Limit: daTriggerLimit,
			Generate: map[string]any{"agentSpaceId": "$parentId", "status": daPaused, "createdAt": "$now", "updatedAt": "$now"}, InitDocument: daDeriveSchedule, CheckCreate: daTriggerAgent},
		// AWS gives a task no ARN: this one is an identity of the store only.
		{Kind: daTaskKind, Shape: "Task", ARN: daSpaceARN + "{parent}/task/{id}", ID: "uuid", IDMember: "taskId", Parent: daSpaceKind, ParentMember: "agentSpaceId", IdentityOnly: true, Limit: daTaskLimit,
			Aliases: map[string]string{"taskStatus": "status"}, Token: "version", TokenID: "counter", Generate: map[string]any{"agentSpaceId": "$parentId", "status": daWaiting, "createdAt": "$now", "updatedAt": "$now"}},
	},
	Ops: []Op{
		{Name: "CreateAgentSpace", Kind: Create, Resource: daSpaceKind, Check: daCheckSpace},
		{Name: "GetAgentSpace", Kind: Read, Resource: daSpaceKind, Lookup: "agentSpaceId", Accept: []string{"includedData"}},
		{Name: "ListAgentSpaces", Kind: List, Resource: daSpaceKind, ListRequiresWildcard: true, Accept: []string{"includedData"}},
		{Name: "UpdateAgentSpace", Kind: Update, Resource: daSpaceKind, Lookup: "agentSpaceId", Touch: []string{"updatedAt"},
			Fields: []string{"name", "description", "locale", "preferences", "awsSourceMode"}},
		{Name: "DeleteAgentSpace", Kind: Delete, Resource: daSpaceKind, Lookup: "agentSpaceId", IdempotentDelete: true},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn", Check: agentTagged},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Check: agentTagged},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn", Check: agentTagged},

		{Name: "ListAssetTypes", Kind: Native, Handle: (*request).daListAssetTypes},
		{Name: "CreateAsset", Kind: Native, BodyLimit: daAssetBody, Handle: daAssetWrite(daAssetChange, daGetAsset)},
		{Name: "GetAsset", Kind: Read, Resource: daAssetKind, Parent: "agentSpaceId", Lookup: "assetId", Described: true, Handle: daAssetRead(daGetAsset)},
		{Name: "ListAssets", Kind: List, Resource: daAssetKind, Parent: "agentSpaceId", AuthorizeParent: true, Filters: map[string]string{"assetType": "assetType"},
			Accept: []string{"updatedAfter", "updatedBefore"}, Keep: daUpdatedBetween},
		{Name: "UpdateAsset", Kind: Native, BodyLimit: daAssetBody, Handle: daAssetWrite(daAssetChange, daGetAsset)},
		{Name: "DeleteAsset", Kind: Delete, Resource: daAssetKind, Parent: "agentSpaceId", Lookup: "assetId", AuthorizeParent: true, CheckDelete: daAssetUnused, Record: daDeleteMemories},
		{Name: "ListAssetVersions", Kind: Native, Handle: daAssetRead(daListVersions)},
		{Name: "GetAssetContent", Kind: Native, Handle: daGetContent},
		{Name: "CreateAssetFile", Kind: Native, BodyLimit: daAssetBody, Handle: daAssetWrite(daCreateFile, daGetFile)},
		{Name: "GetAssetFile", Kind: Native, Handle: daAssetRead(daGetFile)},
		{Name: "ListAssetFiles", Kind: Native, Handle: daAssetRead(daListFiles)},
		{Name: "UpdateAssetFile", Kind: Native, BodyLimit: daAssetBody, Handle: daAssetWrite(daUpdateFile, daGetFile)},
		{Name: "DeleteAssetFile", Kind: Native, Handle: daAssetWrite(daDeleteFile, daDone)},

		{Name: "CreateTrigger", Kind: Create, Resource: daTriggerKind, Parent: "agentSpaceId", AuthorizeParent: true, Check: daCheckTrigger},
		{Name: "GetTrigger", Kind: Read, Resource: daTriggerKind, Parent: "agentSpaceId", Lookup: "triggerId", AuthorizeParent: true},
		{Name: "ListTriggers", Kind: List, Resource: daTriggerKind, Parent: "agentSpaceId", AuthorizeParent: true, Filters: map[string]string{"status": "status"}},
		{Name: "UpdateTrigger", Kind: Update, Resource: daTriggerKind, Parent: "agentSpaceId", Lookup: "triggerId", AuthorizeParent: true, Fields: []string{"status"},
			Accept: []string{"clientToken"}, Replay: true, Touch: []string{"updatedAt"}, Check: daCheckStatus},
		{Name: "DeleteTrigger", Kind: Delete, Resource: daTriggerKind, Parent: "agentSpaceId", Lookup: "triggerId", AuthorizeParent: true},

		{Name: "CreateBacklogTask", Kind: Create, Resource: daTaskKind, Parent: "agentSpaceId", AuthorizeParent: true, Check: daCheckTask, Record: daRoomForTask},
		{Name: "GetBacklogTask", Kind: Read, Resource: daTaskKind, Parent: "agentSpaceId", Lookup: "taskId", AuthorizeParent: true},
		{Name: "ListBacklogTasks", Kind: List, Resource: daTaskKind, Parent: "agentSpaceId", Described: true, Check: daCheckTaskList, Handle: daReads(daListTasks)},
		{Name: "UpdateBacklogTask", Kind: Update, Resource: daTaskKind, Parent: "agentSpaceId", Lookup: "taskId", AuthorizeParent: true, Fields: []string{"taskStatus"},
			Accept: []string{"clientToken"}, Replay: true, Touch: []string{"updatedAt"}, Check: daCheckCancel},

		{Name: "ListExecutions", Kind: Native, Handle: daReads(daNoExecutions)},
		{Name: "ListJournalRecords", Kind: Native, Handle: daReads(daMissingExecution)},
		{Name: "ListGoals", Kind: Native, Handle: daReads(daNothing("goals"))},
		{Name: "ListRecommendations", Kind: Native, Handle: daReads(daNothing("recommendations"))},
		{Name: "ListAssociations", Kind: Native, Handle: daReads(daNothing("associations"))},
		{Name: "GetAccountUsage", Kind: Native, Handle: (*request).daAccountUsage},
	},
	Bounds: []string{
		"Agent spaces, assets, triggers and backlog tasks are records. No agent runs: nothing is investigated, evaluated or tested, and no setting, skill, instruction or memory has an effect. ListGoals, ListRecommendations, ListExecutions and ListAssociations are empty, ListJournalRecords finds no execution, and GetAccountUsage reports 0 hours without a limit for the current calendar month in UTC.",
		"A trigger never fires, so its status is always Inactive, also if a create leaves it out; Active is refused. Only type TIME_BASED with the action create:task for a custom agent of the same space is taken; a prompt is refused, because its member is not documented. The schedule expression is checked and, for a spec, derived.",
		"A backlog task stays PENDING_START. UpdateBacklogTask takes only CANCELED: every other status would say that an agent has worked. taskType RELEASE_TESTING and a reference are refused, the first as in AWS and the second because it needs an association.",
		"Not served: chats and messages, services and associations, private connections, webhooks, the operator app, approval actions, and changes to goals and recommendations.",
		"Refused: kmsKeyArn (nothing is encrypted with a customer key) and content.sourceUrl (the simulator fetches nothing). elevatedActionsEnabled and awsSourceMode are recorded only. includedData changes nothing.",
		"An uploaded file or zip archive is checked and kept, never run or written to a disk path. An asset holds at most 6291456 bytes after expansion (a text 1572864 bytes) and a skill at most 100 files; an archive has at most 200 entries with its folders; every other type holds exactly one file. A path has no empty segment, . or .., and an archive with a link, an encrypted entry, the same path twice or a scripts/ directory is refused.",
		"The metadata of each asset type is checked as the user guide describes it. An unknown key is refused, status is dropped for every type but skill, and nobody connects to target_url or reads credentials_secret_arn. A target_url with a user name or a password is refused. A text file in an archive is returned as text if it is UTF-8 without NUL.",
		"Every change of an asset or of one of its files makes a new version of the asset; AWS documents that for UpdateAsset and UpdateAssetFile. The last 50 versions are kept, and files of an asset with the same content share it. A list of versions or files is in order of creation.",
		"The name of a custom agent and of a memory store is unique in its space, and a space has one agents_md for each agent type. An asset that a custom agent or a trigger names cannot be deleted. Deleting a memory store deletes its memories.",
		"A Region holds 100 agent spaces. A space holds 200 skills, 200 custom agents with 200 skills each, 50 memory stores with 200 memories each, 2000 assets, 100 triggers and 1000 tasks; a new task then replaces the oldest canceled one. The files and versions of all assets together take at most 64 MiB. The descriptions of ListAssetTypes are the simulator's.",
		"A client token is compared for 8 hours in CreateAgentSpace and for 24 hours elsewhere. A repeated request whose resource or asset version is gone answers ConflictException.",
		"IAM checks every operation in a space on the agent space, and ListAgentSpaces, ListAssetTypes and GetAccountUsage on *. CreateAgentSpace with tags also needs aidevops:TagResource. IAM condition keys are not evaluated.",
		"The service is served in the Regions of the user guide.",
	},
}

// ----- agent spaces -----

func daCheckSpace(input map[string]any) error {
	if input["kmsKeyArn"] != nil {
		return invalid("kmsKeyArn is not supported: the simulator does not encrypt with a customer key.")
	}
	return nil
}

// daReads makes the handler of an operation that reads one space.
func daReads(step agentStep) func(*request) (map[string]any, error) {
	return agentReads(daSpaceKind, "agentSpaceId", step)
}

// ----- triggers -----

func daCheckStatus(input map[string]any) error {
	if status, sent := input["status"]; sent && status != daPaused {
		return invalid("status must be %s: no trigger fires in the simulator, so none can be active.", daPaused)
	}
	return nil
}

func daCheckTrigger(input map[string]any) error {
	if input["type"] != "TIME_BASED" {
		return invalid("type must be TIME_BASED: an event trigger needs a webhook, and the simulator serves none.")
	}
	schedule, _ := lookupPath(input, "condition.schedule").(map[string]any)
	expression, plain := schedule["expression"].(string)
	spec, structured := schedule["spec"].(map[string]any)
	if plain == structured {
		return invalid("condition.schedule needs exactly one of expression and spec.")
	}
	if structured {
		expression = daExpression(spec)
	}
	if err := daCheckExpression(expression); err != nil {
		return err
	}
	action, _ := input["action"].(map[string]any)
	task, _ := action["task"].(map[string]any)
	agent := dataText(task["agent"])
	if len(action) != 2 || action["actionType"] != "create:task" || len(task) != 1 || len(agent) > 200 || !daCustomAgent.MatchString(agent) {
		return invalid(`action must be {"actionType": "create:task", "task": {"agent": "custom:<assetId>"}}.`)
	}
	return daCheckStatus(input)
}

// daCheckExpression takes the two forms of the user guide.
func daCheckExpression(expression string) error {
	if rate := scheduleRate.FindStringSubmatch(expression); rate != nil {
		value, _ := strconv.Atoi(rate[1])
		if value < 1 || time.Duration(value) > scheduleMaxRate/scheduleUnits[rate[2]] {
			return invalid("The rate of a schedule must be a period of 1 minute to 100 years.")
		}
		return nil
	}
	if _, err := parseCron(expression); err != nil {
		return invalid("A schedule must have the form rate(value unit) or cron(minutes hours day-of-month month day-of-week year): %v.", err)
	}
	return nil
}

// daExpression derives the expression of a structured schedule. The one of a
// time range is anchored at startAfter.
func daExpression(spec map[string]any) string {
	if cron, ok := spec["cron"].(map[string]any); ok {
		return dataText(cron["expression"])
	}
	at := dataText(lookupPath(spec, "timeRange.startAfter"))
	if len(at) != 5 {
		return ""
	}
	hour, _ := strconv.Atoi(at[:2])
	minute, _ := strconv.Atoi(at[3:])
	month, week := "*", "?"
	if day := dataText(lookupPath(spec, "timeRange.recurrence.weekly.dayOfWeek")); len(day) > 3 {
		month, week = "?", day[:3]
	} else if day, ok := Number(lookupPath(spec, "timeRange.recurrence.monthly.dayOfMonth")); ok {
		month = strconv.Itoa(int(day))
	}
	return fmt.Sprintf("cron(%d %d %s * %s *)", minute, hour, month, week)
}

// daDeriveSchedule adds the expression that a response always has.
func daDeriveSchedule(document map[string]any) {
	schedule, _ := lookupPath(document, "condition.schedule").(map[string]any)
	if spec, ok := schedule["spec"].(map[string]any); ok {
		schedule["expression"] = daExpression(spec)
	}
}

// daTriggerAgent finds the custom agent that a new trigger names.
func daTriggerAgent(tx querier, r row) error {
	named := daCustomAgent.FindStringSubmatch(dataText(lookupPath(r.Document, "action.task.agent")))
	if named == nil {
		return invalid("The action names no custom agent.")
	}
	return daNamed(tx, r.Region, r.Parent, "custom_agent", named[1])
}

// ----- backlog tasks -----

var daPriorities = []string{"CRITICAL", "HIGH", "MEDIUM", "LOW", "MINIMAL"}

func daCheckTask(input map[string]any) error {
	if input["taskType"] == "RELEASE_TESTING" {
		return invalid("A task of type RELEASE_TESTING cannot be created.")
	}
	if input["reference"] != nil {
		return invalid("reference.associationId names no association of the agent space: the simulator serves no associations.")
	}
	return nil
}

// daRoomForTask drops the oldest canceled task of a full space: no operation
// deletes a task, so canceled ones would block the space for good.
func daRoomForTask(q *request, tx *sql.Tx, r *row) error {
	held, err := countKind(tx, daModel, r.Region, daTaskKind, r.Parent)
	if err != nil || held < daTaskLimit {
		return err
	}
	_, err = tx.Exec(`DELETE FROM aws_catalog_resources WHERE arn=(SELECT arn FROM aws_catalog_resources
		WHERE service=? AND region=? AND kind=? AND parent=? AND json_extract(document,'$.status')=? ORDER BY seq LIMIT 1)`, daModel, r.Region, daTaskKind, r.Parent, daCanceled)
	return err
}

func daCheckCancel(input map[string]any) error {
	if input["taskStatus"] != daCanceled {
		return invalid("taskStatus must be CANCELED: no agent works on a task in the simulator, so it reaches no other status.")
	}
	return nil
}

// daCheckTaskList applies the restrictions of ListBacklogTasks.
func daCheckTaskList(input map[string]any) error {
	filter, _ := input["filter"].(map[string]any)
	priority, status, kind := filter["priority"] != nil, filter["status"] != nil, filter["taskType"] != nil
	timed := filter["createdAfter"] != nil || filter["createdBefore"] != nil
	switch {
	case priority && status && !kind:
		return invalid("Tasks cannot be filtered by priority and status without a taskType.")
	case input["sortField"] == "PRIORITY" && timed:
		return invalid("Tasks cannot be sorted by priority with createdAfter or createdBefore.")
	case input["sortField"] == "PRIORITY" && (priority || status) && !kind:
		return invalid("Tasks that are filtered by priority or status alone can only be sorted by creation time.")
	}
	return nil
}

func daListTasks(q *request, tx *sql.Tx, space row) (map[string]any, error) {
	tasks, err := list(tx, daModel, q.region, daTaskKind, space.ID)
	if err != nil {
		return nil, err
	}
	filter, _ := q.input["filter"].(map[string]any)
	tasks = slices.DeleteFunc(tasks, func(r row) bool {
		for _, member := range []string{"priority", "status", "taskType"} {
			if wanted, ok := filter[member].([]any); ok && !slices.Contains(wanted, r.Document[member]) {
				return true
			}
		}
		// No task is linked to another one here.
		return filter["primaryTaskId"] != nil || !daBetween(r.Document["createdAt"], filter["createdAfter"], filter["createdBefore"])
	})
	place := func(r row) int64 { return r.Seq }
	if q.input["sortField"] == "PRIORITY" {
		// The most urgent task has the highest place, as the newest one has.
		place = func(r row) int64 {
			return int64(len(daPriorities)-slices.Index(daPriorities, dataText(r.Document["priority"])))<<48 + r.Seq
		}
	}
	return agentPage(q, "tasks", tasks, place, q.input["order"] != "ASC", func(r row) any { return r.Document })
}

// daBetween tells whether a stored time is at or after one bound and before the
// other. A bound that the request leaves out is met.
func daBetween(at, after, before any) bool {
	moment, err := time.Parse(time.RFC3339Nano, dataText(at))
	if err != nil {
		return false
	}
	from, bounded := after.(time.Time)
	until, limited := before.(time.Time)
	return (!bounded || !moment.Before(from)) && (!limited || moment.Before(until))
}

// ----- what an agent would produce -----

func daNothing(member string) agentStep {
	return func(q *request, _ *sql.Tx, _ row) (map[string]any, error) {
		return agentPage(q, member, []any{}, func(any) int64 { return 0 }, false, func(item any) any { return item })
	}
}

func daNoExecutions(q *request, tx *sql.Tx, space row) (map[string]any, error) {
	if _, err := q.agentFind(tx, daTaskKind, space.ID, dataText(q.input["taskId"])); err != nil {
		return nil, err
	}
	return daNothing("executions")(q, tx, space)
}

func daMissingExecution(q *request, _ *sql.Tx, _ row) (map[string]any, error) {
	return nil, agentMissing("execution", dataText(q.input["executionId"]))
}

// daAccountUsage reports what is true here: no agent has worked in this month,
// and -1 says that no limit is enforced.
func (q *request) daAccountUsage() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	now := q.now()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	out := map[string]any{"usagePeriodStartTime": start.Format(time.RFC3339Nano), "usagePeriodEndTime": start.AddDate(0, 1, 0).Format(time.RFC3339Nano)}
	for _, hours := range []string{"Investigation", "Evaluation", "SystemLearning", "OnDemand", "Grader"} {
		out["monthlyAccount"+hours+"Hours"] = map[string]any{"limit": json.Number("-1"), "usage": json.Number("0")}
	}
	return q.agentAnswer(out, nil)
}
