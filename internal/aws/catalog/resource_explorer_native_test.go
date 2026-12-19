package catalog

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// withNativeInventory installs a native inventory that answers from the
// given list, read at request time.
func (h *reEnv) withNativeInventory(list *[]InventoryResource) {
	h.engine.cfg.ResourceExplorerInventory = func(_ context.Context, tx *sql.Tx) ([]InventoryResource, error) {
		if tx == nil {
			return nil, errors.New("the native inventory must be read inside the search transaction")
		}
		return slices.Clone(*list), nil
	}
}

func TestResourceExplorerReportsNativeInventoryWithIndexScopeAndViewTags(t *testing.T) {
	h := newREEnv(t)
	native := []InventoryResource{
		{ARN: "arn:aws:sqs:ap-northeast-1:000000000000:jobs", ResourceType: "sqs:queue", Region: "ap-northeast-1"},
		{ARN: "arn:aws:s3:::assets", ResourceType: "s3:bucket", Region: "us-east-1", Tags: map[string]string{"env": "prod"}},
		{ARN: "arn:aws:iam::000000000000:role/app", ResourceType: "iam:role"},
		// A repeated ARN is reported once.
		{ARN: "arn:aws:s3:::assets", ResourceType: "s3:bucket", Region: "us-east-1"},
	}
	h.withNativeInventory(&native)
	h.connection("us-east-1", "first", map[string]any{"env": "prod"})
	_, tagView := h.indexAndView("us-east-1", "tags", "", "tags")
	_, plainView := h.indexAndView("ap-northeast-1", "plain", "")

	r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": tagView})
	expect(t, r, 200, "")
	got := arns(t, r)
	want := []string{"connection/", "index/", "view/", "arn:aws:iam::000000000000:role/app", "arn:aws:s3:::assets"}
	if len(got) != len(want) {
		t.Fatalf("local index: %v", got)
	}
	for i, fragment := range want {
		if !strings.Contains(got[i], fragment) {
			t.Fatalf("catalog rows first, then native resources in ARN order: %v", got)
		}
	}
	var bucket map[string]any
	for _, item := range r.body["Resources"].([]any) {
		if item.(map[string]any)["Arn"] == "arn:aws:s3:::assets" {
			bucket = item.(map[string]any)
		}
	}
	if bucket["Region"] != "us-east-1" || bucket["ResourceType"] != "s3:bucket" || bucket["Service"] != "s3" || bucket["OwningAccountId"] != "000000000000" ||
		fmt.Sprint(bucket["Properties"].([]any)[0].(map[string]any)["Data"]) != "[map[Key:env Value:prod]]" {
		t.Fatalf("bucket: %v", bucket)
	}
	if r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "tag:env=prod service:s3", "ViewArn": tagView}); len(arns(t, r)) != 1 {
		t.Fatalf("tag filter on a native resource: %s", r.raw)
	}
	if r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "region:global", "ViewArn": tagView}); fmt.Sprint(arns(t, r)) != "[arn:aws:iam::000000000000:role/app]" {
		t.Fatalf("global: %s", r.raw)
	}
	// The other Region's local index sees its own queue and the global role.
	r = h.explorer("ap-northeast-1", "Search", map[string]any{"QueryString": "-service:resource-explorer-2", "ViewArn": plainView})
	if fmt.Sprint(arns(t, r)) != "[arn:aws:iam::000000000000:role/app arn:aws:sqs:ap-northeast-1:000000000000:jobs]" {
		t.Fatalf("Region isolation: %v", arns(t, r))
	}
	// A view without the tags property reports no tags of a native resource.
	if item := r.body["Resources"].([]any)[0].(map[string]any); item["Properties"] != nil {
		t.Fatalf("tags leaked without the property: %v", item)
	}
	// Removing a resource from its store removes it from the next answer.
	native = native[:1]
	if r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:s3,iam", "ViewArn": tagView}); len(arns(t, r)) != 0 {
		t.Fatalf("a removed native resource is still reported: %s", r.raw)
	}
}

func TestResourceExplorerPagesCrossFromCatalogRowsToNativeResources(t *testing.T) {
	h := newREEnv(t)
	var native []InventoryResource
	for i := range 3 {
		native = append(native, InventoryResource{ARN: fmt.Sprintf("arn:aws:dynamodb:us-east-1:000000000000:table/t%d", i), ResourceType: "dynamodb:table", Region: "us-east-1"})
	}
	h.withNativeInventory(&native)
	h.connection("us-east-1", "c1", nil)
	h.connection("us-east-1", "c2", nil)
	_, view := h.indexAndView("us-east-1", "all", "")
	query := "service:codeconnections,dynamodb"
	for _, op := range []string{"Search", "ListResources"} {
		var listed []string
		token := ""
		for pages := 0; ; pages++ {
			input := map[string]any{"ViewArn": view, "MaxResults": 1}
			if op == "Search" {
				input["QueryString"] = query
			} else {
				input["Filters"] = map[string]any{"FilterString": query}
			}
			if token != "" {
				input["NextToken"] = token
			}
			r := h.explorer("us-east-1", op, input)
			expect(t, r, 200, "")
			listed = append(listed, arns(t, r)...)
			if token, _ = r.body["NextToken"].(string); token == "" {
				break
			}
			if pages > 10 {
				t.Fatal("paging does not end")
			}
		}
		if len(listed) != 5 || !strings.Contains(listed[0], "connection/") || !strings.Contains(listed[1], "connection/") ||
			strings.Join(listed[2:], " ") != "arn:aws:dynamodb:us-east-1:000000000000:table/t0 arn:aws:dynamodb:us-east-1:000000000000:table/t1 arn:aws:dynamodb:us-east-1:000000000000:table/t2" {
			t.Fatalf("%s pages: %v", op, listed)
		}
	}
	// A native-phase token continues after its ARN even when an earlier
	// resource is removed between pages.
	first := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:dynamodb", "ViewArn": view, "MaxResults": 1})
	token := first.body["NextToken"].(string)
	native = native[1:]
	if r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:dynamodb", "ViewArn": view, "MaxResults": 5, "NextToken": token}); fmt.Sprint(arns(t, r)) != "[arn:aws:dynamodb:us-east-1:000000000000:table/t1 arn:aws:dynamodb:us-east-1:000000000000:table/t2]" {
		t.Fatalf("after a removal: %s", r.raw)
	}
	// The token is bound to the operation, Region, view and query, and must
	// be the exact encoding the simulator wrote.
	digest := token[:16]
	for _, bad := range []string{
		pageDigest("Search", "us-east-1", "other") + token[16:],
		digest + "n",
		digest + "x" + token[17:],
		digest + "n" + "!!!",
		digest + "n" + base64.RawURLEncoding.EncodeToString([]byte("arn:aws:dynamodb:us-east-1:000000000000:table/t0")) + "=",
	} {
		if r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:dynamodb", "ViewArn": view, "NextToken": bad}); r.status != 400 {
			t.Fatalf("token %q: %s", bad, r.raw)
		}
	}
	if r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:dynamodb,sqs", "ViewArn": view, "NextToken": token}); r.status != 400 {
		t.Fatalf("a token of another query was accepted: %s", r.raw)
	}
	if r := h.explorer("us-east-1", "ListResources", map[string]any{"Filters": map[string]any{"FilterString": "service:dynamodb"}, "ViewArn": view, "NextToken": token}); r.status != 400 {
		t.Fatalf("a Search token was accepted by ListResources: %s", r.raw)
	}
}

func TestResourceExplorerCountsNativeResourcesTowardTheSearchCap(t *testing.T) {
	h := newREEnv(t)
	native := []InventoryResource{
		{ARN: "arn:aws:sqs:us-east-1:000000000000:a", ResourceType: "sqs:queue", Region: "us-east-1"},
		{ARN: "arn:aws:sqs:us-east-1:000000000000:b", ResourceType: "sqs:queue", Region: "us-east-1"},
	}
	h.withNativeInventory(&native)
	_, view := h.indexAndView("us-east-1", "all", "")
	reBulk(t, h.harness, 999)
	r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "service:codeconnections,sqs", "ViewArn": view, "MaxResults": 1000})
	if len(arns(t, r)) != 1000 || fmt.Sprint(r.body["Count"]) != "map[Complete:false TotalResources:1000]" || r.body["NextToken"] != nil {
		t.Fatalf("cap: %d %v %v", len(arns(t, r)), r.body["Count"], r.body["NextToken"])
	}
	if last := arns(t, r)[999]; last != "arn:aws:sqs:us-east-1:000000000000:a" {
		t.Fatalf("the 1000th result is the first native one: %s", last)
	}
}

func TestResourceExplorerRefusesAnInvalidNativeInventory(t *testing.T) {
	for name, item := range map[string]InventoryResource{
		"undeclared type":  {ARN: "arn:aws:ec2:us-east-1:000000000000:instance/i-1", ResourceType: "ec2:instance", Region: "us-east-1"},
		"service mismatch": {ARN: "arn:aws:sns:us-east-1:000000000000:q", ResourceType: "sqs:queue", Region: "us-east-1"},
		"not an ARN":       {ARN: "queue-url", ResourceType: "sqs:queue", Region: "us-east-1"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newREEnv(t)
			native := []InventoryResource{item}
			h.withNativeInventory(&native)
			_, view := h.indexAndView("us-east-1", "all", "")
			if r := h.explorer("us-east-1", "Search", map[string]any{"QueryString": "", "ViewArn": view}); r.status != 500 {
				t.Fatalf("%s: %s", name, r.raw)
			}
		})
	}
	h := newREEnv(t)
	h.engine.cfg.ResourceExplorerInventory = func(context.Context, *sql.Tx) ([]InventoryResource, error) {
		return nil, errors.New("store unreadable")
	}
	_, view := h.indexAndView("us-east-1", "all", "")
	if r := h.explorer("us-east-1", "ListResources", map[string]any{"ViewArn": view}); r.status != 500 {
		t.Fatalf("a failed native read: %s", r.raw)
	}
}

func TestResourceExplorerListsNativeTypesOnlyWithANativeInventory(t *testing.T) {
	supported := func(h *reEnv) []string {
		var types []string
		token := ""
		for {
			input := map[string]any{}
			if token != "" {
				input["NextToken"] = token
			}
			r := h.explorer("us-east-1", "ListSupportedResourceTypes", input)
			expect(t, r, 200, "")
			for _, item := range r.body["ResourceTypes"].([]any) {
				types = append(types, str(item.(map[string]any)["ResourceType"]))
			}
			if token, _ = r.body["NextToken"].(string); token == "" {
				return types
			}
		}
	}
	without := supported(newREEnv(t))
	h := newREEnv(t)
	h.withNativeInventory(&[]InventoryResource{})
	with := supported(h)
	for _, id := range ResourceExplorerNativeTypes {
		if slices.Contains(without, id) || !slices.Contains(with, id) {
			t.Fatalf("%s: without %v, with %v", id, slices.Contains(without, id), slices.Contains(with, id))
		}
	}
	if !slices.IsSorted(with) || len(slices.Compact(slices.Clone(with))) != len(with) {
		t.Fatalf("types are sorted and unique: %v", with)
	}
}

// The served reference makes Scalar Send route to Resource Explorer: the
// unsigned request needs X-Simulator-Service on the shared REST paths, and the
// Search and ListResources examples are requests the simulator accepts.
func TestResourceExplorerReferenceRoutesUnsignedSend(t *testing.T) {
	h := newREEnv(t)
	doc := h.engine.OpenAPI()["resource-explorer-2"]
	paths := doc["paths"].(map[string]any)
	for _, path := range []string{"/Search", "/ListResources", "/GetDefaultView"} {
		header := paths[path].(map[string]any)["post"].(map[string]any)["parameters"].([]any)[0].(map[string]any)
		if header["name"] != "X-Simulator-Service" || header["required"] != true || header["example"] != "resource-explorer-2" ||
			header["schema"].(map[string]any)["default"] != "resource-explorer-2" {
			t.Fatalf("%s route header: %v", path, header)
		}
	}
	_, view := h.indexAndView("us-east-1", "all", "")
	if r := h.explorer("us-east-1", "AssociateDefaultView", map[string]any{"ViewArn": view}); r.status != 200 {
		t.Fatal(r.raw)
	}
	for path, want := range map[string]string{"/Search": `map[QueryString:service:s3]`, "/ListResources": `map[Filters:map[FilterString:service:s3]]`} {
		example := paths[path].(map[string]any)["post"].(map[string]any)["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["example"]
		if fmt.Sprint(example) != want {
			t.Fatalf("%s example: %v", path, example)
		}
		if r := h.explorer("us-east-1", strings.TrimPrefix(path, "/"), example); r.status != 200 {
			t.Fatalf("%s example is refused: %s", path, r.raw)
		}
	}
}
