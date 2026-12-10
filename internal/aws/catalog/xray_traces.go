package catalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Local X-Ray trace budgets. They are simulator limits, not AWS quotas.
const (
	xrayMaxSegmentBytes  = 64 << 10
	xrayMaxTraceSegments = 100
	xrayMaxRegionTraces  = 10000
	xrayMaxRegionBytes   = 16 << 20
	xrayRetentionSeconds = 30 * 24 * 3600
	xrayMaxFutureSeconds = 5 * 60
	xrayMaxBatchTraces   = 5
	xrayMaxSummaryWindow = 6 * time.Hour
	xraySummaryPage      = 100
	xrayMaxSegmentDepth  = 64
	xrayMaxNameRunes     = 200
	xrayMaxEpochSeconds  = 253402300799
)

// A trace row exists only while it owns at least one segment. epoch is the
// time embedded in the trace ID; updated_ms is the last local segment write.
const xraySchema = `
CREATE TABLE IF NOT EXISTS aws_xray_traces(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, trace_id TEXT NOT NULL,
 epoch INTEGER NOT NULL, updated_ms INTEGER NOT NULL, UNIQUE(region, trace_id));
CREATE INDEX IF NOT EXISTS aws_xray_traces_epoch ON aws_xray_traces(region, epoch, seq);
CREATE INDEX IF NOT EXISTS aws_xray_traces_updated ON aws_xray_traces(region, updated_ms, seq);
CREATE TABLE IF NOT EXISTS aws_xray_segments(
 trace INTEGER NOT NULL REFERENCES aws_xray_traces(seq) ON DELETE CASCADE, id TEXT NOT NULL,
 document TEXT NOT NULL, bytes INTEGER NOT NULL, PRIMARY KEY(trace, id));`

func (e *Engine) initXRay() error {
	tx, err := e.store.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(xraySchema); err != nil {
		return err
	}
	if err := e.provisionXRayDefaultRules(tx); err != nil {
		return err
	}
	return tx.Commit()
}

var (
	xraySegmentIDForm = regexp.MustCompile(`^[0-9a-f]{16}$`)
	xrayTraceIDForm   = regexp.MustCompile(`^1-[0-9a-f]{8}-[0-9a-f]{24}$`)
)

// xraySegment holds the members of one stored document that reads use.
type xraySegment struct {
	id, traceID, parent     string
	epoch                   int64
	start, end              float64
	ended, inProgress       bool
	fault, failed, throttle bool
	user                    string
	http                    map[string]any
	annotations             map[string]any
}

// xrayRefusal is one UnprocessedTraceSegment. The official model leaves
// ErrorCode free-form, so the codes are simulator-defined.
type xrayRefusal struct{ id, code, message string }

func refuseXRay(id, code, format string, args ...any) *xrayRefusal {
	return &xrayRefusal{id, code, fmt.Sprintf(format, args...)}
}

// xrayUniqueJSON reports whether data is one JSON value without a repeated
// member name and within the nesting bound, so a document has one reading.
func xrayUniqueJSON(data []byte) bool {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if !xrayUniqueValue(decoder, 0) {
		return false
	}
	_, err := decoder.Token()
	return err == io.EOF
}

func xrayUniqueValue(d *json.Decoder, depth int) bool {
	if depth > xrayMaxSegmentDepth {
		return false
	}
	token, err := d.Token()
	if err != nil {
		return false
	}
	delim, compound := token.(json.Delim)
	if !compound {
		return true
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] {
				return false
			}
			seen[name] = true
		}
		if !xrayUniqueValue(d, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}

func xraySeconds(value any) (float64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	seconds, err := number.Float64()
	return seconds, err == nil && !math.IsNaN(seconds) && !math.IsInf(seconds, 0) && seconds >= 0 && seconds <= xrayMaxEpochSeconds
}

// xrayFlag reads an optional boolean member; a present non-boolean is invalid.
func xrayFlag(document map[string]any, member string) (bool, bool) {
	value, present := document[member]
	if !present {
		return false, true
	}
	flag, ok := value.(bool)
	return flag, ok
}

// xrayHTTP maps a segment http block onto the official Http summary members.
func xrayHTTP(value any) (map[string]any, bool) {
	block, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	out := map[string]any{}
	if raw, present := block["request"]; present {
		request, ok := raw.(map[string]any)
		if !ok {
			return nil, false
		}
		for _, pair := range [][2]string{{"HttpURL", "url"}, {"HttpMethod", "method"}, {"UserAgent", "user_agent"}, {"ClientIp", "client_ip"}} {
			if item, present := request[pair[1]]; present {
				text, ok := item.(string)
				if !ok {
					return nil, false
				}
				out[pair[0]] = text
			}
		}
	}
	if raw, present := block["response"]; present {
		response, ok := raw.(map[string]any)
		if !ok {
			return nil, false
		}
		if item, present := response["status"]; present {
			number, ok := item.(json.Number)
			if !ok {
				return nil, false
			}
			status, err := number.Int64()
			if err != nil || status < math.MinInt32 || status > math.MaxInt32 {
				return nil, false
			}
			out["HttpStatus"] = status
		}
	}
	return out, true
}

// xrayAnnotations keeps the three value types an AnnotationValue can hold.
func xrayAnnotations(value any) (map[string]any, bool) {
	block, ok := value.(map[string]any)
	if !ok {
		return nil, false
	}
	out := make(map[string]any, len(block))
	for key, item := range block {
		switch typed := item.(type) {
		case string, bool:
			out[key] = typed
		case json.Number:
			number, err := typed.Float64()
			if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
				return nil, false
			}
			out[key] = number
		default:
			return nil, false
		}
	}
	return out, true
}

// parseXRaySegment validates one document on its own, without reading state.
func parseXRaySegment(text string) (xraySegment, *xrayRefusal) {
	var s xraySegment
	if len(text) > xrayMaxSegmentBytes {
		return s, refuseXRay("", "SegmentTooLarge", "A segment document is limited to %d bytes by the simulator.", xrayMaxSegmentBytes)
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	if !xrayUniqueJSON([]byte(text)) || decoder.Decode(&value) != nil {
		return s, refuseXRay("", "ParseError", "A segment document must be one JSON value without repeated member names, nested at most %d levels.", xrayMaxSegmentDepth)
	}
	document, ok := value.(map[string]any)
	if !ok {
		return s, refuseXRay("", "ParseError", "A segment document must be one JSON object; an array of subsegments is not supported.")
	}
	id, _ := document["id"].(string)
	if len(id) > 64 {
		id = ""
	}
	refuse := func(code, format string, args ...any) (xraySegment, *xrayRefusal) {
		return s, refuseXRay(id, code, format, args...)
	}
	if _, present := document["type"]; present {
		return refuse("UnsupportedDocument", "Independent subsegment documents are not supported; send subsegments inside their segment.")
	}
	if s.id, ok = document["id"].(string); !ok || !xraySegmentIDForm.MatchString(s.id) {
		return refuse("InvalidId", "id must be 16 lowercase hexadecimal digits.")
	}
	if s.traceID, ok = document["trace_id"].(string); !ok || !xrayTraceIDForm.MatchString(s.traceID) {
		return refuse("InvalidTraceId", "trace_id must be 1-, 8 lowercase hexadecimal digits of epoch seconds, a hyphen and 24 lowercase hexadecimal digits.")
	}
	// The form above guarantees eight hexadecimal digits.
	s.epoch, _ = strconv.ParseInt(s.traceID[2:10], 16, 64)
	if name, ok := document["name"].(string); !ok || name == "" || utf8.RuneCountInString(name) > xrayMaxNameRunes {
		return refuse("InvalidName", "name must be a string of 1 to %d characters.", xrayMaxNameRunes)
	}
	if s.start, ok = xraySeconds(document["start_time"]); !ok {
		return refuse("InvalidStartTime", "start_time must be a number of epoch seconds.")
	}
	if s.inProgress, ok = xrayFlag(document, "in_progress"); !ok {
		return refuse("InvalidMember", "in_progress must be a boolean.")
	}
	end, hasEnd := document["end_time"]
	switch {
	case s.inProgress && hasEnd:
		return refuse("InvalidEndTime", "An in-progress segment must not carry end_time.")
	case !s.inProgress:
		if s.end, ok = xraySeconds(end); !ok || s.end < s.start {
			return refuse("InvalidEndTime", "end_time must be a number of epoch seconds at or after start_time, unless in_progress is true.")
		}
		s.ended = true
	}
	if parent, present := document["parent_id"]; present {
		if s.parent, ok = parent.(string); !ok || !xraySegmentIDForm.MatchString(s.parent) {
			return refuse("InvalidParentId", "parent_id must be 16 lowercase hexadecimal digits.")
		}
	}
	for _, flag := range []struct {
		member string
		target *bool
	}{{"fault", &s.fault}, {"error", &s.failed}, {"throttle", &s.throttle}} {
		if *flag.target, ok = xrayFlag(document, flag.member); !ok {
			return refuse("InvalidMember", "%s must be a boolean.", flag.member)
		}
	}
	if user, present := document["user"]; present {
		if s.user, ok = user.(string); !ok || s.user == "" {
			return refuse("InvalidMember", "user must be a non-empty string.")
		}
	}
	if block, present := document["annotations"]; present {
		if s.annotations, ok = xrayAnnotations(block); !ok {
			return refuse("InvalidMember", "annotations must be an object whose values are strings, numbers or booleans.")
		}
	}
	if block, present := document["http"]; present {
		if s.http, ok = xrayHTTP(block); !ok {
			return refuse("InvalidMember", "http.request url, method, user_agent and client_ip must be strings and http.response.status an integer.")
		}
	}
	return s, nil
}

// outsideWindow refuses a trace ID time the local store would never return.
func (s xraySegment) outsideWindow(now int64) *xrayRefusal {
	if s.epoch < now-xrayRetentionSeconds || s.epoch > now+xrayMaxFutureSeconds {
		return refuseXRay(s.id, "TraceIdTimeOutOfRange", "The trace ID time must be at most 30 days old and at most 5 minutes ahead of the simulator clock.")
	}
	return nil
}

func putXRayTraceSegments(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	documents, _ := q.input["TraceSegmentDocuments"].([]any)
	now := q.e.cfg.Now()
	segments := make([]xraySegment, len(documents))
	refused := make([]*xrayRefusal, len(documents))
	accepted := false
	for i, item := range documents {
		text, _ := item.(string)
		segments[i], refused[i] = parseXRaySegment(text)
		if refused[i] == nil {
			refused[i] = segments[i].outsideWindow(now.Unix())
		}
		accepted = accepted || refused[i] == nil
	}
	if accepted {
		if err := q.storeXRaySegments(documents, segments, refused, now); err != nil {
			return nil, err
		}
	}
	unprocessed := []any{}
	for _, r := range refused {
		if r == nil {
			continue
		}
		entry := map[string]any{"ErrorCode": r.code, "Message": r.message}
		if r.id != "" {
			entry["Id"] = r.id
		}
		unprocessed = append(unprocessed, entry)
	}
	return q.xrayOutput(map[string]any{"UnprocessedTraceSegments": unprocessed})
}

// storeXRaySegments writes every document that passed its own validation in
// one transaction. A document that would exceed a local budget is refused in
// place; older traces are never evicted to make room.
func (q *request) storeXRaySegments(documents []any, segments []xraySegment, refused []*xrayRefusal, now time.Time) error {
	return q.commit(func(tx *sql.Tx) error {
		// The foreign key removes the segments of each expired trace.
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_xray_traces WHERE region=? AND epoch<?", q.region, now.Unix()-xrayRetentionSeconds); err != nil {
			return err
		}
		var traces, stored int64
		if err := tx.QueryRowContext(q.ctx, `SELECT (SELECT count(*) FROM aws_xray_traces WHERE region=?1),
			(SELECT coalesce(sum(s.bytes),0) FROM aws_xray_segments s JOIN aws_xray_traces t ON t.seq=s.trace WHERE t.region=?1)`, q.region).Scan(&traces, &stored); err != nil {
			return err
		}
		for i, segment := range segments {
			if refused[i] != nil {
				continue
			}
			text, _ := documents[i].(string)
			size := int64(len(text))
			// Always one row: whether the trace is stored, how many segments it
			// holds and the size of the segment this document would replace.
			var known bool
			var held int64
			var previous sql.NullInt64
			if err := tx.QueryRowContext(q.ctx, `SELECT count(*)>0, count(s.id), max(CASE WHEN s.id=?3 THEN s.bytes END)
				FROM aws_xray_traces t LEFT JOIN aws_xray_segments s ON s.trace=t.seq WHERE t.region=?1 AND t.trace_id=?2`,
				q.region, segment.traceID, segment.id).Scan(&known, &held, &previous); err != nil {
				return err
			}
			switch {
			case known && !previous.Valid && held >= xrayMaxTraceSegments:
				refused[i] = refuseXRay(segment.id, "SegmentLimitExceeded", "The simulator stores at most %d segments per trace.", xrayMaxTraceSegments)
				continue
			case !known && traces >= xrayMaxRegionTraces:
				refused[i] = refuseXRay(segment.id, "TraceLimitExceeded", "The simulator stores at most %d traces per Region.", xrayMaxRegionTraces)
				continue
			case stored-previous.Int64+size > xrayMaxRegionBytes:
				refused[i] = refuseXRay(segment.id, "StorageLimitExceeded", "The simulator stores at most %d bytes of segment documents per Region.", xrayMaxRegionBytes)
				continue
			}
			var trace int64
			if err := tx.QueryRowContext(q.ctx, `INSERT INTO aws_xray_traces(region,trace_id,epoch,updated_ms) VALUES(?,?,?,?)
				ON CONFLICT(region,trace_id) DO UPDATE SET updated_ms=excluded.updated_ms RETURNING seq`,
				q.region, segment.traceID, segment.epoch, now.UnixMilli()).Scan(&trace); err != nil {
				return err
			}
			if err := exactlyOne(tx.ExecContext(q.ctx, `INSERT INTO aws_xray_segments(trace,id,document,bytes) VALUES(?,?,?,?)
				ON CONFLICT(trace,id) DO UPDATE SET document=excluded.document, bytes=excluded.bytes`, trace, segment.id, text, size)); err != nil {
				return err
			}
			if !known {
				traces++
			}
			stored += size - previous.Int64
		}
		return nil
	})
}

// xrayOutput projects a handler result onto the operation's official output.
func (q *request) xrayOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, ok := enc.project(q.official.Output, value, 0)
	out, object := projected.(map[string]any)
	if !ok || !object {
		return nil, errors.New("invalid X-Ray output")
	}
	return out, nil
}

// xrayStored parses a document accepted earlier. A failure means the store
// was changed outside the API, which is reported instead of being hidden.
func xrayStored(text string) (xraySegment, error) {
	segment, refusal := parseXRaySegment(text)
	if refusal != nil {
		return segment, errors.New("stored X-Ray segment is corrupt; preserved for explicit repair")
	}
	return segment, nil
}

// xraySpan returns the earliest start and, when a segment has completed, the
// time from that start to the latest completed end.
func xraySpan(segments []xraySegment) (start, duration float64, ended bool) {
	var last float64
	for i, segment := range segments {
		if i == 0 || segment.start < start {
			start = segment.start
		}
		if segment.ended && (!ended || segment.end > last) {
			last, ended = segment.end, true
		}
	}
	if !ended {
		return start, 0, false
	}
	return start, xrayElapsed(last - start), true
}

// xrayElapsed removes binary floating point noise below one microsecond.
func xrayElapsed(seconds float64) float64 {
	return math.Max(0, math.Round(seconds*1e6)/1e6)
}

func batchGetXRayTraces(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if _, sent := q.input["NextToken"]; sent {
		return nil, invalid("BatchGetTraces returns every requested trace in one page; NextToken is not supported.")
	}
	requested, _ := q.input["TraceIds"].([]any)
	if len(requested) == 0 || len(requested) > xrayMaxBatchTraces {
		return nil, invalid("TraceIds must hold 1 to %d trace IDs.", xrayMaxBatchTraces)
	}
	var order []string
	args := []any{q.region, q.e.cfg.Now().Unix() - xrayRetentionSeconds}
	for _, item := range requested {
		id, _ := item.(string)
		if !slices.Contains(order, id) {
			order = append(order, id)
			args = append(args, id)
		}
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT t.trace_id, s.id, s.document FROM aws_xray_traces t
		JOIN aws_xray_segments s ON s.trace=t.seq WHERE t.region=? AND t.epoch>=? AND t.trace_id IN (?`+strings.Repeat(",?", len(order)-1)+`)
		ORDER BY s.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	documents := map[string][]any{}
	parsed := map[string][]xraySegment{}
	for rows.Next() {
		var trace, id, document string
		if err := rows.Scan(&trace, &id, &document); err != nil {
			return nil, err
		}
		segment, err := xrayStored(document)
		if err != nil {
			return nil, err
		}
		documents[trace] = append(documents[trace], map[string]any{"Id": id, "Document": document})
		parsed[trace] = append(parsed[trace], segment)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	traces, unprocessed := []any{}, []any{}
	for _, id := range order {
		if len(documents[id]) == 0 {
			unprocessed = append(unprocessed, id)
			continue
		}
		trace := map[string]any{"Id": id, "LimitExceeded": false, "Segments": documents[id]}
		if _, duration, ended := xraySpan(parsed[id]); ended {
			trace["Duration"] = duration
		}
		traces = append(traces, trace)
	}
	return q.xrayOutput(map[string]any{"Traces": traces, "UnprocessedTraceIds": unprocessed})
}

// xraySummaryToken binds a continuation to the operation, Region and query,
// then carries the time key and row of the last trace already returned.
func xraySummaryToken(region, scope string, key, seq int64) string {
	return pageDigest("GetTraceSummaries", region, scope) + fmt.Sprintf("%016x%016x", key, seq)
}

func xraySummaryAfter(text, region, scope string) (int64, int64, bool) {
	if len(text) != 48 || text[:16] != pageDigest("GetTraceSummaries", region, scope) {
		return 0, 0, false
	}
	key, err1 := strconv.ParseInt(text[16:32], 16, 64)
	seq, err2 := strconv.ParseInt(text[32:], 16, 64)
	return key, seq, err1 == nil && err2 == nil && seq > 0 && text[16:] == fmt.Sprintf("%016x%016x", key, seq)
}

func getXRayTraceSummaries(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	start, _ := q.input["StartTime"].(time.Time)
	end, _ := q.input["EndTime"].(time.Time)
	kind := "TraceId"
	if text, ok := q.input["TimeRangeType"].(string); ok {
		kind = text
	}
	switch {
	case kind == "Service":
		return nil, invalid("The Service time range is not supported by the simulator; use TraceId or Event.")
	case q.input["Sampling"] == true:
		return nil, invalid("Sampling is not supported by the simulator; every matching trace is returned.")
	case q.input["SamplingStrategy"] != nil:
		return nil, invalid("SamplingStrategy is not supported by the simulator.")
	case dataText(q.input["FilterExpression"]) != "":
		return nil, invalid("Filter expressions are not evaluated by the simulator; send no FilterExpression.")
	case !end.After(start):
		return nil, invalid("EndTime must be after StartTime.")
	case end.Sub(start) > xrayMaxSummaryWindow:
		return nil, invalid("The time range cannot be longer than 6 hours.")
	}
	from, to := start.UnixMilli(), end.UnixMilli()
	// The TraceId range reads the time embedded in the trace ID; the Event
	// range reads the time the trace last received a segment.
	column := "epoch*1000"
	if kind == "Event" {
		column = "updated_ms"
	}
	scope := fmt.Sprintf("%s\x00%d\x00%d", kind, from, to)
	afterKey, afterSeq := to+1, int64(0)
	if token, sent := q.input["NextToken"].(string); sent {
		var ok bool
		if afterKey, afterSeq, ok = xraySummaryAfter(token, q.region, scope); !ok || afterKey < from || afterKey > to {
			return nil, &fault{kind: "token", message: "Invalid pagination token for this request."}
		}
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, `SELECT t.seq, t.trace_id, t.`+column+` AS moment, s.document FROM aws_xray_traces t
		JOIN aws_xray_segments s ON s.trace=t.seq WHERE t.seq IN (
			SELECT seq FROM aws_xray_traces WHERE region=? AND epoch>=? AND `+column+`>=? AND `+column+`<=?
			AND (`+column+`<? OR (`+column+`=? AND seq<?)) ORDER BY `+column+` DESC, seq DESC LIMIT ?)
		ORDER BY moment DESC, t.seq DESC, s.id`,
		q.region, q.e.cfg.Now().Unix()-xrayRetentionSeconds, from, to, afterKey, afterKey, afterSeq, xraySummaryPage+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type found struct {
		seq, moment int64
		id          string
		segments    []xraySegment
	}
	var page []found
	for rows.Next() {
		var seq, moment int64
		var id, document string
		if err := rows.Scan(&seq, &id, &moment, &document); err != nil {
			return nil, err
		}
		if len(page) == 0 || page[len(page)-1].seq != seq {
			page = append(page, found{seq: seq, moment: moment, id: id})
		}
		if len(page) > xraySummaryPage {
			continue
		}
		segment, err := xrayStored(document)
		if err != nil {
			return nil, err
		}
		page[len(page)-1].segments = append(page[len(page)-1].segments, segment)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{"ApproximateTime": start}
	if len(page) > xraySummaryPage {
		page = page[:xraySummaryPage]
		last := page[len(page)-1]
		out["NextToken"] = xraySummaryToken(q.region, scope, last.moment, last.seq)
		// More pages remain, so this page starts at its oldest trace.
		out["ApproximateTime"] = time.UnixMilli(last.moment).UTC()
	}
	summaries := make([]any, 0, len(page))
	for _, trace := range page {
		summaries = append(summaries, xraySummary(trace.id, trace.segments))
	}
	out["TraceSummaries"] = summaries
	out["TracesProcessedCount"] = int64(len(summaries))
	return q.xrayOutput(out)
}

// xraySummary computes only members that follow from the stored segments.
// The root is the segment without parent_id that started first.
func xraySummary(id string, segments []xraySegment) map[string]any {
	start, duration, ended := xraySpan(segments)
	out := map[string]any{"Id": id, "StartTime": time.UnixMilli(int64(math.Round(start * 1000))).UTC()}
	if ended {
		out["Duration"] = duration
	}
	var root *xraySegment
	throttled, partial := false, false
	users := map[string]bool{}
	annotations := map[string]map[string]any{}
	for i := range segments {
		segment := &segments[i]
		throttled = throttled || segment.throttle
		partial = partial || segment.inProgress
		if segment.parent == "" && (root == nil || segment.start < root.start || segment.start == root.start && segment.id < root.id) {
			root = segment
		}
		if segment.user != "" {
			users[segment.user] = true
		}
		for key, value := range segment.annotations {
			if annotations[key] == nil {
				annotations[key] = map[string]any{}
			}
			annotations[key][fmt.Sprintf("%T\x00%v", value, value)] = value
		}
	}
	out["HasThrottle"], out["IsPartial"] = throttled, partial
	if root != nil {
		out["HasFault"], out["HasError"] = root.fault, root.failed
		if root.ended {
			out["ResponseTime"] = xrayElapsed(root.end - root.start)
		}
		if len(root.http) > 0 {
			out["Http"] = root.http
		}
	}
	if len(users) > 0 {
		names := make([]string, 0, len(users))
		for name := range users {
			names = append(names, name)
		}
		sort.Strings(names)
		list := make([]any, 0, len(names))
		for _, name := range names {
			list = append(list, map[string]any{"UserName": name})
		}
		out["Users"] = list
	}
	if len(annotations) > 0 {
		indexed := make(map[string]any, len(annotations))
		for key, values := range annotations {
			order := make([]string, 0, len(values))
			for text := range values {
				order = append(order, text)
			}
			sort.Strings(order)
			list := make([]any, 0, len(order))
			for _, text := range order {
				member := "StringValue"
				switch values[text].(type) {
				case bool:
					member = "BooleanValue"
				case float64:
					member = "NumberValue"
				}
				list = append(list, map[string]any{"AnnotationValue": map[string]any{member: values[text]}})
			}
			indexed[key] = list
		}
		out["Annotations"] = indexed
	}
	return out
}
