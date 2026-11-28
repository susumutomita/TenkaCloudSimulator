package aws

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestSSMInventoryTypedInputs(t *testing.T) {
	const id = "i-1234567890abcdef1"
	const stamp = "2024-02-29T01:02:03Z"
	put := func(item any) string { return ssmEncode(map[string]any{"InstanceId": id, "Items": []any{item}}) }
	item := func(content any) map[string]any {
		return map[string]any{"TypeName": "Custom:Rack", "SchemaVersion": "1.0", "CaptureTime": stamp, "Content": content}
	}
	wide := map[string]string{}
	for i := range 50 {
		wide[fmt.Sprintf("Key%02d", i)] = "value"
	}
	limit := strings.Repeat("界", 4096)
	for _, entries := range []any{[]map[string]string{}, []map[string]string{wide}, []map[string]string{{"Name": limit}}} {
		if _, err := decodeInventory("PutInventory", []byte(put(item(entries)))); err != nil {
			t.Fatal("valid bounded entries refused", err)
		}
	}
	tooMany := make([]map[string]string, 129)
	for i := range tooMany {
		tooMany[i] = map[string]string{"Name": "same ordered value"}
	}
	if in, err := decodeInventory("PutInventory", []byte(put(item(tooMany[:128])))); err != nil || len(in.Item.Content) != 128 {
		t.Fatal("128 rows with duplicate entries", err)
	}
	simple := put(item([]map[string]string{{"Name": "A"}}))
	for name, raw := range map[string]string{
		"rows": put(item(tooMany)), "long-value": put(item([]map[string]string{{"Name": limit + "界"}})),
		"numeric-value": put(item([]map[string]any{{"Name": 42}})), "empty-row": put(item([]map[string]string{{}})),
		"inconsistent-case":   put(item([]map[string]string{{"Name": "A"}, {"name": "B"}})),
		"union-51":            put(item([]map[string]string{wide, {"Extra": "another"}})),
		"unsupported-context": strings.Replace(simple, `"Items":`, `"Context":{},"Items":`, 1),
		"unsupported-hash":    strings.Replace(simple, `"Content":`, `"ContentHash":"test","Content":`, 1),
		"missing-content":     strings.Replace(simple, `"Content":[{"Name":"A"}],`, "", 1),
		"null-content":        strings.Replace(simple, `[{"Name":"A"}]`, "null", 1),
		"invalid-date":        strings.Replace(simple, stamp, "2023-02-29T01:02:03Z", 1),
		"non-UTC":             strings.Replace(simple, stamp, "2024-02-29T03:02:03+02:00", 1),
		"unknown-schema":      strings.Replace(simple, `"1.0"`, `"2.0"`, 1),
		"reserved-type":       strings.Replace(simple, "Custom:Rack", "AWS:Application", 1),
		"wrong-key-case":      strings.Replace(simple, "TypeName", "typename", 1),
		"duplicate-key":       strings.Replace(simple, `"Name":"A"`, `"Name":"A","Name":"B"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeInventory("PutInventory", []byte(raw)); err == nil {
				t.Fatal("invalid inventory accepted")
			}
		})
	}
	list := fmt.Sprintf(`{"InstanceId":%q,"TypeName":"Custom:Rack"`, id)
	for _, suffix := range []string{`,"MaxResults":0}`, `,"MaxResults":51}`, `,"Filters":[]}`, `,"NextToken":""}`, `,"Extra":true}`} {
		if _, err := decodeInventory("ListInventoryEntries", []byte(list+suffix)); err == nil {
			t.Fatal("invalid listing accepted", suffix)
		}
	}
}

func TestSSMInventoryRegionalTypeLimitAndReclaim(t *testing.T) {
	own := inventoryFaultSeed(t, "type-budget")
	node := inventoryNode{lease: own.lease, plan: "{}"}
	for i := 1; i < 20; i++ {
		own.put(t, fmt.Sprintf("Custom:Type%d", i), "sample")
	}
	before := inventoryFaultFrame(t, own.api.db)
	out, err := own.api.inventory(t.Context(), node, "role-one", inventoryFaultWrite("Custom:Overflow", "sample"))
	var refusal ssmFailure
	if out != nil || !errors.As(err, &refusal) || refusal.code != "CustomSchemaCountLimitExceededException" || !reflect.DeepEqual(before, inventoryFaultFrame(t, own.api.db)) {
		t.Fatal("regional type limit failed to preserve existing rows", err)
	}
	clear := inventoryFaultWrite("Custom:Type1", "unused")
	clear.Item.Content = []map[string]string{}
	if _, err := own.api.inventory(t.Context(), node, "role-one", clear); err != nil {
		t.Fatal(err)
	}
	own.put(t, "Custom:Overflow", "available-again")
}
