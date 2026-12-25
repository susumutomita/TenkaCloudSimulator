package arm

import (
	"fmt"
	"strings"
	"testing"
)

const (
	logsAPI = "?api-version=2025-07-01"
	ruleAPI = "?api-version=2023-03-11"
)

func columnList(pairs ...string) []any {
	out := []any{}
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, column(pairs[i], pairs[i+1]))
	}
	return out
}

func tableBody(extra map[string]any, pairs ...string) map[string]any {
	p := map[string]any{"schema": map[string]any{"name": "App_CL", "columns": columnList(pairs...)}}
	for k, v := range extra {
		p[k] = v
	}
	return map[string]any{"properties": p}
}

func TestLogTables(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	workspace := rg + "/providers/Microsoft.OperationalInsights/workspaces/logs-one"
	expect(t, h.do("PUT", workspace+logsAPI, map[string]any{"location": "eastus"}), 201, "")
	table := workspace + "/tables/App_CL" + logsAPI
	basic := []string{"TimeGenerated", "dateTime", "Message", "string"}
	many := append([]string{}, basic...)
	for i := range maxColumns {
		many = append(many, fmt.Sprint("C", i), "int")
	}
	runCases(t, h, []hookCase{
		{"built-in name", "", workspace + "/tables/Heartbeat" + logsAPI, tableBody(nil, basic...), 400, "InvalidResourceName"},
		{"other name in the schema", "", workspace + "/tables/Other_CL" + logsAPI, tableBody(nil, basic...), 400, "InvalidRequestContent"},
		{"no schema", "", table, map[string]any{"properties": map[string]any{}}, 400, "InvalidRequestContent"},
		{"no time", "", table, tableBody(nil, "Message", "string"), 400, "InvalidRequestContent"},
		{"time of another type", "", table, tableBody(nil, "TimeGenerated", "string"), 400, "InvalidRequestContent"},
		{"system column", "", table, tableBody(nil, append(basic, "tenantid", "string")...), 400, "InvalidRequestContent"},
		{"column name", "", table, tableBody(nil, append(basic, "a-b", "string")...), 400, "InvalidRequestContent"},
		{"column twice", "", table, tableBody(nil, append(basic, "message", "string")...), 400, "InvalidRequestContent"},
		{"too many columns", "", table, tableBody(nil, many...), 400, "InvalidRequestContent"},
		{"plan", "", table, tableBody(map[string]any{"plan": "Basic"}, basic...), 400, "InvalidRequestContent"},
		{"retention", "", table, tableBody(map[string]any{"retentionInDays": 3}, basic...), 400, "InvalidRequestContent"},
		{"long retention", "", table, tableBody(map[string]any{"retentionInDays": 731}, basic...), 400, ""},
		{"long-term retention", "", table, tableBody(map[string]any{"totalRetentionInDays": 90}, basic...), 400, "InvalidRequestContent"},
		{"search job", "", table, tableBody(map[string]any{"searchResults": map[string]any{"query": "x"}}, basic...), 400, ""},
		{"table", "", table, tableBody(nil, basic...), 200, ""},
		{"type change", "", table, tableBody(nil, "TimeGenerated", "dateTime", "Message", "int"), 400, "InvalidRequestContent"},
	})
	days := func(want ...any) {
		t.Helper()
		got := expect(t, h.do("GET", table, nil), 200, "").body
		if get(got, "properties.retentionInDays") != want[0] || get(got, "properties.retentionInDaysAsDefault") != want[1] || get(got, "properties.totalRetentionInDays") != want[0] {
			t.Fatalf("retention %v, want %v", got, want)
		}
	}
	retention := func(path string, days int) {
		t.Helper()
		expect(t, h.do("PATCH", path, map[string]any{"properties": map[string]any{"retentionInDays": days}}), 200, "")
	}
	// A table follows its workspace until it has a retention of its own.
	days(float64(30), true)
	retention(workspace+logsAPI, 60)
	days(float64(60), true)
	retention(table, 7)
	days(float64(7), false)
	retention(workspace+logsAPI, 90)
	days(float64(7), false)
	expect(t, h.do("PATCH", table, tableBody(nil, append(basic, "Level", "int")...)), 200, "")
	days(float64(7), false)
	expect(t, h.do("PATCH", table, map[string]any{"properties": map[string]any{"retentionInDays": -1, "totalRetentionInDays": -1}}), 200, "")
	days(float64(90), true)
	retention(table, 8)
	expect(t, h.do("PUT", table, tableBody(nil, basic...)), 200, "")
	days(float64(90), true)
}

func TestDataCollectionRules(t *testing.T) {
	h := newHarness(t)
	h.group("rg1")
	workspaces := rg + "/providers/Microsoft.OperationalInsights/workspaces/"
	for name, location := range map[string]string{"logs-one": "eastus", "logs-far": "westeurope"} {
		expect(t, h.do("PUT", workspaces+name+logsAPI, map[string]any{"location": location}), 201, "")
		expect(t, h.do("PUT", workspaces+name+"/tables/App_CL"+logsAPI, tableBody(nil, "TimeGenerated", "dateTime", "Message", "string", "Code", "int", "Ref", "guid")), 200, "")
	}
	path := rg + "/providers/Microsoft.Insights/dataCollectionRules/rule-one" + ruleAPI
	rule := func(change func(p, flow map[string]any)) map[string]any {
		flow := map[string]any{"streams": []any{"Custom-Raw"}, "destinations": []any{"la"}, "outputStream": "Custom-App_CL", "transformKql": "source | extend TimeGenerated=now(), Code=toint(Level) | project-away Level"}
		p := map[string]any{
			"streamDeclarations": map[string]any{"Custom-Raw": map[string]any{"columns": columnList("Message", "string", "Level", "string", "Ref", "string")}},
			"destinations":       map[string]any{"logAnalytics": []any{map[string]any{"name": "la", "workspaceResourceId": workspaces + "logs-one"}}},
			"dataFlows":          []any{flow},
		}
		if change != nil {
			change(p, flow)
		}
		return map[string]any{"location": "eastus", "kind": "Direct", "properties": p}
	}
	destination := func(id string) func(p, flow map[string]any) {
		return func(p, _ map[string]any) {
			p["destinations"] = map[string]any{"logAnalytics": []any{map[string]any{"name": "la", "workspaceResourceId": id}}}
		}
	}
	member := func(name string, value any) func(p, flow map[string]any) {
		return func(p, _ map[string]any) { p[name] = value }
	}
	flow := func(name string, value any) func(p, flow map[string]any) {
		return func(_, flow map[string]any) { flow[name] = value }
	}
	agent := rule(nil)
	agent["kind"] = "Linux"
	cases := []hookCase{{"agent rule", "", path, agent, 400, "InvalidRequestContent"}}
	for name, change := range map[string]func(p, flow map[string]any){
		"unknown workspace":     destination(workspaces + "none"),
		"far workspace":         destination(workspaces + "logs-far"),
		"other resource":        destination(rg),
		"other destination":     member("destinations", map[string]any{"azureMonitorMetrics": map[string]any{"name": "m"}}),
		"data source":           member("dataSources", map[string]any{"syslog": []any{}}),
		"endpoint":              member("dataCollectionEndpointId", "x"),
		"no streams":            member("streamDeclarations", map[string]any{}),
		"no flows":              member("dataFlows", []any{}),
		"stream name":           member("streamDeclarations", map[string]any{"Raw": map[string]any{"columns": columnList("Message", "string")}}),
		"undeclared stream":     flow("streams", []any{"Custom-None"}),
		"undeclared target":     flow("destinations", []any{"none"}),
		"built-in table":        flow("outputStream", "Microsoft-Syslog"),
		"unknown table":         flow("outputStream", "Custom-None_CL"),
		"table in other case":   flow("outputStream", "Custom-app_CL"),
		"built-in transform":    flow("builtInTransform", "x"),
		"operator":              flow("transformKql", "source | summarize TimeGenerated=max(now())"),
		"unknown column":        flow("transformKql", "source | where Nothing == 1"),
		"no time":               flow("transformKql", "source | extend Code=toint(Level)"),
		"type of another table": flow("transformKql", "source | extend TimeGenerated=now(), Code=Level"),
		"long transform":        flow("transformKql", "source | extend TimeGenerated=now()"+strings.Repeat(" ", maxTransformation)),
	} {
		cases = append(cases, hookCase{name, "", path, rule(change), 400, ""})
	}
	runCases(t, h, cases)
	made := expect(t, h.do("PUT", path, rule(nil)), 201, "").body
	id, _ := get(made, "properties.immutableId").(string)
	workspace := expect(t, h.do("GET", workspaces+"logs-one"+logsAPI, nil), 200, "").body
	target := get(made, "properties.destinations.logAnalytics").([]any)[0].(map[string]any)
	if !strings.HasPrefix(id, "dcr-") || len(id) != 36 || get(made, "properties.endpoints.logsIngestion") == nil || target["workspaceId"] != get(workspace, "properties.customerId") {
		t.Fatalf("rule %v", made)
	}
	// An update keeps the ID that clients send records to.
	expect(t, h.do("PATCH", path, map[string]any{"tags": map[string]any{"a": "b"}}), 200, "")
	again := expect(t, h.do("PUT", path, rule(flow("transformKql", "source | extend TimeGenerated=now()"))), 200, "").body
	if get(again, "properties.immutableId") != id {
		t.Fatalf("rule %v", again)
	}
}
