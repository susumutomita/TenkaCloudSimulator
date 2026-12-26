package arm

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Every declaration of a template that the language does not allow is refused
// with the reason, before anything is written.
func TestTemplateDeclarationRefusals(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	const head = `{"$schema":"https://schema.management.azure.com/schemas/2019-04-01/deploymentTemplate.json#","contentVersion":"1.0.0.0"`
	const vnet = `"type":"Microsoft.Network/virtualNetworks","apiVersion":"2026-03-01","name":"net","location":"eastus"`
	output := func(kind, expression string) string {
		return small("", `,"outputs":{"o":{"type":"`+kind+`","value":"[`+expression+`]"}}`)
	}
	for _, c := range []struct{ template, text string }{
		{small("", `,"parameter":{}`), "unknown or not supported"},
		{strings.Replace(small("", ""), "deploymentTemplate", "subscriptionDeploymentTemplate2", 1), "$schema"},
		{strings.Replace(small("", ""), "1.0.0.0", "1", 1), "contentVersion"},
		{small("", `,"languageVersion":"3.0"`), "languageVersion '3.0'"},
		{small("", `,"languageVersion":3`), "(not a string)"},
		{small("", `,"variables":[]`), "'variables' must be an object"},
		{small("", `,"functions":{}`), "must be an array"},
		{small("", `,"functions":["a"]`), "must be an object"},
		{small("", `,"functions":[{"namespace":"n","members":1}]`), "'members' must be an object"},
		{small("", `,"functions":[{"namespace":"n","members":{"f":{"output":1}}}]`), "'output' must be an object"},
		{small("", `,"functions":[{"members":{"f":{"output":{"type":"int","value":1}}}}]`), "needs a namespace"},
		{small("", `,"functions":[{"namespace":"n","members":{"f":{"parameters":[{"name":"a"}],"output":{"type":"int","value":1}}}}]`), "without a name or type"},
		{small("", `,"variables":{"copy":1}`), "array of loops"},
		{small("", `,"variables":{"copy":[{"count":1,"input":1}]}`), "has no name"},
		{small("", `,"variables":{"a":1,"copy":[{"name":"a","count":1,"input":1}]}`), "defined twice"},
		{small("", `,"parameters":1`), "'parameters' must be an object"},
		{small("", `,"parameters":{"a":1}`), "must be an object"},
		{small("", `,"parameters":{"a":{"type":"int","value":1}}`), "member 'value'"},
		{small("", `,"parameters":{"a":{"type":"number"}}`), "unsupported type 'number'"},
		{small("", `,"parameters":{"a":{"type":"int","defaultValue":"x"}}`), "Expected a value of type 'Int'"},
		{small("", `,"parameters":{"a":{"type":"int","defaultValue":"[variables('v')]"}},"variables":{"v":1}`), "default value of the template parameter 'a'"},
		{small("", `,"parameters":{"a":{"type":"int","defaultValue":4,"maxValue":3}}`), "violates maxValue '3'"},
		{small("", `,"parameters":{"a":{"type":"array","defaultValue":[1],"minLength":2}}`), "violates minLength '2'"},
		{small("", `,"parameters":{"a":{"type":"bool","defaultValue":true,"minLength":2}}`), "invalid minLength"},
		{small("", `,"parameters":{"a":{"type":"array","allowedValues":["x"],"defaultValue":["x","y"]}}`), "allowed value"},
		{small("", `,"outputs":1`), "'outputs' must be an object"},
		{small("", `,"outputs":{"o":{"type":"text","value":1}}`), "needs a supported type"},
		{small("", `,"outputs":{"o":{"type":"int","value":1,"other":2}}`), "unknown or not supported"},
		{small("", `,"outputs":{"o":{"type":"int","value":"a"}}`), "is not valid"},
		{small("", `,"outputs":{"o":{"type":"array","copy":{"count":-1,"input":1}}}`), "from 0 to 800"},
		{small("", `,"outputs":{"o":{"type":"array","copy":{"count":"[nothing()]","input":1}}}`), "'nothing' is not valid"},
		{head + `}`, "'resources' is required"},
		{head + `,"resources":{"a":{}}}`, "need languageVersion 2.0"},
		{small(`"a"`, ""), "must be an object"},
		{small(`{`+vnet+`,"color":"red"}`, ""), "could not find member 'color'"},
		{small(`{`+vnet+`,"copy":{"count":2}}`, ""), "loop has no name"},
		{small(`{`+vnet+`,"copy":{"name":"c","count":2,"mode":"serial","batchSize":3}}`, ""), "from 1 to its count"},
		{small(`{"name":"net","apiVersion":"2026-03-01"}`, ""), "literal type and apiVersion"},
		{small(`{`+vnet+`,"condition":"yes"}`, ""), "must be a boolean"},
		{small(`{`+vnet+`,"resources":1}`, ""), "must be an array"},
		{small(`{`+vnet+`,"resources":["a"]}`, ""), "must be an object"},
		{small(`{`+vnet+`,"resources":[{"type":"subnets","apiVersion":"2026-03-01","name":"a","copy":{"name":"c","count":2}}]}`, ""), "not supported for a child resource"},
		{small(`{`+vnet+`,"dependsOn":{"a":1}}`, ""), "must be an array"},
		{small(`{`+vnet+`,"dependsOn":[1]}`, ""), "is not defined in the template"},
		{small(`{`+vnet+`,"dependsOn":["[nothing()]"]}`, ""), "'nothing' is not valid"},
		{small(`{`+vnet+`,"tags":{"[createArray()]":"a"}}`, ""), "must evaluate to a string"},
		{small(`{`+vnet+`,"tags":{"copy":[{"count":1,"input":1}]}}`, ""), "has no name"},
		{small(`{`+strings.Replace(vnet, "Microsoft.Network", "Contoso.Network", 1)+`}`, ""), "InvalidResourceNamespace"},
		{output("string", "parameters('none')"), "template parameter 'none' is not found"},
		{output("string", "parameters(1)"), "must be a string"},
		{output("string", "variables('none')"), "template variable 'none' is not found"},
		{output("int", "copyIndex(1, 2)"), "a loop name and an offset"},
		{output("int", "copyIndex(-1)"), "non-negative integer"},
		{output("int", "copyIndex()"), "not expected at this location"},
		{output("string", "utcNow()"), "only allowed in the default value"},
		{output("string", "resourceId('A/b/c', 'd')"), "requires '2' resource name"},
		{output("string", "resourceId('A/b', 1)"), "resource name must be a string"},
		{output("string", "resourceId(1, 'A/b', 'c')"), "resource group name must be a string"},
		{output("string", "resourceId(1, 'g', 'A/b', 'c')"), "subscription ID must be a string"},
		{output("array", "references('a')"), "needs languageVersion 2.0"},
		{output("array", "references(1)"), "must be a string"},
		{output("object", "reference(1)"), "must be a string"},
		{small("", `,"functions":[{"namespace":"n","members":{"f":{"parameters":[{"name":"a","type":"int"}],"output":{"type":"int","value":"a"}}}}],"outputs":{"o":{"type":"int","value":"[n.f('a')]"}}`), "must be of type 'Int'"},
		{small("", `,"functions":[{"namespace":"n","members":{"f":{"output":{"type":"int","value":"a"}}}}],"outputs":{"o":{"type":"int","value":"[n.f()]"}}`), "must return a value of type 'Int'"},
	} {
		got := h.do("POST", deploymentPath("d")+"/validate"+deploymentAPI, templateBody(t, c.template, nil))
		if got.status != 400 || !strings.Contains(got.raw, c.text) {
			t.Errorf("%s\nis %d %s\nwithout %q", c.template, got.status, got.raw, c.text)
		}
	}
	for _, supplied := range []string{`{"b":{"value":1}}`, `{"a":{"value":"x"}}`} {
		body := templateBody(t, small("", `,"parameters":{"a":{"type":"int"}}`), nil)
		var given map[string]any
		if err := json.Unmarshal([]byte(supplied), &given); err != nil {
			t.Fatal(err)
		}
		body["properties"].(map[string]any)["parameters"] = given
		expect(t, h.do("POST", deploymentPath("d")+"/validate"+deploymentAPI, body), 400, "InvalidTemplate")
	}
}

// A reference that is wrong only while the deployment runs makes it fail, and
// what it does not depend on is deployed.
func TestTemplateReferences(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	const vnet = `{"type":"Microsoft.Network/virtualNetworks","apiVersion":"2026-03-01","name":"net","location":"eastus","tags":{"team":"a"},"properties":{"addressSpace":{"addressPrefixes":["10.0.0.0/16"]}}}`
	outputs := func(kind, expression string) map[string]any {
		return templateBody(t, small(vnet, `,"outputs":{"o":{"type":"`+kind+`","value":"[`+expression+`]"}}`), nil)
	}
	for expression, text := range map[string]string{
		"reference('other')":                        "not defined in the template",
		"reference('net', 1)":                       "api-version must be a string",
		"reference('net', '2026-03-01', 'All')":     "must be 'Full'",
		"reference('net', '2020-01-01')":            "NoRegisteredProviderFound",
		"reference('/subscriptions/x')":             "needs an api-version",
		"reference('/subscriptions/x', '2020-1-1')": "was not found in this subscription",
		"reference(resourceId('Microsoft.Network/virtualNetworks', 'none'), '2026-03-01')": "ResourceNotFound",
	} {
		got := h.do("PUT", deploymentPath("d")+deploymentAPI, outputs("object", expression))
		if !strings.Contains(got.raw, text) || get(got.body, "properties.provisioningState") == "Succeeded" {
			t.Errorf("%s: %d %s", expression, got.status, got.raw)
		}
	}
	got := expect(t, h.do("PUT", deploymentPath("full")+deploymentAPI, outputs("object", "reference('net', '2026-03-01', 'Full').tags")), 201, "")
	if get(got.body, "properties.outputs.o.value.team") != "a" {
		t.Fatal(got.raw)
	}

	symbolic := strings.Replace(small("", `,"languageVersion":"2.0","outputs":{"o":{"type":"array","value":"[map(references('nets', 'Full'), lambda('n', lambdaVariables('n').location))]"}}`),
		`"resources":[]`, `"resources":{"nets":{"copy":{"name":"nets","count":2},"type":"Microsoft.Network/virtualNetworks","apiVersion":"2026-03-01","name":"[concat('net', copyIndex(1))]","location":"eastus","properties":{"addressSpace":{"addressPrefixes":["10.0.0.0/16"]}}}}`, 1)
	got = expect(t, h.do("PUT", deploymentPath("symbolic")+deploymentAPI, templateBody(t, symbolic, nil)), 201, "")
	if value := get(got.body, "properties.outputs.o.value"); !reflect.DeepEqual(value, []any{"eastus", "eastus"}) {
		t.Fatal(got.raw)
	}
}

// The functions about the deployment and its scopes.
func TestTemplateScopeFunctions(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	subscription := strings.Split(rg, "/")[2]
	values := map[string]string{
		"deployment().name":                                                        "d",
		"deployment().properties.parameters.when.value":                            "2026",
		"environment().name":                                                       "AzureCloud",
		"subscription().subscriptionId":                                            subscription,
		"resourceId('g', 'A/b', 'c')":                                              "/subscriptions/" + subscription + "/resourceGroups/g/providers/A/b/c",
		"resourceId('s', 'g', 'A/b/d', 'c', 'e')":                                  "/subscriptions/s/resourceGroups/g/providers/A/b/c/d/e",
		"subscriptionResourceId('A/b', 'c')":                                       "/subscriptions/" + subscription + "/providers/A/b/c",
		"subscriptionResourceId('s', 'A/b', 'c')":                                  "/subscriptions/s/providers/A/b/c",
		"tenantResourceId('A/b', 'c')":                                             "/providers/A/b/c",
		"extensionResourceId('/subscriptions/s/', 'A/b', 'c')":                     "/subscriptions/s/providers/A/b/c",
		"if(empty(parameters('none')), 'nothing', 'something')":                    "nothing",
		"if(equals(length(parameters('id')), 36), parameters('list')[1], 'short')": "b",
	}
	declared := []string{}
	names := map[string]string{}
	for expression := range values {
		name := "o" + string(rune('a'+len(declared)))
		names[name] = expression
		declared = append(declared, `"`+name+`":{"type":"string","value":"[`+expression+`]"}`)
	}
	template := small("", `,"parameters":{"when":{"type":"string","defaultValue":"[utcNow('yyyy')]"},"stamp":{"type":"string","defaultValue":"[utcNow()]"},"id":{"type":"string","defaultValue":"[newGuid()]"},"none":{"type":"string","nullable":true},"list":{"type":"array","allowedValues":["a","b"],"defaultValue":["a","b"],"minLength":1}},"outputs":{`+strings.Join(declared, ",")+`}`)
	got := expect(t, h.do("PUT", deploymentPath("d")+deploymentAPI, templateBody(t, template, nil)), 201, "")
	for name, expression := range names {
		value, _ := get(got.body, "properties.outputs."+name+".value").(string)
		if value != values[expression] {
			t.Errorf("%s is %q, want %q", expression, value, values[expression])
		}
	}
}
