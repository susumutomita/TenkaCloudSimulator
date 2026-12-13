package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Amazon Connect task contacts. StartTaskContact runs the published flow it
// names once, synchronously and against stored state only: it sets contact
// attributes, compares them, sets a target queue and queues the contact, or
// disconnects it. A queued task stays active until StopContact or until its
// documented maximum duration ends. No agent, routing, voice, chat or media
// exists. Nothing runs in the background: expiry and retention are evaluated
// against the engine clock when a request reads or writes a contact.
const connectContactSchema = `
CREATE TABLE IF NOT EXISTS aws_connect_contacts(
 arn TEXT PRIMARY KEY,
 instance_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL, name TEXT NOT NULL, description TEXT, flow_id TEXT NOT NULL,
 attributes TEXT NOT NULL, queue_id TEXT, enqueued_ms INTEGER,
 initiated_ms INTEGER NOT NULL, updated_ms INTEGER NOT NULL,
 disconnected_ms INTEGER, disconnect_reason TEXT,
 client_token TEXT, fingerprint TEXT NOT NULL,
 UNIQUE(instance_arn, id));
CREATE UNIQUE INDEX IF NOT EXISTS aws_connect_contacts_token ON aws_connect_contacts(instance_arn, client_token) WHERE client_token IS NOT NULL;
CREATE INDEX IF NOT EXISTS aws_connect_contacts_queue ON aws_connect_contacts(instance_arn, queue_id);`

const (
	// connectTaskDuration is the default maximum duration of a task
	// ("Maximum duration of a task | Default is 7 days", Amazon Connect
	// feature specifications).
	connectTaskDuration = 7 * 24 * time.Hour
	// connectContactMonths is the documented retention: "Contact information
	// remains available in Amazon Connect for 24 months from the
	// InitiationTimestamp, and then it is deleted."
	connectContactMonths = 24
	// connectActiveTasks is the documented default quota of concurrent active
	// tasks per instance.
	connectActiveTasks = 2500
	// connectStoredContacts is a simulator limit on stored contacts per instance.
	connectStoredContacts = 10000
)

// connectStartTaskUnsupported are StartTaskContact members whose behaviour
// needs resources the simulator does not hold.
var connectStartTaskUnsupported = []string{"PreviousContactId", "RelatedContactId", "References", "ScheduledTime", "TaskTemplateId", "QuickConnectId", "SegmentAttributes"}

type connectContact struct {
	arn, instanceARN, id, name, flowID string
	description, queueID, reason       sql.NullString
	enqueued, disconnected             sql.NullInt64
	initiated, updated                 int64
	attributes                         map[string]string
	token                              sql.NullString
	fingerprint                        string
}

const connectContactColumns = "c.arn, c.instance_arn, c.id, c.name, c.description, c.flow_id, c.attributes, c.queue_id, c.enqueued_ms, c.initiated_ms, c.updated_ms, c.disconnected_ms, c.disconnect_reason, c.client_token, c.fingerprint"

func scanConnectContact(s scanner) (connectContact, error) {
	var c connectContact
	var attributes string
	if err := s.Scan(&c.arn, &c.instanceARN, &c.id, &c.name, &c.description, &c.flowID, &attributes, &c.queueID, &c.enqueued, &c.initiated, &c.updated, &c.disconnected, &c.reason, &c.token, &c.fingerprint); err != nil {
		return c, err
	}
	if err := json.Unmarshal([]byte(attributes), &c.attributes); err != nil || c.attributes == nil {
		return c, errors.New("stored Amazon Connect contact attributes are corrupt")
	}
	return c, nil
}

// visible reports whether the contact is still retained at now.
func (c *connectContact) visible(now time.Time) bool {
	return now.Before(time.UnixMilli(c.initiated).UTC().AddDate(0, connectContactMonths, 0))
}

// effective applies the task duration: an active task ends with EXPIRED when
// its maximum duration has passed.
func (c *connectContact) effective(now time.Time) {
	if c.disconnected.Valid {
		return
	}
	end := c.initiated + connectTaskDuration.Milliseconds()
	if now.UnixMilli() >= end {
		c.disconnected = sql.NullInt64{Int64: end, Valid: true}
		c.reason = sql.NullString{String: "EXPIRED", Valid: true}
		if c.updated < end {
			c.updated = end
		}
	}
}

func (q *request) connectContacts() (map[string]any, error) {
	switch q.op.Name {
	case "StartTaskContact":
		return q.connectStartTask()
	case "DescribeContact":
		return q.connectDescribeContact()
	case "StopContact":
		return q.connectStopContact()
	case "GetContactAttributes":
		return q.connectGetAttributes()
	case "UpdateContactAttributes":
		return q.connectUpdateAttributes()
	}
	return nil, errors.New("unknown Amazon Connect contact operation")
}

func connectContactHandle(q *request) (map[string]any, error) { return q.connectContacts() }

// connectBaseARN is the instance ARN built from the request's InstanceId, an
// instance ID or ARN, for authorization before anything is read.
func (q *request) connectBaseARN() string {
	return fmt.Sprintf("arn:aws:connect:%s:%s:instance/%s", q.region, q.e.cfg.Account, chainID(dataText(q.input["InstanceId"])))
}

func (q *request) connectProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode Amazon Connect output")
	}
	return out.(map[string]any), nil
}

// connectAttributesInput validates a request Attributes map with the
// documented key rule and the 32,768-byte limit.
func connectAttributesInput(raw any) (map[string]string, error) {
	out := map[string]string{}
	values, _ := raw.(map[string]any)
	for key, value := range values {
		text, _ := value.(string)
		if !connectAttributeKey.MatchString(key) {
			return nil, Failure("InvalidParameterException", "Attribute keys may contain only alphanumeric, dash and underscore characters.")
		}
		if err := connectText("Attribute value", text); err != nil {
			return nil, err
		}
		out[key] = text
	}
	if connectAttributeBytes(out) > connectAttributesBytes {
		return nil, Failure("InvalidParameterException", "There can be up to 32,768 UTF-8 bytes across all attributes of a contact.")
	}
	return out, nil
}

func connectInstanceRow(tx querier, region, identifier string) (row, error) {
	found, err := findIdentity(tx, "connect", region, "instance", "", identifier)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, Failure("ResourceNotFoundException", "The Amazon Connect instance "+identifier+" does not exist.")
	}
	return found, err
}

func (q *request) connectStartTask() (map[string]any, error) {
	for _, member := range connectStartTaskUnsupported {
		if _, ok := q.input[member]; ok {
			return nil, Failure("InvalidRequestException", member+" is not supported by the simulator; start a task with ContactFlowId.")
		}
	}
	flowID, _ := q.input["ContactFlowId"].(string)
	if flowID == "" {
		return nil, Failure("InvalidRequestException", "ContactFlowId is required: task templates and quick connects are not supported by the simulator.")
	}
	name, _ := q.input["Name"].(string)
	if err := connectText("Name", name); err != nil {
		return nil, err
	}
	description, hasDescription := q.input["Description"].(string)
	if err := connectText("Description", description); err != nil {
		return nil, err
	}
	attributes, err := connectAttributesInput(q.input["Attributes"])
	if err != nil {
		return nil, err
	}
	contactID, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	base := q.connectBaseARN()
	// StartTaskContact is authorized on the flow and on the new contact, the
	// resource types the service authorization reference lists for it.
	flowARN := base + "/contact-flow/" + flowID
	if strings.HasPrefix(flowID, "arn:") {
		flowARN = flowID
	}
	if err := q.authorize(flowARN); err != nil {
		return nil, err
	}
	if err := q.authorize(base + "/contact/" + contactID); err != nil {
		return nil, err
	}
	token, hasToken := q.input["ClientToken"].(string)
	digest := fingerprint(q.input, "ClientToken")
	now := q.now()
	result := contactID
	err = q.commit(func(tx *sql.Tx) error {
		instance, err := connectInstanceRow(tx, q.region, dataText(q.input["InstanceId"]))
		if err != nil {
			return err
		}
		if instance.Document["InstanceStatus"] != "ACTIVE" {
			return Failure("InvalidRequestException", "The Amazon Connect instance is not ACTIVE.")
		}
		if hasToken {
			replay, err := scanConnectContact(tx.QueryRow("SELECT "+connectContactColumns+" FROM aws_connect_contacts c WHERE c.instance_arn=? AND c.client_token=?", instance.ARN, token))
			switch {
			case err == nil && replay.visible(now) && replay.fingerprint == digest:
				result = replay.id
				return nil
			case err == nil && replay.visible(now):
				return Failure("InvalidRequestException", "The ClientToken was used with different parameters.")
			case err != nil && !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		if err := connectPurge(tx, instance.ARN, now); err != nil {
			return err
		}
		// The flow is named by its ID or by its ARN in this instance, never by name.
		flow, err := findIdentity(tx, "connect", q.region, "contactFlow", instance.ID, flowID)
		if errors.Is(err, sql.ErrNoRows) {
			return Failure("ResourceNotFoundException", "The flow "+flowID+" does not exist in the instance.")
		}
		if err != nil {
			return err
		}
		if flow.Document["Type"] != "CONTACT_FLOW" || flow.Document["Status"] != "PUBLISHED" {
			return Failure("InvalidRequestException", "A task runs a published flow of type CONTACT_FLOW.")
		}
		content, _ := flow.Document["Content"].(string)
		parsed, problems := parseConnectFlow(content)
		if len(problems) > 0 {
			return errors.New("stored published Amazon Connect flow does not validate")
		}
		var stored, active int
		if err := tx.QueryRow(`SELECT count(*), coalesce(sum(disconnected_ms IS NULL AND initiated_ms > ?), 0) FROM aws_connect_contacts WHERE instance_arn=?`,
			now.UnixMilli()-connectTaskDuration.Milliseconds(), instance.ARN).Scan(&stored, &active); err != nil {
			return err
		}
		if active >= connectActiveTasks {
			return Failure("ServiceQuotaExceededException", fmt.Sprintf("The instance has %d active tasks, the concurrent active tasks quota.", connectActiveTasks))
		}
		if stored >= connectStoredContacts {
			return Failure("ServiceQuotaExceededException", fmt.Sprintf("The simulator stores at most %d contacts per instance.", connectStoredContacts))
		}
		run, err := connectRun(tx, q.region, instance, parsed, attributes, now)
		if err != nil {
			return err
		}
		encoded, err := json.Marshal(run.attributes)
		if err != nil {
			return err
		}
		var desc, queue, reason, tokenValue any
		var enqueued, disconnected any
		if hasDescription {
			desc = description
		}
		if run.queued != "" {
			queue, enqueued = run.queued, now.UnixMilli()
		} else {
			disconnected, reason = now.UnixMilli(), "CONTACT_FLOW_DISCONNECT"
		}
		if hasToken {
			tokenValue = token
		}
		_, err = tx.Exec(`INSERT INTO aws_connect_contacts(arn, instance_arn, id, name, description, flow_id, attributes, queue_id, enqueued_ms, initiated_ms, updated_ms, disconnected_ms, disconnect_reason, client_token, fingerprint)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, instance.ARN+"/contact/"+contactID, instance.ARN, contactID, name, desc, flow.ID, string(encoded),
			queue, enqueued, now.UnixMilli(), now.UnixMilli(), disconnected, reason, tokenValue, digest)
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.connectProject(map[string]any{"ContactId": result})
}

// connectPurge deletes the contacts of an instance whose 24-month retention
// has ended, inside the caller's write transaction.
func connectPurge(tx *sql.Tx, instanceARN string, now time.Time) error {
	// Every contact older than 24 months is older than 700 days; the exact
	// calendar rule is applied to the candidates.
	rows, err := tx.Query("SELECT arn, initiated_ms FROM aws_connect_contacts WHERE instance_arn=? AND initiated_ms <= ?", instanceARN, now.Add(-700*24*time.Hour).UnixMilli())
	if err != nil {
		return err
	}
	var expired []string
	for rows.Next() {
		var c connectContact
		if err := rows.Scan(&c.arn, &c.initiated); err != nil {
			rows.Close()
			return err
		}
		if !c.visible(now) {
			expired = append(expired, c.arn)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, arn := range expired {
		if _, err := tx.Exec("DELETE FROM aws_connect_contacts WHERE arn=?", arn); err != nil {
			return err
		}
	}
	return nil
}

type connectRunResult struct {
	attributes map[string]string
	queued     string // the queue ID the task waits in, or empty when the flow ended it
}

// connectRun runs a validated, acyclic flow once. Each action runs at most
// once, so a run takes at most 250 steps.
func connectRun(tx *sql.Tx, region string, instance row, flow *connectFlow, attributes map[string]string, now time.Time) (connectRunResult, error) {
	result := connectRunResult{attributes: attributes}
	target := ""
	current := flow.start
	for steps := 0; current != "" && steps <= connectFlowMaxActions; steps++ {
		action := flow.actions[current]
		failure := ""
		next := action.next
		switch action.kind {
		case "DisconnectParticipant":
			return result, nil
		case "UpdateContactAttributes":
			// "either all attributes are set or none are set"; a contact over
			// 32 KB of attributes takes the error branch.
			merged := map[string]string{}
			for key, value := range result.attributes {
				merged[key] = value
			}
			for key, value := range action.attributes {
				merged[key] = value
			}
			if connectAttributeBytes(merged) > connectAttributesBytes {
				failure = "NoMatchingError"
			} else {
				result.attributes = merged
			}
		case "Compare":
			value, present := result.attributes[action.compareKey]
			failure = "NoMatchingCondition"
			for _, condition := range action.conditions {
				if present && connectCompare(condition.operator, condition.operand, value) {
					failure, next = "", condition.next
					break
				}
			}
		case "UpdateContactTargetQueue":
			queue, err := findIdentity(tx, "connect", region, "queue", instance.ID, action.queueID)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				failure = "NoMatchingError"
			case err != nil:
				return result, err
			default:
				target = queue.ID
			}
		case "TransferContactToQueue":
			if target == "" {
				failure = "NoMatchingError"
				break
			}
			queue, err := findIdentity(tx, "connect", region, "queue", instance.ID, target)
			if err != nil {
				return result, err
			}
			full, err := connectQueueFull(tx, instance, queue, now)
			if err != nil {
				return result, err
			}
			if !full {
				result.queued = target
				return result, nil
			}
			failure = "QueueAtCapacity"
		}
		if failure != "" {
			branch, ok := action.errors[failure]
			if !ok {
				branch = action.errors["NoMatchingError"]
			}
			next = branch
		}
		current = next
	}
	// A flow that ends without queueing the task ends the contact, as
	// EndFlowExecution documents for a flow that ends before the contact is
	// put into a queue.
	return result, nil
}

// connectQueueFull reports whether the queue holds MaxContacts active tasks.
// A queue without MaxContacts has no capacity limit in the simulator.
func connectQueueFull(tx *sql.Tx, instance row, queue row, now time.Time) (bool, error) {
	limit, ok := queue.Document["MaxContacts"].(json.Number)
	if !ok {
		return false, nil
	}
	max, err := limit.Int64()
	if err != nil {
		return false, err
	}
	var queued int64
	err = tx.QueryRow("SELECT count(*) FROM aws_connect_contacts WHERE instance_arn=? AND queue_id=? AND disconnected_ms IS NULL AND initiated_ms > ?",
		instance.ARN, queue.ID, now.UnixMilli()-connectTaskDuration.Milliseconds()).Scan(&queued)
	return queued >= max, err
}

// connectFindContact reads one contact of an instance in one query, so a
// concurrent delete of the instance answers not found.
func (q *request) connectFindContact(db querier, contactID string) (connectContact, error) {
	identifier := dataText(q.input["InstanceId"])
	c, err := scanConnectContact(db.QueryRow(`SELECT `+connectContactColumns+` FROM aws_connect_contacts c JOIN aws_catalog_resources r ON r.arn=c.instance_arn
		WHERE r.service='connect' AND r.region=? AND r.kind='instance' AND r.parent='' AND (r.id=? OR r.arn=?) AND c.id=?`, q.region, identifier, identifier, contactID))
	if err == nil && !c.visible(q.now()) {
		err = sql.ErrNoRows
	}
	if errors.Is(err, sql.ErrNoRows) {
		return c, Failure("ResourceNotFoundException", "The contact "+contactID+" does not exist in the instance.")
	}
	if err == nil {
		c.effective(q.now())
	}
	return c, err
}

func (q *request) connectDescribeContact() (map[string]any, error) {
	contactID := dataText(q.input["ContactId"])
	if err := q.authorize(q.connectBaseARN() + "/contact/" + contactID); err != nil {
		return nil, err
	}
	c, err := q.connectFindContact(q.e.store.db, contactID)
	if err != nil {
		return nil, err
	}
	contact := map[string]any{
		"Arn": c.arn, "Id": c.id, "InitialContactId": c.id, "InitiationMethod": "API", "Channel": "TASK", "Name": c.name,
		"InitiationTimestamp": time.UnixMilli(c.initiated).UTC(), "LastUpdateTimestamp": time.UnixMilli(c.updated).UTC(),
		"Attributes": connectAttributeMap(c.attributes),
	}
	if c.description.Valid {
		contact["Description"] = c.description.String
	}
	if c.queueID.Valid {
		contact["QueueInfo"] = map[string]any{"Id": c.queueID.String, "EnqueueTimestamp": time.UnixMilli(c.enqueued.Int64).UTC()}
	}
	if c.disconnected.Valid {
		contact["DisconnectTimestamp"] = time.UnixMilli(c.disconnected.Int64).UTC()
		contact["DisconnectReason"] = c.reason.String
	}
	return q.connectProject(map[string]any{"Contact": contact})
}

func connectAttributeMap(attributes map[string]string) map[string]any {
	out := map[string]any{}
	for key, value := range attributes {
		out[key] = value
	}
	return out
}

// connectStopContact ends an active task with the disconnect reason API.
func (q *request) connectStopContact() (map[string]any, error) {
	if _, ok := q.input["DisconnectReason"]; ok {
		return nil, Failure("InvalidParameterException", "Only Amazon Connect outbound campaigns can provide DisconnectReason.")
	}
	contactID := dataText(q.input["ContactId"])
	if err := q.authorize(q.connectBaseARN() + "/contact/" + contactID); err != nil {
		return nil, err
	}
	now := q.now()
	err := q.commit(func(tx *sql.Tx) error {
		instance, err := connectInstanceRow(tx, q.region, dataText(q.input["InstanceId"]))
		if err != nil {
			return err
		}
		result, err := tx.Exec(`UPDATE aws_connect_contacts SET disconnected_ms=?, disconnect_reason='API', updated_ms=?
			WHERE instance_arn=? AND id=? AND disconnected_ms IS NULL AND initiated_ms > ?`, now.UnixMilli(), now.UnixMilli(), instance.ARN, contactID, now.UnixMilli()-connectTaskDuration.Milliseconds())
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n == 1 {
			return err
		}
		return Failure("ContactNotFoundException", "The contact "+contactID+" is not an active contact of the instance.")
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

func (q *request) connectGetAttributes() (map[string]any, error) {
	contactID := dataText(q.input["InitialContactId"])
	if err := q.authorize(q.connectBaseARN() + "/contact/" + contactID); err != nil {
		return nil, err
	}
	c, err := q.connectFindContact(q.e.store.db, contactID)
	if err != nil {
		return nil, err
	}
	return q.connectProject(map[string]any{"Attributes": connectAttributeMap(c.attributes)})
}

// connectUpdateAttributes merges user-defined attributes into an ongoing or
// completed contact ("You can create or update user-defined attributes for
// both ongoing and completed contacts.").
func (q *request) connectUpdateAttributes() (map[string]any, error) {
	update, err := connectAttributesInput(q.input["Attributes"])
	if err != nil {
		return nil, err
	}
	contactID := dataText(q.input["InitialContactId"])
	if err := q.authorize(q.connectBaseARN() + "/contact/" + contactID); err != nil {
		return nil, err
	}
	now := q.now()
	err = q.commit(func(tx *sql.Tx) error {
		c, err := q.connectFindContact(tx, contactID)
		if err != nil {
			return err
		}
		for key, value := range update {
			c.attributes[key] = value
		}
		if connectAttributeBytes(c.attributes) > connectAttributesBytes {
			return Failure("InvalidParameterException", "There can be up to 32,768 UTF-8 bytes across all attributes of a contact.")
		}
		encoded, err := json.Marshal(c.attributes)
		if err != nil {
			return err
		}
		return exactlyOne(tx.Exec("UPDATE aws_connect_contacts SET attributes=?, updated_ms=max(updated_ms, ?) WHERE arn=?", string(encoded), now.UnixMilli(), c.arn))
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}
