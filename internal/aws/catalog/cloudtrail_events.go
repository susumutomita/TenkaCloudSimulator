package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// cloudTrailSchema holds the event history: one row per recorded request.
// seq is never reused, so a page token stays valid after older rows are removed.
const cloudTrailSchema = `CREATE TABLE IF NOT EXISTS aws_cloudtrail_events(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, event_id TEXT NOT NULL UNIQUE,
 event_s INTEGER NOT NULL, source TEXT NOT NULL, name TEXT NOT NULL, read_only TEXT NOT NULL,
 username TEXT NOT NULL, access_key TEXT NOT NULL, record TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS aws_cloudtrail_events_time ON aws_cloudtrail_events(region, event_s, seq);`

// cloudTrailRecordedIndex answers the pruning of recorded events. It takes the
// place of the index of an earlier version, which had no supplied events.
const cloudTrailRecordedIndex = `CREATE INDEX IF NOT EXISTS aws_cloudtrail_events_recorded ON aws_cloudtrail_events(region, synthetic, seq);
DROP INDEX IF EXISTS aws_cloudtrail_events_bound;`

// initCloudTrailEvents creates the event history. Events that an earlier
// version stored name no resources, and all of them were recorded: synthetic
// marks the ones the operator supplied.
func initCloudTrailEvents(db *sql.DB) error {
	if _, err := db.Exec(cloudTrailSchema); err != nil {
		return err
	}
	for _, column := range [][2]string{{"resources", "TEXT NOT NULL DEFAULT '[]'"}, {"synthetic", "INTEGER NOT NULL DEFAULT 0"}} {
		var present int
		if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info('aws_cloudtrail_events') WHERE name=?", column[0]).Scan(&present); err != nil {
			return err
		}
		if present == 0 {
			if _, err := db.Exec("ALTER TABLE aws_cloudtrail_events ADD COLUMN " + column[0] + " " + column[1]); err != nil {
				return err
			}
		}
	}
	_, err := db.Exec(cloudTrailRecordedIndex)
	return err
}

const (
	// cloudTrailRetention is the documented event history window.
	cloudTrailRetention = 90 * 24 * time.Hour
	// cloudTrailEventLimit is a simulator bound on recorded events per Region.
	cloudTrailEventLimit = 10000
	// cloudTrailPruneInterval is how many events a Region stores between prunings.
	cloudTrailPruneInterval = 256
	// cloudTrailFieldLimit is the documented 1 KB bound of userAgent, errorCode and errorMessage.
	cloudTrailFieldLimit = 1024
	cloudTrailPageSize   = 50
)

// auditWriter observes the status of one executed catalog request and stores
// its event when the status line is written (or at the end of the handler), so
// a caller that has read a response can already look its event up. It never
// reads or writes a response body.
type auditWriter struct {
	http.ResponseWriter
	e         *Engine
	r         *http.Request
	b         *binding
	op        *Op
	region    string
	principal string
	status    int
	code      string
	message   string
	done      bool
}

func (a *auditWriter) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
	a.finish()
	a.ResponseWriter.WriteHeader(status)
}

// Unwrap lets a handler that runs long extend the deadlines of its connection.
func (a *auditWriter) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// noteError receives the code and message of an error the engine's common
// error writers are about to send.
func (a *auditWriter) noteError(code, message string) { a.code, a.message = code, message }

// errorNoter is implemented by a response writer that records error outcomes.
type errorNoter interface{ noteError(code, message string) }

// audited wraps the response of a request when the event history is kept:
// AWS CloudTrail is bound and the composition enabled Config.CloudTrailEventHistory.
func (e *Engine) audited(w http.ResponseWriter, r *http.Request, b *binding, op *Op, region, principal string) (http.ResponseWriter, func()) {
	if !e.cloudTrailEvents {
		return w, func() {}
	}
	a := &auditWriter{ResponseWriter: w, e: e, r: r, b: b, op: op, region: region, principal: principal}
	return a, func() {
		// A handler that panics has executed nothing to report: store no event
		// and let the panic continue.
		if failure := recover(); failure != nil {
			a.done = true
			panic(failure)
		}
		a.finish()
	}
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

// finish stores the event once. Responses with a 5xx status are not recorded:
// they report a failing store, which the event would have to be written to.
func (a *auditWriter) finish() {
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
	region := a.region
	if a.b.spec.Global {
		// Global service events are logged in US East (N. Virginia).
		region = "us-east-1"
	}
	call := auditedCall{source: a.b.model.Metadata.EndpointPrefix + ".amazonaws.com", name: a.op.Name, region: region,
		principal: a.principal, readOnly: cloudTrailReadOnly(a.op), requestID: a.Header().Get("X-Amzn-RequestId")}
	if status >= 400 {
		call.failed, call.code, call.message = true, a.code, a.message
		if call.code == "" {
			// Service-specific error envelopes set only the error type header.
			call.code = a.ResponseWriter.Header().Get("X-Amzn-ErrorType")
		}
	}
	a.e.recordCloudTrailEvent(a.r, call)
}

// auditedCall is what the event of one executed request is made from.
type auditedCall struct {
	source, name, region, principal string
	readOnly                        bool
	// requestID is empty when the response reports none.
	requestID     string
	failed        bool
	code, message string
	// parameters and resources stay empty for a catalog request.
	parameters map[string]any
	resources  []NativeResource
}

// recordCloudTrailEvent builds the event of an executed request and stores it.
func (e *Engine) recordCloudTrailEvent(r *http.Request, call auditedCall) {
	now := e.cfg.Now().UTC().Truncate(time.Second)
	eventID, err := newID("uuid", "")
	if err != nil {
		return
	}
	if call.requestID == "" {
		if call.requestID, err = newID("uuid", ""); err != nil {
			return
		}
	}
	accessKey := ""
	if _, credential, ok := strings.Cut(r.Header.Get("Authorization"), "Credential="); ok {
		accessKey, _, _ = strings.Cut(credential, "/")
	}
	identity := map[string]any{"type": "Unknown", "principalId": call.principal, "accountId": e.cfg.Account, "userName": call.principal}
	if accessKey != "" {
		identity["accessKeyId"] = accessKey
	}
	address, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		address = r.RemoteAddr
	}
	record := map[string]any{
		"eventVersion": "1.11", "userIdentity": identity, "eventTime": now.Format(time.RFC3339),
		"eventSource": call.source, "eventName": call.name, "awsRegion": call.region, "sourceIPAddress": address,
		"requestParameters": nil, "responseElements": nil, "requestID": call.requestID, "eventID": eventID,
		"readOnly": call.readOnly, "eventType": "AwsApiCall", "managementEvent": true,
		"recipientAccountId": e.cfg.Account, "eventCategory": "Management",
	}
	if len(call.parameters) > 0 {
		record["requestParameters"] = call.parameters
	}
	if agent := r.UserAgent(); agent != "" {
		record["userAgent"] = cloudTrailClip(agent)
	}
	if call.failed {
		record["errorCode"] = cloudTrailClip(call.code)
		if call.message != "" {
			record["errorMessage"] = cloudTrailClip(call.message)
		}
	}
	raw, _ := json.Marshal(record)
	// The request may already be cancelled; the event of an executed request is still kept.
	ctx := context.WithoutCancel(r.Context())
	resources, _ := json.Marshal(append([]NativeResource{}, call.resources...))
	args := []any{call.region, eventID, now.Unix(), call.source, call.name, strconv.FormatBool(call.readOnly), call.principal, accessKey, string(raw), string(resources)}
	e.storeCloudTrailEvent(ctx, call.region, now, args)
}

// Count only committed events. Keep the decision and write in the same order
// so no concurrent insert can pass a pending (or failed) pruning.
func (e *Engine) storeCloudTrailEvent(ctx context.Context, region string, now time.Time, args []any) {
	e.cloudTrailMu.Lock()
	defer e.cloudTrailMu.Unlock()
	if e.cloudTrailStored == nil {
		e.cloudTrailStored = map[string]int{}
	}
	if stored, counted := e.cloudTrailStored[region]; counted && stored+1 < cloudTrailPruneInterval {
		// The usual case: one indexed insert, whatever the size of the history.
		if exactlyOne(e.store.db.ExecContext(ctx, cloudTrailInsert, args...)) == nil {
			e.cloudTrailStored[region] = stored + 1
		}
		return
	}
	// Prune on the first successful write in each Region, including after a restart.
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if err = exactlyOne(tx.ExecContext(ctx, cloudTrailInsert, args...)); err != nil {
		return
	}
	// Remove what no lookup can return any more: events past the retention
	// window and recorded events beyond the per-Region bound, oldest first.
	if _, err = tx.ExecContext(ctx, cloudTrailPruneExpired, region, now.Add(-cloudTrailRetention).Unix()); err != nil {
		return
	}
	if _, err = tx.ExecContext(ctx, cloudTrailPruneBound, region, region, cloudTrailEventLimit); err != nil {
		return
	}
	if tx.Commit() == nil {
		e.cloudTrailStored[region] = 0
	}
}

const (
	cloudTrailInsert = `INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record,resources)
		VALUES(?,?,?,?,?,?,?,?,?,?)`
	cloudTrailPruneExpired = "DELETE FROM aws_cloudtrail_events WHERE region=? AND event_s<?"
	// The subquery walks the index of recorded events backwards to the first one beyond the bound.
	cloudTrailPruneBound = `DELETE FROM aws_cloudtrail_events WHERE region=? AND synthetic=0 AND seq<=
		(SELECT seq FROM aws_cloudtrail_events WHERE region=? AND synthetic=0 ORDER BY seq DESC LIMIT 1 OFFSET ?)`
)

// cloudTrailLookupFault gives a LookupEvents input the model refuses the
// exception the API reference names for that member.
func cloudTrailLookupFault(raw map[string]any, err error) error {
	var f *fault
	if !errors.As(err, &f) || f.kind != "validation" || f.code != "" {
		return err
	}
	if value, sent := raw["MaxResults"]; sent {
		number, _ := value.(json.Number)
		if n, bad := strconv.ParseInt(string(number), 10, 64); bad != nil || n < 1 || n > cloudTrailPageSize {
			return &fault{kind: "validation", code: "InvalidMaxResultsException", message: f.message}
		}
	}
	if value, sent := raw["EventCategory"]; sent && value != "insight" {
		return &fault{kind: "validation", code: "InvalidEventCategoryException", message: f.message}
	}
	attributes, _ := raw["LookupAttributes"].([]any)
	for _, item := range attributes {
		attribute, _ := item.(map[string]any)
		key, _ := attribute["AttributeKey"].(string)
		value, _ := attribute["AttributeValue"].(string)
		if _, known := cloudTrailLookupKeys[key]; !known || value == "" || len([]rune(value)) > 2000 {
			return &fault{kind: "validation", code: "InvalidLookupAttributesException", message: f.message}
		}
	}
	return err
}

// cloudTrailLookupKeys are the values of the model's LookupAttributeKey enum.
var cloudTrailLookupKeys = map[string]bool{"EventId": true, "EventName": true, "ReadOnly": true, "Username": true,
	"ResourceType": true, "ResourceName": true, "EventSource": true, "AccessKeyId": true}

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
			return Failure("InvalidLookupAttributesException", "The simulator records resources for a few operations only, so "+key+" lookups are not supported.")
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
	limit := cloudTrailPageSize
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	scope += "\x00" + category + "\x00" + strconv.Itoa(limit)
	if token, ok := q.input["NextToken"].(string); ok {
		second, seq, valid := cloudTrailPageAfter(token, scope)
		if !valid {
			return nil, &fault{kind: "token", code: "InvalidNextTokenException", message: "NextToken is not valid for this Region and these lookup parameters."}
		}
		where += " AND (event_s<? OR event_s=? AND seq<?)"
		args = append(args, second, second, seq)
	}
	events := []any{}
	next := ""
	// The event history holds management events only: an Insights lookup has
	// nothing to return because no trail can enable Insights.
	if category == "" {
		rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT seq,event_id,event_s,source,name,read_only,username,access_key,record,resources FROM aws_cloudtrail_events WHERE "+where+" ORDER BY event_s DESC, seq DESC LIMIT ?", append(args, limit+1)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var lastSecond, lastSeq int64
		for rows.Next() {
			var seq, second int64
			var id, source, name, readOnly, username, accessKey, record, stored string
			if err := rows.Scan(&seq, &id, &second, &source, &name, &readOnly, &username, &accessKey, &record, &stored); err != nil {
				return nil, err
			}
			if len(events) == limit {
				next = cloudTrailPageToken(scope, lastSecond, lastSeq)
				break
			}
			if !json.Valid([]byte(record)) {
				return nil, errors.New("stored CloudTrail event record is corrupt; preserved for explicit repair")
			}
			resources := []any{}
			if err := json.Unmarshal([]byte(stored), &resources); err != nil {
				return nil, err
			}
			event := map[string]any{"EventId": id, "EventName": name, "ReadOnly": readOnly, "EventTime": time.Unix(second, 0).UTC(),
				"EventSource": source, "Username": username, "Resources": resources, "CloudTrailEvent": record}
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
