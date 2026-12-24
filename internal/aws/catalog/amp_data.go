package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The Prometheus-compatible workspace APIs are not in the botocore model.
// They use the official paths under /workspaces/{workspaceId}/ and are
// signed for the aps service.
var ampDataPath = regexp.MustCompile(`^/workspaces/([^/]{1,64})/(api/v1/(?:remote_write|query|query_range|series|labels|label/[^/]+/values|metadata|rules|alerts)|alertmanager/api/v2/.*)$`)

const (
	// ampRangeSteps is the bound of Prometheus on the resolution of a range query.
	ampRangeSteps = 11_000
	// ampRangeTime is the documented quota of the time range of QueryMetrics.
	ampRangeTime = 95 * 24 * time.Hour
	// ampRangeWork bounds the ampWork of all steps of a range, about three
	// seconds of one core.
	ampRangeWork = 10_000_000
	// ampRangeBytes bounds the labels and points of the answer to a range query.
	ampRangeBytes = 4 << 20
)

func (e *Engine) ampBinding() *binding {
	for _, b := range e.bySigning["aps"] {
		if b.spec.Model == "amp" {
			return b
		}
	}
	return nil
}

// serveManagedPrometheus answers the workspace data plane: remote write,
// instant and range queries, rules and alerts. Other Prometheus-compatible
// paths answer 501.
func (e *Engine) serveManagedPrometheus(w http.ResponseWriter, r *http.Request) bool {
	if restService(r) != "aps" || r.Header.Get("X-Amz-Target") != "" {
		return false
	}
	match := ampDataPath.FindStringSubmatch(r.URL.Path)
	b := e.ampBinding()
	if match == nil || b == nil {
		return false
	}
	w.Header().Set("Cache-Control", "no-store")
	id, path := match[1], match[2]
	var action, method string
	switch path {
	case "api/v1/remote_write":
		action, method = "RemoteWrite", http.MethodPost
	case "api/v1/query", "api/v1/query_range":
		action, method = "QueryMetrics", http.MethodGet
	case "api/v1/rules":
		action, method = "ListRules", http.MethodGet
	case "api/v1/alerts":
		action, method = "ListAlerts", http.MethodGet
	default:
		ampWriteError(w, &ampError{http.StatusNotImplemented, "unavailable", "The simulator does not implement /" + path + "."})
		return true
	}
	if r.Method != method && !(action == "QueryMetrics" && r.Method == http.MethodPost) {
		w.Header().Set("Allow", method)
		ampWriteError(w, &ampError{http.StatusMethodNotAllowed, "bad_data", "Use " + method + " on this path."})
		return true
	}
	region, err := e.region(r, b)
	if err != nil {
		// The same refusals and statuses as the control plane: foreign
		// credentials are denied, a session token or Region is invalid.
		var f *fault
		if errors.As(err, &f) && f.kind == "denied" {
			ampWriteError(w, &ampError{http.StatusForbidden, "AccessDeniedException", f.message})
		} else {
			ampWriteError(w, &ampError{http.StatusBadRequest, "bad_data", err.Error()})
		}
		return true
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	arn := "arn:aws:aps:" + region + ":" + e.cfg.Account + ":workspace/" + id
	decision, err := e.cfg.Authorize(r.Context(), principal, "aps:"+action, arn)
	if err != nil {
		ampWriteError(w, err)
		return true
	}
	w.Header().Set("X-Simulator-IAM-Decision", decision)
	if decision != "allowed" {
		ampWriteError(w, &ampError{http.StatusForbidden, "AccessDeniedException", "IAM evaluation: " + decision})
		return true
	}
	var out any
	switch action {
	case "RemoteWrite":
		err = e.ampRemoteWrite(w, r, arn)
		if err == nil {
			w.WriteHeader(http.StatusOK)
			return true
		}
	case "QueryMetrics":
		out, err = e.ampQuery(w, r, arn, region, id, path == "api/v1/query_range")
	default:
		if err = ampNoParameters(r); err == nil {
			out, err = e.ampRules(r.Context(), arn, region, id, action == "ListAlerts")
		}
	}
	if err != nil {
		ampWriteError(w, err)
		return true
	}
	ampWriteJSON(w, http.StatusOK, out)
	return true
}

func ampWriteJSON(w http.ResponseWriter, status int, value any) {
	data, _ := json.Marshal(value)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func ampWriteError(w http.ResponseWriter, err error) {
	var f *ampError
	if !errors.As(err, &f) {
		f = &ampError{http.StatusInternalServerError, "internal", "The local Managed Service for Prometheus operation could not be completed."}
	}
	switch f.kind {
	case "AccessDeniedException":
		w.Header().Set("X-Amzn-ErrorType", f.kind)
		ampWriteJSON(w, f.status, map[string]any{"message": f.message})
		return
	case "not_found":
		w.Header().Set("X-Amzn-ErrorType", "ResourceNotFoundException")
	}
	ampWriteJSON(w, f.status, map[string]any{"status": "error", "errorType": f.kind, "error": f.message})
}

func ampNoParameters(r *http.Request) error {
	if r.URL.RawQuery != "" {
		return &ampError{http.StatusBadRequest, "bad_data", "The simulator accepts no parameters on this path."}
	}
	return nil
}

func (e *Engine) ampRemoteWrite(w http.ResponseWriter, r *http.Request, arn string) error {
	if err := ampNoParameters(r); err != nil {
		return err
	}
	if !strings.EqualFold(r.Header.Get("Content-Encoding"), "snappy") {
		return &ampError{http.StatusUnsupportedMediaType, "bad_data", "Remote write bodies must use Content-Encoding: snappy."}
	}
	if media := r.Header.Get("Content-Type"); media != "application/x-protobuf" {
		return &ampError{http.StatusUnsupportedMediaType, "bad_data", "Remote write bodies must be application/x-protobuf (remote write 1.0)."}
	}
	if v := r.Header.Get("X-Prometheus-Remote-Write-Version"); v != "" && !strings.HasPrefix(v, "0.1.") {
		return &ampError{http.StatusBadRequest, "bad_data", "Only remote write version 0.1.0 is accepted."}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, ampRequestBytes))
	if err != nil {
		return &ampError{http.StatusRequestEntityTooLarge, "bad_data", "The request exceeds 1 MiB."}
	}
	decoded, err := ampSnappy(body)
	if err != nil {
		return &ampError{http.StatusBadRequest, "bad_data", err.Error()}
	}
	series, err := ampDecodeWrite(decoded)
	if err != nil {
		return &ampError{http.StatusBadRequest, "bad_data", err.Error()}
	}
	return e.ampIngest(r.Context(), arn, series)
}

// ampParseTime reads a Prometheus time parameter: Unix seconds or RFC 3339.
func ampParseTime(text string) (int64, error) {
	if seconds, err := strconv.ParseFloat(text, 64); err == nil {
		if math.IsNaN(seconds) || math.IsInf(seconds, 0) || math.Abs(seconds) > 1e12 {
			return 0, errors.New("out of range")
		}
		return int64(math.Round(seconds * 1000)), nil
	}
	t, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return 0, err
	}
	return t.UnixMilli(), nil
}

func ampSeconds(ms int64) json.Number {
	return json.Number(strconv.FormatFloat(float64(ms)/1000, 'f', -1, 64))
}

// ampQuery answers query and query_range. Both read the samples of the
// workspace after its rule groups have been evaluated up to the engine clock.
func (e *Engine) ampQuery(w http.ResponseWriter, r *http.Request, arn, region, id string, ranged bool) (any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		return nil, &ampError{http.StatusBadRequest, "bad_data", "The query parameters could not be read."}
	}
	accepted, usage := []string{"query", "time"}, "The simulator accepts one query and an optional time."
	if ranged {
		accepted, usage = []string{"query", "start", "end", "step"}, "The simulator accepts one query, start, end and step."
	}
	for key, values := range r.Form {
		if !slices.Contains(accepted, key) || len(values) != 1 {
			return nil, &ampError{http.StatusBadRequest, "bad_data", usage}
		}
	}
	text := r.Form.Get("query")
	if text == "" {
		return nil, &ampError{http.StatusBadRequest, "bad_data", "The query parameter is required."}
	}
	now := e.cfg.Now().UTC().Truncate(time.Millisecond).UnixMilli()
	start, end, step := now, now, int64(1)
	var err error
	if ranged {
		start, end, step, err = ampRangeOf(r.Form)
	} else if raw, ok := r.Form["time"]; ok {
		if start, err = ampParseTime(raw[0]); err != nil {
			err = &ampError{http.StatusBadRequest, "bad_data", "The time parameter must be Unix seconds or RFC 3339."}
		}
		end = start
	}
	if err != nil {
		return nil, err
	}
	expr, err := ampParse(text)
	if err != nil {
		return nil, err
	}
	if _, err := ampWorkspaceRead(mskReader{r.Context(), e.store.db}, arn); err != nil {
		return nil, err
	}
	if _, _, err := e.ampEvaluate(r.Context(), arn, region, id); err != nil {
		return nil, err
	}
	series, err := ampLoad(mskReader{r.Context(), e.store.db}, arn, start-ampLookback.Milliseconds(), end, now)
	if err != nil {
		return nil, err
	}
	if ranged {
		lines, err := ampRange(r.Context(), expr, series, start, end, step, math.MaxInt)
		if err != nil {
			return nil, err
		}
		return map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": lines}}, nil
	}
	selected, err := ampSelect(r.Context(), expr, series)
	if err != nil {
		return nil, err
	}
	value, err := ampEval(expr, selected, end)
	if err != nil {
		return nil, err
	}
	if value.scalar {
		return map[string]any{"status": "success", "data": map[string]any{"resultType": "scalar", "result": []any{ampSeconds(end), ampFormat(value.number)}}}, nil
	}
	ampSortVector(value.vector)
	result := make([]any, 0, len(value.vector))
	for _, s := range value.vector {
		result = append(result, map[string]any{"metric": ampLabelMap(s.labels), "value": []any{ampSeconds(end), ampFormat(s.value)}})
	}
	return map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}}, nil
}

// ampRangeOf reads the time range of query_range in milliseconds.
func ampRangeOf(in url.Values) (start, end, step int64, err error) {
	refuse := func(message string) (int64, int64, int64, error) {
		return 0, 0, 0, &ampError{http.StatusBadRequest, "bad_data", message}
	}
	start, startErr := ampParseTime(in.Get("start"))
	end, endErr := ampParseTime(in.Get("end"))
	if startErr != nil || endErr != nil {
		return refuse("The start and end parameters are required and must be Unix seconds or RFC 3339.")
	}
	if end < start {
		return refuse("end timestamp must not be before start time")
	}
	if seconds, err := strconv.ParseFloat(in.Get("step"), 64); err == nil {
		if math.IsNaN(seconds) || math.Abs(seconds) > 1e12 {
			return refuse("The step parameter is out of range.")
		}
		step = int64(seconds * 1000)
	} else if width, err := ampDuration(in.Get("step")); err == nil {
		step = width.Milliseconds()
	} else {
		return refuse("The step parameter is required and must be a duration or seconds.")
	}
	switch {
	case step < 1:
		return refuse("zero or negative query resolution step widths are not accepted. Try a positive integer")
	case (end-start)/step > ampRangeSteps:
		return refuse("exceeded maximum resolution of 11,000 points per timeseries. Try decreasing the query resolution (?step=XX)")
	case end-start > ampRangeTime.Milliseconds():
		return refuse("the query time range exceeds the limit of 95 days")
	}
	return start, end, step, nil
}

// ampLine is one series of a range query. Points holds [Unix seconds, value];
// a step at which the query does not return the series has no point.
type ampLine struct {
	Labels map[string]string `json:"metric"`
	Points [][2]any          `json:"values"`
	key    string
}

// ampRange evaluates expr at every step of [start, end] and joins the results
// that share a label set. It refuses more than limit series, and work or an
// answer over the bounds of a range before it is done or built.
func ampRange(ctx context.Context, expr ampExpr, series []ampStored, start, end, step int64, limit int) ([]*ampLine, error) {
	selected, err := ampSelect(ctx, expr, series)
	if err != nil {
		return nil, err
	}
	if work, _, _ := ampWork(expr, selected); work > ampRangeWork/int((end-start)/step+1) {
		return nil, &ampError{http.StatusUnprocessableEntity, "execution", "evaluating it over this many series and points is more work than the simulator does for one request; use fewer points or operators, or narrower matchers"}
	}
	lines, index, size := []*ampLine{}, map[string]*ampLine{}, 0
	for at := start; at <= end; at += step {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value, err := ampEval(expr, selected, at)
		if err != nil {
			return nil, err
		}
		for _, sample := range value.samples() {
			key := ampEncodeLabels(sample.labels)
			line := index[key]
			if line == nil {
				if len(lines) == limit {
					return nil, &ampError{http.StatusUnprocessableEntity, "execution", fmt.Sprintf("the result has more than %d series; aggregate it or use narrower matchers", limit)}
				}
				line = &ampLine{Labels: ampLabelMap(sample.labels), key: key}
				lines, index[key] = append(lines, line), line
				size += len(`{"metric":,"values":[]},`) + len(key)
			}
			seconds, text := ampSeconds(at), ampFormat(sample.value)
			if size += len(`[,""],`) + len(seconds) + len(text); size > ampRangeBytes {
				return nil, &ampError{http.StatusUnprocessableEntity, "execution", fmt.Sprintf("the result exceeds the simulator's bound of %d bytes; use fewer points, or aggregate it", ampRangeBytes)}
			}
			line.Points = append(line.Points, [2]any{seconds, text})
		}
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].key < lines[j].key })
	return lines, nil
}

func ampLabelMap(labels []ampLabel) map[string]string {
	out := make(map[string]string, len(labels))
	for _, l := range labels {
		out[l.Name] = l.Value
	}
	return out
}

func ampWorkspaceRead(db querier, arn string) (row, error) {
	r, err := findARN(db, "amp", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && r.Kind != "workspace" {
		return row{}, &ampError{http.StatusNotFound, "not_found", "The workspace does not exist."}
	}
	return r, err
}

// ampLoad reads the samples of a workspace in (from, to], those written to it
// and those its recording rules made, skipping samples older than the retention
// period at the engine clock.
func ampLoad(db querier, workspace string, from, to, now int64) ([]ampStored, error) {
	from = max(from, now-ampRetention.Milliseconds()-1)
	var out []ampStored
	index := map[string]int{}
	for _, recorded := range []bool{false, true} {
		err := ampRead(db, recorded, workspace, from, to, func(key string, point ampPoint) error {
			i, known := index[key]
			if !known {
				labels, err := ampDecodeLabels(key)
				if err != nil {
					return err
				}
				i = len(out)
				index[key] = i
				out = append(out, ampStored{key: key, labels: labels})
			}
			if recorded {
				out[i].recorded = append(out[i].recorded, point)
			} else {
				out[i].samples = append(out[i].samples, point)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ampRead gives add the written or the recorded samples in (from, to], in time
// order within each series.
func ampRead(db querier, recorded bool, workspace string, from, to int64, add func(key string, point ampPoint) error) error {
	tables := "aws_amp"
	if recorded {
		tables = "aws_amp_recorded"
	}
	rows, err := db.Query(`SELECT s.labels, p.ts_ms, p.bits FROM `+tables+`_series s JOIN `+tables+`_samples p ON p.series=s.id
		WHERE s.workspace=? AND p.ts_ms>? AND p.ts_ms<=? ORDER BY s.id, p.ts_ms`, workspace, from, to)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var ts, bits int64
		if err := rows.Scan(&key, &ts, &bits); err != nil {
			return err
		}
		if err := add(key, ampPoint{ts: ts, bits: uint64(bits)}); err != nil {
			return err
		}
	}
	return rows.Err()
}

func ampDecodeLabels(text string) ([]ampLabel, error) {
	var m map[string]string
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		return nil, errors.New("invalid stored series labels")
	}
	out := make([]ampLabel, 0, len(m))
	for k, v := range m {
		out = append(out, ampLabel{k, v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ampStoredTime reads a timestamp member of a stored catalog document, which
// the catalog writes as RFC 3339 text.
func ampStoredTime(value any) (int64, bool) {
	text, ok := value.(string)
	t, err := time.Parse(time.RFC3339Nano, text)
	return t.UnixMilli(), ok && err == nil
}
