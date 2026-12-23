package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// reEnv is a harness with the services whose rows the tests index.
type reEnv struct {
	*harness
	explorerView string
}

func newREEnv(t *testing.T) *reEnv {
	t.Helper()
	return &reEnv{harness: newHarness(t, resourceExplorer, codeConnections, incidentManager)}
}

// in sends one REST-JSON request signed for the given Region.
func (h *harness) in(region, model, method, path string, input any) reply {
	h.t.Helper()
	b := h.binding(model)
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *harness) explorer(region, op string, input any) reply {
	h.t.Helper()
	return h.in(region, "resource-explorer-2", "POST", "/"+op, input)
}

func (h *harness) connection(region, name string, tags map[string]any) string {
	h.t.Helper()
	list := []any{}
	for key, value := range tags {
		list = append(list, map[string]any{"Key": key, "Value": value})
	}
	b := h.binding("codeconnections")
	data, _ := json.Marshal(map[string]any{"ConnectionName": name, "ProviderType": "GitHub", "Tags": list})
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+".CreateConnection")
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	r := h.do(req)
	expect(h.t, r, 200, "")
	return str(r.body["ConnectionArn"])
}

func (h *harness) plan(name string, tags map[string]any) string {
	h.t.Helper()
	input := map[string]any{"name": name, "incidentTemplate": map[string]any{"title": "t", "impact": 2}}
	if tags != nil {
		input["tags"] = tags
	}
	r := h.in("us-east-1", "ssm-incidents", "POST", "/createResponsePlan", input)
	expect(h.t, r, 201, "")
	return str(r.body["arn"])
}

// indexAndView creates a local index and a view with the given filter in a Region.
func (h *harness) indexAndView(region, name, filter string, properties ...string) (indexArn, viewArn string) {
	h.t.Helper()
	index := h.explorer(region, "CreateIndex", nil)
	expect(h.t, index, 200, "")
	input := map[string]any{"ViewName": name}
	if filter != "" {
		input["Filters"] = map[string]any{"FilterString": filter}
	}
	included := []any{}
	for _, p := range properties {
		included = append(included, map[string]any{"Name": p})
	}
	input["IncludedProperties"] = included
	view := h.explorer(region, "CreateView", input)
	expect(h.t, view, 200, "")
	return str(index.body["Arn"]), str(view.body["View"].(map[string]any)["ViewArn"])
}

func arns(t *testing.T, r reply) []string {
	t.Helper()
	expect(t, r, 200, "")
	out := []string{}
	for _, item := range r.body["Resources"].([]any) {
		out = append(out, str(item.(map[string]any)["Arn"]))
	}
	return out
}

func hasARN(list []string, fragment string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.Contains(s, fragment) })
}

func TestResourceExplorerSearchReadsTheLiveInventory(t *testing.T) {
	h := newREEnv(t)
	_, view := h.indexAndView("us-east-1", "all", "", "tags")
	conn := h.connection("us-east-1", "prod-link", map[string]any{"env": "prod", "team": "a"})
	h.connection("us-east-1", "dev-link", map[string]any{"env": "dev"})
	h.connection("us-east-1", "bare-link", nil)
	plan := h.plan("sev2", map[string]any{"env": "prod"})

	search := func(query string) []string {
		t.Helper()
		return arns(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": query, "ViewArn": view}))
	}
	all := search("")
	if len(all) != 6 || !hasARN(all, ":index/") || !hasARN(all, ":view/all/") || !slices.Contains(all, conn) || !slices.Contains(all, plan) {
		t.Fatalf("whole inventory: %v", all)
	}
	for query, want := range map[string]int{
		"service:codeconnections":                       3,
		"-service:codeconnections":                      3,
		"service:CODECONNECTIONS,ssm-incidents":         4,
		"resourcetype:codeconnections:connection":       3,
		"region:global":                                 1,
		"region:us-east-1 -region:global":               5,
		"region:us-*":                                   5,
		"tag:env=prod":                                  2,
		"tag:\"env=prod\"":                              2,
		"-tag:env=prod service:codeconnections":         2,
		"tag:env=prod,env=dev":                          3,
		"tag:ENV=PROD":                                  2,
		"tag:env=p*":                                    2,
		"tag.key:team":                                  1,
		"tag.value:dev":                                 1,
		"tag:none service:codeconnections":              1,
		"tag:all service:codeconnections":               2,
		"accountid:000000000000 service:ssm-incidents":  1,
		"accountid:111111111111":                        0,
		"id:" + conn:                                    1,
		"service:codeconnections tag.key:env tag.key:x": 0,
	} {
		if got := search(query); len(got) != want {
			t.Errorf("%q matched %d resources, want %d: %v", query, len(got), want, got)
		}
	}

	// The answer follows the store at request time: no indexer lags it.
	expect(t, h.json1("codeconnections", "DeleteConnection", map[string]any{"ConnectionArn": conn}), 200, "")
	if got := search("service:codeconnections"); len(got) != 2 || slices.Contains(got, conn) {
		t.Fatalf("deleted connection is still listed: %v", got)
	}
	h.connection("us-east-1", "fresh-link", nil)
	if got := search("service:codeconnections"); len(got) != 3 {
		t.Fatalf("new connection is not listed at once: %v", got)
	}

	// Properties carry tags only when the view includes them and the resource has tags.
	r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "tag:env=dev", "ViewArn": view})
	item := r.body["Resources"].([]any)[0].(map[string]any)
	props := item["Properties"].([]any)[0].(map[string]any)
	if item["OwningAccountId"] != "000000000000" || item["Region"] != "us-east-1" || item["Service"] != "codeconnections" ||
		item["ResourceType"] != "codeconnections:connection" || props["Name"] != "tags" ||
		fmt.Sprint(props["Data"]) != "[map[Key:env Value:dev]]" || item["LastReportedAt"] == nil {
		t.Fatalf("resource %v", item)
	}
	if r.body["ViewArn"] != view || fmt.Sprint(r.body["Count"]) != "map[Complete:true TotalResources:1]" {
		t.Fatalf("envelope %v", r.body)
	}
	listed := h.explorer("us-east-1", "ListResources", map[string]any{"Filters": map[string]any{"FilterString": "tag:env=dev"}, "ViewArn": view})
	if got := arns(t, listed); len(got) != 1 || listed.body["Count"] != nil {
		t.Fatalf("ListResources %v %v", got, listed.body)
	}
}

func TestResourceExplorerViewsFilterAndTagsProperty(t *testing.T) {
	h := newREEnv(t)
	_, plain := h.indexAndView("us-east-1", "plain", "service:codeconnections")
	h.connection("us-east-1", "one", map[string]any{"env": "prod"})
	h.plan("sev3", nil)
	got := arns(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": plain}))
	if len(got) != 1 || !hasARN(got, ":connection/") {
		t.Fatalf("view filter ignored: %v", got)
	}
	// The view filter and the query are ANDed.
	if got := arns(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:ssm-incidents", "ViewArn": plain})); len(got) != 0 {
		t.Fatalf("query escaped the view filter: %v", got)
	}
	// A view without the tags property carries no tag data and refuses tag filters.
	item := h.explorer("us-east-1", "Search", map[string]any{"ViewArn": plain, "QueryString": ""}).body["Resources"].([]any)[0].(map[string]any)
	if _, ok := item["Properties"]; ok {
		t.Fatalf("properties without the tags property: %v", item)
	}
	for _, query := range []string{"tag:env=prod", "tag.key:env", "tag.value:prod", "tag:all", "-tag:none"} {
		expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": query, "ViewArn": plain}), 400, "ValidationException")
	}
	// Updating the view changes the answer; a stored tag filter needs tags too.
	view := h.explorer("us-east-1", "UpdateView", map[string]any{"ViewArn": plain, "Filters": map[string]any{"FilterString": "tag:env=prod"}})
	expect(t, view, 200, "")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"ViewArn": plain, "QueryString": ""}), 400, "ValidationException")
	expect(t, h.explorer("us-east-1", "UpdateView", map[string]any{"ViewArn": plain, "IncludedProperties": []any{map[string]any{"Name": "tags"}}}), 200, "")
	if got := arns(t, h.explorer("us-east-1", "Search", map[string]any{"ViewArn": plain, "QueryString": ""})); len(got) != 1 {
		t.Fatalf("tag view filter: %v", got)
	}
	// Input the simulator would store but ignore is refused up front.
	expect(t, h.explorer("us-east-1", "CreateView", map[string]any{"ViewName": "bad", "Filters": map[string]any{"FilterString": "keyword"}}), 400, "ValidationException")
	expect(t, h.explorer("us-east-1", "UpdateView", map[string]any{"ViewArn": plain, "Filters": map[string]any{"FilterString": "cat:blue"}}), 400, "ValidationException")
	expect(t, h.explorer("us-east-1", "CreateView", map[string]any{"ViewName": "bad", "IncludedProperties": []any{map[string]any{"Name": "owner"}}}), 400, "ValidationException")
	if got := h.explorer("us-east-1", "ListViews", nil).body["Views"].([]any); len(got) != 1 {
		t.Fatalf("a refused view was stored: %v", got)
	}
}

func TestResourceExplorerRefusesQueriesOutsideTheSubset(t *testing.T) {
	h := newREEnv(t)
	_, view := h.indexAndView("us-east-1", "all", "")
	h.connection("us-east-1", "one", nil)
	for _, query := range []string{
		"one", "codeconnections billing", "\"one two\"", "cat:blue", "application:MyApp", "resourcetype.supports:tags",
		"service", "service:", "service:a,,b", "service:a,", "region:us-*-1", "region:*x", "*", "-", "--service:ec2", "- service:ec2",
		"service:ec2 extra", "tag:env", "tag:=x", "tag:all*", "tag:\"all\"", "tag:none,bogus", "region:\"us-east-1", "region:\"a\"b", "region:a\"b",
		"region:a\\q", "region:a\\", "region:us-east-1*x", strings.Repeat("service:a ", 51), "service:" + strings.Repeat("a,", 51) + "a",
	} {
		r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": query, "ViewArn": view})
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(str(r.body["Message"])+str(r.body["message"]), "simulator supports only") {
			t.Errorf("query %q was not refused as unsupported: %d %s", query, r.status, r.raw)
		}
		l := h.explorer("us-east-1", "ListResources", map[string]any{"Filters": map[string]any{"FilterString": query}, "ViewArn": view})
		if l.status != 400 {
			t.Errorf("filter %q was not refused: %d", query, l.status)
		}
	}
	// Quotes and escapes that are inside the subset parse.
	for _, query := range []string{"region:\"us-east-1\"", "tag:\"a=b\"", "tag:a\\=b=c", "service:a\\,b", "service:\"a,b\"", "service:a\\*", " \t service:a \n -region:b "} {
		if _, err := parseResourceQuery(query); err != nil {
			t.Errorf("%q refused: %v", query, err)
		}
	}
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "region:\"us-east-1\"", "ViewArn": view}), 200, "")
	// Members the operation would ignore are refused too.
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view, "Filters": map[string]any{"FilterString": ""}}), 400, "")
	expect(t, h.explorer("us-east-1", "ListResources", map[string]any{"ViewArn": view, "QueryString": ""}), 400, "")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": strings.Repeat("a", 1281), "ViewArn": view}), 400, "ValidationException")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": "not-an-arn"}), 400, "ValidationException")
}

func TestResourceExplorerQueryParser(t *testing.T) {
	q, err := parseResourceQuery(`-Region:us-east-*,"Global" tag:"a\=b=c*" tag.key:k\,1 service:ec2`)
	if err != nil || len(q.terms) != 4 || !q.terms[0].negate || len(q.terms[0].values) != 2 || !q.terms[0].values[0].prefix || q.terms[0].values[0].text != "us-east-" {
		t.Fatalf("%+v %v", q, err)
	}
	if v := q.terms[1].values[0]; v.key != "a=b" || v.text != "c" || !v.prefix {
		t.Fatalf("%+v", v)
	}
	if q.terms[2].values[0].text != "k,1" {
		t.Fatalf("%+v", q.terms[2])
	}
	if q, err := parseResourceQuery("   "); err != nil || len(q.terms) != 0 || q.usesTags() {
		t.Fatal(q, err)
	}
	if q, _ := parseResourceQuery("tag.value:x"); !q.usesTags() {
		t.Fatal("tag.value is a tag filter")
	}
	r := reResource{arn: "arn:aws:s:r:1:t/x", service: "s", resourceType: "s:t", region: "r", account: "1", tags: map[string]string{"K": "V"}}
	for text, want := range map[string]bool{"tag:k=v": true, "tag:k=w": false, "tag:all": true, "tag:none": false, "-tag:none": true, "tag.key:K": true, "tag.key:q*": false, "tag.value:v*": true, "resourcetype:S:T": true, "id:ARN:AWS:S:R:1:T/X": true, "id:arn:aws:s:r:1:t/y": false, "region:r service:s accountid:1": true, "region:r service:x": false} {
		q, err := parseResourceQuery(text)
		if err != nil || q.matches(r) != want {
			t.Errorf("%q -> %v (%v), want %v", text, q.matches(r), err, want)
		}
	}
}

func TestResourceExplorerIndexTypeAndRegionDecideTheScope(t *testing.T) {
	h := newREEnv(t)
	_, east := h.indexAndView("us-east-1", "east", "")
	usConn := h.connection("us-east-1", "us", nil)
	apConn := h.connection("ap-northeast-1", "ap", nil)
	h.plan("global-plan", nil)
	// A Region without an index has nothing to search.
	apView := h.explorer("ap-northeast-1", "CreateView", map[string]any{"ViewName": "ap"})
	expect(t, apView, 200, "")
	apViewArn := str(apView.body["View"].(map[string]any)["ViewArn"])
	expect(t, h.explorer("ap-northeast-1", "Search", map[string]any{"QueryString": "", "ViewArn": apViewArn}), 404, "ResourceNotFoundException")
	// Views belong to their Region.
	expect(t, h.explorer("ap-northeast-1", "Search", map[string]any{"QueryString": "", "ViewArn": east}), 404, "ResourceNotFoundException")
	expect(t, h.explorer("ap-northeast-1", "GetIndex", nil), 404, "ResourceNotFoundException")

	// A local index sees its own Region and the global resources.
	local := arns(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:codeconnections,ssm-incidents", "ViewArn": east}))
	if len(local) != 2 || !slices.Contains(local, usConn) || slices.Contains(local, apConn) {
		t.Fatalf("local index scope: %v", local)
	}
	ap := h.explorer("ap-northeast-1", "CreateIndex", nil)
	expect(t, ap, 200, "")
	apIndex := str(ap.body["Arn"])
	got := arns(t, h.explorer("ap-northeast-1", "Search", map[string]any{"QueryString": "service:codeconnections,ssm-incidents", "ViewArn": apViewArn}))
	if len(got) != 2 || !slices.Contains(got, apConn) || slices.Contains(got, usConn) {
		t.Fatalf("ap-northeast-1 scope: %v", got)
	}
	if gi := h.explorer("us-east-1", "GetIndex", nil); gi.body["Type"] != "LOCAL" || gi.body["ReplicatingTo"] != nil || gi.body["ReplicatingFrom"] != nil {
		t.Fatalf("GetIndex %v", gi.body)
	}

	// The aggregator answers for every Region that has an index.
	expect(t, h.explorer("us-east-1", "UpdateIndexType", map[string]any{"Arn": str(h.explorer("us-east-1", "GetIndex", nil).body["Arn"]), "Type": "AGGREGATOR"}), 200, "")
	agg := arns(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:codeconnections", "ViewArn": east}))
	if len(agg) != 2 || !slices.Contains(agg, apConn) || !slices.Contains(agg, usConn) {
		t.Fatalf("aggregator scope: %v", agg)
	}
	if gi := h.explorer("us-east-1", "GetIndex", nil); gi.body["Type"] != "AGGREGATOR" || fmt.Sprint(gi.body["ReplicatingFrom"]) != "[ap-northeast-1]" || gi.body["State"] != "ACTIVE" {
		t.Fatalf("aggregator %v", gi.body)
	}
	if gi := h.explorer("ap-northeast-1", "GetIndex", nil); fmt.Sprint(gi.body["ReplicatingTo"]) != "[us-east-1]" || gi.body["Arn"] != apIndex {
		t.Fatalf("local %v", gi.body)
	}
	// Only one aggregator exists, and the refusal changes nothing.
	expect(t, h.explorer("ap-northeast-1", "UpdateIndexType", map[string]any{"Arn": apIndex, "Type": "AGGREGATOR"}), 409, "ConflictException")
	if h.explorer("ap-northeast-1", "GetIndex", nil).body["Type"] != "LOCAL" {
		t.Fatal("refused promotion changed the index")
	}
	// Deleting the index ends the Region's search and the other Region's view of it.
	expect(t, h.explorer("ap-northeast-1", "DeleteIndex", map[string]any{"Arn": apIndex}), 200, "")
	if agg := arns(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:codeconnections", "ViewArn": east})); len(agg) != 1 {
		t.Fatalf("a Region without an index is still searched: %v", agg)
	}
	expect(t, h.explorer("ap-northeast-1", "Search", map[string]any{"QueryString": "", "ViewArn": apViewArn}), 404, "ResourceNotFoundException")
	// Demoting and promoting the other Region works.
	expect(t, h.explorer("us-east-1", "UpdateIndexType", map[string]any{"Arn": str(h.explorer("us-east-1", "GetIndex", nil).body["Arn"]), "Type": "LOCAL"}), 200, "")
}

func TestResourceExplorerAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newREEnv(t)
	_, view := h.indexAndView("us-east-1", "all", "")
	h.connection("us-east-1", "one", nil)
	missing := view + "-missing"
	// Unknown and existing views are indistinguishable to a denied caller.
	h.policy.deny["resource-explorer-2:Search"] = true
	for _, op := range []string{"Search", "ListResources"} {
		for _, arn := range []string{view, missing} {
			r := h.explorer("us-east-1", op, map[string]any{"QueryString": "", "ViewArn": arn})
			if op == "ListResources" {
				r = h.explorer("us-east-1", op, map[string]any{"ViewArn": arn})
			}
			expect(t, r, 403, "AccessDeniedException")
			if r.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || r.body["Resources"] != nil {
				t.Fatalf("%s leaked data: %s", op, r.raw)
			}
		}
	}
	delete(h.policy.deny, "resource-explorer-2:Search")
	// A deny scoped to one view applies to that view only.
	h.policy.deny["resource-explorer-2:Search "+view] = true
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view}), 403, "AccessDeniedException")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": missing}), 404, "ResourceNotFoundException")
	delete(h.policy.deny, "resource-explorer-2:Search "+view)
	h.policy.calls = nil
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view}), 200, "")
	if !slices.Contains(h.policy.calls, "simulator-admin resource-explorer-2:Search "+view) {
		t.Fatalf("Search was not authorized on the view: %v", h.policy.calls)
	}
	h.policy.calls = nil
	expect(t, h.explorer("us-east-1", "ListResources", map[string]any{"ViewArn": view}), 200, "")
	if !slices.Contains(h.policy.calls, "simulator-admin resource-explorer-2:Search "+view) {
		t.Fatalf("ListResources is authorized as the Search action: %v", h.policy.calls)
	}

	// Without a default view every failure is the one documented 401.
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": ""}), 401, "UnauthorizedException")
	expect(t, h.explorer("us-east-1", "ListResources", nil), 401, "UnauthorizedException")
	// Service-level actions are authorized on *.
	for op, action := range map[string]string{"GetIndex": "GetIndex", "ListSupportedResourceTypes": "ListSupportedResourceTypes", "AssociateDefaultView": "AssociateDefaultView", "GetDefaultView": "GetDefaultView", "DisassociateDefaultView": "DisassociateDefaultView"} {
		h.policy.deny["resource-explorer-2:"+action] = true
		var input any
		if op == "AssociateDefaultView" {
			input = map[string]any{"ViewArn": view}
		}
		expect(t, h.explorer("us-east-1", op, input), 403, "AccessDeniedException")
		delete(h.policy.deny, "resource-explorer-2:"+action)
	}
	expect(t, h.explorer("us-east-1", "AssociateDefaultView", map[string]any{"ViewArn": view}), 200, "")
	if h.explorer("us-east-1", "GetDefaultView", nil).body["ViewArn"] != view {
		t.Fatal("default view not set")
	}
	// A default view the principal may not search answers 401, not 403 or a result.
	h.policy.deny["resource-explorer-2:Search"] = true
	r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": ""})
	expect(t, r, 401, "UnauthorizedException")
	if r.body["Resources"] != nil {
		t.Fatal(r.raw)
	}
	delete(h.policy.deny, "resource-explorer-2:Search")
	h.policy.err = fmt.Errorf("policy store offline")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": ""}), 500, "")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view}), 500, "")
	h.policy.err = nil
}

func TestResourceExplorerDefaultViewLifecycleAndRestart(t *testing.T) {
	h := newREEnv(t)
	_, view := h.indexAndView("us-east-1", "main", "")
	_, other := h.indexAndView("ap-northeast-1", "ap", "")
	expect(t, h.explorer("us-east-1", "GetDefaultView", nil), 404, "ResourceNotFoundException")
	expect(t, h.explorer("us-east-1", "DisassociateDefaultView", nil), 404, "ResourceNotFoundException")
	expect(t, h.explorer("us-east-1", "AssociateDefaultView", map[string]any{"ViewArn": view + "x"}), 404, "ResourceNotFoundException")
	// Another Region's view cannot become this Region's default.
	expect(t, h.explorer("us-east-1", "AssociateDefaultView", map[string]any{"ViewArn": other}), 404, "ResourceNotFoundException")
	expect(t, h.explorer("us-east-1", "AssociateDefaultView", map[string]any{"ViewArn": "x"}), 404, "")
	expect(t, h.explorer("us-east-1", "AssociateDefaultView", nil), 400, "ValidationException")
	r := h.explorer("us-east-1", "AssociateDefaultView", map[string]any{"ViewArn": view})
	expect(t, r, 200, "")
	if r.body["ViewArn"] != view {
		t.Fatal(r.body)
	}
	got := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:resource-explorer-2 resourcetype:resource-explorer-2:view"})
	if len(arns(t, got)) != 1 || !hasARN(arns(t, got), ":view/main/") || got.body["ViewArn"] != view {
		t.Fatalf("default view search: %v", got.body)
	}
	expect(t, h.explorer("ap-northeast-1", "GetDefaultView", nil), 404, "ResourceNotFoundException")

	// A restart over the same database keeps the association.
	restarted, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{resourceExplorer, codeConnections, incidentManager})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	if h.explorer("us-east-1", "GetDefaultView", nil).body["ViewArn"] != view {
		t.Fatal("default view lost over a restart")
	}
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": ""}), 200, "")

	// Deleting the default view clears the association in the same transaction.
	expect(t, h.explorer("us-east-1", "DeleteView", map[string]any{"ViewArn": view}), 200, "")
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_resource_explorer_defaults").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("association rows %d %v", rows, err)
	}
	expect(t, h.explorer("us-east-1", "GetDefaultView", nil), 404, "ResourceNotFoundException")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": ""}), 401, "UnauthorizedException")
	// A stale association left by the previous version is not a default view.
	inject(t, h.db, "INSERT INTO aws_resource_explorer_defaults VALUES('us-east-1','"+view+"')")
	expect(t, h.explorer("us-east-1", "GetDefaultView", nil), 404, "ResourceNotFoundException")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": ""}), 401, "UnauthorizedException")
	// Replacing the default and removing it.
	_, second := h.indexAndViewAgain("us-east-1", "second")
	expect(t, h.explorer("us-east-1", "AssociateDefaultView", map[string]any{"ViewArn": second}), 200, "")
	expect(t, h.explorer("us-east-1", "DisassociateDefaultView", nil), 200, "")
	expect(t, h.explorer("us-east-1", "GetDefaultView", nil), 404, "ResourceNotFoundException")
}

// indexAndViewAgain adds a view to a Region that already has an index.
func (h *reEnv) indexAndViewAgain(region, name string) (string, string) {
	view := h.explorer(region, "CreateView", map[string]any{"ViewName": name})
	expect(h.t, view, 200, "")
	return "", str(view.body["View"].(map[string]any)["ViewArn"])
}

func TestResourceExplorerPaginationIsBoundToTheQuery(t *testing.T) {
	h := newREEnv(t)
	_, view := h.indexAndView("us-east-1", "all", "service:codeconnections")
	_, second := h.indexAndViewAgain("us-east-1", "second")
	for i := range 5 {
		h.connection("us-east-1", fmt.Sprintf("c%d", i), nil)
	}
	var seen []string
	token := ""
	pages := 0
	for {
		input := map[string]any{"QueryString": "", "ViewArn": view, "MaxResults": 2}
		if token != "" {
			input["NextToken"] = token
		}
		r := h.explorer("us-east-1", "Search", input)
		seen = append(seen, arns(t, r)...)
		pages++
		if fmt.Sprint(r.body["Count"]) != "map[Complete:true TotalResources:5]" {
			t.Fatalf("count %v", r.body["Count"])
		}
		next, _ := r.body["NextToken"].(string)
		if next == "" {
			break
		}
		token = next
	}
	if pages != 3 || len(seen) != 5 || len(slices.Compact(slices.Sorted(slices.Values(seen)))) != 5 {
		t.Fatalf("pages %d, seen %v", pages, seen)
	}
	first := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view, "MaxResults": 2})
	token = str(first.body["NextToken"])
	for name, input := range map[string]map[string]any{
		"another query":     {"QueryString": "region:us-east-1", "ViewArn": view, "MaxResults": 2},
		"another view":      {"QueryString": "", "ViewArn": second, "MaxResults": 2},
		"another operation": nil,
	} {
		if input == nil {
			expect(t, h.explorer("us-east-1", "ListResources", map[string]any{"ViewArn": view, "NextToken": token}), 400, "ValidationException")
			continue
		}
		input["NextToken"] = token
		if r := h.explorer("us-east-1", "Search", input); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("token accepted for %s: %d %s", name, r.status, r.raw)
		}
	}
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view, "NextToken": "garbage"}), 400, "ValidationException")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view, "MaxResults": 0}), 400, "ValidationException")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view, "MaxResults": 1001}), 400, "ValidationException")
	// Changing the view invalidates its tokens.
	expect(t, h.explorer("us-east-1", "UpdateView", map[string]any{"ViewArn": view, "Filters": map[string]any{"FilterString": "service:codeconnections region:us-east-1"}}), 200, "")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view, "MaxResults": 2, "NextToken": token}), 400, "ValidationException")
	// ListResources pages the same way.
	l := h.explorer("us-east-1", "ListResources", map[string]any{"ViewArn": view, "MaxResults": 4})
	if len(arns(t, l)) != 4 || l.body["NextToken"] == nil {
		t.Fatal(l.raw)
	}
	if rest := h.explorer("us-east-1", "ListResources", map[string]any{"ViewArn": view, "MaxResults": 4, "NextToken": l.body["NextToken"]}); len(arns(t, rest)) != 1 || rest.body["NextToken"] != nil {
		t.Fatal(rest.raw)
	}
}

// reBulk stores n connection rows exactly as CreateConnection would, so the
// 1,000 result cap can be reached without thousands of requests.
func reBulk(t *testing.T, h *harness, n int) {
	t.Helper()
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		seq, err := nextSeq(tx)
		if err != nil {
			t.Fatal(err)
		}
		arn := fmt.Sprintf("arn:aws:codeconnections:us-east-1:000000000000:connection/bulk-%d", i)
		if _, err := tx.Exec(`INSERT INTO aws_catalog_resources VALUES('codeconnections','us-east-1','connection','',?,?,?,'{}','{}',?,1)`, fmt.Sprintf("bulk-%d", i), fmt.Sprintf("bulk-%d", i), arn, seq); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestResourceExplorerReachesAtMostOneThousandResults(t *testing.T) {
	h := newREEnv(t)
	_, view := h.indexAndView("us-east-1", "all", "")
	reBulk(t, h.harness, 1000)
	r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:codeconnections", "ViewArn": view, "MaxResults": 1000})
	if len(arns(t, r)) != 1000 || r.body["NextToken"] != nil || fmt.Sprint(r.body["Count"]) != "map[Complete:true TotalResources:1000]" {
		t.Fatalf("exactly 1000: %d %v", len(r.body["Resources"].([]any)), r.body["Count"])
	}
	h.plan("one-more", nil)
	r = h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:codeconnections,ssm-incidents", "ViewArn": view, "MaxResults": 999})
	if len(arns(t, r)) != 999 || r.body["NextToken"] == nil || fmt.Sprint(r.body["Count"]) != "map[Complete:false TotalResources:1000]" {
		t.Fatalf("beyond 1000: %v", r.body["Count"])
	}
	last := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:codeconnections,ssm-incidents", "ViewArn": view, "MaxResults": 999, "NextToken": r.body["NextToken"]})
	if len(arns(t, last)) != 1 || last.body["NextToken"] != nil {
		t.Fatalf("the cap leaked a 1001st result: %s", last.raw)
	}
	// ListResources has no cap: it pages through all 1,001 matches.
	var listed []string
	token := ""
	for {
		input := map[string]any{"Filters": map[string]any{"FilterString": "service:codeconnections,ssm-incidents"}, "ViewArn": view, "MaxResults": 400}
		if token != "" {
			input["NextToken"] = token
		}
		page := h.explorer("us-east-1", "ListResources", input)
		listed = append(listed, arns(t, page)...)
		if token, _ = page.body["NextToken"].(string); token == "" {
			break
		}
	}
	if len(listed) != 1001 || len(slices.Compact(slices.Sorted(slices.Values(listed)))) != 1001 {
		t.Fatalf("ListResources reached %d of 1001 matches", len(listed))
	}
}

func TestResourceExplorerListsOnlySupportedTypesItCanIndex(t *testing.T) {
	h := newREEnv(t)
	all := h.explorer("us-east-1", "ListSupportedResourceTypes", nil)
	expect(t, all, 200, "")
	types := []string{}
	for _, item := range all.body["ResourceTypes"].([]any) {
		entry := item.(map[string]any)
		if !strings.HasPrefix(str(entry["ResourceType"]), str(entry["Service"])+":") {
			t.Fatalf("type %v is not service:type", entry)
		}
		types = append(types, str(entry["ResourceType"]))
	}
	want := []string{"codeconnections:connection", "resource-explorer-2:index", "resource-explorer-2:view", "ssm-incidents:response-plan"}
	if !slices.Equal(types, want) || !slices.IsSorted(types) {
		t.Fatalf("types %v", types)
	}
	page := h.explorer("us-east-1", "ListSupportedResourceTypes", map[string]any{"MaxResults": 3})
	rest := h.explorer("us-east-1", "ListSupportedResourceTypes", map[string]any{"MaxResults": 3, "NextToken": page.body["NextToken"]})
	if len(page.body["ResourceTypes"].([]any)) != 3 || len(rest.body["ResourceTypes"].([]any)) != 1 || rest.body["NextToken"] != nil {
		t.Fatalf("paging %v %v", page.body, rest.body)
	}
	expect(t, h.explorer("us-east-1", "ListSupportedResourceTypes", map[string]any{"NextToken": "bad"}), 400, "ValidationException")
	expect(t, h.explorer("ap-northeast-1", "ListSupportedResourceTypes", map[string]any{"NextToken": page.body["NextToken"]}), 400, "ValidationException")
	// Every service of the catalog contributes types only when its ARN names one.
	full := newHarness(t)
	_, fullTypes := full.engine.reInventory()
	if len(fullTypes) < 100 {
		t.Fatalf("only %d types for the whole catalog", len(fullTypes))
	}
	listed := map[string]bool{}
	for _, entry := range fullTypes {
		_, name, _ := strings.Cut(entry.resourceType, ":")
		if strings.ContainsAny(entry.resourceType, "{}") || entry.service == "" || name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "/:") {
			t.Fatalf("malformed type %v", entry)
		}
		listed[entry.resourceType] = true
	}
	// Slash-first ARNs give their real type, and ambiguous children are left out.
	for _, want := range []string{"signer:signing-profiles", "grafana:workspaces", "emr-serverless:applications", "emr-containers:virtualclusters", "cassandra:keyspace"} {
		if !listed[want] {
			t.Errorf("type %s is missing", want)
		}
	}
	// Account and Region settings are not resources, so none is indexed.
	kinds, _ := full.engine.reInventory()
	for _, b := range full.engine.bindings {
		for _, res := range b.spec.Resources {
			if _, indexed := kinds[[2]string{b.spec.Model, res.Kind}]; indexed && res.Singleton {
				t.Errorf("%s %s is a singleton setting but is indexed", b.spec.Model, res.Kind)
			}
		}
	}
	// Objects without an official resource ARN are not indexed either, nor is a
	// type of which the shared table holds no row or only another service's.
	for _, unlisted := range []string{"account:account", "lakeformation:lftag", "inspector2:owner", "elasticloadbalancing:loadbalancer", "groundstation:satellite",
		"launchwizard:deployment", "lightsail:Disk", "savingsplans:savingsplan", "datapipeline:pipeline", "wellarchitected:lens"} {
		if listed[unlisted] {
			t.Errorf("%s is offered although no search can return it", unlisted)
		}
	}
	// Bedrock foundation models are served from configuration and never stored,
	// so no search could return one and ListSupportedResourceTypes must not
	// offer the type, while the stored Bedrock kinds stay listed.
	offered := map[string]bool{}
	for token := any(nil); ; {
		input := map[string]any{}
		if token != nil {
			input["NextToken"] = token
		}
		page := full.explorer("us-east-1", "ListSupportedResourceTypes", input)
		expect(t, page, 200, "")
		for _, item := range page.body["ResourceTypes"].([]any) {
			offered[str(item.(map[string]any)["ResourceType"])] = true
		}
		if token = page.body["NextToken"]; token == nil {
			break
		}
	}
	if offered["bedrock:foundation-model"] || listed["bedrock:foundation-model"] {
		t.Error("bedrock:foundation-model is offered, but foundation models are never stored")
	}
	if !offered["bedrock:guardrail"] || !offered["bedrock:application-inference-profile"] || len(offered) != len(fullTypes) {
		t.Errorf("the supported list lost stored types: %d offered of %d", len(offered), len(fullTypes))
	}
	if _, ok := kinds[[2]string{"keyspaces", "table"}]; ok {
		t.Error("a keyspaces table would be reported with its keyspace's type")
	}
	_, view := full.indexAndView("us-east-1", "all", "")
	inject(t, full.db, `INSERT INTO aws_catalog_resources VALUES('acm','us-east-1','accountConfiguration','','default','default','arn:aws:acm:us-east-1:000000000000:account-configuration','{}','{}',9000,1)`)
	inject(t, full.db,
		`INSERT INTO aws_catalog_resources VALUES('account','us-east-1','alternateContact','','BILLING','BILLING','arn:aws:account::000000000000:account/alternate-contact/BILLING','{}','{}',9001,1)`,
		`INSERT INTO aws_catalog_resources VALUES('lakeformation','us-east-1','lfTag','','env','env','arn:aws:lakeformation:us-east-1:000000000000:lftag/env','{}','{}',9002,1)`)
	for _, got := range arns(t, full.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:acm,account,lakeformation", "ViewArn": view})) {
		t.Errorf("a setting was listed as a resource: %s", got)
	}
}

// A kind is searched because its specification names an official ARN format, and
// its rows leave the search when their deletion has finished, not when the
// service gets round to removing them.
func TestResourceExplorerFindsAStoredKindUntilItsDeletionHasFinished(t *testing.T) {
	h := newHarness(t, resourceExplorer, appRunner, amazonMQ, auroraDSQL, eks, elasticBeanstalk, launchWizard)
	_, view := h.indexAndView("us-east-1", "all", "-service:resource-explorer-2")
	search := func() reply {
		return h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view})
	}
	ms, soon := h.now.UnixMilli(), h.now.Add(time.Second).Format(time.RFC3339Nano)
	var want []string
	for i, c := range [][4]string{
		{"apprunner", "service", "apprunner:%s:service/a/1", `{}`},
		{"mq", "broker", "mq:%s:broker:a:b-1", fmt.Sprintf(`{"Phase":"deleting","Since":%d}`, ms)},
		{"dsql", "cluster", "dsql:%s:cluster/a", fmt.Sprintf(`{"status":"DELETING",%q:%q,%q:"DELETED"}`, dsqlSettleAt, soon, dsqlSettleTo)},
		{"eks", "cluster", "eks:%s:cluster/a", fmt.Sprintf(`{%q:%q}`, eksDeleteAt, soon)},
		{"eks", "nodegroup", "eks:%s:nodegroup/a/n/1", fmt.Sprintf(`{%q:%q}`, eksDeleteAt, soon)},
		{"elasticbeanstalk", beanstalkEnvironments, "elasticbeanstalk:%s:environment/a/env", fmt.Sprintf(`{"Operation":{"Kind":"terminate","Started":%d}}`, ms)},
	} {
		arn := "arn:aws:" + fmt.Sprintf(c[2], "us-east-1:000000000000")
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('%s','us-east-1','%s','','a','a','%s','%s','{}',%d,1)`, c[0], c[1], arn, c[3], 900+i))
		want = append(want, arn)
	}
	inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_apprunner_operations VALUES('%s',1,'op','DELETE_SERVICE',%d)`, want[0], ms),
		// A row an older release may have left of a kind that now has its own table.
		`INSERT INTO aws_catalog_resources VALUES('launch-wizard','us-east-1','deployment','','a','a','arn:aws:launchwizard:us-east-1:000000000000:deployment/a','{}','{}',990,1)`)
	if got := arns(t, search()); !slices.Equal(got, want) {
		t.Fatalf("while the deletions run: %v, want %v", got, want)
	}
	h.now = h.now.Add(time.Hour)
	if got := arns(t, search()); len(got) != 0 {
		t.Fatalf("found after their deletion: %v", got)
	}
	h.policy.deny["resource-explorer-2:Search"] = true
	expect(t, search(), 403, "AccessDeniedException")
}

func TestResourceExplorerOnlyIndexesRowsOfBoundServicesWithTheirARNType(t *testing.T) {
	h := newREEnv(t)
	_, view := h.indexAndView("us-east-1", "all", "")
	// A service that is not bound here, a type its template does not name, and
	// a row without an ARN are not inventory.
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources VALUES('athena','us-east-1','workgroup','','a','a','arn:aws:athena:us-east-1:000000000000:workgroup/a','{}','{}',900,1)`,
		`INSERT INTO aws_catalog_resources VALUES('codeconnections','us-east-1','connection','','b','b','arn:aws:codeconnections:us-east-1:000000000000:other/b','{}','{}',901,1)`,
		`INSERT INTO aws_catalog_resources VALUES('codeconnections','us-east-1','connection','','c','c','not-an-arn','{}','{}',902,1)`,
		`INSERT INTO aws_catalog_resources VALUES('codeconnections','us-east-1','nonsense','','d','d','arn:aws:codeconnections:us-east-1:000000000000:connection/d','{}','{}',903,1)`)
	for _, got := range arns(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view})) {
		if strings.Contains(got, "athena") || strings.Contains(got, "other/") || strings.Contains(got, "not-an-arn") || strings.HasSuffix(got, "/d") {
			t.Fatalf("not inventory: %s", got)
		}
	}
}

func TestResourceExplorerRefusesInsteadOfAnsweringFromDamagedState(t *testing.T) {
	h := newREEnv(t)
	_, view := h.indexAndView("us-east-1", "all", "")
	h.connection("us-east-1", "one", map[string]any{"a": "b"})
	// A view stored by the previous version may hold a filter outside the subset.
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_set(document,'$.Filters.FilterString','keyword search') WHERE kind='view'`)
	r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view})
	expect(t, r, 400, "ValidationException")
	if r.body["Resources"] != nil {
		t.Fatal("answered from a view filter it cannot evaluate")
	}
	expect(t, h.explorer("us-east-1", "ListResources", map[string]any{"ViewArn": view}), 400, "ValidationException")
	inject(t, h.db, `UPDATE aws_catalog_resources SET document=json_remove(document,'$.Filters') WHERE kind='view'`,
		`UPDATE aws_catalog_resources SET tags='[1]' WHERE service='codeconnections'`)
	before := opsRows(t, h.harness, "codeconnections")
	expect(t, h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view}), 500, "InternalServerException")
	if opsRows(t, h.harness, "codeconnections") != before {
		t.Fatal("a failed search changed state")
	}
}

func TestResourceExplorerBindsTheDocumentedOperationsAndKeepsTheRestUnbound(t *testing.T) {
	h := newREEnv(t)
	for _, op := range []string{"GetManagedView", "ListManagedViews", "GetServiceIndex", "GetServiceView", "ListServiceIndexes", "ListServiceViews", "ListIndexesForMembers",
		"CreateResourceExplorerSetup", "DeleteResourceExplorerSetup", "GetResourceExplorerSetup", "GetAccountLevelServiceConfiguration", "ListStreamingAccessForServices"} {
		expect(t, h.explorer("us-east-1", op, nil), 501, "UnknownOperationException")
	}
}

func TestResourceExplorerStorageFailuresLeaveNoPartialState(t *testing.T) {
	type step struct {
		op    string
		input func(view string) map[string]any
	}
	for _, c := range []step{
		{"Search", func(view string) map[string]any { return map[string]any{"QueryString": "", "ViewArn": view} }},
		{"ListResources", func(view string) map[string]any { return map[string]any{"ViewArn": view} }},
		{"GetIndex", func(string) map[string]any { return map[string]any{} }},
		{"AssociateDefaultView", func(view string) map[string]any { return map[string]any{"ViewArn": view} }},
		{"GetDefaultView", func(string) map[string]any { return map[string]any{} }},
		{"DisassociateDefaultView", func(string) map[string]any { return map[string]any{} }},
		{"DeleteView", func(view string) map[string]any { return map[string]any{"ViewArn": view} }},
		{"UpdateIndexType", func(string) map[string]any { return map[string]any{} }},
	} {
		t.Run(c.op, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return time.Date(2026, 11, 1, 1, 2, 3, 0, time.UTC) },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{resourceExplorer, codeConnections})
				if err != nil {
					t.Fatal(err)
				}
				b := e.bySigning["resource-explorer-2"][0]
				run := func(ctx context.Context, op string, input map[string]any) (map[string]any, error) {
					r := &request{e: e, b: b, op: b.ops[op], official: b.model.Operations[op], principal: "simulator-admin", ctx: ctx, w: httptest.NewRecorder(), region: "us-east-1", input: input}
					return r.execute()
				}
				index, err := run(t.Context(), "CreateIndex", map[string]any{})
				if err != nil {
					t.Fatal(err)
				}
				created, err := run(t.Context(), "CreateView", map[string]any{"ViewName": "v"})
				if err != nil {
					t.Fatal(err)
				}
				view := created["View"].(map[string]any)["ViewArn"].(string)
				if c.op != "AssociateDefaultView" {
					if _, err := run(t.Context(), "AssociateDefaultView", map[string]any{"ViewArn": view}); err != nil {
						t.Fatal(err)
					}
				}
				input := c.input(view)
				if c.op == "UpdateIndexType" {
					input = map[string]any{"Arn": index["Arn"], "Type": "AGGREGATOR"}
				}
				return func(ctx context.Context) error {
					_, err := run(ctx, c.op, input)
					return err
				}
			})
		})
	}
}
