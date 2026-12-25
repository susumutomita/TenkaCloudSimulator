package catalog

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The AWS IoT rules engine. A message waits in aws_iot_rule_messages for every
// rule it triggers, from the transaction that accepts it until the one that
// runs the rule's actions and records them; deleting the rule ends the wait.
// aws_iot_rule_events holds what Lambda accepted, as aws_scheduler_events does.
const iotRulesSchema = `CREATE TABLE IF NOT EXISTS aws_iot_rule_messages(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, rule TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 region TEXT NOT NULL, topic TEXT NOT NULL, payload BLOB NOT NULL, client TEXT NOT NULL, hops INTEGER NOT NULL,
 starts INTEGER NOT NULL DEFAULT 0);
 CREATE INDEX IF NOT EXISTS aws_iot_rule_messages_rule ON aws_iot_rule_messages(rule);
 CREATE TABLE IF NOT EXISTS aws_iot_rule_actions(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, rule TEXT NOT NULL, topic TEXT NOT NULL, trace TEXT NOT NULL,
 action TEXT NOT NULL, resource TEXT NOT NULL, status TEXT NOT NULL CHECK(status IN ('DELIVERED','FAILED','SKIPPED')),
 detail TEXT NOT NULL, at TEXT NOT NULL);
 CREATE INDEX IF NOT EXISTS aws_iot_rule_actions_region ON aws_iot_rule_actions(region, seq);
 CREATE TABLE IF NOT EXISTS aws_iot_rule_events(
 attempt INTEGER PRIMARY KEY, function TEXT NOT NULL, event BLOB NOT NULL, accepted INTEGER NOT NULL,
 runner INTEGER NOT NULL DEFAULT 0);
`

// Simulator choices.
const (
	iotRuleWaiting      = 1000     // messages that wait for a rule
	iotRuleWaitingBytes = 32 << 20 // of their payloads
	iotRuleEvents       = 1000     // accepted Lambda events whose run has not ended
	iotRuleHistory      = 1000     // kept action records per Region
	iotRecordBytes      = 512      // of the resource and of the detail of a record
	iotRuleHops         = 10       // republish actions in a row
	iotRuleStarts       = 3        // starts of the simulator that find the same message first
	iotBasicIngest      = "$aws/rules/"
)

var iotRuleName = regexp.MustCompile(`^[a-zA-Z0-9_]{1,128}$`) // documented

// IoTRuleTargets lets rule actions use the native IAM, SQS, SNS, S3, DynamoDB,
// CloudWatch Logs and Lambda stores in the transaction that runs a rule. A
// refusal is an *EventDeliveryFailure; any other error undoes the whole run.
type IoTRuleTargets struct {
	// Elsewhere reports whether another backend answers for a service, by its
	// signing name. Its resources are not here, so that no action can reach them.
	Elsewhere func(service string) bool
	// Role returns what a role that trusts the service allows.
	Role      func(ctx context.Context, tx *sql.Tx, roleARN, service string) (func(action, resource string) bool, error)
	Send      func(ctx context.Context, tx *sql.Tx, region, queue, body string) error
	Publish   func(ctx context.Context, tx *sql.Tx, topicARN, message string, allowed func(action, resource string) bool) error
	PutObject func(ctx context.Context, tx *sql.Tx, region, bucket, key string, data []byte) error
	PutItem   func(ctx context.Context, tx *sql.Tx, region, table string, item map[string]any) error
	Log       func(ctx context.Context, tx *sql.Tx, region, group, stream, message string, allowed func(action, resource string) bool) error
	// Function reports whether Lambda would accept an event from the rule.
	Function func(ctx context.Context, tx *sql.Tx, functionARN, ruleARN string) error
	// Run runs the function, outside any transaction.
	Run func(ctx context.Context, functionARN string, event []byte) error
}

func iotActionRefusal(format string, args ...any) error {
	return &EventDeliveryFailure{Reason: fmt.Sprintf(format, args...)}
}

// iotActionKind is a rule action the simulator runs.
type iotActionKind struct {
	name       string                    // in the message for an error action
	service    string                    // that takes the message, by its signing name
	permission string                    // the action its role needs on the target; none for Lambda
	templates  []string                  // members that can hold substitution templates
	forms      map[string]*regexp.Regexp // of those the target needs in one form
	others     map[string]any            // other members; one with a value serves only that value
	text       bool                      // it cannot carry a message that is not UTF-8 text
	target     func(x *iotRuleRun, p map[string]string) (string, error)
	run        func(x *iotRuleRun, a iotAction) error
}

// iotAction is one action with its templates replaced.
type iotAction struct {
	name    string
	kind    iotActionKind
	params  map[string]any
	text    map[string]string
	target  string
	refused error // why it cannot run, whatever its message
	payload []byte
	allowed func(action, resource string) bool
}

var iotTableName = regexp.MustCompile(`^[a-zA-Z0-9_.-]{3,255}$`) // documented

var iotActions = map[string]iotActionKind{
	"sqs": {name: "SqsAction", service: "sqs", permission: "sqs:SendMessage", templates: []string{"queueUrl"}, others: map[string]any{"useBase64": nil},
		target: iotQueueTarget, run: func(x *iotRuleRun, a iotAction) error {
			body := string(a.payload)
			if a.params["useBase64"] == true {
				body = base64.StdEncoding.EncodeToString(a.payload)
			} else if !utf8.ValidString(body) {
				return errIoTBinary
			}
			return x.targets.Send(x.ctx, x.tx, x.region, a.target[strings.LastIndex(a.target, ":")+1:], body)
		}},
	"sns": {name: "SnsAction", service: "sns", permission: "sns:Publish", templates: []string{"targetArn"}, others: map[string]any{"messageFormat": "RAW"}, text: true,
		target: iotARNTarget("targetArn", "sns:Publish"), run: func(x *iotRuleRun, a iotAction) error {
			return x.targets.Publish(x.ctx, x.tx, a.target, string(a.payload), a.allowed)
		}},
	"lambda": {name: "LambdaAction", service: "lambda", templates: []string{"functionArn"}, target: iotARNTarget("functionArn", "lambda:InvokeFunction"), run: iotInvoke},
	"s3": {name: "S3Action", service: "s3", permission: "s3:PutObject", templates: []string{"bucketName", "key"}, others: map[string]any{"cannedAcl": "private"},
		forms: map[string]*regexp.Regexp{"bucketName": s3BucketName},
		target: func(_ *iotRuleRun, p map[string]string) (string, error) {
			if p["key"] == "" || len(p["key"]) > 1024 {
				return "", iotActionRefusal("key must hold 1 to 1024 bytes.")
			}
			return "arn:aws:s3:::" + p["bucketName"] + "/" + p["key"], nil
		},
		run: func(x *iotRuleRun, a iotAction) error {
			return x.targets.PutObject(x.ctx, x.tx, x.region, a.text["bucketName"], a.text["key"], a.payload)
		}},
	"dynamoDB": {name: "DynamoDBAction", service: "dynamodb", permission: "dynamodb:PutItem", others: map[string]any{"operation": "INSERT"}, target: iotTableTarget,
		forms:     map[string]*regexp.Regexp{"tableName": iotTableName},
		templates: []string{"tableName", "hashKeyField", "hashKeyType", "hashKeyValue", "rangeKeyField", "rangeKeyType", "rangeKeyValue", "payloadField"},
		run: func(x *iotRuleRun, a iotAction) error {
			content := map[string]any{"B": base64.StdEncoding.EncodeToString(a.payload)}
			if value := iotJSONValue(a.payload); value != (any)(iotUndefined{}) {
				content = iotAttribute(value)
			}
			item := map[string]any{cmp.Or(a.text["payloadField"], "payload"): content}
			for _, key := range []string{"hash", "range"} {
				if field := a.text[key+"KeyField"]; field != "" {
					kind := "S"
					if a.text[key+"KeyType"] == "NUMBER" {
						kind = "N"
					}
					item[field] = map[string]any{kind: a.text[key+"KeyValue"]}
				}
			}
			return x.targets.PutItem(x.ctx, x.tx, x.region, a.text["tableName"], item)
		}},
	"dynamoDBv2": {name: "DynamoDBv2Action", service: "dynamodb", permission: "dynamodb:PutItem", templates: []string{"tableName"}, target: iotTableTarget,
		forms: map[string]*regexp.Regexp{"tableName": iotTableName},
		run: func(x *iotRuleRun, a iotAction) error {
			object, ok := iotJSONValue(a.payload).(map[string]any)
			if !ok {
				return iotActionRefusal("The DynamoDBv2 action needs a message that is a JSON object.")
			}
			return x.targets.PutItem(x.ctx, x.tx, x.region, a.text["tableName"], iotAttribute(object)["M"].(map[string]any))
		}},
	"cloudwatchLogs": {name: "CloudwatchLogsAction", service: "logs", permission: "logs:PutLogEvents", templates: []string{"logGroupName"}, others: map[string]any{"batchMode": false}, text: true,
		forms: map[string]*regexp.Regexp{"logGroupName": smsLogGroup},
		// The name of the stream is a simulator choice: the documentation gives none.
		target: func(x *iotRuleRun, p map[string]string) (string, error) {
			return "arn:aws:logs:" + x.region + ":" + x.e.cfg.Account + ":log-group:" + p["logGroupName"] + ":log-stream:" + x.rule.Name, nil
		},
		run: func(x *iotRuleRun, a iotAction) error {
			return x.targets.Log(x.ctx, x.tx, x.region, a.text["logGroupName"], x.rule.Name, string(a.payload), a.allowed)
		}},
	"republish": {name: "RepublishAction", permission: "iot:Publish", templates: []string{"topic"}, others: map[string]any{"qos": nil},
		target: func(x *iotRuleRun, p map[string]string) (string, error) {
			if strings.HasPrefix(p["topic"], "$") {
				return "", iotActionRefusal("The simulator serves no reserved topic to republish on, so that the topic cannot begin with $ or $$.")
			}
			if err := iotTopicName(p["topic"]); err != nil {
				return "", iotActionRefusal("%s", err.Error())
			}
			return "arn:aws:iot:" + x.region + ":" + x.e.cfg.Account + ":topic/" + p["topic"], nil
		},
		run: func(x *iotRuleRun, a iotAction) error {
			qos, _ := Number(a.params["qos"])
			m := iotMessage{topic: a.text["topic"], payload: a.payload, qos: byte(qos), hops: x.message.hops + 1}
			if m.hops > iotRuleHops {
				return iotActionRefusal("The message was already republished %d times in a row, the simulator's limit.", iotRuleHops)
			}
			x.published = append(x.published, m)
			var err error
			x.missed, err = x.e.iotTrigger(x.tx, x.region, m)
			return err
		}},
}

// iotActionOf names the kind of an action and its members. dynamoDBv2 holds
// the name of its table one level deeper.
func iotActionOf(value any) (kind string, params map[string]any) {
	action, _ := value.(map[string]any)
	if len(action) != 1 {
		return "", nil
	}
	for kind, value := range action {
		params, _ = value.(map[string]any)
		if put, ok := params["putItem"].(map[string]any); ok {
			params = maps.Clone(params)
			delete(params, "putItem")
			maps.Copy(params, put)
		}
		return kind, params
	}
	return "", nil
}

var errIoTBinary = iotActionRefusal("This action needs a text message; encode binary data with encode(*, 'base64').")

func iotARNTarget(member, permission string) func(*iotRuleRun, map[string]string) (string, error) {
	return func(x *iotRuleRun, p map[string]string) (string, error) {
		action, _, _, err := x.e.schedulerTarget(x.region, p[member])
		if err != nil || action != permission {
			return p[member], iotActionRefusal("%s must be the ARN of a Standard topic or an unqualified function of this Region and account.", member)
		}
		return p[member], nil
	}
}

var iotQueueURL = regexp.MustCompile(`^https?://([^/?#]+)/(\d{12})/([A-Za-z0-9_-]{1,80})$`)

func iotQueueTarget(x *iotRuleRun, p map[string]string) (string, error) {
	parts := iotQueueURL.FindStringSubmatch(p["queueUrl"])
	if parts == nil || parts[2] != x.e.cfg.Account || strings.HasPrefix(parts[1], "sqs.") && !strings.HasPrefix(parts[1], "sqs."+x.region+".") {
		return p["queueUrl"], iotActionRefusal("queueUrl must be the URL of a Standard queue of this Region and account.")
	}
	return "arn:aws:sqs:" + x.region + ":" + x.e.cfg.Account + ":" + parts[3], nil
}

func iotTableTarget(x *iotRuleRun, p map[string]string) (string, error) {
	return "arn:aws:dynamodb:" + x.region + ":" + x.e.cfg.Account + ":table/" + p["tableName"], nil
}

// iotAttribute is a JSON value as a DynamoDB attribute value.
func iotAttribute(value any) map[string]any {
	switch v := value.(type) {
	case string:
		return map[string]any{"S": v}
	case json.Number:
		return map[string]any{"N": v.String()}
	case bool:
		return map[string]any{"BOOL": v}
	case []any:
		items := make([]any, len(v))
		for i, item := range v {
			items[i] = iotAttribute(item)
		}
		return map[string]any{"L": items}
	case map[string]any:
		members := map[string]any{}
		for name, member := range v {
			members[name] = iotAttribute(member)
		}
		return map[string]any{"M": members}
	}
	return map[string]any{"NULL": true}
}

// iotInvoke hands the event to Lambda, whose resource policy must let the rule
// invoke the function. The function runs after the transaction.
func iotInvoke(x *iotRuleRun, a iotAction) error {
	if iotJSONValue(a.payload) == (any)(iotUndefined{}) {
		return iotActionRefusal("The Lambda action needs a JSON message; encode other data with encode(*, 'base64').")
	}
	var waiting int
	if err := x.tx.QueryRow("SELECT count(*) FROM aws_iot_rule_events").Scan(&waiting); err != nil {
		return err
	}
	if waiting >= iotRuleEvents {
		return iotActionRefusal("TooManyRequestsException: Too many accepted events wait for the local Lambda runtime.")
	}
	return x.targets.Function(x.ctx, x.tx, a.target, x.rule.ARN)
}

// iotCheckRule validates a rule before it is stored: whatever the engine
// cannot do is refused here and not when a message arrives.
func iotCheckRule(input map[string]any) error {
	payload, _ := input["topicRulePayload"].(map[string]any)
	version := iotSQLVersion(payload)
	if version != iotSQL2015 && version != iotSQL2016 {
		return iotRequest("The simulator supports the SQL versions %s and %s.", iotSQL2015, iotSQL2016)
	}
	if _, err := iotParseSQL(dataText(payload["sql"]), version); err != nil {
		return err
	}
	for _, action := range iotRuleActions(payload) {
		name, params := iotActionOf(action)
		kind, known := iotActions[name]
		if !known {
			return iotRequest("An action holds exactly one of the types the simulator runs: %s.", strings.Join(slices.Sorted(maps.Keys(iotActions)), ", "))
		}
		for member, value := range params {
			only, other := kind.others[member]
			switch {
			case slices.Contains(kind.templates, member):
				if _, err := iotTemplate(dataText(value), version, nil); err != nil {
					return iotRequest("%s.%s: %s", name, member, err.Error())
				}
			case member == "roleArn" || other && (only == nil || only == value):
			case other:
				return iotRequest("The simulator supports only %v as %s.%s.", only, name, member)
			default:
				return iotRequest("The simulator does not support %s.%s.", name, member)
			}
		}
	}
	return nil
}

// iotRuleRoles are the members that hold the roles of a rule's actions.
var iotRuleRoles = func() []string {
	var paths []string
	for _, name := range slices.Sorted(maps.Keys(iotActions)) {
		if iotActions[name].permission != "" {
			paths = append(paths, "topicRulePayload.actions[]."+name+".roleArn", "topicRulePayload.errorAction."+name+".roleArn")
		}
	}
	return paths
}()

// iotRuleActions are the actions of a rule with its error action.
func iotRuleActions(rule map[string]any) []any {
	actions, _ := rule["actions"].([]any)
	if rule["errorAction"] != nil {
		actions = append(slices.Clone(actions), rule["errorAction"])
	}
	return actions
}

func iotSQLVersion(rule map[string]any) string {
	return cmp.Or(dataText(rule["awsIotSqlVersion"]), iotSQL2015) // the documented default
}

// iotRulePattern keeps the topic filter of the statement, which ListTopicRules
// shows and by which messages find the rule.
func iotRulePattern(document map[string]any) {
	delete(document, "topicPattern")
	if s, err := iotParseSQL(dataText(document["sql"]), iotSQLVersion(document)); err == nil && s.filter != "" {
		document["topicPattern"] = s.filter
	}
}

// iotRuleReplaced drops the optional members that the request leaves out:
// ReplaceTopicRule needs all parameters of the rule.
func iotRuleReplaced(document, supplied map[string]any) error {
	for _, member := range []string{"description", "awsIotSqlVersion", "errorAction"} {
		if _, sent := supplied[member]; !sent {
			delete(document, member)
		}
	}
	if _, sent := supplied["ruleDisabled"]; !sent {
		document["ruleDisabled"] = false
	}
	iotRulePattern(document)
	return nil
}

// iotRuleStored refuses a new version of a rule whose actions could never
// reach their targets, and authorizes the tags of a new rule.
func iotRuleStored(q *request) error {
	payload, _ := q.input["topicRulePayload"].(map[string]any)
	if q.op.Name != "CreateTopicRule" && q.op.Name != "ReplaceTopicRule" || q.e.cfg.IoTRules == nil {
		return nil
	}
	x := &iotRuleRun{e: q.e, targets: q.e.cfg.IoTRules, region: q.region}
	for _, action := range iotRuleActions(payload) {
		if a := x.prepare(action); a.refused != nil {
			return iotRequest("%s: %s", a.name, a.refused.Error())
		}
	}
	if q.op.Name != "CreateTopicRule" || q.input["tags"] == nil {
		return nil
	}
	return q.authorizeAction("iot:TagResource", q.iotNamedARN("rule", dataText(q.input["ruleName"])))
}

// iotRuleTags stores the tags, which CreateTopicRule takes as the query string
// of the x-amz-tagging header.
func iotRuleTags(q *request, _ *sql.Tx, r *row) error {
	text := dataText(q.input["tags"])
	if text == "" {
		return nil
	}
	r.Tags = map[string]string{}
	for _, pair := range strings.Split(text, "&") {
		name, value, _ := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(name)
		content, also := url.QueryUnescape(value)
		_, again := r.Tags[key]
		if err != nil || also != nil || again || key == "" || utf8.RuneCountInString(key) > 128 || utf8.RuneCountInString(content) > 256 {
			return iotRequest("tags must be key1=value1&key2=value2 with unique URL-encoded keys of 1 to 128 and values of up to 256 characters.")
		}
		r.Tags[key] = content
	}
	if len(r.Tags) > q.tagLimit() {
		return iotRequest("At most %d tags are supported per resource.", q.tagLimit())
	}
	return nil
}

// iotRuleDisabled ends the wait of every message for a rule that is disabled.
func iotRuleDisabled(_ *request, tx *sql.Tx, r *row) error {
	if r.Document["ruleDisabled"] != true {
		return nil
	}
	_, err := tx.Exec("DELETE FROM aws_iot_rule_messages WHERE rule=?", r.ARN)
	return err
}

// iotTriggered lists the enabled rules a message triggers: the one it is sent
// to, whose FROM does not count, or else those whose topic filter matches.
func iotTriggered(db querier, region string, m iotMessage) ([]string, error) {
	rows, err := db.Query(`SELECT arn, COALESCE(json_extract(document,'$.topicPattern'),'') FROM aws_catalog_resources
 WHERE service='iot' AND region=? AND kind='topicRule' AND parent='' AND NOT json_extract(document,'$.ruleDisabled') AND ? IN ('', name) ORDER BY seq`, region, m.rule)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var rules []string
	for rows.Next() {
		var arn, filter string
		if err := rows.Scan(&arn, &filter); err != nil {
			return nil, err
		}
		if m.rule != "" || filter != "" && iotTopicMatches(filter, m.topic) {
			rules = append(rules, arn)
		}
	}
	return rules, rows.Err()
}

// iotTrigger lets a message wait for every rule it triggers. missed is why a
// rule that it should reach does not take it, which is also recorded.
func (e *Engine) iotTrigger(tx *sql.Tx, region string, m iotMessage) (missed string, err error) {
	rules, err := iotTriggered(tx, region, m)
	if err != nil {
		return "", err
	}
	miss := func(rule, reason string) error {
		missed = reason
		return e.iotRecord(tx, region, IoTRuleAction{RuleARN: rule, Topic: m.topic, Status: "FAILED", Detail: reason})
	}
	if m.rule != "" && len(rules) == 0 {
		err := miss("arn:aws:iot:"+region+":"+e.cfg.Account+":rule/"+m.rule, "RuleNotFound: The rule "+m.rule+" does not exist or is disabled.")
		return missed, err
	}
	var waiting, held int
	if err := tx.QueryRow("SELECT count(*), COALESCE(sum(length(payload)),0) FROM aws_iot_rule_messages").Scan(&waiting, &held); err != nil {
		return "", err
	}
	for _, rule := range rules {
		if waiting, held = waiting+1, held+len(m.payload); waiting > iotRuleWaiting || held > iotRuleWaitingBytes {
			err = miss(rule, "RuleMessageThrottled: Too many messages wait for the rules of the simulator.")
		} else {
			_, err = tx.Exec("INSERT INTO aws_iot_rule_messages(rule, region, topic, payload, client, hops) VALUES(?,?,?,?,?,?)",
				rule, region, m.topic, append([]byte{}, m.payload...), m.client, m.hops)
		}
		if err != nil {
			return "", err
		}
	}
	return missed, nil
}

// IoTRuleAction is one recorded action of a rule, or the reason why a message
// led to none.
type IoTRuleAction struct {
	Sequence int64  `json:"sequence"`
	RuleARN  string `json:"ruleArn"`
	Topic    string `json:"topic"`
	TraceID  string `json:"traceId"`
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Status   string `json:"status"`
	Detail   string `json:"detail"`
	At       string `json:"at"`
}

// iotRecord keeps a record and forgets the oldest ones of the Region. Its texts
// can hold what a template took from a message, so they are cut.
func (e *Engine) iotRecord(tx *sql.Tx, region string, a IoTRuleAction) error {
	for _, text := range []*string{&a.RuleARN, &a.Resource, &a.Detail} {
		if len(*text) > iotRecordBytes {
			*text = strings.ToValidUTF8((*text)[:iotRecordBytes], "") + "…"
		}
	}
	if _, err := tx.Exec("INSERT INTO aws_iot_rule_actions(region, rule, topic, trace, action, resource, status, detail, at) VALUES(?,?,?,?,?,?,?,?,?)",
		region, a.RuleARN, a.Topic, a.TraceID, a.Action, a.Resource, a.Status, a.Detail, e.cfg.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	_, err := tx.Exec("DELETE FROM aws_iot_rule_actions WHERE region=? AND seq <= COALESCE((SELECT seq FROM aws_iot_rule_actions WHERE region=? ORDER BY seq DESC LIMIT 1 OFFSET ?), 0)", region, region, iotRuleHistory)
	return err
}

// IoTRuleActionsQuery selects the Region whose records are read.
type IoTRuleActionsQuery struct {
	Region string `json:"region"`
}

// IoTRuleActions lists the newest action records of a Region, newest first.
func (e *Engine) IoTRuleActions(ctx context.Context, query IoTRuleActionsQuery) (map[string][]IoTRuleAction, error) {
	if !slices.Contains(e.cfg.Regions, query.Region) {
		return nil, controlRefusal(400, "region must be a Region that the simulator serves.")
	}
	rows, err := e.store.db.QueryContext(ctx, `SELECT seq, rule, topic, trace, action, resource, status, detail, at
 FROM aws_iot_rule_actions WHERE region=? ORDER BY seq DESC LIMIT 100`, query.Region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	actions := []IoTRuleAction{}
	for rows.Next() {
		var a IoTRuleAction
		if err := rows.Scan(&a.Sequence, &a.RuleARN, &a.Topic, &a.TraceID, &a.Action, &a.Resource, &a.Status, &a.Detail, &a.At); err != nil {
			return nil, err
		}
		actions = append(actions, a)
	}
	return map[string][]IoTRuleAction{"actions": actions}, rows.Err()
}

// RunIoTRules runs the rules of the waiting messages until ctx ends. Functions
// run beside the loop, so a slow one delays no other action.
func (e *Engine) RunIoTRules(ctx context.Context) {
	if e.cfg.IoTRules == nil {
		return
	}
	var running sync.WaitGroup
	running.Go(func() {
		e.runAcceptedEvents(ctx, lambdaEvents{"aws_iot_rule_events", "aws_iot_rule_actions", e.cfg.IoTRules.Run})
	})
	counted := false
	everyTick(ctx, time.Second, func() {
		counted = counted || e.countIoTStart(ctx) == nil
		for e.runIoTRule(ctx) {
		}
	})
	running.Wait()
}

// countIoTStart counts this start for the message that is first to run. One
// that ended the simulator in a way that no recover sees, such as the lack of
// memory, would do so at every start.
func (e *Engine) countIoTStart(ctx context.Context) error {
	_, err := e.store.db.ExecContext(ctx, "UPDATE aws_iot_rule_messages SET starts=starts+1 WHERE seq=(SELECT min(seq) FROM aws_iot_rule_messages)")
	return err
}

// recovered makes an error of a panic, so that nothing in one message or event
// can stop the simulator.
func recovered(what string, work func() error) (err error) {
	defer func() {
		if fault := recover(); fault != nil {
			log.Printf("%s: %v\n%s", what, fault, debug.Stack())
			err = errors.New("the simulator failed while it ran")
		}
	}()
	return work()
}

// iotRuleRun is one message while its rule runs.
type iotRuleRun struct {
	e         *Engine
	ctx       context.Context
	tx        *sql.Tx
	targets   *IoTRuleTargets
	region    string
	seq       int64
	starts    int
	message   iotMessage
	rule      row
	version   string
	trace     string
	eval      *iotEval
	payload   []byte         // the result of the SQL statement
	ended     *IoTRuleAction // why no action runs
	actions   []iotAction
	onError   *iotAction
	missed    string       // why a rule did not take the message of a republish action
	published []iotMessage // for the subscribers, once the transaction is committed
}

var errIoTRuleReplaced = errors.New("the rule changed while a message was evaluated")

// runIoTRule runs the rule of the oldest waiting message, as the rule is now,
// and reports whether there was one. The SQL is evaluated before the
// transaction, which every other request waits for. What the actions write and
// the end of the wait are one transaction: a stop undoes both and the next start
// runs the message again, so no action but Lambda's function happens twice.
func (e *Engine) runIoTRule(ctx context.Context) bool {
	x := &iotRuleRun{e: e, ctx: ctx, targets: e.cfg.IoTRules, trace: newID("uuid", "")}
	db := mskReader{ctx, e.store.db}
	var rule string
	err := db.QueryRow("SELECT seq, starts, rule, region, topic, payload, client, hops FROM aws_iot_rule_messages ORDER BY seq LIMIT 1").
		Scan(&x.seq, &x.starts, &rule, &x.region, &x.message.topic, &x.message.payload, &x.message.client, &x.message.hops)
	if err == nil {
		x.rule, err = findARN(db, "iot", rule)
	}
	if err != nil {
		return false
	}
	try := func(work func() error) error { return recovered("the AWS IoT rule "+x.rule.Name, work) }
	lost := "The simulator could not finish the rule; the message was dropped."
	if x.starts >= iotRuleStarts {
		lost = fmt.Sprintf("The simulator stopped %d times before the rule had run; the message was dropped.", x.starts)
	} else if err = try(func() error { x.evaluate(); return x.transact(x.run) }); err == nil {
		for _, m := range x.published {
			e.mqtt.deliver(x.region, m)
		}
		return true
	} else if errors.Is(err, errIoTRuleReplaced) {
		return true // the message still waits, for the rule as it is now
	}
	// A message whose run cannot be stored must not hold back the others. After a
	// stop this fails as well, and the message stays.
	return try(func() error {
		return x.transact(func() error { return x.record(IoTRuleAction{Status: "FAILED", Detail: lost}) })
	}) == nil
}

// transact ends the wait of the message and handles it, both or neither. It
// does nothing for a message whose wait was cancelled.
func (x *iotRuleRun) transact(handle func() error) (err error) {
	x.published = nil
	if x.tx, err = x.e.store.db.BeginTx(x.ctx, nil); err != nil {
		return err
	}
	defer x.tx.Rollback()
	ended, err := x.tx.Exec("DELETE FROM aws_iot_rule_messages WHERE seq=?", x.seq)
	if err != nil {
		return err
	}
	if n, err := ended.RowsAffected(); n == 0 || err != nil {
		return err
	}
	if err := handle(); err != nil {
		return err
	}
	return x.tx.Commit()
}

func (x *iotRuleRun) record(a IoTRuleAction) error {
	a.RuleARN, a.Topic, a.TraceID = x.rule.ARN, x.message.topic, x.trace
	return x.e.iotRecord(x.tx, x.region, a)
}

// evaluate does everything that needs no transaction.
func (x *iotRuleRun) evaluate() {
	x.version = iotSQLVersion(x.rule.Document)
	x.eval = &iotEval{payload: x.message.payload, document: iotJSONValue(x.message.payload), topic: x.message.topic, client: cmp.Or(x.message.client, "n/a"),
		account: x.e.cfg.Account, now: x.e.cfg.Now(), v2016: x.version == iotSQL2016}
	statement, err := iotParseSQL(dataText(x.rule.Document["sql"]), x.version)
	selected := false
	if err == nil {
		x.payload, selected, err = statement.result(x.eval)
	}
	actions, _ := x.rule.Document["actions"].([]any)
	switch {
	case err != nil:
		x.ended = &IoTRuleAction{Status: "FAILED", Detail: "SQL: " + err.Error()}
	case !selected:
		x.ended = &IoTRuleAction{Status: "SKIPPED", Detail: "The WHERE clause was not true."}
	case len(actions) == 0:
		x.ended = &IoTRuleAction{Status: "SKIPPED", Detail: "The rule has no action."}
	default:
		for _, action := range actions {
			x.actions = append(x.actions, x.prepare(action))
		}
		if action := x.rule.Document["errorAction"]; action != nil {
			a := x.prepare(action)
			x.onError = &a
		}
	}
}

// prepare replaces the templates of an action and finds its target. Without a
// message it checks only the members that hold no template.
func (x *iotRuleRun) prepare(action any) (a iotAction) {
	a.name, a.params = iotActionOf(action)
	a.kind, a.text = iotActions[a.name], map[string]string{}
	if role := dataText(a.params["roleArn"]); a.kind.permission != "" && !strings.HasPrefix(role, "arn:aws:iam::"+x.e.cfg.Account+":role/") {
		a.refused = iotActionRefusal("roleArn must be the ARN of a role of this account.")
		return a
	}
	if x.targets.Elsewhere != nil && x.targets.Elsewhere(a.kind.service) {
		a.refused = iotActionRefusal("Another backend serves %s in this simulator process, and a rule cannot reach it.", a.kind.service)
		return a
	}
	later := false
	for _, member := range a.kind.templates {
		text, form := dataText(a.params[member]), a.kind.forms[member]
		if x.eval == nil && strings.Contains(text, "${") {
			later = true
			continue
		}
		var err error
		if a.text[member], err = iotTemplate(text, x.version, x.eval); err == nil && form != nil && !form.MatchString(a.text[member]) {
			err = fmt.Errorf("it does not have the form of such a name")
		}
		if err != nil {
			a.refused = iotActionRefusal("%s: %s", member, err.Error())
			return a
		}
	}
	if !later {
		a.target, a.refused = a.kind.target(x, a.text)
	}
	return a
}

func (x *iotRuleRun) run() error {
	switch now, err := findARN(x.tx, "iot", x.rule.ARN); {
	case err != nil:
		return err
	case now.Seq != x.rule.Seq || now.Generation != x.rule.Generation:
		return errIoTRuleReplaced
	case x.ended != nil:
		return x.record(*x.ended)
	}
	var failures []any
	for _, a := range x.actions {
		failure, err := x.act(a, x.payload)
		if err != nil {
			return err
		}
		if failure != nil {
			failures = append(failures, failure)
		}
	}
	if failures == nil || x.onError == nil {
		return nil
	}
	// The documented message: one for all failed actions of a rule.
	_, err := x.act(*x.onError, iotJSON(map[string]any{"ruleName": x.rule.Name, "topic": x.message.topic, "cloudwatchTraceId": x.trace,
		"clientId": x.eval.client, "base64OriginalPayload": base64.StdEncoding.EncodeToString(x.message.payload), "failures": failures}))
	return err
}

// act runs one action, whose refusal undoes what it wrote, and records it. A
// failed action returns its entry in the message for the error action.
func (x *iotRuleRun) act(a iotAction, payload []byte) (map[string]any, error) {
	a.payload, x.missed = payload, ""
	published := len(x.published)
	reason, err := attemptDelivery(x.ctx, x.tx, func() (err error) {
		if a.refused != nil {
			return a.refused
		}
		if len(payload) > iotMaxPayload {
			return iotActionRefusal("The message for the action holds more than 128 KB, the simulator's limit.")
		}
		if a.kind.permission != "" {
			if a.allowed, err = x.targets.Role(x.ctx, x.tx, dataText(a.params["roleArn"]), "iot.amazonaws.com"); err != nil {
				return err
			}
			if !a.allowed(a.kind.permission, a.target) {
				return iotActionRefusal("The role %s is not allowed to perform %s on %s.", dataText(a.params["roleArn"]), a.kind.permission, a.target)
			}
		}
		if a.kind.text && !utf8.Valid(payload) {
			return errIoTBinary
		}
		return a.kind.run(x, a)
	})
	if err != nil {
		return nil, err
	}
	done := IoTRuleAction{Action: a.name, Resource: a.target, Status: "DELIVERED", Detail: "The action succeeded."}
	switch {
	case reason != "":
		x.published = x.published[:published]
		done.Status, done.Detail = "FAILED", reason
	case a.name == "lambda":
		done.Detail = "Lambda accepted the event; its function has not ended yet."
	case x.missed != "":
		done.Detail = "The subscribers of the topic get the message, but a rule did not take it: " + x.missed
	}
	if err := x.record(done); err != nil {
		return nil, err
	}
	if reason != "" {
		return map[string]any{"failedAction": a.kind.name, "failedResource": a.target, "errorMessage": reason}, nil
	}
	if a.name == "lambda" {
		_, err = x.tx.Exec("INSERT INTO aws_iot_rule_events(attempt, function, event, accepted) VALUES((SELECT max(seq) FROM aws_iot_rule_actions),?,?,?)", a.target, payload, x.e.cfg.Now().UnixMilli())
	}
	return nil, err
}
