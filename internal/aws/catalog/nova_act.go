package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Amazon Nova Act (nova-act): the workflow definitions, runs, sessions and acts
// that a client records about its browser automation. The client itself moves a
// run and an act to their end (UpdateWorkflowRun, UpdateAct). The model that
// chooses the next browser action (InvokeActStep) does not exist here.
// docs/aws-nova-act.md lists every choice.
const (
	novaActModel = "nova-act"
	// novaActRegion is the one Region of "Availability" in the user guide.
	novaActRegion = "us-east-1"
	// The non-adjustable quotas of "Quotas for Nova Act" in the user guide.
	novaActRunTimeout = 7 * 24 * time.Hour
	novaActActTimeout = 24 * time.Hour
)

// novaActPath is the way from a definition down to an act: each kind and the
// request member that identifies it.
var novaActPath = [][2]string{{"workflowDefinition", "workflowDefinitionName"}, {"workflowRun", "workflowRunId"}, {"session", "sessionId"}, {"act", "actId"}}

var novaAct = &Service{
	Model: novaActModel, Title: "Amazon Nova Act", IAMPrefix: "nova-act", Issues: []int{178}, Preflight: novaActWithin,
	Resources: []*Resource{
		{Kind: "workflowDefinition", Shape: "GetWorkflowDefinitionResponse", Summary: "WorkflowDefinitionSummary", ID: "name",
			ARN:       "arn:{partition}:nova-act:{region}:{account}:workflow-definition/{name}",
			ARNMember: "arn", NameMember: "name", Unique: true, Limit: 1000, Cascade: true,
			Generate: map[string]any{"status": "ACTIVE", "createdAt": "$now", "workflowDefinitionArn": "$arn", "workflowDefinitionName": "$name"}},
		{Kind: "workflowRun", Shape: "GetWorkflowRunResponse", Summary: "WorkflowRunSummary", ID: "uuid", Parent: "workflowDefinition",
			ARN:       "arn:{partition}:nova-act:{region}:{account}:workflow-definition/{parent}/workflow-run/{id}",
			ARNMember: "workflowRunArn", IDMember: "workflowRunId", Limit: 1000, Cascade: true,
			Generate: map[string]any{"status": "RUNNING", "startedAt": "$now"}, At: novaActExpires(novaActRunTimeout)},
		// AWS gives a session and an act no ARN. Theirs are only keys in the store,
		// below the ARN of the run; novaActAdd completes the one of an act.
		{Kind: "session", Shape: "SessionSummary", ID: "uuid", Parent: "workflowRun", IDMember: "sessionId", Cascade: true,
			ARN: "arn:{partition}:nova-act:{region}:{account}:workflow-definition/{grandparent}/workflow-run/{parent}/session/{id}"},
		{Kind: "act", Shape: "ActSummary", ID: "uuid", Parent: "session", IDMember: "actId", Limit: 200,
			ARN:      "arn:{partition}:nova-act:{region}:{account}:session/{parent}/act/{id}",
			Generate: map[string]any{"status": "RUNNING", "startedAt": "$now"}, At: novaActExpires(novaActActTimeout)},
	},
	Ops: []Op{
		{Name: "CreateWorkflowDefinition", Kind: Create, Resource: "workflowDefinition", Check: novaActDefined},
		{Name: "GetWorkflowDefinition", Kind: Read, Resource: "workflowDefinition", Lookup: "workflowDefinitionName"},
		{Name: "ListWorkflowDefinitions", Kind: List, Resource: "workflowDefinition", ListRequiresWildcard: true, Order: "Ascending"},
		{Name: "DeleteWorkflowDefinition", Kind: Delete, Resource: "workflowDefinition", Lookup: "workflowDefinitionName",
			Record: novaActClear, Set: map[string]any{"status": "DELETING"}},
		{Name: "CreateWorkflowRun", Kind: Create, Resource: "workflowRun", Parent: "workflowDefinitionName", AuthorizeEach: novaActDefinitionARN,
			Accept: []string{"clientInfo"}, Check: novaActStarted},
		{Name: "GetWorkflowRun", Kind: Read, Resource: "workflowRun", Parent: "workflowDefinitionName", Lookup: "workflowRunId", AuthorizeEach: novaActRunARNs},
		{Name: "ListWorkflowRuns", Kind: List, Resource: "workflowRun", Parent: "workflowDefinitionName", AuthorizeEach: novaActDefinitionARN, Order: "Ascending"},
		{Name: "UpdateWorkflowRun", Kind: Update, Resource: "workflowRun", Parent: "workflowDefinitionName", Lookup: "workflowRunId", AuthorizeEach: novaActRunARNs,
			Fields: []string{"status"}, Check: novaActSettable, CheckUpdate: novaActFinal, Record: novaActEnd},
		{Name: "DeleteWorkflowRun", Kind: Delete, Resource: "workflowRun", Parent: "workflowDefinitionName", Lookup: "workflowRunId", AuthorizeEach: novaActRunARNs,
			Record: novaActClear, Set: map[string]any{"status": "DELETING"}},
		{Name: "CreateSession", Kind: Create, Resource: "session", Ancestor: "workflowDefinitionName", Parent: "workflowRunId", AuthorizeEach: novaActRunARNs, Record: novaActOpen},
		{Name: "ListSessions", Kind: List, Resource: "session", Ancestor: "workflowDefinitionName", Parent: "workflowRunId", AuthorizeEach: novaActRunARNs, Order: "Ascending"},
		{Name: "CreateAct", Kind: Create, Resource: "act", Parent: "sessionId", AuthorizeEach: novaActRunARNs,
			Accept: []string{"workflowDefinitionName", "workflowRunId", "task", "toolSpecs"}, Record: novaActAdd},
		{Name: "UpdateAct", Kind: Update, Resource: "act", Parent: "sessionId", Lookup: "actId", AuthorizeEach: novaActRunARNs, Fields: []string{"status"},
			Accept: []string{"workflowDefinitionName", "workflowRunId", "error"}, CheckUpdate: novaActFinal, Record: novaActEnd},
		{Name: "ListActs", Kind: List, Resource: "act", EveryParent: true, AuthorizeEach: novaActDefinitionARN, Order: "Ascending",
			Filters: map[string]string{"workflowDefinitionName": "workflowDefinitionName", "workflowRunId": "workflowRunId", "sessionId": "sessionId"}},
	},
	Bounds: []string{
		"No model and no browser runs. InvokeActStep, which asks the Nova Act model for the next browser action, returns UnknownOperationException with HTTP 501 and changes nothing, so an act never gets a step here. ListModels returns the same, because AWS does not document the compatibility versions that it must report.",
		"Workflow definitions, runs, sessions and acts are records that the client moves. A run and an act start RUNNING. UpdateWorkflowRun and UpdateAct set another status; SUCCEEDED, FAILED and TIMED_OUT are final. Setting the same final status again succeeds and changes nothing; any other status is refused with ValidationException and the reason InvalidStatus. The API reference does not document this refusal, so it is a simulator choice.",
		"A run becomes TIMED_OUT one week after its start and an act after 24 hours, the documented quotas, computed from the clock when it is read. CreateSession and CreateAct in a run that has ended return ConflictException, a simulator choice. The end of a run does not change the status of its acts.",
		"The task and the tool specifications of CreateAct, clientInfo of CreateWorkflowRun and the error of UpdateAct are checked and not stored, because no operation returns them. A task has at most 10,000 characters and an act at most 100 tools. The simulator takes a request of at most 256 KiB, so the AWS quota of 350 KB for the tool specifications of an act is never reached.",
		"exportConfig of CreateWorkflowDefinition and logGroupName of CreateWorkflowRun are refused with ValidationException: the simulator would export nothing to Amazon S3 and write no log. No answer has a traceLocation. modelId is stored as sent and is not compared with the models of AWS.",
		"The service is only in us-east-1, as the user guide states. Another Region is refused with ValidationException.",
		"DeleteWorkflowDefinition also deletes its runs, sessions and acts, and DeleteWorkflowRun its sessions and acts. Both answer DELETING and the records are gone at once.",
		"ListActs answers the acts of the workflow definition. workflowRunId and sessionId narrow the list, and an ID that does not exist gives an empty list, a simulator choice. Without sortOrder a list ascends by creation; AWS documents no default.",
		"The simulator allows 1,000 workflow definitions (the AWS quota is 100,000), 1,000 runs per definition, 100 sessions per run and 200 acts per session. One more definition, session or act returns ServiceQuotaExceededException with the quotaCode simulator-limit, which is not an AWS quota code. One more run returns ValidationException, because CreateWorkflowRun has no quota error in the model. Request rates are not limited.",
	},
}

// novaActInvalid is the modeled refusal of a request whose status or field is
// not allowed; reason is a value of ValidationExceptionReason.
func novaActInvalid(reason, format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...), fields: map[string]any{"reason": reason}}
}

func novaActDefined(in map[string]any) error {
	return refuseMembers(in, "ValidationException", "no workflow data exists that the simulator could export to Amazon S3.", "exportConfig")
}

func novaActStarted(in map[string]any) error {
	return refuseMembers(in, "ValidationException", "the simulator writes no workflow logs to CloudWatch Logs.", "logGroupName")
}

// novaActSettable refuses the status that only a deletion gives a run.
func novaActSettable(in map[string]any) error {
	if in["status"] == "DELETING" {
		return novaActInvalid("InvalidStatus", "status: use DeleteWorkflowRun to delete a workflow run.")
	}
	return nil
}

// novaActEnded reports a final status of a run or an act.
func novaActEnded(document map[string]any) bool {
	return slices.Contains([]string{"SUCCEEDED", "FAILED", "TIMED_OUT"}, dataText(document["status"]))
}

// novaActExpires ends a run or an act that is still open at its timeout.
func novaActExpires(timeout time.Duration) func(map[string]any, time.Time) {
	return func(document map[string]any, now time.Time) {
		started, err := time.Parse(time.RFC3339Nano, dataText(document["startedAt"]))
		if end := started.Add(timeout); err == nil && !novaActEnded(document) && !now.Before(end) {
			document["status"], document["endedAt"] = "TIMED_OUT", end.Format(time.RFC3339Nano)
		}
	}
}

// novaActFinal keeps a run or an act in the final status it has.
func novaActFinal(_ querier, previous, next row) error {
	if was := previous.Document["status"]; novaActEnded(previous.Document) && next.Document["status"] != was {
		return novaActInvalid("InvalidStatus", "status: the %s has ended with %s.", previous.Kind, was)
	}
	return nil
}

// novaActEnd notes when an update ended a run or an act.
func novaActEnd(q *request, _ *sql.Tx, r *row) error {
	if novaActEnded(r.Document) && r.Document["endedAt"] == nil {
		r.Document["endedAt"] = q.now().Format(time.RFC3339Nano)
	}
	return nil
}

// novaActDefinitionARN and novaActRunARNs are the resources that the service
// authorization reference requires for an operation.
func novaActDefinitionARN(q *request) []string {
	name := dataText(q.input["workflowDefinitionName"])
	return []string{q.formatARN(q.b.spec.resource("workflowDefinition"), name, name, nil)}
}

func novaActRunARNs(q *request) []string {
	id := dataText(q.input["workflowRunId"])
	return append(novaActDefinitionARN(q), q.formatARN(q.b.spec.resource("workflowRun"), id, id, &row{ID: dataText(q.input["workflowDefinitionName"])}))
}

// novaActWithin resolves what an operation on acts names above the act, each
// inside the one before it, so no act is reached through another run or
// definition. It authorizes first: a refused caller learns of nothing.
func novaActWithin(q *request) error {
	if q.op.Resource != "act" {
		return nil
	}
	if err := q.authorize(""); err != nil {
		return err
	}
	path := novaActPath[:3]
	if q.op.Kind == List {
		path = path[:1]
	}
	q.owner = nil
	for _, step := range path {
		id := dataText(q.input[step[1]])
		found, err := findBy(q.readStore(), novaActModel, q.region, step[0], parentID(q.owner), id, "id")
		if errors.Is(err, sql.ErrNoRows) {
			return q.missingResource(step[0], id, fmt.Sprintf("The %s %s does not exist.", step[0], id))
		}
		if err != nil {
			return err
		}
		q.owner = &found
	}
	return nil
}

// novaActOpen refuses a new session or act in a run that has ended.
func novaActOpen(q *request, tx *sql.Tx, _ *row) error {
	run, err := findARN(tx, novaActModel, novaActRunARNs(q)[1])
	id := dataText(q.input["workflowRunId"])
	if errors.Is(err, sql.ErrNoRows) {
		return q.missingResource("workflowRun", id, "The workflowRun "+id+" does not exist.")
	}
	if err != nil {
		return err
	}
	q.b.spec.resource("workflowRun").advance(run, q.now())
	if novaActEnded(run.Document) {
		return &fault{kind: "conflict", message: fmt.Sprintf("The workflowRun %s has ended with %s.", id, run.Document["status"]),
			fields: map[string]any{"resourceId": id, "resourceType": "workflowRun"}}
	}
	return nil
}

// novaActAdd stores the way to a new act with it, for ListActs and novaActClear.
func novaActAdd(q *request, tx *sql.Tx, r *row) error {
	r.ARN = q.owner.ARN + "/act/" + r.ID
	for _, step := range novaActPath[:3] {
		r.Document[step[1]] = q.input[step[1]]
	}
	return novaActOpen(q, tx, r)
}

// novaActClear deletes every session and act below a deleted definition or run.
func novaActClear(_ *request, tx *sql.Tx, r *row) error {
	below := r.ARN + "/"
	_, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind IN ('session','act') AND substr(arn,1,?)=?", r.Service, r.Region, len(below), below)
	return err
}

// novaActErrorFields names the resource of a refusal that does not name it
// yet: the last one on the path that the request gives.
func (q *request) novaActErrorFields(err error) error {
	var f *fault
	if err == nil || !errors.As(err, &f) || f.fields != nil {
		return err
	}
	kind, id := "workflowDefinition", dataText(q.input["name"])
	for _, step := range novaActPath {
		if text := dataText(q.input[step[1]]); text != "" {
			kind, id = step[0], text
		}
	}
	f.fields = map[string]any{"resourceType": kind, "resourceId": id}
	return err
}

// novaActErrorMembers gives an error the members that its modeled exception
// requires. The shared decoder refuses only a field.
func novaActErrorMembers(shape *Shape, f *fault) map[string]any {
	out := map[string]any{}
	for name, value := range map[string]any{"reason": "FieldValidationFailed", "serviceCode": novaActModel, "quotaCode": "simulator-limit"} {
		if slices.Contains(shape.Required, name) {
			out[name] = value
		}
	}
	for name, value := range f.fields {
		if slices.Contains(shape.Required, name) && !strings.EqualFold(name, "message") {
			out[name] = value
		}
	}
	return out
}
