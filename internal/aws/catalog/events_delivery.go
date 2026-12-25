package catalog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// Event routing of the simulator's EventBridge: PutEvents matches every entry
// against the enabled rules of its custom event bus and delivers it, inside
// one transaction, to the targets that can be reached in this process: a
// Standard SQS queue (through Config.EventQueueSend), another custom event bus
// of the same Region and a response plan of Incident Manager. Every attempt is
// recorded as DELIVERED or FAILED.
const eventsSchema = `CREATE TABLE IF NOT EXISTS aws_events_targets(
 rule TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL, position INTEGER NOT NULL, document TEXT NOT NULL,
 PRIMARY KEY(rule, id));
 CREATE TABLE IF NOT EXISTS aws_events_deliveries(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, bus TEXT NOT NULL, rule TEXT NOT NULL,
 target_id TEXT NOT NULL, target_arn TEXT NOT NULL, event_id TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('DELIVERED','FAILED')), detail TEXT NOT NULL, at TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS aws_events_deliveries_region ON aws_events_deliveries(region, seq)`

const (
	eventsMaxTargetsPerRule   = 5    // quota page: targets per rule, Classic table
	eventsMaxTargetEntries    = 10   // PutTargets operation documentation
	eventsMaxDeliveryAttempts = 2000 // local bound on target attempts of one PutEvents
	eventsDeliveryHistory     = 1000 // local bound on kept delivery records per Region
	eventsDeliveryListMax     = 100
	eventsDefaultPage         = 100
)

// EventDeliveryFailure is returned by Config.EventQueueSend,
// Config.SocialEventPublish and the hooks of Config.Pipes and Config.SMSEvents
// when the queue, topic, function or log group cannot take the message; it is
// not reported as delivered. Any other error aborts the whole request.
type EventDeliveryFailure struct{ Reason string }

func (f *EventDeliveryFailure) Error() string { return f.Reason }

// attemptDelivery runs a step that a refusal undoes completely; the refusal is
// returned as its reason, and only another error ends the transaction.
func attemptDelivery(ctx context.Context, tx *sql.Tx, step func() error) (string, error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT delivery_step"); err != nil {
		return "", err
	}
	reason := ""
	var refused *EventDeliveryFailure
	if err := step(); errors.As(err, &refused) {
		reason = refused.Reason
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO delivery_step"); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	_, err := tx.ExecContext(ctx, "RELEASE delivery_step")
	return reason, err
}

// EventDelivery is one recorded delivery attempt.
type EventDelivery struct {
	Sequence  int64  `json:"sequence"`
	Bus       string `json:"eventBus"`
	Rule      string `json:"rule"`
	TargetID  string `json:"targetId"`
	TargetARN string `json:"targetArn"`
	EventID   string `json:"eventId"`
	Status    string `json:"status"`
	Detail    string `json:"detail"`
	At        string `json:"at"`
}

// EventDeliveries lists the newest delivery records of a Region, newest first.
func (e *Engine) EventDeliveries(ctx context.Context, region string) ([]EventDelivery, error) {
	rows, err := e.store.db.QueryContext(ctx, `SELECT seq, bus, rule, target_id, target_arn, event_id, status, detail, at
 FROM aws_events_deliveries WHERE region=? ORDER BY seq DESC LIMIT ?`, region, eventsDeliveryListMax)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EventDelivery{}
	for rows.Next() {
		var d EventDelivery
		if err := rows.Scan(&d.Sequence, &d.Bus, &d.Rule, &d.TargetID, &d.TargetARN, &d.EventID, &d.Status, &d.Detail, &d.At); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

var (
	eventsQueueName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,80}$`)
	eventsBusName   = regexp.MustCompile(`^[.\-_A-Za-z0-9]{1,256}$`)
)

func notFoundEvents(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

// eventsBus resolves an event bus member that holds a name or an ARN of this
// Region and account to the bus name.
func (q *request) eventsBusName(value any) (string, error) {
	text, _ := value.(string)
	if !strings.HasPrefix(text, "arn:") {
		return text, nil
	}
	prefix := "arn:aws:events:" + q.region + ":" + q.e.cfg.Account + ":event-bus/"
	if !strings.HasPrefix(text, prefix) || !eventsBusName.MatchString(strings.TrimPrefix(text, prefix)) {
		return "", invalid("The event bus ARN must name an event bus of this Region and the simulator account.")
	}
	return strings.TrimPrefix(text, prefix), nil
}

func (q *request) eventsBusARN(name string) string {
	return "arn:aws:events:" + q.region + ":" + q.e.cfg.Account + ":event-bus/" + name
}

func (q *request) eventsRuleARN(bus, rule string) string {
	return "arn:aws:events:" + q.region + ":" + q.e.cfg.Account + ":rule/" + bus + "/" + rule
}

func (q *request) eventsFindBus(db querier, name string) (row, error) {
	bus, err := find(db, "events", q.region, "eventBus", "", name)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, notFoundEvents("Event bus %s does not exist.", name)
	}
	return bus, err
}

func (q *request) eventsFindRule(db querier, bus row, name string) (row, error) {
	rule, err := find(db, "events", q.region, "rule", bus.ID, name)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, notFoundEvents("Rule %s does not exist on EventBridge event bus %s.", name, bus.Name)
	}
	return rule, err
}

type eventsTarget struct {
	ID       string
	Position int
	Doc      map[string]any
}

func eventsLoadTargets(db querier, rule string) ([]eventsTarget, error) {
	rows, err := db.Query("SELECT id, position, document FROM aws_events_targets WHERE rule=? ORDER BY position", rule)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []eventsTarget
	for rows.Next() {
		var t eventsTarget
		var document string
		if err := rows.Scan(&t.ID, &t.Position, &document); err != nil {
			return nil, err
		}
		if t.Doc, err = parseEventDocument(document); err != nil {
			return nil, errors.New("stored EventBridge target is corrupt; preserved for explicit repair")
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// --- target operations ---------------------------------------------------

var eventsTargetMembers = map[string]bool{"Id": true, "Arn": true, "Input": true, "InputPath": true, "InputTransformer": true}

// eventsCheckTargets validates the members of PutTargets that need no state.
func eventsCheckTargets(input map[string]any) error {
	if err := customEventBus("EventBusName")(input); err != nil {
		return err
	}
	targets, _ := input["Targets"].([]any)
	if len(targets) > eventsMaxTargetEntries {
		return invalid("PutTargets accepts at most %d targets per request.", eventsMaxTargetEntries)
	}
	seen := map[string]bool{}
	for _, item := range targets {
		target, _ := item.(map[string]any)
		for member := range target {
			if !eventsTargetMembers[member] {
				return &fault{kind: "unsupported", message: "Target member " + member + " is not supported by the simulator; only Id, Arn, Input, InputPath and InputTransformer are."}
			}
		}
		id, _ := target["Id"].(string)
		if seen[id] {
			return invalid("Target Id %s is used twice in the request.", id)
		}
		seen[id] = true
		if err := eventsCheckInput(target); err != nil {
			return err
		}
	}
	return nil
}

// eventsTargetKind classifies a target ARN the simulator can deliver to.
func (q *request) eventsTargetKind(arn string) (kind, name string, err error) {
	parts := strings.SplitN(arn, ":", 6)
	refuse := &fault{kind: "unsupported", message: "The simulator delivers events only to Standard SQS queues and custom event buses of this Region and account, and to response plans of Incident Manager: " + arn}
	if q.e.incidentsPlanTarget(arn) {
		return "incident", arn, nil
	}
	if len(parts) != 6 || parts[0] != "arn" || parts[1] != "aws" || parts[3] != q.region || parts[4] != q.e.cfg.Account {
		return "", "", refuse
	}
	switch {
	case parts[2] == "sqs" && eventsQueueName.MatchString(parts[5]):
		if q.e.cfg.EventQueueSend == nil {
			return "", "", &fault{kind: "unsupported", message: "SQS delivery is not available in this simulator process."}
		}
		return "sqs", parts[5], nil
	case parts[2] == "events" && strings.HasPrefix(parts[5], "event-bus/") && eventsBusName.MatchString(strings.TrimPrefix(parts[5], "event-bus/")):
		name := strings.TrimPrefix(parts[5], "event-bus/")
		if name == "default" {
			return "", "", refuse
		}
		return "bus", name, nil
	}
	return "", "", refuse
}

func (q *request) eventsRuleRequest() (busName, rule string, err error) {
	if busName, err = q.eventsBusName(q.input["EventBusName"]); err != nil {
		return "", "", err
	}
	rule, _ = q.input["Rule"].(string)
	return busName, rule, nil
}

func eventsPutTargets(q *request) (map[string]any, error) {
	busName, ruleName, err := q.eventsRuleRequest()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(q.eventsRuleARN(busName, ruleName)); err != nil {
		return nil, err
	}
	targets, _ := q.input["Targets"].([]any)
	for _, item := range targets {
		target, _ := item.(map[string]any)
		kind, name, err := q.eventsTargetKind(target["Arn"].(string))
		if err != nil {
			return nil, err
		}
		if kind == "bus" && name == busName {
			return nil, invalid("A rule cannot target the event bus it belongs to.")
		}
		if kind == "incident" {
			// AWS starts the incident with the role of the target. Here the author
			// must be allowed to start it, so that a rule grants nothing new.
			if err := q.authorizeAction("ssm-incidents:StartIncident", name); err != nil {
				return nil, err
			}
		}
		if kind != "sqs" {
			for _, member := range []string{"Input", "InputPath", "InputTransformer"} {
				if _, set := target[member]; set {
					return nil, &fault{kind: "unsupported", message: member + " is applied only to SQS queue targets by the simulator."}
				}
			}
		}
	}
	bus, err := q.eventsFindBus(q.readStore(), busName)
	if err != nil {
		return nil, err
	}
	rule, err := q.eventsFindRule(q.readStore(), bus, ruleName)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := findARN(tx, "events", rule.ARN)
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundEvents("Rule %s does not exist on EventBridge event bus %s.", ruleName, busName)
		}
		if err != nil {
			return err
		}
		if current.Seq != rule.Seq || current.Generation != rule.Generation {
			return &fault{kind: "conflict", code: "ConcurrentModificationException", message: "The rule changed concurrently; read it again before retrying."}
		}
		existing, err := eventsLoadTargets(tx, rule.ARN)
		if err != nil {
			return err
		}
		positions := map[string]int{}
		next := 0
		for _, t := range existing {
			positions[t.ID] = t.Position
			next = max(next, t.Position+1)
		}
		for _, item := range targets {
			id, _ := item.(map[string]any)["Id"].(string)
			if _, known := positions[id]; !known {
				positions[id] = next
				next++
			}
		}
		if len(positions) > eventsMaxTargetsPerRule {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("A rule has at most %d targets.", eventsMaxTargetsPerRule)}
		}
		for _, item := range targets {
			target, _ := item.(map[string]any)
			id, _ := target["Id"].(string)
			if _, err := tx.Exec("INSERT INTO aws_events_targets(rule, id, position, document) VALUES(?,?,?,?) ON CONFLICT(rule, id) DO UPDATE SET document=excluded.document",
				rule.ARN, id, positions[id], string(eventJSON(stored(target)))); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.eventsFailedEntries()
}

func (q *request) eventsFailedEntries() (map[string]any, error) {
	return map[string]any{"FailedEntryCount": int64(0), "FailedEntries": []any{}}, nil
}

func eventsRemoveTargets(q *request) (map[string]any, error) {
	busName, ruleName, err := q.eventsRuleRequest()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(q.eventsRuleARN(busName, ruleName)); err != nil {
		return nil, err
	}
	ids, _ := q.input["Ids"].([]any)
	bus, err := q.eventsFindBus(q.readStore(), busName)
	if err != nil {
		return nil, err
	}
	rule, err := q.eventsFindRule(q.readStore(), bus, ruleName)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		current, err := findARN(tx, "events", rule.ARN)
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundEvents("Rule %s does not exist on EventBridge event bus %s.", ruleName, busName)
		}
		if err != nil {
			return err
		}
		if current.Seq != rule.Seq || current.Generation != rule.Generation {
			return &fault{kind: "conflict", code: "ConcurrentModificationException", message: "The rule changed concurrently; read it again before retrying."}
		}
		for _, id := range ids {
			if _, err := tx.Exec("DELETE FROM aws_events_targets WHERE rule=? AND id=?", rule.ARN, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.eventsFailedEntries()
}

// eventsPageWindow applies Limit and the simulator's offset token.
func (q *request) eventsPageWindow(total int) (start, end int, next string, err error) {
	limit := eventsDefaultPage
	if n, ok := q.input["Limit"].(int64); ok {
		limit = int(n)
	}
	if token, ok := q.input["NextToken"].(string); ok {
		if _, scanErr := fmt.Sscanf(token, "events-v1-%d", &start); scanErr != nil || fmt.Sprintf("events-v1-%d", start) != token || start < 0 || start > total {
			return 0, 0, "", invalid("The NextToken is not valid.")
		}
	}
	end = min(total, start+limit)
	if end < total {
		next = fmt.Sprintf("events-v1-%d", end)
	}
	return start, end, next, nil
}

func eventsListTargets(q *request) (map[string]any, error) {
	busName, ruleName, err := q.eventsRuleRequest()
	if err != nil {
		return nil, err
	}
	if err := q.authorize(q.eventsRuleARN(busName, ruleName)); err != nil {
		return nil, err
	}
	bus, err := q.eventsFindBus(q.readStore(), busName)
	if err != nil {
		return nil, err
	}
	rule, err := q.eventsFindRule(q.readStore(), bus, ruleName)
	if err != nil {
		return nil, err
	}
	targets, err := eventsLoadTargets(q.readStore(), rule.ARN)
	if err != nil {
		return nil, err
	}
	start, end, next, err := q.eventsPageWindow(len(targets))
	if err != nil {
		return nil, err
	}
	page := []any{}
	for _, t := range targets[start:end] {
		page = append(page, t.Doc)
	}
	out := map[string]any{"Targets": page}
	if next != "" {
		out["NextToken"] = next
	}
	return q.eventsOutput(out)
}

func eventsListRuleNamesByTarget(q *request) (map[string]any, error) {
	busName, err := q.eventsBusName(q.input["EventBusName"])
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	bus, err := q.eventsFindBus(q.readStore(), busName)
	if err != nil {
		return nil, err
	}
	arn, _ := q.input["TargetArn"].(string)
	// Several target Ids of one rule may share an ARN; EXISTS lists the rule once.
	rows, err := q.readStore().Query(`SELECT r.name FROM aws_catalog_resources r
 WHERE r.service='events' AND r.region=? AND r.kind='rule' AND r.parent=?
 AND EXISTS (SELECT 1 FROM aws_events_targets t WHERE t.rule=r.arn AND json_extract(t.document,'$.Arn')=?) ORDER BY r.seq`, q.region, bus.ID, arn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []any
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	start, end, next, err := q.eventsPageWindow(len(names))
	if err != nil {
		return nil, err
	}
	out := map[string]any{"RuleNames": append([]any{}, names[start:end]...)}
	if next != "" {
		out["NextToken"] = next
	}
	return q.eventsOutput(out)
}

func (q *request) eventsOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, value, 0)
	out, object := projected.(map[string]any)
	if !ok || !object {
		return nil, errors.New("invalid EventBridge output")
	}
	return out, nil
}

// eventsRuleHasTargets refuses to delete a rule that still has targets.
func eventsRuleHasTargets(db querier, r row) error {
	var n int
	if err := db.QueryRow("SELECT count(*) FROM aws_events_targets WHERE rule=?", r.ARN).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return Failure("ValidationException", "Rule can't be deleted since it has targets.")
	}
	return nil
}

// --- PutEvents -----------------------------------------------------------

// eventsCheckPutEvents refuses what the simulator cannot honour before any
// authorization or lookup.
func eventsCheckPutEvents(input map[string]any) error {
	if _, ok := input["EndpointId"]; ok {
		return &fault{kind: "unsupported", message: "Global endpoints are not supported by the simulator."}
	}
	entries, _ := input["Entries"].([]any)
	for _, item := range entries {
		entry, _ := item.(map[string]any)
		if _, ok := entry["TraceHeader"]; ok {
			return &fault{kind: "unsupported", message: "TraceHeader is not stored or propagated by the simulator."}
		}
		if err := customEventBus("EventBusName")(entry); err != nil {
			return err
		}
	}
	return nil
}

func eventsEntryFailure(code, format string, args ...any) map[string]any {
	return map[string]any{"ErrorCode": code, "ErrorMessage": fmt.Sprintf(format, args...)}
}

// eventsBuildEvent validates one entry and builds the event JSON object.
func eventsBuildEvent(q *request, entry map[string]any, id string, now time.Time) (map[string]any, map[string]any) {
	for _, member := range []string{"Source", "DetailType", "Detail"} {
		if text, _ := entry[member].(string); text == "" {
			return nil, eventsEntryFailure("InvalidArgument", "Parameter %s is not valid. Reason: %s is a required argument.", member, member)
		}
	}
	if utf8.RuneCountInString(entry["DetailType"].(string)) > 128 {
		return nil, eventsEntryFailure("InvalidArgument", "Parameter DetailType is not valid. Reason: DetailType must be at most 128 characters.")
	}
	detail, err := parseEventDocument(entry["Detail"].(string))
	if err != nil {
		return nil, eventsEntryFailure("MalformedDetail", "Detail is malformed.")
	}
	when := now
	if t, ok := entry["Time"].(time.Time); ok {
		when = t
	}
	resources := []any{}
	if list, ok := entry["Resources"].([]any); ok {
		resources = list
	}
	return map[string]any{"version": "0", "id": id, "detail-type": entry["DetailType"], "source": entry["Source"], "account": q.e.cfg.Account,
		"time": when.UTC().Format("2006-01-02T15:04:05Z"), "region": q.region, "resources": resources, "detail": detail}, nil
}

func eventsNewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

type eventsRouter struct {
	q        *request
	tx       *sql.Tx
	decide   func(action, resource string) string
	attempts int
	starts   *int // incidents that the transaction started or refused; a pipe has several routers
	at       string
}

func (r *eventsRouter) record(bus, rule row, t eventsTarget, eventID, status, detail string) error {
	arn, _ := t.Doc["Arn"].(string)
	_, err := r.tx.Exec("INSERT INTO aws_events_deliveries(region, bus, rule, target_id, target_arn, event_id, status, detail, at) VALUES(?,?,?,?,?,?,?,?,?)",
		r.q.region, bus.Name, rule.Name, t.ID, arn, eventID, status, detail, r.at)
	return err
}

// publish routes one PutEvents entry on a bus and returns the ID of its event,
// or the failure of an entry that is no valid event. The oldest delivery
// records of the Region make room for the new ones.
func (r *eventsRouter) publish(busName string, entry map[string]any, now time.Time) (string, map[string]any, error) {
	id := eventsNewID()
	event, failure := eventsBuildEvent(r.q, entry, id, now)
	if failure != nil {
		return "", failure, nil
	}
	bus, err := r.q.eventsFindBus(r.tx, busName)
	if err != nil {
		return "", nil, err
	}
	if err := r.route(bus, event, false); err != nil {
		return "", nil, err
	}
	_, err = r.tx.Exec(`DELETE FROM aws_events_deliveries WHERE region=? AND seq <= COALESCE((SELECT seq FROM aws_events_deliveries WHERE region=? ORDER BY seq DESC LIMIT 1 OFFSET ?), 0)`,
		r.q.region, r.q.region, eventsDeliveryHistory)
	return id, nil, err
}

// route matches an event on one bus and delivers it to the targets of every
// enabled rule that matches. forwarded is true when the event was received
// from another bus: AWS does not route such an event to a third bus.
func (r *eventsRouter) route(bus row, event map[string]any, forwarded bool) error {
	rules, err := list(r.tx, "events", r.q.region, "rule", bus.ID)
	if err != nil {
		return err
	}
	id, _ := event["id"].(string)
	for _, rule := range rules {
		if rule.Document["State"] != "ENABLED" {
			continue
		}
		// A rule stored by an earlier release may use an operator this release
		// does not evaluate. It never breaks the bus: each of its targets gets a
		// FAILED record that names the reason, and the other rules still route.
		text, _ := rule.Document["EventPattern"].(string)
		pattern, patternErr := parseEventPattern(text)
		if patternErr == nil && !eventMatches(pattern, event) {
			continue
		}
		targets, err := eventsLoadTargets(r.tx, rule.ARN)
		if err != nil {
			return err
		}
		for _, target := range targets {
			if r.attempts++; r.attempts > eventsMaxDeliveryAttempts {
				return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("One PutEvents request may make at most %d delivery attempts; none was published.", eventsMaxDeliveryAttempts)}
			}
			var status, detail string
			if patternErr != nil {
				status, detail = "FAILED", "The stored event pattern is not supported by this simulator and was not evaluated: "+patternErr.Error()
			} else if status, detail, err = r.deliver(bus, rule, target, event, forwarded); err != nil {
				return err
			}
			if err := r.record(bus, rule, target, id, status, detail); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *eventsRouter) deliver(bus, rule row, target eventsTarget, event map[string]any, forwarded bool) (string, string, error) {
	arn, _ := target.Doc["Arn"].(string)
	kind, name, err := r.q.eventsTargetKind(arn)
	if err != nil {
		return "FAILED", err.Error(), nil
	}
	if kind == "bus" {
		if forwarded {
			return "FAILED", "EventBridge can't route events received from a sender event bus to a third event bus", nil
		}
		if r.decide("events:PutEvents", arn) != "allowed" {
			return "FAILED", "AccessDenied: the caller may not call events:PutEvents on " + arn, nil
		}
		next, err := r.q.eventsFindBus(r.tx, name)
		if err != nil {
			var missing *fault
			if errors.As(err, &missing) && missing.kind == "notfound" {
				return "FAILED", "Event bus " + name + " does not exist", nil
			}
			return "", "", err
		}
		if err := r.route(next, event, true); err != nil {
			return "", "", err
		}
		return "DELIVERED", "Accepted by event bus " + name, nil
	}
	if kind == "incident" {
		if r.decide("ssm-incidents:StartIncident", arn) != "allowed" {
			return "FAILED", "AccessDenied: the caller may not call ssm-incidents:StartIncident on " + arn, nil
		}
		incident, err := r.q.e.incidentsStartFor(r.q.ctx, r.tx, arn, incidentsCause{createdBy: "events.amazonaws.com", invokedBy: "events.amazonaws.com",
			source: "aws.events", trigger: rule.ARN, dedupe: rule.ARN, related: incidentsInvolved(event), before: *r.starts})
		*r.starts++
		var refused *EventDeliveryFailure
		if errors.As(err, &refused) {
			return "FAILED", refused.Reason, nil
		}
		return "DELIVERED", "Incident " + incident, err
	}
	if r.decide("sqs:SendMessage", arn) != "allowed" {
		return "FAILED", "AccessDenied: the caller may not call sqs:SendMessage on " + arn, nil
	}
	body, err := eventsTargetBody(target.Doc, eventsInputContext{event: event, ruleARN: rule.ARN, ruleName: rule.Name, ingestion: r.at})
	if err != nil {
		return "FAILED", "InputError: " + err.Error(), nil
	}
	messageID, err := r.q.e.cfg.EventQueueSend(r.q.ctx, r.tx, r.q.region, name, string(body))
	var failure *EventDeliveryFailure
	switch {
	case errors.As(err, &failure):
		return "FAILED", failure.Reason, nil
	case err != nil:
		return "", "", err
	}
	return "DELIVERED", "SQS message " + messageID, nil
}

func eventsPutEvents(q *request) (map[string]any, error) {
	entries, _ := q.input["Entries"].([]any)
	names := make([]string, len(entries))
	seen := map[string]bool{}
	var distinct []string
	for i, item := range entries {
		entry, _ := item.(map[string]any)
		name, err := q.eventsBusName(entry["EventBusName"])
		if err != nil {
			return nil, err
		}
		names[i] = name
		if !seen[name] {
			seen[name] = true
			distinct = append(distinct, name)
		}
	}
	for _, name := range distinct {
		if err := q.authorize(q.eventsBusARN(name)); err != nil {
			return nil, err
		}
	}
	for _, name := range distinct {
		if _, err := q.eventsFindBus(q.readStore(), name); err != nil {
			return nil, err
		}
	}
	if q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("EventBridge delivery requires a policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	now := q.now()
	results := make([]any, len(entries))
	failed := int64(0)
	err = q.commit(func(tx *sql.Tx) error {
		router := &eventsRouter{q: q, tx: tx, decide: decide, starts: new(int), at: now.Format(time.RFC3339Nano)}
		failed = 0
		for i, item := range entries {
			entry, _ := item.(map[string]any)
			id, failure, err := router.publish(names[i], entry, now)
			if err != nil {
				return err
			}
			if failure != nil {
				failed++
				results[i] = failure
				continue
			}
			results[i] = map[string]any{"EventId": id}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.eventsOutput(map[string]any{"FailedEntryCount": failed, "Entries": results})
}

func eventsTestEventPattern(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	text, _ := q.input["EventPattern"].(string)
	pattern, err := parseEventPattern(text)
	if err != nil {
		return nil, err
	}
	event, err := parseEventDocument(q.input["Event"].(string))
	if err != nil {
		return nil, Failure("InvalidEventPatternException", "Event is not valid: it must be a JSON object.")
	}
	for _, field := range []string{"id", "account", "source", "time", "region", "resources", "detail-type"} {
		if _, ok := event[field]; !ok {
			return nil, Failure("InvalidEventPatternException", "Event is not valid: the mandatory field "+field+" is missing.")
		}
	}
	return q.eventsOutput(map[string]any{"Result": eventMatches(pattern, event)})
}
