package catalog

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The Prometheus-compatible workspace APIs are not in the botocore model.
// They use the official paths under /workspaces/{workspaceId}/ and are
// signed for the aps service.
var ampDataPath = regexp.MustCompile(`^/workspaces/([^/]{1,64})/(api/v1/(?:remote_write|query|query_range|series|labels|label/[^/]+/values|metadata|rules|alerts)|alertmanager/api/v2/.*)$`)

// ampMaxEvaluations bounds how many past evaluations of one rule group are
// replayed on read.
const ampMaxEvaluations = 1440

func (e *Engine) ampBinding() *binding {
	for _, b := range e.bySigning["aps"] {
		if b.spec.Model == "amp" {
			return b
		}
	}
	return nil
}

// serveManagedPrometheus answers the workspace data plane: remote write,
// instant queries, rules and alerts. Other Prometheus-compatible paths
// answer 501.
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
	case "api/v1/query":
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
		out, err = e.ampQuery(w, r, arn)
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

func (e *Engine) ampQuery(w http.ResponseWriter, r *http.Request, arn string) (any, error) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		return nil, &ampError{http.StatusBadRequest, "bad_data", "The query parameters could not be read."}
	}
	for key, values := range r.Form {
		if key != "query" && key != "time" || len(values) != 1 {
			return nil, &ampError{http.StatusBadRequest, "bad_data", "The simulator accepts one query and an optional time."}
		}
	}
	text := r.Form.Get("query")
	if text == "" {
		return nil, &ampError{http.StatusBadRequest, "bad_data", "The query parameter is required."}
	}
	now := e.cfg.Now().UTC().Truncate(time.Millisecond).UnixMilli()
	at := now
	if raw, ok := r.Form["time"]; ok {
		var err error
		if at, err = ampParseTime(raw[0]); err != nil {
			return nil, &ampError{http.StatusBadRequest, "bad_data", "The time parameter must be Unix seconds or RFC 3339."}
		}
	}
	expr, err := ampParse(text)
	if err != nil {
		return nil, err
	}
	if _, err := ampWorkspaceRead(mskReader{r.Context(), e.store.db}, arn); err != nil {
		return nil, err
	}
	series, err := ampLoad(mskReader{r.Context(), e.store.db}, arn, at-ampLookback.Milliseconds(), at, now)
	if err != nil {
		return nil, err
	}
	selected, err := ampSelect(r.Context(), expr, series)
	if err != nil {
		return nil, err
	}
	value, err := ampEval(expr, selected, at)
	if err != nil {
		return nil, err
	}
	if value.scalar {
		return map[string]any{"status": "success", "data": map[string]any{"resultType": "scalar", "result": []any{ampSeconds(at), ampFormat(value.number)}}}, nil
	}
	ampSortVector(value.vector)
	result := make([]any, 0, len(value.vector))
	for _, s := range value.vector {
		result = append(result, map[string]any{"metric": ampLabelMap(s.labels), "value": []any{ampSeconds(at), ampFormat(s.value)}})
	}
	return map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": result}}, nil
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

// ampLoad reads the samples of a workspace in (from, to], skipping samples
// older than the retention period at the engine clock.
func ampLoad(db querier, workspace string, from, to, now int64) ([]ampStored, error) {
	from = max(from, now-ampRetention.Milliseconds()-1)
	rows, err := db.Query(`SELECT s.id, s.labels, p.ts_ms, p.bits FROM aws_amp_series s JOIN aws_amp_samples p ON p.series=s.id
		WHERE s.workspace=? AND p.ts_ms>? AND p.ts_ms<=? ORDER BY s.id, p.ts_ms`, workspace, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ampStored
	last := int64(-1)
	for rows.Next() {
		var id, ts, bits int64
		var labels string
		if err := rows.Scan(&id, &labels, &ts, &bits); err != nil {
			return nil, err
		}
		if id != last {
			parsed, err := ampDecodeLabels(labels)
			if err != nil {
				return nil, err
			}
			out = append(out, ampStored{labels: parsed})
			last = id
		}
		s := &out[len(out)-1]
		s.samples = append(s.samples, ampPoint{ts: ts, bits: uint64(bits)})
	}
	return out, rows.Err()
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

type ampAlert struct {
	labels      []ampLabel
	annotations map[string]string
	activeAt    int64
	value       float64
	firing      bool
}

// ampEvaluateAlert replays an alerting rule at each evaluation time and
// returns the alerts active at the last one.
func ampEvaluateAlert(ctx context.Context, expr ampExpr, rule ampRule, series []ampStored, times []int64) ([]ampAlert, error) {
	selected, err := ampSelect(ctx, expr, series)
	if err != nil {
		return nil, err
	}
	active := map[string]*ampAlert{}
	for _, t := range times {
		value, err := ampEval(expr, selected, t)
		if err != nil {
			return nil, err
		}
		if value.scalar {
			return nil, &ampError{422, "execution", "an alerting rule expression must return an instant vector"}
		}
		current := map[string]*ampAlert{}
		for _, s := range value.vector {
			set := map[string]string{}
			for _, l := range s.labels {
				if l.Name != "__name__" {
					set[l.Name] = l.Value
				}
			}
			for k, v := range rule.Labels {
				set[k] = v
			}
			set["alertname"] = rule.Alert
			labels := make([]ampLabel, 0, len(set))
			for k, v := range set {
				labels = append(labels, ampLabel{k, v})
			}
			sort.Slice(labels, func(i, j int) bool { return labels[i].Name < labels[j].Name })
			key := ampEncodeLabels(labels)
			if current[key] != nil {
				return nil, &ampError{422, "execution", "the result contains metrics with the same labelset after applying alert labels"}
			}
			alert := &ampAlert{labels: labels, annotations: rule.Annotations, activeAt: t, value: s.value}
			if previous := active[key]; previous != nil {
				alert.activeAt = previous.activeAt
			}
			current[key] = alert
		}
		active = current
	}
	var out []ampAlert
	for _, alert := range active {
		alert.firing = times[len(times)-1]-alert.activeAt >= rule.For.Milliseconds()
		out = append(out, *alert)
	}
	sort.Slice(out, func(i, j int) bool { return ampEncodeLabels(out[i].labels) < ampEncodeLabels(out[j].labels) })
	return out, nil
}

func ampTime(ms int64) string {
	if ms == math.MinInt64 {
		return "0001-01-01T00:00:00Z"
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

func ampStringMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

// ampRules evaluates every rule group of the workspace on read, against the
// engine clock, and answers the rules or alerts view.
func (e *Engine) ampRules(ctx context.Context, arn, region, id string, alertsOnly bool) (any, error) {
	if _, err := ampWorkspaceRead(mskReader{ctx, e.store.db}, arn); err != nil {
		return nil, err
	}
	namespaces, err := list(mskReader{ctx, e.store.db}, "amp", region, "ruleGroupsNamespace", id)
	if err != nil {
		return nil, err
	}
	now := e.cfg.Now().UTC().Truncate(time.Millisecond).UnixMilli()
	groups, alerts, warnings := []any{}, []any{}, []string{}
	for _, ns := range namespaces {
		// Every stored namespace has modifiedAt: the catalog generates it.
		loaded, ok := ampStoredTime(ns.Document["modifiedAt"])
		raw, _ := ns.Document["data"].(string)
		data, decodeErr := base64.StdEncoding.DecodeString(raw)
		parsed, err := ampParseRules(data)
		if !ok || decodeErr != nil || err != nil {
			reason := "the stored rules file is unreadable"
			if decodeErr == nil && err != nil {
				reason = err.Error()
			}
			warnings = append(warnings, "rule groups namespace "+ns.Name+" is not evaluated: "+reason)
			continue
		}
		for _, g := range parsed {
			step := g.Interval.Milliseconds()
			first := (loaded + step - 1) / step * step
			last := now / step * step
			var times []int64
			if last >= first {
				first = max(first, last-(ampMaxEvaluations-1)*step)
				for t := first; t <= last; t += step {
					times = append(times, t)
				}
			}
			var series []ampStored
			if len(times) > 0 {
				if series, err = ampLoad(mskReader{ctx, e.store.db}, arn, times[0]-ampLookback.Milliseconds(), last, now); err != nil {
					return nil, err
				}
			}
			evaluated := int64(math.MinInt64)
			if len(times) > 0 {
				evaluated = last
			}
			rules := []any{}
			for _, rule := range g.Rules {
				view := map[string]any{"name": rule.Record, "query": strings.TrimSpace(rule.Expr), "labels": ampStringMap(rule.Labels),
					"health": "unknown", "lastError": "", "evaluationTime": 0, "lastEvaluation": ampTime(math.MinInt64), "type": "recording"}
				if rule.Record != "" {
					view["lastError"] = "The simulator does not evaluate recording rules."
					rules = append(rules, view)
					continue
				}
				view["name"], view["type"], view["state"] = rule.Alert, "alerting", "inactive"
				view["duration"], view["keepFiringFor"] = rule.For.Seconds(), 0
				view["annotations"], view["alerts"] = ampStringMap(rule.Annotations), []any{}
				if len(times) == 0 {
					rules = append(rules, view)
					continue
				}
				view["lastEvaluation"] = ampTime(last)
				expr, err := ampParse(rule.Expr)
				var active []ampAlert
				if err == nil {
					active, err = ampEvaluateAlert(ctx, expr, rule, series, times)
				}
				if err != nil {
					var f *ampError
					if !errors.As(err, &f) {
						return nil, err
					}
					view["health"], view["lastError"] = "err", f.message
					rules = append(rules, view)
					continue
				}
				view["health"] = "ok"
				list := []any{}
				for _, a := range active {
					state := "pending"
					if a.firing {
						state, view["state"] = "firing", "firing"
					} else if view["state"] != "firing" {
						view["state"] = "pending"
					}
					item := map[string]any{"labels": ampLabelMap(a.labels), "annotations": ampStringMap(a.annotations), "state": state,
						"activeAt": ampTime(a.activeAt), "value": strconv.FormatFloat(a.value, 'e', -1, 64)}
					list = append(list, item)
					alerts = append(alerts, item)
				}
				view["alerts"] = list
				rules = append(rules, view)
			}
			groups = append(groups, map[string]any{"name": g.Name, "file": ns.Name, "rules": rules, "interval": g.Interval.Seconds(),
				"limit": 0, "evaluationTime": 0, "lastEvaluation": ampTime(evaluated)})
		}
	}
	out := map[string]any{"status": "success", "data": map[string]any{"groups": groups}}
	if alertsOnly {
		out["data"] = map[string]any{"alerts": alerts}
	}
	if len(warnings) > 0 {
		out["warnings"] = warnings
	}
	return out, nil
}
