package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
)

// The delivery history of a message is derived from its acceptance time, the
// documented event type of its number and the engine clock, so it is not stored
// and an old row has one too. aws_sms_progress holds only the next event of a
// message sent with a configuration set, which keeps the events of a message in
// order and lets them survive a stop. aws_sms_publications holds what became of
// each event at each event destination.
const smsEventsSchema = `;
CREATE TABLE IF NOT EXISTS aws_sms_progress(
 message TEXT PRIMARY KEY REFERENCES aws_sms_messages(id) ON DELETE CASCADE,
 step INTEGER NOT NULL CHECK(step BETWEEN 0 AND 2));
CREATE TABLE IF NOT EXISTS aws_sms_publications(
 message TEXT NOT NULL REFERENCES aws_sms_messages(id) ON DELETE CASCADE,
 step INTEGER NOT NULL CHECK(step BETWEEN 0 AND 2), destination TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('PUBLISHED','FAILED')), detail TEXT NOT NULL, at_ms INTEGER NOT NULL,
 PRIMARY KEY(message, step, destination)) WITHOUT ROWID`

const (
	smsStep = time.Second // the simulator's time between two states; AWS documents none
	// documented quota: "Number of event destinations: 5 per configuration set"
	smsMaxEventDestinations = 5
	smsStatusDescription    = "Simulated delivery: the message is kept in the simulator's local sink and was not sent to a carrier."
	// The GSM 03.38 characters of the user guide page "SMS character limits".
	// A character of the second list takes two of the 160 or 153 places.
	smsGSM         = "@£$¥èéùìòÇ\nØø\rÅåΔ_ΦΓΛΩΠΨΣΘΞÆæßÉ !\"#¤%&'()*+,-./0123456789:;<=>?¡ABCDEFGHIJKLMNOPQRSTUVWXYZÄÖÑÜ§¿abcdefghijklmnopqrstuvwxyzäöñüà"
	smsGSMExtended = "^{}\\[~]|€"
)

var smsLogGroup = regexp.MustCompile(`^[.\-_/#A-Za-z0-9]{1,512}$`)

// SMSEventTargets lets AWS End User Messaging SMS publish its events in the
// native stores, inside the caller's transaction. Each returns what identifies
// the stored event. A topic, role or log group that cannot take the event is an
// *EventDeliveryFailure. A nil function means that this process does not serve
// that service, and event destinations that need it are refused.
type SMSEventTargets struct {
	// Publish publishes on a Standard topic whose policy allows the service.
	Publish func(ctx context.Context, tx *sql.Tx, topicARN, event string) (string, error)
	// Log writes to a log stream with the event destination's role and creates
	// the stream first when it does not exist.
	Log func(ctx context.Context, tx *sql.Tx, region, group, stream, roleARN, event string) (string, error)
}

// SMSTransition is one state of a message in its simulated delivery.
type SMSTransition struct {
	EventType string `json:"eventType"`
	Status    string `json:"status"`
	At        string `json:"at"`
	Final     bool   `json:"isFinal"`
	// Publications are the event destinations the event was sent to.
	Publications []SMSPublication `json:"publications,omitempty"`
	at           time.Time
}

// SMSPublication is the result of one event at one event destination.
type SMSPublication struct {
	EventDestination string `json:"eventDestination"`
	Status           string `json:"status"`
	// Detail is the SNS message ID, the log stream ARN or the failure's reason.
	Detail string `json:"detail"`
	At     string `json:"at"`
}

// smsTransitions is the whole history of a message, future states included.
// The API reference says that TEXT_SENT is not supported, so the state between
// the queue and the outcome is the documented TEXT_PENDING. The simulator
// numbers are documented as Success or Failure only; TEXT_UNKNOWN, a failure
// "for a reason that isn't covered by one of the other event types", is the
// failure that claims no reason.
func smsTransitions(accepted time.Time, outcome string) []SMSTransition {
	final := SMSTransition{EventType: "TEXT_SUCCESSFUL", Status: "SUCCESSFUL", Final: true}
	if outcome == "FAILURE" {
		final.EventType, final.Status = "TEXT_UNKNOWN", "UNKNOWN"
	}
	steps := []SMSTransition{{EventType: "TEXT_QUEUED", Status: "QUEUED"}, {EventType: "TEXT_PENDING", Status: "PENDING"}, final}
	for i := range steps {
		steps[i].at = accepted.Add(time.Duration(i) * smsStep)
		steps[i].At = smsTime(steps[i].at)
	}
	return steps
}

func smsTime(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

// setHistory shows the states a message has reached: those that are due, and
// those whose event was published, which a clock set back does not undo.
func (m *SMSMessage) setHistory(outcome, publications string, now time.Time) error {
	var published []struct {
		Step                        int
		Destination, Status, Detail string
		At                          int64
	}
	if err := json.Unmarshal([]byte(publications), &published); err != nil {
		return err
	}
	steps, reached := smsTransitions(m.accepted, outcome), 0
	for i, step := range steps {
		if !step.at.After(now) {
			reached = i
		}
	}
	for _, p := range published {
		if p.Step < 0 || p.Step >= len(steps) {
			return errors.New("invalid stored SMS event")
		}
		steps[p.Step].Publications = append(steps[p.Step].Publications, SMSPublication{EventDestination: p.Destination, Status: p.Status, Detail: p.Detail, At: smsTime(time.UnixMilli(p.At))})
		reached = max(reached, p.Step)
	}
	m.History, m.Status, m.StatusDescription = steps[:reached+1], steps[reached].Status, smsStatusDescription
	if steps[reached].Final {
		m.Outcome = outcome
	}
	return nil
}

// smsEncoding counts the message parts as the user guide page "SMS character
// limits" describes: 160 GSM or 70 Unicode characters in a message of one part,
// 153 or 67 in each part of a longer one.
func smsEncoding(body string) (string, int) {
	encoding, single, part := "GSM", 160, 153
	width := func(r rune) int {
		if strings.ContainsRune(smsGSMExtended, r) {
			return 2
		}
		return 1
	}
	if strings.ContainsFunc(body, func(r rune) bool { return !strings.ContainsRune(smsGSM+smsGSMExtended, r) }) {
		encoding, single, part, width = "Unicode", 70, 67, utf16.RuneLen
	}
	total, parts, used := 0, 1, 0
	for _, r := range body {
		w := width(r)
		if total += w; used+w > part {
			parts, used = parts+1, 0
		}
		used += w
	}
	if total <= single {
		parts = 1
	}
	return encoding, parts
}

// smsEvent is the event of a state in the format of the user guide page "Event
// format". It has no mcc, mnc or isInternationalSend, for which the simulator
// has no value.
func smsEvent(m SMSMessage, state SMSTransition) (string, error) {
	_, sender, _ := strings.Cut(m.OriginationIdentity, ":sender-id/")
	encoding, parts := smsEncoding(m.Body)
	event := map[string]any{"eventType": state.EventType, "eventVersion": "1.0", "eventTimestamp": state.at.UnixMilli(), "isFinal": state.Final,
		"originationPhoneNumber": strings.TrimSuffix(sender, "/"+m.Country), "destinationPhoneNumber": m.Destination, "isoCountryCode": m.Country,
		"messageId": m.MessageID, "messageRequestTimestamp": m.accepted.UnixMilli(), "messageEncoding": encoding, "messageStatus": state.Status,
		"messageStatusDescription": m.StatusDescription, "totalMessageParts": parts, "totalMessagePrice": 0, "totalCarrierFee": 0}
	if m.MessageType != "" {
		event["messageType"] = m.MessageType
	}
	data, err := json.Marshal(event)
	return string(data), err
}

// RunSMSEvents publishes the events of sent messages until ctx ends.
func (e *Engine) RunSMSEvents(ctx context.Context) {
	everyTick(ctx, smsStep/2, func() { e.PublishSMSEvents(ctx) })
}

// PublishSMSEvents publishes the next event of every message that has reached
// it, one transaction per message. An event that the store cannot record is
// undone and published again by the next call.
func (e *Engine) PublishSMSEvents(ctx context.Context) {
	now := e.cfg.Now()
	rows, err := e.store.db.QueryContext(ctx, `SELECT m.id FROM aws_sms_progress p JOIN aws_sms_messages m ON m.id=p.message
 WHERE m.accepted_ms+p.step*?<=? ORDER BY m.seq`, smsStep.Milliseconds(), now.UnixMilli())
	if err != nil {
		return
	}
	var due []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			due = append(due, id)
		}
	}
	rows.Close()
	for _, id := range due {
		_ = e.publishSMSEvent(ctx, id, now)
	}
}

func (e *Engine) publishSMSEvent(ctx context.Context, id string, now time.Time) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var step int
	if err := tx.QueryRowContext(ctx, "SELECT step FROM aws_sms_progress WHERE message=?", id).Scan(&step); err != nil {
		return err
	}
	m, err := smsReadMessage(tx.QueryRowContext(ctx, smsMessageColumns+" WHERE id=?", id), now)
	if err != nil || step >= len(m.History) {
		return err
	}
	state := m.History[step]
	event, err := smsEvent(m, state)
	if err != nil {
		return err
	}
	// The configuration set decides as it is now. A deleted one publishes nothing.
	set, err := findARN(tx, smsModel, m.ConfigurationSet)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	destinations, _ := set.Document["EventDestinations"].([]any)
	for _, item := range destinations {
		d, _ := item.(map[string]any)
		if types, _ := d["MatchingEventTypes"].([]any); d["Enabled"] != true ||
			!slices.ContainsFunc(types, func(t any) bool { return t == "ALL" || t == "TEXT_ALL" || t == state.EventType }) {
			continue
		}
		name, status, detail := dataText(d["EventDestinationName"]), "PUBLISHED", ""
		refused, err := attemptDelivery(ctx, tx, func() (err error) {
			deliver := e.smsDeliver(d)
			if deliver == nil {
				return &EventDeliveryFailure{Reason: "This simulator process does not serve the service of the event destination."}
			}
			detail, err = deliver(ctx, tx, set, event)
			return err
		})
		if err != nil {
			return err
		}
		if refused != "" {
			status, detail = "FAILED", refused
		}
		if err := exactlyOne(tx.ExecContext(ctx, "INSERT INTO aws_sms_publications(message,step,destination,status,detail,at_ms) VALUES(?,?,?,?,?,?)", id, step, name, status, detail, now.UnixMilli())); err != nil {
			return err
		}
	}
	advance := "UPDATE aws_sms_progress SET step=step+1 WHERE message=?"
	if state.Final {
		advance = "DELETE FROM aws_sms_progress WHERE message=?"
	}
	if err := exactlyOne(tx.ExecContext(ctx, advance, id)); err != nil {
		return err
	}
	return tx.Commit()
}

// smsDeliver returns how an event reaches an event destination, or nil when
// this process does not serve the destination's service.
func (e *Engine) smsDeliver(destination map[string]any) func(ctx context.Context, tx *sql.Tx, set row, event string) (string, error) {
	targets := e.cfg.SMSEvents
	topic := dataText(lookupPath(destination, "SnsDestination.TopicArn"))
	_, group, logs := strings.Cut(dataText(lookupPath(destination, "CloudWatchLogsDestination.LogGroupArn")), ":log-group:")
	switch {
	case topic != "" && targets.Publish != nil:
		return func(ctx context.Context, tx *sql.Tx, _ row, event string) (string, error) {
			return targets.Publish(ctx, tx, topic, event)
		}
	case logs && targets.Log != nil:
		return func(ctx context.Context, tx *sql.Tx, set row, event string) (string, error) {
			stream := set.Name + "/" + dataText(destination["EventDestinationName"])
			return targets.Log(ctx, tx, set.Region, group, stream, dataText(lookupPath(destination, "CloudWatchLogsDestination.IamRoleArn")), event)
		}
	}
	return nil
}

func smsEventDestinationCheck(input map[string]any) error {
	if err := smsUnsupported(input, "KinesisFirehoseDestination"); err != nil {
		return err
	}
	if input["CloudWatchLogsDestination"] != nil && input["SnsDestination"] != nil {
		return smsInvalid("PARAMETERS_CANNOT_BE_USED_TOGETHER", "An event destination is either a CloudWatchLogsDestination or an SnsDestination.")
	}
	if types, _ := input["MatchingEventTypes"].([]any); slices.Contains(types, any("TEXT_SENT")) {
		return smsInvalid("INVALID_PARAMETER", "The TEXT_SENT event type is not supported.")
	}
	return nil
}

func smsCreateEventDestinationCheck(input map[string]any) error {
	if err := smsEventDestinationCheck(input); err != nil {
		return err
	}
	if input["CloudWatchLogsDestination"] == nil && input["SnsDestination"] == nil {
		return smsInvalid("MISSING_PARAMETER", "Provide a CloudWatchLogsDestination or an SnsDestination.")
	}
	return nil
}

// smsEventTarget names the destination member of the request, "" for none. Its
// resources belong to this Region and account.
func (q *request) smsEventTarget() (string, error) {
	kind, local := "", true
	scope := q.region + ":" + q.e.cfg.Account + ":"
	switch {
	case q.input["SnsDestination"] != nil:
		topic := dataText(lookupPath(q.input, "SnsDestination.TopicArn"))
		kind, local = "SnsDestination", smTopicARN.MatchString(topic) && strings.HasPrefix(topic, "arn:aws:sns:"+scope)
	case q.input["CloudWatchLogsDestination"] != nil:
		group := dataText(lookupPath(q.input, "CloudWatchLogsDestination.LogGroupArn"))
		role := dataText(lookupPath(q.input, "CloudWatchLogsDestination.IamRoleArn"))
		kind, local = "CloudWatchLogsDestination", smsLogGroup.MatchString(strings.TrimPrefix(group, "arn:aws:logs:"+scope+"log-group:")) &&
			strings.HasPrefix(role, "arn:aws:iam::"+q.e.cfg.Account+":role/")
	default:
		return "", nil
	}
	if !local {
		return "", smsInvalid("INVALID_ARN", "An event destination is a Standard SNS topic, or a log group with an IAM role, of this Region and account.")
	}
	if q.e.smsDeliver(q.input) == nil {
		return "", smsInvalid("", "This simulator process does not serve the service of the "+kind+", so no event could reach it.")
	}
	return kind, nil
}

func (q *request) smsSetARN() string {
	set := dataText(q.input["ConfigurationSetName"])
	if strings.HasPrefix(set, "arn:") {
		return set
	}
	return q.smsARN("configuration-set/" + set)
}

// smsEditDestinations changes the event destinations of a configuration set.
// edit gets the held ones and the place of the named one, -1 for none, and
// returns the new list, nil to keep it, and the event destination to show.
func (q *request) smsEditDestinations(edit func(tx *sql.Tx, held []any, at int) ([]any, any, error)) (map[string]any, error) {
	arn := q.smsSetARN()
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var set row
	var shown any
	err := q.commit(func(tx *sql.Tx) (err error) {
		if set, err = q.smsRow(tx, "configurationSet", "configuration-set", arn, dataText(q.input["ConfigurationSetName"])); err != nil {
			return err
		}
		held, _ := set.Document["EventDestinations"].([]any)
		at := slices.IndexFunc(held, func(item any) bool {
			d, _ := item.(map[string]any)
			return d["EventDestinationName"] == q.input["EventDestinationName"]
		})
		var left []any
		if left, shown, err = edit(tx, held, at); err != nil || left == nil {
			return err
		}
		set.Document["EventDestinations"] = left
		return updateRow(tx, set)
	})
	if err != nil {
		return nil, err
	}
	return q.smsOutput(map[string]any{"ConfigurationSetArn": set.ARN, "ConfigurationSetName": set.Name, "EventDestination": shown}, nil)
}

func smsCreateEventDestination(q *request) (map[string]any, error) {
	kind, err := q.smsEventTarget()
	if err != nil {
		return nil, err
	}
	name := dataText(q.input["EventDestinationName"])
	return q.smsEditDestinations(func(tx *sql.Tx, held []any, at int) ([]any, any, error) {
		_, replayed, err := q.smsReplay(tx)
		switch {
		case err != nil:
			return nil, nil, err
		case replayed && at < 0:
			return nil, nil, smsConflict("", "", "", "The resource created with this client token no longer exists.")
		case replayed:
			return nil, held[at], nil
		case at >= 0:
			return nil, nil, smsConflict("RESOURCE_ALREADY_EXISTS", "event-destination", name, "The configuration set already has the event destination "+name+".")
		case len(held) >= smsMaxEventDestinations:
			return nil, nil, smsQuota("EVENT_DESTINATIONS_PER_CONFIGURATION_SET", "The configuration set already has 5 event destinations.")
		}
		added := map[string]any{"EventDestinationName": name, "Enabled": true, "MatchingEventTypes": q.input["MatchingEventTypes"], kind: q.input[kind]}
		return append(held, added), added, q.smsRemember(tx, q.smsSetARN())
	})
}

func smsUpdateEventDestination(q *request) (map[string]any, error) {
	kind, err := q.smsEventTarget()
	if err != nil {
		return nil, err
	}
	return q.smsNamedDestination(func(held []any, at int) ([]any, any, error) {
		changed, _ := held[at].(map[string]any)
		if kind != "" && changed[kind] == nil {
			name := dataText(q.input["EventDestinationName"])
			return nil, nil, smsConflict("EVENT_DESTINATION_MISMATCH", "event-destination", name, "The type of the event destination "+name+" cannot be changed.")
		}
		for _, member := range []string{"Enabled", "MatchingEventTypes", kind} {
			if value, sent := q.input[member]; sent {
				changed[member] = value
			}
		}
		return held, changed, nil
	})
}

func smsDeleteEventDestination(q *request) (map[string]any, error) {
	return q.smsNamedDestination(func(held []any, at int) ([]any, any, error) {
		return slices.Delete(slices.Clone(held), at, at+1), held[at], nil // Never nil, which would keep the list.
	})
}

// smsNamedDestination edits an event destination that must exist.
func (q *request) smsNamedDestination(edit func(held []any, at int) ([]any, any, error)) (map[string]any, error) {
	return q.smsEditDestinations(func(_ *sql.Tx, held []any, at int) ([]any, any, error) {
		if at < 0 {
			return nil, nil, smsNotFound("event-destination", dataText(q.input["EventDestinationName"]))
		}
		return edit(held, at)
	})
}
