package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
)

type gaHarness struct {
	*harness
	accelerator string
}

func newGA(t *testing.T) *gaHarness {
	t.Helper()
	h := &gaHarness{harness: newHarness(t, globalAccelerator)}
	gaServeWest(h.harness, globalAccelerator)
	h.accelerator = h.createAccelerator("a")
	return h
}

// gaServeWest restarts a harness engine with us-west-2 among its Regions, the
// only Region of the Global Accelerator API.
func gaServeWest(h *harness, services ...*Service) {
	h.t.Helper()
	cfg := h.engine.cfg
	cfg.Regions = []string{"us-east-1", gaRegion, "ap-northeast-1"}
	engine, err := New(h.db, cfg, services)
	if err != nil {
		h.t.Fatal(err)
	}
	h.engine = engine
}

// gaIn sends one Global Accelerator operation signed for region.
func gaIn(h *harness, region, op string, in map[string]any) reply {
	h.t.Helper()
	data, _ := json.Marshal(in)
	req := newJSONRequest(h, gaModel, op, data, region)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	return h.do(req)
}

func (h *gaHarness) ga(op string, in map[string]any) reply {
	h.t.Helper()
	return gaIn(h.harness, gaRegion, op, in)
}

func (h *gaHarness) createAccelerator(name string) string {
	h.t.Helper()
	r := h.ga("CreateAccelerator", map[string]any{"Name": name, "Enabled": false, "IdempotencyToken": "acc-" + name})
	expect(h.t, r, 200, "")
	return str(r.body["Accelerator"].(map[string]any)["AcceleratorArn"])
}

func gaRangesInput(pairs ...int) []any {
	var out []any
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, map[string]any{"FromPort": int64(pairs[i]), "ToPort": int64(pairs[i+1])})
	}
	return out
}

func (h *gaHarness) listener(token string, pairs ...int) string {
	h.t.Helper()
	r := h.ga("CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(pairs...), "Protocol": "TCP", "IdempotencyToken": token})
	expect(h.t, r, 200, "")
	return str(r.body["Listener"].(map[string]any)["ListenerArn"])
}

func (h *gaHarness) group(listener, region string, extra map[string]any) map[string]any {
	h.t.Helper()
	in := map[string]any{"ListenerArn": listener, "EndpointGroupRegion": region, "IdempotencyToken": "g-" + region + listener}
	for k, v := range extra {
		in[k] = v
	}
	r := h.ga("CreateEndpointGroup", in)
	expect(h.t, r, 200, "")
	return r.body["EndpointGroup"].(map[string]any)
}

// snapshot renders the listener and endpoint group tables and the service's
// catalog rows so a refused call can be shown to change nothing.
func (h *gaHarness) snapshot() string {
	h.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT * FROM aws_ga_listeners ORDER BY seq",
		"SELECT * FROM aws_ga_endpoint_groups ORDER BY seq",
		"SELECT kind,arn,document,tags,generation FROM aws_catalog_resources WHERE service='globalaccelerator' ORDER BY seq",
		"SELECT operation,token,arn FROM aws_catalog_idempotency ORDER BY token",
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

func (h *gaHarness) refused(op string, in map[string]any, status int, code string) {
	h.t.Helper()
	before := h.snapshot()
	expect(h.t, h.ga(op, in), status, code)
	if after := h.snapshot(); after != before {
		h.t.Fatalf("refused %s changed state:\n%s\n---\n%s", op, before, after)
	}
}

func TestGlobalAcceleratorListenerAndEndpointGroupWorkflowOverTheWire(t *testing.T) {
	h := newGA(t)
	created := h.ga("CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(80, 80, 443, 443), "Protocol": "TCP", "IdempotencyToken": "l1"})
	expect(t, created, 200, "")
	listener := created.body["Listener"].(map[string]any)
	arn := str(listener["ListenerArn"])
	if !strings.HasPrefix(arn, h.accelerator+"/listener/") || len(strings.TrimPrefix(arn, h.accelerator+"/listener/")) != 8 {
		t.Fatalf("listener ARN %s", arn)
	}
	// ClientAffinity defaults to NONE as documented.
	if listener["ClientAffinity"] != "NONE" || listener["Protocol"] != "TCP" || fmt.Sprint(listener["PortRanges"]) != "[map[FromPort:80 ToPort:80] map[FromPort:443 ToPort:443]]" {
		t.Fatalf("listener %v", listener)
	}
	// The same IdempotencyToken replays the listener; other parameters are refused.
	replay := h.ga("CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(80, 80, 443, 443), "Protocol": "TCP", "IdempotencyToken": "l1"})
	expect(t, replay, 200, "")
	if replay.body["Listener"].(map[string]any)["ListenerArn"] != arn {
		t.Fatalf("replay created another listener: %v", replay.body)
	}
	h.refused("CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(90, 90), "Protocol": "TCP", "IdempotencyToken": "l1"}, 400, "InvalidArgumentException")

	described := h.ga("DescribeListener", map[string]any{"ListenerArn": arn})
	expect(t, described, 200, "")
	if !reflect.DeepEqual(described.body["Listener"], listener) {
		t.Fatalf("describe %v, created %v", described.body, listener)
	}
	updated := h.ga("UpdateListener", map[string]any{"ListenerArn": arn, "ClientAffinity": "SOURCE_IP", "Protocol": "UDP", "PortRanges": gaRangesInput(8080, 8081)})
	expect(t, updated, 200, "")
	if l := updated.body["Listener"].(map[string]any); l["ClientAffinity"] != "SOURCE_IP" || l["Protocol"] != "UDP" || fmt.Sprint(l["PortRanges"]) != "[map[FromPort:8080 ToPort:8081]]" {
		t.Fatalf("updated %v", l)
	}

	group := h.group(arn, "ap-northeast-1", map[string]any{"EndpointConfigurations": []any{
		map[string]any{"EndpointId": "arn:aws:elasticloadbalancing:ap-northeast-1:000000000000:loadbalancer/app/web/0123456789abcdef"},
		map[string]any{"EndpointId": "i-0123456789abcdef0", "Weight": 0},
	}})
	garn := str(group["EndpointGroupArn"])
	if !strings.HasPrefix(garn, arn+"/endpoint-group/") || len(strings.TrimPrefix(garn, arn+"/endpoint-group/")) != 12 {
		t.Fatalf("group ARN %s", garn)
	}
	// Documented defaults: dial 100, TCP every 30 s, threshold 3, the
	// listener's first port, weight 128 and client IP preservation for ALBs.
	if fmt.Sprint(group["TrafficDialPercentage"]) != "100" || group["HealthCheckProtocol"] != "TCP" || fmt.Sprint(group["HealthCheckIntervalSeconds"]) != "30" ||
		fmt.Sprint(group["ThresholdCount"]) != "3" || fmt.Sprint(group["HealthCheckPort"]) != "8080" || group["HealthCheckPath"] != nil || group["EndpointGroupRegion"] != "ap-northeast-1" {
		t.Fatalf("group defaults %v", group)
	}
	endpoints := group["EndpointDescriptions"].([]any)
	alb, instance := endpoints[0].(map[string]any), endpoints[1].(map[string]any)
	if fmt.Sprint(alb["Weight"]) != "128" || alb["ClientIPPreservationEnabled"] != true || alb["HealthState"] != "INITIAL" {
		t.Fatalf("alb %v", alb)
	}
	if fmt.Sprint(instance["Weight"]) != "0" || instance["ClientIPPreservationEnabled"] != nil || instance["HealthState"] != "INITIAL" {
		t.Fatalf("instance %v", instance)
	}
	// TrafficDialPercentage leaves as a JSON number, not a string.
	if !strings.Contains(h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": garn}).raw, `"TrafficDialPercentage":100`) {
		t.Fatal("traffic dial is not a JSON number")
	}

	added := h.ga("AddEndpoints", map[string]any{"EndpointGroupArn": garn, "EndpointConfigurations": []any{
		map[string]any{"EndpointId": "eipalloc-0123456789abcdef0", "Weight": 7, "ClientIPPreservationEnabled": false}}})
	expect(t, added, 200, "")
	if added.body["EndpointGroupArn"] != garn || fmt.Sprint(added.body["EndpointDescriptions"]) != "[map[ClientIPPreservationEnabled:false EndpointId:eipalloc-0123456789abcdef0 HealthState:INITIAL Weight:7]]" {
		t.Fatalf("added %v", added.body)
	}
	expect(t, h.ga("RemoveEndpoints", map[string]any{"EndpointGroupArn": garn, "EndpointIdentifiers": []any{map[string]any{"EndpointId": "i-0123456789abcdef0"}}}), 200, "")
	after := h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": garn})
	expect(t, after, 200, "")
	var ids []string
	for _, e := range after.body["EndpointGroup"].(map[string]any)["EndpointDescriptions"].([]any) {
		ids = append(ids, str(e.(map[string]any)["EndpointId"]))
	}
	if strings.Join(ids, ",") != "arn:aws:elasticloadbalancing:ap-northeast-1:000000000000:loadbalancer/app/web/0123456789abcdef,eipalloc-0123456789abcdef0" {
		t.Fatalf("endpoints after add and remove: %v", ids)
	}

	changed := h.ga("UpdateEndpointGroup", map[string]any{"EndpointGroupArn": garn, "TrafficDialPercentage": 12.5, "HealthCheckProtocol": "HTTPS",
		"HealthCheckIntervalSeconds": 10, "ThresholdCount": 5, "HealthCheckPort": 8443, "PortOverrides": []any{map[string]any{"ListenerPort": 8080, "EndpointPort": 9080}}})
	expect(t, changed, 200, "")
	g := changed.body["EndpointGroup"].(map[string]any)
	if fmt.Sprint(g["TrafficDialPercentage"]) != "12.5" || g["HealthCheckProtocol"] != "HTTPS" || g["HealthCheckPath"] != "/" || fmt.Sprint(g["HealthCheckPort"]) != "8443" ||
		fmt.Sprint(g["HealthCheckIntervalSeconds"]) != "10" || fmt.Sprint(g["ThresholdCount"]) != "5" || fmt.Sprint(g["PortOverrides"]) != "[map[EndpointPort:9080 ListenerPort:8080]]" ||
		len(g["EndpointDescriptions"].([]any)) != 2 {
		t.Fatalf("updated group %v", g)
	}
	// Whatever Describe returns round-trips through Update.
	described = h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": garn})
	d := described.body["EndpointGroup"].(map[string]any)
	var configs []any
	for _, e := range d["EndpointDescriptions"].([]any) {
		e := e.(map[string]any)
		configs = append(configs, map[string]any{"EndpointId": e["EndpointId"], "Weight": e["Weight"], "ClientIPPreservationEnabled": e["ClientIPPreservationEnabled"]})
	}
	again := h.ga("UpdateEndpointGroup", map[string]any{"EndpointGroupArn": garn, "EndpointConfigurations": configs, "TrafficDialPercentage": d["TrafficDialPercentage"],
		"HealthCheckPort": d["HealthCheckPort"], "HealthCheckProtocol": d["HealthCheckProtocol"], "HealthCheckPath": d["HealthCheckPath"],
		"HealthCheckIntervalSeconds": d["HealthCheckIntervalSeconds"], "ThresholdCount": d["ThresholdCount"], "PortOverrides": d["PortOverrides"]})
	expect(t, again, 200, "")
	if !reflect.DeepEqual(again.body["EndpointGroup"], d) {
		t.Fatalf("round trip changed the group:\n%v\n%v", d, again.body["EndpointGroup"])
	}

	// Dependents are removed in order: groups, listeners, then the accelerator.
	h.refused("DeleteListener", map[string]any{"ListenerArn": arn}, 400, "AssociatedEndpointGroupFoundException")
	h.refused("DeleteAccelerator", map[string]any{"AcceleratorArn": h.accelerator}, 400, "AssociatedListenerFoundException")
	expect(t, h.ga("DeleteEndpointGroup", map[string]any{"EndpointGroupArn": garn}), 200, "")
	expect(t, h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": garn}), 400, "EndpointGroupNotFoundException")
	expect(t, h.ga("DeleteEndpointGroup", map[string]any{"EndpointGroupArn": garn}), 400, "EndpointGroupNotFoundException")
	expect(t, h.ga("DeleteListener", map[string]any{"ListenerArn": arn}), 200, "")
	expect(t, h.ga("DescribeListener", map[string]any{"ListenerArn": arn}), 400, "ListenerNotFoundException")
	expect(t, h.ga("DeleteListener", map[string]any{"ListenerArn": arn}), 400, "ListenerNotFoundException")
	expect(t, h.ga("DeleteAccelerator", map[string]any{"AcceleratorArn": h.accelerator}), 200, "")
	expect(t, h.ga("ListListeners", map[string]any{"AcceleratorArn": h.accelerator}), 400, "AcceleratorNotFoundException")
}

func TestGlobalAcceleratorListsPageWithTokensAndDefaultTen(t *testing.T) {
	h := newGA(t)
	var arns []string
	for i := 0; i < gaListenersPerAccelerator; i++ {
		arns = append(arns, h.listener(fmt.Sprint("t", i), 1000+i, 1000+i))
	}
	// Ten listeners per accelerator is the documented quota.
	h.refused("CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(2000, 2000), "Protocol": "TCP", "IdempotencyToken": "over"}, 400, "LimitExceededException")
	all := h.ga("ListListeners", map[string]any{"AcceleratorArn": h.accelerator})
	expect(t, all, 200, "")
	if len(all.body["Listeners"].([]any)) != 10 || all.body["NextToken"] != nil {
		t.Fatalf("default page %v", all.body)
	}
	var seen []string
	var token any
	for page := 0; ; page++ {
		in := map[string]any{"AcceleratorArn": h.accelerator, "MaxResults": 4}
		if token != nil {
			in["NextToken"] = token
		}
		r := h.ga("ListListeners", in)
		expect(t, r, 200, "")
		for _, l := range r.body["Listeners"].([]any) {
			seen = append(seen, str(l.(map[string]any)["ListenerArn"]))
		}
		if token = r.body["NextToken"]; token == nil {
			if page != 2 {
				t.Fatalf("pages %d", page)
			}
			break
		}
	}
	if !reflect.DeepEqual(seen, arns) {
		t.Fatalf("paged %v, created %v", seen, arns)
	}
	expect(t, h.ga("ListListeners", map[string]any{"AcceleratorArn": h.accelerator, "NextToken": "bogus"}), 400, "InvalidNextTokenException")
	// A token of one accelerator does not continue another accelerator's list.
	first := h.ga("ListListeners", map[string]any{"AcceleratorArn": h.accelerator, "MaxResults": 1})
	other := h.createAccelerator("b")
	expect(t, h.ga("ListListeners", map[string]any{"AcceleratorArn": other, "NextToken": first.body["NextToken"]}), 400, "InvalidNextTokenException")
	expect(t, h.ga("ListListeners", map[string]any{"AcceleratorArn": h.accelerator, "MaxResults": 101}), 400, "")

	h.group(arns[0], "us-east-1", nil)
	h.group(arns[0], "ap-northeast-1", nil)
	groups := h.ga("ListEndpointGroups", map[string]any{"ListenerArn": arns[0], "MaxResults": 1})
	expect(t, groups, 200, "")
	if len(groups.body["EndpointGroups"].([]any)) != 1 || groups.body["NextToken"] == nil {
		t.Fatalf("first group page %v", groups.body)
	}
	next := h.ga("ListEndpointGroups", map[string]any{"ListenerArn": arns[0], "MaxResults": 1, "NextToken": groups.body["NextToken"]})
	expect(t, next, 200, "")
	if g := next.body["EndpointGroups"].([]any); len(g) != 1 || g[0].(map[string]any)["EndpointGroupRegion"] != "ap-northeast-1" || next.body["NextToken"] != nil {
		t.Fatalf("second group page %v", next.body)
	}
	expect(t, h.ga("ListEndpointGroups", map[string]any{"ListenerArn": arns[1], "NextToken": groups.body["NextToken"]}), 400, "InvalidNextTokenException")
	expect(t, h.ga("ListEndpointGroups", map[string]any{"ListenerArn": arns[0] + "0"}), 400, "ListenerNotFoundException")
}

func TestGlobalAcceleratorRefusesInvalidListenersWithoutChangingState(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 90)
	custom := h.ga("CreateCustomRoutingAccelerator", map[string]any{"Name": "c", "Enabled": false, "IdempotencyToken": "c"})
	customARN := str(custom.body["Accelerator"].(map[string]any)["AcceleratorArn"])
	create := func(token string, ranges []any) map[string]any {
		return map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": ranges, "Protocol": "TCP", "IdempotencyToken": token}
	}
	for name, c := range map[string]struct {
		op   string
		in   map[string]any
		code string
	}{
		"inverted range":            {"CreateListener", create("x1", gaRangesInput(100, 99)), "InvalidPortRangeException"},
		"missing ToPort":            {"CreateListener", create("x2", []any{map[string]any{"FromPort": 100}}), "InvalidPortRangeException"},
		"ranges overlap each other": {"CreateListener", create("x3", gaRangesInput(100, 110, 110, 120)), "InvalidPortRangeException"},
		// Ports must be unique for the accelerator, whatever the protocol.
		"overlaps another listener": {"CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(90, 95), "Protocol": "UDP", "IdempotencyToken": "x4"}, "InvalidPortRangeException"},
		"custom routing":            {"CreateListener", map[string]any{"AcceleratorArn": customARN, "PortRanges": gaRangesInput(1, 1), "Protocol": "TCP", "IdempotencyToken": "x5"}, "AcceleratorNotFoundException"},
		"missing accelerator":       {"CreateListener", map[string]any{"AcceleratorArn": h.accelerator + "0", "PortRanges": gaRangesInput(1, 1), "Protocol": "TCP", "IdempotencyToken": "x6"}, "AcceleratorNotFoundException"},
		"malformed accelerator":     {"CreateListener", map[string]any{"AcceleratorArn": "accelerator", "PortRanges": gaRangesInput(1, 1), "Protocol": "TCP", "IdempotencyToken": "x7"}, "InvalidArgumentException"},
		"listener ARN as group":     {"DescribeEndpointGroup", map[string]any{"EndpointGroupArn": l}, "InvalidArgumentException"},
		"group ARN as listener":     {"DescribeListener", map[string]any{"ListenerArn": l + "/endpoint-group/abc"}, "InvalidArgumentException"},
		"update overlap":            {"UpdateListener", map[string]any{"ListenerArn": h.listener("b", 200, 200), "PortRanges": gaRangesInput(85, 85)}, "InvalidPortRangeException"},
		"update missing":            {"UpdateListener", map[string]any{"ListenerArn": l + "0", "Protocol": "UDP"}, "ListenerNotFoundException"},
		"port 0":                    {"CreateListener", create("x8", gaRangesInput(0, 1)), "InvalidArgumentException"},
		"update inverted range":     {"UpdateListener", map[string]any{"ListenerArn": l, "PortRanges": gaRangesInput(9, 8)}, "InvalidPortRangeException"},
		"list malformed":            {"ListListeners", map[string]any{"AcceleratorArn": l}, "InvalidArgumentException"},
	} {
		t.Run(name, func(t *testing.T) { h.t = t; h.refused(c.op, c.in, 400, c.code) })
	}
	// A listener may keep its own ports when updated.
	expect(t, h.ga("UpdateListener", map[string]any{"ListenerArn": l, "PortRanges": gaRangesInput(80, 85)}), 200, "")
}

func TestGlobalAcceleratorRefusesInvalidEndpointGroupsWithoutChangingState(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	g := str(h.group(l, "us-east-1", map[string]any{"PortOverrides": []any{map[string]any{"ListenerPort": 80, "EndpointPort": 8080}},
		"EndpointConfigurations": []any{map[string]any{"EndpointId": "i-89abcdef"}}})["EndpointGroupArn"])
	other := h.listener("b", 443, 443)
	create := func(listener, region string, extra map[string]any) map[string]any {
		in := map[string]any{"ListenerArn": listener, "EndpointGroupRegion": region, "IdempotencyToken": "n-" + region + fmt.Sprint(len(extra))}
		for k, v := range extra {
			in[k] = v
		}
		return in
	}
	endpoint := func(id string) map[string]any {
		return map[string]any{"EndpointConfigurations": []any{map[string]any{"EndpointId": id}}}
	}
	eleven := []any{}
	for i := 0; i <= gaEndpointsPerGroup; i++ {
		eleven = append(eleven, map[string]any{"EndpointId": fmt.Sprintf("i-%08x", i)})
	}
	for name, c := range map[string]struct {
		op   string
		in   map[string]any
		code string
	}{
		"second group in Region":     {"CreateEndpointGroup", create(l, "us-east-1", nil), "EndpointGroupAlreadyExistsException"},
		"unserved Region":            {"CreateEndpointGroup", create(l, "eu-central-1", nil), "InvalidArgumentException"},
		"missing listener":           {"CreateEndpointGroup", create(l+"0", "ap-northeast-1", nil), "ListenerNotFoundException"},
		"interval 20":                {"CreateEndpointGroup", create(l, "ap-northeast-1", map[string]any{"HealthCheckIntervalSeconds": 20}), "InvalidArgumentException"},
		"threshold 11":               {"CreateEndpointGroup", create(l, "ap-northeast-1", map[string]any{"ThresholdCount": 11}), "InvalidArgumentException"},
		"dial over 100":              {"CreateEndpointGroup", create(l, "ap-northeast-1", map[string]any{"TrafficDialPercentage": 100.5}), "InvalidArgumentException"},
		"path pattern":               {"CreateEndpointGroup", create(l, "ap-northeast-1", map[string]any{"HealthCheckPath": "health"}), "InvalidArgumentException"},
		"load balancer elsewhere":    {"CreateEndpointGroup", create(l, "ap-northeast-1", endpoint("arn:aws:elasticloadbalancing:us-east-1:000000000000:loadbalancer/net/n/0123456789abcdef")), "InvalidArgumentException"},
		"other account":              {"CreateEndpointGroup", create(l, "ap-northeast-1", endpoint("arn:aws:elasticloadbalancing:ap-northeast-1:111111111111:loadbalancer/net/n/0123456789abcdef")), "InvalidArgumentException"},
		"gateway load balancer":      {"CreateEndpointGroup", create(l, "ap-northeast-1", endpoint("arn:aws:elasticloadbalancing:ap-northeast-1:000000000000:loadbalancer/gwy/n/0123456789abcdef")), "InvalidArgumentException"},
		"short instance id":          {"CreateEndpointGroup", create(l, "ap-northeast-1", endpoint("i-0123")), "InvalidArgumentException"},
		"subnet endpoint":            {"CreateEndpointGroup", create(l, "ap-northeast-1", endpoint("subnet-0123456789abcdef0")), "InvalidArgumentException"},
		"attachment":                 {"CreateEndpointGroup", create(l, "ap-northeast-1", map[string]any{"EndpointConfigurations": []any{map[string]any{"EndpointId": "i-01234567", "AttachmentArn": "arn:aws:globalaccelerator::000000000000:attachment/x"}}}), "InvalidArgumentException"},
		"duplicate endpoint":         {"CreateEndpointGroup", create(l, "ap-northeast-1", map[string]any{"EndpointConfigurations": []any{map[string]any{"EndpointId": "i-01234567"}, map[string]any{"EndpointId": "i-01234567"}}}), "InvalidArgumentException"},
		"eleven endpoints":           {"CreateEndpointGroup", create(l, "ap-northeast-1", map[string]any{"EndpointConfigurations": eleven}), "InvalidArgumentException"},
		"override into listener":     {"CreateEndpointGroup", create(other, "ap-northeast-1", map[string]any{"PortOverrides": []any{map[string]any{"ListenerPort": 443, "EndpointPort": 80}}}), "InvalidArgumentException"},
		"endpoint port reused":       {"CreateEndpointGroup", create(other, "ap-northeast-1", map[string]any{"PortOverrides": []any{map[string]any{"ListenerPort": 443, "EndpointPort": 8080}}}), "InvalidArgumentException"},
		"listener port twice":        {"UpdateEndpointGroup", map[string]any{"EndpointGroupArn": g, "PortOverrides": []any{map[string]any{"ListenerPort": 80, "EndpointPort": 1}, map[string]any{"ListenerPort": 80, "EndpointPort": 2}}}, "InvalidArgumentException"},
		"override missing port":      {"UpdateEndpointGroup", map[string]any{"EndpointGroupArn": g, "PortOverrides": []any{map[string]any{"ListenerPort": 80}}}, "InvalidArgumentException"},
		"override of a foreign port": {"UpdateEndpointGroup", map[string]any{"EndpointGroupArn": g, "PortOverrides": []any{map[string]any{"ListenerPort": 5555, "EndpointPort": 9000}}}, "InvalidArgumentException"},
		"listener drops override":    {"UpdateListener", map[string]any{"ListenerArn": l, "PortRanges": gaRangesInput(81, 81)}, "InvalidPortRangeException"},
		"listener covers override":   {"UpdateListener", map[string]any{"ListenerArn": other, "PortRanges": gaRangesInput(8000, 8100)}, "InvalidPortRangeException"},
		"new listener covers it":     {"CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(8080, 8080), "Protocol": "TCP", "IdempotencyToken": "z"}, "InvalidPortRangeException"},
		"add existing endpoint":      {"AddEndpoints", map[string]any{"EndpointGroupArn": g, "EndpointConfigurations": []any{map[string]any{"EndpointId": "i-01234567"}, map[string]any{"EndpointId": "i-01234567"}}}, "InvalidArgumentException"},
		"remove absent endpoint":     {"RemoveEndpoints", map[string]any{"EndpointGroupArn": g, "EndpointIdentifiers": []any{map[string]any{"EndpointId": "i-01234567"}}}, "InvalidArgumentException"},
		"update missing group":       {"UpdateEndpointGroup", map[string]any{"EndpointGroupArn": g + "0", "TrafficDialPercentage": 1}, "EndpointGroupNotFoundException"},
		"add to missing group":       {"AddEndpoints", map[string]any{"EndpointGroupArn": g + "0", "EndpointConfigurations": []any{}}, "EndpointGroupNotFoundException"},
		"malformed group":            {"RemoveEndpoints", map[string]any{"EndpointGroupArn": "group", "EndpointIdentifiers": []any{map[string]any{"EndpointId": "i-01234567"}}}, "InvalidArgumentException"},
		"remove twice in a request":  {"RemoveEndpoints", map[string]any{"EndpointGroupArn": g, "EndpointIdentifiers": []any{map[string]any{"EndpointId": "i-89abcdef"}, map[string]any{"EndpointId": "i-89abcdef"}}}, "InvalidArgumentException"},
		"add endpoint in group":      {"AddEndpoints", map[string]any{"EndpointGroupArn": g, "EndpointConfigurations": []any{map[string]any{"EndpointId": "i-89abcdef"}}}, "InvalidArgumentException"},
		"endpoint without id":        {"CreateEndpointGroup", create(l, "ap-northeast-1", map[string]any{"EndpointConfigurations": []any{map[string]any{"Weight": 1}}}), "InvalidArgumentException"},
		"malformed listener":         {"CreateEndpointGroup", create(h.accelerator, "ap-northeast-1", nil), "InvalidArgumentException"},
	} {
		t.Run(name, func(t *testing.T) { h.t = t; h.refused(c.op, c.in, 400, c.code) })
	}
	h.t = t
	expect(t, h.ga("RemoveEndpoints", map[string]any{"EndpointGroupArn": g, "EndpointIdentifiers": []any{map[string]any{"EndpointId": "i-89abcdef"}}}), 200, "")
	// Ten endpoints fill the group; an eleventh exceeds the quota.
	expect(t, h.ga("UpdateEndpointGroup", map[string]any{"EndpointGroupArn": g, "EndpointConfigurations": eleven[:10]}), 200, "")
	h.refused("AddEndpoints", map[string]any{"EndpointGroupArn": g, "EndpointConfigurations": []any{map[string]any{"EndpointId": "i-ffffffff"}}}, 400, "LimitExceededException")
	// The same endpoint port behind the same listener port in two groups is allowed.
	h.group(l, "ap-northeast-1", map[string]any{"PortOverrides": []any{map[string]any{"ListenerPort": 80, "EndpointPort": 8080}}})
	// A supplied ClientIPPreservationEnabled must match the endpoint to remove it.
	h.refused("RemoveEndpoints", map[string]any{"EndpointGroupArn": g, "EndpointIdentifiers": []any{map[string]any{"EndpointId": "i-00000000", "ClientIPPreservationEnabled": true}}}, 400, "InvalidArgumentException")
	expect(t, h.ga("RemoveEndpoints", map[string]any{"EndpointGroupArn": g, "EndpointIdentifiers": []any{map[string]any{"EndpointId": "i-00000000"}}}), 200, "")
}

func TestGlobalAcceleratorAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	g := str(h.group(l, "us-east-1", nil)["EndpointGroupArn"])
	missing := l + "0"
	cases := []struct {
		op, target string
		in         map[string]any
	}{
		{"CreateListener", h.accelerator, map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(1, 1), "Protocol": "TCP", "IdempotencyToken": "d"}},
		{"ListListeners", h.accelerator, map[string]any{"AcceleratorArn": h.accelerator}},
		{"DescribeListener", l, map[string]any{"ListenerArn": l}},
		{"DescribeListener", missing, map[string]any{"ListenerArn": missing}},
		{"UpdateListener", l, map[string]any{"ListenerArn": l, "Protocol": "UDP"}},
		{"DeleteListener", l, map[string]any{"ListenerArn": l}},
		{"CreateEndpointGroup", l, map[string]any{"ListenerArn": l, "EndpointGroupRegion": "ap-northeast-1", "IdempotencyToken": "d"}},
		{"ListEndpointGroups", l, map[string]any{"ListenerArn": l}},
		{"DescribeEndpointGroup", g, map[string]any{"EndpointGroupArn": g}},
		{"UpdateEndpointGroup", g, map[string]any{"EndpointGroupArn": g, "TrafficDialPercentage": 1}},
		{"DeleteEndpointGroup", g, map[string]any{"EndpointGroupArn": g}},
		{"AddEndpoints", g, map[string]any{"EndpointGroupArn": g, "EndpointConfigurations": []any{map[string]any{"EndpointId": "i-01234567"}}}},
		{"RemoveEndpoints", g, map[string]any{"EndpointGroupArn": g, "EndpointIdentifiers": []any{map[string]any{"EndpointId": "i-01234567"}}}},
	}
	for _, c := range cases {
		action := "globalaccelerator:" + c.op
		h.policy.deny[action+" "+c.target] = true
		// The API reference documents AccessDeniedException as HTTP 400.
		h.refused(c.op, c.in, 400, "AccessDeniedException")
		delete(h.policy.deny, action+" "+c.target)
	}
	// AddEndpoints and RemoveEndpoints also need UpdateEndpointGroup.
	h.policy.deny["globalaccelerator:UpdateEndpointGroup "+g] = true
	h.refused("AddEndpoints", cases[11].in, 400, "AccessDeniedException")
	h.refused("RemoveEndpoints", cases[12].in, 400, "AccessDeniedException")
	delete(h.policy.deny, "globalaccelerator:UpdateEndpointGroup "+g)
	h.policy.calls = nil
	expect(t, h.ga("AddEndpoints", cases[11].in), 200, "")
	want := []string{"simulator-admin globalaccelerator:AddEndpoints " + g, "simulator-admin globalaccelerator:UpdateEndpointGroup " + g}
	if !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("authorization calls %v", h.policy.calls)
	}
	h.policy.calls = nil
	expect(t, h.ga("CreateListener", cases[0].in), 200, "")
	if want := []string{"simulator-admin globalaccelerator:CreateListener " + h.accelerator}; !reflect.DeepEqual(h.policy.calls, want) {
		t.Fatalf("create listener authorization %v", h.policy.calls)
	}
}

func TestGlobalAcceleratorStateSurvivesRestart(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	g := str(h.group(l, "ap-northeast-1", map[string]any{"EndpointConfigurations": []any{map[string]any{"EndpointId": "i-01234567", "Weight": 3}}})["EndpointGroupArn"])
	before := h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": g})
	engine, err := New(h.db, h.engine.cfg, []*Service{globalAccelerator})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	after := h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": g})
	if !reflect.DeepEqual(before.body, after.body) {
		t.Fatalf("restart changed the group:\n%v\n%v", before.body, after.body)
	}
}

// AWS runs every Global Accelerator API operation in us-west-2; a request
// signed for any other served Region is refused before anything is read or
// written, accelerators included.
func TestGlobalAcceleratorRefusesRequestsOutsideUSWest2(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	for _, region := range []string{"us-east-1", "ap-northeast-1"} {
		for _, c := range []struct {
			op string
			in map[string]any
		}{
			{"CreateAccelerator", map[string]any{"Name": "b", "Enabled": false, "IdempotencyToken": "b"}},
			{"ListAccelerators", map[string]any{}},
			{"DescribeAccelerator", map[string]any{"AcceleratorArn": h.accelerator}},
			{"CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(90, 90), "Protocol": "TCP", "IdempotencyToken": "x"}},
			{"DescribeListener", map[string]any{"ListenerArn": l}},
			{"DeleteListener", map[string]any{"ListenerArn": l}},
			{"CreateCrossAccountAttachment", map[string]any{"Name": "x", "IdempotencyToken": "x"}},
		} {
			before := h.snapshot()
			h.policy.calls = nil
			r := gaIn(h.harness, region, c.op, c.in)
			expect(t, r, 400, "InvalidArgumentException")
			if !strings.Contains(r.raw, "us-west-2") || len(h.policy.calls) != 0 || h.snapshot() != before {
				t.Fatalf("%s in %s: %s, authorization %v", c.op, region, r.raw, h.policy.calls)
			}
		}
	}
	expect(t, h.ga("DescribeListener", map[string]any{"ListenerArn": l}), 200, "")
}

// Accelerators stored by the previous release (generic rows with no listener
// table entries) keep working and take listeners.
func TestGlobalAcceleratorLegacyAcceleratorRowsTakeListeners(t *testing.T) {
	h := newGA(t)
	legacy := "arn:aws:globalaccelerator::000000000000:accelerator/11111111-2222-4333-8444-555555555555"
	document := `{"AcceleratorArn":"` + legacy + `","CreatedTime":"2026-11-01T00:00:00.123Z","Enabled":false,"Events":[],"IdempotencyToken":"t","IpAddressType":"IPV4","IpSets":[],"LastModifiedTime":"2026-11-01T00:00:00.123Z","Name":"old","Status":"DEPLOYED"}`
	if _, err := h.db.Exec("INSERT INTO aws_catalog_resources VALUES('globalaccelerator','aws-global','accelerator','','11111111-2222-4333-8444-555555555555','old',?,?,'{}',999,1)", legacy, document); err != nil {
		t.Fatal(err)
	}
	expect(t, h.ga("DescribeAccelerator", map[string]any{"AcceleratorArn": legacy}), 200, "")
	r := h.ga("CreateListener", map[string]any{"AcceleratorArn": legacy, "PortRanges": gaRangesInput(80, 80), "Protocol": "TCP", "IdempotencyToken": "legacy"})
	expect(t, r, 200, "")
	h.refused("DeleteAccelerator", map[string]any{"AcceleratorArn": legacy}, 400, "AssociatedListenerFoundException")
	expect(t, h.ga("DeleteListener", map[string]any{"ListenerArn": str(r.body["Listener"].(map[string]any)["ListenerArn"])}), 200, "")
	expect(t, h.ga("DeleteAccelerator", map[string]any{"AcceleratorArn": legacy}), 200, "")
}

func TestGlobalAcceleratorDamagedRowsAreReportedNotGuessed(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	g := str(h.group(l, "us-east-1", nil)["EndpointGroupArn"])
	for _, damage := range []struct{ table, column, value, op, member, arn string }{
		{"aws_ga_listeners", "port_ranges", "[]", "DescribeListener", "ListenerArn", l},
		{"aws_ga_listeners", "port_ranges", `[{"FromPort":80,"ToPort":80}]x`, "ListListeners", "AcceleratorArn", h.accelerator},
		{"aws_ga_endpoint_groups", "endpoints", `[{"EndpointId":"i-01234567","Weight":1,"Extra":1}]`, "DescribeEndpointGroup", "EndpointGroupArn", g},
		{"aws_ga_endpoint_groups", "port_overrides", `null x`, "ListEndpointGroups", "ListenerArn", l},
	} {
		var original string
		if err := h.db.QueryRow("SELECT " + damage.column + " FROM " + damage.table).Scan(&original); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.Exec("UPDATE "+damage.table+" SET "+damage.column+"=?", damage.value); err != nil {
			t.Fatal(err)
		}
		expect(t, h.ga(damage.op, map[string]any{damage.member: damage.arn}), 500, "")
		var kept string
		if err := h.db.QueryRow("SELECT " + damage.column + " FROM " + damage.table).Scan(&kept); err != nil || kept != damage.value {
			t.Fatalf("damaged row was rewritten: %q %v", kept, err)
		}
		if _, err := h.db.Exec("UPDATE "+damage.table+" SET "+damage.column+"=?", original); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGlobalAcceleratorConcurrentWritesNeverFailInternally(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	g := str(h.group(l, "us-east-1", nil)["EndpointGroupArn"])
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			r := h.ga("AddEndpoints", map[string]any{"EndpointGroupArn": g, "EndpointConfigurations": []any{map[string]any{"EndpointId": fmt.Sprintf("i-%08x", i)}}})
			statuses <- r.status
		}(i)
		go func(i int) {
			defer wg.Done()
			r := h.ga("CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(1000+i, 1000+i), "Protocol": "TCP", "IdempotencyToken": fmt.Sprint("c", i)})
			statuses <- r.status
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != 200 && status != 400 {
			t.Fatalf("concurrent write returned %d", status)
		}
	}
	var listeners int
	var endpoints string
	if err := h.db.QueryRow("SELECT (SELECT count(*) FROM aws_ga_listeners), (SELECT endpoints FROM aws_ga_endpoint_groups)").Scan(&listeners, &endpoints); err != nil {
		t.Fatal(err)
	}
	if listeners != gaListenersPerAccelerator || strings.Count(endpoints, "EndpointId") != gaEndpointsPerGroup {
		t.Fatalf("limits not held under concurrency: %d listeners, %s", listeners, endpoints)
	}
}

func TestGlobalAcceleratorUnboundOperationsStayUnimplemented(t *testing.T) {
	h := newGA(t)
	for _, op := range []string{"CreateCustomRoutingListener", "CreateCustomRoutingEndpointGroup", "DescribeAcceleratorAttributes", "UpdateAcceleratorAttributes", "ProvisionByoipCidr", "ListCustomRoutingPortMappings"} {
		expect(t, h.ga(op, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestGlobalAcceleratorWritesSurviveStorageFaults(t *testing.T) {
	type fixture struct{ accelerator, listener, group string }
	cases := []struct {
		name string
		op   string
		in   func(f fixture) map[string]any
	}{
		{"create listener", "CreateListener", func(f fixture) map[string]any {
			return map[string]any{"AcceleratorArn": f.accelerator, "PortRanges": gaRangesInput(81, 81), "Protocol": "TCP", "IdempotencyToken": "l2"}
		}},
		{"update listener", "UpdateListener", func(f fixture) map[string]any {
			return map[string]any{"ListenerArn": f.listener, "PortRanges": gaRangesInput(82, 83)}
		}},
		{"create group", "CreateEndpointGroup", func(f fixture) map[string]any {
			return map[string]any{"ListenerArn": f.listener, "EndpointGroupRegion": "ap-northeast-1", "IdempotencyToken": "g2",
				"EndpointConfigurations": []any{map[string]any{"EndpointId": "i-01234567"}}}
		}},
		{"update group", "UpdateEndpointGroup", func(f fixture) map[string]any {
			return map[string]any{"EndpointGroupArn": f.group, "TrafficDialPercentage": 50.0, "PortOverrides": []any{map[string]any{"ListenerPort": int64(80), "EndpointPort": int64(9000)}}}
		}},
		{"add endpoints", "AddEndpoints", func(f fixture) map[string]any {
			return map[string]any{"EndpointGroupArn": f.group, "EndpointConfigurations": []any{map[string]any{"EndpointId": "i-89abcdef"}}}
		}},
		{"remove endpoints", "RemoveEndpoints", func(f fixture) map[string]any {
			return map[string]any{"EndpointGroupArn": f.group, "EndpointIdentifiers": []any{map[string]any{"EndpointId": "i-01234567"}}}
		}},
		{"delete group", "DeleteEndpointGroup", func(f fixture) map[string]any { return map[string]any{"EndpointGroupArn": f.group} }},
		{"delete accelerator", "DeleteAccelerator", func(f fixture) map[string]any { return map[string]any{"AcceleratorArn": f.accelerator} }},
	}
	for _, c := range cases {
		setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
			now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
			cfg := Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
				Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
			e, err := New(db, cfg, []*Service{globalAccelerator})
			if err != nil {
				t.Fatal(err)
			}
			b := e.bindings[0]
			call := func(name string, input map[string]any) (map[string]any, error) {
				return (&request{e: e, b: b, op: b.ops[name], official: b.model.Operations[name], principal: "simulator-admin", ctx: t.Context(), w: httptest.NewRecorder(), region: "aws-global", input: input}).execute()
			}
			var f fixture
			acc, err := call("CreateAccelerator", map[string]any{"Name": "a", "Enabled": false, "IdempotencyToken": "a"})
			if err != nil {
				t.Fatal(err)
			}
			f.accelerator = acc["Accelerator"].(map[string]any)["AcceleratorArn"].(string)
			if c.op != "DeleteAccelerator" {
				l, err := call("CreateListener", map[string]any{"AcceleratorArn": f.accelerator, "PortRanges": gaRangesInput(80, 80), "Protocol": "TCP", "IdempotencyToken": "l"})
				if err != nil {
					t.Fatal(err)
				}
				f.listener = l["Listener"].(map[string]any)["ListenerArn"].(string)
				g, err := call("CreateEndpointGroup", map[string]any{"ListenerArn": f.listener, "EndpointGroupRegion": "us-east-1", "IdempotencyToken": "g",
					"EndpointConfigurations": []any{map[string]any{"EndpointId": "i-01234567"}}})
				if err != nil {
					t.Fatal(err)
				}
				f.group = g["EndpointGroup"].(map[string]any)["EndpointGroupArn"].(string)
			}
			return func(context.Context) error {
				_, err := call(c.op, c.in(f))
				return err
			}
		}
		t.Run(c.name, func(t *testing.T) {
			t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
			t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
		})
	}
}

func TestGlobalAcceleratorIdempotencyTokensReplayOrRefuse(t *testing.T) {
	h := newGA(t)
	in := map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(80, 80), "Protocol": "TCP", "ClientAffinity": "SOURCE_IP", "IdempotencyToken": "l"}
	first := h.ga("CreateListener", in)
	expect(t, first, 200, "")
	l := str(first.body["Listener"].(map[string]any)["ListenerArn"])
	if first.body["Listener"].(map[string]any)["ClientAffinity"] != "SOURCE_IP" {
		t.Fatalf("client affinity %v", first.body)
	}
	group := map[string]any{"ListenerArn": l, "EndpointGroupRegion": "us-east-1", "IdempotencyToken": "g"}
	created := h.ga("CreateEndpointGroup", group)
	expect(t, created, 200, "")
	replay := h.ga("CreateEndpointGroup", group)
	expect(t, replay, 200, "")
	if !reflect.DeepEqual(replay.body, created.body) {
		t.Fatalf("replay %v, created %v", replay.body, created.body)
	}
	h.refused("CreateEndpointGroup", map[string]any{"ListenerArn": l, "EndpointGroupRegion": "ap-northeast-1", "IdempotencyToken": "g"}, 400, "InvalidArgumentException")
	// A token whose resource was deleted is not reused for a new resource.
	expect(t, h.ga("DeleteEndpointGroup", map[string]any{"EndpointGroupArn": created.body["EndpointGroup"].(map[string]any)["EndpointGroupArn"]}), 200, "")
	h.refused("CreateEndpointGroup", group, 400, "InvalidArgumentException")
	expect(t, h.ga("DeleteListener", map[string]any{"ListenerArn": l}), 200, "")
	h.refused("CreateListener", in, 400, "InvalidArgumentException")
	// After the simulator's 24-hour token lifetime (the API reference documents none) the token creates afresh.
	h.now = h.now.Add(24*time.Hour + time.Second)
	expect(t, h.ga("CreateListener", in), 200, "")
	// A full token budget refuses a create before anything is stored.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_catalog_idempotency SELECT 'filler','aws-global','Filler',printf('t%d',i),'f','a',? FROM n`, maxIdempotencyRows, h.now.Unix()); err != nil {
		t.Fatal(err)
	}
	h.refused("CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(81, 81), "Protocol": "TCP", "IdempotencyToken": "full"}, 400, "LimitExceededException")
}

func TestGlobalAcceleratorDamagedRowsStopWritesThatReadThem(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	g := str(h.group(l, "us-east-1", nil)["EndpointGroupArn"])
	if _, err := h.db.Exec("UPDATE aws_ga_listeners SET port_ranges='[]'"); err != nil {
		t.Fatal(err)
	}
	h.refused("CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(81, 81), "Protocol": "TCP", "IdempotencyToken": "b"}, 500, "")
	if _, err := h.db.Exec(`UPDATE aws_ga_listeners SET port_ranges='[{"FromPort":80,"ToPort":80}]'`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("UPDATE aws_ga_endpoint_groups SET endpoints='{}'"); err != nil {
		t.Fatal(err)
	}
	h.refused("UpdateEndpointGroup", map[string]any{"EndpointGroupArn": g, "TrafficDialPercentage": 5}, 500, "")
	h.refused("CreateListener", map[string]any{"AcceleratorArn": h.accelerator, "PortRanges": gaRangesInput(81, 81), "Protocol": "TCP", "IdempotencyToken": "c"}, 500, "")
}

func TestGlobalAcceleratorAcceleratorQuotasAreTheDocumentedOnes(t *testing.T) {
	h := newGA(t)
	for i := 1; i < 20; i++ {
		h.createAccelerator(fmt.Sprint("s", i))
	}
	h.refused("CreateAccelerator", map[string]any{"Name": "s20", "Enabled": false, "IdempotencyToken": "s20"}, 400, "LimitExceededException")
	for i := 0; i < 10; i++ {
		expect(t, h.ga("CreateCustomRoutingAccelerator", map[string]any{"Name": fmt.Sprint("c", i), "Enabled": false, "IdempotencyToken": fmt.Sprint("c", i)}), 200, "")
	}
	h.refused("CreateCustomRoutingAccelerator", map[string]any{"Name": "c10", "Enabled": false, "IdempotencyToken": "c10"}, 400, "LimitExceededException")
}

// The default health check port is the listener's first port when read, so it
// follows a listener update; an explicit port is kept.
func TestGlobalAcceleratorDefaultHealthCheckPortFollowsTheListener(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	g := str(h.group(l, "us-east-1", nil)["EndpointGroupArn"])
	expect(t, h.ga("UpdateListener", map[string]any{"ListenerArn": l, "PortRanges": gaRangesInput(8000, 8001, 90, 90)}), 200, "")
	r := h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": g})
	if fmt.Sprint(r.body["EndpointGroup"].(map[string]any)["HealthCheckPort"]) != "8000" {
		t.Fatalf("default health check port %v", r.body)
	}
	expect(t, h.ga("UpdateEndpointGroup", map[string]any{"EndpointGroupArn": g, "HealthCheckPort": 81}), 200, "")
	expect(t, h.ga("UpdateListener", map[string]any{"ListenerArn": l, "PortRanges": gaRangesInput(70, 70)}), 200, "")
	r = h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": g})
	if fmt.Sprint(r.body["EndpointGroup"].(map[string]any)["HealthCheckPort"]) != "81" {
		t.Fatalf("explicit health check port %v", r.body)
	}
}

// A database that holds another object under a listener table name is
// refused at start-up instead of being served or repaired silently.
func TestGlobalAcceleratorStartupRefusesForeignObjectInPlaceOfTables(t *testing.T) {
	h := newHarness(t)
	if _, err := h.db.Exec("DROP TABLE aws_ga_endpoint_groups; DROP TABLE aws_ga_listeners; CREATE VIEW aws_ga_listeners AS SELECT 1 AS arn"); err != nil {
		t.Fatal(err)
	}
	if _, err := New(h.db, h.engine.cfg, []*Service{globalAccelerator}); err == nil {
		t.Fatal("start-up accepted a view in place of the listener table")
	}
}

// The served reference names the status the wire answers for an IAM denial:
// HTTP 400, as the Global Accelerator API reference documents, and no 403.
func TestGlobalAcceleratorReferenceAndWireAgreeOnAccessDenied(t *testing.T) {
	h := newGA(t)
	h.policy.deny["globalaccelerator:ListAccelerators"] = true
	denied := h.ga("ListAccelerators", map[string]any{})
	expect(t, denied, 400, "AccessDeniedException")
	responses := h.binding(gaModel).openAPI()["paths"].(map[string]any)["/"].(map[string]any)["post"].(map[string]any)["responses"].(map[string]any)
	if _, ok := responses["403"]; ok {
		t.Fatalf("reference still lists HTTP 403: %v", responses)
	}
	if description := fmt.Sprint(responses[fmt.Sprint(denied.status)]); !strings.Contains(description, "AccessDeniedException") {
		t.Fatalf("reference response %d does not name AccessDeniedException: %v", denied.status, responses)
	}
}

// deletingQuerier deletes an endpoint group and its listener before any
// second statement it serves, as concurrent DeleteEndpointGroup and
// DeleteListener requests could between two reads.
type deletingQuerier struct {
	db              *sql.DB
	group, listener string
	served          int
}

func (d *deletingQuerier) before() {
	if d.served++; d.served == 2 {
		_, _ = d.db.Exec("DELETE FROM aws_ga_endpoint_groups WHERE arn=?", d.group)
		_, _ = d.db.Exec("DELETE FROM aws_ga_listeners WHERE arn=?", d.listener)
	}
}

func (d *deletingQuerier) QueryRow(query string, args ...any) *sql.Row {
	d.before()
	return d.db.QueryRow(query, args...)
}

func (d *deletingQuerier) Query(query string, args ...any) (*sql.Rows, error) {
	d.before()
	return d.db.Query(query, args...)
}

// A group read concurrently with the deletion of the group and its listener
// is either read whole or reported as EndpointGroupNotFoundException, never
// as an internal error.
func TestGlobalAcceleratorGroupReadSurvivesConcurrentDeletes(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	g := str(h.group(l, "us-east-1", nil)["EndpointGroupArn"])
	group, listener, err := gaReadGroup(&deletingQuerier{db: h.db, group: g, listener: l}, g)
	if err != nil || group.ARN != g || listener.ARN != l {
		t.Fatalf("read of a group deleted after the first statement: %v %v %v", group, listener, err)
	}
	if _, err := h.db.Exec("DELETE FROM aws_ga_endpoint_groups WHERE arn=?", g); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gaReadGroup(h.db, g); !strings.Contains(fmt.Sprint(err), "does not exist") {
		t.Fatalf("missing group: %v", err)
	}
	expect(t, h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": g}), 400, "EndpointGroupNotFoundException")
}

// ListEndpointGroups reads the listener and the list of its groups in one
// transaction. Right before the group statement runs, another connection
// tries to delete the group and its listener, as concurrent
// DeleteEndpointGroup and DeleteListener requests could: the delete cannot
// land between the two reads, so the list still shows the group.
func TestGlobalAcceleratorListEndpointGroupsReadsInOneTransaction(t *testing.T) {
	h := newGA(t)
	l := h.listener("a", 80, 80)
	g := str(h.group(l, "us-east-1", nil)["EndpointGroupArn"])
	var seq int
	var name, path string
	if err := h.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite3", (&url.URL{Scheme: "file", Path: path, RawQuery: url.Values{"_pragma": {"busy_timeout(0)", "foreign_keys(ON)"}}.Encode()}).String())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	fired, inTransaction := 0, false
	var deleted error
	conn, err := h.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Raw(func(raw any) error {
		c := raw.(sqlitedriver.Conn).Raw()
		return c.Trace(sqlite3.TRACE_STMT, func(_ sqlite3.TraceEvent, _ any, text any) error {
			if s, _ := text.(string); fired == 0 && strings.Contains(s, "FROM aws_ga_endpoint_groups WHERE listener_arn=?") {
				fired++
				inTransaction = !c.GetAutocommit()
				if _, deleted = other.Exec("DELETE FROM aws_ga_endpoint_groups WHERE arn=?", g); deleted == nil {
					_, deleted = other.Exec("DELETE FROM aws_ga_listeners WHERE arn=?", l)
				}
			}
			return nil
		})
	})
	if closeErr := conn.Close(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	r := h.ga("ListEndpointGroups", map[string]any{"ListenerArn": l})
	if fired != 1 {
		t.Fatalf("the group statement ran %d times", fired)
	}
	if !inTransaction || deleted == nil {
		t.Fatalf("the group statement ran outside the listener's transaction (in transaction %v, delete error %v)", inTransaction, deleted)
	}
	expect(t, r, 200, "")
	if groups, _ := r.body["EndpointGroups"].([]any); len(groups) != 1 || str(groups[0].(map[string]any)["EndpointGroupArn"]) != g {
		t.Fatalf("groups read beside a concurrent delete: %v", r.body)
	}
}

// The shares are the examples of the traffic dial and endpoint weight pages
// and of the AWS blog on traffic management with Global Accelerator.
func TestGlobalAcceleratorSelectionFollowsDialsWeightsAndHealth(t *testing.T) {
	const flows = 10000
	groups := func(dials ...float64) []gaGroup {
		var out []gaGroup
		for i, dial := range dials {
			region := []string{"eu", "us", "ap"}[i]
			out = append(out, gaGroup{Region: region, Dial: dial, Endpoints: []gaEndpoint{{EndpointID: region + "-a", Weight: 64}, {EndpointID: region + "-b", Weight: 192}, {EndpointID: region + "-off"}}})
		}
		return out
	}
	for _, c := range []struct {
		name   string
		groups []gaGroup
		down   []string
		want   map[string]float64
	}{
		{"weights share one group", groups(100, 100), nil, map[string]float64{"WEIGHT eu-a": .25, "WEIGHT eu-b": .75}},
		{"dials 50 and 50 leave none over", groups(50, 50), nil, map[string]float64{"WEIGHT eu-a": .125, "WEIGHT eu-b": .375, "WEIGHT us-a": .125, "WEIGHT us-b": .375}},
		{"each dial applies to what reaches it", groups(50, 75, 100), []string{"eu-a", "us-a", "ap-a"}, map[string]float64{"WEIGHT eu-b": .5, "WEIGHT us-b": .375, "WEIGHT ap-b": .125}},
		{"failover ignores a dial of 0", groups(100, 0), []string{"eu-a", "eu-b", "us-b"}, map[string]float64{"FAILOVER us-a": 1}},
		{"fail open in the nearest group", groups(0, 100), []string{"eu-a", "eu-b", "us-a", "us-b"}, map[string]float64{"FAIL_OPEN eu-a": 1. / 3, "FAIL_OPEN eu-b": 1. / 3, "FAIL_OPEN eu-off": 1. / 3}},
		{"every dial at 0", groups(0, 0), nil, map[string]float64{"NONE ": 1}},
	} {
		health, got := map[string]string{}, map[string]float64{}
		for _, id := range c.down {
			health[id] = gaUnhealthy
		}
		for i := range flows {
			client := netip.AddrPortFrom(netip.AddrFrom4([4]byte{203, 0, byte(i >> 8), byte(i)}), 50000)
			route := gaSelect(gaListener{AcceleratorARN: "acc", Protocol: "TCP"}, c.groups, health, client, 443)
			got[route.Selection+" "+route.EndpointID] += 1. / flows
		}
		for key := range got {
			if diff := got[key] - c.want[key]; len(got) != len(c.want) || diff > .015 || diff < -.015 {
				t.Errorf("%s: shares %v, want %v", c.name, got, c.want)
				break
			}
		}
	}
}

func TestGlobalAcceleratorRouteRequest(t *testing.T) {
	h := newGA(t)
	alb := func(name string) string {
		return "arn:aws:elasticloadbalancing:ap-northeast-1:000000000000:loadbalancer/app/" + name + "/0123456789abcdef"
	}
	checked := map[string]bool{alb("up"): true} // healthy by observed load balancer
	h.engine.cfg.LoadBalancerHealth = func(_ context.Context, _ *sql.Tx, arn string) (bool, bool, error) {
		healthy, observed := checked[arn]
		return healthy, observed, nil
	}
	l := h.listener("a", 443, 443)
	h.group(l, "us-east-1", nil)
	group := h.group(l, "ap-northeast-1", map[string]any{"PortOverrides": []any{map[string]any{"ListenerPort": 443, "EndpointPort": 8443}},
		"EndpointConfigurations": []any{map[string]any{"EndpointId": alb("up")}, map[string]any{"EndpointId": alb("new"), "Weight": 0}}})
	states := func() (out []string) {
		read := h.ga("DescribeEndpointGroup", map[string]any{"EndpointGroupArn": group["EndpointGroupArn"]})
		for _, e := range read.body["EndpointGroup"].(map[string]any)["EndpointDescriptions"].([]any) {
			out = append(out, str(e.(map[string]any)["HealthState"]))
		}
		return out
	}
	ask := func(method, query string) reply {
		req := httptest.NewRequest(method, gaRoutePath+"?"+query, nil)
		req.Header.Set("X-Simulator-Service", gaModel)
		req.Header.Set("X-Simulator-Region", gaRegion)
		return h.do(req)
	}
	query := "listener=" + l + "&port=443&nearest=ap-northeast-1,us-east-1&client=203.0.113.10:"
	first := ask("GET", query+"50000")
	expect(t, first, 200, "")
	if first.body["endpointId"] != alb("up") || first.body["selection"] != "WEIGHT" || first.body["healthState"] != "HEALTHY" || fmt.Sprint(first.body["endpointPort"]) != "8443" || first.body["trafficMoved"] != false {
		t.Fatal(first.raw)
	}
	if again := ask("GET", query+"50000"); again.raw != first.raw {
		t.Fatal("the same connection got another answer", again.raw)
	}
	if got := states(); !slices.Equal(got, []string{"HEALTHY", "INITIAL"}) {
		t.Fatal(got)
	}
	// The only weighted endpoint fails its checks: no group can take over.
	checked[alb("up")] = false
	if open := ask("GET", query+"50000"); open.body["selection"] != "FAIL_OPEN" || states()[0] != "UNHEALTHY" {
		t.Fatal(open.raw)
	}
	// With SOURCE_IP the source port of the client does not matter.
	expect(t, h.ga("UpdateListener", map[string]any{"ListenerArn": l, "ClientAffinity": "SOURCE_IP"}), 200, "")
	before, chosen := h.snapshot(), ask("GET", query+"1").body["endpointId"]
	for port := 2; port < 20; port++ {
		if got := ask("GET", fmt.Sprint(query, port)); got.body["endpointId"] != chosen {
			t.Fatal("SOURCE_IP affinity lost", got.raw)
		}
	}
	expect(t, ask("GET", strings.Replace(query, "port=443", "port=80", 1)+"1"), 400, "InvalidArgumentException")
	expect(t, ask("GET", strings.Replace(query, ",us-east-1", "", 1)+"1"), 400, "InvalidArgumentException")
	expect(t, ask("GET", query+"1&extra=1"), 400, "InvalidArgumentException")
	expect(t, ask("GET", strings.Replace(query, l, l+"0", 1)+"1"), 400, "ListenerNotFoundException")
	expect(t, ask("POST", query+"1"), 405, "InvalidArgumentException")
	for _, action := range []string{"DescribeListener", "ListEndpointGroups"} {
		h.policy.deny["globalaccelerator:"+action+" "+l] = true
		expect(t, ask("GET", query+"1"), 400, "AccessDeniedException")
		delete(h.policy.deny, "globalaccelerator:"+action+" "+l)
	}
	if h.snapshot() != before {
		t.Fatal("a route selection changed state")
	}
}
