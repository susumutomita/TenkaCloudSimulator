package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// AWS IoT Device Defender Detect. No device sends metrics here, so the team's
// operator reports them for one registered thing. Every reported value is one
// datapoint, already aggregated over the durationSeconds of the behaviors
// that use the metric, and is judged at once.

// IoTMetricReport is one report of a synthetic device: values by metric name,
// in the official MetricValue shape.
type IoTMetricReport struct {
	Region    string                     `json:"region"`
	ThingName string                     `json:"thingName"`
	Metrics   map[string]json.RawMessage `json:"metrics"`
}

// IoTBehaviorResult tells what one report did to one behavior of a security
// profile that covers the thing: NORMAL, BREACHING or NOT_EVALUATED, for the
// reason given. ViolationID names the violation active after the report.
type IoTBehaviorResult struct {
	SecurityProfileName string `json:"securityProfileName"`
	BehaviorName        string `json:"behaviorName"`
	Result              string `json:"result"`
	Reason              string `json:"reason,omitempty"`
	ViolationID         string `json:"violationId,omitempty"`
}

// IoTMetricResult lists every behavior that covers the thing, and the
// reported metrics no behavior uses.
type IoTMetricResult struct {
	Behaviors     []IoTBehaviorResult `json:"behaviors"`
	UnusedMetrics []string            `json:"unusedMetrics"`
}

// iotCoverage is one behavior covering a thing through one target, with the
// alarm state it left. A state of an earlier definition of the behavior does
// not count, so a changed behavior starts anew.
type iotCoverage struct {
	profile, name, target, definition string
	group                             sql.NullString
	breaches, clears                  int64
	violation                         string
	started                           int64
}

const iotCoverageQuery = `SELECT t.profile,p.name,t.target,m.group_id,b.value,
 coalesce(s.breaches,0),coalesce(s.clears,0),coalesce(s.violation,''),coalesce(s.started,0)
 FROM aws_iot_profile_targets t
 JOIN aws_catalog_resources p ON p.arn=t.profile
 JOIN json_each(p.document,'$.behaviors') b
 LEFT JOIN aws_catalog_resources g ON g.arn=t.thing_group
 LEFT JOIN aws_iot_group_members m ON m.region=t.region AND m.group_id=g.id AND m.thing_id=?
 LEFT JOIN aws_iot_behavior_states s ON s.profile=t.profile AND s.thing=? AND s.definition=b.value
 WHERE t.region=? AND (t.thing_group IS NULL OR m.thing_id IS NOT NULL) ORDER BY t.seq,b.key`

// IoTReportDeviceMetrics judges a report against the behaviors of every
// security profile that covers the thing and moves their alarms. It is the
// operator's control and no AWS API.
func (e *Engine) IoTReportDeviceMetrics(ctx context.Context, report IoTMetricReport) (IoTMetricResult, error) {
	out := IoTMetricResult{Behaviors: []IoTBehaviorResult{}, UnusedMetrics: []string{}}
	if !slices.Contains(e.cfg.Regions, report.Region) {
		return out, controlRefusal(http.StatusBadRequest, "Region %q is not served.", report.Region)
	}
	if len(report.Metrics) == 0 {
		return out, controlRefusal(http.StatusBadRequest, "metrics must report at least one metric.")
	}
	values := map[string]map[string]any{}
	for name, raw := range report.Metrics {
		value, err := e.iotMetricValue(name, raw)
		if err != nil {
			return out, controlRefusal(http.StatusBadRequest, "%s", err)
		}
		values[name] = value
	}
	q := &request{e: e, region: report.Region, ctx: ctx}
	tx, err := q.beginMutation()
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	thing, err := iotRow(q, tx, q.iotNamedARN("thing", report.ThingName), "thing")
	if err != nil {
		if f := (*fault)(nil); errors.As(err, &f) {
			return out, controlRefusal(http.StatusNotFound, "%s", err)
		}
		return out, err
	}
	covering, err := q.iotCovering(tx, thing)
	if err != nil {
		return out, err
	}
	unused := maps.Clone(values)
	for _, c := range covering {
		behavior, err := decodeJSONObject([]byte(c.definition))
		if err != nil {
			return out, err
		}
		metric := dataText(behavior["metric"])
		value, reported := values[metric]
		delete(unused, metric)
		result := IoTBehaviorResult{SecurityProfileName: c.name, BehaviorName: dataText(behavior["name"]), ViolationID: c.violation}
		normal, reason := false, fmt.Sprintf("the report has no metric %q", metric)
		if reported {
			normal, reason = iotNormal(behavior, value)
		}
		switch {
		case reason != "":
			result.Result, result.Reason = "NOT_EVALUATED", reason
		case normal:
			result.Result = "NORMAL"
		default:
			result.Result = "BREACHING"
		}
		if reason == "" {
			criteria, _ := behavior["criteria"].(map[string]any)
			if result.ViolationID, err = q.iotDatapoint(tx, c, thing, result.BehaviorName, criteria, normal, value); err != nil {
				return out, err
			}
		}
		out.Behaviors = append(out.Behaviors, result)
	}
	out.UnusedMetrics = append(out.UnusedMetrics, slices.Sorted(maps.Keys(unused))...)
	if _, err := tx.Exec(`DELETE FROM aws_iot_violation_events WHERE region=? AND (at<? OR seq<=
		(SELECT seq FROM aws_iot_violation_events WHERE region=? ORDER BY seq DESC LIMIT 1 OFFSET ?))`, q.region, q.iotEventCutoff(), q.region, iotMaxEvents); err != nil {
		return out, err
	}
	return out, q.commitMutation(tx)
}

// iotMetricValue checks a reported value against the official MetricValue
// shape and returns it as a stored document holds it.
func (e *Engine) iotMetricValue(name string, raw json.RawMessage) (map[string]any, error) {
	object, err := decodeJSONObject(raw)
	if err != nil {
		return nil, fmt.Errorf("metrics.%s must be an object", name)
	}
	for _, b := range e.bindings {
		if b.spec.Model != "iot" {
			continue
		}
		decoded, err := (&decoder{model: b.model}).decode("MetricValue", object, "metrics."+name, 0)
		if err != nil {
			return nil, err
		}
		value := decoded.(map[string]any)
		if len(value) != 1 {
			return nil, fmt.Errorf("metrics.%s must have exactly one of count, number, numbers, strings, cidrs and ports", name)
		}
		for _, item := range iotItems(value, "cidrs") {
			if _, err := iotPrefix(item); err != nil {
				return nil, fmt.Errorf("metrics.%s: %s", name, err)
			}
		}
		text, err := json.Marshal(value)
		if err != nil {
			return nil, err
		}
		return decodeJSONObject(text)
	}
	return nil, errors.New("the simulator does not serve AWS IoT")
}

// iotCovering lists the behaviors that apply to a thing. A profile that
// covers it through several targets counts once, by its first attachment.
func (q *request) iotCovering(tx *sql.Tx, thing row) ([]iotCoverage, error) {
	rows, err := tx.Query(iotCoverageQuery, thing.ID, thing.ARN, q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	first := map[string]string{}
	var out []iotCoverage
	for rows.Next() {
		var c iotCoverage
		if err := rows.Scan(&c.profile, &c.name, &c.target, &c.group, &c.definition, &c.breaches, &c.clears, &c.violation, &c.started); err != nil {
			return nil, err
		}
		if target, seen := first[c.profile]; seen && target != c.target {
			continue
		}
		first[c.profile] = c.target
		out = append(out, c)
	}
	return out, rows.Err()
}

// iotDatapoint counts one datapoint. As many consecutive abnormal ones as
// consecutiveDatapointsToAlarm raise a violation, as many consecutive normal
// ones as consecutiveDatapointsToClear end it; both default to one.
func (q *request) iotDatapoint(tx *sql.Tx, c iotCoverage, thing row, behavior string, criteria map[string]any, normal bool, value map[string]any) (string, error) {
	now := q.now().UnixMilli()
	text, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	event := func(kind string) error {
		_, err := tx.Exec("INSERT INTO aws_iot_violation_events(region,id,kind,thing,profile,definition,value,at) VALUES(?,?,?,?,?,?,?,?)", q.region, c.violation, kind, thing.ARN, c.profile, c.definition, string(text), now)
		return err
	}
	needed := func(member string) int64 {
		if n, ok := iotNumber(criteria, member); ok {
			return int64(n)
		}
		return 1
	}
	if normal {
		c.breaches, c.clears = 0, c.clears+1
		if c.violation != "" && c.clears >= needed("consecutiveDatapointsToClear") {
			if err := event("alarm-cleared"); err != nil {
				return "", err
			}
			c.violation = ""
		}
	} else {
		c.breaches, c.clears = c.breaches+1, 0
		if c.violation == "" && c.breaches >= needed("consecutiveDatapointsToAlarm") {
			if c.violation, err = iotGeneration(); err != nil {
				return "", err
			}
			c.started = now
			if err := event("in-alarm"); err != nil {
				return "", err
			}
		}
	}
	// last and value describe the last abnormal datapoint.
	_, err = tx.Exec(`INSERT INTO aws_iot_behavior_states(region,profile,target,thing,group_id,thing_id,behavior,definition,breaches,clears,violation,started,last,value)
		VALUES(?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14) ON CONFLICT(profile,behavior,thing) DO UPDATE SET
		target=?3,group_id=?5,definition=?8,breaches=?9,clears=?10,violation=?11,started=?12,
		last=CASE WHEN ?9>0 THEN ?13 ELSE last END,value=CASE WHEN ?9>0 THEN ?14 ELSE value END`,
		q.region, c.profile, c.target, thing.ARN, c.group, thing.ID, behavior, c.definition, c.breaches, c.clears, c.violation, c.started, now, string(text))
	return c.violation, err
}

// ---- Criteria ----

// iotComparisons and iotMemberships are the official comparison operators.
// Criteria describe what is normal: a value that does not satisfy them
// breaches the behavior.
var iotComparisons = map[string]func(value, limit float64) bool{
	"less-than":           func(v, l float64) bool { return v < l },
	"less-than-equals":    func(v, l float64) bool { return v <= l },
	"greater-than":        func(v, l float64) bool { return v > l },
	"greater-than-equals": func(v, l float64) bool { return v >= l },
}

var iotMemberships = map[string]struct {
	members []string
	within  bool
}{
	"in-cidr-set": {[]string{"cidrs"}, true}, "not-in-cidr-set": {[]string{"cidrs"}, false},
	"in-port-set": {[]string{"ports"}, true}, "not-in-port-set": {[]string{"ports"}, false},
	"in-set": {[]string{"strings", "numbers"}, true}, "not-in-set": {[]string{"strings", "numbers"}, false},
}

// iotNormal reports whether a value satisfies the criteria of a behavior, or
// why the simulator cannot tell.
func iotNormal(behavior, value map[string]any) (normal bool, reason string) {
	criteria, _ := behavior["criteria"].(map[string]any)
	expected, _ := criteria["value"].(map[string]any)
	operator := dataText(criteria["comparisonOperator"])
	switch {
	case behavior["metricDimension"] != nil:
		return false, "metric dimensions are not evaluated"
	case criteria["statisticalThreshold"] != nil:
		return false, "statistical thresholds are not evaluated"
	case criteria["mlDetectionConfig"] != nil:
		return false, "machine learning is not evaluated"
	}
	if compare, ok := iotComparisons[operator]; ok {
		limit, limited := iotNumber(expected, "count", "number")
		number, reported := iotNumber(value, "count", "number")
		if !limited || !reported {
			return false, operator + " needs a count or number in the criteria and in the report"
		}
		return compare(number, limit), ""
	}
	set, ok := iotMemberships[operator]
	if !ok {
		return false, "the behavior has no criteria to compare with"
	}
	for _, member := range set.members {
		if expected[member] == nil || value[member] == nil {
			continue
		}
		for _, item := range iotItems(value, member) {
			found, err := iotAmong(member, item, iotItems(expected, member), set.within)
			if err != nil {
				return false, err.Error()
			}
			if found != set.within {
				return false, ""
			}
		}
		return true, ""
	}
	return false, operator + " needs " + strings.Join(set.members, " or ") + " in the criteria and in the report"
}

// iotAmong looks for an item in a set. An address range counts as inside when
// one listed range contains all of it, and as not outside when it overlaps one.
func iotAmong(member string, item any, set []any, within bool) (bool, error) {
	if member != "cidrs" {
		return slices.ContainsFunc(set, func(other any) bool { return iotSame(item, other) }), nil
	}
	reported, err := iotPrefix(item)
	if err != nil {
		return false, err
	}
	found := false
	for _, other := range set {
		listed, err := iotPrefix(other)
		if err != nil {
			return false, err
		}
		found = found || listed.Overlaps(reported) && (!within || listed.Bits() <= reported.Bits())
	}
	return found, nil
}

// iotSame compares two strings, or two numbers by their value.
func iotSame(a, b any) bool {
	x, numeric := iotNumber(map[string]any{"": a}, "")
	y, other := iotNumber(map[string]any{"": b}, "")
	return numeric == other && (numeric && x == y || !numeric && a == b)
}

func iotNumber(value map[string]any, members ...string) (float64, bool) {
	for _, member := range members {
		if n, ok := value[member].(json.Number); ok {
			f, err := n.Float64()
			return f, err == nil
		}
	}
	return 0, false
}

func iotItems(value map[string]any, member string) []any {
	items, _ := value[member].([]any)
	return items
}

// iotPrefix reads a CIDR block or a single IP address.
func iotPrefix(value any) (netip.Prefix, error) {
	text := dataText(value)
	if prefix, err := netip.ParsePrefix(text); err == nil {
		return prefix.Masked(), nil
	}
	address, err := netip.ParseAddr(text)
	if err != nil || address.Zone() != "" {
		return netip.Prefix{}, fmt.Errorf("%q is not a CIDR block or IP address", text)
	}
	return netip.PrefixFrom(address, address.BitLen()), nil
}

// ---- Violations ----

func (q *request) iotEventCutoff() int64 { return q.now().Add(-iotEventRetention).UnixMilli() }

// iotListViolations serves both violation lists, newest first; the output
// shape of the operation picks the members it has. A violation is active
// while the behavior that raised it is unchanged in its security profile.
func iotListViolations(q *request) (map[string]any, error) {
	active := q.op.Name == "ListActiveViolations"
	where, args, named := "", []any{q.region}, false
	for _, filter := range []struct{ member, kind, column string }{{"securityProfileName", "securityprofile", "v.profile"}, {"thingName", "thing", "v.thing"}} {
		name, sent := q.input[filter.member].(string)
		if !sent {
			continue
		}
		arn := q.iotNamedARN(filter.kind, name)
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
		if active { // ListViolationEvents models no missing resource
			if err := iotRegistered(q.e.store.db, arn); err != nil {
				return nil, err
			}
		}
		where, args, named = where+" AND "+filter.column+"=?", append(args, arn), true
	}
	if !named {
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
	}
	query, member := "", "activeViolations"
	if active {
		query = `SELECT v.seq,v.violation,'',v.thing,v.profile,v.definition,v.value,v.last,v.started FROM aws_iot_behavior_states v
			JOIN aws_catalog_resources p ON p.arn=v.profile WHERE v.region=? AND v.violation<>''
			AND v.definition IN (SELECT value FROM json_each(p.document,'$.behaviors'))`
	} else {
		start, end, err := q.iotPeriod()
		if err != nil {
			return nil, err
		}
		member = "violationEvents"
		query = "SELECT v.seq,v.id,v.kind,v.thing,v.profile,v.definition,v.value,v.at,v.at FROM aws_iot_violation_events v WHERE v.region=?"
		where, args = where+" AND v.at BETWEEN ? AND ?", append(args, max(start, q.iotEventCutoff()), end)
	}
	if suppressed, sent := q.input["listSuppressedAlerts"].(bool); sent {
		where, args = where+" AND coalesce(json_extract(v.definition,'$.suppressAlerts'),0)=?", append(args, suppressed)
	}
	if !q.iotOnly("behaviorCriteriaType", "STATIC") || !q.iotOnly("verificationState", "UNKNOWN") {
		where += " AND 0" // nothing else is evaluated, and no state can be set
	}
	items, err := iotViolations(q.e.store.db, query+where+" ORDER BY v.seq DESC", args...)
	if err != nil {
		return nil, err
	}
	return q.iotListed(items, fingerprint(q.input, "nextToken", "maxResults"), false, member)
}

func iotViolations(db querier, query string, args ...any) ([]iotItem, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []iotItem
	for rows.Next() {
		var seq, at, started int64
		var id, kind, thing, profile, definition, value string
		if err := rows.Scan(&seq, &id, &kind, &thing, &profile, &definition, &value, &at, &started); err != nil {
			return nil, err
		}
		behavior, err := decodeJSONObject([]byte(definition))
		if err != nil {
			return nil, err
		}
		metric, err := decodeJSONObject([]byte(value))
		if err != nil {
			return nil, err
		}
		_, _, _, thingName, _ := iotTarget(thing)
		items = append(items, iotItem{seq, map[string]any{"violationId": id, "thingName": thingName, "securityProfileName": profile[strings.LastIndex(profile, "/")+1:],
			"behavior": behavior, "verificationState": "UNKNOWN",
			"lastViolationValue": metric, "lastViolationTime": iotMillis(at), "violationStartTime": iotMillis(started),
			"metricValue": metric, "violationEventType": kind, "violationEventTime": iotMillis(at)}})
	}
	return items, rows.Err()
}
