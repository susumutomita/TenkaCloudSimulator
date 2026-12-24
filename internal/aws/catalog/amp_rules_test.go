package catalog

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Two groups: one whose rules read each other in both directions of the order,
// and one that reads what the first records.
const ampRecordingFixture = `groups:
  - name: chain
    interval: 1m
    rules:
      - alert: Late
        expr: load:double > 100
      - record: load:sum
        expr: sum by (job) (load)
        labels: {team: a, gone: ""}
      - record: load:double
        expr: load:sum * 2
      - alert: Busy
        expr: load:double > 100
        for: 1m
      - record: load:bad
        expr: rate(load[5m])
      - record: load:same
        expr: load
        labels: {instance: ""}
  - name: reader
    rules:
      - record: load:max
        expr: max(load:double)
`

func TestManagedPrometheusRecordingRulesAndRanges(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	start := h.now.UnixMilli()
	id := ampWorkspaceID(t, h, "us-east-1")
	expect(t, h.rest("amp", "POST", "/workspaces/"+id+"/rulegroupsnamespaces", map[string]any{"name": "ops", "data": ampB64(ampRecordingFixture)}), 202, "")
	write := func(job, instance string, points ...[2]float64) {
		t.Helper()
		for i := range points {
			points[i][1] = float64(start) + points[i][1]*60_000
		}
		expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "load"}, {"job", job}, {"instance", instance}}, points})), 200, "")
	}
	ranged := func(query, from, to, step string) reply {
		t.Helper()
		in := url.Values{"query": {query}, "start": {from}, "end": {to}, "step": {step}}
		return h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/query_range?"+in.Encode(), nil, nil)
	}
	at := func(minute int) string { return fmt.Sprint(start/1000 + int64(minute)*60) }
	shows := func(r reply, want string) {
		t.Helper()
		if r.status != http.StatusOK || !strings.Contains(r.raw, want) {
			t.Fatalf("want %s\n got %d %s", want, r.status, r.raw)
		}
	}
	h.now = h.now.Add(10 * time.Second)
	write("web", "i1", [2]float64{40, 0.1}, [2]float64{60, 2}, [2]float64{70, 4})
	write("web", "i2", [2]float64{5, 0.1})
	// Nothing reads the workspace before 12:07; every minute is made up for.
	h.now = time.UnixMilli(start).Add(7*time.Minute + 5*time.Second)
	points := func(values ...string) string {
		var out []string
		for i, v := range values {
			out = append(out, fmt.Sprintf(`[%s,"%s"]`, at(i+1), v))
		}
		return `"values":[` + strings.Join(out, ",") + `]`
	}
	// The last sample of i2 leaves the lookback window at 12:05:06.
	shows(ranged("load:sum", at(0), at(7), "1m"), `"result":[{"metric":{"__name__":"load:sum","job":"web","team":"a"},`+points("45", "65", "65", "75", "75", "70", "70")+`}],"resultType":"matrix"`)
	shows(ranged("load:max", at(0), at(7), "60"), `[{"metric":{"__name__":"load:max"},`+points("90", "130", "130", "150", "150", "140", "140")+`}]`)
	shows(ranged("1 + 1", at(0), at(1), "60"), `[{"metric":{},"values":[[`+at(0)+`,"2"],[`+at(1)+`,"2"]]}]`)
	rules := h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/rules", nil, nil)
	for _, want := range []string{
		// Late reads load:double before it is recorded, one evaluation behind Busy.
		`"activeAt":"2026-11-06T12:03:00Z","annotations":{},"labels":{"alertname":"Late","job":"web","team":"a"},"state":"firing"`,
		`"activeAt":"2026-11-06T12:02:00Z","annotations":{},"labels":{"alertname":"Busy","job":"web","team":"a"},"state":"firing","value":"1.4e+02"`,
		`"health":"err","labels":{},"lastError":"the simulator does not evaluate functions such as rate","lastEvaluation":"2026-11-06T12:07:00Z","name":"load:bad"`,
		`"health":"ok","labels":{"gone":"","team":"a"},"lastError":"","lastEvaluation":"2026-11-06T12:07:00Z","name":"load:sum"`,
	} {
		shows(rules, want)
	}
	// Both instances gave load:same one label set until only one was left.
	shows(ranged("load:same", at(0), at(7), "1m"), `"values":[[`+at(6)+`,"70"],[`+at(7)+`,"70"]]`)

	// The series ends at 12:09, and so do the recorded ones, with a staleness
	// marker and not five minutes later. A new process goes on where the old was.
	engine, err := New(h.db, h.engine.cfg, []*Service{managedPrometheus})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	h.now = time.UnixMilli(start).Add(11 * time.Minute)
	shows(h.ampQueryAt("us-east-1", id, "load:sum", "&time="+at(8)), `"value":[`+at(8)+`,"70"]`)
	shows(h.ampQueryAt("us-east-1", id, "load:sum", ""), `"result":[]`)
	shows(h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/alerts", nil, nil), `"alerts":[]`)

	for _, bad := range [][3]string{{at(1), at(0), "60"}, {at(0), at(1), "0"}, {at(0), at(1), "soon"}, {"", at(1), "60"}, {at(0), at(11_001), "60"}, {at(0), at(96 * 1440), "1d"}} {
		expect(t, ranged("load", bad[0], bad[1], bad[2]), 400, "")
	}
	h.policy.deny["aps:QueryMetrics"] = true
	expect(t, ranged("load", at(0), at(1), "60"), 403, "AccessDeniedException")
	delete(h.policy.deny, "aps:QueryMetrics")

	// The oldest recorded samples make room; written ones stay. A rule over the
	// series bound fails and the others go on.
	series, samples := ampRecordedSeries, ampRecordedSamples
	t.Cleanup(func() { ampRecordedSeries, ampRecordedSamples = series, samples })
	ampRecordedSeries, ampRecordedSamples = 5, 10
	written := ampCount(t, h, "aws_amp_samples")
	write("web", "i1", [2]float64{1, 11.5})
	write("api", "i1", [2]float64{2, 11.5})
	h.now = time.UnixMilli(start).Add(13 * time.Minute)
	rules = h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/rules", nil, nil)
	shows(rules, `"lastError":"the recording rules of the team make more than 5 series`)
	shows(h.ampQueryAt("us-east-1", id, "load:sum", ""), `"job":"web","team":"a"},"value":[`+at(13)+`,"1"]`)
	if got := ampCount(t, h, "aws_amp_recorded_samples"); got == 0 || got > 10 || ampCount(t, h, "aws_amp_samples") != written+2 {
		t.Fatal(got, ampCount(t, h, "aws_amp_samples"))
	}
	// Series past the retention do not use up the bound: as many new ones are recorded in their place.
	h.now = h.now.Add(ampRetention + time.Hour)
	ampRecordedSeries = ampCount(t, h, "aws_amp_recorded_series")
	var fleet []ampTestSeries
	for i := range ampRecordedSeries - 1 {
		fleet = append(fleet, ampTestSeries{[][2]string{{"__name__", "fleet"}, {"instance", fmt.Sprint(i)}}, [][2]float64{{1, float64(h.now.UnixMilli())}}})
	}
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(fleet...)), 200, "")
	fleetRules := ampB64("groups:\n  - name: fleet\n    rules:\n      - record: fleet:same\n        expr: fleet\n")
	expect(t, h.rest("amp", "PUT", "/workspaces/"+id+"/rulegroupsnamespaces/ops", map[string]any{"data": fleetRules}), 202, "")
	h.now = h.now.Add(2 * time.Minute)
	shows(h.ampQueryAt("us-east-1", id, "count(fleet:same)", ""), fmt.Sprintf(`,"%d"]`, ampRecordedSeries-1))
	if got := ampCount(t, h, "aws_amp_recorded_series"); got != ampRecordedSeries-1 {
		t.Fatal(got, "recorded series are stored")
	}
	// The state of a replaced rules file does not use up the bound of the team either, also when no group follows it.
	expect(t, h.rest("amp", "PUT", "/workspaces/"+id+"/rulegroupsnamespaces/ops", map[string]any{"data": ampB64("groups: []\n")}), 202, "")
	var bytes int
	if err := h.db.QueryRow("SELECT coalesce(sum(length(state)),0) FROM aws_amp_rule_groups").Scan(&bytes); err != nil || bytes > 2 {
		t.Fatal(bytes, "bytes of rule state are stored", err)
	}
	expect(t, h.rest("amp", "DELETE", "/workspaces/"+id, nil), 202, "")
	if left := ampCount(t, h, "aws_amp_recorded_series") + ampCount(t, h, "aws_amp_recorded_samples") + ampCount(t, h, "aws_amp_rule_groups"); left != 0 {
		t.Fatal(left, "rows survived the workspace")
	}
}

// ampRuler is a workspace, made at noon, whose rules file is called ops.
type ampRuler struct {
	*harness
	base string
}

func newAmpRuler(t *testing.T, rules string) *ampRuler {
	t.Helper()
	r := &ampRuler{harness: newHarness(t, managedPrometheus)}
	r.at(0)
	r.base = "/workspaces/" + ampWorkspaceID(t, r.harness, "us-east-1")
	expect(t, r.rest("amp", "POST", r.base+"/rulegroupsnamespaces", map[string]any{"name": "ops", "data": ampB64(rules)}), 202, "")
	return r
}

func (r *ampRuler) at(minute int) {
	r.now = time.Date(2026, 11, 6, 12, minute, 0, 0, time.UTC)
}

// write stores one value a minute, starting at 12:01.
func (r *ampRuler) write(metric, instance string, values ...float64) {
	r.t.Helper()
	var points [][2]float64
	for i, v := range values {
		points = append(points, [2]float64{v, float64(time.Date(2026, 11, 6, 12, i+1, 0, 0, time.UTC).UnixMilli())})
	}
	expect(r.t, r.ampWrite("us-east-1", strings.TrimPrefix(r.base, "/workspaces/"), ampWriteRequest(ampTestSeries{[][2]string{{"__name__", metric}, {"instance", instance}}, points})), 200, "")
}

func (r *ampRuler) shows(path string, wants ...string) {
	r.t.Helper()
	got := r.ampData("us-east-1", "GET", r.base+"/api/v1/"+path, nil, nil)
	for _, want := range wants {
		if got.status != http.StatusOK || !strings.Contains(got.raw, want) {
			r.t.Fatalf("want %s\n got %d %s", want, got.status, got.raw)
		}
	}
}

func TestManagedPrometheusRulesFileChangeKeepsDueEvaluations(t *testing.T) {
	const file = "groups: [{name: g, rules: [{record: copy, expr: %s}]}]"
	r := newAmpRuler(t, fmt.Sprintf(file, "load"))
	ops := r.base + "/rulegroupsnamespaces/ops"
	put := func(expr string) reply {
		return r.rest("amp", "PUT", ops, map[string]any{"data": ampB64(fmt.Sprintf(file, expr))})
	}
	r.at(5)
	r.write("load", "a", 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12)
	r.at(10)
	r.policy.deny["aps:PutRuleGroupsNamespace"] = true
	expect(t, put("load * 2"), 403, "AccessDeniedException")
	if n := ampCount(t, r.harness, "aws_amp_recorded_samples"); n != 0 {
		t.Fatal("a refused request evaluated the rules:", n)
	}
	delete(r.policy.deny, "aps:PutRuleGroupsNamespace")
	expect(t, put("load * 2"), 202, "")
	r.at(12)
	expect(t, r.rest("amp", "DELETE", ops, nil), 202, "")
	var points []string
	for i, v := range []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 22, 24} {
		points = append(points, fmt.Sprintf(`[%d,"%d"]`, time.Date(2026, 11, 6, 12, i+1, 0, 0, time.UTC).Unix(), v))
	}
	r.shows("query_range?query=copy&start=2026-11-06T12:00:00Z&end=2026-11-06T12:12:00Z&step=60", `"values":[`+strings.Join(points, ",")+`]`)

	// The clock runs during the requests, so that an evaluation comes due before,
	// during and after the one a change starts with: each is made exactly once.
	r = newAmpRuler(t, fmt.Sprintf(file, "0"))
	ops = r.base + "/rulegroupsnamespaces/ops"
	r.engine.cfg.Now = func() time.Time { r.now = r.now.Add(7 * time.Second); return r.now }
	for i := 1; i < 9; i++ {
		r.at(3 * i)
		r.now = r.now.Add(-time.Duration(i) * 7 * time.Second)
		expect(t, put(fmt.Sprint(i)), 202, "")
		if got := r.ampData("us-east-1", "GET", r.base+"/api/v1/rules", nil, nil); strings.Contains(got.raw, "duplicate sample") {
			t.Fatalf("change %d: both files were evaluated at one time: %s", i, got.raw)
		}
		r.at(3*i + 1)
		r.shows("rules", `"health":"ok"`)
		if n := ampCount(t, r.harness, "aws_amp_recorded_samples"); n != 3*i+1 {
			t.Fatalf("change %d: %d samples after %d minutes", i, n, 3*i+1)
		}
	}
}

func TestManagedPrometheusAlertTimes(t *testing.T) {
	r := newAmpRuler(t, `groups:
  - name: g
    rules:
      - {alert: Down, expr: up == 0, for: 5m, labels: {instance: ""}}
      - {alert: Broken, expr: door == 0, for: 1m}
`)
	r.at(1)
	r.write("up", "a", 0, 0, 0, 0, 0, 0, 0, 0, 0)
	r.write("up", "b", 1, 1, 0, 0, 0, 0, 0, 0, 1)
	r.write("door", "a", 0, 0, 1, 0)
	alert := func(name, instance, state, since string) string {
		return `{"activeAt":"2026-11-06T12:` + since + `:00Z","annotations":{},"labels":{"alertname":"` + name + `"` + instance + `},"state":"` + state + `"`
	}
	r.at(2)
	r.shows("alerts", alert("Down", "", "pending", "01"), alert("Broken", `,"instance":"a"`, "firing", "01"))
	// After a break at 12:03 the alert starts again.
	r.at(4)
	r.shows("alerts", alert("Broken", `,"instance":"a"`, "pending", "04"))
	// With both targets down every evaluation fails, and the alert waits.
	r.at(8)
	r.shows("rules", alert("Down", "", "pending", "01"), "same labelset after applying alert labels", `"lastEvaluation":"2026-11-06T12:08:00Z"`)
	r.at(9)
	r.shows("alerts", alert("Down", "", "firing", "01"))

	// An alert does not outlast evaluations that are left out, because there are
	// more than 1,440 or because they are too much work for one request.
	r = newAmpRuler(t, "groups: [{name: g, rules: [{alert: Always, expr: 1}]}]")
	r.at(1)
	r.shows("alerts", `"activeAt":"2026-11-06T12:01:00Z"`)
	r.at(2 * 1440)
	r.shows("alerts", `"activeAt":"2026-11-07T12:01:00Z"`)
	work := ampRuleWork
	t.Cleanup(func() { ampRuleWork = work })
	ampRuleWork = 150
	r.at(2*1440 + 3)
	r.shows("alerts", `"activeAt":"2026-11-08T12:03:00Z"`)
	r.at(2*1440 + 50)
	r.shows("alerts", `"activeAt":"2026-11-08T12:50:00Z"`)
}

// ampEnding is a context that ends once it was asked left times whether it has.
// database/sql also asks from the goroutine that closes the rows of a query.
type ampEnding struct {
	context.Context
	left atomic.Int64
}

func (c *ampEnding) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func TestManagedPrometheusCancelledEvaluationStoresNothing(t *testing.T) {
	r := newAmpRuler(t, "groups: [{name: g, rules: [{record: one, expr: 1}, {record: two, expr: one}]}]")
	r.at(2)
	arn := r.rest("amp", "GET", r.base, nil).body["workspace"].(map[string]any)["arn"].(string)
	evaluate := func(ctx context.Context) error {
		_, _, err := r.engine.ampEvaluate(ctx, arn, "us-east-1", strings.TrimPrefix(r.base, "/workspaces/"))
		if stored := ampCount(t, r.harness, "aws_amp_rule_groups") + ampCount(t, r.harness, "aws_amp_recorded_samples"); err != nil && stored != 0 {
			t.Fatal(stored, "rows after", err)
		}
		return err
	}
	// Another request evaluates and does not end; this one stops waiting.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	r.engine.ampRuling <- struct{}{}
	if err := evaluate(ended); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	<-r.engine.ampRuling
	checks := int64(0)
	for ; checks < 1000; checks++ {
		ending := &ampEnding{Context: context.Background()}
		ending.left.Store(checks)
		if evaluate(ending) == nil {
			break
		}
	}
	if n := ampCount(t, r.harness, "aws_amp_recorded_samples"); checks < 5 || n != 4 {
		t.Fatal(checks, "places to stop,", n, "samples")
	}
}
