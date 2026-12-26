package arm

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const deploymentAPI = "?api-version=2026-06-01"

func deploymentPath(name string) string {
	return rg + "/providers/Microsoft.Resources/deployments/" + name
}

// networkTemplate deploys a network group used by a copy loop of subnets.
const networkTemplate = `{
 "$schema": "https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#",
 "contentVersion": "1.0.0.0",
 "parameters": {
  "prefix": {"type": "string", "defaultValue": "[concat('net', '-', 'a')]", "maxLength": 20},
  "count": {"type": "int", "defaultValue": 3, "maxValue": 5},
  "withIdentity": {"type": "bool", "defaultValue": false},
  "password": {"type": "securestring", "defaultValue": "a-secret"}
 },
 "functions": [{"namespace": "local", "members": {"tag": {"parameters": [{"name": "v", "type": "string"}], "output": {"type": "string", "value": "[toUpper(parameters('v'))]"}}}}],
 "variables": {"vnet": "[parameters('prefix')]", "copy": [{"name": "ranges", "count": "[parameters('count')]", "input": "[cidrSubnet('10.0.0.0/16', 24, copyIndex('ranges'))]"}]},
 "resources": [
  {"type": "Microsoft.Network/virtualNetworks/subnets", "apiVersion": "2026-03-01", "name": "[format('{0}/s{1}', variables('vnet'), copyIndex())]",
   "copy": {"name": "subnets", "count": "[length(variables('ranges'))]", "mode": "serial", "batchSize": 1},
   "dependsOn": ["[variables('vnet')]"],
   "properties": {"addressPrefix": "[variables('ranges')[copyIndex()]]", "networkSecurityGroup": {"id": "[reference('nsg', '2026-03-01', 'Full').resourceId]"}}},
  {"type": "Microsoft.Network/virtualNetworks", "apiVersion": "2026-03-01", "name": "[variables('vnet')]", "location": "[resourceGroup().location]",
   "tags": {"team": "[local.tag('a')]"},
   "properties": {"addressSpace": {"addressPrefixes": ["10.0.0.0/16"]}}},
  {"type": "Microsoft.Network/networkSecurityGroups", "apiVersion": "2026-03-01", "name": "nsg", "location": "eastus",
   "properties": {"copy": [{"name": "securityRules", "count": 2, "input": {"name": "[concat('rule', copyIndex('securityRules'))]", "properties": {"priority": "[add(100, copyIndex('securityRules'))]", "direction": "Inbound", "access": "Deny", "protocol": "*", "sourceAddressPrefix": "*", "sourcePortRange": "*", "destinationAddressPrefix": "*", "destinationPortRange": "*"}}}]}},
  {"condition": "[parameters('withIdentity')]", "type": "Microsoft.ManagedIdentity/userAssignedIdentities", "apiVersion": "2024-11-30", "name": "identity", "location": "eastus"}
 ],
 "outputs": {
  "space": {"type": "string", "value": "[reference(resourceId('Microsoft.Network/virtualNetworks', variables('vnet'))).addressSpace.addressPrefixes[0]]"},
  "ids": {"type": "array", "copy": {"count": "[parameters('count')]", "input": "[resourceId('Microsoft.Network/virtualNetworks/subnets', variables('vnet'), concat('s', copyIndex()))]"}},
  "secret": {"type": "securestring", "value": "[parameters('password')]"}
 }
}`

func templateBody(t *testing.T, template string, parameters map[string]any) map[string]any {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal([]byte(template), &parsed); err != nil {
		t.Fatal(err)
	}
	supplied := map[string]any{}
	for name, value := range parameters {
		supplied[name] = map[string]any{"value": value}
	}
	return map[string]any{"properties": map[string]any{"mode": "Incremental", "template": parsed, "parameters": supplied}}
}

func TestTemplateDeployment(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	body := templateBody(t, networkTemplate, map[string]any{"password": "hunter2-supplied"})
	preview := expect(t, h.do("POST", deploymentPath("d1")+"/whatIf"+deploymentAPI, body), 200, "")
	if changes := get(preview.body, "properties.changes").([]any); len(changes) != 5 || !strings.Contains(preview.raw, `"id":"[reference('nsg', '2026-03-01', 'Full').resourceId]"`) {
		t.Fatalf("what-if: %s", preview.raw)
	}
	expect(t, h.do("POST", deploymentPath("d1")+"/validate"+deploymentAPI, body), 200, "")
	expect(t, h.do("GET", vnetListPath+netAPI, nil), 200, "")
	if list := h.do("GET", vnetListPath+netAPI, nil).body["value"].([]any); len(list) != 0 {
		t.Fatal("validate and what-if must write nothing")
	}
	created := expect(t, h.do("PUT", deploymentPath("d1")+deploymentAPI, body), 201, "")
	if get(created.body, "properties.provisioningState") != "Succeeded" || get(created.body, "properties.outputs.space.value") != "10.0.0.0/16" || len(get(created.body, "properties.outputs.ids.value").([]any)) != 3 {
		t.Fatalf("deployment: %s", created.raw)
	}
	subnet := expect(t, h.do("GET", rg+"/providers/Microsoft.Network/virtualNetworks/net-a/subnets/s2"+netAPI, nil), 200, "")
	if get(subnet.body, "properties.addressPrefix") != "10.0.2.0/24" {
		t.Fatalf("subnet: %s", subnet.raw)
	}
	// The template and every record leave out values of secure parameters.
	exported := expect(t, h.do("POST", deploymentPath("d1")+"/exportTemplate"+deploymentAPI, nil), 200, "")
	stored := expect(t, h.do("GET", deploymentPath("d1")+deploymentAPI, nil), 200, "")
	if text := exported.raw + stored.raw + created.raw; strings.Contains(text, "a-secret") || strings.Contains(text, "hunter2") {
		t.Fatal("a secure value was returned")
	}
	operations := expect(t, h.do("GET", rg+"/deployments/d1/operations"+deploymentAPI, nil), 200, "").body["value"].([]any)
	if len(operations) != 6 {
		t.Fatalf("operations %v", operations)
	}
	again := expect(t, h.do("POST", deploymentPath("d1")+"/whatIf"+deploymentAPI, templateBody(t, networkTemplate, map[string]any{"count": 1, "prefix": "net-a"})), 200, "").raw
	if !strings.Contains(again, `"changeType":"Ignore"`) || !strings.Contains(again, `"changeType":"NoChange"`) || !strings.Contains(again, `"path":"properties.networkSecurityGroup.id"`) {
		t.Fatalf("what-if of an update: %s", again)
	}
	expect(t, h.do("DELETE", rg+v("2025-04-01"), nil), 200, "")
	var records int
	if err := h.core.Database().QueryRow("SELECT count(*) FROM azure_arm_records").Scan(&records); err != nil || records != 0 {
		t.Fatalf("records outlive their resource group: %d %v", records, err)
	}
}

const vnetListPath = rg + "/providers/Microsoft.Network/virtualNetworks"

func small(resources, rest string) string {
	return `{"$schema":"https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#","contentVersion":"1.0.0.0","resources":[` + resources + `]` + rest + `}`
}

func identityResource(name, more string) string {
	return fmt.Sprintf(`{"type":"Microsoft.ManagedIdentity/userAssignedIdentities","apiVersion":"2024-11-30","name":%q,"location":"eastus"%s}`, name, more)
}

// A failure in the middle leaves the earlier and the independent resources,
// skips the dependent ones and reports the inner error.
func TestFailedDeploymentKeepsWhatItCreated(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	subnet := `{"type":"Microsoft.Network/virtualNetworks/subnets","apiVersion":"2026-03-01","name":"missing/s","dependsOn":["first"],"properties":{"addressPrefix":"10.0.0.0/24"}}`
	template := small(identityResource("last", `,"dependsOn":["missing/s"]`)+","+subnet+","+identityResource("first", "")+","+identityResource("other", ""), "")
	failed := expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, templateBody(t, template, nil)), 201, "")
	if get(failed.body, "properties.provisioningState") != "Failed" || get(failed.body, "properties.error.code") != "DeploymentFailed" || !strings.Contains(failed.raw, "ParentResourceNotFound") {
		t.Fatalf("deployment: %s", failed.raw)
	}
	identities := rg + "/providers/Microsoft.ManagedIdentity/userAssignedIdentities"
	names := h.do("GET", identities+v("2024-11-30"), nil).raw
	if !strings.Contains(names, `"name":"first"`) || !strings.Contains(names, `"name":"other"`) || strings.Contains(names, `"name":"last"`) {
		t.Fatalf("resources after the failure: %s", names)
	}
	status := expect(t, h.do("GET", deploymentPath("d")+"/operationStatuses/"+get(failed.body, "properties.correlationId").(string)+deploymentAPI, nil), 200, "")
	if status.body["status"] != "Failed" || status.code() != "DeploymentFailed" {
		t.Fatalf("status: %s", status.raw)
	}
	// Validation reports the same inner error and writes nothing.
	refused := expect(t, h.do("POST", deploymentPath("d")+"/validate"+deploymentAPI, templateBody(t, template, nil)), 400, "InvalidTemplateDeployment")
	if !strings.Contains(refused.raw, "ParentResourceNotFound") {
		t.Fatalf("validate: %s", refused.raw)
	}
	// A deployment that a stopped simulator left running reads as failed.
	if _, err := h.core.Database().Exec(`UPDATE azure_arm_records SET document=replace(document, '"provisioningState":"Failed"', '"provisioningState":"Running"') WHERE kind='deployment'`); err != nil {
		t.Fatal(err)
	}
	if got := h.do("GET", deploymentPath("d")+deploymentAPI, nil); get(got.body, "properties.provisioningState") != "Failed" {
		t.Fatalf("interrupted: %s", got.raw)
	}
}

// sharedValue is a short expression whose value would take terabytes to write.
const sharedValue = `[reduce(range(0, 40), 'x', lambda('a', 'b', createArray(lambdaVariables('a'), lambdaVariables('a'))))]`

func TestTemplateRefusals(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	for name, c := range map[string]struct{ template, code, text string }{
		"unknown type":      {small(`{"type":"Microsoft.Storage/tables","apiVersion":"2026-09-01","name":"a"}`, ""), "InvalidTemplateDeployment", "'tables' could not be found"},
		"read-only type":    {small(`{"type":"Microsoft.Network/loadBalancers/probes","apiVersion":"2026-03-01","name":"a/b"}`, ""), "InvalidTemplateDeployment", "no operation that creates"},
		"official name":     {small(`{"type":"Microsoft.Storage/storageAccounts/blobServices/containers","apiVersion":"2026-09-01","name":"account1/other/box"}`, ""), "InvalidTemplateDeployment", "segment 2 must be 'default'"},
		"copy":              {small(identityResource("id-a", `,"copy":[{"name":"c","count":2}]`), ""), "InvalidTemplate", "must be an object"},
		"copy mode":         {small(identityResource("[concat('id-', copyIndex())]", `,"copy":{"name":"c","count":2,"mode":"seriall"}`), ""), "InvalidTemplate", "serial or parallel"},
		"batch size":        {small(identityResource("[concat('id-', copyIndex())]", `,"copy":{"name":"c","count":2,"mode":"serial","batchSize":"1"}`), ""), "InvalidTemplate", "must be an integer"},
		"existing":          {small(identityResource("id-a", `,"existing":true`), ""), "InvalidTemplate", "languageVersion 2.0"},
		"scope":             {small(identityResource("id-a", "")+","+identityResource("id-b", `,"scope":"id-a"`), ""), "InvalidTemplate", "member scope"},
		"deep output":       {small("", `,"outputs":{"o":{"type":"array","value":"[reduce(range(0, 100), createArray(), lambda('a', 'b', createArray(lambdaVariables('a'))))]"}}`), "InvalidTemplate", "more than 64 levels"},
		"nested":            {small(`{"type":"Microsoft.Resources/deployments","apiVersion":"2026-06-01","name":"a"}`, ""), "InvalidTemplateDeployment", "deployments"},
		"api-version":       {small(`{"type":"Microsoft.Network/virtualNetworks","apiVersion":"2020-01-01","name":"a"}`, ""), "InvalidTemplateDeployment", "NoRegisteredProviderFound"},
		"segments":          {small(`{"type":"Microsoft.Network/virtualNetworks/subnets","apiVersion":"2026-03-01","name":"a"}`, ""), "InvalidTemplate", "incorrect segment lengths"},
		"twice":             {small(identityResource("id-a", "")+","+identityResource("ID-A", ""), ""), "InvalidTemplate", "defined multiple times"},
		"circular":          {small(identityResource("id-a", `,"dependsOn":["id-b"]`)+","+identityResource("id-b", `,"dependsOn":["id-a"]`), ""), "InvalidTemplate", "Circular dependency"},
		"dependency":        {small(identityResource("id-a", `,"dependsOn":["id-b"]`), ""), "InvalidTemplate", "is not defined in the template"},
		"count":             {small(identityResource("[concat('id-', copyIndex())]", `,"copy":{"name":"c","count":801}`), ""), "InvalidTemplate", "from 0 to 800"},
		"resources":         {small(identityResource("[concat('id-', copyIndex())]", `,"copy":{"name":"c","count":101}`), ""), "InvalidTemplate", "more than the 100 resources"},
		"variable cycle":    {small(identityResource("[variables('a')]", ""), `,"variables":{"a":"[variables('b')]","b":"[variables('a')]"}`), "InvalidTemplate", "refers to itself"},
		"parameter":         {small("", `,"parameters":{"a":{"type":"string"}}`), "InvalidTemplate", "is not provided"},
		"allowed value":     {small("", `,"parameters":{"a":{"type":"string","allowedValues":["x"],"defaultValue":"y"}}`), "InvalidTemplate", "allowed value"},
		"reference":         {small(identityResource("[reference('b').x]", ""), ""), "InvalidTemplate", "not expected at this location"},
		"list keys":         {small(identityResource("id-a", `,"tags":{"k":"[listKeys('a', '2024-11-30').x]"}`), ""), "InvalidTemplate", "keys or secrets"},
		"unknown function":  {small(identityResource("id-a", `,"tags":{"k":"[nothing('a')]"}`), ""), "InvalidTemplate", "'nothing' is not valid"},
		"reference in tags": {small(identityResource("id-a", `,"tags":{"k":"[reference('id-a').x]"}`), ""), "InvalidTemplate", "not expected at this location"},
		"same name":         {small("", `,"variables":{"a":1,"A":2}`), "InvalidTemplate", "in different case"},
		"long name":         {small(identityResource("ok-name", "")+","+identityResource("[padLeft('a', 24000)]", ""), ""), "InvalidTemplate", "1 to 1024 characters"},
		"bad name":          {small(identityResource("ok-name", "")+","+identityResource("bad!name", ""), ""), "InvalidTemplateDeployment", "InvalidResourceName"},
		"static output":     {small(identityResource("ok-name", ""), `,"outputs":{"o":{"type":"string","value":"[string(range(0, 10000))]"},"p":{"type":"int","value":"[length(map(range(0, 10000), lambda('i', map(range(0, 100), lambda('j', 1)))))]"}}`), "InvalidTemplate", "more evaluation steps"},
		"deferred text":     {small(`{"type":"Microsoft.OperationalInsights/workspaces","apiVersion":"2025-07-01","name":"[concat('work-', copyIndex())]","location":"eastus","copy":{"name":"c","count":10},"properties":{"features":{"copy":[{"name":"list","count":100,"input":"[coalesce(reference('net').x, '`+strings.Repeat("<", 24000)+`')]"}]}}},{"type":"Microsoft.Network/virtualNetworks","apiVersion":"2026-03-01","name":"net","location":"eastus"}`, ""), "InvalidTemplate", "more text"},
		"shared value":      {small("", `,"parameters":{"a":{"type":"array","defaultValue":"`+sharedValue+`"}}`), "InvalidTemplate", "evaluation steps"},
		"dependencies":      {small(identityResource("[concat('id-', copyIndex())]", `,"copy":{"name":"c","count":100},"dependsOn":"[variables('d')]"`), `,"variables":{"d":"[map(range(0, 10000), lambda('i', 'id-0'))]"}`), "InvalidTemplate", "evaluation steps"},
		"resource IDs":      {small("", `,"variables":{"big":"[join(map(range(0,40), lambda('i', padLeft('a',24000))), '')]"},"outputs":{"o":{"type":"int","value":"[length(map(range(0,10000), lambda('i', resourceId('A/b', variables('big')))))]"}}`), "InvalidTemplate", "more text"},
		"late name":         {small(identityResource("ok-name", "")+`,{"type":"Microsoft.EventHub/namespaces","apiVersion":"2026-01-01","name":"events-sb"}`, ""), "InvalidTemplateDeployment", "InvalidResourceName"},
		"late short name":   {small(identityResource("ok-name", "")+`,{"type":"Microsoft.KeyVault/vaults","apiVersion":"2026-05-15","name":"kv"}`, ""), "InvalidTemplateDeployment", "InvalidResourceName"},
		"new guid":          {small(identityResource("[newGuid()]", ""), ""), "InvalidTemplate", "only allowed in the default value"},
	} {
		got := h.do("PUT", deploymentPath("d")+deploymentAPI, templateBody(t, c.template, nil))
		if got.status != 400 || got.code() != c.code || !strings.Contains(got.raw, c.text) {
			t.Errorf("%s: %d %s", name, got.status, got.raw)
		}
	}
	complete := templateBody(t, small("", ""), nil)
	complete["properties"].(map[string]any)["mode"] = "Complete"
	expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, complete), 400, "InvalidRequestContent")
	expect(t, h.call("other", "PUT", deploymentPath("d")+deploymentAPI, templateBody(t, small("", ""), nil)), 403, "AuthorizationFailed")
	expect(t, h.do("GET", deploymentPath("d")+deploymentAPI, nil), 404, "DeploymentNotFound")
	if list := h.do("GET", rg+"/providers/Microsoft.ManagedIdentity/userAssignedIdentities"+v("2024-11-30"), nil).body["value"].([]any); len(list) != 0 {
		t.Fatal("a refused template must write nothing")
	}
}

// A template writes an element of a load balancer and reads it like a resource.
func TestTemplateDeploysElements(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	template := small(`{"type":"Microsoft.Network/loadBalancers","apiVersion":"2026-03-01","name":"lb","location":"eastus","sku":{"name":"Standard"},"properties":{}},
 {"type":"Microsoft.Network/loadBalancers/backendAddressPools","apiVersion":"2026-03-01","name":"lb/pool","dependsOn":["lb"],"properties":{}}`,
		`,"outputs":{"pool":{"type":"string","value":"[reference('lb/pool', '2026-03-01', 'Full').resourceId]"},"state":{"type":"string","value":"[reference('lb/pool').provisioningState]"}}`)
	body := templateBody(t, template, nil)
	pool := rg + "/providers/Microsoft.Network/loadBalancers/lb/backendAddressPools/pool"
	preview := expect(t, h.do("POST", deploymentPath("d")+"/whatIf"+deploymentAPI, body), 200, "")
	if strings.Count(preview.raw, `"changeType":"Create"`) != 2 {
		t.Fatal(preview.raw)
	}
	expect(t, h.do("GET", pool+netAPI, nil), 404, "")
	made := expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, body), 201, "")
	if id, _ := get(made.body, "properties.outputs.pool.value").(string); !strings.EqualFold(id, strings.TrimPrefix(pool, "/arm")) || get(made.body, "properties.outputs.state.value") != "Succeeded" {
		t.Fatal(made.raw)
	}
	expect(t, h.do("GET", pool+netAPI, nil), 200, "")
	// Writing the balancer again takes its pools away, and the pool comes back as it was.
	if again := expect(t, h.do("POST", deploymentPath("d")+"/whatIf"+deploymentAPI, body), 200, ""); strings.Count(again.raw, `"changeType":"Modify"`) != 1 || strings.Count(again.raw, `"changeType":"NoChange"`) != 1 {
		t.Fatal(again.raw)
	}
}

// A rehearsal reads through its own writes: a resource shows what a later one
// changed in it. What was not there before the deployment is created by it.
func TestRehearsalFollowsTheWrites(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	named := `{"type":"Microsoft.Network/publicIPAddresses","apiVersion":"2026-03-01","name":"ip","location":"eastus","sku":{"name":"Standard"},"dependsOn":["lb/pool"],"properties":{"publicIPAllocationMethod":"Static","dnsSettings":{"domainNameLabel":"[reference('lb').backendAddressPools[0].name]"}}}`
	template := small(`{"type":"Microsoft.Network/loadBalancers","apiVersion":"2026-03-01","name":"lb","location":"eastus","sku":{"name":"Standard"},"properties":{}},
 {"type":"Microsoft.Network/loadBalancers/backendAddressPools","apiVersion":"2026-03-01","name":"lb/pool","dependsOn":["lb"],"properties":{}},`+named, "")
	body := templateBody(t, template, nil)
	expect(t, h.do("POST", deploymentPath("d")+"/validate"+deploymentAPI, body), 200, "")
	if preview := expect(t, h.do("POST", deploymentPath("d")+"/whatIf"+deploymentAPI, body), 200, ""); strings.Count(preview.raw, `"changeType":"Create"`) != 3 {
		t.Fatal(preview.raw)
	}
	if made := expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, body), 201, ""); get(made.body, "properties.provisioningState") != "Succeeded" {
		t.Fatal(made.raw)
	}
	zone := templateBody(t, small(`{"type":"Microsoft.Network/dnsZones","apiVersion":"2018-05-01","name":"contoso.com","location":"global","properties":{}},
 {"type":"Microsoft.Network/dnsZones/SOA","apiVersion":"2018-05-01","name":"contoso.com/@","dependsOn":["contoso.com"],"properties":{"TTL":3600,"SOARecord":{"host":"ns1.tenkacloud.invalid.","email":"azuredns-hostmaster.microsoft.com","serialNumber":1,"refreshTime":3600,"retryTime":300,"expireTime":2419200,"minimumTTL":300}}}`, ""), nil)
	if preview := expect(t, h.do("POST", deploymentPath("z")+"/whatIf"+deploymentAPI, zone), 200, ""); strings.Count(preview.raw, `"changeType":"Create"`) != 2 {
		t.Fatal(preview.raw)
	}
	if made := expect(t, h.do("PUT", deploymentPath("z")+deploymentAPI, zone), 201, ""); get(made.body, "properties.provisioningState") != "Succeeded" {
		t.Fatal(made.raw)
	}
	if again := expect(t, h.do("POST", deploymentPath("z")+"/whatIf"+deploymentAPI, zone), 200, ""); strings.Count(again.raw, `"changeType":"NoChange"`) != 2 {
		t.Fatal(again.raw)
	}
}

// A rehearsal ends at its time limit with a normal refusal.
func TestRehearsalEnds(t *testing.T) {
	d := &deployment{ctx: t.Context(), order: []int{0}, resources: []*planned{{}}, until: time.Now().Add(-time.Second), name: "d"}
	h := newHarness(t)
	tx, err := h.core.Database().Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var refused *armError
	if _, err := d.run(tx); !errors.As(err, &refused) || refused.status != 400 {
		t.Fatal(err)
	}
}

// A reference by resource ID adds no dependency. Validation sees the same
// resources as the deployment: the earlier ones, and none that come later.
func TestReferenceFollowsTheOrder(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	network := func(name, space string) string {
		return fmt.Sprintf(`{"type":"Microsoft.Network/virtualNetworks","apiVersion":"2026-03-01","name":%q,"location":"eastus","properties":{"addressSpace":{"addressPrefixes":[%q]}}}`, name, space)
	}
	after := func(name string) string {
		return "[reference(resourceId('Microsoft.Network/virtualNetworks', '" + name + "'), '2026-03-01').addressSpace.addressPrefixes[0]]"
	}
	early := templateBody(t, small(network("net-a", after("net-b"))+","+network("net-b", "10.1.0.0/16"), ""), nil)
	if got := expect(t, h.do("POST", deploymentPath("d")+"/validate"+deploymentAPI, early), 400, "InvalidTemplateDeployment"); !strings.Contains(got.raw, "ResourceNotFound") {
		t.Fatalf("validate: %s", got.raw)
	}
	if got := expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, early), 201, ""); !strings.Contains(got.raw, "ResourceNotFound") {
		t.Fatalf("deployment: %s", got.raw)
	}
	chain := templateBody(t, small(network("net-c", after("net-b"))+","+network("net-d", after("net-c"))+","+network("net-e", after("net-d")), ""), nil)
	expect(t, h.do("POST", deploymentPath("d")+"/validate"+deploymentAPI, chain), 200, "")
	if got := expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, chain), 201, ""); get(got.body, "properties.provisioningState") != "Succeeded" {
		t.Fatalf("chain: %s", got.raw)
	}
	// reference() pays for each call and for the state it reads.
	tags := `,"tags":"[toObject(range(0, 50), lambda('i', padLeft(string(lambdaVariables('i')), 500, 'n')), lambda('i', padLeft('a', 256)))]"`
	tagged := strings.Replace(small(identityResource("[concat('id-', copyIndex())]", tags+`,"copy":{"name":"all","count":30}`), `,"outputs":{"o":{"type":"int","value":"[length(references('ids', 'Full'))]"}}`), `"resources":[`, `"languageVersion":"2.0","resources":{"ids":`, 1)
	tagged = strings.Replace(tagged, `}],"outputs"`, `}},"outputs"`, 1)
	for text, template := range map[string]string{
		"evaluation steps": small("", `,"outputs":{"o":{"type":"int","value":"[length(map(range(0,10000), lambda('i', reference(resourceId('Microsoft.Network/virtualNetworks', 'net-b'), '2026-03-01'))))]"}}`),
		"more text":        tagged,
	} {
		got := expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, templateBody(t, template, nil)), 201, "")
		if !strings.Contains(got.raw, "DeploymentOutputEvaluationFailed") || !strings.Contains(got.raw, text) {
			t.Errorf("%s: %.600s", text, got.raw)
		}
	}
}

// Old deployments make room for new ones, so history never blocks a write.
func TestDeploymentHistoryIsBounded(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	filler := strings.Repeat("x", 30000)
	metadata := `,"metadata":{"a":"` + filler + `","b":"` + filler + `"}`
	for i := 0; i < maxDeploymentsKept+5; i++ {
		expect(t, h.do("PUT", deploymentPath(fmt.Sprint("d", i))+deploymentAPI, templateBody(t, small("", metadata), nil)), 201, "")
	}
	expect(t, h.do("GET", deploymentPath("d4")+deploymentAPI, nil), 404, "DeploymentNotFound")
	expect(t, h.do("GET", deploymentPath("d5")+deploymentAPI, nil), 200, "")
	page := expect(t, h.do("GET", rg+"/providers/Microsoft.Resources/deployments"+deploymentAPI+"&$top=20&$filter=provisioningState%20eq%20%27Succeeded%27", nil), 200, "")
	if len(page.body["value"].([]any)) != 20 || !strings.Contains(page.raw, "filter=") {
		t.Fatalf("page: %v", page.body["nextLink"])
	}
	saveBig := func(i int) error {
		tx, err := h.core.Database().Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := deploymentTemplates.save(tx, fmt.Sprint("big", i), fmt.Sprint("scope", i), map[string]any{"x": strings.Repeat("y", 900<<10)}); err != nil {
			return err
		}
		return tx.Commit()
	}
	for i := 0; i < 12; i++ {
		if err := saveBig(i); err != nil {
			t.Fatal(err)
		}
	}
	var total int
	if err := h.core.Database().QueryRow("SELECT sum(length(document)) FROM azure_arm_records").Scan(&total); err != nil || total > maxHistoryBytes {
		t.Fatalf("history holds %d bytes: %v", total, err)
	}
}

// Errors and records name the member that a secure value broke, not the value.
func TestSecureValuesStayOutOfErrors(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	vault := `{"type":"Microsoft.KeyVault/vaults","apiVersion":"2026-05-15","name":"kv-secure","location":"eastus","properties":{"tenantId":"[subscription().tenantId]","accessPolicies":[],"sku":{"family":"A","name":"[parameters('pw')]"}}}`
	for name, template := range map[string]string{
		"provider":  small(vault, `,"parameters":{"pw":{"type":"securestring"}}`),
		"parameter": small("", `,"parameters":{"pw":{"type":"securestring","allowedValues":["another"]}}`),
		"property":  small("", `,"parameters":{"pw":{"type":"securestring"}},"variables":{"o":{"a":1}},"outputs":{"o":{"type":"int","value":"[variables('o')[parameters('pw')]]"}}`),
		"function":  small("", `,"parameters":{"pw":{"type":"securestring"}},"outputs":{"o":{"type":"string","value":"[dateTimeAdd(parameters('pw'), 'P1D')]"}}`),
	} {
		body := templateBody(t, template, map[string]any{"pw": "hunter2"})
		answers := h.do("PUT", deploymentPath("d")+deploymentAPI, body).raw
		for _, action := range []string{"/validate", "/whatIf"} {
			refused := h.do("POST", deploymentPath("d")+action+deploymentAPI, body)
			if refused.status != 400 {
				t.Errorf("%s%s: %d %s", name, action, refused.status, refused.raw)
			}
			answers += refused.raw
		}
		for _, path := range []string{deploymentPath("d"), rg + "/deployments/d/operations"} {
			answers += h.do("GET", path+deploymentAPI, nil).raw
		}
		if strings.Contains(answers, "hunter2") {
			t.Errorf("%s: %s", name, answers)
		}
	}
	var stored int
	if err := h.core.Database().QueryRow("SELECT count(*) FROM azure_arm_records WHERE document LIKE '%hunter2%'").Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("stored secure values: %d %v", stored, err)
	}
}

// Every change below a long name repeats that name in its path, so the answer
// of what-if would be the product of both.
func TestWhatIfBoundsLongPaths(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	template := func(value int) map[string]any {
		members := []string{}
		for i := 0; i < 1000; i++ {
			members = append(members, fmt.Sprintf(`"m%d":%d`, i, value))
		}
		features := `{"` + strings.Repeat("n", 20000) + `":{` + strings.Join(members, ",") + `},"plain":{"a":` + fmt.Sprint(value) + `}}`
		return templateBody(t, small(`{"type":"Microsoft.OperationalInsights/workspaces","apiVersion":"2025-07-01","name":"work","location":"eastus","properties":{"sku":{"name":"PerGB2018"},"features":`+features+`}}`, ""), nil)
	}
	expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, template(1)), 201, "")
	got := expect(t, h.do("POST", deploymentPath("d")+"/whatIf"+deploymentAPI, template(2)), 200, "")
	if len(got.raw) > 1<<20 || !strings.Contains(got.raw, `"propertyChangeType":"Modify"`) {
		t.Fatalf("%d bytes: %.300s", len(got.raw), got.raw)
	}
}
