package arm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

const (
	policyAPI   = "?api-version=2026-06-01"
	statesAPI   = "?api-version=2024-10-01"
	definitions = "/subscriptions/" + sub + "/providers/Microsoft.Authorization/policyDefinitions/"
	initiatives = "/subscriptions/" + sub + "/providers/Microsoft.Authorization/policySetDefinitions/"
	assigned    = "/providers/Microsoft.Authorization/policyAssignments/"
	identities  = rg + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities/"
	identityAPI = "?api-version=2024-11-30"
)

func fromJSON(t *testing.T, source string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(source), &out); err != nil {
		t.Fatalf("%v in %s", err, source)
	}
	return out
}

// define creates a policy definition from the members of its properties.
func (h *harness) define(name, properties string) {
	h.t.Helper()
	expect(h.t, h.do("PUT", definitions+name+policyAPI, fromJSON(h.t, `{"properties":{`+properties+`}}`)), 201, "")
}

// assign assigns the policy definition of the same name to a scope.
func (h *harness) assign(scope, name, more string) {
	h.t.Helper()
	body := `{"location":"eastus","identity":{"type":"SystemAssigned"},"properties":{"policyDefinitionId":"` + definitions + name + `"` + more + `}}`
	expect(h.t, h.do("PUT", scope+assigned+name+policyAPI, fromJSON(h.t, body)), 201, "")
}

func location(name string) map[string]any { return map[string]any{"location": name} }

// Every way to write a resource meets the assigned policies.
func TestPolicyDeniesEveryWritePath(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.group("rg2")
	expect(t, h.do("PUT", identities+"before"+identityAPI, map[string]any{"location": "eastus", "tags": map[string]any{"owner": "a"}}), 201, "")
	h.define("regions", `"displayName":"Allowed regions","parameters":{"allowed":{"type":"Array"}},
 "policyRule":{"if":{"field":"location","notIn":"[parameters('allowed')]"},"then":{"effect":"deny"}}`)
	h.define("owner", `"mode":"All","policyRule":{"if":{"field":"tags['owner']","exists":"false"},"then":{"effect":"deny"}}`)
	h.define("small-subnets", `"mode":"All","policyRule":{"if":{"allOf":[{"field":"type","equals":"Microsoft.Network/virtualNetworks/subnets"},
 {"field":"Microsoft.Network/virtualNetworks/subnets/addressPrefix","notLike":"*/24"}]},"then":{"effect":"deny"}}`)
	h.assign(rg, "regions", `,"parameters":{"allowed":{"value":["Japan East"]}},"nonComplianceMessages":[{"message":"Use Japan East."}]`)

	denied := expect(t, h.do("PUT", identities+"id-a"+identityAPI, location("eastus")), 403, policyDenied)
	if !strings.Contains(denied.raw, "Reasons: 'Use Japan East.'") || !strings.Contains(denied.raw, `"type":"PolicyViolation"`) || !strings.Contains(denied.raw, `"policyDefinitionDisplayName":"Allowed regions"`) {
		t.Fatalf("denial: %s", denied.raw)
	}
	expect(t, h.do("PATCH", identities+"before"+identityAPI, map[string]any{"tags": map[string]any{"owner": "b"}}), 200, "") // reads no tag
	expect(t, h.do("PUT", identities+"id-a"+identityAPI, location("japaneast")), 201, "")
	expect(t, h.do("PUT", strings.Replace(identities, "/rg1/", "/rg2/", 1)+"id-a"+identityAPI, location("eastus")), 201, "")

	template := small(identityResource("fine", "")+`,{"type":"Microsoft.ManagedIdentity/userAssignedIdentities","apiVersion":"2024-11-30","name":"first","location":"japaneast"}`, "")
	refused := expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, templateBody(t, template, nil)), 400, "InvalidTemplateDeployment")
	if !strings.Contains(refused.raw, policyDenied) || !strings.Contains(refused.raw, "policy violation") {
		t.Fatalf("deployment: %s", refused.raw)
	}
	expect(t, h.do("POST", deploymentPath("d")+"/validate"+deploymentAPI, templateBody(t, template, nil)), 400, "InvalidTemplateDeployment")
	expect(t, h.do("GET", identities+"first"+identityAPI, nil), 404, "ResourceNotFound")
	expect(t, h.do("GET", deploymentPath("d")+deploymentAPI, nil), 404, "DeploymentNotFound")

	expect(t, h.do("DELETE", rg+assigned+"regions"+policyAPI, nil), 200, "")
	expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, templateBody(t, template, nil)), 201, "")

	// Mode All covers child resources without tags and resource groups.
	h.assign("/subscriptions/"+sub, "small-subnets", "")
	expect(t, h.do("PUT", vnetPath+netAPI, fromJSON(t, `{"location":"eastus","properties":{"addressSpace":{"addressPrefixes":["10.0.0.0/16"]}}}`)), 201, "")
	expect(t, h.do("PUT", vnetPath+"/subnets/a"+netAPI, fromJSON(t, `{"properties":{"addressPrefix":"10.0.0.0/20"}}`)), 403, policyDenied)
	expect(t, h.do("PUT", vnetPath+"/subnets/a"+netAPI, fromJSON(t, `{"properties":{"addressPrefix":"10.0.0.0/24"}}`)), 201, "")
	expect(t, h.do("DELETE", "/subscriptions/"+sub+assigned+"small-subnets"+policyAPI, nil), 200, "")
	h.assign("/subscriptions/"+sub, "owner", `,"notScopes":["`+rg+`"]`)
	groups := "/subscriptions/" + sub + "/resourceGroups/"
	expect(t, h.do("PUT", groups+"rg3"+v("2025-04-01"), location("eastus")), 403, policyDenied)
	expect(t, h.do("PATCH", groups+"rg2"+v("2025-04-01"), map[string]any{"tags": map[string]any{"x": "y"}}), 403, policyDenied)
	expect(t, h.do("PUT", identities+"id-b"+identityAPI, location("eastus")), 201, "")
	h.assign("/subscriptions/"+sub, "owner", `,"enforcementMode":"DoNotEnforce"`)
	expect(t, h.do("PUT", groups+"rg3"+v("2025-04-01"), location("eastus")), 201, "")

	// Assignments of a resource group end with it.
	h.assign(rg, "owner", "")
	expect(t, h.do("DELETE", rg+v("2025-04-01"), nil), 200, "")
	h.group("rg1")
	expect(t, h.do("PUT", identities+"id-c"+identityAPI, location("eastus")), 201, "")
}

func TestPolicyChangesRequests(t *testing.T) {
	h := newHarness(t)
	expect(t, h.do("PUT", rg+v("2025-04-01"), map[string]any{"location": "eastus", "tags": map[string]any{"cost": "42"}}), 201, "")
	details := func(operations string) string {
		return `"details":{"roleDefinitionIds":["/providers/Microsoft.Authorization/roleDefinitions/b24988ac-6180-42a0-ab88-20f7382dd24c"],"operations":[` + operations + `]}`
	}
	h.define("inherit", `"policyRule":{"if":{"field":"tags['cost']","exists":false},"then":{"effect":"modify",`+
		details(`{"operation":"add","field":"tags['cost']","value":"[resourceGroup().tags['cost']]"},{"operation":"Remove","field":"tags['temporary']"}`)+`}}`)
	h.define("retention", `"policyRule":{"if":{"field":"type","equals":"Microsoft.OperationalInsights/workspaces"},"then":{"effect":"modify",`+
		details(`{"operation":"addOrReplace","field":"Microsoft.OperationalInsights/workspaces/retentionInDays","value":60}`)+`}}`)
	h.define("stamp", `"policyRule":{"if":{"field":"location","like":"east*"},"then":{"effect":"append","details":[{"field":"tags.stamp","value":"yes"}]}}`)
	body := `{"properties":{"policyDefinitionId":"` + definitions + `inherit"}}`
	expect(t, h.do("PUT", rg+assigned+"inherit"+policyAPI, fromJSON(t, body)), 400, "ResourceIdentityRequired")
	for _, name := range []string{"inherit", "retention", "stamp"} {
		h.assign(rg, name, "")
	}
	made := expect(t, h.do("PUT", identities+"id-a"+identityAPI, map[string]any{"location": "eastus", "tags": map[string]any{"temporary": "x", "own": "o"}}), 201, "")
	if tags := fmt.Sprint(made.body["tags"]); tags != "map[cost:42 own:o stamp:yes]" {
		t.Fatalf("tags %s", tags)
	}
	workspace := rg + "/providers/Microsoft.OperationalInsights/workspaces/logs?api-version=2025-07-01"
	logs := expect(t, h.do("PUT", workspace, fromJSON(t, `{"location":"eastus","properties":{"retentionInDays":30}}`)), 201, "")
	if days := get(logs.body, "properties.retentionInDays"); days != 60.0 {
		t.Fatalf("retention %v", days)
	}
	// append never replaces another value, and two different values conflict.
	expect(t, h.do("PUT", identities+"id-b"+identityAPI, map[string]any{"location": "eastus", "tags": map[string]any{"stamp": "no"}}), 403, policyDenied)
	h.define("retention-2", `"policyRule":{"if":{"field":"type","equals":"Microsoft.OperationalInsights/workspaces"},"then":{"effect":"modify",`+
		details(`{"operation":"addOrReplace","field":"Microsoft.OperationalInsights/workspaces/retentionInDays","value":90}`)+`}}`)
	h.assign(rg, "retention-2", "")
	conflict := expect(t, h.do("PUT", workspace, fromJSON(t, `{"location":"eastus"}`)), 403, policyDenied)
	if !strings.Contains(conflict.raw, "different values") {
		t.Fatalf("conflict: %s", conflict.raw)
	}
}

// The conditions follow the tables of the official documentation.
func TestPolicyConditions(t *testing.T) {
	h := newHarness(t)
	subject := &policySubject{bt: h.engine.types["microsoft.network/networksecuritygroups"], fullName: "nsg-01", apiVersion: "2026-03-01", now: h.now, group: map[string]any{"name": "rg1", "location": "eastus"},
		content: fromJSON(t, `{"name":"nsg-01","type":"Microsoft.Network/networkSecurityGroups","location":"Japan East","tags":{"Env":"Prod","it's":"1"},"properties":{"securityRules":[
  {"name":"a","properties":{"priority":100,"access":"Allow","destinationPortRange":"22"}},{"name":"b","properties":{"priority":200,"access":"Deny","destinationPortRange":"443"}}]}}`)}
	rules := "Microsoft.Network/networkSecurityGroups/securityRules"
	for condition, want := range map[string]bool{
		`{"field":"location","equals":"japaneast"}`:                                    true,
		`{"field":"location","in":["West Europe","Japan East"]}`:                       true,
		`{"field":"tags['env']","equals":"prod"}`:                                      true,
		`{"field":"tags['it''s']","equals":1}`:                                         true,
		`{"field":"tags['none']","notEquals":"x"}`:                                     true,
		`{"field":"tags['none']","exists":true}`:                                       false,
		`{"field":"tags","containsKey":"env"}`:                                         true,
		`{"field":"name","match":"nsg-##"}`:                                            true,
		`{"field":"name","match":"NSG-##"}`:                                            false,
		`{"field":"name","matchInsensitively":"???-##"}`:                               true,
		`{"field":"name","matchInsensitively":"NSG-##"}`:                               true,
		`{"field":"name","notLike":"nsg*"}`:                                            false,
		`{"field":"name","contains":"SG"}`:                                             true,
		`{"value":"[length(field('name'))]","less":7}`:                                 true,
		`{"value":"[resourceGroup().location]","equals":"EASTUS"}`:                     true,
		`{"value":"2026-01-01","less":"2026-06-01T00:00:00Z"}`:                         true,
		`{"value":"[requestContext().apiVersion]","less":"2026-03-02"}`:                true,
		`{"value":"[addDays('2026-01-31T00:00:00Z', 1)]","like":"2026-02*"}`:           true,
		`{"value":"[ipRangeContains('10.0.0.0/8','10.1.0.0/16')]","equals":true}`:      true,
		`{"not":{"field":"type","like":"*Groups"}}`:                                    false,
		`{"anyOf":[{"field":"name","equals":"x"},{"field":"name","equals":"nsg-01"}]}`: true,
		// A plain [*] condition needs every element; count tells them apart.
		`{"field":"` + rules + `[*].access","equals":"Allow"}`:                        false,
		`{"field":"` + rules + `[*].priority","greaterOrEquals":100}`:                 true,
		`{"field":"Microsoft.Network/virtualNetworks/addressSpace","exists":"false"}`: true,
		`{"count":{"field":"` + rules + `[*]"},"equals":2}`:                           true,
		`{"count":{"field":"` + rules + `[*]","where":{"allOf":[{"field":"` + rules + `[*].access","equals":"Allow"},{"field":"` + rules + `[*].destinationPortRange","in":["22","3389"]}]}},"equals":1}`: true,
		`{"count":{"field":"` + rules + `[*]","where":{"value":"[current('` + rules + `[*].priority')]","greater":150}},"equals":1}`:                                                                      true,
		`{"count":{"value":["n","x"],"name":"p","where":{"field":"name","like":"[concat(current('p'),'*')]"}},"equals":1}`:                                                                                true,
	} {
		rule, err := h.engine.compilePolicy(fromJSON(t, `{"mode":"All","policyRule":{"if":`+condition+`,"then":{"effect":"deny"}}}`))
		if err != nil {
			t.Errorf("%s: %v", condition, err)
			continue
		}
		c := &policyCase{e: h.engine, budget: expression.NewBudget(context.Background(), time.Second, 10000, 10000), subject: subject, fields: rule.fields}
		if got, err := c.holds(rule.test); err != nil || got != want {
			t.Errorf("%s: %v %v", condition, got, err)
		}
	}
}

func TestPolicyRefusals(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	deny := `,"then":{"effect":"deny"}}`
	deep := strings.Repeat(`{"not":`, policyDepth) + `{"field":"name","equals":"x"}` + strings.Repeat("}", policyDepth)
	many := `{"anyOf":[` + strings.TrimSuffix(strings.Repeat(`{"field":"name","equals":"x"},`, policyConditions), ",") + `]}`
	for name, c := range map[string]struct{ properties, code string }{
		"no rule":        {`"mode":"All"`, "InvalidPolicyRule"},
		"mode":           {`"mode":"Microsoft.Kubernetes.Data","policyRule":{"if":{"field":"name","equals":"x"}` + deny, "InvalidPolicyRule"},
		"operator":       {`"policyRule":{"if":{"field":"name","is":"x"}` + deny, "InvalidPolicyRule"},
		"two operators":  {`"policyRule":{"if":{"field":"name","equals":"x","like":"x"}` + deny, "InvalidPolicyRule"},
		"two stars":      {`"policyRule":{"if":{"field":"name","like":"a*b*"}` + deny, "InvalidPolicyRule"},
		"alias":          {`"policyRule":{"if":{"field":"Microsoft.Network/virtualNetworks/nothing","equals":"x"}` + deny, "InvalidPolicyAlias"},
		"type":           {`"policyRule":{"if":{"field":"Microsoft.Storage/storageAccounts/sku.name","equals":"x"}` + deny, "InvalidPolicyAlias"},
		"function":       {`"policyRule":{"if":{"value":"[reference('x')]","equals":"x"}` + deny, "InvalidPolicyRule"},
		"effect":         {`"policyRule":{"if":{"field":"name","equals":"x"},"then":{"effect":"deployIfNotExists"}}`, "InvalidPolicyRule"},
		"modify name":    {`"policyRule":{"if":{"field":"name","equals":"x"},"then":{"effect":"append","details":[{"field":"name","value":"y"}]}}`, "InvalidPolicyRule"},
		"undeclared":     {`"policyRule":{"if":{"field":"name","equals":"[parameters('a')]"}` + deny, "UndefinedPolicyParameter"},
		"unused":         {`"parameters":{"a":{"type":"String"}},"policyRule":{"if":{"field":"name","equals":"x"}` + deny, "UnusedPolicyParameters"},
		"built-in":       {`"policyType":"BuiltIn","policyRule":{"if":{"field":"name","equals":"x"}` + deny, "InvalidPolicyDefinitionType"},
		"too deep":       {`"policyRule":{"if":` + deep + deny, "InvalidPolicyRule"},
		"too many":       {`"policyRule":{"if":` + many + deny, "InvalidPolicyRule"},
		"no properties":  {``, "InvalidPolicyRule"},
		"wrong default":  {`"parameters":{"a":{"type":"Integer","defaultValue":"x"}},"policyRule":{"if":{"field":"name","equals":"[parameters('a')]"}` + deny, "InvalidPolicyParameters"},
		"broken literal": {`"policyRule":{"if":{"field":"name","equals":"[concat('a'"}` + deny, ""},
	} {
		if c.code == "" { // no closing bracket: a plain string
			expect(t, h.do("PUT", definitions+"fine"+policyAPI, fromJSON(t, `{"properties":{`+c.properties+`}}`)), 201, "")
			continue
		}
		got := h.do("PUT", definitions+"x"+policyAPI, fromJSON(t, `{"properties":{`+c.properties+`}}`))
		if got.status != 400 || got.code() != c.code {
			t.Errorf("%s: %d %s", name, got.status, got.raw)
		}
	}
	expect(t, h.do("PUT", definitions+"x"+policyAPI, map[string]any{}), 400, "InvalidRequestContent")
	expect(t, h.call("other", "GET", definitions+"fine"+policyAPI, nil), 403, "AuthorizationFailed")

	h.define("p", `"parameters":{"n":{"type":"String","allowedValues":["a","b"]}},"policyRule":{"if":{"field":"name","equals":"[parameters('n')]"}`+deny)
	assign := func(more string) reply {
		return h.do("PUT", rg+assigned+"p"+policyAPI, fromJSON(t, `{"properties":{"policyDefinitionId":"`+definitions+`p"`+more+`}}`))
	}
	expect(t, assign(""), 400, "MissingPolicyParameter")
	expect(t, assign(`,"parameters":{"n":{"value":"c"}}`), 400, "PolicyParameterValueNotAllowed")
	expect(t, assign(`,"parameters":{"n":{"value":"a"}},"overrides":[]`), 400, "InvalidRequestContent")
	expect(t, assign(`,"parameters":{"n":{"value":"a"}},"notScopes":["/subscriptions/`+sub+`/resourceGroups/rg2"]`), 400, "InvalidPolicyAssignmentNotScopes")
	expect(t, assign(`,"parameters":{"n":{"value":"a"}}`), 201, "")
	expect(t, h.do("DELETE", definitions+"p"+policyAPI, nil), 400, "InvalidDeletePolicyDefinitionRequest")
	expect(t, h.do("PUT", definitions+"p"+policyAPI, fromJSON(t, `{"properties":{"policyRule":{"if":{"field":"name","equals":"x"}`+deny+`}}`)), 400, "InvalidPolicyParameterUpdate")
	expect(t, h.do("PUT", "/subscriptions/"+sub+"/resourceGroups/none"+assigned+"p"+policyAPI, fromJSON(t, `{"properties":{"policyDefinitionId":"`+definitions+`p"}}`)), 404, "ResourceGroupNotFound")
}

// A rule that needs too much work denies the write, whatever its size.
func TestPolicyEvaluationIsBounded(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	costly := strings.TrimSuffix(strings.Repeat(`{"value":"[length(string(range(0, 9999)))]","less":0},`, 200), ",")
	h.define("heavy", `"policyRule":{"if":{"anyOf":[`+costly+`]},"then":{"effect":"deny"}}`)
	h.assign(rg, "heavy", "")
	got := expect(t, h.do("PUT", identities+"id-a"+identityAPI, location("eastus")), 403, policyDenied)
	if !strings.Contains(got.raw, "could not be evaluated") {
		t.Fatalf("denial: %s", got.raw)
	}
}

func TestPolicyStates(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	for name, tags := range map[string]any{"good": map[string]any{"owner": "a"}, "bad": map[string]any{}} {
		expect(t, h.do("PUT", identities+name+identityAPI, map[string]any{"location": "eastus", "tags": tags}), 201, "")
	}
	h.define("owner", `"parameters":{"tag":{"type":"String"},"effect":{"type":"String","defaultValue":"Audit"}},
 "policyRule":{"if":{"allOf":[{"field":"type","equals":"Microsoft.ManagedIdentity/userAssignedIdentities"},{"field":"[concat('tags[', parameters('tag'), ']')]","exists":false}]},"then":{"effect":"[parameters('effect')]"}}`)
	expect(t, h.do("PUT", initiatives+"base"+policyAPI, fromJSON(t, `{"properties":{"parameters":{"name":{"type":"String","defaultValue":"owner"}},
 "policyDefinitions":[{"policyDefinitionId":"`+definitions+`owner","policyDefinitionReferenceId":"r1","parameters":{"tag":{"value":"[parameters('name')]"}}}]}}`)), 201, "")
	expect(t, h.do("PUT", rg+assigned+"base"+policyAPI, fromJSON(t, `{"properties":{"policyDefinitionId":"`+initiatives+`base"}}`)), 201, "")
	expect(t, h.do("DELETE", definitions+"owner"+policyAPI, nil), 400, "InvalidDeletePolicyDefinitionRequest")

	query := func(scope, more string) reply {
		return h.do("POST", scope+"/providers/Microsoft.PolicyInsights/policyStates/latest/"+more, nil)
	}
	all := expect(t, query(rg, "queryResults"+statesAPI), 200, "")
	if list := all.body["value"].([]any); len(list) != 2 {
		t.Fatalf("states: %s", all.raw)
	}
	bad := expect(t, query(rg, "queryResults"+statesAPI+"&$filter=ComplianceState%20eq%20%27NonCompliant%27%20and%20IsCompliant%20eq%20false"), 200, "")
	list := bad.body["value"].([]any)
	if len(list) != 1 || text(list[0].(map[string]any), "resourceId") != identities+"bad" || text(list[0].(map[string]any), "policyDefinitionReferenceId") != "r1" {
		t.Fatalf("filtered: %s", bad.raw)
	}
	summary := expect(t, query("/subscriptions/"+sub, "summarize"+statesAPI), 200, "")
	results := summary.body["value"].([]any)[0].(map[string]any)
	if get(results, "results.nonCompliantResources") != 1.0 || get(results, "results.nonCompliantPolicies") != 1.0 {
		t.Fatalf("summary: %s", summary.raw)
	}
	expect(t, query(rg, "queryResults"+statesAPI+"&$filter=Compliance"), 400, "InvalidFilterInQueryString")
	expect(t, h.do("POST", rg+"/providers/Microsoft.PolicyInsights/policyStates/default/queryResults"+statesAPI, nil), 400, "InvalidPolicyStatesResource")

	h.define("named", `"policyRule":{"if":{"allOf":[{"field":"type","equals":"Microsoft.ManagedIdentity/userAssignedIdentities"},{"field":"name","notLike":"id-*"}]},"then":{"effect":"deny"}}`)
	h.assign(rg, "named", "")
	check := expect(t, h.do("POST", rg+"/providers/Microsoft.PolicyInsights/checkPolicyRestrictions"+statesAPI, fromJSON(t, `{"resourceDetails":{"resourceContent":{"type":"Microsoft.ManagedIdentity/userAssignedIdentities","name":"id-a","location":"eastus"}},
 "pendingFields":[{"field":"name","values":["id-b","other"]},{"field":"tags"}]}`)), 200, "")
	if !strings.Contains(check.raw, `"result":"Deny"`) || !strings.Contains(check.raw, `"values":["other"]`) {
		t.Fatalf("restrictions: %s", check.raw)
	}
}

// Every state repeats the parameters of its assignment.
func TestPolicyStatePagesEndBySize(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	h.define("noted", `"parameters":{"a":{"type":"String"},"b":{"type":"String"}},"policyRule":{"if":{"field":"name","in":["[parameters('a')]","[parameters('b')]"]},"then":{"effect":"audit"}}`)
	note := `{"value":"` + strings.Repeat("n", 30<<10) + `"}`
	for _, scope := range []string{rg, "/subscriptions/" + sub} {
		h.assign(scope, "noted", `,"parameters":{"a":`+note+`,"b":`+note+`}`)
	}
	for i := range 40 {
		expect(t, h.do("PUT", identities+fmt.Sprint("id-", i)+identityAPI, location("eastus")), 201, "")
	}
	query := "/subscriptions/" + sub + "/providers/Microsoft.PolicyInsights/policyStates/latest/queryResults" + statesAPI
	expect(t, h.do("POST", query+"&$top=80", nil), 400, "ResponseTooLarge")
	expect(t, h.do("POST", query+"&$filter=ResourceTags%20eq%20'tbd'", nil), 400, "InvalidFilterInQueryString")
	seen, pages := 0, 0
	for next := query; next != ""; pages++ {
		page := expect(t, h.do("POST", next[strings.Index(next, "/subscriptions/"):], nil), 200, "")
		list, _ := page.body["value"].([]any)
		seen += len(list)
		next, _ = page.body["@odata.nextLink"].(string)
	}
	if seen != 80 || pages != 2 {
		t.Fatalf("%d states on %d pages", seen, pages)
	}
}
