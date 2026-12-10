package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type arcHarness struct {
	*harness
	cluster string
	panel   string // default control panel
}

func newARC(t *testing.T) *arcHarness {
	t.Helper()
	h := &arcHarness{harness: newHarness(t, recoveryControl, recoveryCluster)}
	cluster := h.cp("POST", "/cluster", map[string]any{"ClusterName": "arc"})
	expect(t, cluster, 200, "")
	h.cluster = str(cluster.body["Cluster"].(map[string]any)["ClusterArn"])
	panels := h.cp("GET", "/controlpanels?ClusterArn="+url.QueryEscape(h.cluster), nil)
	expect(t, panels, 200, "")
	h.panel = str(panels.body["ControlPanels"].([]any)[0].(map[string]any)["ControlPanelArn"])
	return h
}

func (h *arcHarness) cp(method, path string, in any) reply {
	h.t.Helper()
	return h.rest(arcConfigModel, method, path, in)
}

func (h *arcHarness) dp(op string, in any) reply {
	h.t.Helper()
	return h.json1(arcClusterModel, op, in)
}

func esc(arn string) string { return url.PathEscape(arn) }

func (h *arcHarness) control(name string) string {
	h.t.Helper()
	r := h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": h.panel, "RoutingControlName": name})
	expect(h.t, r, 200, "")
	return str(r.body["RoutingControl"].(map[string]any)["RoutingControlArn"])
}

func (h *arcHarness) assertion(name string, threshold int, wait int, controls ...string) string {
	h.t.Helper()
	list := make([]any, len(controls))
	for i, c := range controls {
		list[i] = c
	}
	r := h.cp("POST", "/safetyrule", map[string]any{"AssertionRule": map[string]any{"ControlPanelArn": h.panel, "Name": name,
		"AssertedControls": list, "RuleConfig": map[string]any{"Type": "ATLEAST", "Threshold": threshold, "Inverted": false}, "WaitPeriodMs": wait}})
	expect(h.t, r, 200, "")
	return str(r.body["AssertionRule"].(map[string]any)["SafetyRuleArn"])
}

func (h *arcHarness) gating(name string, gates, targets []string, wait int) string {
	h.t.Helper()
	asAny := func(in []string) []any {
		out := make([]any, len(in))
		for i, v := range in {
			out[i] = v
		}
		return out
	}
	r := h.cp("POST", "/safetyrule", map[string]any{"GatingRule": map[string]any{"ControlPanelArn": h.panel, "Name": name,
		"GatingControls": asAny(gates), "TargetControls": asAny(targets), "RuleConfig": map[string]any{"Type": "OR", "Threshold": 1, "Inverted": false}, "WaitPeriodMs": wait}})
	expect(h.t, r, 200, "")
	return str(r.body["GatingRule"].(map[string]any)["SafetyRuleArn"])
}

func (h *arcHarness) state(arn string) string {
	h.t.Helper()
	r := h.dp("GetRoutingControlState", map[string]any{"RoutingControlArn": arn})
	expect(h.t, r, 200, "")
	return str(r.body["RoutingControlState"])
}

func (h *arcHarness) set(arn, state string, override ...string) reply {
	h.t.Helper()
	in := map[string]any{"RoutingControlArn": arn, "RoutingControlState": state}
	if len(override) > 0 {
		list := make([]any, len(override))
		for i, o := range override {
			list[i] = o
		}
		in["SafetyRulesToOverride"] = list
	}
	return h.dp("UpdateRoutingControlState", in)
}

func (h *arcHarness) batch(override []string, pairs ...string) reply {
	h.t.Helper()
	var entries []any
	for i := 0; i < len(pairs); i += 2 {
		entries = append(entries, map[string]any{"RoutingControlArn": pairs[i], "RoutingControlState": pairs[i+1]})
	}
	in := map[string]any{"UpdateRoutingControlStateEntries": entries}
	if override != nil {
		list := make([]any, len(override))
		for i, o := range override {
			list[i] = o
		}
		in["SafetyRulesToOverride"] = list
	}
	return h.dp("UpdateRoutingControlStates", in)
}

// snapshot renders every ARC table so a refused call can be shown to change nothing.
func (h *arcHarness) snapshot() string {
	h.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT * FROM aws_arc_control_panels ORDER BY seq",
		"SELECT * FROM aws_arc_routing_controls ORDER BY seq",
		"SELECT * FROM aws_arc_safety_rules ORDER BY seq",
		"SELECT * FROM aws_arc_rule_controls ORDER BY rule_arn, role, ordinal",
		"SELECT service,kind,arn,document,tags FROM aws_catalog_resources WHERE service LIKE 'route53-recovery%' ORDER BY seq",
		"SELECT * FROM aws_catalog_idempotency ORDER BY token",
	} {
		rows, err := h.db.Query(query)
		if err != nil {
			h.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			pointers := make([]any, len(cols))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				h.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
	}
	return out.String()
}

func (h *arcHarness) reopen() {
	h.t.Helper()
	engine, err := New(h.db, h.engine.cfg, []*Service{recoveryControl, recoveryCluster})
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = engine
}

func TestARCRoutingControlWorkflowOverTheWire(t *testing.T) {
	h := newARC(t)
	// The cluster owns a default control panel from creation.
	panel := h.cp("GET", "/controlpanel/"+esc(h.panel), nil)
	expect(t, panel, 200, "")
	doc := panel.body["ControlPanel"].(map[string]any)
	if doc["DefaultControlPanel"] != true || doc["Name"] != "DefaultControlPanel" || doc["Status"] != "DEPLOYED" || doc["ClusterArn"] != h.cluster || doc["Owner"] != "000000000000" || fmt.Sprint(doc["RoutingControlCount"]) != "0" {
		t.Fatalf("default control panel: %v", doc)
	}
	if !strings.HasPrefix(h.panel, "arn:aws:route53-recovery-control::000000000000:controlpanel/") {
		t.Fatalf("panel ARN %s", h.panel)
	}
	us, eu := h.control("us"), h.control("eu")
	if !strings.HasPrefix(us, h.panel+"/routingcontrol/") {
		t.Fatalf("routing control ARN %s", us)
	}
	if h.state(us) != "Off" {
		t.Fatal("a new routing control starts Off")
	}
	rule := h.assertion("one-region", 1, 0, us, eu)
	if !strings.HasPrefix(rule, h.panel+"/safetyrule/") {
		t.Fatalf("rule ARN %s", rule)
	}
	// ATLEAST 1 must hold after the change: the first control may turn On, and
	// the last On control cannot be turned Off again.
	expect(t, h.set(us, "On"), 200, "")
	blocked := h.set(us, "Off")
	expect(t, blocked, 400, "ConflictException")
	if blocked.body["resourceId"] != rule || blocked.body["resourceType"] != "SafetyRule" || !strings.Contains(str(blocked.body["message"]), rule) {
		t.Fatalf("blocked update names the rule: %v", blocked.body)
	}
	if h.state(us) != "On" {
		t.Fatal("a blocked update changed the state")
	}
	expect(t, h.set(eu, "On"), 200, "")
	expect(t, h.set(us, "Off"), 200, "")
	list := h.dp("ListRoutingControls", map[string]any{"ControlPanelArn": h.panel})
	expect(t, list, 200, "")
	entries := list.body["RoutingControls"].([]any)
	if len(entries) != 2 {
		t.Fatalf("data plane list: %v", list.body)
	}
	first := entries[0].(map[string]any)
	if first["RoutingControlName"] != "us" || first["RoutingControlState"] != "Off" || first["ControlPanelName"] != "DefaultControlPanel" || first["Owner"] != "000000000000" || first["ControlPanelArn"] != h.panel {
		t.Fatalf("data plane entry: %v", first)
	}
	// The control plane reflects the count and the rule in the same state.
	if got := h.cp("GET", "/controlpanel/"+esc(h.panel), nil).body["ControlPanel"].(map[string]any)["RoutingControlCount"]; fmt.Sprint(got) != "2" {
		t.Fatalf("routing control count %v", got)
	}
	described := h.cp("GET", "/safetyrule/"+esc(rule), nil)
	expect(t, described, 200, "")
	rd := described.body["AssertionRule"].(map[string]any)
	cfg := rd["RuleConfig"].(map[string]any)
	if rd["Name"] != "one-region" || rd["Status"] != "DEPLOYED" || fmt.Sprint(rd["WaitPeriodMs"]) != "0" || cfg["Type"] != "ATLEAST" || fmt.Sprint(cfg["Threshold"]) != "1" || cfg["Inverted"] != false ||
		!reflect.DeepEqual(rd["AssertedControls"], []any{us, eu}) || described.body["GatingRule"] != nil {
		t.Fatalf("rule: %v", rd)
	}
	listed := h.cp("GET", "/controlpanel/"+esc(h.panel)+"/safetyrules", nil)
	expect(t, listed, 200, "")
	if rules := listed.body["SafetyRules"].([]any); len(rules) != 1 || rules[0].(map[string]any)["ASSERTION"] == nil {
		t.Fatalf("rule list: %v", listed.body)
	}
	// Dependencies are released from the leaf up.
	expect(t, h.cp("DELETE", "/routingcontrol/"+esc(us), nil), 409, "ConflictException")
	expect(t, h.cp("DELETE", "/safetyrule/"+esc(rule), nil), 200, "")
	expect(t, h.cp("DELETE", "/routingcontrol/"+esc(us), nil), 200, "")
	expect(t, h.dp("GetRoutingControlState", map[string]any{"RoutingControlArn": us}), 400, "ResourceNotFoundException")
}

func TestARCGatingRuleAndOverrides(t *testing.T) {
	h := newARC(t)
	gate, target, other := h.control("gate"), h.control("target"), h.control("other")
	rule := h.gating("switch", []string{gate}, []string{target}, 0)
	gr := h.cp("GET", "/safetyrule/"+esc(rule), nil).body["GatingRule"].(map[string]any)
	if !reflect.DeepEqual(gr["GatingControls"], []any{gate}) || !reflect.DeepEqual(gr["TargetControls"], []any{target}) {
		t.Fatalf("gating rule: %v", gr)
	}
	// With the gate Off the target is locked; an ungoverned control is not.
	expect(t, h.set(target, "On"), 400, "ConflictException")
	expect(t, h.set(other, "On"), 200, "")
	// A gate is read before the request, so one call cannot open it and pass it.
	expect(t, h.batch(nil, gate, "On", target, "On"), 400, "ConflictException")
	if h.state(gate) != "Off" || h.state(target) != "Off" {
		t.Fatal("a blocked batch changed a state")
	}
	expect(t, h.set(gate, "On"), 200, "")
	expect(t, h.set(target, "On"), 200, "")
	// Break glass: close the gate, then override it to change the target.
	expect(t, h.set(gate, "Off"), 200, "")
	expect(t, h.set(target, "Off"), 400, "ConflictException")
	expect(t, h.set(target, "Off", rule), 200, "")
	if h.state(target) != "Off" {
		t.Fatal("the override did not change the state")
	}
	// An override must name a rule of the same panel that exists.
	missing := strings.Replace(rule, "/safetyrule/", "/safetyrule/f", 1)[:len(rule)]
	expect(t, h.set(target, "On", missing), 400, "ResourceNotFoundException")
	second := h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "second"})
	expect(t, second, 200, "")
	secondPanel := str(second.body["ControlPanel"].(map[string]any)["ControlPanelArn"])
	foreign := h.cp("POST", "/safetyrule", map[string]any{"GatingRule": map[string]any{"ControlPanelArn": secondPanel, "Name": "x", "WaitPeriodMs": 0,
		"GatingControls": []any{}, "TargetControls": []any{}, "RuleConfig": map[string]any{"Type": "OR", "Threshold": 1, "Inverted": false}}})
	expect(t, foreign, 400, "ValidationException")
	before := h.snapshot()
	expect(t, h.set(target, "On", "arn:aws:route53-recovery-control::000000000000:controlpanel/"+strings.Repeat("a", 32)+"/safetyrule/"+strings.Repeat("b", 32)), 400, "")
	expect(t, h.set(target, "On", "not-an-arn"), 400, "ValidationException")
	if h.snapshot() != before {
		t.Fatal("a refused override changed state")
	}
}

func TestARCInvertedAndBoundaryRuleTypes(t *testing.T) {
	cases := []struct {
		ruleType  string
		threshold int64
		inverted  bool
		on, total int
		want      bool
	}{
		{"ATLEAST", 2, false, 1, 3, false}, {"ATLEAST", 2, false, 2, 3, true}, {"ATLEAST", 2, true, 2, 3, false},
		{"AND", 0, false, 3, 3, true}, {"AND", 0, false, 2, 3, false}, {"AND", 0, true, 2, 3, true},
		{"OR", 0, false, 0, 3, false}, {"OR", 9, false, 1, 3, true}, {"OR", 0, true, 0, 3, true},
	}
	for _, c := range cases {
		if got := arcRuleHolds(c.ruleType, c.threshold, c.inverted, c.on, c.total); got != c.want {
			t.Errorf("%+v = %v", c, got)
		}
	}
	// AND and OR ignore Threshold: the same rule behaves alike for any value.
	if arcRuleHolds("AND", 1, false, 2, 2) != arcRuleHolds("AND", 99, false, 2, 2) {
		t.Fatal("AND consulted Threshold")
	}
	if arcRuleHolds("bogus", 0, false, 1, 1) || !arcRuleHolds("bogus", 0, true, 1, 1) {
		t.Fatal("unknown type must not hold unless negated")
	}
}

func TestARCBatchUpdatesAreAtomic(t *testing.T) {
	h := newARC(t)
	a, b := h.control("a"), h.control("b")
	h.assertion("some", 1, 0, a, b)
	expect(t, h.batch(nil, a, "On", b, "On"), 200, "")
	before := h.snapshot()
	// Turning both Off breaks the assertion: neither entry may be applied.
	expect(t, h.batch(nil, a, "Off", b, "Off"), 400, "ConflictException")
	// One missing entry refuses the whole request.
	ghost := strings.Replace(a, a[len(a)-32:], strings.Repeat("0", 32), 1)
	missing := h.batch(nil, a, "Off", ghost, "On")
	expect(t, missing, 400, "ResourceNotFoundException")
	if missing.body["resourceId"] != ghost || missing.body["resourceType"] != "RoutingControl" {
		t.Fatalf("missing control: %v", missing.body)
	}
	if h.snapshot() != before || h.state(a) != "On" || h.state(b) != "On" {
		t.Fatal("a refused batch changed state")
	}
	// Validation: duplicates, an empty list, too many entries and mixed panels.
	expect(t, h.batch(nil, a, "On", a, "Off"), 400, "ValidationException")
	expect(t, h.dp("UpdateRoutingControlStates", map[string]any{"UpdateRoutingControlStateEntries": []any{}}), 400, "ValidationException")
	var many []string
	for i := 0; i < 11; i++ {
		many = append(many, fmt.Sprintf("arn:aws:route53-recovery-control::000000000000:controlpanel/%032x/routingcontrol/%032x", 1, i), "On")
	}
	tooMany := h.batch(nil, many...)
	expect(t, tooMany, 400, "ServiceLimitExceededException")
	if tooMany.body["limitCode"] == nil || tooMany.body["serviceCode"] != "route53-recovery-cluster" {
		t.Fatalf("limit exception members: %v", tooMany.body)
	}
	second := h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "two"})
	secondPanel := str(second.body["ControlPanel"].(map[string]any)["ControlPanelArn"])
	c := h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": secondPanel, "RoutingControlName": "c"})
	expect(t, c, 200, "")
	other := str(c.body["RoutingControl"].(map[string]any)["RoutingControlArn"])
	expect(t, h.batch(nil, a, "On", other, "On"), 400, "ValidationException")
	if h.snapshot() == "" || h.state(other) != "Off" {
		t.Fatal("a mixed-panel batch changed state")
	}
	// Ten entries are the documented ceiling and succeed.
	var ten []string
	for i := 0; i < 10; i++ {
		ten = append(ten, h.control(fmt.Sprintf("n%d", i)), "On")
	}
	expect(t, h.batch(nil, ten...), 200, "")
}

func TestARCWaitPeriodIsEvaluatedAgainstTheEngineClock(t *testing.T) {
	h := newARC(t)
	a, b := h.control("a"), h.control("b")
	rule := h.assertion("slow", 1, 5000, a, b)
	expect(t, h.set(a, "On"), 200, "")
	// Within the wait period any request that touches a governed control fails.
	h.now = h.now.Add(4999 * time.Millisecond)
	expect(t, h.set(b, "On"), 400, "ConflictException")
	expect(t, h.set(a, "On"), 400, "ConflictException")
	if h.state(b) != "Off" {
		t.Fatal("a request inside the wait period changed state")
	}
	h.now = h.now.Add(time.Millisecond)
	expect(t, h.set(b, "On"), 200, "")
	// A restart keeps the wait: the last change is stored, not a timer.
	h.reopen()
	expect(t, h.set(a, "Off"), 400, "ConflictException")
	// An override skips the wait, and the change it makes starts a new wait.
	h.now = h.now.Add(4999 * time.Millisecond)
	expect(t, h.set(a, "Off", rule), 200, "")
	h.now = h.now.Add(time.Millisecond)
	// The first change's wait is over, but the overridden change restarted it.
	expect(t, h.set(b, "On"), 400, "ConflictException")
	h.now = h.now.Add(5 * time.Second)
	expect(t, h.set(a, "On"), 200, "")
	expect(t, h.set(a, "Off", rule), 200, "")
	// The clock moving backwards never shortens a wait.
	h.now = h.now.Add(-time.Hour)
	expect(t, h.set(b, "Off", rule), 200, "")
	// A rule that is not touched is never consulted.
	c := h.control("c")
	expect(t, h.set(c, "On"), 200, "")
	// Updating WaitPeriodMs applies to the next request.
	update := h.cp("PUT", "/safetyrule", map[string]any{"AssertionRuleUpdate": map[string]any{"SafetyRuleArn": rule, "Name": "slow", "WaitPeriodMs": 0}})
	expect(t, update, 200, "")
	expect(t, h.set(a, "On"), 200, "")
}

func TestARCStateAndRulesSurviveRestartAndKeepTeamIsolationOfRegions(t *testing.T) {
	h := newARC(t)
	a, b := h.control("a"), h.control("b")
	rule := h.assertion("keep", 1, 0, a, b)
	expect(t, h.set(a, "On"), 200, "")
	h.reopen()
	if h.state(a) != "On" || h.state(b) != "Off" {
		t.Fatal("states were lost across the restart")
	}
	expect(t, h.set(a, "Off"), 400, "ConflictException")
	// The service is global: another simulator Region reads the same state.
	req := newJSONRequest(h.harness, arcClusterModel, "GetRoutingControlState", []byte(`{"RoutingControlArn":"`+a+`"}`), "ap-northeast-1")
	read := h.do(req)
	expect(t, read, 200, "")
	if read.body["RoutingControlState"] != "On" {
		t.Fatalf("Region read: %v", read.body)
	}
	// A Region the simulator does not serve is refused and changes nothing.
	before := h.snapshot()
	bad := h.do(newJSONRequest(h.harness, arcClusterModel, "UpdateRoutingControlState", []byte(`{"RoutingControlArn":"`+b+`","RoutingControlState":"On"}`), "eu-central-1"))
	expect(t, bad, 400, "ValidationException")
	if h.snapshot() != before {
		t.Fatal("an unsupported Region changed state")
	}
	if got := h.cp("GET", "/safetyrule/"+esc(rule), nil); got.status != 200 {
		t.Fatalf("rule after restart: %s", got.raw)
	}
}

func TestARCEnforcesDocumentedQuotas(t *testing.T) {
	h := newARC(t)
	// 2 clusters per account: the default control panel does not count toward the cluster quota.
	expect(t, h.cp("POST", "/cluster", map[string]any{"ClusterName": "second"}), 200, "")
	expect(t, h.cp("POST", "/cluster", map[string]any{"ClusterName": "third"}), 402, "ServiceQuotaExceededException")
	// 100 routing controls per control panel.
	for i := 0; i < arcControlsPerPanel; i++ {
		h.control(fmt.Sprintf("c%d", i))
	}
	expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": h.panel, "RoutingControlName": "one-more"}), 402, "ServiceQuotaExceededException")
	// 50 control panels per cluster, the default one included.
	for i := 1; i < arcPanelsPerCluster; i++ {
		expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": fmt.Sprintf("p%d", i)}), 200, "")
	}
	expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "extra"}), 402, "ServiceQuotaExceededException")
	// 20 safety rules per control panel, and 300 routing controls per cluster.
	panels := h.cp("GET", "/controlpanels?ClusterArn="+url.QueryEscape(h.cluster)+"&MaxResults=3", nil)
	expect(t, panels, 200, "")
	list := panels.body["ControlPanels"].([]any)
	two := str(list[1].(map[string]any)["ControlPanelArn"])
	three := str(list[2].(map[string]any)["ControlPanelArn"])
	var members []any
	for i := 0; i < arcControlsPerPanel; i++ {
		r := h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": two, "RoutingControlName": fmt.Sprintf("d%d", i)})
		expect(t, r, 200, "")
		if i < 2 {
			members = append(members, str(r.body["RoutingControl"].(map[string]any)["RoutingControlArn"]))
		}
	}
	for i := 0; i < arcControlsPerPanel; i++ {
		expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": three, "RoutingControlName": fmt.Sprintf("e%d", i)}), 200, "")
	}
	expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": str(list[2].(map[string]any)["ControlPanelArn"]), "RoutingControlName": "over"}), 402, "ServiceQuotaExceededException")
	for i := 0; i < arcRulesPerPanel; i++ {
		expect(t, h.cp("POST", "/safetyrule", map[string]any{"AssertionRule": map[string]any{"ControlPanelArn": two, "Name": fmt.Sprintf("r%d", i), "AssertedControls": members, "WaitPeriodMs": 0,
			"RuleConfig": map[string]any{"Type": "ATLEAST", "Threshold": 1, "Inverted": false}}}), 200, "")
	}
	over := h.cp("POST", "/safetyrule", map[string]any{"AssertionRule": map[string]any{"ControlPanelArn": two, "Name": "over", "AssertedControls": members, "WaitPeriodMs": 0,
		"RuleConfig": map[string]any{"Type": "ATLEAST", "Threshold": 1, "Inverted": false}}})
	// CreateSafetyRule models no quota exception; the limit is a ValidationException.
	expect(t, over, 400, "ValidationException")
}

func TestARCSafetyRuleValidation(t *testing.T) {
	h := newARC(t)
	a, b := h.control("a"), h.control("b")
	rule := func(spec map[string]any) reply {
		return h.cp("POST", "/safetyrule", map[string]any{"AssertionRule": spec})
	}
	base := func() map[string]any {
		return map[string]any{"ControlPanelArn": h.panel, "Name": "r", "AssertedControls": []any{a, b}, "WaitPeriodMs": 0,
			"RuleConfig": map[string]any{"Type": "ATLEAST", "Threshold": 1, "Inverted": false}}
	}
	before := h.snapshot()
	expect(t, h.cp("POST", "/safetyrule", map[string]any{}), 400, "ValidationException")
	expect(t, h.cp("POST", "/safetyrule", map[string]any{"AssertionRule": base(), "GatingRule": map[string]any{}}), 400, "ValidationException")
	for name, mutate := range map[string]func(map[string]any){
		"threshold zero":     func(s map[string]any) { s["RuleConfig"].(map[string]any)["Threshold"] = 0 },
		"threshold over":     func(s map[string]any) { s["RuleConfig"].(map[string]any)["Threshold"] = 3 },
		"negative threshold": func(s map[string]any) { s["RuleConfig"].(map[string]any)["Threshold"] = -1 },
		"duplicate control":  func(s map[string]any) { s["AssertedControls"] = []any{a, a} },
		"no controls":        func(s map[string]any) { s["AssertedControls"] = []any{} },
		"bad control arn":    func(s map[string]any) { s["AssertedControls"] = []any{h.panel} },
		"negative wait":      func(s map[string]any) { s["WaitPeriodMs"] = -1 },
		"huge wait":          func(s map[string]any) { s["WaitPeriodMs"] = arcMaxWaitMs + 1 },
		"bad type":           func(s map[string]any) { s["RuleConfig"].(map[string]any)["Type"] = "XOR" },
		"bad panel arn":      func(s map[string]any) { s["ControlPanelArn"] = h.cluster },
	} {
		spec := base()
		mutate(spec)
		expect(t, rule(spec), 400, "ValidationException")
		_ = name
	}
	missing := base()
	missing["AssertedControls"] = []any{a, strings.Replace(b, b[len(b)-32:], strings.Repeat("f", 32), 1)}
	expect(t, rule(missing), 400, "ValidationException")
	gone := base()
	gone["ControlPanelArn"] = strings.Replace(h.panel, h.panel[len(h.panel)-32:], strings.Repeat("e", 32), 1)
	expect(t, rule(gone), 400, "ValidationException")
	if h.snapshot() != before {
		t.Fatal("a refused rule changed state")
	}
	// A control of another panel cannot be asserted.
	second := h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "two"})
	secondPanel := str(second.body["ControlPanel"].(map[string]any)["ControlPanelArn"])
	foreign := h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": secondPanel, "RoutingControlName": "f"})
	foreignARN := str(foreign.body["RoutingControl"].(map[string]any)["RoutingControlArn"])
	cross := base()
	cross["AssertedControls"] = []any{a, foreignARN}
	expect(t, rule(cross), 400, "ValidationException")
	// A rule name is unique in its control panel, not in the cluster.
	expect(t, rule(base()), 200, "")
	expect(t, rule(base()), 400, "ValidationException")
	other := base()
	other["ControlPanelArn"] = secondPanel
	other["AssertedControls"] = []any{foreignARN}
	expect(t, rule(other), 200, "")
	// Updates change only the name and the wait period, and keep the rule type.
	created := h.cp("GET", "/controlpanel/"+esc(h.panel)+"/safetyrules", nil).body["SafetyRules"].([]any)[0].(map[string]any)["ASSERTION"].(map[string]any)
	arn := str(created["SafetyRuleArn"])
	expect(t, h.cp("PUT", "/safetyrule", map[string]any{"GatingRuleUpdate": map[string]any{"SafetyRuleArn": arn, "Name": "x", "WaitPeriodMs": 1}}), 400, "ValidationException")
	expect(t, h.cp("PUT", "/safetyrule", map[string]any{}), 400, "ValidationException")
	expect(t, h.cp("PUT", "/safetyrule", map[string]any{"AssertionRuleUpdate": map[string]any{"SafetyRuleArn": arn, "Name": "x", "WaitPeriodMs": -5}}), 400, "ValidationException")
	h.assertion("taken", 1, 0, a)
	expect(t, h.cp("PUT", "/safetyrule", map[string]any{"AssertionRuleUpdate": map[string]any{"SafetyRuleArn": arn, "Name": "taken", "WaitPeriodMs": 1}}), 400, "ValidationException")
	ok := h.cp("PUT", "/safetyrule", map[string]any{"AssertionRuleUpdate": map[string]any{"SafetyRuleArn": arn, "Name": "renamed", "WaitPeriodMs": 250}})
	expect(t, ok, 200, "")
	updated := ok.body["AssertionRule"].(map[string]any)
	if updated["Name"] != "renamed" || fmt.Sprint(updated["WaitPeriodMs"]) != "250" || !reflect.DeepEqual(updated["AssertedControls"], []any{a, b}) {
		t.Fatalf("updated rule: %v", updated)
	}
	ghost := strings.Replace(arn, arn[len(arn)-32:], strings.Repeat("c", 32), 1)
	expect(t, h.cp("PUT", "/safetyrule", map[string]any{"AssertionRuleUpdate": map[string]any{"SafetyRuleArn": ghost, "Name": "x", "WaitPeriodMs": 1}}), 404, "ResourceNotFoundException")
	expect(t, h.cp("GET", "/safetyrule/"+esc(ghost), nil), 404, "ResourceNotFoundException")
	expect(t, h.cp("DELETE", "/safetyrule/"+esc(ghost), nil), 404, "ResourceNotFoundException")
	expect(t, h.cp("GET", "/safetyrule/"+esc(a), nil), 400, "ValidationException")
}

func TestARCControlPanelAndRoutingControlLifecycle(t *testing.T) {
	h := newARC(t)
	expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "café"}), 400, "ValidationException")
	created := h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "web"})
	expect(t, created, 200, "")
	doc := created.body["ControlPanel"].(map[string]any)
	panel := str(doc["ControlPanelArn"])
	if doc["DefaultControlPanel"] != false || doc["Name"] != "web" {
		t.Fatalf("panel: %v", doc)
	}
	renamed := h.cp("PUT", "/controlpanel", map[string]any{"ControlPanelArn": panel, "ControlPanelName": "web2"})
	expect(t, renamed, 200, "")
	expect(t, h.cp("PUT", "/controlpanel", map[string]any{"ControlPanelArn": panel, "ControlPanelName": "café"}), 400, "ValidationException")
	if got := h.cp("GET", "/controlpanel/"+esc(panel), nil).body["ControlPanel"].(map[string]any)["Name"]; got != "web2" {
		t.Fatalf("renamed panel %v", got)
	}
	// Routing controls: the cluster must host the panel; the default panel is used when none is named.
	rc := h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "RoutingControlName": "dflt"})
	expect(t, rc, 200, "")
	if got := rc.body["RoutingControl"].(map[string]any)["ControlPanelArn"]; got != h.panel {
		t.Fatalf("default panel not used: %v", got)
	}
	other := h.cp("POST", "/cluster", map[string]any{"ClusterName": "other"})
	otherCluster := str(other.body["Cluster"].(map[string]any)["ClusterArn"])
	expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": otherCluster, "ControlPanelArn": panel, "RoutingControlName": "x"}), 400, "ValidationException")
	expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": h.cluster, "RoutingControlName": "x"}), 400, "ValidationException")
	ghostPanel := strings.Replace(panel, panel[len(panel)-32:], strings.Repeat("d", 32), 1)
	expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": ghostPanel, "RoutingControlName": "x"}), 404, "ResourceNotFoundException")
	ghostCluster := strings.Replace(h.cluster, h.cluster[len(h.cluster)-12:], strings.Repeat("0", 12), 1)
	expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": ghostCluster, "RoutingControlName": "x"}), 404, "ResourceNotFoundException")
	expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": ghostCluster, "ControlPanelName": "x"}), 404, "ResourceNotFoundException")
	expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": panel, "ControlPanelName": "x"}), 400, "ValidationException")
	rcARN := str(rc.body["RoutingControl"].(map[string]any)["RoutingControlArn"])
	upd := h.cp("PUT", "/routingcontrol", map[string]any{"RoutingControlArn": rcARN, "RoutingControlName": "renamed"})
	expect(t, upd, 200, "")
	if upd.body["RoutingControl"].(map[string]any)["Name"] != "renamed" || h.cp("GET", "/routingcontrol/"+esc(rcARN), nil).body["RoutingControl"].(map[string]any)["Name"] != "renamed" {
		t.Fatalf("renamed routing control: %v", upd.body)
	}
	// Panels list by cluster and across the account.
	if got := h.cp("GET", "/controlpanels", nil).body["ControlPanels"].([]any); len(got) != 3 {
		t.Fatalf("account panels %d", len(got))
	}
	if got := h.cp("GET", "/controlpanels?ClusterArn="+url.QueryEscape(otherCluster), nil).body["ControlPanels"].([]any); len(got) != 1 {
		t.Fatalf("other cluster panels %d", len(got))
	}
	expect(t, h.cp("GET", "/controlpanels?ClusterArn="+url.QueryEscape(ghostCluster), nil), 404, "ResourceNotFoundException")
	// Deletion refusals.
	expect(t, h.cp("DELETE", "/controlpanel/"+esc(h.panel), nil), 409, "ConflictException")
	expect(t, h.cp("DELETE", "/controlpanel/"+esc(panel), nil), 200, "")
	expect(t, h.cp("DELETE", "/controlpanel/"+esc(panel), nil), 404, "ResourceNotFoundException")
	expect(t, h.cp("DELETE", "/cluster/"+esc(h.cluster), nil), 409, "ConflictException")
	expect(t, h.cp("DELETE", "/routingcontrol/"+esc(rcARN), nil), 200, "")
	if h.cp("DELETE", "/cluster/"+esc(h.cluster), nil).status != 200 {
		t.Fatal("an empty cluster must delete")
	}
	var rows int
	_ = h.db.QueryRow("SELECT count(*) FROM aws_arc_control_panels WHERE cluster_arn=?", h.cluster).Scan(&rows)
	if rows != 0 {
		t.Fatalf("cluster deletion left %d control panels", rows)
	}
}

func TestARCPanelWithRulesCannotBeDeleted(t *testing.T) {
	h := newARC(t)
	created := h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "web"})
	panel := str(created.body["ControlPanel"].(map[string]any)["ControlPanelArn"])
	c := h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": panel, "RoutingControlName": "c"})
	control := str(c.body["RoutingControl"].(map[string]any)["RoutingControlArn"])
	expect(t, h.cp("DELETE", "/controlpanel/"+esc(panel), nil), 409, "ConflictException")
	// Orphans are rejected by the schema itself, not only by the handlers.
	if _, err := h.db.Exec("DELETE FROM aws_arc_control_panels WHERE arn=?", panel); err == nil {
		t.Fatal("the schema allowed a panel with routing controls to be deleted")
	}
	if _, err := h.db.Exec("INSERT INTO aws_arc_routing_controls(arn,id,panel_arn,name,state,seq) VALUES('x','x','missing','n','Off',9999)"); err == nil {
		t.Fatal("the schema allowed a routing control without a panel")
	}
	if _, err := h.db.Exec("UPDATE aws_arc_routing_controls SET state='Maybe' WHERE arn=?", control); err == nil {
		t.Fatal("the schema allowed an unknown state")
	}
	h.cp("DELETE", "/routingcontrol/"+esc(control), nil)
	expect(t, h.cp("DELETE", "/controlpanel/"+esc(panel), nil), 200, "")
}

func TestARCIdempotentCreates(t *testing.T) {
	h := newARC(t)
	body := map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "idem", "ClientToken": "token-1"}
	first := h.cp("POST", "/controlpanel", body)
	expect(t, first, 200, "")
	again := h.cp("POST", "/controlpanel", body)
	expect(t, again, 200, "")
	if first.body["ControlPanel"].(map[string]any)["ControlPanelArn"] != again.body["ControlPanel"].(map[string]any)["ControlPanelArn"] {
		t.Fatal("a replayed client token created another panel")
	}
	if got := h.cp("GET", "/controlpanels?ClusterArn="+url.QueryEscape(h.cluster), nil).body["ControlPanels"].([]any); len(got) != 2 {
		t.Fatalf("panels after replay %d", len(got))
	}
	expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "different", "ClientToken": "token-1"}), 409, "ConflictException")
	rc := map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": h.panel, "RoutingControlName": "r", "ClientToken": "token-2"}
	r1, r2 := h.cp("POST", "/routingcontrol", rc), h.cp("POST", "/routingcontrol", rc)
	expect(t, r1, 200, "")
	expect(t, r2, 200, "")
	if !reflect.DeepEqual(r1.body, r2.body) {
		t.Fatalf("replayed routing control differs: %v %v", r1.body, r2.body)
	}
	a := h.control("a")
	rule := map[string]any{"AssertionRule": map[string]any{"ControlPanelArn": h.panel, "Name": "r", "AssertedControls": []any{a}, "WaitPeriodMs": 0,
		"RuleConfig": map[string]any{"Type": "ATLEAST", "Threshold": 1, "Inverted": false}}, "ClientToken": "token-3"}
	s1, s2 := h.cp("POST", "/safetyrule", rule), h.cp("POST", "/safetyrule", rule)
	expect(t, s1, 200, "")
	expect(t, s2, 200, "")
	if !reflect.DeepEqual(s1.body, s2.body) {
		t.Fatalf("replayed rule differs: %v %v", s1.body, s2.body)
	}
	// A token whose resource was deleted is reported, not recreated silently.
	arn := str(s1.body["AssertionRule"].(map[string]any)["SafetyRuleArn"])
	expect(t, h.cp("DELETE", "/safetyrule/"+esc(arn), nil), 200, "")
	expect(t, h.cp("POST", "/safetyrule", rule), 400, "ValidationException")
	// A token is remembered across a restart.
	h.reopen()
	expect(t, h.cp("POST", "/controlpanel", body), 200, "")
}

func TestARCTagsOnPanelsAndRules(t *testing.T) {
	h := newARC(t)
	created := h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "tagged", "Tags": map[string]any{"team": "a"}})
	expect(t, created, 200, "")
	panel := str(created.body["ControlPanel"].(map[string]any)["ControlPanelArn"])
	tags := func(arn string) map[string]any {
		r := h.cp("GET", "/tags/"+esc(arn), nil)
		expect(t, r, 200, "")
		return r.body["Tags"].(map[string]any)
	}
	if !reflect.DeepEqual(tags(panel), map[string]any{"team": "a"}) {
		t.Fatalf("tags %v", tags(panel))
	}
	expect(t, h.cp("POST", "/tags/"+esc(panel), map[string]any{"Tags": map[string]any{"k": "v"}}), 200, "")
	expect(t, h.cp("DELETE", "/tags/"+esc(panel)+"?TagKeys=team", nil), 200, "")
	if !reflect.DeepEqual(tags(panel), map[string]any{"k": "v"}) {
		t.Fatalf("tags after update %v", tags(panel))
	}
	a := h.control("a")
	rule := h.cp("POST", "/safetyrule", map[string]any{"AssertionRule": map[string]any{"ControlPanelArn": h.panel, "Name": "t", "AssertedControls": []any{a}, "WaitPeriodMs": 0,
		"RuleConfig": map[string]any{"Type": "ATLEAST", "Threshold": 1, "Inverted": false}}, "Tags": map[string]any{"r": "1"}})
	expect(t, rule, 200, "")
	ruleARN := str(rule.body["AssertionRule"].(map[string]any)["SafetyRuleArn"])
	if !reflect.DeepEqual(tags(ruleARN), map[string]any{"r": "1"}) {
		t.Fatalf("rule tags %v", tags(ruleARN))
	}
	expect(t, h.cp("POST", "/tags/"+esc(ruleARN), map[string]any{"Tags": map[string]any{"s": "2"}}), 200, "")
	// Clusters keep the generic tag implementation.
	expect(t, h.cp("POST", "/tags/"+esc(h.cluster), map[string]any{"Tags": map[string]any{"c": "1"}}), 200, "")
	if !reflect.DeepEqual(tags(h.cluster), map[string]any{"c": "1"}) {
		t.Fatalf("cluster tags %v", tags(h.cluster))
	}
	expect(t, h.cp("POST", "/tags/"+esc(a), map[string]any{"Tags": map[string]any{"x": "y"}}), 400, "ValidationException")
	expect(t, h.cp("POST", "/tags/not-an-arn", map[string]any{"Tags": map[string]any{"x": "y"}}), 400, "ValidationException")
	ghost := strings.Replace(panel, panel[len(panel)-32:], strings.Repeat("9", 32), 1)
	expect(t, h.cp("GET", "/tags/"+esc(ghost), nil), 404, "ResourceNotFoundException")
	// The fifty-tag ceiling is enforced and nothing is stored on refusal.
	big := map[string]any{}
	for i := 0; i < maxTagsPerResource+1; i++ {
		big[fmt.Sprintf("k%d", i)] = "v"
	}
	before := h.snapshot()
	expect(t, h.cp("POST", "/tags/"+esc(panel), map[string]any{"Tags": big}), 400, "")
	expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "many", "Tags": big}), 400, "")
	if h.snapshot() != before {
		t.Fatal("a refused tag request changed state")
	}
}

func TestARCPagination(t *testing.T) {
	h := newARC(t)
	var controls []string
	for i := 0; i < 5; i++ {
		controls = append(controls, h.control(fmt.Sprintf("c%d", i)))
		h.assertion(fmt.Sprintf("r%d", i), 1, 0, controls[i])
	}
	for i := 0; i < 2; i++ {
		expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": fmt.Sprintf("p%d", i)}), 200, "")
	}
	pages := func(path, member string, call func(token string) reply) int {
		seen, token := 0, ""
		for {
			r := call(token)
			expect(t, r, 200, "")
			seen += len(r.body[member].([]any))
			if r.body["NextToken"] == nil {
				return seen
			}
			token = str(r.body["NextToken"])
			if len(r.body[member].([]any)) != 2 {
				t.Fatalf("%s page size %d", path, len(r.body[member].([]any)))
			}
		}
	}
	q := func(token string) string {
		if token == "" {
			return "?MaxResults=2"
		}
		return "?MaxResults=2&NextToken=" + url.QueryEscape(token)
	}
	if n := pages("controls", "RoutingControls", func(tok string) reply {
		return h.cp("GET", "/controlpanel/"+esc(h.panel)+"/routingcontrols"+q(tok), nil)
	}); n != 5 {
		t.Fatalf("control plane controls %d", n)
	}
	if n := pages("rules", "SafetyRules", func(tok string) reply { return h.cp("GET", "/controlpanel/"+esc(h.panel)+"/safetyrules"+q(tok), nil) }); n != 5 {
		t.Fatalf("rules %d", n)
	}
	if n := pages("panels", "ControlPanels", func(tok string) reply { return h.cp("GET", "/controlpanels"+q(tok), nil) }); n != 3 {
		t.Fatalf("panels %d", n)
	}
	if n := pages("data plane", "RoutingControls", func(tok string) reply {
		in := map[string]any{"MaxResults": 2}
		if tok != "" {
			in["NextToken"] = tok
		}
		return h.dp("ListRoutingControls", in)
	}); n != 5 {
		t.Fatalf("data plane controls %d", n)
	}
	// A token is bound to its operation and filter; reuse is refused.
	first := h.cp("GET", "/controlpanel/"+esc(h.panel)+"/routingcontrols?MaxResults=2", nil)
	token := str(first.body["NextToken"])
	expect(t, h.cp("GET", "/controlpanel/"+esc(h.panel)+"/safetyrules?NextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
	expect(t, h.dp("ListRoutingControls", map[string]any{"NextToken": token}), 400, "ValidationException")
	expect(t, h.dp("ListRoutingControls", map[string]any{"NextToken": "forged"}), 400, "ValidationException")
	expect(t, h.dp("ListRoutingControls", map[string]any{"MaxResults": 1001}), 400, "ValidationException")
	expect(t, h.dp("ListRoutingControls", map[string]any{"MaxResults": 0}), 400, "ValidationException")
	expect(t, h.cp("GET", "/controlpanels?MaxResults=1001", nil), 400, "ValidationException")
	filtered := h.dp("ListRoutingControls", map[string]any{"ControlPanelArn": h.panel, "MaxResults": 2})
	expect(t, h.dp("ListRoutingControls", map[string]any{"ControlPanelArn": strings.Replace(h.panel, h.panel[len(h.panel)-32:], strings.Repeat("7", 32), 1), "NextToken": str(filtered.body["NextToken"])}), 400, "")
	expect(t, h.dp("ListRoutingControls", map[string]any{"ControlPanelArn": strings.Replace(h.panel, h.panel[len(h.panel)-32:], strings.Repeat("7", 32), 1)}), 400, "ResourceNotFoundException")
	expect(t, h.dp("ListRoutingControls", map[string]any{"ControlPanelArn": h.cluster}), 400, "ValidationException")
}

func TestARCRefusesUnboundOperations(t *testing.T) {
	h := newARC(t)
	for _, c := range []struct{ method, path string }{
		{"GET", "/resourcePolicy/" + esc(h.cluster)},
		{"GET", "/routingcontrol/" + esc(h.control("x")) + "/associatedRoute53HealthChecks"},
	} {
		expect(t, h.cp(c.method, c.path, nil), 501, "UnknownOperationException")
	}
}

func TestARCAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newARC(t)
	a, b := h.control("a"), h.control("b")
	rule := h.assertion("r", 1, 0, a, b)
	gate := h.gating("g", []string{a}, []string{b}, 0)
	ghostControl := strings.Replace(a, a[len(a)-32:], strings.Repeat("1", 32), 1)
	before := h.snapshot()
	deny := func(action, arn string) {
		h.policy.deny = map[string]bool{action + " " + arn: true}
	}
	type attempt struct {
		name   string
		action string
		arn    string
		call   func() reply
	}
	for _, c := range []attempt{
		{"describe panel", "route53-recovery-control-config:DescribeControlPanel", h.panel, func() reply { return h.cp("GET", "/controlpanel/"+esc(h.panel), nil) }},
		{"update panel", "route53-recovery-control-config:UpdateControlPanel", h.panel, func() reply {
			return h.cp("PUT", "/controlpanel", map[string]any{"ControlPanelArn": h.panel, "ControlPanelName": "z"})
		}},
		{"delete panel", "route53-recovery-control-config:DeleteControlPanel", h.panel, func() reply { return h.cp("DELETE", "/controlpanel/"+esc(h.panel), nil) }},
		{"list controls", "route53-recovery-control-config:ListRoutingControls", h.panel, func() reply {
			return h.cp("GET", "/controlpanel/"+esc(h.panel)+"/routingcontrols", nil)
		}},
		{"list rules", "route53-recovery-control-config:ListSafetyRules", h.panel, func() reply { return h.cp("GET", "/controlpanel/"+esc(h.panel)+"/safetyrules", nil) }},
		{"describe control", "route53-recovery-control-config:DescribeRoutingControl", a, func() reply { return h.cp("GET", "/routingcontrol/"+esc(a), nil) }},
		{"describe missing control", "route53-recovery-control-config:DescribeRoutingControl", ghostControl, func() reply { return h.cp("GET", "/routingcontrol/"+esc(ghostControl), nil) }},
		{"update control", "route53-recovery-control-config:UpdateRoutingControl", a, func() reply {
			return h.cp("PUT", "/routingcontrol", map[string]any{"RoutingControlArn": a, "RoutingControlName": "z"})
		}},
		{"delete control", "route53-recovery-control-config:DeleteRoutingControl", b, func() reply { return h.cp("DELETE", "/routingcontrol/"+esc(b), nil) }},
		{"create control", "route53-recovery-control-config:CreateRoutingControl", h.cluster, func() reply {
			return h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "RoutingControlName": "n"})
		}},
		{"create panel", "route53-recovery-control-config:CreateControlPanel", h.cluster, func() reply {
			return h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "n"})
		}},
		{"create rule", "route53-recovery-control-config:CreateSafetyRule", h.cluster, func() reply {
			return h.cp("POST", "/safetyrule", map[string]any{"AssertionRule": map[string]any{"ControlPanelArn": h.panel, "Name": "n", "AssertedControls": []any{a}, "WaitPeriodMs": 0,
				"RuleConfig": map[string]any{"Type": "ATLEAST", "Threshold": 1, "Inverted": false}}})
		}},
		{"describe rule", "route53-recovery-control-config:DescribeSafetyRule", rule, func() reply { return h.cp("GET", "/safetyrule/"+esc(rule), nil) }},
		{"update rule", "route53-recovery-control-config:UpdateSafetyRule", gate, func() reply {
			return h.cp("PUT", "/safetyrule", map[string]any{"GatingRuleUpdate": map[string]any{"SafetyRuleArn": gate, "Name": "n", "WaitPeriodMs": 1}})
		}},
		{"delete rule", "route53-recovery-control-config:DeleteSafetyRule", rule, func() reply { return h.cp("DELETE", "/safetyrule/"+esc(rule), nil) }},
		{"tag panel", "route53-recovery-control-config:TagResource", h.panel, func() reply {
			return h.cp("POST", "/tags/"+esc(h.panel), map[string]any{"Tags": map[string]any{"a": "b"}})
		}},
		{"list tags", "route53-recovery-control-config:ListTagsForResource", rule, func() reply { return h.cp("GET", "/tags/"+esc(rule), nil) }},
		{"get state", "route53-recovery-cluster:GetRoutingControlState", a, func() reply { return h.dp("GetRoutingControlState", map[string]any{"RoutingControlArn": a}) }},
		{"get missing state", "route53-recovery-cluster:GetRoutingControlState", ghostControl, func() reply { return h.dp("GetRoutingControlState", map[string]any{"RoutingControlArn": ghostControl}) }},
		{"update state", "route53-recovery-cluster:UpdateRoutingControlState", b, func() reply { return h.set(b, "On") }},
		{"update states", "route53-recovery-cluster:UpdateRoutingControlStates", b, func() reply { return h.batch(nil, a, "On", b, "On") }},
		{"list states", "route53-recovery-cluster:ListRoutingControls", "*", func() reply { return h.dp("ListRoutingControls", map[string]any{}) }},
		{"list panels", "route53-recovery-control-config:ListControlPanels", "*", func() reply { return h.cp("GET", "/controlpanels", nil) }},
	} {
		deny(c.action, c.arn)
		r := c.call()
		if r.status != 403 && r.status != 400 || r.code() != "AccessDeniedException" {
			t.Errorf("%s: want AccessDeniedException, got %d %s %s", c.name, r.status, r.code(), r.raw)
		}
		if strings.HasPrefix(c.action, "route53-recovery-cluster") && r.status != 400 {
			t.Errorf("%s: the data plane documents HTTP 400 for AccessDeniedException, got %d", c.name, r.status)
		}
		if strings.HasPrefix(c.action, "route53-recovery-control-config") && r.status != 403 {
			t.Errorf("%s: control plane AccessDeniedException is HTTP 403, got %d", c.name, r.status)
		}
		h.policy.deny = map[string]bool{}
	}
	if h.snapshot() != before {
		t.Fatal("a denied call changed state")
	}
	// An implicit deny (no matching Allow) is refused the same way.
	h.engine.cfg.Authorize = func(_ context.Context, _, action, _ string) (string, error) {
		if strings.HasSuffix(action, ":GetRoutingControlState") {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	expect(t, h.dp("GetRoutingControlState", map[string]any{"RoutingControlArn": a}), 400, "AccessDeniedException")
	expect(t, h.set(a, "On"), 200, "")
	// A policy that allows only one routing control cannot touch another.
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		if strings.HasPrefix(action, "route53-recovery-cluster:") && resource == a {
			return "allowed", nil
		}
		return "implicitDeny", nil
	}
	expect(t, h.set(a, "On"), 200, "")
	expect(t, h.set(b, "On"), 400, "AccessDeniedException")
	expect(t, h.batch(nil, a, "On", b, "On"), 400, "AccessDeniedException")
	h.engine.cfg.Authorize = h.policy.authorize
	if h.state(b) != "Off" {
		t.Fatal("the permitted entry of a denied batch was applied")
	}
	// A store failure in the policy store is reported without changing state.
	h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) {
		return "", fmt.Errorf("policy store unavailable")
	}
	expect(t, h.set(a, "On"), 500, "")
}

func TestARCLegacyDatabaseWithoutDefaultControlPanel(t *testing.T) {
	// A database written before control panels existed holds only the cluster row.
	h := &arcHarness{harness: newHarness(t, recoveryControl)}
	cluster := h.cp("POST", "/cluster", map[string]any{"ClusterName": "legacy"})
	expect(t, cluster, 200, "")
	h.cluster = str(cluster.body["Cluster"].(map[string]any)["ClusterArn"])
	for _, table := range []string{"aws_arc_rule_controls", "aws_arc_safety_rules", "aws_arc_routing_controls", "aws_arc_control_panels"} {
		if _, err := h.db.Exec("DROP TABLE " + table); err != nil {
			t.Fatal(err)
		}
	}
	h.reopen()
	described := h.cp("GET", "/cluster/"+esc(h.cluster), nil)
	expect(t, described, 200, "")
	panels := h.cp("GET", "/controlpanels?ClusterArn="+url.QueryEscape(h.cluster), nil)
	expect(t, panels, 200, "")
	if len(panels.body["ControlPanels"].([]any)) != 0 {
		t.Fatal("a legacy cluster must not gain a default control panel on read")
	}
	// Without a default panel a routing control must name one.
	expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "RoutingControlName": "x"}), 400, "ValidationException")
	panel := h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "mine"})
	expect(t, panel, 200, "")
	pa := str(panel.body["ControlPanel"].(map[string]any)["ControlPanelArn"])
	expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": pa, "RoutingControlName": "x"}), 200, "")
	expect(t, h.cp("DELETE", "/cluster/"+esc(h.cluster), nil), 409, "ConflictException")
	// A legacy cluster is deleted without a default control panel to remove.
	other := h.cp("POST", "/cluster", map[string]any{"ClusterName": "bare"})
	oc := str(other.body["Cluster"].(map[string]any)["ClusterArn"])
	if _, err := h.db.Exec("DELETE FROM aws_arc_control_panels WHERE cluster_arn=?", oc); err != nil {
		t.Fatal(err)
	}
	expect(t, h.cp("DELETE", "/cluster/"+esc(oc), nil), 200, "")
}

func TestARCStatesStayConsistentUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{recoveryControl, recoveryCluster})
		if err != nil {
			t.Fatal(err)
		}
		call := func(model, name string, input map[string]any) (map[string]any, error) {
			var b *binding
			for _, candidate := range e.bindings {
				if candidate.spec.Model == model {
					b = candidate
				}
			}
			return (&request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "aws-global", input: input}).execute()
		}
		cluster, err := call(arcConfigModel, "CreateCluster", map[string]any{"Name": "c"})
		if err != nil {
			t.Fatal(err)
		}
		clusterARN := cluster["Cluster"].(map[string]any)["ClusterArn"].(string)
		panels, err := call(arcConfigModel, "ListControlPanels", map[string]any{"ClusterArn": clusterARN})
		if err != nil {
			t.Fatal(err)
		}
		panel := panels["ControlPanels"].([]any)[0].(map[string]any)["ControlPanelArn"].(string)
		var controls []any
		for _, name := range []string{"a", "b"} {
			c, err := call(arcConfigModel, "CreateRoutingControl", map[string]any{"ClusterArn": clusterARN, "ControlPanelArn": panel, "RoutingControlName": name})
			if err != nil {
				t.Fatal(err)
			}
			controls = append(controls, c["RoutingControl"].(map[string]any)["RoutingControlArn"])
		}
		if _, err := call(arcConfigModel, "CreateSafetyRule", map[string]any{"AssertionRule": map[string]any{"ControlPanelArn": panel, "Name": "r", "AssertedControls": controls, "WaitPeriodMs": int64(10),
			"RuleConfig": map[string]any{"Type": "ATLEAST", "Threshold": int64(1), "Inverted": false}}}); err != nil {
			t.Fatal(err)
		}
		return func(context.Context) error {
			_, err := call(arcClusterModel, "UpdateRoutingControlStates", map[string]any{"UpdateRoutingControlStateEntries": []any{
				map[string]any{"RoutingControlArn": controls[0], "RoutingControlState": "On"}, map[string]any{"RoutingControlArn": controls[1], "RoutingControlState": "On"}}})
			return err
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}

func TestARCDamagedStoredRowsAreReportedNotGuessed(t *testing.T) {
	h := newARC(t)
	a := h.control("a")
	if _, err := h.db.Exec("UPDATE aws_arc_control_panels SET tags='null'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.cp("GET", "/controlpanel/"+esc(h.panel), nil), 500, "")
	expect(t, h.cp("GET", "/controlpanels", nil), 500, "")
	if _, err := h.db.Exec("UPDATE aws_arc_control_panels SET tags='{}'"); err != nil {
		t.Fatal(err)
	}
	rule := h.assertion("r", 1, 0, a)
	if _, err := h.db.Exec("UPDATE aws_arc_safety_rules SET tags='[1]'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.cp("GET", "/safetyrule/"+esc(rule), nil), 500, "")
	expect(t, h.set(a, "On"), 500, "")
}

func TestARCDefaultControlPanelsAreExactlyOnePerCluster(t *testing.T) {
	h := newARC(t)
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_arc_control_panels WHERE cluster_arn=? AND is_default=1", h.cluster).Scan(&n); err != nil || n != 1 {
		t.Fatalf("default panels %d %v", n, err)
	}
	if _, err := h.db.Exec("INSERT INTO aws_arc_control_panels VALUES('a2','a2',?, 'x',1,'{}',99999)", h.cluster); err == nil {
		t.Fatal("the schema allowed a second default control panel")
	}
}

// Every storage operation of every ARC call can fail; the call must report it
// and a failed write must leave every table as it was.
func TestARCEveryCallReportsStorageFaultsAndWritesAreAtomic(t *testing.T) {
	type fixture struct{ cluster, panel, a, b, rule, tagged, bare string }
	build := func(t *testing.T, db *sql.DB) (func(model, name string, input map[string]any) (map[string]any, error), fixture) {
		now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
		cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
			Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
		e, err := New(db, cfg, []*Service{recoveryControl, recoveryCluster})
		if err != nil {
			t.Fatal(err)
		}
		call := func(model, name string, input map[string]any) (map[string]any, error) {
			var b *binding
			for _, candidate := range e.bindings {
				if candidate.spec.Model == model {
					b = candidate
				}
			}
			return (&request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "aws-global", input: input}).execute()
		}
		must := func(name string, input map[string]any) map[string]any {
			out, err := call(arcConfigModel, name, input)
			if err != nil {
				t.Fatal(name, err)
			}
			return out
		}
		var f fixture
		f.cluster = must("CreateCluster", map[string]any{"Name": "c"})["Cluster"].(map[string]any)["ClusterArn"].(string)
		f.panel = must("ListControlPanels", map[string]any{"ClusterArn": f.cluster})["ControlPanels"].([]any)[0].(map[string]any)["ControlPanelArn"].(string)
		f.a = must("CreateRoutingControl", map[string]any{"ClusterArn": f.cluster, "ControlPanelArn": f.panel, "RoutingControlName": "a"})["RoutingControl"].(map[string]any)["RoutingControlArn"].(string)
		f.b = must("CreateRoutingControl", map[string]any{"ClusterArn": f.cluster, "ControlPanelArn": f.panel, "RoutingControlName": "b"})["RoutingControl"].(map[string]any)["RoutingControlArn"].(string)
		f.rule = must("CreateSafetyRule", map[string]any{"GatingRule": map[string]any{"ControlPanelArn": f.panel, "Name": "g", "GatingControls": []any{f.a}, "TargetControls": []any{f.b}, "WaitPeriodMs": int64(0),
			"RuleConfig": map[string]any{"Type": "OR", "Threshold": int64(1), "Inverted": false}}})["GatingRule"].(map[string]any)["SafetyRuleArn"].(string)
		f.tagged = must("CreateControlPanel", map[string]any{"ClusterArn": f.cluster, "ControlPanelName": "t", "Tags": map[string]any{"k": "v"}})["ControlPanel"].(map[string]any)["ControlPanelArn"].(string)
		f.bare = must("CreateCluster", map[string]any{"Name": "bare"})["Cluster"].(map[string]any)["ClusterArn"].(string)
		return call, f
	}
	arn := func(s string) any { return s }
	cases := []struct {
		name, model, op string
		write           bool
		input           func(f fixture) map[string]any
	}{
		{"create panel", arcConfigModel, "CreateControlPanel", true, func(f fixture) map[string]any {
			return map[string]any{"ClusterArn": f.cluster, "ControlPanelName": "n", "ClientToken": "tok"}
		}},
		{"describe panel", arcConfigModel, "DescribeControlPanel", false, func(f fixture) map[string]any { return map[string]any{"ControlPanelArn": f.panel} }},
		{"list panels", arcConfigModel, "ListControlPanels", false, func(f fixture) map[string]any { return map[string]any{"ClusterArn": f.cluster} }},
		{"update panel", arcConfigModel, "UpdateControlPanel", true, func(f fixture) map[string]any {
			return map[string]any{"ControlPanelArn": f.tagged, "ControlPanelName": "x"}
		}},
		{"delete panel", arcConfigModel, "DeleteControlPanel", true, func(f fixture) map[string]any { return map[string]any{"ControlPanelArn": f.tagged} }},
		{"create control", arcConfigModel, "CreateRoutingControl", true, func(f fixture) map[string]any {
			return map[string]any{"ClusterArn": f.cluster, "RoutingControlName": "n", "ClientToken": "tok"}
		}},
		{"describe control", arcConfigModel, "DescribeRoutingControl", false, func(f fixture) map[string]any { return map[string]any{"RoutingControlArn": f.a} }},
		{"list controls", arcConfigModel, "ListRoutingControls", false, func(f fixture) map[string]any { return map[string]any{"ControlPanelArn": f.panel} }},
		{"update control", arcConfigModel, "UpdateRoutingControl", true, func(f fixture) map[string]any {
			return map[string]any{"RoutingControlArn": f.a, "RoutingControlName": "z"}
		}},
		{"create rule", arcConfigModel, "CreateSafetyRule", true, func(f fixture) map[string]any {
			return map[string]any{"AssertionRule": map[string]any{"ControlPanelArn": f.panel, "Name": "n", "AssertedControls": []any{f.a, f.b}, "WaitPeriodMs": int64(0),
				"RuleConfig": map[string]any{"Type": "ATLEAST", "Threshold": int64(1), "Inverted": false}}, "ClientToken": "tok", "Tags": map[string]any{"k": "v"}}
		}},
		{"describe rule", arcConfigModel, "DescribeSafetyRule", false, func(f fixture) map[string]any { return map[string]any{"SafetyRuleArn": f.rule} }},
		{"list rules", arcConfigModel, "ListSafetyRules", false, func(f fixture) map[string]any { return map[string]any{"ControlPanelArn": f.panel} }},
		{"update rule", arcConfigModel, "UpdateSafetyRule", true, func(f fixture) map[string]any {
			return map[string]any{"GatingRuleUpdate": map[string]any{"SafetyRuleArn": f.rule, "Name": "h", "WaitPeriodMs": int64(5)}}
		}},
		{"delete rule", arcConfigModel, "DeleteSafetyRule", true, func(f fixture) map[string]any { return map[string]any{"SafetyRuleArn": f.rule} }},
		{"tag panel", arcConfigModel, "TagResource", true, func(f fixture) map[string]any {
			return map[string]any{"ResourceArn": f.tagged, "Tags": map[string]any{"n": "m"}}
		}},
		{"untag panel", arcConfigModel, "UntagResource", true, func(f fixture) map[string]any {
			return map[string]any{"ResourceArn": f.tagged, "TagKeys": []any{"k"}}
		}},
		{"list tags", arcConfigModel, "ListTagsForResource", false, func(f fixture) map[string]any { return map[string]any{"ResourceArn": f.tagged} }},
		{"delete cluster", arcConfigModel, "DeleteCluster", true, func(f fixture) map[string]any { return map[string]any{"ClusterArn": f.bare} }},
		{"get state", arcClusterModel, "GetRoutingControlState", false, func(f fixture) map[string]any { return map[string]any{"RoutingControlArn": f.a} }},
		{"list states", arcClusterModel, "ListRoutingControls", false, func(f fixture) map[string]any { return map[string]any{"ControlPanelArn": f.panel} }},
		{"update state", arcClusterModel, "UpdateRoutingControlState", true, func(f fixture) map[string]any {
			return map[string]any{"RoutingControlArn": f.a, "RoutingControlState": "On", "SafetyRulesToOverride": []any{arn(f.rule)}}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mode := faultReported
			if c.write {
				mode = faultAtomic
			}
			sweepFaultsMode(t, mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
				call, f := build(t, db)
				return func(context.Context) error {
					_, err := call(c.model, c.op, c.input(f))
					return err
				}
			})
		})
	}
}

func TestARCRefusesMalformedArnsBeforeAnyLookup(t *testing.T) {
	h := newARC(t)
	before := h.snapshot()
	bad := "arn:aws:route53-recovery-control::000000000000:nope/1"
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"GET", "/controlpanel/" + esc(bad), nil},
		{"DELETE", "/controlpanel/" + esc(bad), nil},
		{"PUT", "/controlpanel", map[string]any{"ControlPanelArn": bad, "ControlPanelName": "x"}},
		{"GET", "/controlpanel/" + esc(bad) + "/routingcontrols", nil},
		{"GET", "/controlpanel/" + esc(bad) + "/safetyrules", nil},
		{"GET", "/controlpanels?ClusterArn=" + url.QueryEscape(bad), nil},
		{"GET", "/routingcontrol/" + esc(bad), nil},
		{"PUT", "/routingcontrol", map[string]any{"RoutingControlArn": bad, "RoutingControlName": "x"}},
		{"DELETE", "/routingcontrol/" + esc(bad), nil},
		{"POST", "/routingcontrol", map[string]any{"ClusterArn": bad, "RoutingControlName": "x"}},
		{"POST", "/controlpanel", map[string]any{"ClusterArn": bad, "ControlPanelName": "x"}},
		{"GET", "/safetyrule/" + esc(bad), nil},
		{"DELETE", "/safetyrule/" + esc(bad), nil},
		{"PUT", "/safetyrule", map[string]any{"AssertionRuleUpdate": map[string]any{"SafetyRuleArn": bad, "Name": "x", "WaitPeriodMs": 0}}},
	} {
		expect(t, h.cp(c.method, c.path, c.body), 400, "ValidationException")
	}
	expect(t, h.dp("GetRoutingControlState", map[string]any{"RoutingControlArn": bad}), 400, "ValidationException")
	expect(t, h.dp("UpdateRoutingControlState", map[string]any{"RoutingControlArn": bad, "RoutingControlState": "On"}), 400, "ValidationException")
	expect(t, h.dp("ListRoutingControls", map[string]any{"ControlPanelArn": bad}), 400, "ValidationException")
	if h.snapshot() != before {
		t.Fatal("a malformed ARN changed state")
	}
}

func TestARCReplayOfADeletedResourceIsReportedNotRecreated(t *testing.T) {
	h := newARC(t)
	panel := h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "p", "ClientToken": "p-token"})
	expect(t, panel, 200, "")
	panelARN := str(panel.body["ControlPanel"].(map[string]any)["ControlPanelArn"])
	control := h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": h.panel, "RoutingControlName": "c", "ClientToken": "c-token"})
	expect(t, control, 200, "")
	controlARN := str(control.body["RoutingControl"].(map[string]any)["RoutingControlArn"])
	expect(t, h.cp("DELETE", "/controlpanel/"+esc(panelARN), nil), 200, "")
	expect(t, h.cp("DELETE", "/routingcontrol/"+esc(controlARN), nil), 200, "")
	expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "p", "ClientToken": "p-token"}), 409, "ConflictException")
	expect(t, h.cp("POST", "/routingcontrol", map[string]any{"ClusterArn": h.cluster, "ControlPanelArn": h.panel, "RoutingControlName": "c", "ClientToken": "c-token"}), 409, "ConflictException")
	if got := h.cp("GET", "/controlpanels", nil).body["ControlPanels"].([]any); len(got) != 1 {
		t.Fatalf("a replay recreated a control panel: %d", len(got))
	}
}

func TestARCClientTokenBudgetIsBounded(t *testing.T) {
	h := newARC(t)
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_catalog_idempotency SELECT 'filler','aws-global','Filler',printf('t%d',i),'f','a',strftime('%s','now')*0+? FROM n`, maxIdempotencyRows, h.now.Unix()); err != nil {
		t.Fatal(err)
	}
	before := h.snapshot()
	expect(t, h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "x", "ClientToken": "new"}), 402, "ServiceQuotaExceededException")
	if h.snapshot() != before {
		t.Fatal("an exhausted token budget changed state")
	}
	var err error = &arcResourceError{cause: &fault{kind: "conflict", message: "boom"}}
	if err.Error() != "boom" {
		t.Fatal(err)
	}
}

func TestARCListsUseTheDocumentedDefaultPageSizes(t *testing.T) {
	h := newARC(t)
	var panelID string
	if err := h.db.QueryRow("SELECT id FROM aws_arc_control_panels WHERE arn=?", h.panel).Scan(&panelID); err != nil {
		t.Fatal(err)
	}
	// Rows are inserted directly: the documented quotas stop the API at 100 per panel.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<550)
		INSERT INTO aws_arc_routing_controls SELECT ?||'/routingcontrol/'||printf('%032x',i), printf('%032x',i), ?, printf('c%d',i), 'Off', 100000+i FROM n`, h.panel, h.panel); err != nil {
		t.Fatal(err)
	}
	data := h.dp("ListRoutingControls", map[string]any{})
	expect(t, data, 200, "")
	if n := len(data.body["RoutingControls"].([]any)); n != 500 || data.body["NextToken"] == nil {
		t.Fatalf("data plane default page: %d entries, token %v; the documented default is 500", n, data.body["NextToken"])
	}
	control := h.cp("GET", "/controlpanel/"+esc(h.panel)+"/routingcontrols", nil)
	expect(t, control, 200, "")
	if n := len(control.body["RoutingControls"].([]any)); n != 100 || control.body["NextToken"] == nil {
		t.Fatalf("control plane default page: %d entries", n)
	}
}

func TestARCTagWritesReadAndWriteInOneTransaction(t *testing.T) {
	h := newARC(t)
	created := h.cp("POST", "/controlpanel", map[string]any{"ClusterArn": h.cluster, "ControlPanelName": "t"})
	panel := str(created.body["ControlPanel"].(map[string]any)["ControlPanelArn"])
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.cp("POST", "/tags/"+esc(panel), map[string]any{"Tags": map[string]any{fmt.Sprintf("k%d", i): "v"}})
		}()
	}
	wg.Wait()
	got := h.cp("GET", "/tags/"+esc(panel), nil).body["Tags"].(map[string]any)
	if len(got) != 8 {
		t.Fatalf("concurrent tag writes lost updates: %v", got)
	}
}

func TestARCAcceptsDocumentedIdentifiersOfAnyLength(t *testing.T) {
	h := newARC(t)
	// The developer guide's example identifiers are not 32 characters long.
	example := "arn:aws:route53-recovery-control::000000000000:controlpanel/0123456bbbbbbb0123456bbbbbb0123456/routingcontrol/abcdefg1234567"
	expect(t, h.cp("GET", "/routingcontrol/"+esc(example), nil), 404, "ResourceNotFoundException")
	expect(t, h.dp("GetRoutingControlState", map[string]any{"RoutingControlArn": example}), 400, "ResourceNotFoundException")
}
