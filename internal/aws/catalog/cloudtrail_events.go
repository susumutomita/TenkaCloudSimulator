package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// cloudTrailSchema holds the event history: one row per catalog request the
// engine executed. seq is never reused, so a page token stays valid after
// older rows are removed.
const cloudTrailSchema = `CREATE TABLE IF NOT EXISTS aws_cloudtrail_events(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, event_id TEXT NOT NULL UNIQUE,
 event_s INTEGER NOT NULL, source TEXT NOT NULL, name TEXT NOT NULL, read_only TEXT NOT NULL,
 username TEXT NOT NULL, access_key TEXT NOT NULL, record TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_cloudtrail_events_time ON aws_cloudtrail_events(region, event_s, seq);`

const (
	// cloudTrailRetention is the documented event history window.
	cloudTrailRetention = 90 * 24 * time.Hour
	// cloudTrailEventLimit is a simulator bound on stored events per Region.
	cloudTrailEventLimit = 10000
	// cloudTrailFieldLimit is the documented 1 KB bound of userAgent, errorCode and errorMessage.
	cloudTrailFieldLimit = 1024
	cloudTrailPageSize   = 50
)

// auditWriter observes the response of one executed catalog request and
// stores its event before the first body byte (or the end of the handler), so
// a caller that has read a response can already look its event up.
type auditWriter struct {
	http.ResponseWriter
	e         *Engine
	r         *http.Request
	b         *binding
	op        *Op
	region    string
	principal string
	status    int
	done      bool
}

func (a *auditWriter) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a *auditWriter) Write(body []byte) (int, error) {
	a.finish(body)
	return a.ResponseWriter.Write(body)
}

// audited wraps the response of a request when the event history is kept:
// AWS CloudTrail is bound and the composition enabled Config.CloudTrailEventHistory.
func (e *Engine) audited(w http.ResponseWriter, r *http.Request, b *binding, op *Op, region, principal string) (http.ResponseWriter, func()) {
	if !e.cloudTrailEvents {
		return w, func() {}
	}
	a := &auditWriter{ResponseWriter: w, e: e, r: r, b: b, op: op, region: region, principal: principal}
	return a, func() { a.finish(nil) }
}

// cloudTrailReadOnly classifies an operation for the readOnly member. AWS
// publishes no per-operation table in the pinned model, so generic kinds use
// their kind and native operations use the verb their name starts with.
func cloudTrailReadOnly(op *Op) bool {
	switch op.Kind {
	case Read, List, ListTags:
		return true
	case Create, Update, Delete, Put, Tag, Untag:
		return false
	}
	for _, verb := range []string{"Get", "List", "Describe", "Lookup", "Search", "BatchGet"} {
		if strings.HasPrefix(op.Name, verb) {
			return true
		}
	}
	return false
}

func cloudTrailClip(text string) string {
	if len(text) > cloudTrailFieldLimit {
		text = strings.ToValidUTF8(text[:cloudTrailFieldLimit], "")
	}
	return text
}

// cloudTrailError reads the error code and message a failed response carries.
func cloudTrailError(header http.Header, body []byte) (string, string) {
	code := header.Get("X-Amzn-ErrorType")
	var fields map[string]any
	if json.Unmarshal(body, &fields) == nil {
		for _, key := range []string{"message", "Message"} {
			if text, ok := fields[key].(string); ok {
				return code, text
			}
		}
		return code, ""
	}
	var query struct {
		Error struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		} `xml:"Error"`
	}
	if xml.Unmarshal(body, &query) == nil && query.Error.Code != "" {
		return query.Error.Code, query.Error.Message
	}
	return code, ""
}

// finish stores the event once. Responses with a 5xx status are not recorded:
// they report a failing store, which the event would have to be written to.
func (a *auditWriter) finish(body []byte) {
	if a.done {
		return
	}
	a.done = true
	status := a.status
	if status == 0 {
		status = http.StatusOK
	}
	if status >= 500 {
		return
	}
	e := a.e
	now := e.cfg.Now().UTC().Truncate(time.Second)
	eventID, err := newID("uuid", "")
	if err != nil {
		return
	}
	requestID, err := newID("uuid", "")
	if err != nil {
		return
	}
	region := a.region
	if a.b.spec.Global {
		// Global service events are logged in US East (N. Virginia).
		region = "us-east-1"
	}
	accessKey := ""
	if _, credential, ok := strings.Cut(a.r.Header.Get("Authorization"), "Credential="); ok {
		accessKey, _, _ = strings.Cut(credential, "/")
	}
	identity := map[string]any{"type": "Unknown", "principalId": a.principal, "accountId": e.cfg.Account, "userName": a.principal}
	if accessKey != "" {
		identity["accessKeyId"] = accessKey
	}
	source := a.b.model.Metadata.EndpointPrefix + ".amazonaws.com"
	readOnly := cloudTrailReadOnly(a.op)
	address, _, err := net.SplitHostPort(a.r.RemoteAddr)
	if err != nil {
		address = a.r.RemoteAddr
	}
	record := map[string]any{
		"eventVersion": "1.11", "userIdentity": identity, "eventTime": now.Format(time.RFC3339),
		"eventSource": source, "eventName": a.op.Name, "awsRegion": region, "sourceIPAddress": address,
		"requestParameters": nil, "responseElements": nil, "requestID": requestID, "eventID": eventID,
		"readOnly": readOnly, "eventType": "AwsApiCall", "managementEvent": true,
		"recipientAccountId": e.cfg.Account, "eventCategory": "Management",
	}
	if agent := a.r.UserAgent(); agent != "" {
		record["userAgent"] = cloudTrailClip(agent)
	}
	if status >= 400 {
		code, message := cloudTrailError(a.ResponseWriter.Header(), body)
		record["errorCode"] = cloudTrailClip(code)
		if message != "" {
			record["errorMessage"] = cloudTrailClip(message)
		}
	}
	raw, _ := json.Marshal(record)
	// The request may already be cancelled; the event of an executed request is still kept.
	ctx := context.WithoutCancel(a.r.Context())
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record)
		VALUES(?,?,?,?,?,?,?,?,?)`, region, eventID, now.Unix(), source, a.op.Name, strconv.FormatBool(readOnly), a.principal, accessKey, string(raw)); err != nil {
		return
	}
	// Remove what no lookup can return any more: events past the retention
	// window and events beyond the per-Region bound, oldest first.
	if _, err = tx.ExecContext(ctx, "DELETE FROM aws_cloudtrail_events WHERE region=? AND event_s<?", region, now.Add(-cloudTrailRetention).Unix()); err != nil {
		return
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM aws_cloudtrail_events WHERE region=? AND seq<=
		(SELECT seq FROM aws_cloudtrail_events WHERE region=? ORDER BY seq DESC LIMIT 1 OFFSET ?)`, region, region, cloudTrailEventLimit); err != nil {
		return
	}
	_ = tx.Commit()
}

// lookupAttributeWeight counts an attribute value as the API reference does:
// underscore, space, comma and newline count twice toward the 2000 limit.
func lookupAttributeWeight(value string) int {
	n := 0
	for _, c := range value {
		n++
		if c == '_' || c == ' ' || c == ',' || c == '\n' {
			n++
		}
	}
	return n
}

var cloudTrailLookupColumns = map[string]string{
	"EventId": "event_id", "EventName": "name", "ReadOnly": "read_only", "Username": "username",
	"EventSource": "source", "AccessKeyId": "access_key",
}

// cloudTrailLookupCheck refuses lookups the event history cannot answer.
func cloudTrailLookupCheck(input map[string]any) error {
	attributes, _ := input["LookupAttributes"].([]any)
	if len(attributes) > 1 {
		return Failure("InvalidLookupAttributesException", "LookupAttributes can contain only one item.")
	}
	for _, item := range attributes {
		attribute, _ := item.(map[string]any)
		key, _ := attribute["AttributeKey"].(string)
		value, _ := attribute["AttributeValue"].(string)
		if cloudTrailLookupColumns[key] == "" {
			return Failure("InvalidLookupAttributesException", "The simulator records no resources for an event, so "+key+" lookups are not supported.")
		}
		if lookupAttributeWeight(value) > 2000 {
			return Failure("InvalidLookupAttributesException", "AttributeValue is longer than 2000 characters; underscore, space, comma and newline count as two.")
		}
	}
	start, hasStart := input["StartTime"].(time.Time)
	end, hasEnd := input["EndTime"].(time.Time)
	if hasStart && hasEnd && start.After(end) {
		return Failure("InvalidTimeRangeException", "StartTime is after EndTime.")
	}
	return nil
}

// cloudTrailPageToken binds a page to the Region and every lookup parameter,
// then names the last returned event by its second and sequence number.
func cloudTrailPageToken(scope string, second, seq int64) string {
	return cloudTrailPageDigest(scope) + fmt.Sprintf("%016x%016x", second, seq)
}

func cloudTrailPageDigest(scope string) string {
	sum := sha256.Sum256([]byte("cloudtrail:LookupEvents\x00" + scope))
	return hex.EncodeToString(sum[:8])
}

func cloudTrailPageAfter(token, scope string) (int64, int64, bool) {
	if len(token) != 48 || token[:16] != cloudTrailPageDigest(scope) {
		return 0, 0, false
	}
	second, err := strconv.ParseInt(token[16:32], 16, 64)
	if err != nil || second < 0 {
		return 0, 0, false
	}
	seq, err := strconv.ParseInt(token[32:], 16, 64)
	if err != nil || seq < 0 || token != cloudTrailPageToken(scope, second, seq) {
		return 0, 0, false
	}
	return second, seq, true
}

// cloudTrailLookupEvents returns the stored management events of the Region,
// newest first, within the 90 days before the engine clock.
func cloudTrailLookupEvents(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	now := q.now()
	lower := now.Add(-cloudTrailRetention).Truncate(time.Second).Unix()
	where, args := "region=? AND event_s>=?", []any{q.region, lower}
	scope := q.region
	if attributes, _ := q.input["LookupAttributes"].([]any); len(attributes) == 1 {
		attribute := attributes[0].(map[string]any)
		key, value := attribute["AttributeKey"].(string), attribute["AttributeValue"].(string)
		where += " AND " + cloudTrailLookupColumns[key] + "=?"
		args = append(args, value)
		scope += "\x00" + key + "\x00" + value
	}
	scope += "\x00"
	if start, ok := q.input["StartTime"].(time.Time); ok {
		// Event times have whole seconds: an event is at or after a start
		// time exactly when its second is at or after the start rounded up.
		second := start.Unix()
		if start.Nanosecond() != 0 {
			second++
		}
		where += " AND event_s>=?"
		args = append(args, second)
		scope += start.UTC().Format(time.RFC3339Nano)
	}
	scope += "\x00"
	if end, ok := q.input["EndTime"].(time.Time); ok {
		where += " AND event_s<=?"
		args = append(args, end.Unix())
		scope += end.UTC().Format(time.RFC3339Nano)
	}
	category, _ := q.input["EventCategory"].(string)
	scope += "\x00" + category
	if token, ok := q.input["NextToken"].(string); ok {
		second, seq, valid := cloudTrailPageAfter(token, scope)
		if !valid {
			return nil, &fault{kind: "token", code: "InvalidNextTokenException", message: "NextToken is not valid for this Region and these lookup parameters."}
		}
		where += " AND (event_s<? OR event_s=? AND seq<?)"
		args = append(args, second, second, seq)
	}
	limit := cloudTrailPageSize
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	events := []any{}
	next := ""
	// The event history holds management events only: an Insights lookup has
	// nothing to return because no trail can enable Insights.
	if category == "" {
		rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT seq,event_id,event_s,source,name,read_only,username,access_key,record FROM aws_cloudtrail_events WHERE "+where+" ORDER BY event_s DESC, seq DESC LIMIT ?", append(args, limit+1)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var lastSecond, lastSeq int64
		for rows.Next() {
			var seq, second int64
			var id, source, name, readOnly, username, accessKey, record string
			if err := rows.Scan(&seq, &id, &second, &source, &name, &readOnly, &username, &accessKey, &record); err != nil {
				return nil, err
			}
			if len(events) == limit {
				next = cloudTrailPageToken(scope, lastSecond, lastSeq)
				break
			}
			if !json.Valid([]byte(record)) {
				return nil, errors.New("stored CloudTrail event record is corrupt; preserved for explicit repair")
			}
			event := map[string]any{"EventId": id, "EventName": name, "ReadOnly": readOnly, "EventTime": time.Unix(second, 0).UTC(),
				"EventSource": source, "Username": username, "Resources": []any{}, "CloudTrailEvent": record}
			if accessKey != "" {
				event["AccessKeyId"] = accessKey
			}
			events = append(events, event)
			lastSecond, lastSeq = second, seq
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	output := map[string]any{"Events": events}
	if next != "" {
		output["NextToken"] = next
	}
	return cloudTrailProject(q, output)
}

func cloudTrailProject(q *request, output map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, output, 0)
	if !ok {
		return nil, errors.New("invalid CloudTrail output")
	}
	return value.(map[string]any), nil
}

// cloudTrailTrailARN resolves the Name member, which is a trail name or a
// trail ARN, and authorizes that ARN before anything is read.
func (q *request) cloudTrailTrailARN() (string, error) {
	name, _ := q.input["Name"].(string)
	arn := name
	if strings.HasPrefix(name, "arn:") {
		parts := strings.Split(name, ":")
		if len(parts) != 6 || parts[1] != "aws" || parts[2] != "cloudtrail" || parts[3] == "" || parts[4] != q.e.cfg.Account || !strings.HasPrefix(parts[5], "trail/") || trailCreate(map[string]any{"Name": strings.TrimPrefix(parts[5], "trail/")}) != nil {
			return "", Failure("CloudTrailARNInvalidException", "The trail ARN is not valid. The format is arn:aws:cloudtrail:us-east-2:123456789012:trail/MyTrail.")
		}
	} else {
		if err := trailCreate(map[string]any{"Name": name}); err != nil {
			return "", err
		}
		arn = "arn:aws:cloudtrail:" + q.region + ":" + q.e.cfg.Account + ":trail/" + name
	}
	return arn, q.authorize(arn)
}

// cloudTrailFind reads the trail of the requested Region by its ARN.
func (q *request) cloudTrailFind(db querier, arn string) (row, error) {
	found, err := findARN(db, "cloudtrail", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (found.Kind != "trail" || found.Region != q.region) {
		return row{}, &fault{kind: "notfound", code: "TrailNotFoundException", message: "Unknown trail: " + arn + " for the user: " + q.e.cfg.Account}
	}
	return found, err
}

func cloudTrailStatus(q *request) (map[string]any, error) {
	arn, err := q.cloudTrailTrailARN()
	if err != nil {
		return nil, err
	}
	trail, err := q.cloudTrailFind(mskReader{q.ctx, q.e.store.db}, arn)
	if err != nil {
		return nil, err
	}
	output := map[string]any{"IsLogging": trail.Document["IsLogging"] == true}
	for _, member := range []string{"StartLoggingTime", "StopLoggingTime"} {
		if value, stored := trail.Document[member]; stored {
			output[member] = value
		}
	}
	return cloudTrailProject(q, output)
}

// cloudTrailLogging serves StartLogging and StopLogging. The trail is read
// inside the transaction that writes it, so concurrent calls on one trail
// each write the row they read and a deleted trail is not found.
func cloudTrailLogging(q *request) (map[string]any, error) {
	arn, err := q.cloudTrailTrailARN()
	if err != nil {
		return nil, err
	}
	logging, member := q.op.Name == "StartLogging", "StopLoggingTime"
	if logging {
		member = "StartLoggingTime"
	}
	return nil, q.commit(func(tx *sql.Tx) error {
		trail, err := q.cloudTrailFind(tx, arn)
		if err != nil {
			return err
		}
		trail.Document["IsLogging"], trail.Document[member] = logging, q.now().Format(time.RFC3339Nano)
		return updateRow(tx, trail)
	})
}
