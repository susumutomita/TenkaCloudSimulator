package catalog

import (
	"fmt"
	"testing"
)

// The connection of an endpoint follows the lists, limits and life of the
// service attachment it targets, and both sides always report the same.
func TestPrivateServiceConnectDecidesConnections(t *testing.T) {
	h := newHarness(t, compute)
	region := ce + "/regions/us-central1"
	link := func(path string) string { return computeLink("regions/us-central1/" + path) }
	h.ok("POST", ce+"/global/networks", map[string]any{"name": "producer", "autoCreateSubnetworks": false})
	h.ok("POST", region+"/subnetworks", map[string]any{"name": "service", "network": "global/networks/producer", "ipCidrRange": "10.0.0.0/24"})
	h.ok("POST", region+"/subnetworks", map[string]any{"name": "nat", "network": "global/networks/producer", "ipCidrRange": "10.1.0.0/24", "purpose": "PRIVATE_SERVICE_CONNECT"})
	h.ok("POST", region+"/backendServices", map[string]any{"name": "backend", "loadBalancingScheme": "INTERNAL"})
	h.ok("POST", region+"/forwardingRules", map[string]any{"name": "lb", "loadBalancingScheme": "INTERNAL", "backendService": link("backendServices/backend"),
		"subnetwork": link("subnetworks/service"), "IPAddress": "10.0.0.10", "ports": []any{"443"}})

	attachment := region + "/serviceAttachments/published"
	insert := func() {
		h.ok("POST", region+"/serviceAttachments", map[string]any{"name": "published", "targetService": link("forwardingRules/lb"), "natSubnets": []any{link("subnetworks/nat")},
			"connectionPreference": "ACCEPT_MANUAL", "consumerAcceptLists": []any{map[string]any{"projectIdOrNum": "100000000001", "connectionLimit": 1}}})
	}
	insert()
	patch := func(body map[string]any) reply {
		body["fingerprint"] = h.ok("GET", attachment, nil)["fingerprint"]
		return h.call("owner", "PATCH", attachment, body)
	}
	for i := range 3 {
		name := fmt.Sprintf("consumer%d", i)
		h.ok("POST", ce+"/global/networks", map[string]any{"name": name, "autoCreateSubnetworks": false})
		h.ok("POST", region+"/subnetworks", map[string]any{"name": name, "network": "global/networks/" + name, "ipCidrRange": "10.0.0.0/24"})
		h.ok("POST", region+"/forwardingRules", map[string]any{"name": name, "network": "global/networks/" + name, "IPAddress": "10.0.0.5", "target": link("serviceAttachments/published")})
	}
	// states reads each endpoint and requires the attachment to agree.
	states := func(want ...string) {
		t.Helper()
		seen := map[any]any{}
		if r := h.call("owner", "GET", attachment, nil); r.status == 200 {
			list, _ := r.body["connectedEndpoints"].([]any)
			for _, item := range list {
				seen[item.(map[string]any)["endpoint"]] = item.(map[string]any)["status"]
			}
		}
		for i, status := range want {
			rule := h.ok("GET", fmt.Sprintf("%s/forwardingRules/consumer%d", region, i), nil)
			if rule["pscConnectionStatus"] != status || status != "CLOSED" && seen[rule["selfLink"]] != status {
				t.Fatalf("consumer%d: want %s, got %v, attachment reports %v", i, status, rule["pscConnectionStatus"], seen)
			}
		}
	}
	networks := func(limits map[string]any, reconcile bool, reject ...any) map[string]any {
		accept := []any{}
		for i := range 3 {
			if limit, ok := limits[fmt.Sprint(i)]; ok {
				accept = append(accept, map[string]any{"networkUrl": fmt.Sprintf("global/networks/consumer%d", i), "connectionLimit": limit})
			}
		}
		return map[string]any{"consumerAcceptLists": accept, "consumerRejectLists": append([]any{}, reject...), "reconcileConnections": reconcile}
	}
	states("ACCEPTED", "PENDING", "PENDING") // the project limit is one connection
	// Without reconciliation a list change reaches only the waiting endpoints.
	expect(t, patch(networks(map[string]any{"1": 1}, false, "global/networks/consumer0", "global/networks/consumer2")), 200, "")
	states("ACCEPTED", "ACCEPTED", "REJECTED")
	expect(t, patch(map[string]any{"reconcileConnections": true}), 200, "")
	states("REJECTED", "ACCEPTED", "REJECTED")
	expect(t, patch(networks(map[string]any{"0": 1}, true)), 200, "")
	states("ACCEPTED", "PENDING", "PENDING")
	expect(t, patch(map[string]any{"connectionPreference": "ACCEPT_AUTOMATIC", "consumerAcceptLists": []any{}}), 200, "")
	states("ACCEPTED", "ACCEPTED", "ACCEPTED")

	// Refused requests change nothing.
	rule := map[string]any{"name": "bad", "network": "global/networks/consumer0", "IPAddress": "10.0.0.6", "target": link("serviceAttachments/published")}
	h.rejects(region+"/forwardingRules", rule, map[string]map[string]any{
		"producer network": {"network": "global/networks/producer"}, "address in use": {"IPAddress": "10.0.0.5"}, "gateway address": {"IPAddress": "10.0.0.1"},
		"service directory": {"serviceDirectoryRegistrations": []any{map[string]any{"namespace": "n"}}}, "no address": {"IPAddress": nil}, "load balancer field": {"allPorts": true},
	})
	expect(t, patch(map[string]any{"connectionPreference": "ACCEPT_MANUAL", "consumerRejectLists": []any{"another-project"}}), 404, "NOT_FOUND")
	expect(t, patch(map[string]any{"domainNames": []any{"p.example.test."}}), 400, "INVALID_ARGUMENT")
	expect(t, h.call("owner", "DELETE", region+"/forwardingRules/lb", nil), 400, "FAILED_PRECONDITION")
	denied := h.call("participant", "PATCH", attachment, map[string]any{"fingerprint": "AAAA"})
	expect(t, denied, 403, "PERMISSION_DENIED")
	states("ACCEPTED", "ACCEPTED", "ACCEPTED")

	// Deleting the attachment closes every connection for good.
	h.ok("DELETE", attachment, nil)
	states("CLOSED", "CLOSED", "CLOSED")
	insert()
	states("CLOSED", "CLOSED", "CLOSED")
}
