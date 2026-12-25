package catalog

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

// AWS IoT Core messages: the iot-data Publish operation and the retained
// messages. iot_mqtt.go serves the MQTT connections that receive them.
const iotRetainedSchema = `
CREATE TABLE IF NOT EXISTS aws_iot_retained(
 region TEXT NOT NULL, topic TEXT NOT NULL, payload BLOB NOT NULL CHECK(length(payload) BETWEEN 1 AND 131072),
 qos INTEGER NOT NULL CHECK(qos IN (0,1)), updated INTEGER NOT NULL, seq INTEGER NOT NULL,
 PRIMARY KEY(region,topic));
`

const (
	// Documented AWS IoT Core message broker limits:
	// https://docs.aws.amazon.com/general/latest/gr/iot-core.html
	iotMaxPayload      = 128 << 10
	iotMaxTopic        = 256 // bytes of UTF-8
	iotMaxTopicSlashes = 7
	// Simulator choices, far below the documented 500,000 retained messages.
	iotMaxRetained      = 1000     // per Region
	iotMaxRetainedBytes = 32 << 20 // payload bytes of the team
)

type iotMessage struct {
	topic   string
	payload []byte
	qos     byte
	retain  bool
	client  string // of the MQTT connection, if any
	rule    string // the one rule it is sent to, past the message broker
	hops    int    // republish actions it went through
}

// iotTopicText checks what topic names and topic filters have in common.
func iotTopicText(text string) error {
	switch {
	case text == "" || len(text) > iotMaxTopic || !utf8.ValidString(text) || strings.ContainsRune(text, 0):
		return iotRequest("A topic is 1 to %d bytes of UTF-8 without null characters.", iotMaxTopic)
	case strings.Count(text, "/") > iotMaxTopicSlashes:
		return iotRequest("A topic holds at most %d forward slashes.", iotMaxTopicSlashes)
	case strings.HasPrefix(text, "$"):
		return iotRequest("Topics that begin with $ are reserved; the simulator serves only messages to $aws/rules/<rule name> that are not retained, and no shadow, job, event or shared subscription topic.")
	}
	return nil
}

func iotTopicName(topic string) error {
	if strings.ContainsAny(topic, "+#") {
		return iotRequest("A topic name cannot hold the wildcard characters + and #.")
	}
	return iotTopicText(topic)
}

func iotTopicFilter(filter string) error {
	levels := strings.Split(filter, "/")
	for i, level := range levels {
		if strings.ContainsAny(level, "+#") && (len(level) != 1 || level == "#" && i != len(levels)-1) {
			return iotRequest("In a topic filter + stands for a whole level and # for the last one.")
		}
	}
	return iotTopicText(filter)
}

// iotTopicMatches follows the AWS IoT table of topic filters, in which
// sensor/# matches sensor/ and sensor/a but, unlike the MQTT specification,
// not sensor: https://docs.aws.amazon.com/iot/latest/developerguide/topics.html
func iotTopicMatches(filter, topic string) bool {
	levels, names := strings.Split(filter, "/"), strings.Split(topic, "/")
	for i, level := range levels {
		if i >= len(names) || level != "+" && level != "#" && level != names[i] {
			return false
		}
		if level == "#" {
			return true
		}
	}
	return len(levels) == len(names)
}

// iotIngest resolves the reserved topic $aws/rules/<rule>/<topic>, whose first
// three levels no limit and no rule sees (Basic Ingest).
func iotIngest(m iotMessage) iotMessage {
	if rest, ok := strings.CutPrefix(m.topic, iotBasicIngest); ok && !m.retain {
		if rule, topic, _ := strings.Cut(rest, "/"); iotRuleName.MatchString(rule) {
			m.rule, m.topic = rule, topic
		}
	}
	return m
}

// iotMayPublish checks a message and the caller's permission to publish it.
func (q *request) iotMayPublish(m iotMessage) error {
	topic := q.iotNamedARN("topic", m.topic)
	if m = iotIngest(m); m.rule == "" || m.topic != "" {
		if err := iotTopicName(m.topic); err != nil {
			return err
		}
	}
	if len(m.payload) > iotMaxPayload {
		return iotRequest("A message payload holds at most 128 KB.")
	}
	if err := q.authorizeAction("iot:Publish", topic); err != nil {
		return err
	}
	if m.retain {
		return q.authorizeAction("iot:RetainPublish", topic)
	}
	return nil
}

// iotPublish is the one way a message enters the simulator, from the Publish
// operation, an MQTT client or a Will: it is authorized, kept when it is
// retained, and handed to the rules it triggers and every subscriber of the
// Region.
func (q *request) iotPublish(m iotMessage) error {
	broker := &q.e.mqtt
	if m.retain {
		broker.retained.Lock()
		defer broker.retained.Unlock()
		// The credential or the policy can have changed during the wait.
		ctx, err := provider.LiveCredential(q.ctx)
		if err != nil {
			return &fault{kind: "denied", message: "The credentials are no longer valid."}
		}
		q.ctx = ctx
	}
	if err := q.iotMayPublish(m); err != nil {
		return err
	}
	m = iotIngest(m)
	rules, err := iotTriggered(q.e.store.db, q.region, m)
	if err != nil {
		return err
	}
	if m.retain || m.rule != "" || len(rules) > 0 {
		if err := q.commit(func(tx *sql.Tx) error {
			if m.retain {
				if err := q.iotRetain(tx, m); err != nil {
					return err
				}
			}
			_, err := q.e.iotTrigger(tx, q.region, m)
			return err
		}); err != nil {
			return err
		}
	}
	if m.rule == "" {
		broker.deliver(q.region, m)
	}
	return nil
}

// iotRetain replaces the retained message of a topic; an empty payload
// deletes it. A replaced message keeps its place in the list.
func (q *request) iotRetain(tx *sql.Tx, m iotMessage) error {
	if len(m.payload) == 0 {
		_, err := tx.Exec("DELETE FROM aws_iot_retained WHERE region=? AND topic=?", q.region, m.topic)
		return err
	}
	var count, used int64
	if err := tx.QueryRow("SELECT COALESCE(sum(region=?),0), COALESCE(sum(length(payload)),0) FROM aws_iot_retained WHERE region<>? OR topic<>?", q.region, q.region, m.topic).Scan(&count, &used); err != nil {
		return err
	}
	if count >= iotMaxRetained || used+int64(len(m.payload)) > iotMaxRetainedBytes {
		return &fault{kind: "limit", code: "ThrottlingException", message: "The simulator keeps at most 1000 retained messages per Region and 32 MiB of their payloads; delete some with an empty retained message."}
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_iot_retained(region,topic,payload,qos,updated,seq) VALUES(?,?,?,?,?,?) ON CONFLICT(region,topic) DO UPDATE SET payload=excluded.payload,qos=excluded.qos,updated=excluded.updated",
		q.region, m.topic, m.payload, m.qos, q.now().UnixMilli(), seq))
}

func iotReadRetained(db querier, region, topic string) (iotMessage, int64, error) {
	m, updated := iotMessage{topic: topic, retain: true}, int64(0)
	err := db.QueryRow("SELECT payload,qos,updated FROM aws_iot_retained WHERE region=? AND topic=?", region, topic).Scan(&m.payload, &m.qos, &updated)
	return m, updated, err
}

// iotCheckPublish refuses the MQTT 5 properties, which a 3.1.1 subscriber
// could not receive.
func iotCheckPublish(input map[string]any) error {
	for _, member := range []string{"contentType", "correlationData", "messageExpiry", "payloadFormatIndicator", "responseTopic", "userProperties"} {
		if input[member] != nil {
			return iotRequest("%s is an MQTT 5 property; the simulator serves MQTT 3.1.1.", member)
		}
	}
	return nil
}

func iotDataPublish(q *request) (map[string]any, error) {
	var m iotMessage
	m.topic, _ = q.input["topic"].(string)
	m.payload, _ = q.input["payload"].([]byte)
	m.retain, _ = q.input["retain"].(bool)
	if qos, ok := q.input["qos"].(int64); ok {
		m.qos = byte(qos) // 0 or 1 in the official shape
	}
	return map[string]any{}, q.iotPublish(m)
}

func iotGetRetainedMessage(q *request) (map[string]any, error) {
	topic, _ := q.input["topic"].(string)
	if err := iotTopicName(topic); err != nil {
		return nil, err
	}
	if err := q.authorize(q.iotNamedARN("topic", topic)); err != nil {
		return nil, err
	}
	m, updated, err := iotReadRetained(q.e.store.db, q.region, topic)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, iotNotFound("The topic has no retained message.")
	}
	if err != nil {
		return nil, err
	}
	return q.iotProject(map[string]any{"topic": topic, "payload": base64.StdEncoding.EncodeToString(m.payload), "qos": int64(m.qos), "lastModifiedTime": updated})
}

func iotListRetainedMessages(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT seq,topic,length(payload),qos,updated FROM aws_iot_retained WHERE region=? ORDER BY seq", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []iotItem
	for rows.Next() {
		var seq, size, qos, updated int64
		var topic string
		if err := rows.Scan(&seq, &topic, &size, &qos, &updated); err != nil {
			return nil, err
		}
		items = append(items, iotItem{seq, map[string]any{"topic": topic, "payloadSize": size, "qos": qos, "lastModifiedTime": updated}})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := q.iotPage(items, "", true, "nextToken", "maxResults", "retainedTopics", "nextToken", out); err != nil {
		return nil, err
	}
	return q.iotProject(out)
}

var iotData = &Service{
	Model: "iot-data", Title: "AWS IoT data plane", IAMPrefix: "iot", Issues: []int{153},
	Ops: []Op{
		{Name: "Publish", Kind: Native, Handle: iotDataPublish, Check: iotCheckPublish},
		{Name: "GetRetainedMessage", Kind: Native, Handle: iotGetRetainedMessage},
		{Name: "ListRetainedMessages", Kind: Native, Handle: iotListRetainedMessages},
	},
	Bounds: []string{
		"Publish hands a message to every MQTT client and AWS IoT rule of the Region whose topic filter matches and returns without waiting for them. It is authorized as iot:Publish on the topic ARN, and with retain also as iot:RetainPublish. A payload holds at most 128 KB, a topic 256 bytes of UTF-8 and 7 forward slashes (documented quotas). Topics that begin with $ are refused, because the simulator serves no device shadow and no job, event or shared subscription topic, except $aws/rules/<rule>/<topic> (Basic Ingest), which runs that rule only, reaches no subscriber, cannot be retained or subscribed to and is authorized as iot:Publish on the whole topic; a rule that does not exist or is disabled leaves only a record (documented). The MQTT 5 members (contentType, correlationData, messageExpiry, payloadFormatIndicator, responseTopic, userProperties) answer InvalidRequestException.",
		"One retained message is kept per topic, in the team's database: a later one replaces it and an empty one deletes it (documented). A Region keeps at most 1000 of them and the team 32 MiB of payloads (simulator choices, not the AWS quota); beyond them a retained message answers ThrottlingException and is not delivered. ListRetainedMessages lists topics in the order they were first retained, 25 per page when maxResults is absent (simulator choices), authorized as iot:ListRetainedMessages on *; GetRetainedMessage is authorized as iot:GetRetainedMessage on the topic ARN.",
		"MQTT 3.1.1 is served over WebSocket at /mqtt of the simulator's own address, for a URL presigned with Signature Version 4 for the service iotdevicegateway. The signature of an STS session of the simulator (or of the operator) is verified, with the session token appended after signing as AWS documents; other TCSIM access keys are dummies and need the local access token. iot:Connect is checked on the client ARN, iot:Publish and iot:RetainPublish on the topic ARN, iot:Subscribe on the topic filter ARN, and iot:Receive on the topic ARN at every delivery. A denied connection answers CONNACK 5 and a denied subscription SUBACK 0x80; a denied or invalid message closes the connection with a WebSocket status that names the reason. The first packet or delivery after the credentials expired ends the connection.",
		"QoS 0 and 1 are served, QoS 2 is refused. The documented quotas apply: client IDs of 128 bytes, 8 filters per SUBSCRIBE, 50 subscriptions per connection, 100 unacknowledged QoS 1 messages, a keep-alive of 30 to 1200 seconds and 24 hours per WebSocket connection; a second connection with a client ID ends the first. The team has at most 100 connections, of which 25 per identity may wait for their CONNECT, and 100 messages or 1 MiB wait for a subscriber that reads slowly (simulator choices): beyond them it misses QoS 0 messages and a QoS 1 message ends its connection, and no other client waits. A retained message is sent for a filter that equals its topic, not for a wildcard (documented). A Will is published when a connection ends without DISCONNECT, except when the simulator stops or the credentials are no longer valid; a client that takes over a client ID is connected only after that Will.",
		"Connections, subscriptions and undelivered messages live in memory and end with the process. Not served: TLS client certificates (X.509) and MQTT on another port, custom authorizers, Amazon Cognito identities, MQTT 5, persistent sessions (a connection must ask for a clean session), redelivery of unacknowledged messages, lifecycle events and DeleteConnection. Device shadows do not exist; their operations and the other iot-data operations return UnknownOperationException with HTTP 501. AWS IoT policies and certificates never authorize a connection, only IAM policies do.",
	},
}
