package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// How an incident begins: with StartIncident, with a matched EventBridge rule
// or with a CloudWatch alarm that goes into ALARM. All three open the incident
// of a response plan in the transaction of what caused it, engage the contacts
// of the plan and publish on its SNS topics.

const (
	// The event types that Incident Manager records itself, as the AWS CLI
	// reference shows them for ssm-incidents list-timeline-events.
	incidentsUpdated    = "SSM Incident Record Update"
	incidentsNotStarted = "SSM Automation Execution Start Failure for Incident"
	// incidentsNotEngaged is a type of the simulator: AWS documents none for a
	// contact that could not be engaged.
	incidentsNotEngaged = "Simulator Engagement Start Failure"
	// incidentsMaxNotices is the simulator's own limit of kept SNS attempts per
	// incident, and of kept alarm actions.
	incidentsMaxNotices = 100
	// incidentsMaxStarts is the simulator's own limit of starts by a service in
	// one transaction, which every other request waits for: one PutEvents may
	// match hundreds of rules, and one PutMetricData may change 100 alarms.
	incidentsMaxStarts = 50
	incidentsAlarmKind = "alarmAction"
)

var incidentsPlanName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,200}$`)

// incidentsCause is what an incident record tells about its start.
type incidentsCause struct {
	createdBy, source  string
	invokedBy, trigger string // the AWS service, and the ARN of the alarm or rule
	dedupe             string // used within the response plan when it names no string
	related            []map[string]any
	before             int // the starts that the same transaction already made
	// engaged holds the contacts that the caller may engage. A service that
	// starts an incident engages through the service-linked role of Incident
	// Manager, which may engage every contact; it leaves engaged nil.
	engaged map[string]bool
}

func incidentsStart(q *request) (map[string]any, error) {
	planARN, _ := q.input["responsePlanArn"].(string)
	if err := q.authorize(planARN); err != nil {
		return nil, err
	}
	cause := incidentsCause{createdBy: q.principal, source: incidentsDefaultSource, engaged: map[string]bool{}}
	given, _ := q.input["relatedItems"].([]any)
	for _, item := range given {
		cause.related = append(cause.related, item.(map[string]any))
	}
	if details, ok := q.input["triggerDetails"].(map[string]any); ok {
		cause.source, cause.trigger = dataText(details["source"]), dataText(details["triggerArn"])
	}
	// Incident Manager calls StartEngagement with the permissions of the caller
	// of StartIncident (forward access sessions), so the caller needs both.
	plan, err := q.incidentsRow(q.e.store.db, incidentsPlanKind, planARN)
	if err != nil {
		return nil, err
	}
	for _, contact := range incidentsEngagements(plan) {
		if err := q.authorizeAction("ssm-contacts:StartEngagement", contact); err != nil {
			return nil, err
		}
		cause.engaged[contact] = true
	}
	var arn string
	err = q.commit(func(tx *sql.Tx) error {
		arn, err = q.incidentsOpen(tx, planARN, cause)
		return err
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"incidentRecordArn": arn}, nil
}

func incidentsEngagements(plan row) []string {
	list, _ := plan.Document["engagements"].([]any)
	out := []string{}
	for _, item := range list {
		if arn := dataText(item); !slices.Contains(out, arn) {
			out = append(out, arn)
		}
	}
	return out
}

// incidentsOpen starts the incident of a response plan, or returns the open
// incident that absorbs the start.
func (q *request) incidentsOpen(tx *sql.Tx, planARN string, cause incidentsCause) (string, error) {
	plan, err := q.incidentsRow(tx, incidentsPlanKind, planARN)
	if err != nil {
		return "", err
	}
	set, err := q.incidentsSet(tx)
	if err != nil {
		return "", err
	}
	if set == nil {
		return "", &fault{kind: "notfound", message: "Incident Manager needs a replication set; create one with CreateReplicationSet first."}
	}
	if token := dataText(q.input["clientToken"]); token != "" {
		same, err := q.incidentsHaving(tx, incidentsToken, token)
		if err != nil {
			return "", err
		}
		replay, err := q.incidentsReplay(same, "clientToken")
		if err != nil {
			return "", err
		}
		if replay != nil {
			return replay.ARN, nil
		}
	}
	template, _ := plan.Document["incidentTemplate"].(map[string]any)
	id := newID("uuid", "")
	dedupe := dataText(template["dedupeString"])
	shared := dedupe != "" // A string of the template also absorbs the starts of other plans.
	if !shared {
		dedupe = cause.dedupe
	}
	if dedupe != "" {
		// An open incident with the same string absorbs the newer one.
		same, err := q.incidentsHaving(tx, "dedupeString", dedupe)
		if err != nil {
			return "", err
		}
		for _, r := range same {
			if r.Document["status"] == "OPEN" && (shared || r.Document[incidentsPlanARN] == plan.ARN) {
				return r.ARN, nil
			}
		}
	} else {
		dedupe = id
	}
	arn := q.incidentsARN("incident-record/" + plan.Name + "/" + id)
	tags := map[string]string{}
	given, _ := template["incidentTags"].(map[string]any)
	for key, value := range given {
		tags[key], _ = value.(string)
	}
	now := q.now().Format(time.RFC3339Nano)
	source := map[string]any{"createdBy": cause.createdBy, "source": cause.source}
	if cause.trigger != "" {
		source["resourceArn"] = cause.trigger
	}
	if cause.invokedBy != "" {
		source["invokedBy"] = cause.invokedBy
	}
	doc := map[string]any{"arn": arn, "title": template["title"], "impact": template["impact"], "status": "OPEN",
		"creationTime": now, "lastModifiedTime": now, "lastModifiedBy": cause.createdBy, "dedupeString": dedupe,
		"incidentRecordSource": source, incidentsPlanARN: plan.ARN}
	for _, key := range []string{"title", "impact"} {
		if value, ok := q.input[key]; ok {
			doc[key] = value
		}
	}
	for _, key := range []string{"summary", "notificationTargets"} {
		if value, ok := template[key]; ok {
			doc[key] = value
		}
	}
	if channel, ok := plan.Document["chatChannel"].(map[string]any); ok && channel["chatbotSns"] != nil {
		doc["chatChannel"] = channel
	}
	q.incidentsSeal(doc, "clientToken")
	incident := row{Kind: incidentsRecordKind, ID: id, Name: id, ARN: arn, Tags: tags, Document: doc}
	if err := q.incidentsInsert(tx, incident); err != nil {
		return "", err
	}
	if err := q.incidentsAddRelated(tx, incident, cause.related); err != nil {
		return "", err
	}
	if err := q.incidentsRecordEvent(tx, incident, "Custom Event", "Incident Started"); err != nil {
		return "", err
	}
	actions, _ := plan.Document["actions"].([]any)
	for _, action := range actions {
		automation, _ := action.(map[string]any)["ssmAutomation"].(map[string]any)
		if err := q.incidentsRecordEvent(tx, incident, incidentsNotStarted, map[string]any{"documentName": automation["documentName"],
			"reason": "The simulator has no AWS Systems Manager Automation; the runbook was not run."}); err != nil {
			return "", err
		}
	}
	if err := q.incidentsEngage(tx, plan, incident, cause); err != nil {
		return "", err
	}
	if err := withinBudget(tx); err != nil { // Once for the incident and its engagements.
		return "", err
	}
	return arn, q.incidentsNotify(tx, incident, "Incident started")
}

// incidentsHaving lists the incident records whose document has the value in a
// member. SQLite compares them, so that each of many starts in one transaction
// does not decode every record.
func (q *request) incidentsHaving(tx *sql.Tx, member, value string) ([]row, error) {
	return listWhere(tx, "service=? AND region=? AND kind=? AND json_extract(document,'$."+member+"')=?", incidentsService, q.region, incidentsRecordKind, value)
}

// incidentsEngage starts an engagement of every contact and escalation plan of
// the response plan, in the Region of its ARN. A contact that cannot be engaged
// does not stop the incident: the timeline tells the responders who was not.
func (q *request) incidentsEngage(tx *sql.Tx, plan, incident row, cause incidentsCause) error {
	for _, arn := range incidentsEngagements(plan) {
		if cause.engaged != nil && !cause.engaged[arn] {
			return &fault{kind: "conflict", message: "The response plan changed while the request was authorized; retry the request."}
		}
		// AWS does not document the text of these messages. An SMS channel gets
		// the public one, which names no incident details.
		title := dataText(incident.Document["title"])
		message := map[string]any{"Sender": cause.createdBy, "IncidentId": incident.ARN, "Subject": "Incident: " + title,
			"Content":       fmt.Sprintf("Incident: %s\nImpact: %v\nRecord: %s", title, incident.Document["impact"], incident.ARN),
			"PublicSubject": "Incident Manager", "PublicContent": "You are engaged in an incident. Open Incident Manager for the details."}
		reason, err := incidentsAttempt(q.ctx, tx, func() error {
			contact, err := findARN(tx, contactsModel, arn)
			if errors.Is(err, sql.ErrNoRows) || err == nil && contact.Kind != contactsKind {
				return contactsMissing("contact", arn)
			}
			if err != nil {
				return err
			}
			if err := q.e.contactsSettle(tx, contact.Region, q.now()); err != nil {
				return err
			}
			_, err = q.e.contactsEngage(tx, contact, message, q.now())
			return err
		})
		if err != nil {
			return err
		}
		if reason != "" {
			if err := q.incidentsRecordEvent(tx, incident, incidentsNotEngaged, map[string]any{"contactArn": arn, "reason": reason}); err != nil {
				return err
			}
		}
	}
	return nil
}

// incidentsRecordEvent writes an event of Incident Manager itself on the
// timeline. A full timeline drops it: the documented quota must not stop an update.
func (q *request) incidentsRecordEvent(tx *sql.Tx, incident row, kind string, data any) error {
	held, err := countKind(tx, incidentsService, q.region, incidentsEventKind, incident.ID)
	if err != nil || held >= incidentsMaxEvents {
		return err
	}
	text, err := json.Marshal(data)
	if err != nil {
		return err
	}
	id, now := newID("uuid", ""), q.now().Format(time.RFC3339Nano)
	return q.incidentsInsert(tx, row{Kind: incidentsEventKind, Parent: incident.ID, ID: id, Name: id, ARN: incident.ARN + "/timeline-event/" + id, Tags: map[string]string{},
		Document: map[string]any{"eventId": id, "incidentRecordArn": incident.ARN, "eventData": string(text), "eventType": kind,
			"eventTime": now, "eventUpdatedTime": now, "eventReferences": []any{}}})
}

// incidentsTemplate applies the incidentTemplate members of UpdateResponsePlan,
// which name the members of the stored template one by one.
func incidentsTemplate(q *request, _ *sql.Tx, r *row) error {
	template, _ := r.Document["incidentTemplate"].(map[string]any)
	for _, member := range incidentsTemplateMembers {
		if value, ok := q.input[member]; ok {
			name := strings.TrimPrefix(member, "incidentTemplate")
			if name == "Tags" {
				name = "IncidentTags"
			}
			template[strings.ToLower(name[:1])+name[1:]] = stored(value)
		}
	}
	return nil
}

var incidentsTemplateMembers = []string{"incidentTemplateDedupeString", "incidentTemplateImpact", "incidentTemplateNotificationTargets",
	"incidentTemplateSummary", "incidentTemplateTags", "incidentTemplateTitle"}

// ---- SNS topics of an incident ----

// incidentsNotify publishes a change on the topics of the incident's chat
// channel and notification targets. A topic that refuses does not undo the
// change; the attempt is kept with its reason.
func (q *request) incidentsNotify(tx *sql.Tx, incident row, what string) error {
	var topics []string
	add := func(value any) {
		if arn := dataText(value); arn != "" && !slices.Contains(topics, arn) {
			topics = append(topics, arn)
		}
	}
	channel, _ := incident.Document["chatChannel"].(map[string]any)
	chat, _ := channel["chatbotSns"].([]any)
	for _, arn := range chat {
		add(arn)
	}
	targets, _ := incident.Document["notificationTargets"].([]any)
	for _, target := range targets {
		entry, _ := target.(map[string]any)
		add(entry["snsTopicArn"])
	}
	if len(topics) == 0 {
		return nil
	}
	body, err := json.Marshal(map[string]any{"source": "aws.ssm-incidents", "event": what, "incidentRecordArn": incident.ARN, "title": incident.Document["title"],
		"impact": incident.Document["impact"], "status": incident.Document["status"], "time": incident.Document["lastModifiedTime"]})
	if err != nil {
		return err
	}
	for _, topic := range topics {
		message := ""
		reason, err := attemptDelivery(q.ctx, tx, func() (err error) {
			if q.e.cfg.IncidentPublish == nil {
				return &EventDeliveryFailure{Reason: "Amazon SNS is not served by this simulator process."}
			}
			message, err = q.e.cfg.IncidentPublish(q.ctx, tx, topic, string(body))
			return err
		})
		if err != nil {
			return err
		}
		notice := map[string]any{"incidentRecordArn": incident.ARN, "topicArn": topic, "event": what, "messageId": message, "failure": reason, "at": q.now().Format(time.RFC3339Nano)}
		if err := q.incidentsKeep(tx, incidentsNoticeKind, incident.ID, incident.ARN+"/notification/", notice); err != nil {
			return err
		}
	}
	return nil
}

// incidentsKeep stores one attempt and drops the oldest beyond the limit. That
// limit bounds the attempts, not the budget: an alarm must be able to change its
// state, and the simulator to start, when the budget is exhausted.
func (q *request) incidentsKeep(tx *sql.Tx, kind, parent, prefix string, document map[string]any) error {
	id := newID("uuid", "")
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	if err := insertUnchecked(tx, row{Service: incidentsService, Region: q.region, Kind: kind, Parent: parent, ID: id, Name: id, ARN: prefix + id,
		Tags: map[string]string{}, Document: document, Seq: seq}); err != nil {
		return err
	}
	_, err = tx.ExecContext(q.ctx, `DELETE FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=? AND seq NOT IN
 (SELECT seq FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=? ORDER BY seq DESC LIMIT ?)`,
		incidentsService, q.region, kind, parent, incidentsService, q.region, kind, parent, incidentsMaxNotices)
	return err
}

// incidentsAttempt runs a step that a refusal undoes completely, and returns
// the message of the refusal.
func incidentsAttempt(ctx context.Context, tx *sql.Tx, step func() error) (string, error) {
	return attemptDelivery(ctx, tx, func() error {
		err := step()
		var refused *fault
		if errors.As(err, &refused) && refused.kind != "internal" {
			return &EventDeliveryFailure{Reason: refused.message}
		}
		return err
	})
}

// ---- starts by other services ----

// incidentsPlanTarget reports whether an ARN has the form of a response plan
// of this account.
func (e *Engine) incidentsPlanTarget(arn string) bool {
	name, ok := strings.CutPrefix(arn, "arn:aws:ssm-incidents::"+e.cfg.Account+":response-plan/")
	return ok && incidentsPlanName.MatchString(name)
}

// incidentsStartFor starts an incident for a service in the caller's
// transaction. What Incident Manager refuses is an *EventDeliveryFailure and
// leaves nothing behind.
func (e *Engine) incidentsStartFor(ctx context.Context, tx *sql.Tx, plan string, cause incidentsCause) (string, error) {
	if cause.before >= incidentsMaxStarts {
		return "", &EventDeliveryFailure{Reason: fmt.Sprintf("The simulator makes at most %d starts of incidents for one request; this one was not made.", incidentsMaxStarts)}
	}
	q := &request{e: e, region: globalScope, principal: cause.createdBy, ctx: ctx}
	arn := ""
	reason, err := incidentsAttempt(ctx, tx, func() (err error) {
		arn, err = q.incidentsOpen(tx, plan, cause)
		return err
	})
	if err == nil && reason != "" {
		err = &EventDeliveryFailure{Reason: reason}
	}
	return arn, err
}

// incidentsInvolved turns the resources of an event into related items, as the
// user guide describes for incidents that a rule starts.
func incidentsInvolved(event map[string]any) []map[string]any {
	resources, _ := event["resources"].([]any)
	var out []map[string]any
	seen := map[string]bool{}
	for _, resource := range resources {
		if arn := dataText(resource); len(out) < incidentsMaxRelatedItems && !seen[arn] {
			seen[arn] = true
			out = append(out, map[string]any{"identifier": map[string]any{"type": "INVOLVED_RESOURCE", "value": map[string]any{"arn": arn}}})
		}
	}
	return out
}

// StartAlarmIncident performs the action of a CloudWatch alarm that went into
// the ALARM state, in the transaction of that change. A refused action does not
// undo the change: the attempt is kept with its reason for the team operator.
// before counts the actions that the transaction already performed.
func (e *Engine) StartAlarmIncident(ctx context.Context, tx *sql.Tx, alarmARN, planARN string, before int) error {
	const cloudWatch = "cloudwatch.amazonaws.com"
	incident, err := e.incidentsStartFor(ctx, tx, planARN, incidentsCause{createdBy: cloudWatch, invokedBy: cloudWatch, source: "aws.cloudwatch", trigger: alarmARN, dedupe: alarmARN, before: before})
	var refused *EventDeliveryFailure
	if err != nil && !errors.As(err, &refused) {
		return err
	}
	attempt := map[string]any{"alarmArn": alarmARN, "responsePlanArn": planARN, "incidentRecordArn": incident, "failure": "", "at": e.cfg.Now().UTC().Format(time.RFC3339Nano)}
	if refused != nil {
		attempt["failure"] = refused.Reason
	}
	return (&request{e: e, region: globalScope, ctx: ctx}).incidentsKeep(tx, incidentsAlarmKind, "", "arn:aws:ssm-incidents::"+e.cfg.Account+":alarm-action/", attempt)
}

// IncidentAttempts are the kept publications on SNS topics of a Region and the
// kept actions of its alarms, newest first.
type IncidentAttempts struct {
	Notifications []map[string]any `json:"notifications"`
	AlarmActions  []map[string]any `json:"alarmActions"`
}

func (e *Engine) IncidentAttempts(region string) (IncidentAttempts, error) {
	out := IncidentAttempts{Notifications: []map[string]any{}, AlarmActions: []map[string]any{}}
	for _, kept := range []struct {
		kind, member string
		into         *[]map[string]any
	}{{incidentsNoticeKind, "topicArn", &out.Notifications}, {incidentsAlarmKind, "alarmArn", &out.AlarmActions}} {
		rows, err := listKind(e.store.db, incidentsService, kept.kind)
		if err != nil {
			return out, err
		}
		for _, r := range slices.Backward(rows) {
			if parts := strings.Split(dataText(r.Document[kept.member]), ":"); len(parts) > 3 && parts[3] == region {
				*kept.into = append(*kept.into, r.Document)
			}
		}
	}
	return out, nil
}
