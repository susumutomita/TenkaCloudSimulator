package catalog

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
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
	expect(t, h.rest("amp", "DELETE", "/workspaces/"+id, nil), 202, "")
	if left := ampCount(t, h, "aws_amp_recorded_series") + ampCount(t, h, "aws_amp_recorded_samples") + ampCount(t, h, "aws_amp_rule_groups"); left != 0 {
		t.Fatal(left, "rows survived the workspace")
	}
}
