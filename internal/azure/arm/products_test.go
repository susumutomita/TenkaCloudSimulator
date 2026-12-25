package arm

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

type hookCase struct {
	name   string
	method string
	path   string
	body   map[string]any
	status int
	code   string
}

func runCases(t *testing.T, h *harness, cases []hookCase) {
	t.Helper()
	for _, c := range cases {
		method := c.method
		if method == "" {
			method = "PUT"
		}
		r := h.do(method, c.path, c.body)
		if r.status != c.status || c.code != "" && r.code() != c.code {
			t.Fatalf("%s: want %d %s, got %d %s", c.name, c.status, c.code, r.status, r.raw)
		}
	}
}

func props(values map[string]any) map[string]any { return values }

func TestKeyVaultChecks(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.vnet(vnetPath, "10.0.0.0/16")
	expect(t, h.do("PUT", vnetPath+"/subnets/kv"+netAPI, map[string]any{"properties": map[string]any{"addressPrefix": "10.0.1.0/24"}}), 201, "")
	vault := rg + "/providers/Microsoft.KeyVault/vaults/"
	body := func(extra map[string]any) map[string]any {
		p := map[string]any{"tenantId": tenant, "sku": map[string]any{"family": "A", "name": "standard"}}
		for k, v := range extra {
			p[k] = v
		}
		return map[string]any{"location": "eastus", "properties": p}
	}
	runCases(t, h, []hookCase{
		{"short name", "", vault + "ab" + kvAPI, body(nil), 400, "VaultNameNotValid"},
		{"bad name", "", vault + "1abc" + kvAPI, body(nil), 400, "InvalidResourceName"},
		{"double hyphen", "", vault + "a--bc" + kvAPI, body(nil), 400, "InvalidResourceName"},
		{"tenant", "", vault + "vault-a" + kvAPI, body(map[string]any{"tenantId": "11111111-1111-4111-8111-111111111111"}), 400, "InvalidRequestContent"},
		{"policy tenant", "", vault + "vault-a" + kvAPI, body(map[string]any{"accessPolicies": []any{map[string]any{"tenantId": "11111111-1111-4111-8111-111111111111", "objectId": "o", "permissions": map[string]any{}}}}), 400, "InvalidRequestContent"},
		{"recover", "", vault + "vault-a" + kvAPI, body(map[string]any{"createMode": "recover"}), 400, "InvalidRequestContent"},
		{"retention", "", vault + "vault-a" + kvAPI, body(map[string]any{"softDeleteRetentionInDays": 3}), 400, "InvalidRequestContent"},
		{"vnet rule", "", vault + "vault-a" + kvAPI, body(map[string]any{"accessPolicies": []any{map[string]any{"tenantId": tenant, "objectId": "o", "permissions": map[string]any{"secrets": []any{"get"}}}},
			"networkAcls": map[string]any{"virtualNetworkRules": []any{map[string]any{"id": vnetPath + "/subnets/kv"}}}}), 201, ""},
		{"missing subnet rule", "", vault + "vault-b" + kvAPI, body(map[string]any{"networkAcls": map[string]any{"virtualNetworkRules": []any{map[string]any{"id": vnetPath + "/subnets/none"}}}}), 400, "InvalidResourceReference"},
	})
	// The protection of deleted secrets and keys is not taken back, also not by
	// an update that leaves it out.
	protected := map[string]any{"enableSoftDelete": true, "enablePurgeProtection": true, "softDeleteRetentionInDays": 7}
	runCases(t, h, []hookCase{
		{"purge protection off", "", vault + "vault-p" + kvAPI, body(map[string]any{"enablePurgeProtection": false}), 400, "InvalidRequestContent"},
		{"purge protection alone", "", vault + "vault-p" + kvAPI, body(map[string]any{"enableSoftDelete": false, "enablePurgeProtection": true}), 400, "InvalidRequestContent"},
		{"no soft delete", "", vault + "vault-q" + kvAPI, body(map[string]any{"enableSoftDelete": false}), 201, ""},
		{"soft delete on", "", vault + "vault-q" + kvAPI, body(map[string]any{"enableSoftDelete": true}), 200, ""},
		{"soft delete off again", "", vault + "vault-q" + kvAPI, body(map[string]any{"enableSoftDelete": false}), 400, "InvalidRequestContent"},
		{"protected", "", vault + "vault-p" + kvAPI, body(protected), 201, ""},
		{"other period", "", vault + "vault-p" + kvAPI, body(map[string]any{"softDeleteRetentionInDays": 90}), 400, "InvalidRequestContent"},
		{"settings left out", "", vault + "vault-p" + kvAPI, body(nil), 200, ""},
	})
	kept := expect(t, h.do("GET", vault+"vault-p"+kvAPI, nil), 200, "")
	for _, member := range []string{`"vaultUri":"https://vault-p.vault.azure.net/"`, `"enableSoftDelete":true`, `"enablePurgeProtection":true`, `"softDeleteRetentionInDays":7`} {
		if !strings.Contains(kept.raw, member) {
			t.Fatal(member, kept.raw)
		}
	}
	// An earlier version stored settings that are refused now. An update that
	// does not name them works.
	for stored, want := range map[string]string{
		`{"properties":{"enablePurgeProtection":false}}`:                         `"accessPolicies"`,
		`{"properties":{"enableSoftDelete":false,"enablePurgeProtection":true}}`: `"enablePurgeProtection":true,"enableSoftDelete":true`,
	} {
		if _, err := h.core.Database().Exec("UPDATE azure_arm_resources SET document=json_patch(json_remove(document,'$.properties.vaultUri'),?) WHERE key LIKE '%/vault-a'", stored); err != nil {
			t.Fatal(err)
		}
		updated := expect(t, h.do("PATCH", vault+"vault-a"+kvAPI, map[string]any{"tags": map[string]any{"a": "b"}}), 200, "")
		if !strings.Contains(updated.raw, want) || !strings.Contains(updated.raw, "vaultUri") || strings.Contains(updated.raw, "false") {
			t.Fatal(updated.raw)
		}
	}
	// A vault network rule does not block deleting its subnet.
	expect(t, h.do("DELETE", vnetPath+"/subnets/kv"+netAPI, nil), 200, "")
}

func TestNetworkChecks(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	vnet := func(prefixes ...any) map[string]any {
		if prefixes == nil {
			prefixes = []any{}
		}
		return map[string]any{"location": "eastus", "properties": map[string]any{"addressSpace": map[string]any{"addressPrefixes": prefixes}}}
	}
	withProps := func(body map[string]any, key string, value any) map[string]any {
		body["properties"].(map[string]any)[key] = value
		return body
	}
	subnet := func(p map[string]any) map[string]any { return map[string]any{"properties": p} }
	runCases(t, h, []hookCase{
		{"no prefixes", "", vnetPath + netAPI, vnet(), 400, "InvalidAddressSpace"},
		{"bad prefix", "", vnetPath + netAPI, vnet("10.0.0.0/33"), 400, "InvalidAddressPrefixFormat"},
		{"host bits", "", vnetPath + netAPI, vnet("10.0.0.1/16"), 400, "InvalidAddressPrefixFormat"},
		{"overlap", "", vnetPath + netAPI, vnet("10.0.0.0/16", "10.0.128.0/17"), 400, "NetcfgInvalidAddressSpace"},
		{"ddos", "", vnetPath + netAPI, withProps(vnet("10.0.0.0/16"), "enableDdosProtection", true), 400, "InvalidRequestContent"},
		{"dns", "", vnetPath + netAPI, withProps(vnet("10.0.0.0/16"), "dhcpOptions", map[string]any{"dnsServers": []any{"dns.example"}}), 400, "InvalidRequestContent"},
		{"vnet", "", vnetPath + netAPI, withProps(vnet("10.0.0.0/16", "10.1.0.0/16"), "dhcpOptions", map[string]any{"dnsServers": []any{"10.0.0.4"}}), 201, ""},
		{"no subnet prefix", "", vnetPath + "/subnets/a" + netAPI, subnet(map[string]any{}), 400, "InvalidRequestFormat"},
		{"both prefixes", "", vnetPath + "/subnets/a" + netAPI, subnet(map[string]any{"addressPrefix": "10.0.1.0/24", "addressPrefixes": []any{"10.0.2.0/24"}}), 400, "InvalidRequestFormat"},
		{"bad subnet prefix", "", vnetPath + "/subnets/a" + netAPI, subnet(map[string]any{"addressPrefix": "nope"}), 400, "InvalidAddressPrefixFormat"},
		{"bad subnet list", "", vnetPath + "/subnets/a" + netAPI, subnet(map[string]any{"addressPrefixes": []any{"nope"}}), 400, "InvalidAddressPrefixFormat"},
		{"outside", "", vnetPath + "/subnets/a" + netAPI, subnet(map[string]any{"addressPrefix": "10.2.0.0/24"}), 400, "NetcfgSubnetRangeOutsideVnet"},
		{"self overlap", "", vnetPath + "/subnets/a" + netAPI, subnet(map[string]any{"addressPrefixes": []any{"10.0.1.0/24", "10.0.1.0/25"}}), 400, "NetcfgInvalidSubnet"},
		{"two prefixes", "", vnetPath + "/subnets/a" + netAPI, subnet(map[string]any{"addressPrefixes": []any{"10.0.1.0/24", "10.1.1.0/24"}}), 201, ""},
		{"sibling overlap", "", vnetPath + "/subnets/b" + netAPI, subnet(map[string]any{"addressPrefix": "10.1.1.128/25"}), 400, "NetcfgSubnetRangesOverlap"},
		{"group object", "", vnetPath + "/subnets/b" + netAPI, subnet(map[string]any{"addressPrefix": "10.0.2.0/24", "networkSecurityGroup": map[string]any{"location": "eastus"}}), 400, "InvalidRequestContent"},
		{"unsupported route table", "", vnetPath + "/subnets/b" + netAPI, subnet(map[string]any{"addressPrefix": "10.0.2.0/24", "routeTable": map[string]any{"id": "x"}}), 400, "InvalidRequestContent"},
		{"shrink below subnet", "", vnetPath + netAPI, vnet("10.0.0.0/16"), 400, "NetcfgSubnetRangeOutsideVnet"},
		{"grow", "", vnetPath + netAPI, vnet("10.0.0.0/16", "10.1.0.0/16", "10.2.0.0/16"), 200, ""},
	})
	rule := func(name string, priority any, direction string) map[string]any {
		return map[string]any{"name": name, "properties": map[string]any{"protocol": "Tcp", "access": "Allow", "direction": direction, "priority": priority,
			"sourceAddressPrefix": "*", "sourcePortRange": "*", "destinationAddressPrefix": "*", "destinationPortRange": "80"}}
	}
	nsg := func(rules ...any) map[string]any {
		return map[string]any{"location": "eastus", "properties": map[string]any{"securityRules": rules}}
	}
	asg := rule("asg", 300, "Inbound")
	asg["properties"].(map[string]any)["sourceApplicationSecurityGroups"] = []any{map[string]any{"id": "x"}}
	runCases(t, h, []hookCase{
		{"duplicate name", "", nsgPath + netAPI, nsg(rule("web", 100, "Inbound"), rule("WEB", 200, "Inbound")), 400, "SecurityRuleNameInvalid"},
		{"bad name", "", nsgPath + netAPI, nsg(rule("-bad", 100, "Inbound")), 400, "SecurityRuleNameInvalid"},
		{"priority range", "", nsgPath + netAPI, nsg(rule("web", 99, "Inbound")), 400, "SecurityRuleInvalidPriority"},
		{"priority conflict", "", nsgPath + netAPI, nsg(rule("a", 100, "Inbound"), rule("b", 100, "Inbound")), 400, "SecurityRuleConflict"},
		{"application groups", "", nsgPath + netAPI, nsg(asg), 400, "InvalidRequestContent"},
		{"directions", "", nsgPath + netAPI, nsg(rule("a", 100, "Inbound"), rule("b", 100, "Outbound")), 201, ""},
	})
	pip := rg + "/providers/Microsoft.Network/publicIPAddresses/"
	basic := expect(t, h.do("PUT", pip+"basic"+netAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Basic"}}), 201, "").body
	if get(basic, "properties.publicIPAllocationMethod") != "Dynamic" || get(basic, "properties.publicIPAddressVersion") != "IPv4" || get(basic, "sku.tier") != "Regional" {
		t.Fatalf("basic defaults %v", basic)
	}
	standard := expect(t, h.do("PUT", pip+"standard"+netAPI, map[string]any{"location": "eastus"}), 201, "").body
	if get(standard, "sku.name") != "Standard" || get(standard, "properties.publicIPAllocationMethod") != "Static" {
		t.Fatalf("standard defaults %v", standard)
	}
	runCases(t, h, []hookCase{
		{"dynamic standard", "", pip + "x" + netAPI, map[string]any{"location": "eastus", "properties": map[string]any{"publicIPAllocationMethod": "Dynamic"}}, 400, "StandardSkuPublicIPAddressCannotBeDynamic"},
		{"idle timeout", "", pip + "x" + netAPI, map[string]any{"location": "eastus", "properties": map[string]any{"idleTimeoutInMinutes": 31}}, 400, "InvalidRequestContent"},
		{"ip address", "", pip + "x" + netAPI, map[string]any{"location": "eastus", "properties": map[string]any{"ipAddress": "203.0.113.4"}}, 400, "InvalidRequestContent"},
		{"name", "", pip + "-x" + netAPI, map[string]any{"location": "eastus"}, 400, "InvalidResourceName"},
	})
}

func TestPlatformChecks(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	p := rg + "/providers/"
	la := p + "Microsoft.OperationalInsights/workspaces/logs-one?api-version=2025-07-01"
	ac := p + "Microsoft.AppConfiguration/configurationStores/"
	acAPI := "?api-version=2024-06-01"
	cr := p + "Microsoft.ContainerRegistry/registries/"
	eh := p + "Microsoft.EventHub/namespaces/"
	sb := p + "Microsoft.ServiceBus/namespaces/"
	msgAPI := "?api-version=2026-01-01"
	runCases(t, h, []hookCase{
		{"retention", "", la, map[string]any{"location": "eastus", "properties": map[string]any{"retentionInDays": 731}}, 400, "InvalidRequestContent"},
		{"workspace", "", la, map[string]any{"location": "eastus"}, 201, ""},
		{"workspace patch", "PATCH", la, map[string]any{"properties": map[string]any{"retentionInDays": 90}}, 200, ""},
		{"store sku", "", ac + "store-one" + acAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Gold"}}, 400, "InvalidRequestContent"},
		{"store recover", "", ac + "store-one" + acAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Free"}, "properties": map[string]any{"createMode": "Recover"}}, 400, "InvalidRequestContent"},
		{"store retention", "", ac + "store-one" + acAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Free"}, "properties": map[string]any{"softDeleteRetentionInDays": 8}}, 400, "InvalidRequestContent"},
		{"store cmk", "", ac + "store-one" + acAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Free"}, "properties": map[string]any{"encryption": map[string]any{}}}, 400, "InvalidRequestContent"},
		{"store", "", ac + "store-one" + acAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Free"}, "properties": map[string]any{"createMode": "Default"}}, 201, ""},
		{"store page", "GET", p + "Microsoft.AppConfiguration/configurationStores" + acAPI + "&$skipToken=", nil, 200, ""},
		{"classic", "", cr + "registryone" + acrAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Classic"}}, 400, "InvalidRequestContent"},
		{"network rules", "", cr + "registryone" + acrAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Basic"}, "properties": map[string]any{"networkRuleSet": map[string]any{"defaultAction": "Deny"}}}, 400, "InvalidRequestContent"},
		{"premium rules", "", cr + "registryone" + acrAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Premium"}, "properties": map[string]any{"networkRuleSet": map[string]any{"defaultAction": "Deny"}}}, 201, ""},
		{"registry name", "", cr + "reg-one" + acrAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Basic"}}, 400, "InvalidResourceName"},
		{"reserved suffix", "", eh + "events-sb" + msgAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Standard"}}, 400, "InvalidRequestContent"},
		{"tier", "", eh + "events-one" + msgAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Standard", "tier": "Premium"}}, 400, "InvalidRequestContent"},
		{"namespace", "", eh + "events-one" + msgAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Standard"}}, 201, ""},
		{"partitions", "", eh + "events-one/eventhubs/hub" + msgAPI, map[string]any{"properties": map[string]any{"partitionCount": 33}}, 400, "InvalidRequestContent"},
		{"capture", "", eh + "events-one/eventhubs/hub" + msgAPI, map[string]any{"properties": map[string]any{"captureDescription": map[string]any{}}}, 400, "InvalidRequestContent"},
		{"hub", "", eh + "events-one/eventhubs/hub" + msgAPI, map[string]any{"properties": map[string]any{"partitionCount": 8, "messageRetentionInDays": 2}}, 200, ""},
		{"decrease", "", eh + "events-one/eventhubs/hub" + msgAPI, map[string]any{"properties": map[string]any{"partitionCount": 4}}, 400, "InvalidRequestContent"},
		{"hub retention", "", eh + "events-one/eventhubs/hub" + msgAPI, map[string]any{"properties": map[string]any{"partitionCount": 8, "messageRetentionInDays": 9}}, 400, "InvalidRequestContent"},
		{"bus", "", sb + "queues-one" + msgAPI, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Standard"}}, 201, ""},
		{"forward missing", "", sb + "queues-one/queues/a" + msgAPI, map[string]any{"properties": map[string]any{"forwardTo": "b"}}, 400, "InvalidRequestContent"},
		{"forward self", "", sb + "queues-one/queues/a" + msgAPI, map[string]any{"properties": map[string]any{"forwardTo": "a"}}, 400, "InvalidRequestContent"},
		{"queue b", "", sb + "queues-one/queues/b" + msgAPI, map[string]any{"properties": map[string]any{"enablePartitioning": false}}, 200, ""},
		{"forward", "", sb + "queues-one/queues/a" + msgAPI, map[string]any{"properties": map[string]any{"forwardTo": "B", "forwardDeadLetteredMessagesTo": "b"}}, 200, ""},
		{"partitioning", "", sb + "queues-one/queues/b" + msgAPI, map[string]any{"properties": map[string]any{"enablePartitioning": true}}, 400, "PropertyChangeNotAllowed"},
		{"delivery count", "", sb + "queues-one/queues/b" + msgAPI, map[string]any{"properties": map[string]any{"maxDeliveryCount": 0}}, 400, "InvalidRequestContent"},
	})
	hub := expect(t, h.do("GET", eh+"events-one/eventhubs/hub"+msgAPI, nil), 200, "").body
	if ids := get(hub, "properties.partitionIds").([]any); len(ids) != 8 || ids[7] != "7" || hub["location"] != "eastus" {
		t.Fatalf("event hub %v", hub)
	}
	defaulted := expect(t, h.do("PUT", eh+"events-one/eventhubs/default"+msgAPI, map[string]any{}), 200, "").body
	if get(defaulted, "properties.partitionCount") != float64(4) && get(defaulted, "properties.partitionCount") != int64(4) {
		t.Fatalf("default partitions %v", defaulted)
	}
	queue := expect(t, h.do("GET", sb+"queues-one/queues/a"+msgAPI, nil), 200, "").body
	if get(queue, "properties.messageCount") != float64(0) || get(queue, "properties.status") != "Active" {
		t.Fatalf("queue %v", queue)
	}
	serviceBusCases(t, h, sb)
	eventGridCases(t, h, p, sb)
	webPubSubCases(t, h, p+"Microsoft.SignalRService/webPubSub/live-one")
	cosmos := p + "Microsoft.DocumentDB/databaseAccounts/acct?api-version=2026-03-15"
	account := func(locations ...any) map[string]any {
		return map[string]any{"location": "eastus", "properties": map[string]any{"databaseAccountOfferType": "Standard", "locations": locations}}
	}
	loc := func(name string, priority int) map[string]any {
		return map[string]any{"locationName": name, "failoverPriority": priority}
	}
	restore := account(loc("eastus", 0))
	restore["properties"].(map[string]any)["createMode"] = "Restore"
	backup := account(loc("eastus", 0))
	backup["properties"].(map[string]any)["backupPolicy"] = map[string]any{"type": "Hourly"}
	runCases(t, h, []hookCase{
		{"restore", "", cosmos, restore, 400, "InvalidRequestContent"},
		{"no locations", "", cosmos, account(), 400, "InvalidRequestContent"},
		{"unknown region", "", cosmos, account(loc("mars", 0)), 400, "InvalidRequestContent"},
		{"duplicate region", "", cosmos, account(loc("eastus", 0), loc("East US", 1)), 400, "InvalidRequestContent"},
		{"priority", "", cosmos, account(loc("eastus", 1)), 400, "InvalidRequestContent"},
		{"discriminator", "", cosmos, backup, 400, "InvalidRequestContent"},
		{"two regions", "", cosmos, account(loc("eastus", 0), loc("westeurope", 1)), 200, ""},
		{"plan sku", "", p + "Microsoft.Web/serverfarms/plan?api-version=2025-05-01", map[string]any{"location": "eastus"}, 400, "InvalidRequestContent"},
		{"plan ase", "", p + "Microsoft.Web/serverfarms/plan?api-version=2025-05-01", map[string]any{"location": "eastus", "sku": map[string]any{"name": "B1"}, "properties": map[string]any{"hostingEnvironmentProfile": map[string]any{"id": "x"}}}, 400, "InvalidRequestContent"},
	})
	if !strings.Contains(h.do("GET", cosmos, nil).raw, "westeurope") {
		t.Fatal("cosmos locations persist")
	}
}

func serviceBusCases(t *testing.T, h *harness, sb string) {
	const api = "?api-version=2026-01-01"
	props := func(pairs ...any) map[string]any {
		p := map[string]any{}
		for i := 0; i < len(pairs); i += 2 {
			p[pairs[i].(string)] = pairs[i+1]
		}
		return map[string]any{"properties": p}
	}
	topic := sb + "queues-one/topics/t"
	subscription := topic + "/subscriptions/s"
	const content = "InvalidRequestContent"
	runCases(t, h, []hookCase{
		{"basic", "", sb + "basic-one" + api, map[string]any{"location": "eastus", "sku": map[string]any{"name": "Basic"}}, 201, ""},
		{"basic topic", "", sb + "basic-one/topics/t" + api, props(), 400, content},
		{"basic duplicate detection", "", sb + "basic-one/queues/q" + api, props("requiresDuplicateDetection", true), 400, content},
		{"basic time to live", "", sb + "basic-one/queues/q" + api, props("defaultMessageTimeToLive", "P15D"), 400, content},
		{"basic queue", "", sb + "basic-one/queues/q" + api, props("defaultMessageTimeToLive", "P14D", "requiresSession", false), 200, ""},
		{"taken name", "", sb + "queues-one/topics/A" + api, props(), 409, "Conflict"},
		{"topic", "", topic + api, props("autoDeleteOnIdle", "P10675199DT2H48M5.4775807S", "maxSizeInMegabytes", 2048), 200, ""},
		{"taken by topic", "", sb + "queues-one/queues/T" + api, props(), 409, "Conflict"},
		{"idle", "", topic + api, props("autoDeleteOnIdle", "PT5M"), 400, content},
		{"size", "", topic + api, props("maxSizeInMegabytes", 1000), 400, content},
		{"large messages", "", topic + api, props("maxMessageSizeInKilobytes", 1024), 400, content},
		{"window", "", topic + api, props("duplicateDetectionHistoryTimeWindow", "PT19S"), 400, content},
		{"change", "", topic + api, props("requiresDuplicateDetection", true), 400, "PropertyChangeNotAllowed"},
		{"remembering queue", "", sb + "queues-one/queues/dup" + api, props("requiresDuplicateDetection", true, "requiresSession", true), 200, ""},
		{"settings left out", "", sb + "queues-one/queues/dup" + api, props("maxDeliveryCount", 5), 200, ""},
		{"duplicate detection off", "", sb + "queues-one/queues/dup" + api, props("requiresDuplicateDetection", false), 400, "PropertyChangeNotAllowed"},
		{"topic status", "", topic + api, props("status", "ReceiveDisabled"), 400, content},
		{"lock", "", subscription + api, props("lockDuration", "PT5M1S"), 400, content},
		{"sessions", "", subscription + api, props("requiresSession", true), 400, content},
		{"forward", "", subscription + api, props("forwardTo", "a"), 400, content},
		{"long name", "", subscription + strings.Repeat("s", 50) + api, props(), 400, "InvalidResourceName"},
		{"subscription", "", subscription + api, props("lockDuration", "PT5S"), 200, ""},
		{"bad filter", "", subscription + "/rules/r" + api, props("sqlFilter", map[string]any{"sqlExpression": "color ="}), 400, content},
		{"bad action", "", subscription + "/rules/r" + api, props("action", map[string]any{"sqlExpression": "SET sys.SequenceNumber = 1"}), 400, content},
		{"two filters", "", subscription + "/rules/r" + api, props("sqlFilter", map[string]any{}, "correlationFilter", map[string]any{"label": "a"}), 400, content},
		{"empty correlation", "", subscription + "/rules/r" + api, props("correlationFilter", map[string]any{}), 400, content},
		{"correlation", "", subscription + "/rules/r" + api, props("correlationFilter", map[string]any{"properties": map[string]any{"a": "b"}}), 200, ""},
	})
	if kept := expect(t, h.do("GET", sb+"queues-one/queues/dup"+api, nil), 200, "").body; get(kept, "properties.requiresDuplicateDetection") != true || get(kept, "properties.requiresSession") != true {
		t.Fatal(kept)
	}
	first := expect(t, h.do("GET", subscription+"/rules/%24Default"+api, nil), 200, "").body
	if get(first, "properties.sqlFilter.sqlExpression") != "1=1" || get(first, "properties.filterType") != "SqlFilter" || first["name"] != "$Default" || first["type"] != "Microsoft.ServiceBus/namespaces/topics/subscriptions/rules" {
		t.Fatalf("default rule %v", first)
	}
	if kind := get(expect(t, h.do("GET", subscription+"/rules/r"+api, nil), 200, "").body, "properties.filterType"); kind != "CorrelationFilter" {
		t.Fatal(kind)
	}
	// Only a creation adds the default rule.
	expect(t, h.do("DELETE", subscription+"/rules/$Default"+api, nil), 200, "")
	expect(t, h.do("PUT", subscription+api, props("maxDeliveryCount", 3)), 200, "")
	expect(t, h.do("GET", subscription+"/rules/$Default"+api, nil), 404, "ResourceNotFound")

	// The members that a data plane adds are returned and not stored.
	calls := 0
	h.engine.Observe("Microsoft.ServiceBus/namespaces/topics", func(_ context.Context, key string, document map[string]any) error {
		calls++
		if key != strings.ToLower(topic) {
			t.Errorf("observed %s", key)
		}
		assign(document, "properties.subscriptionCount", calls)
		return nil
	})
	for i, path := range []string{"PUT " + topic, "GET " + topic, "GET " + sb + "queues-one/topics"} {
		method, path, _ := strings.Cut(path, " ")
		var body any
		if method == "PUT" {
			body = props()
		}
		if r := expect(t, h.do(method, path+api, body), 200, ""); !strings.Contains(r.raw, fmt.Sprintf(`"subscriptionCount":%d`, i+1)) {
			t.Fatal(r.raw)
		}
	}
	h.engine.Observe("Microsoft.ServiceBus/namespaces/topics", nil)
	if r := h.do("GET", topic+api, nil); !strings.Contains(r.raw, `"subscriptionCount":0`) {
		t.Fatal(r.raw)
	}
}

func eventGridCases(t *testing.T, h *harness, p, sb string) {
	const api = "?api-version=2025-02-15"
	const content = "InvalidRequestContent"
	type m = map[string]any
	storage := p + "Microsoft.Storage/storageAccounts/tenkacloudlocal"
	topic := p + "Microsoft.EventGrid/topics/grid-one"
	namespace := p + "Microsoft.EventGrid/namespaces/space-one"
	to := func(kind, id string, more ...any) m {
		properties := m{"resourceId": id}
		for i := 0; i < len(more); i += 2 {
			properties[more[i].(string)] = more[i+1]
		}
		return m{"endpointType": kind, "properties": properties}
	}
	push := func(destination any, more ...any) m {
		properties := m{"destination": destination}
		for i := 0; i < len(more); i += 2 {
			properties[more[i].(string)] = more[i+1]
		}
		return m{"properties": properties}
	}
	queue := to("StorageQueue", storage, "queueName", "events")
	bus := to("ServiceBusQueue", sb+"queues-one/queues/a")
	mapped := func(mappings ...any) m {
		return push(to("ServiceBusQueue", sb+"queues-one/queues/a", "deliveryAttributeMappings", mappings))
	}
	static := func(name, value string) m {
		return m{"name": name, "type": "Static", "properties": m{"value": value}}
	}
	many := []any{}
	for i := range 11 {
		many = append(many, static(fmt.Sprintf("a%d", i), "x"))
	}
	filters := func(filters ...any) m { return push(queue, "filter", m{"advancedFilters": filters}) }
	pull := func(queue m, more ...any) m {
		properties := m{"deliveryConfiguration": m{"deliveryMode": "Queue", "queue": queue}}
		for i := 0; i < len(more); i += 2 {
			properties[more[i].(string)] = more[i+1]
		}
		return m{"properties": properties}
	}
	delivery, reader := topic+"/eventSubscriptions/sub", namespace+"/topics/orders/eventSubscriptions/reader"
	runCases(t, h, []hookCase{
		{"custom schema", "", topic + api, m{"location": "eastus", "properties": m{"inputSchema": "CustomEventSchema"}}, 400, content},
		{"topic", "", topic + api, m{"location": "eastus"}, 201, ""},
		{"topic schema change", "", topic + api, m{"location": "eastus", "properties": m{"inputSchema": "CloudEventSchemaV1_0"}}, 400, "PropertyChangeNotAllowed"},
		{"no destination", "", delivery + api, m{"properties": m{}}, 400, content},
		{"webhook", "", delivery + api, push(m{"endpointType": "WebHook", "properties": m{"endpointUrl": "https://example.com/hook"}}), 400, content},
		{"event hub", "", delivery + api, push(to("EventHub", p+"Microsoft.EventHub/namespaces/a/eventhubs/b")), 400, content},
		{"another account", "", delivery + api, push(to("StorageQueue", p+"Microsoft.Storage/storageAccounts/another", "queueName", "events")), 400, content},
		{"another subscription", "", delivery + api, push(to("StorageQueue", strings.Replace(storage, sub, "00000000-0000-4000-8000-00000000ffff", 1), "queueName", "events")), 400, content},
		{"no queue name", "", delivery + api, push(to("StorageQueue", storage)), 400, content},
		{"message time to live", "", delivery + api, push(to("StorageQueue", storage, "queueName", "events", "queueMessageTimeToLiveInSeconds", 604801)), 400, content},
		{"missing bus queue", "", delivery + api, push(to("ServiceBusQueue", sb+"queues-one/queues/none")), 400, content},
		{"topic as a queue", "", delivery + api, push(to("ServiceBusQueue", sb+"queues-one/topics/t")), 400, content},
		{"managed identity", "", delivery + api, push(queue, "deadLetterWithResourceIdentity", m{"identity": m{"type": "SystemAssigned"}}), 400, content},
		{"end", "", delivery + api, push(queue, "expirationTimeUtc", "2030-01-01T00:00:00Z"), 400, content},
		{"attempts", "", delivery + api, push(queue, "retryPolicy", m{"maxDeliveryAttempts": 31}), 400, content},
		{"dead letters without container", "", delivery + api, push(queue, "deadLetterDestination", m{"endpointType": "StorageBlob", "properties": m{"resourceId": storage}}), 400, content},
		{"secret attribute", "", delivery + api, mapped(m{"name": "a", "type": "Static", "properties": m{"value": "x", "isSecret": true}}), 400, content},
		{"reserved attribute", "", delivery + api, mapped(static("aeg-a", "x")), 400, content},
		{"header attribute", "", delivery + api, mapped(static("Authorization", "x")), 400, content},
		{"session and message", "", delivery + api, mapped(static("SessionId", "x"), static("MessageId", "x")), 400, content},
		{"eleven attributes", "", delivery + api, mapped(many...), 400, content},
		{"long attribute", "", delivery + api, mapped(static("a", strings.Repeat("x", 4097))), 400, content},
		{"filter without value", "", delivery + api, filters(m{"operatorType": "StringIn", "key": "subject", "values": []any{}}), 400, content},
		{"filter range", "", delivery + api, filters(m{"operatorType": "NumberInRange", "key": "data.a", "values": []any{[]any{2, 1}}}), 400, content},
		{"bus", "", delivery + api, mapped(m{"name": "Label", "type": "Static", "properties": m{"value": "x", "isSecret": false}}, m{"name": "color", "type": "Dynamic", "properties": m{"sourceField": "data.color"}}), 201, ""},
		{"queue", "", delivery + api, push(queue, "filter", m{"advancedFilters": []any{m{"operatorType": "NumberInRange", "key": "data.a", "values": []any{[]any{1, 2.5}}}}}), 200, ""},
		{"cloud topic", "", topic + "c" + api, m{"location": "eastus", "properties": m{"inputSchema": "CloudEventSchemaV1_0"}}, 201, ""},
		{"schema left out", "", topic + "c" + api, m{"location": "eastus"}, 201, ""},
		{"schema of cloud events", "", topic + "c/eventSubscriptions/sub" + api, push(bus, "eventDeliverySchema", "EventGridSchema"), 400, content},
		{"cloud subscription", "", topic + "c/eventSubscriptions/sub" + api, push(bus), 201, ""},
		{"mqtt", "", namespace + api, m{"location": "eastus", "properties": m{"topicSpacesConfiguration": m{"state": "Enabled"}}}, 400, content},
		{"namespace", "", namespace + api, m{"location": "eastus"}, 201, ""},
		{"retention", "", namespace + "/topics/orders" + api, m{"properties": m{"eventRetentionInDays": 8}}, 400, content},
		{"namespace topic", "", namespace + "/topics/orders" + api, m{"properties": m{"eventRetentionInDays": 2}}, 201, ""},
		{"push", "", reader + api, m{"properties": m{"deliveryConfiguration": m{"deliveryMode": "Push"}}}, 400, content},
		{"short lock", "", reader + api, pull(m{"receiveLockDurationInSeconds": 59}), 400, content},
		{"longer than the topic", "", reader + api, pull(m{"eventTimeToLive": "P3D"}), 400, content},
		{"identity for dead letters", "", reader + api, pull(m{"deadLetterDestinationWithResourceIdentity": m{"identity": m{"type": "SystemAssigned"}}}), 400, content},
		{"queue subscription", "", reader + api, pull(m{}, "filtersConfiguration", m{"includedEventTypes": []any{"Order"}, "filters": []any{m{"operatorType": "StringIn", "key": "subject", "values": []any{"a"}}}}), 201, ""},
		{"retention under a subscription", "", namespace + "/topics/orders" + api, m{"properties": m{"eventRetentionInDays": 1}}, 400, content},
	})
	got := expect(t, h.do("GET", reader+api, nil), 200, "").body
	if get(got, "properties.deliveryConfiguration.queue.eventTimeToLive") != "P2D" || get(got, "properties.deliveryConfiguration.queue.maxDeliveryCount") != float64(10) || get(got, "properties.provisioningState") != "Succeeded" {
		t.Fatalf("defaults %v", got)
	}
	got = expect(t, h.do("GET", topic+"c/eventSubscriptions/sub"+api, nil), 200, "").body
	if get(got, "properties.eventDeliverySchema") != "CloudEventSchemaV1_0" || get(got, "properties.topic") != topic+"c" {
		t.Fatalf("defaults %v", got)
	}
	// The body of this PATCH has the members of "properties" at its top.
	got = expect(t, h.do("PATCH", delivery+api, m{"labels": []any{"a"}, "retryPolicy": m{"maxDeliveryAttempts": 2}}), 201, "").body
	if get(got, "properties.retryPolicy.maxDeliveryAttempts") != float64(2) || get(got, "properties.retryPolicy.eventTimeToLiveInMinutes") != float64(1440) || get(got, "properties.destination.endpointType") != "StorageQueue" || got["labels"] != nil {
		t.Fatalf("patched %v", got)
	}
	expect(t, h.do("PATCH", delivery+api, m{"destination": m{"endpointType": "WebHook"}}), 400, content)
	expect(t, h.do("PATCH", delivery+api, m{"expirationTimeUtc": "2030-01-01T00:00:00Z"}), 400, content)
	for _, path := range []string{"POST " + topic + "/listKeys", "POST " + delivery + "/getFullUrl", "GET " + p + "Microsoft.EventGrid/domains/d", "PUT " + topic + "/providers/Microsoft.EventGrid/eventSubscriptions/e"} {
		method, path, _ := strings.Cut(path, " ")
		if r := h.do(method, path+api, nil); r.status != 501 {
			t.Errorf("%s: %d %s", path, r.status, r.raw)
		}
	}
}

func webPubSubCases(t *testing.T, h *harness, live string) {
	const api = "?api-version=2024-03-01"
	const content = "InvalidRequestContent"
	type m = map[string]any
	with := func(members m) m {
		members["location"] = "eastus"
		return members
	}
	runCases(t, h, []hookCase{
		{"socket.io", "", live + api, with(m{"kind": "SocketIO"}), 400, content},
		{"sku", "", live + api, with(m{"sku": m{"name": "Standard_S2"}}), 400, content},
		{"tier", "", live + api, with(m{"sku": m{"name": "Standard_S1", "tier": "Free"}}), 400, content},
		{"units", "", live + api, with(m{"sku": m{"name": "Standard_S1", "capacity": 11}}), 400, content},
		{"client certificate", "", live + api, with(m{"properties": m{"tls": m{"clientCertEnabled": true}}}), 400, content},
		{"live trace", "", live + api, with(m{"properties": m{"liveTraceConfiguration": m{"enabled": "true"}}}), 400, content},
		{"endpoint", "", live + api, with(m{"properties": m{"regionEndpointEnabled": "Disabled"}}), 400, content},
		{"stop", "", live + api, with(m{"properties": m{"resourceStopped": "maybe"}}), 400, content},
		{"resource", "", live + api, with(m{"sku": m{"name": "Premium_P2"}, "properties": m{"tls": m{"clientCertEnabled": false}}}), 201, ""},
	})
	got := expect(t, h.do("PATCH", live+api, with(m{"sku": m{"name": "Standard_S1", "capacity": 2}, "properties": m{"resourceStopped": "true"}})), 200, "").body
	if get(got, "sku.tier") != "Standard" || get(got, "sku.capacity") != float64(2) || get(got, "properties.resourceStopped") != "true" || get(got, "kind") != "WebPubSub" {
		t.Fatalf("patched %v", got)
	}
	for _, path := range []string{"POST " + live + "/listKeys", "PUT " + live + "/hubs/chat"} {
		method, path, _ := strings.Cut(path, " ")
		if r := h.do(method, path+api, nil); r.status != 501 {
			t.Errorf("%s: %d %s", path, r.status, r.raw)
		}
	}
}

func TestDuration(t *testing.T) {
	for text, want := range map[string]time.Duration{"PT1M": time.Minute, "P1DT2H3M4.5S": 26*time.Hour + 3*time.Minute + 4500*time.Millisecond, "P1W": 7 * 24 * time.Hour, "P1M": 30 * 24 * time.Hour,
		"P10675199DT2H48M5.4775807S": math.MaxInt64, "P": -1, "PT": -1, "-PT1S": -1, "1M": -1, "P1D\n": -1} {
		got, ok := Duration(text)
		if !ok {
			got = -1
		}
		if got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

// A stamp differs after every kind of change below a resource.
func TestStamp(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	vnet := vnetPath
	put := func(path, prefix string) {
		t.Helper()
		body := map[string]any{"properties": map[string]any{"addressPrefix": prefix}}
		if path == vnet {
			body = map[string]any{"location": "eastus", "properties": map[string]any{"addressSpace": map[string]any{"addressPrefixes": []any{prefix}}}}
		}
		if r := h.do("PUT", path+netAPI, body); r.status > 201 {
			t.Fatal(r.raw)
		}
	}
	seen := map[[3]int64]string{}
	check := func(step string) {
		t.Helper()
		tx, err := h.core.Database().Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		stamp, err := Stamp(tx, strings.ToLower(vnet))
		if err != nil || seen[stamp] != "" {
			t.Fatal(step, seen[stamp], err)
		}
		seen[stamp] = step
		if below, err := Tree(tx, strings.ToLower(vnet)); err != nil || int64(len(below)) != stamp[0]-1 {
			t.Fatal(below, err)
		}
	}
	put(vnet, "10.0.0.0/16")
	check("created")
	put(vnet+"/subnets/a", "10.0.1.0/24")
	check("child")
	put(vnet+"/subnets/a", "10.0.2.0/24")
	check("changed")
	put(vnet+"/subnets/b", "10.0.3.0/24")
	check("second child")
	expect(t, h.do("DELETE", vnet+"/subnets/b"+netAPI, nil), 200, "")
	put(vnet+"/subnets/b", "10.0.3.0/24")
	check("child again")
}
