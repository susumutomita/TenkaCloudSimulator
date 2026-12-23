package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Rule groups are evaluated when a request reads the workspace, once for every
// multiple of their interval since the last evaluation. The results are stored
// like the ones of a ruler that runs all the time: the samples of recording
// rules, and for each group when it was evaluated, the error of each rule and
// the series it returned.
const (
	// ampMaxEvaluations bounds how many missed evaluations of one group are
	// made up for.
	ampMaxEvaluations = 1440
	// ampRulesPerWorkspace is the documented quota of rules per workspace.
	ampRulesPerWorkspace = 2000
	// ampSampleWork is the work of naming and storing one series a rule returns,
	// without its labels, and what an evaluation without series counts as.
	ampSampleWork = 32
	// ampLiveBytes bounds the stored state of the rules of a team.
	ampLiveBytes = 8 << 20
)

// ampRuleWork bounds the work of one request twice, in the units of ampWork: for
// the missed evaluations of all groups, and for the newest of each. It is a
// variable so tests can exercise it.
var ampRuleWork = 10_000_000

// Bounds of the recorded samples of a team, apart from those of written ones.
// The oldest recorded samples make room for new ones; a rule that needs more
// series fails. They are variables so tests can exercise them.
var (
	ampRecordedSeries  = 2_000
	ampRecordedSamples = 50_000
	ampRecordedLabels  = 1 << 20
)

// ampLive is a series a rule returned at its last evaluation: since when it has
// done so at every evaluation, and its value.
type ampLive struct {
	Since int64  `json:"since"`
	Bits  uint64 `json:"bits"`
}

// ampRuleState is what a rule left at its last evaluation. An evaluation that
// fails sets Error and keeps the series of the last one that did not. For an
// alerting rule they are its active alerts; for a recording rule, the ones that
// get a staleness marker when the rule stops returning them. At is the time of
// that evaluation: a later one that failed does not show that an alert went on.
type ampRuleState struct {
	Error string             `json:"error,omitempty"`
	At    int64              `json:"at,omitempty"`
	Live  map[string]ampLive `json:"live,omitempty"`
}

func (s ampRuleState) size() int {
	size := 0
	for key := range s.Live {
		size += ampLiveSize(key)
	}
	return size
}

// fail keeps the reason of a failed evaluation, which may repeat what the rules
// file or a sample says.
func (s *ampRuleState) fail(reason string) {
	s.Error = strings.ToValidUTF8(clip(reason), "")
}

// ampLiveSize is more than one entry of Live takes in the stored state, where
// every quotation mark of the labels is escaped.
func ampLiveSize(key string) int { return 2*len(key) + 64 }

// ampRun is a rule on its way through the due evaluations.
type ampRun struct {
	ampRule
	state    ampRuleState
	sets     map[string]string // the labels the rule gives every series it returns
	expr     ampExpr
	selected ampSelected
	broken   error // why no evaluation of this request can succeed
}

type ampGroup struct {
	name, file, namespace string
	version               string // of the rules file
	interval              int64
	rules                 []*ampRun
	evaluated             int64 // the last evaluation, or math.MinInt64
	next, last            int64 // the evaluations that are due
	overQuota             bool
}

func (g *ampGroup) done(at int64) { g.evaluated, g.next = at, at+g.interval }

// skipTo leaves out the evaluations before at, and with them the alerts of the
// group. It returns how much smaller the state of its rules is.
func (g *ampGroup) skipTo(at int64) (freed int) {
	g.next = at
	for _, r := range g.rules {
		freed += r.endAlerts()
	}
	return freed
}

// endAlerts ends the alerts of a rule when an evaluation is left out, because
// nothing shows that they went on; the next evaluation starts them again. The
// series of a recording rule stay, so that they can get a staleness marker.
func (r *ampRun) endAlerts() (freed int) {
	if r.Record == "" {
		freed = r.state.size()
		r.state.Live = nil
	}
	return freed
}

// ampRulesVersion names one upload of a rules file: a group starts again with
// every upload, also of the same file.
func ampRulesVersion(namespace row) string {
	modified, _ := namespace.Document["modifiedAt"].(string)
	data, _ := namespace.Document["data"].(string)
	sum := sha256.Sum256([]byte(data))
	return modified + " " + hex.EncodeToString(sum[:8])
}

// ampGroups reads the rule groups of a workspace with their stored state, and
// says which namespaces it cannot read.
func (e *Engine) ampGroups(ctx context.Context, region, workspace string) (groups []*ampGroup, warnings []string, err error) {
	db := mskReader{ctx, e.store.db}
	namespaces, err := list(db, "amp", region, "ruleGroupsNamespace", workspace)
	if err != nil {
		return nil, nil, err
	}
	rules := 0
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
		version := ampRulesVersion(ns)
		stored := map[string]*ampGroup{}
		if len(parsed) > 0 {
			if stored, err = ampStoredGroups(db, ns.ARN, version); err != nil {
				return nil, nil, err
			}
		}
		for _, g := range parsed {
			group := &ampGroup{name: g.Name, file: ns.Name, namespace: ns.ARN, version: version, interval: g.Interval.Milliseconds(), evaluated: math.MinInt64}
			group.next = (loaded/group.interval + 1) * group.interval
			// A group counts as a rule even if it has none.
			rules += max(len(g.Rules), 1)
			group.overQuota = rules > ampRulesPerWorkspace
			for _, r := range g.Rules {
				group.rules = append(group.rules, &ampRun{ampRule: r})
			}
			// A state that does not fit the rules is damaged: start again.
			if s := stored[g.Name]; s != nil && !group.overQuota && len(s.rules) == len(group.rules) {
				group.done(s.evaluated)
				for i, r := range s.rules {
					group.rules[i].state = r.state
				}
			}
			groups = append(groups, group)
		}
	}
	return groups, warnings, nil
}

// ampStoredGroups reads what earlier evaluations of a rules file left.
func ampStoredGroups(db querier, namespace, version string) (map[string]*ampGroup, error) {
	rows, err := db.Query("SELECT name, evaluated_ms, state FROM aws_amp_rule_groups WHERE namespace=? AND version=?", namespace, version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*ampGroup{}
	for rows.Next() {
		g := &ampGroup{}
		var text string
		if err := rows.Scan(&g.name, &g.evaluated, &text); err != nil {
			return nil, err
		}
		var states []ampRuleState
		if json.Unmarshal([]byte(text), &states) != nil {
			continue
		}
		for _, state := range states {
			g.rules = append(g.rules, &ampRun{state: state})
		}
		out[g.name] = g
	}
	return out, rows.Err()
}

var errAmpRulesChanged = errors.New("a rules file changed during its evaluation")

// ampEvaluate evaluates the rule groups of a workspace up to the engine clock,
// stores the results and returns the groups. Every request that reads samples,
// rules or alerts calls it first, so all of them see the same evaluations, and
// so does one that changes or deletes a rules file. When ctx ends, so does the
// wait for another request's evaluation or this one, and nothing is stored.
func (e *Engine) ampEvaluate(ctx context.Context, arn, region, workspace string) ([]*ampGroup, []string, error) {
	select {
	case e.ampRuling <- struct{}{}:
		defer func() { <-e.ampRuling }()
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	for range 3 {
		groups, warnings, err := e.ampGroups(ctx, region, workspace)
		if err != nil {
			return nil, nil, err
		}
		if err = e.ampAdvance(ctx, arn, region, workspace, groups); !errors.Is(err, errAmpRulesChanged) {
			return groups, warnings, err
		}
	}
	return nil, nil, &ampError{503, "unavailable", "The rules files changed while they were evaluated; repeat the request."}
}

// ampRulesDue has the due evaluations made by the rules file a request is about
// to change or delete.
func ampRulesDue(q *request, _ row, workspace *row) error {
	q.ampStarted = q.now()
	_, _, err := q.e.ampEvaluate(q.ctx, workspace.ARN, q.region, workspace.ID)
	return err
}

// ampRulesWritten dates a new version of a rules file so that every time an
// evaluation is due belongs to one version: up to the last evaluation of the
// former one, also when another request made it, and from then on to this one.
func ampRulesWritten(q *request, tx *sql.Tx, r *row) error {
	var last int64
	if err := tx.QueryRowContext(q.ctx, "SELECT coalesce(max(evaluated_ms),0) FROM aws_amp_rule_groups WHERE namespace=?", r.ARN).Scan(&last); err != nil {
		return err
	}
	// The former version is not evaluated again, so its state must not use up the team's bound. The times stay for the next change.
	if _, err := tx.ExecContext(q.ctx, "UPDATE aws_amp_rule_groups SET state='[]' WHERE namespace=?", r.ARN); err != nil {
		return err
	}
	// After the clock went back, the last evaluation is in its future.
	at := max(q.ampStarted.UnixMilli(), min(last, q.now().UnixMilli()))
	r.Document["modifiedAt"] = time.UnixMilli(at).UTC().Format(time.RFC3339Nano)
	return nil
}

// ampPass evaluates the due groups of one workspace in memory. No database
// statement is open meanwhile: the store has a single connection.
type ampPass struct {
	workspace string
	now       int64
	groups    []*ampGroup
	series    map[string]*ampStored
	// matching is what is left of ampMatchTime for all searches together.
	matching time.Duration
	live     int // bytes of the state of the team's rules
	// recorded has the recorded series of the workspace; the counts are the team's.
	recorded                    map[string]bool
	recordedSeries, recordedLen int
	made                        []ampMade
}

// ampMade is a sample a recording rule made.
type ampMade struct {
	series *ampStored
	point  ampPoint
}

func (e *Engine) ampAdvance(ctx context.Context, arn, region, workspace string, groups []*ampGroup) error {
	p := &ampPass{workspace: arn, now: e.cfg.Now().UTC().Truncate(time.Millisecond).UnixMilli(), matching: ampMatchTime, series: map[string]*ampStored{}, recorded: map[string]bool{}}
	first := p.now
	for _, g := range groups {
		g.last = p.now / g.interval * g.interval
		if oldest := g.last - (ampMaxEvaluations-1)*g.interval; g.next < oldest {
			g.skipTo(oldest)
		}
		if !g.overQuota && g.next <= g.last {
			p.groups = append(p.groups, g)
			first = min(first, g.next)
		}
	}
	if len(p.groups) == 0 {
		return nil
	}
	db := mskReader{ctx, e.store.db}
	series, err := ampLoad(db, arn, first-ampLookback.Milliseconds(), p.now, p.now)
	if err != nil {
		return err
	}
	if err := p.budgets(db, region, workspace); err != nil {
		return err
	}
	for i := range series {
		p.series[series[i].key] = &series[i]
	}
	for _, g := range groups {
		for _, r := range g.rules {
			p.live += r.state.size()
		}
	}
	for _, g := range p.groups {
		for _, r := range g.rules {
			r.sets = map[string]string{}
			maps.Copy(r.sets, r.Labels)
			if r.Record != "" {
				r.sets["__name__"] = r.Record
			} else {
				r.sets["alertname"] = r.Alert
			}
			r.expr, r.broken = ampParse(r.Expr)
			if err := p.match(ctx, r, series); err != nil {
				return err
			}
		}
	}
	if err := p.evaluate(ctx); err != nil {
		return err
	}
	return p.store(ctx, e.store.db)
}

// budgets reads what the rules of the team already use.
func (p *ampPass) budgets(db querier, region, workspace string) error {
	if err := db.QueryRow(`SELECT coalesce(sum(length(CAST(state AS BLOB))),0) FROM aws_amp_rule_groups WHERE namespace NOT IN
		(SELECT arn FROM aws_catalog_resources WHERE service='amp' AND region=? AND kind='ruleGroupsNamespace' AND parent=?)`, region, workspace).Scan(&p.live); err != nil {
		return err
	}
	// storeSamples removes a series without a sample inside the retention with the next samples; it must not prevent them.
	rows, err := db.Query(`SELECT workspace=?, labels FROM aws_amp_recorded_series s
		WHERE EXISTS (SELECT 1 FROM aws_amp_recorded_samples WHERE series=s.id AND ts_ms>=?)`, p.workspace, p.now-ampRetention.Milliseconds())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var own bool
		var key string
		if err := rows.Scan(&own, &key); err != nil {
			return err
		}
		p.recordedSeries++
		p.recordedLen += len(key)
		if own {
			p.recorded[key] = true
		}
	}
	return rows.Err()
}

// match gives a rule the series among the given ones that its expression selects.
func (p *ampPass) match(ctx context.Context, r *ampRun, series []ampStored) error {
	if r.broken != nil {
		return nil
	}
	started := time.Now()
	defer func() { p.matching -= time.Since(started) }()
	limited, cancel := context.WithTimeout(ctx, p.matching)
	defer cancel()
	found, err := ampSelect(limited, r.expr, series)
	var refusal *ampError
	if errors.As(err, &refusal) {
		r.broken = err
		return nil
	}
	r.selected = append(r.selected, found...)
	return err
}

// evaluate runs the due evaluations in time order, so that a group reads what
// another one recorded before. When the missed ones take more work than one
// request may do, it goes on with the newest, as a ruler that fell behind does.
func (p *ampPass) evaluate(ctx context.Context) error {
	missed, newest := ampRuleWork, ampRuleWork
	for {
		var g *ampGroup
		for _, due := range p.groups {
			if due.next <= due.last && (g == nil || due.next < g.next) {
				g = due
			}
		}
		if g == nil {
			return nil
		}
		budget := &missed
		if g.next == g.last {
			budget = &newest
		} else if missed <= 0 {
			p.live -= g.skipTo(g.last)
			continue
		}
		*budget -= ampSampleWork
		for _, r := range g.rules {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := p.run(ctx, g, r, budget); err != nil {
				return err
			}
		}
		g.done(g.next)
	}
}

// run makes the next evaluation of a rule of g and takes its work from budget.
// The error it returns ends the request; a rule that fails has the reason in its
// state.
func (p *ampPass) run(ctx context.Context, g *ampGroup, r *ampRun, budget *int) error {
	at := g.next
	live, fresh, err := p.result(r, at, budget)
	if err != nil {
		r.state.fail(err.Error())
		if err == errAmpRuleWork && at < g.last {
			// The rule did not fail: a missed evaluation is left out.
			p.live -= r.endAlerts()
		}
		return nil
	}
	before := r.state.Live
	r.state = ampRuleState{At: at, Live: live}
	if r.Record == "" {
		return nil
	}
	for i := range fresh {
		p.series[fresh[i].key] = &fresh[i]
	}
	if len(fresh) > 0 {
		for _, g := range p.groups {
			for _, reader := range g.rules {
				if err := p.match(ctx, reader, fresh); err != nil {
					return err
				}
			}
		}
	}
	for key, value := range live {
		if !p.recorded[key] {
			p.recorded[key] = true
			p.recordedSeries++
			p.recordedLen += len(key)
		}
		if !p.record(key, ampPoint{at, value.Bits}) {
			r.state.fail("duplicate sample for timestamp: another value is stored for " + key)
		}
	}
	for key := range before {
		if _, still := live[key]; !still {
			// Another rule may return the series now; then its sample stays. As in
			// Prometheus, a later rule of the group cannot replace the marker.
			p.record(key, ampPoint{at, ampStaleBits})
		}
	}
	return nil
}

var errAmpRuleWork = errors.New("evaluating the rules of the workspace is more work than the simulator does at one time; use fewer rules, or narrower matchers")

// result evaluates a rule and names the series it returns. fresh has those of a
// recording rule that no sample in memory belongs to. When it fails, only budget
// has changed.
func (p *ampPass) result(r *ampRun, at int64, budget *int) (live map[string]ampLive, fresh []ampStored, err error) {
	if r.broken != nil {
		return nil, nil, r.broken
	}
	// Most of the work is for the series that have a value now, so an evaluation
	// long after the last sample costs little.
	work := ampSampleWork + len(r.selected)
	if work > *budget {
		return nil, nil, errAmpRuleWork
	}
	*budget -= work
	found := make(ampSelected, 0, len(r.selected))
	for _, s := range r.selected {
		if _, ok := s.value(at); ok {
			found = append(found, s)
		}
	}
	if work, _, _ = ampWork(r.expr, found); work > *budget {
		return nil, nil, errAmpRuleWork
	}
	*budget -= work
	value, err := ampEval(r.expr, found, at)
	if err != nil {
		return nil, nil, err
	}
	live = map[string]ampLive{}
	size, series, labelBytes := p.live-r.state.size(), p.recordedSeries, p.recordedLen
	for _, sample := range value.samples() {
		labels := ampRelabel(sample.labels, r.sets)
		*budget -= ampSampleWork + 4*len(labels)
		key := ampEncodeLabels(labels)
		if _, twice := live[key]; twice {
			kind := "rule"
			if r.Record == "" {
				kind = "alert"
			}
			return nil, nil, fmt.Errorf("vector contains metrics with the same labelset after applying %s labels", kind)
		}
		since := at
		if previous, active := r.state.Live[key]; active {
			since = previous.Since
		}
		live[key] = ampLive{since, math.Float64bits(sample.value)}
		if size += ampLiveSize(key); size > ampLiveBytes {
			return nil, nil, fmt.Errorf("the rules of the team return more series than the simulator keeps in %d bytes", ampLiveBytes)
		}
		if r.Record == "" {
			continue
		}
		if _, err := ampCanonical(labels); err != nil {
			return nil, nil, err
		}
		if !p.recorded[key] {
			series++
			labelBytes += len(key)
			if series > ampRecordedSeries || labelBytes > ampRecordedLabels {
				return nil, nil, fmt.Errorf("the recording rules of the team make more than %d series or %d bytes of labels", ampRecordedSeries, ampRecordedLabels)
			}
		}
		if p.series[key] == nil {
			fresh = append(fresh, ampStored{key: key, labels: labels})
		}
	}
	p.live = size
	return live, fresh, nil
}

// ampRelabel replaces the metric name and the given labels, where an empty value
// removes a label.
func ampRelabel(labels []ampLabel, sets map[string]string) []ampLabel {
	out := make([]ampLabel, 0, len(labels)+len(sets))
	for _, l := range labels {
		if _, replaced := sets[l.Name]; !replaced && l.Name != "__name__" {
			out = append(out, l)
		}
	}
	for name, value := range sets {
		if value != "" {
			out = append(out, ampLabel{name, value})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// record adds a sample to a series in memory and says whether the series has
// this value at that time. A series that is not in memory has no sample a query
// could still find, so it needs no staleness marker.
func (p *ampPass) record(key string, point ampPoint) bool {
	s := p.series[key]
	if s == nil {
		return false
	}
	if held, ok := s.latest(point.ts); ok && held.ts == point.ts {
		return held.bits == point.bits
	}
	i := sort.Search(len(s.recorded), func(i int) bool { return s.recorded[i].ts > point.ts })
	s.recorded = slices.Insert(s.recorded, i, point)
	p.made = append(p.made, ampMade{s, point})
	return true
}

// store writes the new samples and states in one transaction, unless a rules
// file is not the evaluated one any more.
func (p *ampPass) store(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	checked := ""
	for _, g := range p.groups {
		if g.namespace != checked {
			ns, err := findARN(tx, "amp", g.namespace)
			if errors.Is(err, sql.ErrNoRows) || err == nil && ampRulesVersion(ns) != g.version {
				return errAmpRulesChanged
			}
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM aws_amp_rule_groups WHERE namespace=? AND version<>?", g.namespace, g.version); err != nil {
				return err
			}
			checked = g.namespace
		}
		states := make([]ampRuleState, 0, len(g.rules))
		for _, r := range g.rules {
			states = append(states, r.state)
		}
		text, err := json.Marshal(states)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO aws_amp_rule_groups(namespace,name,version,evaluated_ms,state) VALUES(?,?,?,?,?)
			ON CONFLICT(namespace,name) DO UPDATE SET evaluated_ms=excluded.evaluated_ms, state=excluded.state`, g.namespace, g.name, g.version, g.evaluated, string(text)); err != nil {
			return err
		}
	}
	if len(p.made) > 0 {
		if err := p.storeSamples(ctx, tx); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

func (p *ampPass) storeSamples(ctx context.Context, tx *sql.Tx) error {
	insert, err := tx.PrepareContext(ctx, "INSERT INTO aws_amp_recorded_samples(series,ts_ms,bits) VALUES(?,?,?) ON CONFLICT DO NOTHING")
	if err != nil {
		return err
	}
	defer insert.Close()
	ids := map[*ampStored]int64{}
	// They are in time order, and the oldest of too many would be removed below.
	for _, m := range p.made[max(0, len(p.made)-ampRecordedSamples):] {
		id, known := ids[m.series]
		if !known {
			if err := tx.QueryRowContext(ctx, "INSERT INTO aws_amp_recorded_series(workspace,labels) VALUES(?,?) ON CONFLICT(workspace,labels) DO UPDATE SET labels=excluded.labels RETURNING id", p.workspace, m.series.key).Scan(&id); err != nil {
				return err
			}
			ids[m.series] = id
		}
		if _, err := insert.ExecContext(ctx, id, m.point.ts, int64(m.point.bits)); err != nil {
			return err
		}
	}
	for _, remove := range []struct {
		statement string
		args      []any
	}{
		{"DELETE FROM aws_amp_recorded_samples WHERE ts_ms<?", []any{p.now - ampRetention.Milliseconds()}},
		{"DELETE FROM aws_amp_recorded_samples WHERE ts_ms<=(SELECT ts_ms FROM aws_amp_recorded_samples ORDER BY ts_ms DESC LIMIT 1 OFFSET ?)", []any{ampRecordedSamples}},
		{"DELETE FROM aws_amp_recorded_series WHERE NOT EXISTS (SELECT 1 FROM aws_amp_recorded_samples p WHERE p.series=aws_amp_recorded_series.id)", nil},
	} {
		if _, err := tx.ExecContext(ctx, remove.statement, remove.args...); err != nil {
			return err
		}
	}
	return nil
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

// ampRules answers the rules or alerts view of a workspace.
func (e *Engine) ampRules(ctx context.Context, arn, region, workspace string, alertsOnly bool) (any, error) {
	if _, err := ampWorkspaceRead(mskReader{ctx, e.store.db}, arn); err != nil {
		return nil, err
	}
	evaluated, warnings, err := e.ampEvaluate(ctx, arn, region, workspace)
	if err != nil {
		return nil, err
	}
	groups, alerts := []any{}, []any{}
	for _, g := range evaluated {
		rules := []any{}
		for _, r := range g.rules {
			view := map[string]any{"name": r.Record, "query": strings.TrimSpace(r.Expr), "labels": ampStringMap(r.Labels),
				"health": "ok", "lastError": r.state.Error, "evaluationTime": 0, "lastEvaluation": ampTime(g.evaluated), "type": "recording"}
			switch {
			case g.overQuota:
				view["health"], view["lastError"] = "err", fmt.Sprintf("the workspace has more than %d rules; the simulator does not evaluate this group", ampRulesPerWorkspace)
			case g.evaluated == math.MinInt64:
				view["health"] = "unknown"
			case r.state.Error != "":
				view["health"] = "err"
			}
			if r.Record == "" {
				active, state, err := r.alerts()
				if err != nil {
					return nil, err
				}
				view["name"], view["type"], view["state"] = r.Alert, "alerting", state
				view["duration"], view["keepFiringFor"] = r.For.Seconds(), 0
				view["annotations"], view["alerts"] = ampStringMap(r.Annotations), active
				alerts = append(alerts, active...)
			}
			rules = append(rules, view)
		}
		groups = append(groups, map[string]any{"name": g.name, "file": g.file, "rules": rules, "interval": float64(g.interval) / 1000,
			"limit": 0, "evaluationTime": 0, "lastEvaluation": ampTime(g.evaluated)})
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

// alerts lists the active alerts of an alerting rule, sorted by labels, and
// gives the state of the rule.
func (r *ampRun) alerts() (active []any, state string, err error) {
	active, state = []any{}, "inactive"
	for _, key := range slices.Sorted(maps.Keys(r.state.Live)) {
		alert, own := r.state.Live[key], "pending"
		if r.state.At-alert.Since >= r.For.Milliseconds() {
			own = "firing"
		}
		if state != "firing" {
			state = own
		}
		var labels map[string]string
		if err := json.Unmarshal([]byte(key), &labels); err != nil {
			return nil, "", err
		}
		active = append(active, map[string]any{"labels": labels, "annotations": ampStringMap(r.Annotations), "state": own,
			"activeAt": ampTime(alert.Since), "value": strconv.FormatFloat(ampFloat(alert.Bits), 'e', -1, 64)})
	}
	return active, state, nil
}
