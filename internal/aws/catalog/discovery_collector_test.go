package catalog

import (
	"strings"
	"testing"
)

// The collector finds the servers that the instances of the named Cloud Map
// service declare, only while its received instruction says so, and no later
// service or agent takes that instruction over.
func TestDiscoveryCollectorFollowsOneCloudMapService(t *testing.T) {
	h := importHarness(t)
	start := func(service string, works bool) {
		t.Helper()
		cfg := h.engine.cfg
		cfg.DiscoveryCloudMapService = service
		engine, err := New(h.db, cfg, []*Service{cloudMap, migrationHub, discoveryImport})
		if works != (err == nil) || err != nil && !strings.Contains(err.Error(), "--discovery-cloud-map-service") {
			t.Fatal(service, err)
		}
		if works {
			h.engine = engine
		}
	}
	contact := func(works bool) {
		t.Helper()
		if err := h.engine.contactDiscovery(t.Context()); works != (err == nil) {
			t.Fatal(err)
		}
	}
	call := func(op string, in map[string]any) map[string]any {
		t.Helper()
		service := "discovery"
		if h.binding(service).ops[op] == nil {
			service = "servicediscovery"
		}
		r := h.json1(service, op, in)
		expect(t, r, 200, "")
		return r.body
	}
	first := func(doc map[string]any, list string) map[string]any { return doc[list].([]any)[0].(map[string]any) }
	agent := func(want string) string { // the only one that is not shut down
		t.Helper()
		found := first(call("DescribeAgents", map[string]any{"filters": []any{map[string]any{"name": "health", "values": []any{"SHUTDOWN"}, "condition": "NOT_EQUALS"}}}), "agentsInfo")
		if got := found["health"].(string) + " " + found["collectionStatus"].(string); got != want {
			t.Fatalf("agent is %s, want %s", got, want)
		}
		return found["agentId"].(string)
	}
	instruct := func(op, id string) string {
		t.Helper()
		return first(call(op, map[string]any{"agentIds": []any{id}}), "agentsConfigurationStatus")["description"].(string)
	}
	const begin = "StartDataCollectionByAgentIds"
	web := func(address string) {
		t.Helper()
		doc := first(call("DescribeConfigurations", map[string]any{"configurationIds": []any{inventoryIDs(t, h, "SERVER")["web.example"]}}), "configurations")
		if got, _ := doc["server.networkInterfaceInfo"].(string); address == "" && got != "" || !strings.Contains(got, address) {
			t.Fatalf("web.example has %q, want %q", got, address)
		}
	}

	start("", true)
	ns := call("GetOperation", call("CreateHttpNamespace", map[string]any{"Name": "exercise"}))["Operation"].(map[string]any)["Targets"].(map[string]any)["NAMESPACE"]
	create := func() string {
		return call("CreateService", map[string]any{"Name": "servers", "NamespaceId": ns})["Service"].(map[string]any)["Id"].(string)
	}
	service := create()
	register := func(id, host, address string) {
		call("RegisterInstance", map[string]any{"ServiceId": service, "InstanceId": id, "Attributes": map[string]any{"hostName": host, "AWS_INSTANCE_IPV4": address}})
	}
	register("web", "web.example", "10.0.0.5")
	register("app", "app.example", "10.0.0.6")
	register("unnamed", "", "10.0.0.9")
	receipt := importCSV(t, h, "ExternalId,HostName,Applications\na,web.example,Shop\nb,db.example,\n", "inventory")
	expect(t, receipt, 200, "")
	start("srv-0000000000000000", false)
	inject(t, h.db, "DROP TABLE aws_ads_collected; DROP TABLE aws_ads_collectors") // A database of an earlier version.
	start(service, true)

	contact(true)
	id := agent("HEALTHY STOPPED")
	h.policy.deny["discovery:"+begin] = true
	expect(t, h.json1("discovery", begin, map[string]any{"agentIds": []any{id}}), 400, "AuthorizationErrorException")
	delete(h.policy.deny, "discovery:"+begin)
	instruct(begin, id)
	inject(t, h.db, "CREATE TRIGGER full BEFORE INSERT ON aws_ads_collected BEGIN SELECT RAISE(ABORT,'disk full'); END")
	contact(false)
	agent("UNHEALTHY START_SCHEDULED")
	web("")
	inject(t, h.db, "DROP TRIGGER full")
	contact(true)
	agent("RUNNING STARTED")
	web("10.0.0.5")
	if ids := inventoryIDs(t, h, "SERVER"); len(ids) != 3 || ids["app.example"] == "" {
		t.Fatal(ids)
	}
	instruct("StopDataCollectionByAgentIds", id)
	agent("RUNNING STOP_SCHEDULED")
	register("web", "web.example", "10.0.0.7")
	contact(true)
	agent("HEALTHY STOPPED")
	web("10.0.0.5")
	if instruct(begin, id) != "Succeeded" || instruct(begin, id) == "Succeeded" {
		t.Fatal("a repeated instruction looks like a new one")
	}
	start(service, true) // The instruction survives a restart.
	contact(true)
	web("10.0.0.7")

	if e := first(call("BatchDeleteAgents", map[string]any{"deleteAgents": []any{map[string]any{"agentId": id}}}), "errors"); e["errorCode"] != "AGENT_IN_USE" {
		t.Fatal(e)
	}
	call("BatchDeleteAgents", map[string]any{"deleteAgents": []any{map[string]any{"agentId": id, "force": true}}})
	contact(true)
	if again := agent("HEALTHY STOPPED"); again == id || instruct(begin, id) != "Failed" || instruct(begin, again) != "Succeeded" {
		t.Fatal("the reconnected collector kept its deleted ID", again)
	}
	call("BatchDeleteImportData", map[string]any{"importTaskIds": []any{receipt.body["task"].(map[string]any)["importTaskId"]}})
	for _, instance := range []string{"web", "app", "unnamed"} {
		call("DeregisterInstance", map[string]any{"ServiceId": service, "InstanceId": instance})
	}
	call("DeleteService", map[string]any{"Id": service})
	contact(false)
	call("BatchDeleteAgents", map[string]any{"deleteAgents": []any{map[string]any{"agentId": agent("UNHEALTHY STOPPED"), "force": true}}})
	start(service, true) // A participant who deletes the service and its agent does not stop the simulator.
	contact(false)
	agent("UNHEALTHY STOPPED")
	start(create(), true)
	contact(true)
	agent("HEALTHY STOPPED")
	if ids := inventoryIDs(t, h, "SERVER"); len(ids) != 2 || ids["web.example"] == "" || ids["app.example"] == "" {
		t.Fatal("collected servers after the import and the service are gone:", ids)
	}
}
