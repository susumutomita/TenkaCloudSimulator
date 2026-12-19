package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// swPoint is one timestamp-quality-value (TQV) data point.
type swPoint struct {
	Sec     int64
	Nanos   int64
	Quality string
	Value   map[string]any
}

func (p swPoint) view() map[string]any {
	ts := map[string]any{"timeInSeconds": p.Sec, "offsetInNanos": p.Nanos}
	return map[string]any{"value": p.Value, "timestamp": ts, "quality": p.Quality}
}

// swQualityRank orders data points that share a timestamp: GOOD, then
// UNCERTAIN, then BAD (a simulator choice for GetAssetPropertyValue).
var swQualityRank = map[string]int{"GOOD": 2, "UNCERTAIN": 1, "BAD": 0}

var swValueMember = map[string]string{"STRING": "stringValue", "INTEGER": "integerValue", "DOUBLE": "doubleValue", "BOOLEAN": "booleanValue"}

var swNullType = map[string]string{"STRING": "S", "INTEGER": "I", "DOUBLE": "D", "BOOLEAN": "B"}

// swCheckValue validates one TQV against the property's data type and the
// ranges of the Variant documentation. It returns the error code and message
// of a refused TQV, or the stored value.
func swCheckValue(p swProperty, tqv map[string]any, now time.Time) (swPoint, string, string) {
	point := swPoint{Quality: "GOOD"}
	if quality, ok := tqv["quality"].(string); ok {
		point.Quality = quality
	}
	ts, _ := tqv["timestamp"].(map[string]any)
	point.Sec, _ = ts["timeInSeconds"].(int64)
	point.Nanos, _ = ts["offsetInNanos"].(int64)
	at := time.Unix(point.Sec, point.Nanos)
	if point.Sec > now.Add(swFutureWindow).Unix()+1 || at.Before(now.Add(-swPastWindow)) || at.After(now.Add(swFutureWindow)) {
		return point, "TimestampOutOfRangeException", "The timestamp is more than 7 days in the past or more than 10 minutes in the future."
	}
	value, _ := tqv["value"].(map[string]any)
	if len(value) != 1 {
		return point, "InvalidRequestException", "A value must set exactly one member."
	}
	if null, ok := value["nullValue"].(map[string]any); ok {
		if point.Quality == "GOOD" {
			return point, "InvalidRequestException", "A null value requires the quality BAD or UNCERTAIN."
		}
		if null["valueType"] != swNullType[p.DataType] {
			return point, "InvalidRequestException", fmt.Sprintf("The null valueType does not match the %s property.", p.DataType)
		}
		point.Value = map[string]any{"nullValue": map[string]any{"valueType": null["valueType"]}}
		return point, "", ""
	}
	member := swValueMember[p.DataType]
	raw, ok := value[member]
	if !ok {
		return point, "InvalidRequestException", fmt.Sprintf("A %s property takes %s.", p.DataType, member)
	}
	switch v := raw.(type) {
	case int64:
		if v < math.MinInt32 || v > math.MaxInt32 {
			return point, "InvalidRequestException", "integerValue must be a signed 32-bit integer."
		}
	case float64:
		if v < -swMaxDouble || v > swMaxDouble {
			return point, "InvalidRequestException", "doubleValue must be in [-10^10, 10^10]."
		}
		raw = json.Number(strconv.FormatFloat(v, 'g', -1, 64))
	case string:
		if len(v) > swMaxString || swCheckText("stringValue", v) != nil {
			return point, "InvalidRequestException", "stringValue must be at most 1024 bytes without control characters."
		}
	}
	point.Value = map[string]any{member: raw}
	return point, "", ""
}

type swEntryError struct {
	code, message string
	stamps        []any
}

// swEntryResult collects the errors of one entry, grouped by code.
type swEntryResult struct {
	id     string
	errors []*swEntryError
}

func (r *swEntryResult) add(code, message string, p swPoint) {
	for _, e := range r.errors {
		if e.code == code {
			e.stamps = append(e.stamps, map[string]any{"timeInSeconds": p.Sec, "offsetInNanos": p.Nanos})
			return
		}
	}
	r.errors = append(r.errors, &swEntryError{code: code, message: message, stamps: []any{map[string]any{"timeInSeconds": p.Sec, "offsetInNanos": p.Nanos}}})
}

func (r *swEntryResult) failAll(code, message string, tqvs []any) {
	for _, item := range tqvs {
		tqv, _ := item.(map[string]any)
		ts, _ := tqv["timestamp"].(map[string]any)
		p := swPoint{}
		p.Sec, _ = ts["timeInSeconds"].(int64)
		p.Nanos, _ = ts["offsetInNanos"].(int64)
		r.add(code, message, p)
	}
}

type swEntry struct {
	result   *swEntryResult
	assetID  string
	property string
	tqvs     []any
	denied   bool
}

// swBatchPut ingests up to 10 entries of up to 10 TQVs each. Each entry is
// authorized on its asset individually; a denied entry is reported as
// AccessDeniedException and the others proceed. Without
// enablePartialEntryProcessing an invalid TQV fails its whole entry.
func swBatchPut(q *request) (map[string]any, error) {
	list, _ := q.input["entries"].([]any)
	if len(list) == 0 || len(list) > swMaxEntries {
		return nil, swInvalid("entries must hold 1 to %d entries.", swMaxEntries)
	}
	partial, _ := q.input["enablePartialEntryProcessing"].(bool)
	seen := map[string]bool{}
	entries := []*swEntry{}
	for _, item := range list {
		in := item.(map[string]any)
		e := &swEntry{result: &swEntryResult{}}
		e.result.id, _ = in["entryId"].(string)
		if seen[e.result.id] {
			return nil, swInvalid("entryId %s is used twice.", e.result.id)
		}
		seen[e.result.id] = true
		if _, ok := in["propertyAlias"]; ok {
			return nil, &fault{kind: "unsupported", code: "InvalidRequestException", message: "propertyAlias is not supported: the simulator sets no property aliases."}
		}
		e.assetID, _ = in["assetId"].(string)
		e.property, _ = in["propertyId"].(string)
		e.tqvs, _ = in["propertyValues"].([]any)
		if len(e.tqvs) == 0 || len(e.tqvs) > swMaxTQVs {
			return nil, swInvalid("propertyValues must hold 1 to %d values.", swMaxTQVs)
		}
		if e.assetID == "" || e.property == "" {
			return nil, swInvalid("Each entry must name assetId and propertyId.")
		}
		entries = append(entries, e)
	}
	// Authorization reads the policy store, so it runs before the write
	// transaction; a denial only fails its own entry.
	for _, e := range entries {
		if err := q.authorize(q.swARN("asset", e.assetID)); err != nil {
			var f *fault
			if !errors.As(err, &f) || f.kind != "denied" {
				return nil, err
			}
			e.denied = true
			e.result.failAll("AccessDeniedException", "The caller may not put values on this asset.", e.tqvs)
		}
	}
	now := q.now()
	err := q.commit(func(tx *sql.Tx) error {
		for _, e := range entries {
			if !e.denied {
				if err := q.swPutEntry(tx, e, partial, now); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	errs := []any{}
	for _, e := range entries {
		if len(e.result.errors) == 0 {
			continue
		}
		items := []any{}
		for _, x := range e.result.errors {
			items = append(items, map[string]any{"errorCode": x.code, "errorMessage": x.message, "timestamps": x.stamps})
		}
		errs = append(errs, map[string]any{"entryId": e.result.id, "errors": items})
	}
	return q.swProject(map[string]any{"errorEntries": errs})
}

// swPutEntry validates and stores one entry inside the write transaction.
func (q *request) swPutEntry(tx *sql.Tx, e *swEntry, partial bool, now time.Time) error {
	if swCheckID("assetId", e.assetID) != nil || swCheckID("propertyId", e.property) != nil {
		e.result.failAll("InvalidRequestException", "assetId and propertyId must be UUIDs.", e.tqvs)
		return nil
	}
	r, found, err := q.swRow(tx, "asset", e.assetID)
	if err != nil {
		return err
	}
	if !found {
		e.result.failAll("ResourceNotFoundException", "The asset "+e.assetID+" was not found.", e.tqvs)
		return nil
	}
	a, m, err := q.swAssetWithModel(tx, r)
	if err != nil {
		return err
	}
	if s := a.state(now); s != "ACTIVE" {
		e.result.failAll("ConflictingOperationException", "The asset is "+s+"; it must be ACTIVE.", e.tqvs)
		return nil
	}
	p, ok := m.property(e.property)
	if !ok {
		e.result.failAll("ResourceNotFoundException", "The property "+e.property+" was not found on the asset.", e.tqvs)
		return nil
	}
	var good []swPoint
	failed := false
	for _, item := range e.tqvs {
		point, code, message := swCheckValue(p, item.(map[string]any), now)
		if code != "" {
			e.result.add(code, message, point)
			failed = true
			continue
		}
		good = append(good, point)
	}
	if failed && !partial {
		// An invalid TQV fails the entire entry; report the others too.
		for _, point := range good {
			e.result.add("InvalidRequestException", "Another value of this entry is invalid, so the entry was not ingested.", point)
		}
		return nil
	}
	for _, point := range good {
		raw, _ := json.Marshal(point.Value)
		if _, err := tx.Exec("INSERT INTO aws_sitewise_values(asset,property,sec,nanos,quality,value) VALUES(?,?,?,?,?,?) ON CONFLICT(asset,property,sec,nanos,quality) DO UPDATE SET value=excluded.value",
			r.ARN, p.ID, point.Sec, point.Nanos, point.Quality, string(raw)); err != nil {
			return err
		}
		var same, total int
		if err := tx.QueryRow("SELECT count(*) FROM aws_sitewise_values WHERE asset=? AND property=? AND sec=? AND quality=?", r.ARN, p.ID, point.Sec, point.Quality).Scan(&same); err != nil {
			return err
		}
		if err := tx.QueryRow("SELECT count(*) FROM aws_sitewise_values WHERE asset=? AND property=?", r.ARN, p.ID).Scan(&total); err != nil {
			return err
		}
		if same > swMaxPerSecond || total > swMaxPointsStore {
			if _, err := tx.Exec("DELETE FROM aws_sitewise_values WHERE asset=? AND property=? AND sec=? AND nanos=? AND quality=? AND value=?", r.ARN, p.ID, point.Sec, point.Nanos, point.Quality, string(raw)); err != nil {
				return err
			}
			message := fmt.Sprintf("At most %d data points per second per quality are stored for an asset property.", swMaxPerSecond)
			if same <= swMaxPerSecond {
				message = fmt.Sprintf("The simulator stores at most %d data points per asset property.", swMaxPointsStore)
			}
			e.result.add("LimitExceededException", message, point)
		}
	}
	return nil
}

// swValueTarget resolves the asset and property of a query after authorizing
// the asset, inside one read transaction.
func (q *request) swValueTarget(tx *sql.Tx) (row, swProperty, error) {
	if _, ok := q.input["propertyAlias"]; ok {
		return row{}, swProperty{}, &fault{kind: "unsupported", code: "InvalidRequestException", message: "propertyAlias is not supported: the simulator sets no property aliases."}
	}
	assetID, _ := q.input["assetId"].(string)
	propertyID, _ := q.input["propertyId"].(string)
	if assetID == "" || propertyID == "" {
		return row{}, swProperty{}, swInvalid("Specify assetId and propertyId.")
	}
	r, found, err := q.swRow(tx, "asset", assetID)
	if err != nil {
		return row{}, swProperty{}, err
	}
	if !found {
		return row{}, swProperty{}, swNotFound("The asset %s was not found.", assetID)
	}
	a, m, err := q.swAssetWithModel(tx, r)
	if err != nil {
		return row{}, swProperty{}, err
	}
	if s := a.state(q.now()); s != "ACTIVE" {
		return row{}, swProperty{}, swInvalid("The asset is %s; only ACTIVE assets can be queried.", s)
	}
	p, ok := m.property(propertyID)
	if !ok {
		return row{}, swProperty{}, swNotFound("The property %s was not found on the asset.", propertyID)
	}
	return r, p, nil
}

func (q *request) swValueAuthorize() error {
	assetID, _ := q.input["assetId"].(string)
	propertyID, _ := q.input["propertyId"].(string)
	for member, id := range map[string]string{"assetId": assetID, "propertyId": propertyID} {
		if id != "" {
			if err := swCheckID(member, id); err != nil {
				return err
			}
		}
	}
	if assetID == "" {
		return nil
	}
	return q.authorize(q.swARN("asset", assetID))
}

func swPoints(tx *sql.Tx, asset, property string) ([]swPoint, error) {
	rows, err := tx.Query("SELECT sec, nanos, quality, value FROM aws_sitewise_values WHERE asset=? AND property=?", asset, property)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []swPoint
	for rows.Next() {
		var p swPoint
		var raw string
		if err := rows.Scan(&p.Sec, &p.Nanos, &p.Quality, &raw); err != nil {
			return nil, err
		}
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&p.Value); err != nil || len(p.Value) != 1 {
			return nil, fmt.Errorf("stored AWS IoT SiteWise data point is invalid")
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func swBefore(a, b swPoint) bool {
	if a.Sec != b.Sec {
		return a.Sec < b.Sec
	}
	if a.Nanos != b.Nanos {
		return a.Nanos < b.Nanos
	}
	return swQualityRank[a.Quality] < swQualityRank[b.Quality]
}

func swGetValue(q *request) (map[string]any, error) {
	if err := q.swValueAuthorize(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	err := q.swRead(func(tx *sql.Tx) error {
		r, p, err := q.swValueTarget(tx)
		if err != nil {
			return err
		}
		points, err := swPoints(tx, r.ARN, p.ID)
		if err != nil {
			return err
		}
		if len(points) == 0 {
			return nil
		}
		latest := points[0]
		for _, point := range points[1:] {
			if swBefore(latest, point) {
				latest = point
			}
		}
		out["propertyValue"] = latest.view()
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.swProject(out)
}

// swGetHistory returns the values in (startDate, endDate], optionally of
// one quality, in time order, paged by maxResults (at most 20000).
func swGetHistory(q *request) (map[string]any, error) {
	if err := q.swValueAuthorize(); err != nil {
		return nil, err
	}
	limit := swHistoryPage
	if n, ok := q.input["maxResults"].(int64); ok {
		if n > swHistoryMax {
			return nil, swInvalid("maxResults must be at most %d.", swHistoryMax)
		}
		limit = int(n)
	}
	descending := q.input["timeOrdering"] == "DESCENDING"
	start, hasStart := q.input["startDate"].(time.Time)
	end, hasEnd := q.input["endDate"].(time.Time)
	if hasStart && hasEnd && !start.Before(end) {
		return nil, swInvalid("startDate must be before endDate.")
	}
	quality := ""
	if qs, ok := q.input["qualities"].([]any); ok {
		quality, _ = qs[0].(string)
	}
	scope := fmt.Sprintf("%v|%v|%v|%v|%v|%v|%v", q.input["assetId"], q.input["propertyId"], start.UnixNano(), end.UnixNano(), hasStart, hasEnd, quality) + fmt.Sprint(descending)
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		// A position is an index into at most swMaxPointsStore stored values.
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid || after > swMaxPointsStore {
			return nil, swInvalid("The nextToken does not belong to this request.")
		}
	}
	out := map[string]any{}
	err := q.swRead(func(tx *sql.Tx) error {
		r, p, err := q.swValueTarget(tx)
		if err != nil {
			return err
		}
		points, err := swPoints(tx, r.ARN, p.ID)
		if err != nil {
			return err
		}
		selected := []swPoint{}
		for _, point := range points {
			at := time.Unix(point.Sec, point.Nanos)
			if hasStart && !at.After(start) || hasEnd && at.After(end) || quality != "" && point.Quality != quality {
				continue
			}
			selected = append(selected, point)
		}
		sort.Slice(selected, func(i, j int) bool {
			if descending {
				return swBefore(selected[j], selected[i])
			}
			return swBefore(selected[i], selected[j])
		})
		// The cursor is an index into the selection; one past its end (the
		// selection shrank since the token was issued) yields an empty page.
		// Comparing in int64 keeps the cursor from being narrowed.
		items := []any{}
		for i, point := range selected {
			if int64(i) < after {
				continue
			}
			if len(items) == limit {
				out["nextToken"] = pageToken(q.op.Name, q.region, scope, int64(i))
				break
			}
			items = append(items, point.view())
		}
		out["assetPropertyValueHistory"] = items
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.swProject(out)
}
