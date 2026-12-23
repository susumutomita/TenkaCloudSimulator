package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// mcCall sends a MediaConnect REST request signed for a Region.
func (h *harness) mcCall(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "mediaconnect", region)
	return h.do(req)
}

func (h *harness) mc(method, path string, input any) reply {
	h.t.Helper()
	return h.mcCall("us-east-1", method, path, input)
}

func mcSourceInput(name string) map[string]any {
	return map[string]any{"name": name, "protocol": "rtp", "ingestPort": 5000, "whitelistCidr": "10.0.0.0/16", "description": "camera"}
}

func mcOutputInput(name string) map[string]any {
	return map[string]any{"name": name, "protocol": "rtp", "destination": "198.51.100.10", "port": 5004}
}

// mcFlow creates a flow with one source and returns the flow body.
func (h *harness) mcFlow(name string, extra map[string]any) map[string]any {
	h.t.Helper()
	input := map[string]any{"name": name, "source": mcSourceInput("primary")}
	for key, value := range extra {
		input[key] = value
	}
	created := h.mc("POST", "/v1/flows", input)
	expect(h.t, created, 201, "")
	return created.body["flow"].(map[string]any)
}

func mcPath(arn string) string { return "/v1/flows/" + escapeARN(arn) }

func (h *harness) mcRows() int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='mediaconnect' AND kind IN ('flow','source','output')").Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *harness) mcState() string {
	h.t.Helper()
	rows, err := h.db.Query("SELECT kind, arn, document, tags, generation FROM aws_catalog_resources WHERE service='mediaconnect' ORDER BY seq")
	if err != nil {
		h.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind, arn, document, tags string
		var generation int64
		if err := rows.Scan(&kind, &arn, &document, &tags, &generation); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, fmt.Sprint(kind, arn, document, tags, generation))
	}
	return strings.Join(out, "\n")
}

func TestMediaConnectFlowWireShape(t *testing.T) {
	h := newHarness(t, mediaConnect)
	flow := h.mcFlow("game", map[string]any{
		"availabilityZone":     "us-east-1a",
		"flowSize":             "MEDIUM",
		"flowTags":             map[string]any{"team": "video"},
		"maintenance":          map[string]any{"maintenanceDay": "Tuesday", "maintenanceStartHour": "03:00"},
		"sourceFailoverConfig": map[string]any{"failoverMode": "FAILOVER", "state": "ENABLED", "recoveryWindow": 200, "sourcePriority": map[string]any{"primarySource": "primary"}},
		"outputs": []any{mcOutputInput("out-a"), map[string]any{"name": "out-b", "protocol": "srt-listener", "port": 7000, "outputStatus": "DISABLED",
			"cidrAllowList": []any{"192.0.2.0/24"}, "minLatency": 120, "outputTags": map[string]any{"use": "backup"}}},
	})
	arn := str(flow["flowArn"])
	if !strings.HasPrefix(arn, "arn:aws:mediaconnect:us-east-1:000000000000:flow:") || !strings.HasSuffix(arn, ":game") {
		t.Fatalf("flow ARN %s", arn)
	}
	if flow["status"] != "STANDBY" || flow["availabilityZone"] != "us-east-1a" || flow["name"] != "game" || flow["flowSize"] != "MEDIUM" {
		t.Fatalf("flow %v", flow)
	}
	for _, absent := range []string{"egressIp", "vpcInterfaces", "mediaStreams", "sourceMonitoringConfig"} {
		if _, ok := flow[absent]; ok {
			t.Fatalf("flow reports %s: %v", absent, flow)
		}
	}
	if entitlements := flow["entitlements"].([]any); len(entitlements) != 0 {
		t.Fatalf("entitlements %v", entitlements)
	}
	source := flow["source"].(map[string]any)
	if !strings.HasPrefix(str(source["sourceArn"]), "arn:aws:mediaconnect:us-east-1:000000000000:source:") || source["name"] != "primary" ||
		source["ingestPort"] != json.Number("5000") || source["whitelistCidr"] != "10.0.0.0/16" || source["description"] != "camera" {
		t.Fatalf("source %v", source)
	}
	if _, ok := source["ingestIp"]; ok {
		t.Fatal("the simulator assigns no ingest address")
	}
	if source["transport"].(map[string]any)["protocol"] != "rtp" || len(flow["sources"].([]any)) != 1 {
		t.Fatalf("source transport %v", flow)
	}
	outputs := flow["outputs"].([]any)
	a, b := outputs[0].(map[string]any), outputs[1].(map[string]any)
	if a["outputStatus"] != "ENABLED" || a["destination"] != "198.51.100.10" || a["port"] != json.Number("5004") ||
		!strings.HasPrefix(str(a["outputArn"]), "arn:aws:mediaconnect:us-east-1:000000000000:output:") {
		t.Fatalf("output a %v", a)
	}
	if b["outputStatus"] != "DISABLED" || b["transport"].(map[string]any)["minLatency"] != json.Number("120") ||
		b["transport"].(map[string]any)["cidrAllowList"].([]any)[0] != "192.0.2.0/24" {
		t.Fatalf("output b %v", b)
	}
	if _, ok := b["listenerAddress"]; ok {
		t.Fatal("the simulator assigns no listener address")
	}
	failover := flow["sourceFailoverConfig"].(map[string]any)
	if failover["failoverMode"] != "FAILOVER" || failover["recoveryWindow"] != json.Number("200") || failover["sourcePriority"].(map[string]any)["primarySource"] != "primary" {
		t.Fatalf("failover %v", failover)
	}
	if m := flow["maintenance"].(map[string]any); m["maintenanceDay"] != "Tuesday" || m["maintenanceStartHour"] != "03:00" {
		t.Fatalf("maintenance %v", m)
	}
	described := h.mc("GET", mcPath(arn), nil)
	expect(t, described, 200, "")
	if fmt.Sprint(described.body["flow"]) != fmt.Sprint(flow) {
		t.Fatalf("describe %v\ncreate %v", described.body["flow"], flow)
	}
	listed := h.mc("GET", "/v1/flows", nil)
	expect(t, listed, 200, "")
	item := listed.body["flows"].([]any)[0].(map[string]any)
	if item["flowArn"] != arn || item["sourceType"] != "OWNED" || item["status"] != "STANDBY" || item["description"] != "" || item["availabilityZone"] != "us-east-1a" {
		t.Fatalf("listed %v", item)
	}
	// Flows, sources and outputs are tagged through the shared tag operations.
	for target, want := range map[string]string{arn: "team", str(source["sourceArn"]): "", str(b["outputArn"]): "use"} {
		tags := h.mc("GET", "/tags/"+escapeARN(target), nil)
		expect(t, tags, 200, "")
		if got := tags.body["tags"].(map[string]any); want == "" && len(got) != 0 || want != "" && len(got) != 1 {
			t.Fatalf("tags of %s: %v", target, got)
		}
	}
	expect(t, h.mc("POST", "/tags/"+escapeARN(str(a["outputArn"])), map[string]any{"tags": map[string]any{"k": "v"}}), 204, "")
	deleted := h.mc("DELETE", mcPath(arn), nil)
	expect(t, deleted, 202, "")
	if deleted.body["flowArn"] != arn || deleted.body["status"] != "STANDBY" {
		t.Fatalf("deleted %v", deleted.body)
	}
	if h.mcRows() != 0 {
		t.Fatal("DeleteFlow must remove the flow, its sources and its outputs")
	}
	expect(t, h.mc("GET", mcPath(arn), nil), 404, "NotFoundException")
	expect(t, h.mc("GET", "/tags/"+escapeARN(str(a["outputArn"])), nil), 404, "NotFoundException")
}

func TestMediaConnectFlowRefusesWhatItCannotHonour(t *testing.T) {
	h := newHarness(t, mediaConnect)
	src := func(extra map[string]any) map[string]any {
		s := mcSourceInput("primary")
		for k, v := range extra {
			s[k] = v
		}
		return s
	}
	out := func(extra map[string]any) map[string]any {
		o := mcOutputInput("o")
		for k, v := range extra {
			o[k] = v
		}
		return o
	}
	role := map[string]any{"roleArn": "arn:aws:iam::000000000000:role/r", "secretArn": "arn:aws:secretsmanager:us-east-1:000000000000:secret:s"}
	cases := map[string]map[string]any{
		"no source":                 {"name": "f"},
		"no name":                   {"source": src(nil)},
		"source and sources":        {"name": "f", "source": src(nil), "sources": []any{src(nil)}},
		"entitlements":              {"name": "f", "source": src(nil), "entitlements": []any{map[string]any{"subscribers": []any{"000000000000"}}}},
		"media streams":             {"name": "f", "source": src(nil), "mediaStreams": []any{map[string]any{"mediaStreamId": 1, "mediaStreamName": "m", "mediaStreamType": "video"}}},
		"vpc interfaces":            {"name": "f", "source": src(nil), "vpcInterfaces": []any{map[string]any{"name": "v", "roleArn": "arn:aws:iam::000000000000:role/r", "securityGroupIds": []any{"sg-1"}, "subnetId": "subnet-1"}}},
		"monitoring":                {"name": "f", "source": src(nil), "sourceMonitoringConfig": map[string]any{"thumbnailState": "ENABLED"}},
		"ndi":                       {"name": "f", "source": src(nil), "ndiConfig": map[string]any{"ndiState": "ENABLED"}},
		"large flow":                {"name": "f", "source": src(nil), "flowSize": "LARGE"},
		"foreign zone":              {"name": "f", "source": src(nil), "availabilityZone": "us-east-1b"},
		"decryption":                {"name": "f", "source": src(map[string]any{"decryption": role})},
		"entitlement source":        {"name": "f", "source": map[string]any{"name": "e", "entitlementArn": "arn:aws:mediaconnect:us-east-1:000000000000:entitlement:x:y"}},
		"source media streams":      {"name": "f", "source": src(map[string]any{"mediaStreamSourceConfigurations": []any{map[string]any{"encodingName": "raw", "mediaStreamName": "m"}}})},
		"source vpc":                {"name": "f", "source": src(map[string]any{"vpcInterfaceName": "v"})},
		"bridge source":             {"name": "f", "source": src(map[string]any{"gatewayBridgeSource": map[string]any{"bridgeArn": "arn:aws:mediaconnect:us-east-1:000000000000:bridge:b:b"}})},
		"router source":             {"name": "f", "source": src(map[string]any{"routerIntegrationState": "ENABLED"})},
		"no protocol":               {"name": "f", "source": map[string]any{"name": "p"}},
		"cdi":                       {"name": "f", "source": src(map[string]any{"protocol": "cdi"})},
		"jpeg xs":                   {"name": "f", "source": src(map[string]any{"protocol": "st2110-jpegxs"})},
		"ndi source":                {"name": "f", "source": src(map[string]any{"protocol": "ndi-speed-hq"})},
		"fujitsu":                   {"name": "f", "source": src(map[string]any{"protocol": "fujitsu-qos"})},
		"zixi port":                 {"name": "f", "source": src(map[string]any{"protocol": "zixi-push", "ingestPort": 2089})},
		"whitelist":                 {"name": "f", "source": src(map[string]any{"whitelistCidr": "office"})},
		"sender ip":                 {"name": "f", "source": src(map[string]any{"senderIpAddress": "2001:db8::1"})},
		"port zero":                 {"name": "f", "source": src(map[string]any{"ingestPort": 0})},
		"port 65536":                {"name": "f", "source": src(map[string]any{"ingestPort": 65536})},
		"negative latency":          {"name": "f", "source": src(map[string]any{"maxLatency": -1})},
		"three sources":             {"name": "f", "sources": []any{src(map[string]any{"name": "a"}), src(map[string]any{"name": "b"}), src(map[string]any{"name": "c"})}},
		"zixi pull pair":            {"name": "f", "sources": []any{src(map[string]any{"name": "a", "protocol": "zixi-pull"}), src(map[string]any{"name": "b"})}},
		"duplicate source names":    {"name": "f", "sources": []any{src(nil), src(nil)}},
		"encryption":                {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"encryption": role})}},
		"output media streams":      {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"mediaStreamOutputConfigurations": []any{map[string]any{"encodingName": "raw", "mediaStreamName": "m"}}})}},
		"output vpc":                {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"vpcInterfaceAttachment": map[string]any{"vpcInterfaceName": "v"}})}},
		"ndi quality":               {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"ndiSpeedHqQuality": 100})}},
		"ndi program":               {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"ndiProgramName": "p"})}},
		"router output":             {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"routerIntegrationState": "ENABLED"})}},
		"router transit":            {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"routerIntegrationTransitEncryption": map[string]any{"encryptionKeyType": "AUTOMATIC"}})}},
		"destination":               {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"destination": "example.com"})}},
		"allow list":                {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"cidrAllowList": []any{"x"}})}},
		"output protocol":           {"name": "f", "source": src(nil), "outputs": []any{map[string]any{"name": "o"}}},
		"output name":               {"name": "f", "source": src(nil), "outputs": []any{map[string]any{"protocol": "rtp"}}},
		"duplicate output names":    {"name": "f", "source": src(nil), "outputs": []any{out(nil), out(nil)}},
		"primary source":            {"name": "f", "source": src(nil), "sourceFailoverConfig": map[string]any{"sourcePriority": map[string]any{"primarySource": "other"}}},
		"failover window":           {"name": "f", "source": src(nil), "sourceFailoverConfig": map[string]any{"recoveryWindow": -1}},
		"maintenance minutes":       {"name": "f", "source": src(nil), "maintenance": map[string]any{"maintenanceDay": "Monday", "maintenanceStartHour": "13:30"}},
		"maintenance hour":          {"name": "f", "source": src(nil), "maintenance": map[string]any{"maintenanceDay": "Monday", "maintenanceStartHour": "24:00"}},
		"reserved flow tag":         {"name": "f", "source": src(nil), "flowTags": map[string]any{"AWS:owner": "x"}},
		"reserved source tag":       {"name": "f", "source": src(map[string]any{"sourceTags": map[string]any{"aws:x": "y"}})},
		"reserved output tag":       {"name": "f", "source": src(nil), "outputs": []any{out(map[string]any{"outputTags": map[string]any{"Aws:x": "y"}})}},
		"empty tag key":             {"name": "f", "source": src(nil), "flowTags": map[string]any{"": "y"}},
		"source router decryption":  {"name": "f", "source": src(map[string]any{"routerIntegrationTransitDecryption": map[string]any{"encryptionKeyType": "AUTOMATIC"}})},
		"source router state valid": {"name": "f", "source": src(map[string]any{"routerIntegrationState": "DISABLED"}), "ndiConfig": map[string]any{"ndiState": "ENABLED"}},
	}
	many := map[string]any{}
	for i := range 51 {
		many[fmt.Sprintf("k%02d", i)] = "v"
	}
	cases["51 flow tags"] = map[string]any{"name": "f", "source": src(nil), "flowTags": many}
	cases["nameless source"] = map[string]any{"name": "f", "source": map[string]any{"protocol": "rtp"}}
	cases["empty flow name"] = map[string]any{"name": "", "source": src(nil)}
	for name, input := range cases {
		r := h.mc("POST", "/v1/flows", input)
		if r.status != 400 || r.code() != "BadRequestException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if h.mcRows() != 0 {
		t.Fatal("a refused CreateFlow stored something")
	}
	// The accepted values of the same members are stored.
	flow := h.mcFlow("ok", map[string]any{"source": src(map[string]any{"protocol": "zixi-push", "ingestPort": 2088, "routerIntegrationState": "DISABLED", "senderIpAddress": "192.0.2.1", "maxLatency": 0})})
	if s := flow["source"].(map[string]any); s["routerIntegrationState"] != "DISABLED" || s["ingestPort"] != json.Number("2088") {
		t.Fatalf("source %v", s)
	}
	fifty := map[string]any{}
	for i := range 50 {
		fifty[fmt.Sprintf("k%02d", i)] = "v"
	}
	h.mcFlow("fifty-tags", map[string]any{"flowTags": fifty})
	h.mcFlow("udp", map[string]any{"source": src(map[string]any{"protocol": "udp"}), "outputs": []any{map[string]any{"name": "u", "protocol": "udp", "port": 5000}}})
	for _, port := range []int{1, 65535} {
		h.mcFlow(fmt.Sprintf("port-%d", port), map[string]any{"source": src(map[string]any{"ingestPort": port})})
	}
}

func TestMediaConnectFlowSourcesAndOutputs(t *testing.T) {
	h := newHarness(t, mediaConnect)
	flow := h.mcFlow("live", nil)
	arn := str(flow["flowArn"])
	primary := str(flow["source"].(map[string]any)["sourceArn"])
	expect(t, h.mc("DELETE", mcPath(arn)+"/source/"+escapeARN(primary), nil), 400, "BadRequestException")

	added := h.mc("POST", mcPath(arn)+"/source", map[string]any{"sources": []any{map[string]any{"name": "backup", "protocol": "srt-caller", "sourceListenerAddress": "203.0.113.5", "sourceListenerPort": 9000, "sourceTags": map[string]any{"role": "backup"}}}})
	expect(t, added, 201, "")
	backup := added.body["sources"].([]any)[0].(map[string]any)
	backupARN := str(backup["sourceArn"])
	if added.body["flowArn"] != arn || backup["transport"].(map[string]any)["sourceListenerPort"] != json.Number("9000") {
		t.Fatalf("added %v", added.body)
	}
	expect(t, h.mc("POST", mcPath(arn)+"/source", map[string]any{"sources": []any{mcSourceInput("third")}}), 400, "BadRequestException")
	expect(t, h.mc("POST", mcPath(arn)+"/source", map[string]any{"sources": []any{mcSourceInput("primary")}}), 400, "BadRequestException")
	expect(t, h.mc("POST", mcPath(arn)+"/source", map[string]any{"sources": []any{}}), 400, "BadRequestException")
	if got := h.mc("GET", "/tags/"+escapeARN(backupARN), nil).body["tags"].(map[string]any); got["role"] != "backup" {
		t.Fatalf("source tags %v", got)
	}

	// UpdateFlowSource changes only the members it sends.
	updated := h.mc("PUT", mcPath(arn)+"/source/"+escapeARN(primary), map[string]any{"protocol": "rist", "description": "studio", "maxBitrate": 80000000})
	expect(t, updated, 202, "")
	source := updated.body["source"].(map[string]any)
	if source["name"] != "primary" || source["description"] != "studio" || source["ingestPort"] != json.Number("5000") || source["transport"].(map[string]any)["protocol"] != "rist" {
		t.Fatalf("updated source %v", source)
	}
	expect(t, h.mc("PUT", mcPath(arn)+"/source/"+escapeARN(primary), map[string]any{"protocol": "zixi-pull"}), 400, "BadRequestException")
	expect(t, h.mc("PUT", mcPath(arn)+"/source/"+escapeARN(primary), map[string]any{"decryption": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/r"}}), 400, "BadRequestException")
	expect(t, h.mc("PUT", mcPath(arn)+"/source/"+escapeARN(primary), map[string]any{"protocol": "zixi-push", "ingestPort": 5000}), 400, "BadRequestException")

	// The primary source of a failover configuration is kept until it changes.
	failover := h.mc("PUT", mcPath(arn), map[string]any{"sourceFailoverConfig": map[string]any{"state": "ENABLED", "failoverMode": "MERGE", "sourcePriority": map[string]any{"primarySource": "backup"}}})
	expect(t, failover, 202, "")
	if f := failover.body["flow"].(map[string]any)["sourceFailoverConfig"].(map[string]any); f["failoverMode"] != "MERGE" || f["state"] != "ENABLED" {
		t.Fatalf("failover %v", f)
	}
	expect(t, h.mc("DELETE", mcPath(arn)+"/source/"+escapeARN(backupARN), nil), 400, "BadRequestException")
	expect(t, h.mc("PUT", mcPath(arn), map[string]any{"sourceFailoverConfig": map[string]any{"state": "DISABLED", "sourcePriority": map[string]any{"primarySource": "primary"}}}), 202, "")
	expect(t, h.mc("PUT", mcPath(arn), map[string]any{"sourceFailoverConfig": map[string]any{"failoverMode": "BOTH"}}), 400, "BadRequestException")
	expect(t, h.mc("PUT", mcPath(arn), map[string]any{"sourceFailoverConfig": map[string]any{"state": "ON"}}), 400, "BadRequestException")
	removed := h.mc("DELETE", mcPath(arn)+"/source/"+escapeARN(backupARN), nil)
	expect(t, removed, 202, "")
	if removed.body["sourceArn"] != backupARN || removed.body["flowArn"] != arn {
		t.Fatalf("removed %v", removed.body)
	}
	expect(t, h.mc("PUT", mcPath(arn)+"/source/"+escapeARN(backupARN), map[string]any{"description": "x"}), 404, "NotFoundException")
	expect(t, h.mc("GET", "/tags/"+escapeARN(backupARN), nil), 404, "NotFoundException")

	// Outputs: default ENABLED, DISABLED on request, and both directions of an update.
	addedOutputs := h.mc("POST", mcPath(arn)+"/outputs", map[string]any{"outputs": []any{mcOutputInput("a"), map[string]any{"name": "b", "protocol": "zixi-pull", "remoteId": "r1", "outputStatus": "DISABLED"}}})
	expect(t, addedOutputs, 201, "")
	outs := addedOutputs.body["outputs"].([]any)
	a, b := outs[0].(map[string]any), outs[1].(map[string]any)
	if a["outputStatus"] != "ENABLED" || b["outputStatus"] != "DISABLED" || b["transport"].(map[string]any)["remoteId"] != "r1" {
		t.Fatalf("outputs %v", outs)
	}
	bARN := str(b["outputArn"])
	for _, status := range []string{"ENABLED", "DISABLED"} {
		u := h.mc("PUT", mcPath(arn)+"/outputs/"+escapeARN(bARN), map[string]any{"outputStatus": status})
		expect(t, u, 202, "")
		if o := u.body["output"].(map[string]any); o["outputStatus"] != status || o["name"] != "b" {
			t.Fatalf("output %v", o)
		}
	}
	u := h.mc("PUT", mcPath(arn)+"/outputs/"+escapeARN(bARN), map[string]any{"senderIpAddress": "192.0.2.9", "smoothingLatency": 30, "destination": "198.51.100.20", "port": 6000})
	expect(t, u, 202, "")
	if tr := u.body["output"].(map[string]any)["transport"].(map[string]any); tr["senderIpAddress"] != "192.0.2.9" || tr["smoothingLatency"] != json.Number("30") || tr["protocol"] != "zixi-pull" {
		t.Fatalf("transport %v", tr)
	}
	expect(t, h.mc("PUT", mcPath(arn)+"/outputs/"+escapeARN(bARN), map[string]any{"outputStatus": "PAUSED"}), 400, "BadRequestException")
	expect(t, h.mc("PUT", mcPath(arn)+"/outputs/"+escapeARN(bARN), map[string]any{"encryption": map[string]any{"roleArn": "arn:aws:iam::000000000000:role/r"}}), 400, "BadRequestException")
	expect(t, h.mc("POST", mcPath(arn)+"/outputs", map[string]any{"outputs": []any{mcOutputInput("a")}}), 400, "BadRequestException")
	removedOutput := h.mc("DELETE", mcPath(arn)+"/outputs/"+escapeARN(bARN), nil)
	expect(t, removedOutput, 202, "")
	if removedOutput.body["outputArn"] != bARN {
		t.Fatalf("removed output %v", removedOutput.body)
	}
	expect(t, h.mc("DELETE", mcPath(arn)+"/outputs/"+escapeARN(bARN), nil), 404, "NotFoundException")

	// A child of another flow is not found through this flow.
	other := h.mcFlow("other", map[string]any{"outputs": []any{mcOutputInput("x")}})
	otherSource := str(other["source"].(map[string]any)["sourceArn"])
	otherOutput := str(other["outputs"].([]any)[0].(map[string]any)["outputArn"])
	expect(t, h.mc("PUT", mcPath(arn)+"/source/"+escapeARN(otherSource), map[string]any{"description": "x"}), 404, "NotFoundException")
	expect(t, h.mc("DELETE", mcPath(arn)+"/outputs/"+escapeARN(otherOutput), nil), 404, "NotFoundException")
	missing := "arn:aws:mediaconnect:us-east-1:000000000000:flow:missing:missing"
	for _, r := range []reply{
		h.mc("GET", mcPath(missing), nil),
		h.mc("PUT", mcPath(missing), map[string]any{"flowSize": "MEDIUM"}),
		h.mc("DELETE", mcPath(missing), nil),
		h.mc("POST", mcPath(missing)+"/outputs", map[string]any{"outputs": []any{mcOutputInput("x")}}),
		h.mc("POST", mcPath(missing)+"/source", map[string]any{"sources": []any{mcSourceInput("x")}}),
		h.mc("PUT", mcPath(missing)+"/outputs/"+escapeARN(str(a["outputArn"])), map[string]any{"port": 5}),
		h.mc("DELETE", mcPath(missing)+"/source/"+escapeARN(primary), nil),
	} {
		expect(t, r, 404, "NotFoundException")
	}

	// An ARN of another kind is never read as a flow, even when it matches the flow pattern.
	expect(t, h.mc("GET", mcPath(otherSource), nil), 400, "BadRequestException")
	odd := h.mcFlow("odd", map[string]any{"source": mcSourceInput("flow:x")})
	expect(t, h.mc("GET", mcPath(str(odd["source"].(map[string]any)["sourceArn"])), nil), 404, "NotFoundException")

	// UpdateFlow: maintenance needs both members first, then merges; FlowSize stays MEDIUM.
	expect(t, h.mc("PUT", mcPath(arn), map[string]any{"maintenance": map[string]any{"maintenanceDay": "Friday"}}), 400, "BadRequestException")
	expect(t, h.mc("PUT", mcPath(arn), map[string]any{"maintenance": map[string]any{"maintenanceDay": "Friday", "maintenanceStartHour": "01:00"}}), 202, "")
	m := h.mc("PUT", mcPath(arn), map[string]any{"maintenance": map[string]any{"maintenanceStartHour": "23:00"}, "flowSize": "MEDIUM"})
	expect(t, m, 202, "")
	if w := m.body["flow"].(map[string]any)["maintenance"].(map[string]any); w["maintenanceDay"] != "Friday" || w["maintenanceStartHour"] != "23:00" {
		t.Fatalf("maintenance %v", w)
	}
	for name, input := range map[string]map[string]any{
		"scheduled":  {"maintenance": map[string]any{"maintenanceScheduledDate": "2026-12-24"}},
		"day":        {"maintenance": map[string]any{"maintenanceDay": "Someday"}},
		"large":      {"flowSize": "LARGE"},
		"monitoring": {"sourceMonitoringConfig": map[string]any{"thumbnailState": "ENABLED"}},
		"ndi":        {"ndiConfig": map[string]any{"ndiState": "ENABLED"}},
		"priority":   {"sourceFailoverConfig": map[string]any{"sourcePriority": map[string]any{"primarySource": "gone"}}},
	} {
		if r := h.mc("PUT", mcPath(arn), input); r.status != 400 || r.code() != "BadRequestException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
}

// A started flow says that it does not run and why, until it is stopped.
func TestMediaConnectStartedFlowClaimsNoMedia(t *testing.T) {
	h := newHarness(t, mediaConnect)
	arn := str(h.mcFlow("game", map[string]any{"outputs": []any{mcOutputInput("out")}})["flowArn"])
	send := func(verb string) reply { return h.mc("POST", "/v1/flows/"+verb+"/"+escapeARN(arn), nil) }
	status := func(want string, reasons int) {
		t.Helper()
		described := h.mc("GET", mcPath(arn), nil)
		messages, sent := described.body["messages"].(map[string]any)
		errors, _ := messages["errors"].([]any)
		listed := h.mc("GET", "/v1/flows", nil).body["flows"].([]any)[0].(map[string]any)["status"]
		if got := described.body["flow"].(map[string]any)["status"]; got != want || listed != want || len(errors) != reasons || sent != (reasons > 0) {
			t.Fatalf("want %s with %d reasons: listed %v, %s", want, reasons, listed, described.raw)
		}
		// Members that AWS fills for a flow that carries media stay absent.
		for _, member := range []string{"ingestIp", "egressIp", "listenerAddress", "peerIpAddress", "ACTIVE"} {
			if strings.Contains(described.raw, member) {
				t.Fatalf("%s in %s", member, described.raw)
			}
		}
	}
	status("STANDBY", 0)
	expect(t, send("stop"), 400, "BadRequestException")
	started := send("start")
	expect(t, started, 202, "")
	if started.body["flowArn"] != arn || started.body["status"] != "STARTING" {
		t.Fatalf("started %s", started.raw)
	}
	status("ERROR", 1)
	expect(t, send("start"), 400, "BadRequestException")
	expect(t, h.mc("DELETE", mcPath(arn), nil), 400, "BadRequestException")
	expect(t, h.mc("PUT", mcPath(arn), map[string]any{"flowSize": "MEDIUM"}), 202, "")
	status("ERROR", 1)

	stopped := send("stop")
	expect(t, stopped, 202, "")
	if stopped.body["flowArn"] != arn || stopped.body["status"] != "STOPPING" {
		t.Fatalf("stopped %s", stopped.raw)
	}
	status("STANDBY", 0)
	expect(t, h.mc("DELETE", mcPath(arn), nil), 202, "")
	expect(t, send("start"), 404, "NotFoundException")
}

func TestMediaConnectFlowLimits(t *testing.T) {
	h := newHarness(t, mediaConnect)
	outputs := func(n int, prefix string) []any {
		list := []any{}
		for i := range n {
			list = append(list, mcOutputInput(fmt.Sprintf("%s%02d", prefix, i)))
		}
		return list
	}
	// 50 outputs per flow is the documented, non-adjustable quota.
	expect(t, h.mc("POST", "/v1/flows", map[string]any{"name": "big", "source": mcSourceInput("s"), "outputs": outputs(51, "o")}), 400, "BadRequestException")
	flow := h.mcFlow("big", map[string]any{"outputs": outputs(49, "o")})
	arn := str(flow["flowArn"])
	expect(t, h.mc("POST", mcPath(arn)+"/outputs", map[string]any{"outputs": outputs(2, "p")}), 400, "BadRequestException")
	expect(t, h.mc("POST", mcPath(arn)+"/outputs", map[string]any{"outputs": outputs(51, "q")}), 400, "BadRequestException")
	expect(t, h.mc("POST", mcPath(arn)+"/outputs", map[string]any{"outputs": outputs(1, "p")}), 201, "")
	if n := len(h.mc("GET", mcPath(arn), nil).body["flow"].(map[string]any)["outputs"].([]any)); n != 50 {
		t.Fatalf("outputs %d", n)
	}
	expect(t, h.mc("POST", mcPath(arn)+"/source", map[string]any{"sources": []any{mcSourceInput("t1"), mcSourceInput("t2")}}), 400, "BadRequestException")
	// 20 flows per Region is the documented default quota.
	for i := 1; i < 20; i++ {
		h.mcFlow(fmt.Sprintf("f%02d", i), nil)
	}
	before := h.mcRows()
	expect(t, h.mc("POST", "/v1/flows", map[string]any{"name": "over", "source": mcSourceInput("s")}), 400, "BadRequestException")
	if h.mcRows() != before {
		t.Fatal("the 21st flow stored rows")
	}
	// The quota is per Region.
	expect(t, h.mcCall("ap-northeast-1", "POST", "/v1/flows", map[string]any{"name": "tokyo", "source": mcSourceInput("s")}), 201, "")
}

func TestMediaConnectListFlowsPagesAndIsolatesRegions(t *testing.T) {
	h := newHarness(t, mediaConnect)
	var arns []string
	for i := range 12 {
		arns = append(arns, str(h.mcFlow(fmt.Sprintf("f%02d", i), nil)["flowArn"]))
	}
	first := h.mc("GET", "/v1/flows", nil)
	expect(t, first, 200, "")
	if n := len(first.body["flows"].([]any)); n != 10 || str(first.body["nextToken"]) == "" {
		t.Fatalf("default page %d %v", n, first.body["nextToken"])
	}
	second := h.mc("GET", "/v1/flows?nextToken="+str(first.body["nextToken"]), nil)
	expect(t, second, 200, "")
	if list := second.body["flows"].([]any); len(list) != 2 || list[1].(map[string]any)["flowArn"] != arns[11] {
		t.Fatalf("second page %v", list)
	}
	if _, more := second.body["nextToken"]; more {
		t.Fatal("the last page carries a token")
	}
	small := h.mc("GET", "/v1/flows?maxResults=1", nil)
	if list := small.body["flows"].([]any); len(list) != 1 || list[0].(map[string]any)["flowArn"] != arns[0] {
		t.Fatalf("small page %v", list)
	}
	expect(t, h.mc("GET", "/v1/flows?maxResults=1000", nil), 200, "")
	expect(t, h.mc("GET", "/v1/flows?maxResults=0", nil), 400, "BadRequestException")
	expect(t, h.mc("GET", "/v1/flows?maxResults=1001", nil), 400, "BadRequestException")
	expect(t, h.mc("GET", "/v1/flows?nextToken=bogus", nil), 400, "BadRequestException")
	// A token is bound to its Region.
	expect(t, h.mcCall("ap-northeast-1", "GET", "/v1/flows?nextToken="+str(first.body["nextToken"]), nil), 400, "BadRequestException")
	tokyo := h.mcCall("ap-northeast-1", "GET", "/v1/flows", nil)
	if list := tokyo.body["flows"].([]any); len(list) != 0 {
		t.Fatalf("Tokyo lists %v", list)
	}
	expect(t, h.mcCall("ap-northeast-1", "GET", mcPath(arns[0]), nil), 404, "NotFoundException")
	expect(t, h.mcCall("ap-northeast-1", "DELETE", mcPath(arns[0]), nil), 404, "NotFoundException")
	expect(t, h.mcCall("ap-northeast-1", "POST", mcPath(arns[0])+"/outputs", map[string]any{"outputs": []any{mcOutputInput("x")}}), 404, "NotFoundException")
	created := h.mcCall("ap-northeast-1", "POST", "/v1/flows", map[string]any{"name": "t", "source": mcSourceInput("s")})
	expect(t, created, 201, "")
	if f := created.body["flow"].(map[string]any); f["availabilityZone"] != "ap-northeast-1a" || !strings.HasPrefix(str(f["flowArn"]), "arn:aws:mediaconnect:ap-northeast-1:") {
		t.Fatalf("Tokyo flow %v", f)
	}
}

func TestMediaConnectFlowOperationsAuthorize(t *testing.T) {
	h := newHarness(t, mediaConnect)
	flow := h.mcFlow("auth", map[string]any{"outputs": []any{mcOutputInput("o")}})
	arn := str(flow["flowArn"])
	source := str(flow["source"].(map[string]any)["sourceArn"])
	output := str(flow["outputs"].([]any)[0].(map[string]any)["outputArn"])
	backup := str(h.mc("POST", mcPath(arn)+"/source", map[string]any{"sources": []any{mcSourceInput("backup")}}).body["sources"].([]any)[0].(map[string]any)["sourceArn"])
	isNew := func(resource string) bool {
		return resource != arn && resource != source && resource != output && resource != backup && resource != "*"
	}
	type call struct {
		action string
		code   string
		send   func() reply
		want   []string // action resource; "NEW" stands for a resource this request creates
	}
	calls := []call{
		{"CreateFlow", "ForbiddenException", func() reply {
			return h.mc("POST", "/v1/flows", map[string]any{"name": "n", "flowTags": map[string]any{"k": "v"},
				"source":  map[string]any{"name": "s", "protocol": "rtp", "sourceTags": map[string]any{"k": "v"}},
				"outputs": []any{map[string]any{"name": "o", "protocol": "rtp", "outputTags": map[string]any{"k": "v"}}}})
		}, []string{"CreateFlow NEW", "TagResource NEW", "AddFlowSources NEW", "AddFlowSources NEW", "TagResource NEW", "AddFlowOutputs NEW", "AddFlowOutputs NEW", "TagResource NEW"}},
		{"DescribeFlow", "ForbiddenException", func() reply { return h.mc("GET", mcPath(arn), nil) }, []string{"DescribeFlow " + arn}},
		{"ListFlows", "AccessDeniedException", func() reply { return h.mc("GET", "/v1/flows", nil) }, []string{"ListFlows *"}},
		{"UpdateFlow", "ForbiddenException", func() reply { return h.mc("PUT", mcPath(arn), map[string]any{"flowSize": "MEDIUM"}) }, []string{"UpdateFlow " + arn}},
		{"AddFlowOutputs", "ForbiddenException", func() reply {
			return h.mc("POST", mcPath(arn)+"/outputs", map[string]any{"outputs": []any{map[string]any{"name": "p", "protocol": "rtp", "outputTags": map[string]any{"k": "v"}}}})
		}, []string{"AddFlowOutputs " + arn, "AddFlowOutputs NEW", "TagResource NEW"}},
		{"UpdateFlowOutput", "ForbiddenException", func() reply {
			return h.mc("PUT", mcPath(arn)+"/outputs/"+escapeARN(output), map[string]any{"port": 6000})
		},
			[]string{"UpdateFlowOutput " + arn, "UpdateFlowOutput " + output}},
		{"UpdateFlowSource", "ForbiddenException", func() reply {
			return h.mc("PUT", mcPath(arn)+"/source/"+escapeARN(source), map[string]any{"description": "d"})
		},
			[]string{"UpdateFlowSource " + arn, "UpdateFlowSource " + source}},
		{"RemoveFlowSource", "ForbiddenException", func() reply { return h.mc("DELETE", mcPath(arn)+"/source/"+escapeARN(backup), nil) },
			[]string{"RemoveFlowSource " + arn, "RemoveFlowSource " + backup}},
		{"AddFlowSources", "ForbiddenException", func() reply {
			return h.mc("POST", mcPath(arn)+"/source", map[string]any{"sources": []any{mcSourceInput("backup")}})
		}, []string{"AddFlowSources " + arn, "AddFlowSources NEW"}},
		{"RemoveFlowOutput", "ForbiddenException", func() reply { return h.mc("DELETE", mcPath(arn)+"/outputs/"+escapeARN(output), nil) },
			[]string{"RemoveFlowOutput " + arn, "RemoveFlowOutput " + output}},
		{"StartFlow", "ForbiddenException", func() reply { return h.mc("POST", "/v1/flows/start/"+escapeARN(arn), nil) }, []string{"StartFlow " + arn}},
		{"StopFlow", "ForbiddenException", func() reply { return h.mc("POST", "/v1/flows/stop/"+escapeARN(arn), nil) }, []string{"StopFlow " + arn}},
		{"DeleteFlow", "ForbiddenException", func() reply { return h.mc("DELETE", mcPath(arn), nil) },
			// The backup source and the output p were added by the calls above.
			[]string{"DeleteFlow " + arn, "RemoveFlowSource " + source, "RemoveFlowSource NEW", "RemoveFlowOutput NEW"}},
	}
	original := h.engine.cfg.Authorize
	for _, c := range calls {
		var actions []string
		for _, want := range c.want {
			action, _, _ := strings.Cut(want, " ")
			actions = append(actions, action)
		}
		// Every action the request needs is checked: denying any one refuses it.
		for _, action := range actions {
			for _, decision := range []string{"explicit-deny", "implicit-deny"} {
				before := h.mcState()
				h.engine.cfg.Authorize = func(ctx context.Context, principal, a, resource string) (string, error) {
					if a == "mediaconnect:"+action {
						return decision, nil
					}
					return original(ctx, principal, a, resource)
				}
				r := c.send()
				if r.status != 403 || r.code() != c.code {
					t.Fatalf("%s with %s %s: %d %s", c.action, action, decision, r.status, r.raw)
				}
				if h.mcState() != before {
					t.Fatalf("%s with %s %s changed state", c.action, action, decision)
				}
			}
		}
		h.engine.cfg.Authorize = original
		h.policy.calls = nil
		if r := c.send(); r.status >= 300 {
			t.Fatalf("%s allowed: %d %s", c.action, r.status, r.raw)
		}
		var got []string
		for _, line := range h.policy.calls {
			action, resource, _ := strings.Cut(strings.SplitN(line, " ", 2)[1], " ")
			action = strings.TrimPrefix(action, "mediaconnect:")
			if isNew(resource) {
				resource = "NEW"
			}
			got = append(got, action+" "+resource)
		}
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Fatalf("%s authorized %v, want %v", c.action, got, c.want)
		}
	}
	// A denied caller learns nothing about a flow that does not exist.
	h.policy.deny["mediaconnect:DescribeFlow"] = true
	expect(t, h.mc("GET", mcPath("arn:aws:mediaconnect:us-east-1:000000000000:flow:none:none"), nil), 403, "ForbiddenException")
}

func TestMediaConnectTagsRefuseReservedKeys(t *testing.T) {
	h := newHarness(t, mediaConnect)
	arn := str(h.mcFlow("tags", nil)["flowArn"])
	for _, path := range []string{"/tags/", "/tags/global/"} {
		for _, key := range []string{"aws:x", "AWS:x", "aWs:x", ""} {
			expect(t, h.mc("POST", path+escapeARN(arn), map[string]any{"tags": map[string]any{key: "v"}}), 400, "BadRequestException")
		}
	}
	if got := h.mc("GET", "/tags/"+escapeARN(arn), nil).body["tags"].(map[string]any); len(got) != 0 {
		t.Fatalf("tags %v", got)
	}
	expect(t, h.mc("POST", "/tags/"+escapeARN(arn), map[string]any{"tags": map[string]any{"awsx": "v"}}), 204, "")
	nic := map[string]any{"name": "edge", "configuration": map[string]any{"public": map[string]any{"allowRules": []any{map[string]any{"cidr": "10.0.0.0/8"}}}}}
	nic["tags"] = map[string]any{"Aws:team": "a"}
	expect(t, h.mc("POST", "/v1/routerNetworkInterface", nic), 400, "BadRequestException")
	// A tagged router network interface also needs mediaconnect:TagResource.
	nic["tags"] = map[string]any{"team": "a"}
	h.policy.deny["mediaconnect:TagResource"] = true
	expect(t, h.mc("POST", "/v1/routerNetworkInterface", nic), 403, "")
	delete(h.policy.deny, "mediaconnect:TagResource")
	expect(t, h.mc("POST", "/v1/routerNetworkInterface", nic), 201, "")
}

func TestMediaConnectFlowsSurviveRestart(t *testing.T) {
	h := newHarness(t, mediaConnect)
	flow := h.mcFlow("kept", map[string]any{"outputs": []any{mcOutputInput("o")}, "flowTags": map[string]any{"k": "v"}})
	arn := str(flow["flowArn"])
	engine, err := New(h.db, h.engine.cfg, []*Service{mediaConnect})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	described := h.mc("GET", mcPath(arn), nil)
	expect(t, described, 200, "")
	if fmt.Sprint(described.body["flow"]) != fmt.Sprint(flow) {
		t.Fatalf("after restart %v\nbefore %v", described.body["flow"], flow)
	}
	if got := h.mc("GET", "/tags/"+escapeARN(arn), nil).body["tags"].(map[string]any); got["k"] != "v" {
		t.Fatalf("tags %v", got)
	}
}

func TestMediaConnectConcurrentOutputsRespectTheLimit(t *testing.T) {
	h := newHarness(t, mediaConnect)
	var list []any
	for i := range 45 {
		list = append(list, mcOutputInput(fmt.Sprintf("o%02d", i)))
	}
	arn := str(h.mcFlow("busy", map[string]any{"outputs": list})["flowArn"])
	var wg sync.WaitGroup
	results := make(chan reply, 10)
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- h.mc("POST", mcPath(arn)+"/outputs", map[string]any{"outputs": []any{mcOutputInput(fmt.Sprintf("c%02d", i))}})
		}()
	}
	wg.Wait()
	close(results)
	ok := 0
	for r := range results {
		switch {
		case r.status == 201:
			ok++
		case r.status == 400 || r.status == 409:
		default:
			t.Fatalf("concurrent add: %d %s", r.status, r.raw)
		}
	}
	// A request that lost a write race answers 409 and may retry; none may exceed the quota.
	if n := len(h.mc("GET", mcPath(arn), nil).body["flow"].(map[string]any)["outputs"].([]any)); ok == 0 || ok > 5 || n != 45+ok {
		t.Fatalf("%d adds succeeded, %d outputs stored", ok, n)
	}
}

func TestMediaConnectRequestMembersAreStoredOrRefused(t *testing.T) {
	h := newHarness(t, mediaConnect)
	model := h.binding("mediaconnect").model
	covered := func(shape string, lists ...[]string) {
		t.Helper()
		for member := range model.shape(shape).Members {
			found := false
			for _, list := range lists {
				found = found || slices.Contains(list, member)
			}
			if !found {
				t.Fatalf("%s member %s is neither stored nor refused", shape, member)
			}
		}
	}
	path := []string{"FlowArn", "SourceArn", "OutputArn"}
	covered("CreateFlowRequest", mcFlowMembers, mcFlowRefused)
	covered("UpdateFlowRequest", mcUpdateFlowMembers, mcUpdateFlowRefused)
	covered("SetSourceRequest", mcSourceMembers, mcSourceRefused, []string{"SourceTags"})
	covered("UpdateFlowSourceRequest", mcSourceMembers, mcSourceRefused, path)
	covered("AddOutputRequest", mcOutputMembers, mcOutputRefused, []string{"OutputTags"})
	covered("UpdateFlowOutputRequest", mcOutputMembers, mcOutputRefused, path)
	covered("AddMaintenance", []string{"MaintenanceDay", "MaintenanceStartHour"})
	covered("FailoverConfig", []string{"FailoverMode", "RecoveryWindow", "SourcePriority", "State"})
	covered("UpdateFailoverConfig", []string{"FailoverMode", "RecoveryWindow", "SourcePriority", "State"})
	covered("SourcePriority", []string{"PrimarySource"})
	// Every refused member is refused with a BadRequestException.
	src := mcSourceInput("s")
	for _, member := range mcSourceRefused {
		in := map[string]any{"name": "f", "source": map[string]any{"name": "s", "protocol": "rtp", lowerFirst(member): mcSample(model, "SetSourceRequest", member)}}
		expect(t, h.mc("POST", "/v1/flows", in), 400, "BadRequestException")
	}
	for _, member := range mcOutputRefused {
		in := map[string]any{"name": "f", "source": src, "outputs": []any{map[string]any{"name": "o", "protocol": "rtp", lowerFirst(member): mcSample(model, "AddOutputRequest", member)}}}
		expect(t, h.mc("POST", "/v1/flows", in), 400, "BadRequestException")
	}
	for _, member := range mcFlowRefused {
		expect(t, h.mc("POST", "/v1/flows", map[string]any{"name": "f", "source": src, lowerFirst(member): mcSample(model, "CreateFlowRequest", member)}), 400, "BadRequestException")
	}
	if h.mcRows() != 0 {
		t.Fatal("a refused member stored a flow")
	}
}

func lowerFirst(s string) string { return strings.ToLower(s[:1]) + s[1:] }

// mcSample builds a minimal value of a member's shape that passes the
// engine's own validation, so the refusal comes from the service.
func mcSample(model *Model, shape, member string) any {
	return mcSampleOf(model, model.shape(shape).Members[member].Shape, member)
}

func mcSampleOf(model *Model, name, member string) any {
	shape := model.shape(name)
	switch shape.Type {
	case "string":
		if len(shape.Enum) > 0 {
			return shape.Enum[0]
		}
		if strings.HasSuffix(member, "Arn") {
			return "arn:aws:mediaconnect:us-east-1:000000000000:entitlement:x:y"
		}
		return "x"
	case "integer":
		return 1
	case "list":
		return []any{mcSampleOf(model, shape.Member.Shape, member)}
	case "structure":
		out := map[string]any{}
		names := shape.Required
		if len(names) == 0 {
			for m := range shape.Members {
				names = []string{m}
				break
			}
		}
		for _, m := range names {
			out[lowerFirst(m)] = mcSampleOf(model, shape.Members[m].Shape, m)
		}
		return out
	}
	return true
}

func TestMediaConnectRaceGuards(t *testing.T) {
	h := newHarness(t, mediaConnect)
	flow := h.mcFlow("race", nil)
	r, err := findARN(h.db, "mediaconnect", str(flow["flowArn"]))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	// A source added after DeleteFlow read the children was never authorized for removal.
	if err := mcNoNewChildren(tx, r); err == nil || err.(*fault).kind != "conflict" {
		t.Fatalf("children guard %v", err)
	}
	if err := mcFlowAlive(tx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("DELETE FROM aws_catalog_resources WHERE service='mediaconnect'"); err != nil {
		t.Fatal(err)
	}
	if err := mcNoNewChildren(tx, r); err != nil {
		t.Fatal(err)
	}
	// A flow deleted after AddFlowOutputs read it is not written to.
	if err := mcFlowAlive(tx, r); err == nil || err.(*fault).kind != "notfound" {
		t.Fatalf("flow guard %v", err)
	}
}

func TestMediaConnectReferenceNamesTheServiceForUnsignedRequests(t *testing.T) {
	h := newHarness(t, mediaConnect)
	paths := h.engine.OpenAPI()["mediaconnect"]["paths"].(map[string]any)
	for path, method := range map[string]string{"/v1/flows": "get", "/v1/flows/{FlowArn}": "get", "/v1/gateways": "get"} {
		op := paths[path].(map[string]any)[method].(map[string]any)
		header := op["parameters"].([]any)[0].(map[string]any)
		// Without the header an unsigned /v1/... request is an S3 bucket request.
		if header["name"] != "X-Simulator-Service" || header["required"] != true || header["schema"].(map[string]any)["default"] != "mediaconnect" {
			t.Fatalf("%s %s header %v", method, path, header)
		}
	}
	// The denial each operation answers with is the one the reference documents.
	for path, want := range map[string]string{"/v1/flows/{FlowArn}": "ForbiddenException.", "/v1/flows": "AccessDeniedException."} {
		responses := paths[path].(map[string]any)["get"].(map[string]any)["responses"].(map[string]any)
		if responses["403"].(map[string]any)["description"] != want {
			t.Fatalf("%s responses %v", path, responses)
		}
	}
}
