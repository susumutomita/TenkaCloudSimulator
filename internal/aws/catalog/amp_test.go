package catalog

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const ampRulesFixture = `groups:
  - name: availability
    interval: 1m
    rules:
      - alert: TargetDown
        expr: up == 0
        for: 2m
        labels:
          severity: page
        annotations:
          summary: A target is down
      - record: job:up:sum
        expr: sum by (job) (up)
`

const ampAlertManagerFixture = `alertmanager_config: |
  route:
    receiver: default
  receivers:
    - name: default
      sns_configs:
        - topic_arn: arn:aws:sns:us-east-1:000000000000:alerts
template_files:
  default: '{{ define "x" }}x{{ end }}'
`

func ampB64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func ampWorkspaceID(t *testing.T, h *harness, region string) string {
	t.Helper()
	r := h.in(region, "amp", "POST", "/workspaces", map[string]any{"alias": "test"})
	expect(t, r, 202, "")
	return r.body["workspaceId"].(string)
}

// ampSnappyEncode writes a snappy block made of literals only, which every
// decoder must accept.
func ampSnappyEncode(src []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(len(src)))
	for len(src) > 0 {
		n := min(len(src), 1<<16)
		switch {
		case n <= 60:
			out = append(out, byte(n-1)<<2)
		case n <= 256:
			out = append(out, 60<<2, byte(n-1))
		default:
			out = append(out, 61<<2, byte(n-1), byte((n-1)>>8))
		}
		out = append(out, src[:n]...)
		src = src[n:]
	}
	return out
}

func pbBytes(num int, data []byte) []byte {
	out := binary.AppendUvarint(nil, uint64(num<<3|2))
	out = binary.AppendUvarint(out, uint64(len(data)))
	return append(out, data...)
}

type ampTestSeries struct {
	labels  [][2]string
	samples [][2]float64 // value, timestamp in ms
}

func ampWriteRequest(series ...ampTestSeries) []byte {
	var req []byte
	for _, s := range series {
		var ts []byte
		for _, l := range s.labels {
			ts = append(ts, pbBytes(1, append(pbBytes(1, []byte(l[0])), pbBytes(2, []byte(l[1]))...))...)
		}
		for _, p := range s.samples {
			sample := binary.AppendUvarint(nil, 1<<3|1)
			sample = binary.LittleEndian.AppendUint64(sample, math.Float64bits(p[0]))
			sample = binary.AppendUvarint(sample, 2<<3)
			sample = binary.AppendUvarint(sample, uint64(int64(p[1])))
			ts = append(ts, pbBytes(2, sample)...)
		}
		req = append(req, pbBytes(1, ts)...)
	}
	return req
}

func (h *harness) ampData(region, method, path string, body []byte, headers map[string]string) reply {
	h.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "aps", region)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return h.do(req)
}

func (h *harness) ampWrite(region, id string, proto []byte) reply {
	h.t.Helper()
	return h.ampData(region, "POST", "/workspaces/"+id+"/api/v1/remote_write", ampSnappyEncode(proto),
		map[string]string{"Content-Encoding": "snappy", "Content-Type": "application/x-protobuf", "X-Prometheus-Remote-Write-Version": "0.1.0"})
}

func (h *harness) ampQueryAt(region, id, query string, extra string) reply {
	h.t.Helper()
	return h.ampData(region, "GET", "/workspaces/"+id+"/api/v1/query?query="+url.QueryEscape(query)+extra, nil, nil)
}

func ampCount(t *testing.T, h *harness, table string) int {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestManagedPrometheusAlertManagerDefinitionLifecycle(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	id := ampWorkspaceID(t, h, "us-east-1")
	path := "/workspaces/" + id + "/alertmanager/definition"
	expect(t, h.rest("amp", "GET", path, nil), 404, "ResourceNotFoundException")
	expect(t, h.rest("amp", "PUT", path, map[string]any{"data": ampB64(ampAlertManagerFixture)}), 404, "ResourceNotFoundException")
	expect(t, h.rest("amp", "DELETE", path, nil), 404, "ResourceNotFoundException")
	create := map[string]any{"data": ampB64(ampAlertManagerFixture), "clientToken": "first"}
	r := h.rest("amp", "POST", path, create)
	expect(t, r, 202, "")
	if r.body["status"].(map[string]any)["statusCode"] != "ACTIVE" {
		t.Fatal(r.raw)
	}
	// The same token and definition replay; anything else conflicts.
	expect(t, h.rest("amp", "POST", path, create), 202, "")
	expect(t, h.rest("amp", "POST", path, map[string]any{"data": ampB64(ampAlertManagerFixture), "clientToken": "second"}), 409, "ConflictException")
	d := h.rest("amp", "GET", path, nil)
	expect(t, d, 200, "")
	def := d.body["alertManagerDefinition"].(map[string]any)
	if def["data"] != ampB64(ampAlertManagerFixture) || def["createdAt"] != json.Number("1793966400.123") || def["modifiedAt"] != json.Number("1793966400.123") {
		t.Fatal(d.raw)
	}
	h.now = h.now.Add(time.Minute)
	changed := strings.Replace(ampAlertManagerFixture, "receiver: default\n", "receiver: default\n    group_wait: 30s\n", 1)
	expect(t, h.rest("amp", "PUT", path, map[string]any{"data": ampB64(changed)}), 202, "")
	def = h.rest("amp", "GET", path, nil).body["alertManagerDefinition"].(map[string]any)
	if def["data"] != ampB64(changed) || def["createdAt"] != json.Number("1793966400.123") || def["modifiedAt"] != json.Number("1793966460.123") {
		t.Fatal(def)
	}
	// The definition survives a restart.
	engine, err := New(h.db, h.engine.cfg, []*Service{managedPrometheus})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	expect(t, h.rest("amp", "GET", path, nil), 200, "")
	// Region isolation: the same workspace path names nothing elsewhere.
	expect(t, h.in("ap-northeast-1", "amp", "GET", path, nil), 404, "ResourceNotFoundException")
	expect(t, h.rest("amp", "DELETE", path, nil), 202, "")
	expect(t, h.rest("amp", "GET", path, nil), 404, "ResourceNotFoundException")
	expect(t, h.rest("amp", "POST", "/workspaces/ws-missing/alertmanager/definition", create), 404, "ResourceNotFoundException")
	// Deleting the workspace deletes its definition.
	expect(t, h.rest("amp", "POST", path, create), 202, "")
	expect(t, h.rest("amp", "DELETE", "/workspaces/"+id, nil), 202, "")
	if n := ampCount(t, h, "aws_amp_alertmanager"); n != 0 {
		t.Fatal(n)
	}
}

func TestManagedPrometheusAlertManagerDefinitionValidation(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	id := ampWorkspaceID(t, h, "us-east-1")
	path := "/workspaces/" + id + "/alertmanager/definition"
	cases := map[string]string{
		"no config":           "template_files: {}\n",
		"unknown top key":     ampAlertManagerFixture + "extra: 1\n",
		"slack receiver":      strings.Replace(ampAlertManagerFixture, "sns_configs:", "slack_configs:", 1),
		"undefined receiver":  strings.Replace(ampAlertManagerFixture, "receiver: default", "receiver: other", 1),
		"no route":            "alertmanager_config: |\n  receivers:\n    - name: default\n",
		"duplicate receivers": strings.Replace(ampAlertManagerFixture, "  receivers:\n", "  receivers:\n    - name: default\n", 1),
		"unknown config key":  strings.Replace(ampAlertManagerFixture, "  route:\n", "  routes: []\n  route:\n", 1),
		"two documents":       ampAlertManagerFixture + "---\nalertmanager_config: x\n",
		"101 templates":       ampAlertManagerFixture + ampTemplates(100),
		"101 inhibit rules":   strings.Replace(ampAlertManagerFixture, "  route:\n", "  inhibit_rules:\n"+strings.Repeat("    - equal: [job]\n", 101)+"  route:\n", 1),
		"101 route nodes":     strings.Replace(ampAlertManagerFixture, "    receiver: default\n", "    receiver: default\n    routes:\n"+strings.Repeat("      - receiver: default\n", 100), 1),
		"nested route nodes":  strings.Replace(ampAlertManagerFixture, "    receiver: default\n", "    receiver: default\n    routes:\n      - receiver: default\n        routes:\n"+strings.Repeat("          - receiver: default\n", 99), 1),
		"config not yaml":     "alertmanager_config: 'route: ['\n",
		"not utf-8":           "alertmanager_config: \xff\n",
	}
	for name, data := range cases {
		r := h.rest("amp", "POST", path, map[string]any{"data": ampB64(data)})
		if r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if n := ampCount(t, h, "aws_amp_alertmanager"); n != 0 {
		t.Fatal(n)
	}
	// Exactly at each documented quota of 100 the definition is accepted.
	atQuota := strings.Replace(ampAlertManagerFixture, "  route:\n", "  inhibit_rules:\n"+strings.Repeat("    - equal: [job]\n", 100)+"  route:\n", 1)
	atQuota = strings.Replace(atQuota, "    receiver: default\n", "    receiver: default\n    routes:\n"+strings.Repeat("      - receiver: default\n", 99), 1)
	expect(t, h.rest("amp", "POST", path, map[string]any{"data": ampB64(atQuota + ampTemplates(99))}), 202, "")
}

// ampTemplates writes n more entries for the fixture's template_files map,
// which already holds one.
func ampTemplates(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "  t%d: x\n", i)
	}
	return b.String()
}

func TestManagedPrometheusAlertManagerAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	id := ampWorkspaceID(t, h, "us-east-1")
	path := "/workspaces/" + id + "/alertmanager/definition"
	arn := "arn:aws:aps:us-east-1:000000000000:workspace/" + id
	h.policy.deny["aps:CreateAlertManagerDefinition "+arn] = true
	expect(t, h.rest("amp", "POST", path, map[string]any{"data": ampB64(ampAlertManagerFixture)}), 403, "AccessDeniedException")
	if n := ampCount(t, h, "aws_amp_alertmanager"); n != 0 {
		t.Fatal(n)
	}
	// A denied caller cannot tell a missing workspace from an existing one.
	h.policy.deny["aps:DescribeAlertManagerDefinition"] = true
	expect(t, h.rest("amp", "GET", "/workspaces/ws-missing/alertmanager/definition", nil), 403, "AccessDeniedException")
	delete(h.policy.deny, "aps:CreateAlertManagerDefinition "+arn)
	expect(t, h.rest("amp", "POST", path, map[string]any{"data": ampB64(ampAlertManagerFixture)}), 202, "")
	h.policy.deny["aps:DeleteAlertManagerDefinition"] = true
	expect(t, h.rest("amp", "DELETE", path, nil), 403, "AccessDeniedException")
	if n := ampCount(t, h, "aws_amp_alertmanager"); n != 1 {
		t.Fatal(n)
	}
	want := "simulator-admin aps:CreateAlertManagerDefinition " + arn
	found := false
	for _, call := range h.policy.calls {
		found = found || call == want
	}
	if !found {
		t.Fatal(h.policy.calls)
	}
}

func TestManagedPrometheusCreateWithTagsNeedsTagResource(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	h.policy.deny["aps:TagResource"] = true
	expect(t, h.rest("amp", "POST", "/workspaces", map[string]any{"tags": map[string]any{"a": "b"}}), 403, "AccessDeniedException")
	if n := ampCount(t, h, "aws_catalog_resources"); n != 0 {
		t.Fatal(n)
	}
	id := ampWorkspaceID(t, h, "us-east-1")
	r := h.rest("amp", "POST", "/workspaces/"+id+"/rulegroupsnamespaces", map[string]any{"name": "n", "data": ampB64(ampRulesFixture), "tags": map[string]any{"a": "b"}})
	expect(t, r, 403, "AccessDeniedException")
	expect(t, h.rest("amp", "POST", "/workspaces/"+id+"/rulegroupsnamespaces", map[string]any{"name": "n", "data": ampB64(ampRulesFixture)}), 202, "")
}

func TestManagedPrometheusRulesFileValidation(t *testing.T) {
	if _, err := ampParseRules([]byte(ampRulesFixture)); err != nil {
		t.Fatal(err)
	}
	for _, valid := range []string{`{"groups": []}`, "groups:\n  - name: g\n", "groups:\n  - name: g\n    interval: 30s\n    rules: []\n", "groups:\n  - name: g\n    interval: 0\n"} {
		if _, err := ampParseRules([]byte(valid)); err != nil {
			t.Errorf("%q: %v", valid, err)
		}
	}
	invalid := map[string]string{
		"no groups":          "rules: []\n",
		"groups missing":     "{}\n",
		"empty":              "",
		"duplicate group":    "groups:\n  - name: g\n  - name: g\n",
		"unnamed group":      "groups:\n  - rules: []\n",
		"short interval":     "groups:\n  - name: g\n    interval: 29s\n",
		"bad interval":       "groups:\n  - name: g\n    interval: 1x\n",
		"limit":              "groups:\n  - name: g\n    limit: 1\n",
		"query offset":       "groups:\n  - name: g\n    query_offset: 1m\n",
		"group labels":       "groups:\n  - name: g\n    labels: {a: b}\n",
		"both kinds":         "groups:\n  - name: g\n    rules:\n      - {alert: A, record: b, expr: up}\n",
		"neither kind":       "groups:\n  - name: g\n    rules:\n      - {expr: up}\n",
		"no expr":            "groups:\n  - name: g\n    rules:\n      - {alert: A}\n",
		"bad record":         "groups:\n  - name: g\n    rules:\n      - {record: 'a-b', expr: up}\n",
		"record for":         "groups:\n  - name: g\n    rules:\n      - {record: a, expr: up, for: 1m}\n",
		"keep firing":        "groups:\n  - name: g\n    rules:\n      - {alert: A, expr: up, keep_firing_for: 1m}\n",
		"bad for":            "groups:\n  - name: g\n    rules:\n      - {alert: A, expr: up, for: soon}\n",
		"bad label":          "groups:\n  - name: g\n    rules:\n      - {alert: A, expr: up, labels: {'a-b': c}}\n",
		"name label":         "groups:\n  - name: g\n    rules:\n      - {alert: A, expr: up, labels: {__name__: c}}\n",
		"template":           "groups:\n  - name: g\n    rules:\n      - {alert: A, expr: up, annotations: {s: '{{ $value }}'}}\n",
		"unknown rule field": "groups:\n  - name: g\n    rules:\n      - {alert: A, expr: up, severity: x}\n",
		"two documents":      "groups: []\n---\ngroups: []\n",
		"binary":             "\xff\xfe",
	}
	for name, text := range invalid {
		if _, err := ampParseRules([]byte(text)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := prometheusRules(map[string]any{}); err != nil {
		t.Fatal(err)
	}
	for text, want := range map[string]time.Duration{"1h30m": 90 * time.Minute, "1d": 24 * time.Hour, "1w": 7 * 24 * time.Hour, "1y": 365 * 24 * time.Hour, "250ms": 250 * time.Millisecond, "0": 0} {
		if got, err := ampDuration(text); err != nil || got != want {
			t.Errorf("%s: %v %v", text, got, err)
		}
	}
	for _, text := range []string{"", "1", "m", "1m1h", "99999999999999999999y", "300000y"} {
		if _, err := ampDuration(text); err == nil {
			t.Errorf("accepted duration %q", text)
		}
	}
}

func TestManagedPrometheusRulesFileOverHTTP(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	id := ampWorkspaceID(t, h, "us-east-1")
	base := "/workspaces/" + id + "/rulegroupsnamespaces"
	expect(t, h.rest("amp", "POST", base, map[string]any{"name": "bad", "data": ampB64("groups:\n  - name: g\n    interval: 10s\n")}), 400, "ValidationException")
	big := ampRulesFixture + "# " + strings.Repeat("x", 40_000) + "\n"
	expect(t, h.rest("amp", "POST", base, map[string]any{"name": "big", "data": ampB64(big)}), 202, "")
	// The catalog keeps a rules namespace in a 64 KiB stored description.
	huge := ampRulesFixture + "# " + strings.Repeat("x", 70_000) + "\n"
	expect(t, h.rest("amp", "POST", base, map[string]any{"name": "huge", "data": ampB64(huge)}), 402, "ServiceQuotaExceededException")
	expect(t, h.rest("amp", "PUT", base+"/big", map[string]any{"data": ampB64("groups: [")}), 400, "ValidationException")
}

func TestManagedPrometheusIngestQueryAndAlerts(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	id := ampWorkspaceID(t, h, "us-east-1")
	expect(t, h.rest("amp", "POST", "/workspaces/"+id+"/rulegroupsnamespaces", map[string]any{"name": "ops", "data": ampB64(ampRulesFixture)}), 202, "")
	start := h.now.UnixMilli()
	// Two targets, one of which goes down at 12:01.
	var points [][2]float64
	var down [][2]float64
	for i := 0; i <= 10; i++ {
		ts := float64(start + int64(i)*30_000)
		points = append(points, [2]float64{1, ts})
		value := 1.0
		if i >= 2 {
			value = 0
		}
		down = append(down, [2]float64{value, ts})
	}
	// The samples up to 12:05 are written at 12:02:30.
	h.now = h.now.Add(150 * time.Second)
	w := h.ampWrite("us-east-1", id, ampWriteRequest(
		ampTestSeries{[][2]string{{"__name__", "up"}, {"job", "api"}, {"instance", "a"}}, points},
		ampTestSeries{[][2]string{{"instance", "b"}, {"__name__", "up"}, {"job", "api"}}, down},
	))
	if w.status != 200 {
		t.Fatal(w.status, w.raw)
	}
	// Rules are first evaluated at 12:01; instance b is down from 12:01 and
	// the rule fires after two minutes.
	a := h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/alerts", nil, nil)
	if a.status != 200 || !strings.Contains(a.raw, `"state":"pending"`) || !strings.Contains(a.raw, `"activeAt":"2026-11-06T12:01:00Z"`) {
		t.Fatal(a.raw)
	}
	h.now = time.Date(2026, 11, 6, 12, 3, 0, 0, time.UTC)
	a = h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/alerts", nil, nil)
	want := `{"activeAt":"2026-11-06T12:01:00Z","annotations":{"summary":"A target is down"},"labels":{"alertname":"TargetDown","instance":"b","job":"api","severity":"page"},"state":"firing","value":"0e+00"}`
	if !strings.Contains(a.raw, want) {
		t.Fatal(a.raw)
	}
	rules := h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/rules", nil, nil)
	for _, part := range []string{`"file":"ops"`, `"health":"ok"`, `"state":"firing"`, `"type":"recording"`, `"lastEvaluation":"2026-11-06T12:03:00Z"`, `"duration":120`} {
		if !strings.Contains(rules.raw, part) {
			t.Fatal(part, rules.raw)
		}
	}
	h.now = time.Date(2026, 11, 6, 12, 5, 0, 0, time.UTC)
	q := h.ampQueryAt("us-east-1", id, `sum by (job) (up)`, "")
	if q.status != 200 || !strings.Contains(q.raw, `"metric":{"job":"api"},"value":[1793966700,"1"]`) {
		t.Fatal(q.status, q.raw)
	}
	q = h.ampQueryAt("us-east-1", id, `up{instance=~"a|b"} == 0`, "&time=2026-11-06T12:00:30Z")
	if q.status != 200 || !strings.Contains(q.raw, `"result":[]`) {
		t.Fatal(q.raw)
	}
	q = h.ampQueryAt("us-east-1", id, `up == 0`, "")
	if !strings.Contains(q.raw, `{"metric":{"__name__":"up","instance":"b","job":"api"},"value":[1793966700,"0"]}`) {
		t.Fatal(q.raw)
	}
	q = h.ampQueryAt("us-east-1", id, `1 + 2 * 3`, "")
	if !strings.Contains(q.raw, `"result":[1793966700,"7"],"resultType":"scalar"`) {
		t.Fatal(q.raw)
	}
	// Six minutes after the last sample, the lookback window is empty.
	q = h.ampQueryAt("us-east-1", id, `up`, "&time=1793967060")
	if !strings.Contains(q.raw, `"result":[]`) {
		t.Fatal(q.raw)
	}
	// Long after the last sample the alert resolves.
	h.now = time.Date(2026, 11, 6, 13, 0, 0, 0, time.UTC)
	a = h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/alerts", nil, nil)
	if !strings.Contains(a.raw, `"alerts":[]`) {
		t.Fatal(a.raw)
	}
	// Region isolation and restart.
	expect(t, h.ampData("ap-northeast-1", "GET", "/workspaces/"+id+"/api/v1/alerts", nil, nil), 404, "ResourceNotFoundException")
	engine, err := New(h.db, h.engine.cfg, []*Service{managedPrometheus})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	q = h.ampQueryAt("us-east-1", id, `count(up)`, "&time=1793966700")
	if !strings.Contains(q.raw, `"value":[1793966700,"2"]`) {
		t.Fatal(q.raw)
	}
	// Deleting the workspace removes series and samples.
	expect(t, h.rest("amp", "DELETE", "/workspaces/"+id+"/rulegroupsnamespaces/ops", nil), 202, "")
	expect(t, h.rest("amp", "DELETE", "/workspaces/"+id, nil), 202, "")
	if ampCount(t, h, "aws_amp_series")+ampCount(t, h, "aws_amp_samples") != 0 {
		t.Fatal("samples survived the workspace")
	}
	expect(t, h.ampQueryAt("us-east-1", id, `up`, ""), 404, "ResourceNotFoundException")
}

func TestManagedPrometheusRemoteWriteRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	id := ampWorkspaceID(t, h, "us-east-1")
	now := float64(h.now.UnixMilli())
	good := ampTestSeries{[][2]string{{"__name__", "up"}}, [][2]float64{{1, now}}}
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(good)), 200, "")
	manyLabels := [][2]string{{"__name__", "m"}}
	for i := 0; i < ampLabelsPerSeries; i++ {
		manyLabels = append(manyLabels, [2]string{fmt.Sprintf("l%d", i), "v"})
	}
	cases := map[string][]byte{
		"no name":        ampWriteRequest(good, ampTestSeries{[][2]string{{"job", "x"}}, [][2]float64{{1, now}}}),
		"bad label":      ampWriteRequest(good, ampTestSeries{[][2]string{{"__name__", "m"}, {"a-b", "x"}}, [][2]float64{{1, now}}}),
		"bad metric":     ampWriteRequest(good, ampTestSeries{[][2]string{{"__name__", "m-x"}}, [][2]float64{{1, now}}}),
		"repeated label": ampWriteRequest(good, ampTestSeries{[][2]string{{"__name__", "m"}, {"a", "x"}, {"a", "y"}}, [][2]float64{{1, now}}}),
		"empty value":    ampWriteRequest(good, ampTestSeries{[][2]string{{"__name__", "m"}, {"a", ""}}, [][2]float64{{1, now}}}),
		"too many":       ampWriteRequest(good, ampTestSeries{manyLabels, [][2]float64{{1, now}}}),
		"label bytes":    ampWriteRequest(good, ampTestSeries{[][2]string{{"__name__", "m"}, {"a", strings.Repeat("x", ampLabelBytes)}}, [][2]float64{{1, now}}}),
		"too old":        ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "new"}}, [][2]float64{{1, now}, {1, now - 3_600_001}}}),
		"too far ahead":  ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "new"}}, [][2]float64{{1, now + 600_001}}}),
		"out of order":   ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "up"}}, [][2]float64{{1, now - 60_001}}}),
		"duplicate":      ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "up"}}, [][2]float64{{2, now}}}),
		"metadata":       append(ampWriteRequest(good), pbBytes(3, []byte{})...),
		"exemplar":       pbBytes(1, append(pbBytes(1, append(pbBytes(1, []byte("__name__")), pbBytes(2, []byte("m"))...)), pbBytes(3, nil)...)),
		"histogram":      pbBytes(1, pbBytes(4, nil)),
		"truncated":      ampWriteRequest(good)[:5],
	}
	for name, proto := range cases {
		if r := h.ampWrite("us-east-1", id, proto); r.status != 400 {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if ampCount(t, h, "aws_amp_series") != 1 || ampCount(t, h, "aws_amp_samples") != 1 {
		t.Fatal("a refused write changed the store")
	}
	// Within the out-of-order window, and an identical repeat, are accepted.
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "up"}}, [][2]float64{{1, now}, {3, now - 60_000}}})), 200, "")
	if ampCount(t, h, "aws_amp_samples") != 2 {
		t.Fatal("the out-of-order sample was not stored")
	}
	// A sample exactly ten minutes ahead of the clock is accepted.
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "ahead"}}, [][2]float64{{1, now + 600_000}}})), 200, "")
	headers := []map[string]string{
		{"Content-Type": "application/x-protobuf"},
		{"Content-Encoding": "snappy", "Content-Type": "application/json"},
		{"Content-Encoding": "snappy", "Content-Type": "application/x-protobuf", "X-Prometheus-Remote-Write-Version": "2.0.0"},
	}
	for _, header := range headers {
		r := h.ampData("us-east-1", "POST", "/workspaces/"+id+"/api/v1/remote_write", ampSnappyEncode(ampWriteRequest(good)), header)
		if r.status != 415 && r.status != 400 {
			t.Fatal(header, r.status)
		}
	}
	r := h.ampData("us-east-1", "POST", "/workspaces/"+id+"/api/v1/remote_write", make([]byte, ampRequestBytes+1), map[string]string{"Content-Encoding": "snappy", "Content-Type": "application/x-protobuf"})
	expect(t, r, 413, "")
	for _, body := range [][]byte{{0xff, 0xff, 0xff, 0xff, 0x7f}, {5, 0}, {5, 1}, {4, 0x0d, 0x01}, {1, 0, 'a', 'b'}} {
		r := h.ampData("us-east-1", "POST", "/workspaces/"+id+"/api/v1/remote_write", body, map[string]string{"Content-Encoding": "snappy", "Content-Type": "application/x-protobuf"})
		if r.status != 400 {
			t.Errorf("snappy %v: %d", body, r.status)
		}
	}
	expect(t, h.ampWrite("us-east-1", "ws-missing", ampWriteRequest(good)), 404, "ResourceNotFoundException")
}

func ampSmallBudgets(t *testing.T, series, samples, labels int) {
	t.Helper()
	old := [3]int{ampSeriesLimit, ampSampleLimit, ampLabelBudget}
	ampSeriesLimit, ampSampleLimit, ampLabelBudget = series, samples, labels
	t.Cleanup(func() { ampSeriesLimit, ampSampleLimit, ampLabelBudget = old[0], old[1], old[2] })
}

func TestManagedPrometheusTeamBudgetsSpanWorkspacesAndRegions(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	ampSmallBudgets(t, 3, 5, 1<<20)
	east, tokyo := ampWorkspaceID(t, h, "us-east-1"), ampWorkspaceID(t, h, "ap-northeast-1")
	now := float64(h.now.UnixMilli())
	one := func(name string, points ...float64) ampTestSeries {
		var samples [][2]float64
		for _, p := range points {
			samples = append(samples, [2]float64{1, p})
		}
		return ampTestSeries{[][2]string{{"__name__", name}}, samples}
	}
	expect(t, h.ampWrite("us-east-1", east, ampWriteRequest(one("a", now), one("b", now))), 200, "")
	// A third series fits, a fourth in another Region does not.
	expect(t, h.ampWrite("ap-northeast-1", tokyo, ampWriteRequest(one("c", now))), 200, "")
	expect(t, h.ampWrite("ap-northeast-1", tokyo, ampWriteRequest(one("d", now))), 429, "")
	// Samples count across workspaces too: 3 stored, 2 more fit, then none.
	expect(t, h.ampWrite("us-east-1", east, ampWriteRequest(one("a", now-1, now-2))), 200, "")
	expect(t, h.ampWrite("ap-northeast-1", tokyo, ampWriteRequest(one("c", now-1))), 429, "")
	if ampCount(t, h, "aws_amp_series") != 3 || ampCount(t, h, "aws_amp_samples") != 5 {
		t.Fatal("a refused write changed the store")
	}
	// Expired samples of any workspace stop counting on the next write.
	h.now = h.now.Add(ampRetention + 2*time.Minute)
	later := float64(h.now.UnixMilli())
	expect(t, h.ampWrite("ap-northeast-1", tokyo, ampWriteRequest(one("c", later))), 200, "")
	if ampCount(t, h, "aws_amp_samples") != 1 {
		t.Fatal("expired samples were kept")
	}
}

func TestManagedPrometheusLabelBudget(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	ampSmallBudgets(t, 100, 100, 200)
	id := ampWorkspaceID(t, h, "us-east-1")
	now := float64(h.now.UnixMilli())
	label := func(value string) ampTestSeries {
		return ampTestSeries{[][2]string{{"__name__", "m"}, {"v", value}}, [][2]float64{{1, now}}}
	}
	// Each stored label set is {"__name__":"m","v":"<value>"}: 23 bytes plus
	// the UTF-8 bytes of the value. "é" is one character and two bytes.
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(label(strings.Repeat("a", 77)))), 200, "") // 100 bytes
	// 101 bytes in 63 characters: one byte over the budget.
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(label(strings.Repeat("é", 38)+"ab"))), 429, "")
	if ampCount(t, h, "aws_amp_series") != 1 {
		t.Fatal("the refused series was stored")
	}
	// Exactly 100 more bytes reach the budget of 200 and are accepted.
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(label(strings.Repeat("é", 38)+"a"))), 200, "")
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(label("c"))), 429, "")
	if ampCount(t, h, "aws_amp_series") != 2 {
		t.Fatal("a refused series was stored")
	}
}

func TestManagedPrometheusDataPlaneAuthorization(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	id := ampWorkspaceID(t, h, "us-east-1")
	arn := "arn:aws:aps:us-east-1:000000000000:workspace/" + id
	good := ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "up"}}, [][2]float64{{1, float64(h.now.UnixMilli())}}})
	h.policy.deny["aps:RemoteWrite "+arn] = true
	expect(t, h.ampWrite("us-east-1", id, good), 403, "AccessDeniedException")
	if ampCount(t, h, "aws_amp_samples") != 0 {
		t.Fatal("a denied write stored samples")
	}
	for _, action := range []string{"QueryMetrics", "ListRules", "ListAlerts"} {
		h.policy.deny["aps:"+action] = true
	}
	expect(t, h.ampQueryAt("us-east-1", "ws-missing", "up", ""), 403, "AccessDeniedException")
	expect(t, h.ampData("us-east-1", "GET", "/workspaces/ws-missing/api/v1/rules", nil, nil), 403, "AccessDeniedException")
	expect(t, h.ampData("us-east-1", "GET", "/workspaces/ws-missing/api/v1/alerts", nil, nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	expect(t, h.ampWrite("us-east-1", id, good), 200, "")
	for _, call := range []string{"simulator-admin aps:RemoteWrite " + arn} {
		if h.policy.calls[len(h.policy.calls)-1] != call {
			t.Fatal(h.policy.calls)
		}
	}
	h.policy.err = fmt.Errorf("policy store unavailable")
	expect(t, h.ampQueryAt("us-east-1", id, "up", ""), 500, "")
}

func TestManagedPrometheusDataPlaneRoutes(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	id := ampWorkspaceID(t, h, "us-east-1")
	for _, path := range []string{"api/v1/series", "api/v1/labels", "api/v1/label/job/values", "api/v1/metadata", "alertmanager/api/v2/alerts"} {
		expect(t, h.ampData("us-east-1", "GET", "/workspaces/"+id+"/"+path, nil, nil), 501, "")
	}
	expect(t, h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/remote_write", nil, nil), 405, "")
	expect(t, h.ampData("us-east-1", "DELETE", "/workspaces/"+id+"/api/v1/query", nil, nil), 405, "")
	expect(t, h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/rules?type=alert", nil, nil), 400, "")
	expect(t, h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/query?query=up&timeout=1s", nil, nil), 400, "")
	expect(t, h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/query", nil, nil), 400, "")
	for _, bad := range []string{"soon", "NaN", "1e13"} {
		expect(t, h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/query?query=up&time="+bad, nil, nil), 400, "")
	}
	expect(t, h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/query?query=rate(up%5B5m%5D)", nil, nil), 400, "")
	// The data plane refuses credentials, session tokens and Regions with
	// the same statuses as the control plane.
	expect(t, h.ampData("us-west-2", "GET", "/workspaces/"+id+"/api/v1/query?query=up", nil, nil), 400, "")
	expect(t, h.in("us-west-2", "amp", "GET", "/workspaces/"+id, nil), 400, "ValidationException")
	token := map[string]string{"X-Amz-Security-Token": "session"}
	expect(t, h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/query?query=up", nil, token), 400, "")
	ctl := httptest.NewRequest("GET", "/workspaces/"+id, nil)
	sign(ctl, "aps", "us-east-1")
	ctl.Header.Set("X-Amz-Security-Token", "session")
	expect(t, h.do(ctl), 400, "ValidationException")
	foreign := httptest.NewRequest("GET", "/workspaces/"+id+"/api/v1/query?query=up", nil)
	foreign.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261106/us-east-1/aps/aws4_request, SignedHeaders=host, Signature=0")
	expect(t, h.do(foreign), 403, "AccessDeniedException")
	post := h.ampData("us-east-1", "POST", "/workspaces/"+id+"/api/v1/query", []byte("query=1&time=1793966400.5"), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if post.status != 200 || !strings.Contains(post.raw, `[1793966400.5,"1"]`) {
		t.Fatal(post.raw)
	}
	// The control-plane operations that stay unbound answer 501.
	expect(t, h.rest("amp", "GET", "/workspaces/"+id+"/logging", nil), 501, "UnknownOperationException")
}

func TestManagedPrometheusLegacyRuleNamespaceRowsAreReported(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	id := ampWorkspaceID(t, h, "us-east-1")
	// The previous release accepted any text with a line starting groups:.
	legacy := "groups:\n  - name: old\n    rules:\n      - alert: A\n        expr: up\n        severity: page\n"
	var arn string
	if err := h.db.QueryRow("SELECT arn FROM aws_catalog_resources WHERE kind='workspace'").Scan(&arn); err != nil {
		t.Fatal(err)
	}
	inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('amp','us-east-1','ruleGroupsNamespace','%s','old','old','%s','{"createdAt":"2026-11-06T12:00:00Z","data":"%s","modifiedAt":"2026-11-06T12:00:00Z","name":"old","status":{"statusCode":"ACTIVE"}}','{}',99,1)`,
		id, strings.Replace(arn, "workspace/", "rulegroupsnamespace/", 1)+"/old", ampB64(legacy)))
	inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('amp','us-east-1','ruleGroupsNamespace','%s','ok','ok','%s','{"createdAt":"2026-11-06T12:00:00Z","data":"%s","modifiedAt":"2026-11-06T12:00:00Z","name":"ok","status":{"statusCode":"ACTIVE"}}','{}',100,1)`,
		id, strings.Replace(arn, "workspace/", "rulegroupsnamespace/", 1)+"/ok", ampB64(`{"groups": [{"name": "g", "rules": [{"alert": "B", "expr": "rate(up[5m]) > 0"}]}]}`)))
	engine, err := New(h.db, h.engine.cfg, []*Service{managedPrometheus})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	h.now = h.now.Add(2 * time.Minute)
	r := h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/rules", nil, nil)
	if r.status != 200 || !strings.Contains(r.raw, `rule groups namespace old is not evaluated`) || !strings.Contains(r.raw, `"health":"err"`) || !strings.Contains(r.raw, "functions such as rate") {
		t.Fatal(r.raw)
	}
	expect(t, h.rest("amp", "GET", "/workspaces/"+id+"/rulegroupsnamespaces/old", nil), 200, "")
}

func TestManagedPrometheusDataPlaneNeedsTheService(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	other := newHarness(t, resourceGroups)
	for _, engine := range []*Engine{h.engine, other.engine} {
		req := httptest.NewRequest("GET", "/workspaces/ws-1/api/v1/rules", nil)
		sign(req, "aps", "us-east-1")
		recorder := httptest.NewRecorder()
		served := engine.serveManagedPrometheus(recorder, req)
		if served != (engine == h.engine) {
			t.Fatal(served)
		}
	}
	// A query body that cannot be read as a form is refused.
	id := ampWorkspaceID(t, h, "us-east-1")
	r := h.ampData("us-east-1", "POST", "/workspaces/"+id+"/api/v1/query", []byte("query=%zz"), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	expect(t, r, 400, "")
}

func TestManagedPrometheusRulesBeforeTheFirstEvaluation(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	// Written half a second after 12:00:00, the one-minute group's first
	// evaluation is at 12:01:00, so at 12:00:30 nothing has been evaluated.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 500_000_000, time.UTC)
	id := ampWorkspaceID(t, h, "us-east-1")
	expect(t, h.rest("amp", "POST", "/workspaces/"+id+"/rulegroupsnamespaces", map[string]any{"name": "ops", "data": ampB64(ampRulesFixture)}), 202, "")
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "up"}}, [][2]float64{{0, float64(h.now.UnixMilli())}}})), 200, "")
	h.now = time.Date(2026, 11, 6, 12, 0, 30, 0, time.UTC)
	r := h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/rules", nil, nil)
	var body struct {
		Data struct {
			Groups []struct {
				LastEvaluation string           `json:"lastEvaluation"`
				Rules          []map[string]any `json:"rules"`
			} `json:"groups"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(r.raw), &body); err != nil || len(body.Data.Groups) != 1 {
		t.Fatal(r.raw)
	}
	g := body.Data.Groups[0]
	alert := g.Rules[0]
	if g.LastEvaluation != "0001-01-01T00:00:00Z" || alert["type"] != "alerting" || alert["health"] != "unknown" || alert["state"] != "inactive" || alert["lastEvaluation"] != "0001-01-01T00:00:00Z" {
		t.Fatal(r.raw)
	}
	a := h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/alerts", nil, nil)
	if !strings.Contains(a.raw, `"alerts":[]`) {
		t.Fatal(a.raw)
	}
	// At the first slot the rule is evaluated and the alert is pending.
	h.now = time.Date(2026, 11, 6, 12, 1, 0, 0, time.UTC)
	a = h.ampData("us-east-1", "GET", "/workspaces/"+id+"/api/v1/alerts", nil, nil)
	if !strings.Contains(a.raw, `"state":"pending"`) || !strings.Contains(a.raw, `"activeAt":"2026-11-06T12:01:00Z"`) {
		t.Fatal(a.raw)
	}
}

func TestManagedPrometheusConcurrentRemoteWrites(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	id := ampWorkspaceID(t, h, "us-east-1")
	now := h.now.UnixMilli()
	var wg sync.WaitGroup
	statuses := make([]int, 16)
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "up"}, {"i", fmt.Sprint(i % 4)}}, [][2]float64{{1, float64(now - int64(i))}}})
			statuses[i] = h.ampWrite("us-east-1", id, req).status
		}()
	}
	wg.Wait()
	for _, status := range statuses {
		if status != 200 {
			t.Fatal(statuses)
		}
	}
	if ampCount(t, h, "aws_amp_series") != 4 || ampCount(t, h, "aws_amp_samples") != 16 {
		t.Fatal("concurrent writes lost samples")
	}
}

func TestManagedPrometheusRetentionAppliesOnRead(t *testing.T) {
	h := newHarness(t, managedPrometheus)
	id := ampWorkspaceID(t, h, "us-east-1")
	at := h.now.UnixMilli()
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "up"}}, [][2]float64{{1, float64(at)}}})), 200, "")
	h.now = h.now.Add(ampRetention + time.Minute)
	q := h.ampQueryAt("us-east-1", id, "up", fmt.Sprintf("&time=%d", at/1000))
	if !strings.Contains(q.raw, `"result":[]`) {
		t.Fatal(q.raw)
	}
	// The next write deletes the expired samples.
	expect(t, h.ampWrite("us-east-1", id, ampWriteRequest(ampTestSeries{[][2]string{{"__name__", "up"}}, [][2]float64{{1, float64(h.now.UnixMilli())}}})), 200, "")
	if ampCount(t, h, "aws_amp_samples") != 1 {
		t.Fatal("expired samples were kept")
	}
}
