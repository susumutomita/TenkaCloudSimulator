package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// tmClock has non-zero milliseconds so a revert to second precision shows.
var tmClock = time.Date(2026, 11, 6, 12, 1, 2, 345_000_000, time.UTC)

// tmEpoch is tmClock on the wire: epoch seconds with milliseconds.
var tmEpoch = json.Number(fmt.Sprintf("%d.345", tmClock.Unix()))

func newTM(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, iotTwinMaker)
	h.now = tmClock
	return h
}

func (h *harness) tmIn(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "iottwinmaker", region)
	return h.do(req)
}

func (h *harness) tm(method, path string, input any) reply {
	h.t.Helper()
	return h.tmIn("us-east-1", method, path, input)
}

func (h *harness) tmWorkspace(ws string) {
	h.t.Helper()
	expect(h.t, h.tm("POST", "/workspaces/"+ws, map[string]any{}), 200, "")
}

func (h *harness) tmType(ws, id string, body map[string]any) reply {
	h.t.Helper()
	return h.tm("POST", "/workspaces/"+ws+"/component-types/"+id, body)
}

func (h *harness) tmEntity(ws string, body map[string]any) reply {
	h.t.Helper()
	return h.tm("POST", "/workspaces/"+ws+"/entities", body)
}

func tmStr(v string) map[string]any   { return map[string]any{"stringValue": v} }
func tmInt(v int) map[string]any      { return map[string]any{"integerValue": v} }
func tmDT(kind string) map[string]any { return map[string]any{"type": kind} }

// tmState dumps every TwinMaker row, so refused calls can be shown to change nothing.
func tmState(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query("SELECT arn||' '||document||' '||tags||' '||generation FROM aws_catalog_resources WHERE service='iottwinmaker' ORDER BY arn")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}

// tmPump defines a concrete component type with a required string, an
// integer with a default, a LIST of DOUBLE and a relationship.
func (h *harness) tmPump(ws string) {
	h.t.Helper()
	expect(h.t, h.tmType(ws, "com.example.pump", map[string]any{"componentTypeName": "Pump", "description": "A pump", "isSingleton": true,
		"propertyDefinitions": map[string]any{
			"serial":   map[string]any{"dataType": tmDT("STRING"), "isRequiredInEntity": true, "isExternalId": true},
			"rpm":      map[string]any{"dataType": map[string]any{"type": "INTEGER", "unitOfMeasure": "rpm"}, "defaultValue": tmInt(1200)},
			"readings": map[string]any{"dataType": map[string]any{"type": "LIST", "nestedType": tmDT("DOUBLE")}},
			"feeds":    map[string]any{"dataType": map[string]any{"type": "RELATIONSHIP", "relationship": map[string]any{"relationshipType": "feeds"}}},
		}}), 200, "")
}

func TestIoTTwinMakerComponentTypesAndEntitiesRoundTrip(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	got := h.tm("GET", "/workspaces/plant/component-types/com.example.pump", nil)
	expect(t, got, 200, "")
	if got.body["isAbstract"] != false || got.body["isSingleton"] != true || got.body["status"].(map[string]any)["state"] != "ACTIVE" ||
		got.body["creationDateTime"] != tmEpoch || got.body["arn"] != "arn:aws:iottwinmaker:us-east-1:000000000000:workspace/plant/component-type/com.example.pump" {
		t.Fatalf("component type %s", got.raw)
	}
	rpm := got.body["propertyDefinitions"].(map[string]any)["rpm"].(map[string]any)
	if rpm["isInherited"] != false || rpm["isRequiredInEntity"] != false || rpm["defaultValue"].(map[string]any)["integerValue"] != json.Number("1200") {
		t.Fatalf("rpm %v", rpm)
	}

	created := h.tmEntity("plant", map[string]any{"entityId": "pump-1", "entityName": "Pump 1", "description": "North pump",
		"components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump", "properties": map[string]any{
			"serial":   map[string]any{"value": tmStr("SN-1")},
			"readings": map[string]any{"value": map[string]any{"listValue": []any{map[string]any{"doubleValue": 1.5}, map[string]any{"doubleValue": 2}}}},
		}}}})
	expect(t, created, 200, "")
	if created.body["state"] != "CREATING" || created.body["entityId"] != "pump-1" || created.body["creationDateTime"] != tmEpoch {
		t.Fatalf("created %s", created.raw)
	}
	entity := h.tm("GET", "/workspaces/plant/entities/pump-1", nil)
	expect(t, entity, 200, "")
	if entity.body["parentEntityId"] != "$ROOT" || entity.body["hasChildEntities"] != false || entity.body["status"].(map[string]any)["state"] != "ACTIVE" {
		t.Fatalf("entity %s", entity.raw)
	}
	props := entity.body["components"].(map[string]any)["pump"].(map[string]any)["properties"].(map[string]any)
	if props["serial"].(map[string]any)["value"].(map[string]any)["stringValue"] != "SN-1" || props["rpm"].(map[string]any)["value"] != nil {
		t.Fatalf("properties %v", props)
	}
	values := h.tm("POST", "/workspaces/plant/entity-properties/value", map[string]any{"entityId": "pump-1", "componentName": "pump", "selectedProperties": []any{"serial", "rpm", "feeds"}})
	expect(t, values, 200, "")
	pv := values.body["propertyValues"].(map[string]any)
	if pv["serial"].(map[string]any)["propertyValue"].(map[string]any)["stringValue"] != "SN-1" ||
		pv["rpm"].(map[string]any)["propertyValue"].(map[string]any)["integerValue"] != json.Number("1200") || pv["feeds"].(map[string]any)["propertyValue"] != nil {
		t.Fatalf("values %s", values.raw)
	}
	listed := h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"filters": []any{map[string]any{"externalId": "SN-1"}}})
	expect(t, listed, 200, "")
	if items := listed.body["entitySummaries"].([]any); len(items) != 1 {
		t.Fatalf("listed %s", listed.raw)
	}
	types := h.tm("POST", "/workspaces/plant/component-types-list", map[string]any{})
	expect(t, types, 200, "")
	comps := h.tm("POST", "/workspaces/plant/entities/pump-1/components-list", map[string]any{})
	expect(t, comps, 200, "")
	propsList := h.tm("POST", "/workspaces/plant/properties-list", map[string]any{"entityId": "pump-1", "componentName": "pump"})
	expect(t, propsList, 200, "")
	if n := len(propsList.body["propertySummaries"].([]any)); n != 4 {
		t.Fatalf("properties list %s", propsList.raw)
	}
	updated := h.tm("PUT", "/workspaces/plant/entities/pump-1", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{
		"propertyUpdates": map[string]any{"rpm": map[string]any{"value": tmInt(1500)}, "readings": map[string]any{"updateType": "RESET_VALUE"}}}}})
	expect(t, updated, 200, "")
	expect(t, h.tm("DELETE", "/workspaces/plant/entities/pump-1", nil), 200, "")
	expect(t, h.tm("DELETE", "/workspaces/plant/component-types/com.example.pump", nil), 200, "")
	expect(t, h.tm("DELETE", "/workspaces/plant", nil), 200, "")
}

// tmRefused sends each request and requires a 400 ValidationException that changes nothing.
func (h *harness) tmRefused(code string, status int, cases map[string]func() reply) {
	h.t.Helper()
	before := tmState(h.t, h.db)
	for name, call := range cases {
		if r := call(); r.status != status || r.code() != code {
			h.t.Fatalf("%s: want %d %s, got %d %s", name, status, code, r.status, r.raw)
		}
	}
	if tmState(h.t, h.db) != before {
		h.t.Fatal("a refused request changed state")
	}
}

func TestIoTTwinMakerRefusesComponentTypesItCannotServeWithoutSideEffects(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	def := func(d map[string]any) func() reply {
		return func() reply {
			return h.tmType("plant", "bad", map[string]any{"propertyDefinitions": map[string]any{"p": d}})
		}
	}
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"functions": func() reply {
			return h.tmType("plant", "bad", map[string]any{"functions": map[string]any{"dataReader": map[string]any{}}})
		},
		"composite": func() reply {
			return h.tmType("plant", "bad", map[string]any{"compositeComponentTypes": map[string]any{"c": map[string]any{}}})
		},
		"property groups": func() reply {
			return h.tmType("plant", "bad", map[string]any{"propertyGroups": map[string]any{"g": map[string]any{}}})
		},
		"time series":       def(map[string]any{"dataType": tmDT("DOUBLE"), "isTimeSeries": true}),
		"no data type":      def(map[string]any{"isRequiredInEntity": true}),
		"nested on string":  def(map[string]any{"dataType": map[string]any{"type": "STRING", "nestedType": tmDT("STRING")}}),
		"relationship type": def(map[string]any{"dataType": map[string]any{"type": "STRING", "relationship": map[string]any{"relationshipType": "x"}}}),
		"wrong default":     def(map[string]any{"dataType": tmDT("STRING"), "defaultValue": tmInt(1)}),
		"two members":       def(map[string]any{"dataType": tmDT("STRING"), "defaultValue": map[string]any{"stringValue": "a", "integerValue": 1}}),
		"empty value":       def(map[string]any{"dataType": tmDT("STRING"), "defaultValue": map[string]any{}}),
		"expression":        def(map[string]any{"dataType": tmDT("STRING"), "defaultValue": map[string]any{"expression": "${Parameters.x}"}}),
		"control default":   def(map[string]any{"dataType": tmDT("STRING"), "defaultValue": tmStr("a\x00b")}),
		"integer range":     def(map[string]any{"dataType": tmDT("INTEGER"), "defaultValue": map[string]any{"integerValue": 2147483648}}),
		"not allowed":       def(map[string]any{"dataType": map[string]any{"type": "STRING", "allowedValues": []any{tmStr("a")}}, "defaultValue": tmStr("b")}),
		"bad allowed":       def(map[string]any{"dataType": map[string]any{"type": "STRING", "allowedValues": []any{tmInt(1)}}}),
		"list element":      def(map[string]any{"dataType": map[string]any{"type": "LIST", "nestedType": tmDT("INTEGER")}, "defaultValue": map[string]any{"listValue": []any{tmStr("x")}}}),
		"map element":       def(map[string]any{"dataType": map[string]any{"type": "MAP", "nestedType": tmDT("BOOLEAN")}, "defaultValue": map[string]any{"mapValue": map[string]any{"k": tmInt(1)}}}),
		"map key control":   def(map[string]any{"dataType": map[string]any{"type": "MAP"}, "defaultValue": map[string]any{"mapValue": map[string]any{"k\x01": tmStr("v")}}}),
		"untyped list item": def(map[string]any{"dataType": map[string]any{"type": "LIST"}, "defaultValue": map[string]any{"listValue": []any{map[string]any{"stringValue": "a", "booleanValue": true}}}}),
		"relationship id":   def(map[string]any{"dataType": tmDT("RELATIONSHIP"), "defaultValue": map[string]any{"relationshipValue": map[string]any{"targetComponentName": "c"}}}),
		"display control":   def(map[string]any{"dataType": tmDT("STRING"), "displayName": "a\nb"}),
		"config control":    def(map[string]any{"dataType": tmDT("STRING"), "configuration": map[string]any{"k": "v\x00"}}),
		"unit control":      def(map[string]any{"dataType": map[string]any{"type": "STRING", "unitOfMeasure": "m\x00"}}),
		"name control":      func() reply { return h.tmType("plant", "bad", map[string]any{"componentTypeName": "a\x00"}) },
		"tag control":       func() reply { return h.tmType("plant", "bad", map[string]any{"tags": map[string]any{"k": "v\x00"}}) },
		"unknown parent":    func() reply { return h.tmType("plant", "bad", map[string]any{"extendsFrom": []any{"nope"}}) },
		"parent twice": func() reply {
			return h.tmType("plant", "bad", map[string]any{"extendsFrom": []any{"com.example.pump", "com.example.pump"}})
		},
		"redefine inherited": func() reply {
			return h.tmType("plant", "bad", map[string]any{"extendsFrom": []any{"com.example.pump"}, "propertyDefinitions": map[string]any{"rpm": map[string]any{"dataType": tmDT("LONG")}}})
		},
	})
	parents := []any{}
	for i := range tmMaxParents + 1 {
		id := fmt.Sprint("base-", i)
		expect(t, h.tmType("plant", id, map[string]any{}), 200, "")
		parents = append(parents, id)
	}
	h.tmRefused("ServiceQuotaExceededException", 402, map[string]func() reply{
		"eleven parents": func() reply { return h.tmType("plant", "bad", map[string]any{"extendsFrom": parents}) },
	})
	h.tmRefused("ConflictException", 409, map[string]func() reply{
		"duplicate": func() reply { return h.tmType("plant", "com.example.pump", map[string]any{}) },
	})
	// CreateComponentType models no ResourceNotFoundException, so a missing workspace is a ValidationException.
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"no workspace": func() reply { return h.tmType("none", "x", map[string]any{}) },
	})
	// An expression is refused with a message that says why.
	if r := h.tmType("plant", "bad", map[string]any{"propertyDefinitions": map[string]any{"p": map[string]any{"dataType": tmDT("STRING"),
		"defaultValue": map[string]any{"expression": "${Parameters.x}"}}}}); !strings.Contains(r.raw, "parameter expressions") {
		t.Fatalf("expression %s", r.raw)
	}
	// Boundaries that are accepted.
	expect(t, h.tmType("plant", "edges", map[string]any{"extendsFrom": parents[:tmMaxParents], "propertyDefinitions": map[string]any{
		"i":  map[string]any{"dataType": tmDT("INTEGER"), "defaultValue": map[string]any{"integerValue": -2147483648}},
		"l":  map[string]any{"dataType": tmDT("LONG"), "defaultValue": map[string]any{"longValue": 9007199254740993}},
		"m":  map[string]any{"dataType": map[string]any{"type": "MAP"}, "defaultValue": map[string]any{"mapValue": map[string]any{"a": tmStr("x"), "b": tmInt(2)}}},
		"ok": map[string]any{"dataType": map[string]any{"type": "STRING", "allowedValues": []any{tmStr("a"), tmStr("b")}}, "defaultValue": tmStr("b")},
	}}), 200, "")
	edges := h.tm("GET", "/workspaces/plant/component-types/edges", nil)
	if !strings.Contains(edges.raw, `"longValue":9007199254740993`) {
		t.Fatalf("long default lost precision: %s", edges.raw)
	}
}

func TestIoTTwinMakerComponentTypeInheritanceAndAbstractTypes(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	expect(t, h.tmType("plant", "com.example.base", map[string]any{"propertyDefinitions": map[string]any{
		"site": map[string]any{"dataType": tmDT("STRING"), "defaultValue": tmStr("north")}}}), 200, "")
	expect(t, h.tmType("plant", "com.example.remote", map[string]any{"propertyDefinitions": map[string]any{
		"tag": map[string]any{"dataType": tmDT("STRING"), "isStoredExternally": true}}}), 200, "")
	expect(t, h.tmType("plant", "com.example.valve", map[string]any{"extendsFrom": []any{"com.example.base"}, "propertyDefinitions": map[string]any{
		"open": map[string]any{"dataType": tmDT("BOOLEAN")}}}), 200, "")
	expect(t, h.tmType("plant", "com.other.sensor", map[string]any{"extendsFrom": []any{"com.example.remote", "com.example.base"}}), 200, "")
	// A diamond through the same ancestor is one definition.
	expect(t, h.tmType("plant", "com.example.both", map[string]any{"extendsFrom": []any{"com.example.valve", "com.example.base"}}), 200, "")

	valve := h.tm("GET", "/workspaces/plant/component-types/com.example.valve", nil)
	site := valve.body["propertyDefinitions"].(map[string]any)["site"].(map[string]any)
	if site["isInherited"] != true || valve.body["propertyDefinitions"].(map[string]any)["open"].(map[string]any)["isInherited"] != false || valve.body["isAbstract"] != false {
		t.Fatalf("valve %s", valve.raw)
	}
	sensor := h.tm("GET", "/workspaces/plant/component-types/com.other.sensor", nil)
	if sensor.body["isAbstract"] != true {
		t.Fatalf("sensor %s", sensor.raw)
	}
	ids := func(filter map[string]any) string {
		body := map[string]any{}
		if filter != nil {
			body["filters"] = []any{filter}
		}
		r := h.tm("POST", "/workspaces/plant/component-types-list", body)
		expect(t, r, 200, "")
		var out []string
		for _, item := range r.body["componentTypeSummaries"].([]any) {
			out = append(out, item.(map[string]any)["componentTypeId"].(string))
		}
		return strings.Join(out, ",")
	}
	if got := ids(nil); got != "com.example.base,com.example.both,com.example.remote,com.example.valve,com.other.sensor" {
		t.Fatalf("all %s", got)
	}
	if got := ids(map[string]any{"isAbstract": true}); got != "com.example.remote,com.other.sensor" {
		t.Fatalf("abstract %s", got)
	}
	if got := ids(map[string]any{"isAbstract": false}); got != "com.example.base,com.example.both,com.example.valve" {
		t.Fatalf("concrete %s", got)
	}
	if got := ids(map[string]any{"extendsFrom": "com.example.base"}); got != "com.example.both,com.example.valve,com.other.sensor" {
		t.Fatalf("extends %s", got)
	}
	if got := ids(map[string]any{"namespace": "com.example"}); got != "com.example.base,com.example.both,com.example.remote,com.example.valve" {
		t.Fatalf("namespace %s", got)
	}
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"two filters": func() reply {
			return h.tm("POST", "/workspaces/plant/component-types-list", map[string]any{"filters": []any{map[string]any{"isAbstract": true}, map[string]any{"namespace": "x"}}})
		},
		"filter two members": func() reply {
			return h.tm("POST", "/workspaces/plant/component-types-list", map[string]any{"filters": []any{map[string]any{"isAbstract": true, "namespace": "x"}}})
		},
		"abstract component": func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "s", "components": map[string]any{"s": map[string]any{"componentTypeId": "com.other.sensor"}}})
		},
		"cycle": func() reply {
			return h.tm("PUT", "/workspaces/plant/component-types/com.example.base", map[string]any{"extendsFrom": []any{"com.example.valve"}})
		},
		"self parent": func() reply {
			return h.tm("PUT", "/workspaces/plant/component-types/com.example.base", map[string]any{"extendsFrom": []any{"com.example.base"}})
		},
		"collision by update": func() reply {
			return h.tm("PUT", "/workspaces/plant/component-types/com.example.base", map[string]any{"propertyDefinitions": map[string]any{"open": map[string]any{"dataType": tmDT("STRING")}}})
		},
	})
	// The inherited default reaches an entity of the child type.
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "v1", "entityName": "Valve", "components": map[string]any{"valve": map[string]any{"componentTypeId": "com.example.valve",
		"properties": map[string]any{"open": map[string]any{"value": map[string]any{"booleanValue": true}}}}}}), 200, "")
	values := h.tm("POST", "/workspaces/plant/entity-properties/value", map[string]any{"entityId": "v1", "componentName": "valve", "selectedProperties": []any{"site", "open"}})
	pv := values.body["propertyValues"].(map[string]any)
	if pv["site"].(map[string]any)["propertyValue"].(map[string]any)["stringValue"] != "north" || pv["open"].(map[string]any)["propertyValue"].(map[string]any)["booleanValue"] != true {
		t.Fatalf("values %s", values.raw)
	}
	// A hierarchy deeper than the quota is refused.
	expect(t, h.tmType("plant", "d0", map[string]any{}), 200, "")
	for i := 1; i <= tmMaxTypeDepth; i++ {
		expect(t, h.tmType("plant", fmt.Sprint("d", i), map[string]any{"extendsFrom": []any{fmt.Sprint("d", i-1)}}), 200, "")
	}
	h.tmRefused("ServiceQuotaExceededException", 402, map[string]func() reply{
		"too deep": func() reply {
			return h.tmType("plant", "deeper", map[string]any{"extendsFrom": []any{fmt.Sprint("d", tmMaxTypeDepth)}})
		},
	})
}

func TestIoTTwinMakerEntityValidationRefusesWithoutSideEffects(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "target", "entityName": "Target", "components": map[string]any{"c": map[string]any{"componentTypeId": "com.example.pump",
		"properties": map[string]any{"serial": map[string]any{"value": tmStr("T")}}}}}), 200, "")
	pump := func(props map[string]any) func() reply {
		return func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "p", "components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump", "properties": props}}})
		}
	}
	serial := map[string]any{"value": tmStr("S")}
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"unknown type": func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "p", "components": map[string]any{"x": map[string]any{"componentTypeId": "nope"}}})
		},
		"no type": func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "p", "components": map[string]any{"x": map[string]any{}}})
		},
		"singleton twice": func() reply {
			c := map[string]any{"componentTypeId": "com.example.pump", "properties": map[string]any{"serial": serial}}
			return h.tmEntity("plant", map[string]any{"entityName": "p", "components": map[string]any{"a": c, "b": c}})
		},
		"missing required":                     pump(map[string]any{}),
		"unknown property":                     pump(map[string]any{"serial": serial, "nope": map[string]any{"value": tmStr("x")}}),
		"wrong type":                           pump(map[string]any{"serial": map[string]any{"value": tmInt(3)}}),
		"no value":                             pump(map[string]any{"serial": serial, "rpm": map[string]any{}}),
		"list element":                         pump(map[string]any{"serial": serial, "readings": map[string]any{"value": map[string]any{"listValue": []any{tmStr("x")}}}}),
		"missing target":                       pump(map[string]any{"serial": serial, "feeds": map[string]any{"value": map[string]any{"relationshipValue": map[string]any{"targetEntityId": "ghost"}}}}),
		"missing component":                    pump(map[string]any{"serial": serial, "feeds": map[string]any{"value": map[string]any{"relationshipValue": map[string]any{"targetEntityId": "target", "targetComponentName": "none"}}}}),
		"own definition":                       pump(map[string]any{"serial": serial, "extra": map[string]any{"definition": map[string]any{"dataType": tmDT("STRING")}, "value": tmStr("x")}}),
		"own definition of a defined property": pump(map[string]any{"serial": map[string]any{"definition": map[string]any{"dataType": tmDT("STRING")}, "value": tmStr("S")}}),
		"delete on create":                     pump(map[string]any{"serial": serial, "rpm": map[string]any{"updateType": "DELETE"}}),
		"control value":                        pump(map[string]any{"serial": map[string]any{"value": tmStr("a\x7fb")}}),
		"composite": func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "p", "compositeComponents": map[string]any{"c": map[string]any{}}})
		},
		"groups": func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "p", "components": map[string]any{"x": map[string]any{"componentTypeId": "com.example.pump", "propertyGroups": map[string]any{}}}})
		},
		"missing parent": func() reply { return h.tmEntity("plant", map[string]any{"entityName": "p", "parentEntityId": "ghost"}) },
		"name control":   func() reply { return h.tmEntity("plant", map[string]any{"entityName": "a\x00"}) },
		"description control": func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "a", "description": "a\x00"})
		},
		"tag control": func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "a", "tags": map[string]any{"k\x00": "v"}})
		},
	})
	h.tmRefused("ConflictException", 409, map[string]func() reply{
		"duplicate id": func() reply { return h.tmEntity("plant", map[string]any{"entityId": "target", "entityName": "again"}) },
	})
	many := map[string]any{}
	expect(t, h.tmType("plant", "plain", map[string]any{}), 200, "")
	for i := range tmMaxComponents + 1 {
		many[fmt.Sprint("c", i)] = map[string]any{"componentTypeId": "plain"}
	}
	h.tmRefused("ServiceQuotaExceededException", 402, map[string]func() reply{
		"too many components": func() reply { return h.tmEntity("plant", map[string]any{"entityName": "p", "components": many}) },
	})
	delete(many, "c0")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "full", "entityName": "full", "components": many}), 200, "")
	// A relationship to the entity itself and to a named component of another is accepted.
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "linked", "entityName": "Linked", "components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump",
		"properties": map[string]any{"serial": serial, "feeds": map[string]any{"value": map[string]any{"relationshipValue": map[string]any{"targetEntityId": "target", "targetComponentName": "c"}}}}}}}), 200, "")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "self", "entityName": "Self", "components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump",
		"properties": map[string]any{"serial": serial, "feeds": map[string]any{"value": map[string]any{"relationshipValue": map[string]any{"targetEntityId": "self", "targetComponentName": "pump"}}}}}}}), 200, "")
	generated := h.tmEntity("plant", map[string]any{"entityName": "generated"})
	expect(t, generated, 200, "")
	if id := generated.body["entityId"].(string); len(id) != 36 || strings.Count(id, "-") != 4 {
		t.Fatalf("generated id %q", id)
	}
}

func TestIoTTwinMakerComponentTypeChangesKeepEntitiesValid(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "p1", "entityName": "P1", "components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump",
		"properties": map[string]any{"serial": map[string]any{"value": tmStr("S1")}, "rpm": map[string]any{"value": tmInt(900)}}}}}), 200, "")
	keep := map[string]any{
		"serial": map[string]any{"dataType": tmDT("STRING"), "isRequiredInEntity": true},
		"rpm":    map[string]any{"dataType": tmDT("INTEGER")},
	}
	with := func(extra map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range keep {
			out[k] = v
		}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	update := func(body map[string]any) func() reply {
		return func() reply { return h.tm("PUT", "/workspaces/plant/component-types/com.example.pump", body) }
	}
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"drop used property":  update(map[string]any{"propertyDefinitions": map[string]any{"serial": keep["serial"]}}),
		"change used type":    update(map[string]any{"propertyDefinitions": with(map[string]any{"rpm": map[string]any{"dataType": tmDT("STRING")}})}),
		"new required":        update(map[string]any{"propertyDefinitions": with(map[string]any{"site": map[string]any{"dataType": tmDT("STRING"), "isRequiredInEntity": true}})}),
		"make abstract":       update(map[string]any{"propertyDefinitions": with(map[string]any{"ext": map[string]any{"dataType": tmDT("STRING"), "isStoredExternally": true}})}),
		"unknown parent":      update(map[string]any{"extendsFrom": []any{"nope"}}),
		"functions on update": update(map[string]any{"functions": map[string]any{}}),
	})
	// A compatible change is accepted and returns UPDATING; reads then report ACTIVE.
	h.now = h.now.Add(time.Minute)
	updated := h.tm("PUT", "/workspaces/plant/component-types/com.example.pump", map[string]any{"description": "Pumps", "propertyDefinitions": with(map[string]any{
		"site": map[string]any{"dataType": tmDT("STRING"), "isRequiredInEntity": true, "defaultValue": tmStr("north")}})})
	expect(t, updated, 200, "")
	if updated.body["state"] != "UPDATING" || updated.body["componentTypeId"] != "com.example.pump" || updated.body["workspaceId"] != "plant" {
		t.Fatalf("updated %s", updated.raw)
	}
	got := h.tm("GET", "/workspaces/plant/component-types/com.example.pump", nil)
	if got.body["description"] != "Pumps" || got.body["isSingleton"] != true || got.body["updateDateTime"] == got.body["creationDateTime"] ||
		got.body["propertyDefinitions"].(map[string]any)["feeds"] != nil || got.body["componentTypeName"] != "Pump" {
		t.Fatalf("after update %s", got.raw)
	}
	// What GetComponentType returns is accepted back by UpdateComponentType.
	defs := map[string]any{}
	for name, d := range got.body["propertyDefinitions"].(map[string]any) {
		def := map[string]any{}
		for _, k := range []string{"dataType", "defaultValue", "isRequiredInEntity", "isExternalId", "isStoredExternally", "isTimeSeries", "configuration", "displayName"} {
			if v, ok := d.(map[string]any)[k]; ok {
				def[k] = v
			}
		}
		defs[name] = def
	}
	expect(t, h.tm("PUT", "/workspaces/plant/component-types/com.example.pump", map[string]any{"propertyDefinitions": defs, "extendsFrom": got.body["extendsFrom"],
		"isSingleton": got.body["isSingleton"], "componentTypeName": got.body["componentTypeName"], "description": got.body["description"]}), 200, "")
	expect(t, h.tm("PUT", "/workspaces/plant/component-types/none", map[string]any{"description": "x"}), 404, "ResourceNotFoundException")

	// Deleting a type that an entity uses or another type extends is refused.
	expect(t, h.tmType("plant", "child", map[string]any{"extendsFrom": []any{"com.example.pump"}}), 200, "")
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"extended": func() reply { return h.tm("DELETE", "/workspaces/plant/component-types/com.example.pump", nil) },
	})
	// A type that only another type extends is kept as well.
	expect(t, h.tmType("plant", "unused-base", map[string]any{}), 200, "")
	expect(t, h.tmType("plant", "unused-child", map[string]any{"extendsFrom": []any{"unused-base"}}), 200, "")
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"extended only": func() reply { return h.tm("DELETE", "/workspaces/plant/component-types/unused-base", nil) },
	})
	expect(t, h.tm("DELETE", "/workspaces/plant/component-types/unused-child", nil), 200, "")
	expect(t, h.tm("DELETE", "/workspaces/plant/component-types/unused-base", nil), 200, "")
	expect(t, h.tm("DELETE", "/workspaces/plant/component-types/child", nil), 200, "")
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"used": func() reply { return h.tm("DELETE", "/workspaces/plant/component-types/com.example.pump", nil) },
	})
	expect(t, h.tm("PUT", "/workspaces/plant/entities/p1", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{"updateType": "DELETE"}}}), 200, "")
	deleted := h.tm("DELETE", "/workspaces/plant/component-types/com.example.pump", nil)
	expect(t, deleted, 200, "")
	if deleted.body["state"] != "DELETING" {
		t.Fatalf("deleted %s", deleted.raw)
	}
	expect(t, h.tm("GET", "/workspaces/plant/component-types/com.example.pump", nil), 404, "ResourceNotFoundException")
	expect(t, h.tm("DELETE", "/workspaces/plant/component-types/com.example.pump", nil), 404, "ResourceNotFoundException")
}

func TestIoTTwinMakerEntityUpdatesAndHierarchy(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	expect(t, h.tmType("plant", "plain", map[string]any{"propertyDefinitions": map[string]any{"note": map[string]any{"dataType": tmDT("STRING")}}}), 200, "")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "site", "entityName": "Site"}), 200, "")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "line", "entityName": "Line", "parentEntityId": "site"}), 200, "")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "p1", "entityName": "P1", "parentEntityId": "line", "components": map[string]any{
		"pump": map[string]any{"componentTypeId": "com.example.pump", "properties": map[string]any{"serial": map[string]any{"value": tmStr("S1")}}}}}), 200, "")
	if got := h.tm("GET", "/workspaces/plant/entities/site", nil); got.body["hasChildEntities"] != true {
		t.Fatalf("site %s", got.raw)
	}
	children := h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"filters": []any{map[string]any{"parentEntityId": "site"}}})
	if items := children.body["entitySummaries"].([]any); len(items) != 1 || items[0].(map[string]any)["entityId"] != "line" || items[0].(map[string]any)["hasChildEntities"] != true {
		t.Fatalf("children %s", children.raw)
	}
	roots := h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"filters": []any{map[string]any{"parentEntityId": "$ROOT"}}})
	if items := roots.body["entitySummaries"].([]any); len(items) != 1 {
		t.Fatalf("roots %s", roots.raw)
	}
	both := h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"filters": []any{map[string]any{"parentEntityId": "line"}, map[string]any{"componentTypeId": "com.example.pump"}}})
	if items := both.body["entitySummaries"].([]any); len(items) != 1 {
		t.Fatalf("both filters %s", both.raw)
	}
	none := h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"filters": []any{map[string]any{"parentEntityId": "site"}, map[string]any{"componentTypeId": "com.example.pump"}}})
	if items := none.body["entitySummaries"].([]any); len(items) != 0 {
		t.Fatalf("filters must all match: %s", none.raw)
	}
	update := func(id string, body map[string]any) func() reply {
		return func() reply { return h.tm("PUT", "/workspaces/plant/entities/"+id, body) }
	}
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"own parent":        update("site", map[string]any{"parentEntityUpdate": map[string]any{"updateType": "UPDATE", "parentEntityId": "site"}}),
		"descendant parent": update("site", map[string]any{"parentEntityUpdate": map[string]any{"updateType": "UPDATE", "parentEntityId": "p1"}}),
		"missing parent":    update("site", map[string]any{"parentEntityUpdate": map[string]any{"updateType": "UPDATE", "parentEntityId": "ghost"}}),
		"update no parent":  update("site", map[string]any{"parentEntityUpdate": map[string]any{"updateType": "UPDATE"}}),
		"delete with id":    update("line", map[string]any{"parentEntityUpdate": map[string]any{"updateType": "DELETE", "parentEntityId": "site"}}),
		"create existing":   update("p1", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{"updateType": "CREATE", "componentTypeId": "plain"}}}),
		"change type":       update("p1", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{"componentTypeId": "plain"}}}),
		"drop required":     update("p1", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{"propertyUpdates": map[string]any{"serial": map[string]any{"updateType": "DELETE"}}}}}),
		"reset with value": update("p1", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{"propertyUpdates": map[string]any{
			"rpm": map[string]any{"updateType": "RESET_VALUE", "value": tmInt(1)}}}}}),
		"wrong value":  update("p1", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{"propertyUpdates": map[string]any{"rpm": map[string]any{"value": tmStr("x")}}}}}),
		"group update": update("p1", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{"propertyGroupUpdates": map[string]any{}}}}),
		"composite":    update("p1", map[string]any{"compositeComponentUpdates": map[string]any{}}),
		"name control": update("p1", map[string]any{"entityName": "a\x00"}),
		"delete children": func() reply {
			return h.tm("DELETE", "/workspaces/plant/entities/site", nil)
		},
	})
	h.tmRefused("ResourceNotFoundException", 404, map[string]func() reply{
		"update missing component": update("p1", map[string]any{"componentUpdates": map[string]any{"ghost": map[string]any{"description": "x"}}}),
		"delete missing component": update("p1", map[string]any{"componentUpdates": map[string]any{"ghost": map[string]any{"updateType": "DELETE"}}}),
		"missing entity":           update("ghost", map[string]any{"entityName": "x"}),
	})
	// rpm set, then reset: the default applies again.
	h.now = h.now.Add(time.Minute)
	set := h.tm("PUT", "/workspaces/plant/entities/p1", map[string]any{"entityName": "Pump one", "componentUpdates": map[string]any{
		"pump":  map[string]any{"description": "main", "propertyUpdates": map[string]any{"rpm": map[string]any{"value": tmInt(700)}}},
		"notes": map[string]any{"updateType": "CREATE", "componentTypeId": "plain", "propertyUpdates": map[string]any{"note": map[string]any{"value": tmStr("check seal")}}},
	}, "parentEntityUpdate": map[string]any{"updateType": "UPDATE", "parentEntityId": "site"}})
	expect(t, set, 200, "")
	if set.body["state"] != "UPDATING" || set.body["updateDateTime"] != json.Number(fmt.Sprintf("%d.345", tmClock.Add(time.Minute).Unix())) {
		t.Fatalf("set %s", set.raw)
	}
	value := func(prop string) any {
		r := h.tm("POST", "/workspaces/plant/entity-properties/value", map[string]any{"entityId": "p1", "componentName": "pump", "selectedProperties": []any{prop}})
		expect(t, r, 200, "")
		return r.body["propertyValues"].(map[string]any)[prop].(map[string]any)["propertyValue"]
	}
	if v := value("rpm").(map[string]any)["integerValue"]; v != json.Number("700") {
		t.Fatalf("rpm %v", v)
	}
	expect(t, h.tm("PUT", "/workspaces/plant/entities/p1", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{"propertyUpdates": map[string]any{"rpm": map[string]any{"updateType": "RESET_VALUE"}}}}}), 200, "")
	if v := value("rpm").(map[string]any)["integerValue"]; v != json.Number("1200") {
		t.Fatalf("rpm after reset %v", v)
	}
	got := h.tm("GET", "/workspaces/plant/entities/p1", nil)
	if got.body["entityName"] != "Pump one" || got.body["parentEntityId"] != "site" || got.body["components"].(map[string]any)["notes"] == nil ||
		got.body["components"].(map[string]any)["pump"].(map[string]any)["description"] != "main" {
		t.Fatalf("after update %s", got.raw)
	}
	expect(t, h.tm("PUT", "/workspaces/plant/entities/line", map[string]any{"parentEntityUpdate": map[string]any{"updateType": "DELETE"}}), 200, "")
	if got := h.tm("GET", "/workspaces/plant/entities/line", nil); got.body["parentEntityId"] != "$ROOT" {
		t.Fatalf("line %s", got.raw)
	}
	// A recursive delete removes the subtree; other entities stay.
	expect(t, h.tm("PUT", "/workspaces/plant/entities/line", map[string]any{"parentEntityUpdate": map[string]any{"updateType": "UPDATE", "parentEntityId": "site"}}), 200, "")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "other", "entityName": "Other"}), 200, "")
	removed := h.tm("DELETE", "/workspaces/plant/entities/site?isRecursive=true", nil)
	expect(t, removed, 200, "")
	if removed.body["state"] != "DELETING" {
		t.Fatalf("removed %s", removed.raw)
	}
	for _, id := range []string{"site", "line", "p1"} {
		expect(t, h.tm("GET", "/workspaces/plant/entities/"+id, nil), 404, "ResourceNotFoundException")
	}
	expect(t, h.tm("GET", "/workspaces/plant/entities/other", nil), 200, "")
	expect(t, h.tm("DELETE", "/workspaces/plant/entities/site", nil), 404, "ResourceNotFoundException")

	// The entity hierarchy may be 30 deep.
	parent := "$ROOT"
	for i := 1; i <= tmMaxEntityDepth; i++ {
		id := fmt.Sprint("level-", i)
		expect(t, h.tmEntity("plant", map[string]any{"entityId": id, "entityName": id, "parentEntityId": parent}), 200, "")
		parent = id
	}
	h.tmRefused("ServiceQuotaExceededException", 402, map[string]func() reply{
		"too deep": func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "deep", "parentEntityId": parent})
		},
	})
}

func TestIoTTwinMakerPropertyQueriesRefuseWhatTheyCannotAnswer(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "p1", "entityName": "P1", "components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump",
		"properties": map[string]any{"serial": map[string]any{"value": tmStr("S1")}}}}}), 200, "")
	query := func(body map[string]any) func() reply {
		return func() reply { return h.tm("POST", "/workspaces/plant/entity-properties/value", body) }
	}
	base := func(extra map[string]any) map[string]any {
		out := map[string]any{"entityId": "p1", "componentName": "pump", "selectedProperties": []any{"serial"}}
		for k, v := range extra {
			out[k] = v
		}
		return out
	}
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"type only":     query(map[string]any{"componentTypeId": "com.example.pump", "selectedProperties": []any{"serial"}}),
		"entity only":   query(map[string]any{"entityId": "p1", "selectedProperties": []any{"serial"}}),
		"path":          query(base(map[string]any{"componentPath": "pump/x"})),
		"group":         query(base(map[string]any{"propertyGroupName": "g"})),
		"tabular":       query(base(map[string]any{"tabularConditions": map[string]any{}})),
		"max results":   query(base(map[string]any{"maxResults": 5})),
		"next token":    query(base(map[string]any{"nextToken": "x"})),
		"unknown":       query(base(map[string]any{"selectedProperties": []any{"nope"}})),
		"type mismatch": query(base(map[string]any{"componentTypeId": "other"})),
		"list path": func() reply {
			return h.tm("POST", "/workspaces/plant/properties-list", map[string]any{"entityId": "p1", "componentPath": "x"})
		},
		"list no comp": func() reply {
			return h.tm("POST", "/workspaces/plant/properties-list", map[string]any{"entityId": "p1"})
		},
		"comps path": func() reply {
			return h.tm("POST", "/workspaces/plant/entities/p1/components-list", map[string]any{"componentPath": "x"})
		},
		"bad list token": func() reply {
			return h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"nextToken": "nope"})
		},
	})
	h.tmRefused("ResourceNotFoundException", 404, map[string]func() reply{
		"missing entity":    query(base(map[string]any{"entityId": "ghost"})),
		"missing component": query(base(map[string]any{"componentName": "ghost"})),
		"missing workspace": func() reply {
			return h.tm("POST", "/workspaces/none/entity-properties/value", base(nil))
		},
		"list props of missing component": func() reply {
			return h.tm("POST", "/workspaces/plant/properties-list", map[string]any{"entityId": "p1", "componentName": "ghost"})
		},
	})
	matching := query(base(map[string]any{"componentTypeId": "com.example.pump"}))()
	expect(t, matching, 200, "")
	ref := matching.body["propertyValues"].(map[string]any)["serial"].(map[string]any)["propertyReference"].(map[string]any)
	if ref["entityId"] != "p1" || ref["componentName"] != "pump" || ref["propertyName"] != "serial" {
		t.Fatalf("reference %v", ref)
	}
}

func TestIoTTwinMakerListsPageWithTheDocumentedDefault(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	props := map[string]any{}
	for i := range 30 {
		props[fmt.Sprintf("p%02d", i)] = map[string]any{"dataType": tmDT("STRING")}
	}
	expect(t, h.tmType("plant", "wide", map[string]any{"propertyDefinitions": props}), 200, "")
	for i := range 27 {
		expect(t, h.tmType("plant", fmt.Sprintf("t%02d", i), map[string]any{}), 200, "")
	}
	components := map[string]any{}
	for i := range 28 {
		components[fmt.Sprintf("c%02d", i)] = map[string]any{"componentTypeId": "wide"}
	}
	for i := range 30 {
		body := map[string]any{"entityId": fmt.Sprintf("e%02d", i), "entityName": "e"}
		if i == 0 {
			body["components"] = components
		}
		expect(t, h.tmEntity("plant", body), 200, "")
	}
	walk := func(path, member string, body map[string]any, key string) []string {
		var seen []string
		token := ""
		for page := 0; page < 40; page++ {
			request := map[string]any{}
			for k, v := range body {
				request[k] = v
			}
			if token != "" {
				request["nextToken"] = token
			}
			r := h.tm("POST", path, request)
			expect(t, r, 200, "")
			for _, item := range r.body[member].([]any) {
				seen = append(seen, item.(map[string]any)[key].(string))
			}
			next, _ := r.body["nextToken"].(string)
			if next == "" {
				return seen
			}
			token = next
		}
		t.Fatalf("%s did not end", path)
		return nil
	}
	first := h.tm("POST", "/workspaces/plant/entities-list", map[string]any{})
	if n := len(first.body["entitySummaries"].([]any)); n != tmDefaultPage || first.body["nextToken"] == nil {
		t.Fatalf("first page %d", n)
	}
	unique := func(items []string, want int) {
		t.Helper()
		seen := map[string]bool{}
		for _, item := range items {
			if seen[item] {
				t.Fatalf("%s repeats in %v", item, items)
			}
			seen[item] = true
		}
		if len(items) != want {
			t.Fatalf("got %d items, want %d: %v", len(items), want, items)
		}
	}
	unique(walk("/workspaces/plant/entities-list", "entitySummaries", map[string]any{}, "entityId"), 30)
	unique(walk("/workspaces/plant/entities-list", "entitySummaries", map[string]any{"maxResults": 4}, "entityId"), 30)
	unique(walk("/workspaces/plant/component-types-list", "componentTypeSummaries", map[string]any{"maxResults": 2}, "componentTypeId"), 28)
	unique(walk("/workspaces/plant/entities/e00/components-list", "componentSummaries", map[string]any{}, "componentName"), 28)
	unique(walk("/workspaces/plant/properties-list", "propertySummaries", map[string]any{"entityId": "e00", "componentName": "c00", "maxResults": 7}, "propertyName"), 30)
	types := h.tm("POST", "/workspaces/plant/component-types-list", map[string]any{"maxResults": 2})
	if types.body["maxResults"] != json.Number("2") || types.body["workspaceId"] != "plant" {
		t.Fatalf("types %s", types.raw)
	}
	// A token answers only the list it was issued for.
	token := first.body["nextToken"].(string)
	expect(t, h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"nextToken": token, "filters": []any{map[string]any{"parentEntityId": "$ROOT"}}}), 400, "ValidationException")
	expect(t, h.tm("POST", "/workspaces/plant/component-types-list", map[string]any{"nextToken": token}), 400, "ValidationException")
	expect(t, h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"nextToken": token[:16] + "!!"}), 400, "ValidationException")
}

func TestIoTTwinMakerAuthorizesTheDocumentedResourcesBeforeDisclosure(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "p1", "entityName": "P1", "components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump",
		"properties": map[string]any{"serial": map[string]any{"value": tmStr("S1")}}}}}), 200, "")
	expect(t, h.tm("POST", "/workspaces/plant/scenes", map[string]any{"sceneId": "floor", "contentLocation": "s3://bucket/floor.json"}), 200, "")
	ws := "arn:aws:iottwinmaker:us-east-1:000000000000:workspace/plant"
	ct, ent, scene := ws+"/component-type/com.example.pump", ws+"/entity/p1", ws+"/scene/floor"
	cases := []struct {
		action string
		arns   []string
		call   func() reply
	}{
		{"CreateComponentType", []string{ws}, func() reply { return h.tmType("plant", "new-type", map[string]any{}) }},
		{"GetComponentType", []string{ws, ct}, func() reply { return h.tm("GET", "/workspaces/plant/component-types/com.example.pump", nil) }},
		{"UpdateComponentType", []string{ws, ct}, func() reply {
			return h.tm("PUT", "/workspaces/plant/component-types/com.example.pump", map[string]any{"description": "d"})
		}},
		{"ListComponentTypes", []string{ws}, func() reply { return h.tm("POST", "/workspaces/plant/component-types-list", map[string]any{}) }},
		{"CreateEntity", []string{ws}, func() reply { return h.tmEntity("plant", map[string]any{"entityName": "n"}) }},
		{"GetEntity", []string{ws, ent}, func() reply { return h.tm("GET", "/workspaces/plant/entities/p1", nil) }},
		{"UpdateEntity", []string{ws, ent}, func() reply { return h.tm("PUT", "/workspaces/plant/entities/p1", map[string]any{"entityName": "x"}) }},
		{"ListEntities", []string{ws}, func() reply { return h.tm("POST", "/workspaces/plant/entities-list", map[string]any{}) }},
		{"ListComponents", []string{ws, ent}, func() reply { return h.tm("POST", "/workspaces/plant/entities/p1/components-list", map[string]any{}) }},
		{"ListProperties", []string{ws, ent}, func() reply {
			return h.tm("POST", "/workspaces/plant/properties-list", map[string]any{"entityId": "p1", "componentName": "pump"})
		}},
		{"GetPropertyValue", []string{ws, ent, ct}, func() reply {
			return h.tm("POST", "/workspaces/plant/entity-properties/value", map[string]any{"entityId": "p1", "componentName": "pump", "selectedProperties": []any{"serial"}})
		}},
		{"CreateScene", []string{ws}, func() reply {
			return h.tm("POST", "/workspaces/plant/scenes", map[string]any{"sceneId": "s2", "contentLocation": "s3://bucket/s2.json"})
		}},
		{"GetScene", []string{ws, scene}, func() reply { return h.tm("GET", "/workspaces/plant/scenes/floor", nil) }},
		{"ListScenes", []string{ws}, func() reply { return h.tm("POST", "/workspaces/plant/scenes-list", map[string]any{}) }},
		{"UpdateScene", []string{ws, scene}, func() reply { return h.tm("PUT", "/workspaces/plant/scenes/floor", map[string]any{"description": "d"}) }},
	}
	for _, c := range cases {
		h.policy.calls = nil
		r := c.call()
		if r.status != 200 {
			t.Fatalf("%s allowed: %d %s", c.action, r.status, r.raw)
		}
		var want []string
		for _, arn := range c.arns {
			want = append(want, "simulator-admin iottwinmaker:"+c.action+" "+arn)
		}
		if strings.Join(h.policy.calls, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s checked\n%s\nwant\n%s", c.action, strings.Join(h.policy.calls, "\n"), strings.Join(want, "\n"))
		}
		// An explicit deny on any one listed resource refuses the call and changes nothing.
		for _, arn := range c.arns {
			before := tmState(t, h.db)
			h.policy.deny["iottwinmaker:"+c.action+" "+arn] = true
			denied := c.call()
			delete(h.policy.deny, "iottwinmaker:"+c.action+" "+arn)
			expect(t, denied, 403, "AccessDeniedException")
			if denied.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" || tmState(t, h.db) != before {
				t.Fatalf("%s deny on %s: %s", c.action, arn, denied.raw)
			}
		}
	}
	// A denied caller learns nothing about a missing entity either.
	h.policy.deny["iottwinmaker:GetEntity "+ws+"/entity/ghost"] = true
	expect(t, h.tm("GET", "/workspaces/plant/entities/ghost", nil), 403, "AccessDeniedException")
	delete(h.policy.deny, "iottwinmaker:GetEntity "+ws+"/entity/ghost")
	authorize := h.engine.cfg.Authorize
	h.engine.cfg.Authorize = func(context.Context, string, string, string) (string, error) { return "implicitDeny", nil }
	before := tmState(t, h.db)
	for _, c := range cases {
		r := c.call()
		expect(t, r, 403, "AccessDeniedException")
		if r.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
			t.Fatalf("%s implicit %q", c.action, r.header.Get("X-Simulator-IAM-Decision"))
		}
	}
	if tmState(t, h.db) != before {
		t.Fatal("an implicit deny changed state")
	}
	h.engine.cfg.Authorize = authorize
	// The destructive calls last.
	for _, c := range []struct {
		action string
		arns   []string
		path   string
	}{
		{"DeleteEntity", []string{ws, ent}, "/workspaces/plant/entities/p1"},
		{"DeleteComponentType", []string{ws, ct}, "/workspaces/plant/component-types/com.example.pump"},
		{"DeleteScene", []string{ws, scene}, "/workspaces/plant/scenes/floor"},
	} {
		for _, arn := range c.arns {
			before := tmState(t, h.db)
			h.policy.deny["iottwinmaker:"+c.action+" "+arn] = true
			expect(t, h.tm("DELETE", c.path, nil), 403, "AccessDeniedException")
			delete(h.policy.deny, "iottwinmaker:"+c.action+" "+arn)
			if tmState(t, h.db) != before {
				t.Fatalf("denied %s changed state", c.action)
			}
		}
		h.policy.calls = nil
		expect(t, h.tm("DELETE", c.path, nil), 200, "")
		if len(h.policy.calls) != len(c.arns) {
			t.Fatalf("%s checked %v", c.action, h.policy.calls)
		}
	}
}

func TestIoTTwinMakerRegionsTeamsAndTagsAreIsolated(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "p1", "entityName": "P1", "tags": map[string]any{"team": "a"}, "components": map[string]any{"pump": map[string]any{
		"componentTypeId": "com.example.pump", "properties": map[string]any{"serial": map[string]any{"value": tmStr("S1")}}}}}), 200, "")
	expect(t, h.tmIn("ap-northeast-1", "GET", "/workspaces/plant/entities/p1", nil), 404, "ResourceNotFoundException")
	// CreateEntity models no ResourceNotFoundException.
	expect(t, h.tmIn("ap-northeast-1", "POST", "/workspaces/plant/entities", map[string]any{"entityName": "x"}), 400, "ValidationException")
	expect(t, h.tmIn("ap-northeast-1", "POST", "/workspaces/plant", map[string]any{}), 200, "")
	expect(t, h.tmIn("ap-northeast-1", "GET", "/workspaces/plant/entities/p1", nil), 404, "ResourceNotFoundException")
	tokyo := h.tmIn("ap-northeast-1", "POST", "/workspaces/plant/entities-list", map[string]any{})
	if items := tokyo.body["entitySummaries"].([]any); len(items) != 0 {
		t.Fatalf("tokyo %s", tokyo.raw)
	}
	east := "arn:aws:iottwinmaker:us-east-1:000000000000:workspace/plant/entity/p1"
	tags := h.tm("POST", "/tags-list", map[string]any{"resourceARN": east})
	if tags.body["tags"].(map[string]any)["team"] != "a" {
		t.Fatalf("tags %s", tags.raw)
	}
	expect(t, h.tm("POST", "/tags", map[string]any{"resourceARN": east, "tags": map[string]any{"env": "dev"}}), 200, "")
	typeARN := "arn:aws:iottwinmaker:us-east-1:000000000000:workspace/plant/component-type/com.example.pump"
	expect(t, h.tm("POST", "/tags", map[string]any{"resourceARN": typeARN, "tags": map[string]any{"env": "dev"}}), 200, "")
	before := tmState(t, h.db)
	expect(t, h.tmIn("ap-northeast-1", "POST", "/tags", map[string]any{"resourceARN": east, "tags": map[string]any{"x": "y"}}), 404, "ResourceNotFoundException")
	expect(t, h.tmIn("ap-northeast-1", "DELETE", "/tags?resourceARN="+url.QueryEscape(east)+"&tagKeys=team", nil), 404, "ResourceNotFoundException")
	other := strings.Replace(east, "000000000000", "111111111111", 1)
	expect(t, h.tm("POST", "/tags", map[string]any{"resourceARN": other, "tags": map[string]any{"x": "y"}}), 404, "ResourceNotFoundException")
	if tmState(t, h.db) != before {
		t.Fatal("a foreign ARN changed state")
	}
	// The workspace keeps its component types and entities from deletion.
	expect(t, h.tm("DELETE", "/workspaces/plant", nil), 400, "ValidationException")
	expect(t, h.tm("DELETE", "/workspaces/plant/entities/p1", nil), 200, "")
	expect(t, h.tm("DELETE", "/workspaces/plant", nil), 400, "ValidationException")
	expect(t, h.tm("DELETE", "/workspaces/plant/component-types/com.example.pump", nil), 200, "")
	expect(t, h.tm("DELETE", "/workspaces/plant", nil), 200, "")
	expect(t, h.tmIn("ap-northeast-1", "GET", "/workspaces/plant", nil), 200, "")
}

func TestIoTTwinMakerStateSurvivesRestartAndReadsRowsOfThePreviousRelease(t *testing.T) {
	h := newTM(t)
	// The generic catalog of the previous release stored these documents.
	for _, stmt := range []string{
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('iottwinmaker','us-east-1','workspace','','legacy','legacy','arn:aws:iottwinmaker:us-east-1:000000000000:workspace/legacy','{"arn":"arn:aws:iottwinmaker:us-east-1:000000000000:workspace/legacy","creationDateTime":"2026-01-02T03:04:05.678Z","description":"old","linkedServices":[],"role":"arn:aws:iam::000000000000:role/twin","s3Location":"arn:aws:s3:::twin","updateDateTime":"2026-01-02T03:04:05.678Z","workspaceId":"legacy"}','{"team":"a"}',5,1)`,
		`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('iottwinmaker','us-east-1','scene','legacy','floor','floor','arn:aws:iottwinmaker:us-east-1:000000000000:workspace/legacy/scene/floor','{"arn":"arn:aws:iottwinmaker:us-east-1:000000000000:workspace/legacy/scene/floor","contentLocation":"s3://twin/floor.json","creationDateTime":"2026-01-02T03:04:05.678Z","sceneId":"floor","updateDateTime":"2026-01-02T03:04:05.678Z","workspaceId":"legacy"}','{}',6,1)`,
	} {
		if _, err := h.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	h.tmPump("legacy")
	expect(t, h.tmEntity("legacy", map[string]any{"entityId": "p1", "entityName": "P1", "components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump",
		"properties": map[string]any{"serial": map[string]any{"value": tmStr("S1")}}}}}), 200, "")
	restarted, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{iotTwinMaker})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = restarted
	got := h.tm("GET", "/workspaces/legacy/entities/p1", nil)
	expect(t, got, 200, "")
	if got.body["components"].(map[string]any)["pump"].(map[string]any)["properties"].(map[string]any)["serial"].(map[string]any)["value"].(map[string]any)["stringValue"] != "S1" {
		t.Fatalf("after restart %s", got.raw)
	}
	if ws := h.tm("GET", "/workspaces/legacy", nil); ws.body["description"] != "old" || ws.body["creationDateTime"] != json.Number("1767323045.678") {
		t.Fatalf("legacy workspace %s", ws.raw)
	}
	expect(t, h.tm("GET", "/workspaces/legacy/scenes/floor", nil), 200, "")
	expect(t, h.tm("DELETE", "/workspaces/legacy", nil), 400, "ValidationException")

	// A database that already holds more workspaces than the documented quota keeps them.
	for i := range 16 {
		if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('iottwinmaker','us-east-1','workspace','',?,?,?,'{}','{}',?,1)`,
			fmt.Sprint("w", i), fmt.Sprint("w", i), fmt.Sprint("arn:aws:iottwinmaker:us-east-1:000000000000:workspace/w", i), 100+i); err != nil {
			t.Fatal(err)
		}
	}
	listed := h.tm("POST", "/workspaces-list", map[string]any{"maxResults": 50})
	if n := len(listed.body["workspaceSummaries"].([]any)); n != 17 {
		t.Fatalf("workspaces %d", n)
	}
	expect(t, h.tm("POST", "/workspaces/one-more", map[string]any{}), 402, "ServiceQuotaExceededException")
}

func TestIoTTwinMakerWorkspaceQuotaIsTheDocumentedFifteen(t *testing.T) {
	h := newTM(t)
	for i := range 15 {
		h.tmWorkspace(fmt.Sprint("ws", i))
	}
	expect(t, h.tm("POST", "/workspaces/ws15", map[string]any{}), 402, "ServiceQuotaExceededException")
	expect(t, h.tmIn("ap-northeast-1", "POST", "/workspaces/ws15", map[string]any{}), 200, "")
}

func TestIoTTwinMakerConcurrentEntityWritesNeverFail(t *testing.T) {
	h := newTM(t)
	h.faults = nil // Requests run at the same time.
	h.tmWorkspace("plant")
	h.tmPump("plant")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "shared", "entityName": "Shared", "components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump",
		"properties": map[string]any{"serial": map[string]any{"value": tmStr("S")}}}}}), 200, "")
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	send := func(method, path string, body any) {
		data, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		sign(req, "iottwinmaker", "us-east-1")
		recorder := httptest.NewRecorder()
		h.engine.ServeHTTP(recorder, req)
		if recorder.Code >= 500 || recorder.Code != http.StatusOK && recorder.Code != http.StatusConflict {
			select {
			case failures <- fmt.Sprint(method, " ", path, " ", recorder.Code, " ", recorder.Body.String()):
			default:
			}
		}
	}
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			send("POST", "/workspaces/plant/entities", map[string]any{"entityId": fmt.Sprint("e", i%8), "entityName": "e", "parentEntityId": "shared"})
			send("PUT", "/workspaces/plant/entities/shared", map[string]any{"componentUpdates": map[string]any{"pump": map[string]any{"propertyUpdates": map[string]any{"rpm": map[string]any{"value": tmInt(i)}}}}})
			send("PUT", "/workspaces/plant/component-types/com.example.pump", map[string]any{"description": fmt.Sprint("d", i)})
		}()
	}
	wg.Wait()
	close(failures)
	for failure := range failures {
		t.Fatal(failure)
	}
	listed := h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"filters": []any{map[string]any{"parentEntityId": "shared"}}})
	if n := len(listed.body["entitySummaries"].([]any)); n != 8 {
		t.Fatalf("children %d", n)
	}
}

func TestIoTTwinMakerWritesAreAtomicUnderStorageFaults(t *testing.T) {
	for _, step := range []struct {
		name, method, path string
		body               any
	}{
		{"CreateEntity", "POST", "/workspaces/plant/entities", map[string]any{"entityId": "p2", "entityName": "P2", "parentEntityId": "p1", "components": map[string]any{"pump": map[string]any{
			"componentTypeId": "com.example.pump", "properties": map[string]any{"serial": map[string]any{"value": tmStr("S2")}}}}}},
		{"UpdateComponentType", "PUT", "/workspaces/plant/component-types/com.example.pump", map[string]any{"description": "new"}},
		{"DeleteEntityRecursive", "DELETE", "/workspaces/plant/entities/root?isRecursive=true", nil},
	} {
		t.Run(step.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return tmClock }}, []*Service{iotTwinMaker})
				if err != nil {
					t.Fatal(err)
				}
				serve := func(ctx context.Context, method, path string, body any) int {
					var data []byte
					if body != nil {
						data, _ = json.Marshal(body)
					}
					req := httptest.NewRequest(method, path, bytes.NewReader(data)).WithContext(ctx)
					sign(req, "iottwinmaker", "us-east-1")
					recorder := httptest.NewRecorder()
					e.ServeHTTP(recorder, req)
					return recorder.Code
				}
				for _, prep := range []struct {
					method, path string
					body         any
				}{
					{"POST", "/workspaces/plant", map[string]any{}},
					{"POST", "/workspaces/plant/component-types/com.example.pump", map[string]any{"propertyDefinitions": map[string]any{"serial": map[string]any{"dataType": tmDT("STRING")}}}},
					{"POST", "/workspaces/plant/entities", map[string]any{"entityId": "root", "entityName": "Root"}},
					{"POST", "/workspaces/plant/entities", map[string]any{"entityId": "p1", "entityName": "P1", "parentEntityId": "root"}},
				} {
					if code := serve(context.Background(), prep.method, prep.path, prep.body); code != 200 {
						t.Fatalf("prepare %s %d", prep.path, code)
					}
				}
				return func(ctx context.Context) error {
					if code := serve(ctx, step.method, step.path, step.body); code != 200 {
						return fmt.Errorf("status %d", code)
					}
					return nil
				}
			}
			t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
		})
	}
}

func TestIoTTwinMakerDataPlaneOperationsWithoutAnEngineStayUnimplemented(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	for _, c := range [][2]string{
		{"POST", "/workspaces/plant/entity-properties"},
		{"POST", "/workspaces/plant/entity-properties/history"},
		{"POST", "/queries/execution"},
		{"POST", "/workspaces/plant/sync-jobs/SITEWISE"},
		{"GET", "/pricingplan"},
		{"POST", "/metadata-transfer-jobs"},
	} {
		expect(t, h.tm(c[0], c[1], map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestIoTTwinMakerDamagedRowsAreReportedNotGuessed(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "p1", "entityName": "P1", "components": map[string]any{"pump": map[string]any{"componentTypeId": "com.example.pump",
		"properties": map[string]any{"serial": map[string]any{"value": tmStr("S1")}}}}}), 200, "")
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document='[1]' WHERE kind='componentType'"); err != nil {
		t.Fatal(err)
	}
	before := tmState(t, h.db)
	expect(t, h.tm("GET", "/workspaces/plant/entities/p1", nil), 500, "")
	expect(t, h.tm("POST", "/workspaces/plant/entities", map[string]any{"entityName": "x"}), 500, "")
	if tmState(t, h.db) != before {
		t.Fatal("a damaged row was changed")
	}
}

func TestIoTTwinMakerQuotasAndBoundsAreEnforcedAtTheirLimits(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	// 800 properties per component type, counting inherited ones.
	defs := func(prefix string, n int) map[string]any {
		out := map[string]any{}
		for i := range n {
			out[fmt.Sprint(prefix, i)] = map[string]any{"dataType": tmDT("STRING")}
		}
		return out
	}
	expect(t, h.tmType("plant", "big", map[string]any{"propertyDefinitions": defs("a", 500)}), 200, "")
	h.tmRefused("ServiceQuotaExceededException", 402, map[string]func() reply{
		"direct": func() reply {
			return h.tmType("plant", "huge", map[string]any{"propertyDefinitions": defs("b", tmMaxProperties+1)})
		},
		"inherited": func() reply {
			return h.tmType("plant", "child", map[string]any{"extendsFrom": []any{"big"}, "propertyDefinitions": defs("c", 301)})
		},
	})
	expect(t, h.tmType("plant", "child", map[string]any{"extendsFrom": []any{"big"}, "propertyDefinitions": defs("c", 300)}), 200, "")
	// Data types may nest 8 levels below the property.
	nest := func(levels int) map[string]any {
		dt := tmDT("STRING")
		for range levels {
			dt = map[string]any{"type": "LIST", "nestedType": dt}
		}
		return dt
	}
	expect(t, h.tmType("plant", "nested", map[string]any{"propertyDefinitions": map[string]any{"n": map[string]any{"dataType": nest(8)}}}), 200, "")
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"too nested": func() reply {
			return h.tmType("plant", "deep", map[string]any{"propertyDefinitions": map[string]any{"n": map[string]any{"dataType": nest(9)}}})
		},
		"empty filter": func() reply {
			return h.tm("POST", "/workspaces/plant/component-types-list", map[string]any{"filters": []any{map[string]any{}}})
		},
		"empty entity filter": func() reply {
			return h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"filters": []any{map[string]any{}}})
		},
		"entity filter two members": func() reply {
			return h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"filters": []any{map[string]any{"parentEntityId": "$ROOT", "externalId": "x"}}})
		},
		"update bad definition": func() reply {
			return h.tm("PUT", "/workspaces/plant/component-types/big", map[string]any{"propertyDefinitions": map[string]any{"x": map[string]any{}}})
		},
		"update parent twice": func() reply {
			return h.tm("PUT", "/workspaces/plant/component-types/child", map[string]any{"extendsFrom": []any{"big", "big"}})
		},
		"update control": func() reply {
			return h.tm("PUT", "/workspaces/plant/component-types/big", map[string]any{"description": "a\x00"})
		},
		"forged token": func() reply {
			return h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"nextToken": pageDigest("ListEntities", "us-east-1", "plant\x00null") + "YWJj"})
		},
	})
	expect(t, h.tm("GET", "/workspaces/none/component-types/big", nil), 404, "ResourceNotFoundException")
	expect(t, h.tm("POST", "/workspaces/none/component-types-list", map[string]any{}), 400, "ValidationException")

	// The per-workspace quotas for component types and entities count stored rows.
	tx, err := h.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	insert := func(kind, id string, seq int) {
		arn := "arn:aws:iottwinmaker:us-east-1:000000000000:workspace/plant/" + map[string]string{"componentType": "component-type", "entity": "entity"}[kind] + "/" + id
		doc := `{"parentEntityId":"$ROOT","components":{},"propertyDefinitions":{},"extendsFrom":[]}`
		if _, err := tx.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('iottwinmaker','us-east-1',?,'plant',?,?,?,?,'{}',?,1)`,
			kind, id, id, arn, doc, seq); err != nil {
			t.Fatal(err)
		}
	}
	for i := range tmMaxEntities - 1 {
		insert("entity", fmt.Sprint("bulk-", i), 1000+i)
	}
	for i := range tmMaxComponentTypes - 3 { // with big, child and nested
		insert("componentType", fmt.Sprint("bulk-", i), 100000+i)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "last", "entityName": "last"}), 200, "")
	h.tmRefused("ServiceQuotaExceededException", 402, map[string]func() reply{
		"entities":        func() reply { return h.tmEntity("plant", map[string]any{"entityName": "over"}) },
		"component types": func() reply { return h.tmType("plant", "over", map[string]any{}) },
	})
}

func TestIoTTwinMakerComponentCreateUpdatesValidateLikeCreateEntity(t *testing.T) {
	h := newTM(t)
	h.tmWorkspace("plant")
	h.tmPump("plant")
	expect(t, h.tmType("plant", "plain", map[string]any{"propertyDefinitions": map[string]any{"note": map[string]any{"dataType": tmDT("STRING")}}}), 200, "")
	expect(t, h.tmEntity("plant", map[string]any{"entityId": "e1", "entityName": "E", "components": map[string]any{"doc": map[string]any{"componentTypeId": "plain", "description": "Docs"}}}), 200, "")
	update := func(body map[string]any) func() reply {
		return func() reply {
			return h.tm("PUT", "/workspaces/plant/entities/e1", map[string]any{"componentUpdates": body})
		}
	}
	h.tmRefused("ValidationException", 400, map[string]func() reply{
		"create without type": update(map[string]any{"x": map[string]any{"updateType": "CREATE"}}),
		"create bad property": update(map[string]any{"x": map[string]any{"updateType": "CREATE", "componentTypeId": "plain", "propertyUpdates": map[string]any{"note": map[string]any{"updateType": "DELETE"}}}}),
		"create bad value":    update(map[string]any{"x": map[string]any{"updateType": "CREATE", "componentTypeId": "plain", "propertyUpdates": map[string]any{"note": map[string]any{"value": tmInt(1)}}}}),
		"create control":      update(map[string]any{"x": map[string]any{"updateType": "CREATE", "componentTypeId": "plain", "description": "a\x00"}}),
		"update control":      update(map[string]any{"doc": map[string]any{"description": "a\x00"}}),
		"create missing req":  update(map[string]any{"p": map[string]any{"updateType": "CREATE", "componentTypeId": "com.example.pump"}}),
		"create entity control": func() reply {
			return h.tmEntity("plant", map[string]any{"entityName": "x", "components": map[string]any{"d": map[string]any{"componentTypeId": "plain", "description": "a\x00"}}})
		},
	})
	comps := h.tm("POST", "/workspaces/plant/entities/e1/components-list", map[string]any{})
	if items := comps.body["componentSummaries"].([]any); len(items) != 1 || items[0].(map[string]any)["description"] != "Docs" {
		t.Fatalf("components %s", comps.raw)
	}
	expect(t, h.tm("PUT", "/workspaces/plant/entities/e1", map[string]any{"componentUpdates": map[string]any{"more": map[string]any{"updateType": "CREATE", "componentTypeId": "plain", "description": "More"}}}), 200, "")
	got := h.tm("GET", "/workspaces/plant/entities/e1", nil)
	if got.body["components"].(map[string]any)["more"].(map[string]any)["description"] != "More" {
		t.Fatalf("created component %s", got.raw)
	}
	none := h.tm("POST", "/workspaces/plant/entities-list", map[string]any{"filters": []any{map[string]any{"externalId": "nothing"}}})
	if items := none.body["entitySummaries"].([]any); len(items) != 0 {
		t.Fatalf("externalId filter %s", none.raw)
	}
}
