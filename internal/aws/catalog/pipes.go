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
	"strings"
	"time"
)

// Amazon EventBridge Pipes. A RUNNING pipe is really polled: RunPipes receives
// a batch from its Standard SQS queue with the authority of the pipe's role,
// drops the messages no filter matches, calls the enrichment function and
// hands the records to the target. A source message is deleted only in the
// transaction that delivers it, or after the target function took it.
const pipesModel = "pipes"

const (
	pipesBatch      = 10 // default BatchSize, and the most one ReceiveMessage or batch target takes
	pipesMaxFilters = 5
	pipesReasonMax  = 512 // PipeStateReason
)

// PipesServices connects pipes to the native stores. Every function but Invoke
// runs in the caller's transaction, and what a user can correct comes back as
// an *EventDeliveryFailure.
type PipesServices struct {
	// Role returns what the pipe's role allows, if pipes.amazonaws.com may assume it.
	Role func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	// Queue checks that a queue exists.
	Queue func(ctx context.Context, tx *sql.Tx, region, queue string) error
	// Receive and Delete are ReceiveMessage, with the visibility timeout of the
	// queue, and DeleteMessage.
	Receive func(ctx context.Context, tx *sql.Tx, region, queue string, max int) ([]PipesMessage, error)
	Delete  func(ctx context.Context, tx *sql.Tx, region, queue, receipt string) error
	// Publish publishes on a Standard topic; allowQueue authorizes its fanout.
	Publish func(ctx context.Context, tx *sql.Tx, topicARN, message string, allowQueue func(queueARN string) error) error
	// Invoke runs a function synchronously if the role allows it.
	Invoke func(ctx context.Context, region, roleARN, functionARN string, event []byte) ([]byte, error)
}

// PipesMessage is one received message; Record is the event Pipes makes of it.
type PipesMessage struct {
	ID, Receipt string
	Record      map[string]any
}

var eventBridgePipes = &Service{
	Model: pipesModel, Title: "Amazon EventBridge Pipes", IAMPrefix: "pipes", Issues: []int{1078},
	Resources: []*Resource{
		{Kind: "pipe", Shape: "DescribePipeResponse", Summary: "Pipe", ID: "name", TagOnCreate: "TagResource",
			ARN:       "arn:{partition}:pipes:{region}:{account}:pipe/{name}",
			ARNMember: "Arn", NameMember: "Name", Unique: true, Limit: 100,
			Generate: map[string]any{"CreationTime": "$now", "LastModifiedTime": "$now", "DesiredState": "RUNNING"}},
	},
	Ops: []Op{
		{Name: "CreatePipe", Kind: Create, Resource: "pipe", PassRoles: []string{"RoleArn"}, Check: pipesCheck, Record: pipesSettle("CREATE_FAILED")},
		{Name: "DescribePipe", Kind: Read, Resource: "pipe", Lookup: "Name"},
		{Name: "ListPipes", Kind: List, Resource: "pipe", ListRequiresWildcard: true, Accept: []string{"NamePrefix", "SourcePrefix", "TargetPrefix"}, Keep: pipesListed,
			Filters: map[string]string{"CurrentState": "CurrentState", "DesiredState": "DesiredState"}},
		{Name: "UpdatePipe", Kind: Update, Resource: "pipe", Lookup: "Name", PassRoles: []string{"RoleArn"}, Check: pipesCheck,
			Fields: []string{"Description", "DesiredState", "Enrichment", "EnrichmentParameters", "RoleArn", "SourceParameters", "Target", "TargetParameters"},
			Patch:  pipesPatch, Touch: []string{"LastModifiedTime"}, Record: pipesSettle("UPDATE_FAILED")},
		{Name: "StartPipe", Kind: Update, Resource: "pipe", Lookup: "Name", Set: map[string]any{"DesiredState": "RUNNING"}, Touch: []string{"LastModifiedTime"}, Record: pipesSettle("START_FAILED")},
		{Name: "StopPipe", Kind: Update, Resource: "pipe", Lookup: "Name", Set: map[string]any{"DesiredState": "STOPPED", "CurrentState": "STOPPED"}, Touch: []string{"LastModifiedTime"}, Merged: pipesStopped},
		{Name: "DeletePipe", Kind: Delete, Resource: "pipe", Lookup: "Name", Set: map[string]any{"CurrentState": "DELETING", "DesiredState": "DELETED"}},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"A RUNNING pipe polls a Standard SQS queue of its Region with its role, filters the messages, optionally calls a Lambda enrichment and delivers to a Standard SQS queue, a Standard SNS topic, a Lambda function or a custom event bus of the same Region. One worker serves all pipes in turn, so a slow function delays the others. Other sources, enrichments and targets are refused.",
		"Create, update, start and stop settle in the request: CurrentState is RUNNING, STOPPED or CREATE_FAILED, UPDATE_FAILED or START_FAILED with a StateReason, never CREATING, UPDATING, STARTING or STOPPING. A pipe is RUNNING only if its role trusts pipes.amazonaws.com and allows sqs:ReceiveMessage, sqs:DeleteMessage and sqs:GetQueueAttributes on the queue, and the queue exists.",
		"A message whose enrichment or target fails stays in the queue, returns after its visibility timeout and moves to the dead-letter queue of the source queue's RedrivePolicy. StateReason of a RUNNING pipe names the last failure until a batch succeeds; AWS reports failures in logs and metrics only.",
		"BatchSize is 1 to 10 (default 10) and MaximumBatchingWindowInSeconds is 0. Filter patterns use the operators the simulator supports for EventBridge rules. An InputTemplate is a JSON object or array with <$.path> in dot notation with [n] indexes and the documented reserved variables except aws.pipes.event. KmsKeyIdentifier, LogConfiguration, FIFO members, FIRE_AND_FORGET and EndpointId are refused.",
	},
}

func pipesUnsupported(format string, args ...any) error {
	return &fault{kind: "unsupported", message: fmt.Sprintf(format, args...)}
}

func pipesListed(input, document map[string]any) bool {
	for member, stored := range map[string]string{"NamePrefix": "Name", "SourcePrefix": "Source", "TargetPrefix": "Target"} {
		prefix, _ := input[member].(string)
		value, _ := document[stored].(string)
		if !strings.HasPrefix(value, prefix) {
			return false
		}
	}
	return true
}

func pipesCheck(input map[string]any) error {
	if enrichment, sent := input["Enrichment"]; sent && enrichment == "" && input["EnrichmentParameters"] != nil {
		return invalid("EnrichmentParameters needs an Enrichment.")
	}
	return nil
}

// pipesPatch keeps the parameters an UpdatePipe request does not mention: "Pipes
// only updates the fields that you have specified in the request", but each
// service-specific structure as a whole. Those of another kind of target go.
func pipesPatch(previous, document map[string]any) error {
	for _, member := range []string{"SourceParameters", "EnrichmentParameters", "TargetParameters"} {
		before, _ := previous[member].(map[string]any)
		after, _ := document[member].(map[string]any)
		merged := map[string]any{}
		for name, value := range before {
			if member != "TargetParameters" || name == "InputTemplate" || pipesService(previous["Target"]) == pipesService(document["Target"]) {
				merged[name] = value
			}
		}
		maps.Copy(merged, after)
		document[member] = merged
	}
	if document["Enrichment"] == "" {
		delete(document, "EnrichmentParameters")
	}
	return nil
}

func pipesService(arn any) string {
	return strings.Split(fmt.Sprint(arn)+":::", ":")[2]
}

// --- definition ----------------------------------------------------------

// pipesTargets names, for each kind of target, its TargetParameters structure
// and the members of it that the simulator applies.
var pipesTargets = map[string]struct {
	parameters string
	members    []string
}{
	"sqs":    {"SqsQueueParameters", nil},
	"sns":    {"", nil},
	"lambda": {"LambdaFunctionParameters", []string{"InvocationType"}},
	"bus":    {"EventBridgeEventBusParameters", []string{"DetailType", "Source", "Resources", "Time"}},
}

var pipesLocalName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

// pipesResource classifies an ARN of this Region and account that a pipe can
// use: sqs, bus, sns or lambda, or "" for any other.
func (q *request) pipesResource(value any) (kind, name string) {
	arn, _ := value.(string)
	if kind, name, err := q.eventsTargetKind(arn); err == nil {
		return kind, name
	}
	scope := ":" + q.region + ":" + q.e.cfg.Account + ":"
	for kind, prefix := range map[string]string{"sns": "arn:aws:sns" + scope, "lambda": "arn:aws:lambda" + scope + "function:"} {
		if name, local := strings.CutPrefix(arn, prefix); local && pipesLocalName.MatchString(name) {
			return kind, name
		}
	}
	return "", ""
}

// pipesObject returns the structure a member holds, stored empty if absent.
func pipesObject(parent map[string]any, member string) map[string]any {
	object, ok := parent[member].(map[string]any)
	if !ok {
		object = map[string]any{}
		parent[member] = object
	}
	return object
}

// pipesOnly refuses by name every member of a structure that is not listed.
func pipesOnly(path string, object map[string]any, allowed ...string) error {
	for _, member := range slices.Sorted(maps.Keys(object)) {
		if !slices.Contains(allowed, member) {
			return pipesUnsupported("%s.%s is not supported by the simulator for this pipe.", path, member)
		}
	}
	return nil
}

// pipesDefinition completes the stored definition of a pipe with its defaults
// and refuses everything the worker would not honour.
func (q *request) pipesDefinition(d map[string]any) error {
	if q.e.cfg.Pipes == nil {
		return pipesUnsupported("Pipes are not available in this simulator process.")
	}
	for _, member := range []string{"KmsKeyIdentifier", "LogConfiguration"} {
		if _, sent := d[member]; sent {
			return pipesUnsupported("%s is not supported by the simulator.", member)
		}
	}
	if kind, _ := q.pipesResource(d["Source"]); kind != "sqs" {
		return pipesUnsupported("Source: the simulator polls only Standard SQS queues of this Region and account.")
	}
	source := pipesObject(d, "SourceParameters")
	if err := pipesOnly("SourceParameters", source, "FilterCriteria", "SqsQueueParameters"); err != nil {
		return err
	}
	queue := pipesObject(source, "SqsQueueParameters")
	if _, sent := queue["BatchSize"]; !sent {
		queue["BatchSize"] = int64(pipesBatch)
	}
	if size, _ := Number(queue["BatchSize"]); size > pipesBatch {
		return pipesUnsupported("SourceParameters.SqsQueueParameters.BatchSize: the simulator has no batching window, so a batch holds at most %d messages.", pipesBatch)
	}
	if window, _ := Number(queue["MaximumBatchingWindowInSeconds"]); window != 0 {
		return pipesUnsupported("SourceParameters.SqsQueueParameters.MaximumBatchingWindowInSeconds: the simulator has no batching window; use 0.")
	}
	if _, err := pipesFilters(d); err != nil {
		return err
	}
	if d["Enrichment"] == "" {
		delete(d, "Enrichment")
	}
	enrichment := pipesObject(d, "EnrichmentParameters")
	if err := pipesOnly("EnrichmentParameters", enrichment, "InputTemplate"); err != nil {
		return err
	}
	if function, sent := d["Enrichment"]; !sent && len(enrichment) > 0 {
		return invalid("EnrichmentParameters needs an Enrichment.")
	} else if kind, _ := q.pipesResource(function); sent && kind != "lambda" {
		return pipesUnsupported("Enrichment: the simulator calls only Lambda functions of this Region and account, by unqualified ARN.")
	}
	kind, _ := q.pipesResource(d["Target"])
	if kind == "" {
		return pipesUnsupported("Target: the simulator delivers only to Standard SQS queues, Standard SNS topics, Lambda functions (unqualified ARN) and custom event buses of this Region and account.")
	}
	target, rule := pipesObject(d, "TargetParameters"), pipesTargets[kind]
	if err := pipesOnly("TargetParameters", target, "InputTemplate", rule.parameters); err != nil {
		return err
	}
	parameters, _ := target[rule.parameters].(map[string]any)
	if err := pipesOnly("TargetParameters."+rule.parameters, parameters, rule.members...); err != nil {
		return err
	}
	if parameters["InvocationType"] == "FIRE_AND_FORGET" {
		return pipesUnsupported("TargetParameters.LambdaFunctionParameters.InvocationType: the simulator has no asynchronous invocation; use REQUEST_RESPONSE.")
	}
	resources, _ := parameters["Resources"].([]any)
	for _, value := range append([]any{parameters["DetailType"], parameters["Source"], parameters["Time"]}, resources...) {
		if path, _ := value.(string); strings.HasPrefix(path, "$") && !eventsInputPath.MatchString(path) {
			return pipesUnsupported("Dynamic path %s: only dot notation with [n] indexes is supported.", path)
		}
	}
	for _, holder := range []map[string]any{enrichment, target} {
		template, _ := holder["InputTemplate"].(string)
		if template == "" {
			delete(holder, "InputTemplate") // "To remove an input template, specify an empty string."
		} else if _, err := pipesTemplate(d, template, map[string]any{}, ""); err != nil {
			return err
		}
	}
	for _, member := range []string{"EnrichmentParameters", "TargetParameters"} {
		if len(pipesObject(d, member)) == 0 {
			delete(d, member)
		}
	}
	return nil
}

// pipesStopped forgets the last failure; stopping never depends on the definition.
func pipesStopped(document, _ map[string]any) error {
	delete(document, "StateReason")
	return nil
}

// pipesSettle checks the definition a create, update or start stores and
// decides the state in the same transaction. RUNNING means that the worker
// polls the queue from now on; a pipe that cannot be polled gets the failed
// state and the reason.
func pipesSettle(failed string) func(*request, *sql.Tx, *row) error {
	return func(q *request, tx *sql.Tx, r *row) error {
		if err := q.pipesDefinition(r.Document); err != nil {
			return err
		}
		delete(r.Document, "StateReason")
		r.Document["CurrentState"] = r.Document["DesiredState"]
		if r.Document["DesiredState"] == "STOPPED" {
			return nil
		}
		p := &pipe{q: q, tx: tx, row: *r}
		err := p.assume()
		if err == nil {
			_, queue := q.pipesResource(r.Document["Source"])
			err = q.e.cfg.Pipes.Queue(q.ctx, tx, q.region, queue)
		}
		var refused *EventDeliveryFailure
		if errors.As(err, &refused) {
			r.Document["CurrentState"], r.Document["StateReason"] = failed, pipesReason(refused.Reason)
			return nil
		}
		return err
	}
}

func pipesReason(text string) string {
	runes := []rune(text)
	return string(runes[:min(len(runes), pipesReasonMax)])
}

// --- filters, templates and dynamic paths ----------------------------------

// pipesUnfiltered are the "fields that can't be used in event patterns",
// because EventBridge Pipes adds them while it polls.
var pipesUnfiltered = []string{"awsRegion", "eventSource", "eventSourceARN", "eventVersion", "eventID", "eventName", "invokeIdentityArn", "eventSourceKey"}

func pipesFilters(d map[string]any) ([]*eventNode, error) {
	filters, _ := lookupPath(d, "SourceParameters.FilterCriteria.Filters").([]any)
	if len(filters) > pipesMaxFilters {
		return nil, invalid("FilterCriteria holds at most %d filters.", pipesMaxFilters)
	}
	var patterns []*eventNode
	for _, item := range filters {
		filter, _ := item.(map[string]any)
		text, _ := filter["Pattern"].(string)
		pattern, err := parseEventPattern(text)
		if err != nil {
			return nil, err
		}
		for _, field := range pipesUnfiltered {
			if pattern.object[field] != nil {
				return nil, invalid("The field %s can't be used in an event pattern of a pipe.", field)
			}
		}
		patterns = append(patterns, pattern)
	}
	return patterns, nil
}

// pipesMatches reports whether any filter matches the record, with its body
// already parsed. "Incoming plain string, filter pattern valid JSON" and the
// reverse drop the message, whatever the pattern says.
func pipesMatches(filters []*eventNode, record map[string]any) bool {
	_, plain := record["body"].(string)
	return len(filters) == 0 || slices.ContainsFunc(filters, func(pattern *eventNode) bool {
		body := pattern.object["body"]
		return (body == nil || (body.object == nil) == plain) && eventMatches(pattern, record)
	})
}

func pipesDecode(text []byte) (any, bool) {
	if !json.Valid(text) {
		return nil, false
	}
	decoder := json.NewDecoder(strings.NewReader(string(text)))
	decoder.UseNumber()
	var value any
	return value, decoder.Decode(&value) == nil
}

// pipesItem is one record on its way: payload is what the next step receives
// without a template, view is what filters, templates and paths read. They
// differ in the SQS body, which Pipes parses implicitly when it holds JSON.
type pipesItem struct{ payload, view any }

func pipesSourceItem(record map[string]any) pipesItem {
	view := maps.Clone(record)
	text, _ := record["body"].(string)
	switch body, _ := pipesDecode([]byte(text)); body.(type) {
	case map[string]any, []any:
		view["body"] = body
	}
	return pipesItem{record, view}
}

func pipesResolve(view any, path string) (any, bool) {
	if path == "$" {
		return view, true
	}
	object, _ := view.(map[string]any)
	return eventsResolve(object, path)
}

var pipesPlaceholder = regexp.MustCompile(`^<(\$[^<>"]*|aws\.[^<>"]*)>`)

// pipesTemplate applies an input template to one record. Applied to an empty
// record it checks the template, so what is stored is what can be applied.
func pipesTemplate(d map[string]any, template string, view any, received string) ([]byte, error) {
	if trimmed := strings.TrimSpace(template); !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return nil, pipesUnsupported("InputTemplate must be a JSON object or array; text and single-path templates are not supported by the simulator.")
	}
	enrichment, _ := d["Enrichment"].(string)
	variables := map[string]any{"aws.pipes.pipe-arn": d["Arn"], "aws.pipes.pipe-name": d["Name"], "aws.pipes.source-arn": d["Source"],
		"aws.pipes.enrichment-arn": enrichment, "aws.pipes.target-arn": d["Target"], "aws.pipes.event.ingestion-time": received, "aws.pipes.event.json": view}
	text, err := eventsTemplateScan(template, pipesPlaceholder, func(name string, inString bool) (string, error) {
		value, found := variables[name]
		switch {
		case strings.HasPrefix(name, "$"):
			if !eventsInputPath.MatchString(name) {
				return "", pipesUnsupported("InputTemplate path %s: only dot notation with [n] indexes is supported.", name)
			}
			value, found = pipesResolve(view, name)
		case !found:
			return "", pipesUnsupported("InputTemplate variable %s is not supported by the simulator.", name)
		case inString && name == "aws.pipes.event.json":
			return "", invalid("<%s> can only be used as a JSON value, not inside a string.", name)
		}
		if !found {
			value = "" // "EventBridge replaces that variable with an empty string."
		}
		return eventsTemplateText(value, inString), nil
	})
	if err != nil {
		return nil, err
	}
	if !json.Valid([]byte(text)) {
		return nil, invalid("InputTemplate does not produce valid JSON.")
	}
	return []byte(text), nil
}

// --- worker --------------------------------------------------------------

// RunPipes polls the queues of all RUNNING pipes until the context ends.
func (e *Engine) RunPipes(ctx context.Context) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			e.pollPipes(ctx)
		}
	}
}

// pollPipes gives every pipe one batch. Each pipe is read on its own, so a row
// or queue that cannot be read stops only its own pipe.
func (e *Engine) pollPipes(ctx context.Context) {
	rows, err := e.store.db.QueryContext(ctx, "SELECT arn FROM aws_catalog_resources WHERE service=? AND kind='pipe' ORDER BY seq", pipesModel)
	if err != nil {
		return
	}
	var arns []string
	for rows.Next() {
		var arn string
		if rows.Scan(&arn) == nil {
			arns = append(arns, arn)
		}
	}
	rows.Close()
	for _, arn := range arns {
		// A storage error rolls its step back: the batch stays in the queue and
		// returns after the visibility timeout.
		_ = e.runPipe(ctx, arn)
	}
}

// pipe is a stored pipe during one transaction of a request or the worker.
type pipe struct {
	q     *request // engine, Region and context; the worker has no caller
	tx    *sql.Tx
	row   row
	live  bool // still RUNNING with the definition the batch was read with
	allow func(action, resource string) error
	// reason is what this step makes of StateReason; nil leaves it.
	reason *string
}

func pipesRefuse(format string, args ...any) error {
	return &EventDeliveryFailure{Reason: fmt.Sprintf(format, args...)}
}

func (p *pipe) text(member string) string {
	text, _ := p.row.Document[member].(string)
	return text
}

// assume gives the pipe the authority of its role, which must be allowed the
// documented actions on the source queue.
func (p *pipe) assume() error {
	allowed, err := p.q.e.cfg.Pipes.Role(p.q.ctx, p.tx, p.text("RoleArn"))
	if err != nil {
		return err
	}
	p.allow = func(action, resource string) error {
		if !allowed(action, resource) {
			return pipesRefuse("The pipe's role is not allowed to perform %s on %s.", action, resource)
		}
		return nil
	}
	for _, action := range []string{"sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"} {
		if err := p.allow(action, p.text("Source")); err != nil {
			return err
		}
	}
	return nil
}

// attempt runs a step that a refusal undoes completely; the refusal is
// returned as its reason, and only another error ends the transaction.
func (p *pipe) attempt(step func() error) (string, error) {
	if _, err := p.tx.ExecContext(p.q.ctx, "SAVEPOINT pipe_step"); err != nil {
		return "", err
	}
	reason := ""
	var refused *EventDeliveryFailure
	if err := step(); errors.As(err, &refused) {
		reason = refused.Reason
		if _, err := p.tx.ExecContext(p.q.ctx, "ROLLBACK TO pipe_step"); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	_, err := p.tx.ExecContext(p.q.ctx, "RELEASE pipe_step")
	return reason, err
}

// pipeStep runs one transaction of a pipe. read is the pipe a batch was read
// with, or nil to read the next batch of a RUNNING pipe.
func (e *Engine) pipeStep(ctx context.Context, arn string, read *pipe, step func(*pipe) error) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := findARN(tx, pipesModel, arn)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	live := err == nil && r.Document["CurrentState"] == "RUNNING" && (read == nil || r.Seq == read.row.Seq && reflect.DeepEqual(r.Document, read.row.Document))
	if !live {
		if read == nil {
			return nil
		}
		r = read.row
	}
	p := &pipe{q: &request{e: e, region: r.Region, ctx: ctx}, tx: tx, row: r, live: live}
	reason, err := p.attempt(func() error {
		if live {
			if err := p.assume(); err != nil {
				return err
			}
		}
		return step(p)
	})
	if err != nil {
		return err
	}
	if reason != "" {
		p.reason = &reason
	}
	if live && p.reason != nil && pipesReason(*p.reason) != p.text("StateReason") {
		// Not a change of the resource: its generation stays, so this never
		// makes a concurrent request of a user fail.
		change := map[string]any{"StateReason": nil} // A JSON merge patch: null removes.
		if *p.reason != "" {
			change["StateReason"] = pipesReason(*p.reason)
		}
		if err := exactlyOne(tx.ExecContext(ctx, "UPDATE aws_catalog_resources SET document=json_patch(document, ?) WHERE arn=?", string(eventJSON(change)), arn)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// pipesUnit is what succeeds or fails together: the messages stay in the queue
// unless every item reached the target.
type pipesUnit struct {
	items    []pipesItem
	messages []PipesMessage
	failure  string
}

func (e *Engine) runPipe(ctx context.Context, arn string) error {
	var read *pipe
	var messages []PipesMessage
	if err := e.pipeStep(ctx, arn, nil, func(p *pipe) (err error) {
		read = p
		messages, err = p.receive()
		return err
	}); err != nil || len(messages) == 0 {
		return err
	}
	units, err := read.transform(messages)
	var refused *EventDeliveryFailure
	if errors.As(err, &refused) {
		units = []pipesUnit{{messages: messages, failure: refused.Reason}}
	} else if err != nil {
		return err
	}
	return e.pipeStep(ctx, arn, read, func(p *pipe) error { return p.settle(units) })
}

// receive claims a batch and deletes the messages no filter matches: "If a
// message doesn't match, the pipe removes it from the queue."
func (p *pipe) receive() ([]PipesMessage, error) {
	filters, err := pipesFilters(p.row.Document)
	if err != nil {
		return nil, pipesRefuse("%s", err.Error())
	}
	_, queue := p.q.pipesResource(p.text("Source"))
	size, _ := Number(lookupPath(p.row.Document, "SourceParameters.SqsQueueParameters.BatchSize"))
	batch, err := p.q.e.cfg.Pipes.Receive(p.q.ctx, p.tx, p.q.region, queue, int(size))
	if err != nil {
		return nil, err
	}
	var kept []PipesMessage
	for _, message := range batch {
		view, _ := pipesSourceItem(message.Record).view.(map[string]any)
		if pipesMatches(filters, view) {
			kept = append(kept, message)
		} else if err := p.q.e.cfg.Pipes.Delete(p.q.ctx, p.tx, p.q.region, queue, message.Receipt); err != nil {
			return nil, err
		}
	}
	return kept, nil
}

// render is the JSON text one item becomes for the enrichment or the target.
func (p *pipe) render(parameters string, item pipesItem) ([]byte, error) {
	template, set := lookupPath(p.row.Document, parameters+".InputTemplate").(string)
	if !set {
		return eventJSON(item.payload), nil
	}
	text, err := pipesTemplate(p.row.Document, template, item.view, p.q.now().Format(time.RFC3339Nano))
	if err != nil {
		return nil, pipesRefuse("%s: %s", parameters, err.Error())
	}
	return text, nil
}

// invoke calls a function with the JSON array of the items, "even if the batch
// size is 1", and decodes its response; an empty response is nil.
func (p *pipe) invoke(parameters, function string, items []pipesItem) (any, error) {
	event := []byte{'['}
	for i, item := range items {
		text, err := p.render(parameters, item)
		if err != nil {
			return nil, err
		}
		if i > 0 {
			event = append(event, ',')
		}
		event = append(event, text...)
	}
	response, err := p.q.e.cfg.Pipes.Invoke(p.q.ctx, p.q.region, p.text("RoleArn"), function, append(event, ']'))
	if err != nil || len(response) == 0 {
		return nil, err
	}
	value, ok := pipesDecode(response)
	if !ok {
		return nil, pipesRefuse("%s did not return JSON.", function)
	}
	return value, nil
}

// transform runs the functions of the pipe, outside any transaction. Without an
// enrichment each message is a unit of its own; what an enrichment returns
// cannot be told apart by message, so the batch stays together.
func (p *pipe) transform(messages []PipesMessage) ([]pipesUnit, error) {
	var items []pipesItem
	var units []pipesUnit
	for _, message := range messages {
		item := pipesSourceItem(message.Record)
		items = append(items, item)
		units = append(units, pipesUnit{items: []pipesItem{item}, messages: []PipesMessage{message}})
	}
	kind, _ := p.q.pipesResource(p.text("Target"))
	if enrichment := p.text("Enrichment"); enrichment != "" {
		response, err := p.invoke("EnrichmentParameters", enrichment, items)
		if err != nil {
			return nil, err
		}
		returned, batch := response.([]any)
		if object, _ := response.(map[string]any); !batch && response != nil && response != "" && (object == nil || len(object) > 0) {
			returned = []any{response}
		}
		if len(returned) > pipesBatch && kind != "lambda" {
			return nil, pipesRefuse("The enrichment returned %d records; the target takes at most %d in a batch.", len(returned), pipesBatch)
		}
		items = nil // "", {} and [] end the batch without the target.
		for _, value := range returned {
			items = append(items, pipesItem{value, value})
		}
		units = []pipesUnit{{items: items, messages: messages}}
	}
	if kind != "lambda" || len(items) == 0 {
		return units, nil
	}
	response, err := p.invoke("TargetParameters", p.text("Target"), items)
	if err != nil {
		return nil, err
	}
	failed, err := pipesItemFailures(response, messages)
	if err != nil {
		return nil, err
	}
	units = nil // The function took the items; only the messages are left.
	for _, message := range messages {
		unit := pipesUnit{messages: []PipesMessage{message}}
		if failed[message.ID] {
			unit.failure = "The target function reported message " + message.ID + " in batchItemFailures."
		}
		units = append(units, unit)
	}
	return units, nil
}

// pipesItemFailures reads batchItemFailures of a function's response. Anything
// but the messageId of a message of the batch fails the batch as a whole.
func pipesItemFailures(response any, messages []PipesMessage) (map[string]bool, error) {
	object, _ := response.(map[string]any)
	listed := object["batchItemFailures"]
	failures, ok := listed.([]any)
	malformed := listed != nil && !ok
	failed := map[string]bool{}
	for _, item := range failures {
		failure, _ := item.(map[string]any)
		id, _ := failure["itemIdentifier"].(string)
		malformed = malformed || !slices.ContainsFunc(messages, func(m PipesMessage) bool { return m.ID == id })
		failed[id] = true
	}
	if malformed {
		return nil, pipesRefuse("The target function returned batchItemFailures without the messageId of a message of the batch.")
	}
	return failed, nil
}

// settle delivers each unit and deletes its messages in one savepoint. Items
// of a pipe that was stopped, changed or deleted meanwhile are not delivered,
// and their messages stay.
func (p *pipe) settle(units []pipesUnit) error {
	_, queue := p.q.pipesResource(p.text("Source"))
	last := ""
	for _, unit := range units {
		failure := unit.failure
		if failure == "" && (p.live || len(unit.items) == 0) {
			var err error
			if failure, err = p.attempt(func() error {
				for _, item := range unit.items {
					if err := p.deliver(item); err != nil {
						return err
					}
				}
				for _, message := range unit.messages {
					if err := p.q.e.cfg.Pipes.Delete(p.q.ctx, p.tx, p.q.region, queue, message.Receipt); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		if failure != "" {
			last = failure
		}
	}
	p.reason = &last
	return nil
}

// deliver hands one item to a queue, topic or event bus.
func (p *pipe) deliver(item pipesItem) error {
	body, err := p.render("TargetParameters", item)
	if err != nil {
		return err
	}
	target := p.text("Target")
	kind, name := p.q.pipesResource(target)
	switch kind {
	case "sqs":
		if err := p.allow("sqs:SendMessage", target); err != nil {
			return err
		}
		_, err := p.q.e.cfg.EventQueueSend(p.q.ctx, p.tx, p.q.region, name, string(body))
		return err
	case "sns":
		if err := p.allow("sns:Publish", target); err != nil {
			return err
		}
		return p.q.e.cfg.Pipes.Publish(p.q.ctx, p.tx, target, string(body), func(queue string) error { return p.allow("sqs:SendMessage", queue) })
	case "bus":
		if err := p.allow("events:PutEvents", target); err != nil {
			return err
		}
		return p.putEvent(name, item, body)
	}
	return errors.New("stored pipe has no deliverable target")
}

// putEvent puts one event whose detail is the item on a custom bus. The rules
// it matches deliver with the authority of the pipe's role.
func (p *pipe) putEvent(bus string, item pipesItem, detail []byte) error {
	parameters, _ := lookupPath(p.row.Document, "TargetParameters.EventBridgeEventBusParameters").(map[string]any)
	entry := map[string]any{"Source": "Pipe " + p.text("Name"), "DetailType": "Event from aws:sqs", "Detail": string(detail)}
	for member, value := range parameters {
		values, list := value.([]any)
		if !list {
			values = []any{value}
		}
		resolved := make([]any, len(values))
		for i, value := range values {
			text, _ := value.(string)
			if strings.HasPrefix(text, "$") {
				found, _ := pipesResolve(item.view, text)
				if text, _ = found.(string); text == "" {
					return pipesRefuse("TargetParameters.EventBridgeEventBusParameters.%s: %v does not lead to a string in the event.", member, value)
				}
			}
			resolved[i] = text
		}
		if list {
			entry[member] = resolved
		} else {
			entry[member] = resolved[0]
		}
	}
	if text, set := entry["Time"].(string); set {
		when, err := time.Parse(time.RFC3339, text)
		if err != nil {
			return pipesRefuse("TargetParameters.EventBridgeEventBusParameters.Time is not an RFC 3339 time.")
		}
		entry["Time"] = when
	}
	decide := func(action, resource string) string {
		if p.allow(action, resource) != nil {
			return "denied"
		}
		return "allowed"
	}
	now := p.q.now()
	router := &eventsRouter{q: p.q, tx: p.tx, decide: decide, at: now.Format(time.RFC3339Nano)}
	_, failure, err := router.publish(bus, entry, now)
	var refused *fault
	if errors.As(err, &refused) {
		return pipesRefuse("%s", refused.message)
	}
	if failure != nil {
		return pipesRefuse("%v: %v", failure["ErrorCode"], failure["ErrorMessage"])
	}
	return err
}
