package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const connectHealthTestKey = "arn:aws:kms:us-east-1:000000000000:key/00000000-0000-4000-8000-00000000000"

// connectHealthTestKeys knows key 1, which is enabled, and key 2, which is not.
func connectHealthTestKeys(_ context.Context, _ *sql.Tx, _, key string) (string, bool, bool, error) {
	return key, key != connectHealthTestKey+"3", key == connectHealthTestKey+"1", nil
}

// TestConnectHealthKeepsDomainsAndSubscriptions walks both records through
// their states, to the quota of the account and to the deletion of a domain.
func TestConnectHealthKeepsDomainsAndSubscriptions(t *testing.T) {
	h := newHarness(t, connectHealth)
	h.engine.cfg.KMSKey, h.engine.cfg.Regions = connectHealthTestKeys, []string{"us-east-1", "us-west-2", "ap-northeast-1"}
	call := func(method, path string, input any) reply {
		t.Helper()
		return h.rest(connectHealthModel, method, path, input)
	}
	for _, refused := range []map[string]any{
		{"name": "a", "webAppSetupConfiguration": map[string]any{"ehrRole": "arn:aws:iam::000000000000:role/ehr", "idcInstanceId": "ssoins-1", "idcRegion": "us-east-1"}},
		{"name": "a", "kmsKeyArn": connectHealthTestKey + "2"}, {"name": "a", "kmsKeyArn": connectHealthTestKey + "3"},
		{"name": "a", "tags": map[string]any{"aws:x": "y"}}, {"name": strings.Repeat("a", 65)},
	} {
		expect(t, call("POST", "/domain", refused), 400, "ValidationException")
	}
	keyed := call("POST", "/domain", map[string]any{"name": "ward", "kmsKeyArn": connectHealthTestKey + "1", "tags": map[string]any{"team": "a"}})
	expect(t, keyed, 201, "")
	if got := str(lookupPath(keyed.body, "encryptionContext.encryptionType")) + str(keyed.body["status"]); got != "CUSTOMER_MANAGED_KEYACTIVE" {
		t.Fatalf("domain %s", keyed.raw)
	}
	domain := str(keyed.body["domainId"])
	below := "/domains/" + domain + "/subscriptions"
	made := call("POST", below, nil)
	expect(t, made, 201, "")
	one := below + "/" + str(made.body["subscriptionId"])

	// A turn to the state that the subscription has keeps every time.
	times := func(path string) string {
		t.Helper()
		h.now = h.now.Add(time.Minute)
		answer := call("POST", one+path, nil)
		expect(t, answer, 200, "")
		return answer.raw
	}
	started := times("/activate")
	if str(made.body["status"]) != "ACTIVE" || !strings.Contains(started, fmt.Sprintf(`"activatedAt":%v`, made.body["createdAt"])) {
		t.Fatalf("new subscription %s, %s", made.raw, started)
	}
	off := times("/deactivate")
	if !strings.Contains(off, `"INACTIVE"`) || times("/deactivate") != off {
		t.Fatalf("deactivated %s", off)
	}
	if on := times("/activate"); !strings.Contains(on, `"status":"ACTIVE"`) || times("/activate") != on || on == started {
		t.Fatalf("activated again %s", on)
	}

	// The quota counts the domains of every Region, and a deletion frees a place.
	add := func(region string) reply {
		t.Helper()
		request := httptest.NewRequest("POST", "/domain", strings.NewReader(`{"name":"more"}`))
		sign(request, "health-agent", region)
		return h.do(request)
	}
	for i := range connectHealthDomains - 1 {
		expect(t, add([]string{"us-east-1", "us-west-2"}[i%2]), 201, "")
	}
	expect(t, add("us-west-2"), 402, "ServiceQuotaExceededException")
	expect(t, add("ap-northeast-1"), 400, "ValidationException")
	gone := call("DELETE", "/domain/"+domain, nil)
	expect(t, gone, 200, "")
	if gone.body["status"] != "DELETING" {
		t.Fatalf("deletion %s", gone.raw)
	}
	expect(t, call("GET", one, nil), 404, "ResourceNotFoundException")
	var left int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='subscription'").Scan(&left); err != nil || left != 0 {
		t.Fatalf("%d subscriptions left, %v", left, err)
	}
	expect(t, add("us-west-2"), 201, "")
}

// TestConnectHealthAuthorizesDomainAndSubscription checks the resources that
// the service authorization reference requires, for a subscription that exists
// and one that does not, and that only a domain is tagged.
func TestConnectHealthAuthorizesDomainAndSubscription(t *testing.T) {
	h := newHarness(t, connectHealth)
	domain := str(h.rest(connectHealthModel, "POST", "/domain", map[string]any{"name": "ward"}).body["arn"])
	id := domain[strings.LastIndex(domain, "/")+1:]
	below := "/domains/" + id + "/subscriptions"
	made := h.rest(connectHealthModel, "POST", below, nil)
	expect(t, h.rest(connectHealthModel, "GET", "/tags/"+strings.ReplaceAll(str(made.body["arn"]), "/", "%2F"), nil), 400, "ValidationException")
	for _, subscription := range []string{str(made.body["subscriptionId"]), "sub-000000000000000000000"} {
		for action, request := range map[string][2]string{
			"GetSubscription": {"GET", ""}, "ActivateSubscription": {"POST", "/activate"}, "DeactivateSubscription": {"POST", "/deactivate"},
		} {
			for _, resource := range []string{domain, domain + "/subscription/" + subscription} {
				h.policy.deny = map[string]bool{"health-agent:" + action + " " + resource: true}
				if got := h.rest(connectHealthModel, request[0], below+"/"+subscription+request[1], nil); got.status != 401 || strings.Contains(got.raw, "exist") {
					t.Fatalf("%s denied on %s: %d %s", action, resource, got.status, got.raw)
				}
			}
		}
	}
	// AWS names no resource for CreateDomain.
	h.policy.deny = map[string]bool{"health-agent:CreateDomain *": true}
	expect(t, h.rest(connectHealthModel, "POST", "/domain", map[string]any{"name": "b"}), 401, "AccessDeniedException")
	h.policy.deny = map[string]bool{"health-agent:ListSubscriptions " + domain: true, "health-agent:CreateSubscription " + domain: true, "health-agent:TagResource": true}
	expect(t, h.rest(connectHealthModel, "GET", below, nil), 401, "AccessDeniedException")
	expect(t, h.rest(connectHealthModel, "POST", below, nil), 401, "AccessDeniedException")
	expect(t, h.rest(connectHealthModel, "POST", "/domain", map[string]any{"name": "b", "tags": map[string]any{"a": "b"}}), 401, "AccessDeniedException")
}
