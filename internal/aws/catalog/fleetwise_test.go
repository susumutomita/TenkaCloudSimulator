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
	"sync"
	"testing"
	"time"
)

const fwPrefix = "arn:aws:iotfleetwise:us-east-1:000000000000:"

func fwHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, iotFleetWise, iotCore)
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return h
}

func (h *harness) fw(op string, input map[string]any) reply {
	h.t.Helper()
	return h.json1("iotfleetwise", op, input)
}

func fwSensor(fqn string) map[string]any {
	return map[string]any{"sensor": map[string]any{"fullyQualifiedName": fqn, "dataType": "DOUBLE", "unit": "km/h"}}
}

func fwAttribute(fqn string) map[string]any {
	return map[string]any{"attribute": map[string]any{"fullyQualifiedName": fqn, "dataType": "STRING"}}
}

func fwBranch(fqn string) map[string]any {
	return map[string]any{"branch": map[string]any{"fullyQualifiedName": fqn}}
}

func fwCAN(fqn string, id int) map[string]any {
	return map[string]any{"fullyQualifiedName": fqn, "type": "CAN_SIGNAL", "interfaceId": "can0",
		"canSignal": map[string]any{"messageId": id, "isBigEndian": false, "isSigned": false, "startBit": 0, "offset": 0, "factor": 1, "length": 8}}
}

var fwCANInterface = map[string]any{"interfaceId": "can0", "type": "CAN_INTERFACE", "canInterface": map[string]any{"name": "can0"}}

// fwVehicleSetup stores a catalog with Vehicle.Speed, Vehicle.Rpm and
// Vehicle.Make, an ACTIVE model and decoder manifest, and returns their ARNs.
func (h *harness) fwVehicleSetup() (string, string, string) {
	h.t.Helper()
	catalog := h.fw("CreateSignalCatalog", map[string]any{"name": "cat", "nodes": []any{fwBranch("Vehicle"), fwSensor("Vehicle.Speed"), fwSensor("Vehicle.Rpm"), fwAttribute("Vehicle.Make")}})
	expect(h.t, catalog, 200, "")
	model := h.fw("CreateModelManifest", map[string]any{"name": "car", "signalCatalogArn": catalog.body["arn"], "nodes": []any{"Vehicle.Speed", "Vehicle.Rpm", "Vehicle.Make"}})
	expect(h.t, model, 200, "")
	expect(h.t, h.fw("UpdateModelManifest", map[string]any{"name": "car", "status": "ACTIVE"}), 200, "")
	decoder := h.fw("CreateDecoderManifest", map[string]any{"name": "car-can", "modelManifestArn": model.body["arn"], "networkInterfaces": []any{fwCANInterface},
		"signalDecoders": []any{fwCAN("Vehicle.Speed", 1), fwCAN("Vehicle.Rpm", 2)}})
	expect(h.t, decoder, 200, "")
	expect(h.t, h.fw("UpdateDecoderManifest", map[string]any{"name": "car-can", "status": "ACTIVE"}), 200, "")
	return str(catalog.body["arn"]), str(model.body["arn"]), str(decoder.body["arn"])
}

func TestFleetWiseVehicleFleetAndCampaignLifecycle(t *testing.T) {
	h := fwHarness(t)
	catalog, model, decoder := h.fwVehicleSetup()
	got := h.fw("GetSignalCatalog", map[string]any{"name": "cat"})
	expect(t, got, 200, "")
	if counts := got.body["nodeCounts"].(map[string]any); counts["totalNodes"] != json.Number("4") || counts["totalSensors"] != json.Number("2") || counts["totalBranches"] != json.Number("1") {
		t.Fatalf("counts %s", got.raw)
	}
	vehicle := h.fw("CreateVehicle", map[string]any{"vehicleName": "car-1", "modelManifestArn": model, "decoderManifestArn": decoder, "attributes": map[string]any{"Vehicle.Make": "Example"}})
	expect(t, vehicle, 200, "")
	if vehicle.body["arn"] != fwPrefix+"vehicle/car-1" || vehicle.body["thingArn"] != "arn:aws:iot:us-east-1:000000000000:thing/car-1" {
		t.Fatalf("vehicle %s", vehicle.raw)
	}
	expect(t, h.rest("iot", "GET", "/things/car-1", nil), 200, "")
	fleet := h.fw("CreateFleet", map[string]any{"fleetId": "north", "signalCatalogArn": catalog})
	expect(t, fleet, 200, "")
	expect(t, h.fw("AssociateVehicleFleet", map[string]any{"vehicleName": "car-1", "fleetId": "north"}), 200, "")
	if got := h.fw("ListVehiclesInFleet", map[string]any{"fleetId": "north"}); fmt.Sprint(got.body["vehicles"]) != "[car-1]" {
		t.Fatalf("fleet vehicles %s", got.raw)
	}
	if got := h.fw("ListFleetsForVehicle", map[string]any{"vehicleName": "car-1"}); fmt.Sprint(got.body["fleets"]) != "[north]" {
		t.Fatalf("vehicle fleets %s", got.raw)
	}
	expect(t, h.fw("DeleteFleet", map[string]any{"fleetId": "north"}), 400, "ValidationException")
	campaign := h.fw("CreateCampaign", map[string]any{"name": "speed", "signalCatalogArn": catalog, "targetArn": fleet.body["arn"],
		"collectionScheme":       map[string]any{"timeBasedCollectionScheme": map[string]any{"periodMs": 10000}},
		"signalsToCollect":       []any{map[string]any{"name": "Vehicle.Speed", "maxSampleCount": 10}},
		"dataDestinationConfigs": []any{map[string]any{"s3Config": map[string]any{"bucketArn": "arn:aws:s3:::fleet-data"}}}})
	expect(t, campaign, 200, "")
	c := h.fw("GetCampaign", map[string]any{"name": "speed"})
	if c.body["status"] != "WAITING_FOR_APPROVAL" || c.body["compression"] != "SNAPPY" || c.body["targetArn"] != fleet.body["arn"] {
		t.Fatalf("campaign %s", c.raw)
	}
	status := h.fw("GetVehicleStatus", map[string]any{"vehicleName": "car-1"})
	if !strings.Contains(status.raw, `"status":"CREATED"`) {
		t.Fatalf("vehicle status %s", status.raw)
	}
	approved := h.fw("UpdateCampaign", map[string]any{"name": "speed", "action": "APPROVE"})
	if approved.body["status"] != "RUNNING" {
		t.Fatalf("approve %s", approved.raw)
	}
	expect(t, h.fw("UpdateCampaign", map[string]any{"name": "speed", "action": "RESUME"}), 400, "ValidationException")
	expect(t, h.fw("UpdateCampaign", map[string]any{"name": "speed", "action": "SUSPEND"}), 200, "")
	expect(t, h.fw("DeleteCampaign", map[string]any{"name": "speed"}), 200, "")
	expect(t, h.fw("DisassociateVehicleFleet", map[string]any{"vehicleName": "car-1", "fleetId": "north"}), 200, "")
	expect(t, h.fw("DeleteFleet", map[string]any{"fleetId": "north"}), 200, "")
	expect(t, h.fw("DeleteDecoderManifest", map[string]any{"name": "car-can"}), 400, "ConflictException")
	expect(t, h.fw("DeleteVehicle", map[string]any{"vehicleName": "car-1"}), 200, "")
	expect(t, h.fw("DeleteDecoderManifest", map[string]any{"name": "car-can"}), 200, "")
	expect(t, h.fw("DeleteModelManifest", map[string]any{"name": "car"}), 200, "")
	expect(t, h.fw("DeleteSignalCatalog", map[string]any{"name": "cat"}), 200, "")
}

func fwCode(t *testing.T, r reply, status int, code string, members ...string) {
	t.Helper()
	expect(t, r, status, code)
	for _, member := range members {
		if r.body[member] == nil {
			t.Fatalf("%s lacks %s: %s", code, member, r.raw)
		}
	}
}

func TestFleetWiseSignalCatalogNodes(t *testing.T) {
	h := fwHarness(t)
	for name, nodes := range map[string][]any{
		"struct":      {map[string]any{"struct": map[string]any{"fullyQualifiedName": "Types.Camera"}}},
		"property":    {map[string]any{"property": map[string]any{"fullyQualifiedName": "Types.Camera.Fps", "dataType": "INT32"}}},
		"struct type": {map[string]any{"sensor": map[string]any{"fullyQualifiedName": "Vehicle.Cam", "dataType": "STRUCT"}}},
		"struct name": {map[string]any{"sensor": map[string]any{"fullyQualifiedName": "Vehicle.Cam", "dataType": "INT8", "structFullyQualifiedName": "Types.Camera"}}},
		"two kinds":   {map[string]any{"sensor": map[string]any{"fullyQualifiedName": "A", "dataType": "INT8"}, "branch": map[string]any{"fullyQualifiedName": "B"}}},
		"control":     {map[string]any{"sensor": map[string]any{"fullyQualifiedName": "Vehicle.Speed", "dataType": "INT8", "unit": "km\u0000h"}}},
	} {
		r := h.fw("CreateSignalCatalog", map[string]any{"name": "cat", "nodes": nodes})
		expect(t, r, 400, "ValidationException")
		_ = name
	}
	fwCode(t, h.fw("CreateSignalCatalog", map[string]any{"name": "cat", "nodes": []any{fwSensor("A.B"), fwSensor("A.B")}}), 400, "InvalidNodeException", "invalidNodes", "reason")
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE service='iotfleetwise'"); n != 0 {
		t.Fatalf("a refused catalog was stored: %d", n)
	}
	created := h.fw("CreateSignalCatalog", map[string]any{"name": "cat", "nodes": []any{fwBranch("Vehicle"), fwSensor("Vehicle.Speed"), fwAttribute("Vehicle.Make")}})
	expect(t, created, 200, "")
	fwCode(t, h.fw("CreateSignalCatalog", map[string]any{"name": "second"}), 400, "LimitExceededException", "resourceId", "resourceType")
	model := h.fw("CreateModelManifest", map[string]any{"name": "car", "signalCatalogArn": created.body["arn"], "nodes": []any{"Vehicle.Speed"}})
	expect(t, model, 200, "")
	update := func(in map[string]any) reply {
		in["name"] = "cat"
		return h.fw("UpdateSignalCatalog", in)
	}
	fwCode(t, update(map[string]any{"nodesToRemove": []any{"Vehicle.Speed"}}), 400, "InvalidNodeException", "reason")
	fwCode(t, update(map[string]any{"nodesToRemove": []any{"Vehicle.Gone"}}), 400, "InvalidNodeException")
	fwCode(t, update(map[string]any{"nodesToAdd": []any{fwSensor("Vehicle.Speed")}}), 400, "InvalidNodeException")
	fwCode(t, update(map[string]any{"nodesToUpdate": []any{fwSensor("Vehicle.Gone")}}), 400, "InvalidNodeException")
	fwCode(t, update(map[string]any{"nodesToUpdate": []any{fwAttribute("Vehicle.Speed")}}), 400, "InvalidNodeException")
	expect(t, update(map[string]any{"nodesToAdd": []any{fwSensor("Vehicle.Rpm")}, "nodesToRemove": []any{"Vehicle.Rpm"}}), 400, "ValidationException")
	h.now = h.now.Add(time.Minute)
	expect(t, update(map[string]any{"description": "Body signals", "nodesToAdd": []any{fwSensor("Vehicle.Rpm"), fwSensor("Vehicle.Fuel")},
		"nodesToUpdate": []any{map[string]any{"sensor": map[string]any{"fullyQualifiedName": "Vehicle.Speed", "dataType": "FLOAT", "unit": "m/s"}}},
		"nodesToRemove": []any{"Vehicle.Make"}}), 200, "")
	got := h.fw("GetSignalCatalog", map[string]any{"name": "cat"})
	counts := got.body["nodeCounts"].(map[string]any)
	if counts["totalNodes"] != json.Number("4") || counts["totalSensors"] != json.Number("3") || counts["totalAttributes"] != json.Number("0") || got.body["description"] != "Body signals" ||
		got.body["lastModificationTime"].(json.Number).String() != "1793966460.123" {
		t.Fatalf("catalog %s", got.raw)
	}
	sensors := h.fw("ListSignalCatalogNodes", map[string]any{"name": "cat", "signalNodeType": "SENSOR"})
	if !strings.Contains(sensors.raw, `"unit":"m/s"`) || strings.Count(sensors.raw, `"sensor"`) != 3 || strings.Contains(sensors.raw, "branch") {
		t.Fatalf("sensors %s", sensors.raw)
	}
	var names []string
	in := map[string]any{"name": "cat", "maxResults": 3}
	for {
		page := h.fw("ListSignalCatalogNodes", in)
		expect(t, page, 200, "")
		for _, node := range page.body["nodes"].([]any) {
			for _, body := range node.(map[string]any) {
				names = append(names, str(body.(map[string]any)["fullyQualifiedName"]))
			}
		}
		token, ok := page.body["nextToken"].(string)
		if !ok {
			break
		}
		expect(t, h.fw("ListSignalCatalogNodes", map[string]any{"name": "cat", "maxResults": 3, "signalNodeType": "BRANCH", "nextToken": token}), 400, "ValidationException")
		in = map[string]any{"name": "cat", "maxResults": 3, "nextToken": token}
	}
	if strings.Join(names, ",") != "Vehicle,Vehicle.Speed,Vehicle.Rpm,Vehicle.Fuel" {
		t.Fatalf("pages %v", names)
	}
	if got := h.fw("ListSignalCatalogNodes", map[string]any{"name": "cat", "signalNodeType": "CUSTOM_STRUCT"}); len(got.body["nodes"].([]any)) != 0 {
		t.Fatalf("custom structs %s", got.raw)
	}
	fwCode(t, h.fw("ListSignalCatalogNodes", map[string]any{"name": "missing"}), 400, "ResourceNotFoundException", "resourceId", "resourceType")
	fwCode(t, h.fw("UpdateSignalCatalog", map[string]any{"name": "missing", "description": "d"}), 400, "ResourceNotFoundException", "resourceId", "resourceType")
	fwCode(t, h.fw("DeleteSignalCatalog", map[string]any{"name": "cat"}), 400, "ConflictException", "resource", "resourceType")
	// The documented node limit counts the stored nodes.
	var id string
	if err := h.db.QueryRow("SELECT id FROM aws_catalog_resources WHERE kind='signalCatalog'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_fleetwise_nodes(owner, fqn, kind, node) SELECT '%s', 'Fill.N'||i, 'branch', '{"fullyQualifiedName":"Fill"}' FROM n`, fwMaxCatalogNodes-5, id))
	expect(t, update(map[string]any{"nodesToAdd": []any{fwSensor("Vehicle.Last")}}), 200, "")
	fwCode(t, update(map[string]any{"nodesToAdd": []any{fwSensor("Vehicle.Over")}}), 400, "LimitExceededException", "resourceId")
}

func TestFleetWiseModelAndDecoderManifestRules(t *testing.T) {
	h := fwHarness(t)
	catalog := h.fw("CreateSignalCatalog", map[string]any{"name": "cat", "nodes": []any{fwSensor("Vehicle.Speed"), fwSensor("Vehicle.Rpm"), fwAttribute("Vehicle.Make")}})
	fwCode(t, h.fw("CreateModelManifest", map[string]any{"name": "car", "signalCatalogArn": catalog.body["arn"], "nodes": []any{"Vehicle.Gone"}}), 400, "InvalidSignalsException", "invalidSignals")
	expect(t, h.fw("CreateModelManifest", map[string]any{"name": "car", "signalCatalogArn": catalog.body["arn"], "nodes": []any{"Vehicle.Speed", "Vehicle.Speed"}}), 400, "ValidationException")
	fwCode(t, h.fw("CreateModelManifest", map[string]any{"name": "car", "signalCatalogArn": fwPrefix + "signal-catalog/none", "nodes": []any{}}), 400, "ResourceNotFoundException", "resourceId")
	model := h.fw("CreateModelManifest", map[string]any{"name": "car", "signalCatalogArn": catalog.body["arn"], "nodes": []any{"Vehicle.Speed", "Vehicle.Make"}})
	expect(t, model, 200, "")
	if got := h.fw("GetModelManifest", map[string]any{"name": "car"}); got.body["status"] != "DRAFT" || got.body["signalCatalogArn"] != catalog.body["arn"] {
		t.Fatalf("model %s", got.raw)
	}
	expect(t, h.fw("UpdateModelManifest", map[string]any{"name": "car", "status": "INVALID"}), 400, "ValidationException")
	fwCode(t, h.fw("UpdateModelManifest", map[string]any{"name": "car", "nodesToRemove": []any{"Vehicle.Rpm"}}), 400, "InvalidSignalsException")
	fwCode(t, h.fw("UpdateModelManifest", map[string]any{"name": "car", "nodesToAdd": []any{"Vehicle.Speed"}}), 400, "InvalidSignalsException")
	expect(t, h.fw("UpdateModelManifest", map[string]any{"name": "car", "nodesToAdd": []any{"Vehicle.Rpm"}, "nodesToRemove": []any{"Vehicle.Make"}, "description": "Car"}), 200, "")
	nodes := h.fw("ListModelManifestNodes", map[string]any{"name": "car"})
	if !strings.Contains(nodes.raw, "Vehicle.Rpm") || strings.Contains(nodes.raw, "Vehicle.Make") || strings.Count(nodes.raw, "fullyQualifiedName") != 2 {
		t.Fatalf("model nodes %s", nodes.raw)
	}
	// Decoder manifests.
	decoder := func(in map[string]any) reply {
		in["name"], in["modelManifestArn"] = "car-can", model.body["arn"]
		return h.fw("CreateDecoderManifest", in)
	}
	can := []any{fwCANInterface}
	for _, in := range []map[string]any{
		{"networkInterfaces": []any{map[string]any{"interfaceId": "mw", "type": "VEHICLE_MIDDLEWARE", "vehicleMiddleware": map[string]any{"name": "ros", "protocolName": "ROS_2"}}}},
		{"signalDecoders": []any{map[string]any{"fullyQualifiedName": "Vehicle.Speed", "type": "MESSAGE_SIGNAL", "interfaceId": "can0"}}, "networkInterfaces": can},
		{"networkInterfaces": can, "defaultForUnmappedSignals": "CUSTOM_DECODING"},
		{"networkInterfaces": []any{map[string]any{"interfaceId": "can0", "type": "CAN_INTERFACE", "canInterface": map[string]any{"name": "a"}, "obdInterface": map[string]any{"name": "b", "requestMessageId": 1}}}},
	} {
		expect(t, decoder(in), 400, "ValidationException")
	}
	for reason, in := range map[string]map[string]any{
		"CAN_SIGNAL_INFO_IS_NULL":            {"networkInterfaces": can, "signalDecoders": []any{map[string]any{"fullyQualifiedName": "Vehicle.Speed", "type": "CAN_SIGNAL", "interfaceId": "can0"}}},
		"CAN_NETWORK_INTERFACE_INFO_IS_NULL": {"networkInterfaces": []any{map[string]any{"interfaceId": "can0", "type": "CAN_INTERFACE"}}},
		"DUPLICATE_SIGNAL":                   {"networkInterfaces": can, "signalDecoders": []any{fwCAN("Vehicle.Speed", 1), fwCAN("Vehicle.Speed", 2)}},
		"DUPLICATE_NETWORK_INTERFACE":        {"networkInterfaces": []any{fwCANInterface, fwCANInterface}},
		"SIGNAL_NOT_IN_MODEL":                {"networkInterfaces": can, "signalDecoders": []any{fwCAN("Vehicle.Make2", 1)}},
		"SIGNAL_NOT_ASSOCIATED_WITH_NETWORK_INTERFACE": {"networkInterfaces": []any{map[string]any{"interfaceId": "obd0", "type": "OBD_INTERFACE", "obdInterface": map[string]any{"name": "obd", "requestMessageId": 2015}}},
			"signalDecoders": []any{fwCAN("Vehicle.Speed", 1)}},
		"NETWORK_INTERFACE_TYPE_INCOMPATIBLE_WITH_SIGNAL_DECODER_TYPE": {"networkInterfaces": []any{map[string]any{"interfaceId": "can0", "type": "OBD_INTERFACE", "obdInterface": map[string]any{"name": "obd", "requestMessageId": 2015}}},
			"signalDecoders": []any{fwCAN("Vehicle.Speed", 1)}},
	} {
		r := decoder(in)
		fwCode(t, r, 400, "DecoderManifestValidationException")
		if !strings.Contains(r.raw, reason) {
			t.Fatalf("%s: %s", reason, r.raw)
		}
	}
	if n := h.rows("SELECT count(*) FROM aws_fleetwise_decoders") + h.rows("SELECT count(*) FROM aws_fleetwise_interfaces"); n != 0 {
		t.Fatalf("refused decoder manifests stored %d rows", n)
	}
	expect(t, decoder(map[string]any{"networkInterfaces": can, "signalDecoders": []any{fwCAN("Vehicle.Speed", 1)}}), 200, "")
	update := func(in map[string]any) reply {
		in["name"] = "car-can"
		return h.fw("UpdateDecoderManifest", in)
	}
	// Vehicle.Rpm of the vehicle model has no decoder yet.
	r := update(map[string]any{"status": "ACTIVE"})
	if !strings.Contains(r.raw, "NO_DECODER_INFO_FOR_SIGNAL_IN_MODEL") {
		t.Fatalf("activation gap %s", r.raw)
	}
	fwCode(t, update(map[string]any{"signalDecodersToAdd": []any{fwCAN("Vehicle.Speed", 3)}}), 400, "DecoderManifestValidationException")
	expect(t, update(map[string]any{"signalDecodersToUpdate": []any{fwCAN("Vehicle.Rpm", 3)}}), 400, "ValidationException")
	r = update(map[string]any{"networkInterfacesToRemove": []any{"can0"}})
	if !strings.Contains(r.raw, "NETWORK_INTERFACE_TO_REMOVE_ASSOCIATED_WITH_SIGNALS") {
		t.Fatalf("interface in use %s", r.raw)
	}
	expect(t, update(map[string]any{"signalDecodersToAdd": []any{fwCAN("Vehicle.Rpm", 2)}, "signalDecodersToUpdate": []any{fwCAN("Vehicle.Speed", 9)}, "status": "ACTIVE"}), 200, "")
	expect(t, update(map[string]any{"description": "late"}), 400, "ValidationException")
	signals := h.fw("ListDecoderManifestSignals", map[string]any{"name": "car-can", "maxResults": 1})
	if len(signals.body["signalDecoders"].([]any)) != 1 || signals.body["nextToken"] == nil || !strings.Contains(signals.raw, `"messageId":9`) {
		t.Fatalf("signals %s", signals.raw)
	}
	if got := h.fw("ListDecoderManifestNetworkInterfaces", map[string]any{"name": "car-can"}); !strings.Contains(got.raw, `"interfaceId":"can0"`) {
		t.Fatalf("interfaces %s", got.raw)
	}
	if got := h.fw("ListDecoderManifests", map[string]any{"modelManifestArn": model.body["arn"]}); !strings.Contains(got.raw, `"status":"ACTIVE"`) {
		t.Fatalf("decoder list %s", got.raw)
	}
	expect(t, h.fw("ListDecoderManifests", map[string]any{"listResponseScope": "METADATA_ONLY"}), 400, "ValidationException")
	// The documented limit of decoder manifests per vehicle model.
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_resources SELECT 'iotfleetwise','us-east-1','decoderManifest','','d'||i,'d'||i,'%sdecoder-manifest/d'||i,
		'{"modelManifestArn":"%s"}','{}',1000+i,1 FROM n`, fwMaxDecoderPerModel-1, fwPrefix, model.body["arn"]))
	fwCode(t, h.fw("CreateDecoderManifest", map[string]any{"name": "extra", "modelManifestArn": model.body["arn"], "networkInterfaces": can}), 400, "LimitExceededException", "resourceId")
}

func TestFleetWiseVehiclesNeedActiveManifestsAndThings(t *testing.T) {
	h := fwHarness(t)
	_, model, decoder := h.fwVehicleSetup()
	other := h.fw("CreateModelManifest", map[string]any{"name": "draft", "signalCatalogArn": fwPrefix + "signal-catalog/cat", "nodes": []any{"Vehicle.Speed"}})
	expect(t, other, 200, "")
	vehicle := func(name string, extra ...any) reply {
		in := map[string]any{"vehicleName": name, "modelManifestArn": model, "decoderManifestArn": decoder}
		for i := 0; i+1 < len(extra); i += 2 {
			in[extra[i].(string)] = extra[i+1]
		}
		return h.fw("CreateVehicle", in)
	}
	expect(t, vehicle("v1", "modelManifestArn", other.body["arn"]), 400, "ValidationException")
	expect(t, vehicle("v1", "attributes", map[string]any{"Vehicle.Speed": "x"}), 400, "ValidationException")
	expect(t, vehicle("v1", "attributes", map[string]any{"Vehicle.Color": "x"}), 400, "ValidationException")
	expect(t, vehicle("v1", "attributes", map[string]any{"Vehicle.Make": "a\tb"}), 400, "ValidationException")
	expect(t, vehicle("v1", "stateTemplates", []any{map[string]any{"identifier": "st", "stateTemplateUpdateStrategy": map[string]any{"onChange": map[string]any{}}}}), 400, "ValidationException")
	fwCode(t, vehicle("v1", "associationBehavior", "ValidateIotThingExists"), 400, "ResourceNotFoundException", "resourceId")
	fwCode(t, vehicle("v1", "decoderManifestArn", fwPrefix+"decoder-manifest/none"), 400, "ResourceNotFoundException")
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind IN ('vehicle','thing')"); n != 0 {
		t.Fatalf("refused vehicles stored %d rows", n)
	}
	expect(t, h.rest("iot", "POST", "/things/existing", map[string]any{}), 200, "")
	fwCode(t, vehicle("existing"), 400, "ConflictException", "resource", "resourceType")
	linked := vehicle("existing", "associationBehavior", "ValidateIotThingExists")
	expect(t, linked, 200, "")
	if linked.body["thingArn"] != "arn:aws:iot:us-east-1:000000000000:thing/existing" {
		t.Fatalf("linked %s", linked.raw)
	}
	expect(t, vehicle("v1", "attributes", map[string]any{"Vehicle.Make": "Example"}, "tags", []any{map[string]any{"Key": "team", "Value": "a"}}), 200, "")
	expect(t, vehicle("v1"), 400, "ConflictException")
	h.now = h.now.Add(time.Second)
	expect(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "v1", "attributes": map[string]any{"Vehicle.Make": "Other"}}), 400, "ValidationException")
	expect(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "v1", "attributeUpdateMode": "Merge"}), 400, "ValidationException")
	expect(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "v1", "attributes": map[string]any{}, "attributeUpdateMode": "Overwrite"}), 200, "")
	if got := h.fw("GetVehicle", map[string]any{"vehicleName": "v1"}); len(got.body["attributes"].(map[string]any)) != 0 || got.body["lastModificationTime"].(json.Number).String() != "1793966401.123" {
		t.Fatalf("overwritten %s", got.raw)
	}
	expect(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "v1", "attributes": map[string]any{"Vehicle.Make": "Merged"}, "attributeUpdateMode": "Merge"}), 200, "")
	expect(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "v1", "attributes": map[string]any{"Vehicle.Color": "x"}, "attributeUpdateMode": "Merge"}), 400, "ValidationException")
	if got := h.fw("GetVehicle", map[string]any{"vehicleName": "v1"}); got.body["attributes"].(map[string]any)["Vehicle.Make"] != "Merged" {
		t.Fatalf("merged %s", got.raw)
	}
	expect(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "v1", "modelManifestArn": other.body["arn"]}), 400, "ValidationException")
	fwCode(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "none"}), 400, "ResourceNotFoundException", "resourceId")
	if got := h.fw("ListVehicles", map[string]any{"modelManifestArn": model}); len(got.body["vehicleSummaries"].([]any)) != 2 {
		t.Fatalf("vehicles %s", got.raw)
	}
	expect(t, h.fw("ListVehicles", map[string]any{"attributeNames": []any{"Vehicle.Make"}, "attributeValues": []any{"Merged"}}), 400, "ValidationException")
	fwCode(t, h.fw("UpdateModelManifest", map[string]any{"name": "car", "description": "x"}), 400, "ConflictException", "resource")
	fwCode(t, h.fw("UpdateDecoderManifest", map[string]any{"name": "car-can", "description": "x"}), 400, "ConflictException", "resource")
	fwCode(t, h.fw("DeleteModelManifest", map[string]any{"name": "car"}), 400, "ConflictException")
	expect(t, h.fw("DeleteVehicle", map[string]any{"vehicleName": "v1"}), 200, "")
	expect(t, h.fw("DeleteVehicle", map[string]any{"vehicleName": "v1"}), 200, "")
	expect(t, h.rest("iot", "GET", "/things/v1", nil), 200, "") // DeleteVehicle leaves the thing
	fwCode(t, h.fw("GetVehicle", map[string]any{"vehicleName": "v1"}), 400, "ResourceNotFoundException", "resourceId", "resourceType")
}

func TestFleetWiseFleetMembership(t *testing.T) {
	h := fwHarness(t)
	catalog, model, decoder := h.fwVehicleSetup()
	for _, name := range []string{"a", "b"} {
		expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": name, "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
	}
	for _, id := range []string{"f1", "f2"} {
		expect(t, h.fw("CreateFleet", map[string]any{"fleetId": id, "signalCatalogArn": catalog}), 200, "")
	}
	assoc := func(op, vehicle, fleet string) reply {
		return h.fw(op, map[string]any{"vehicleName": vehicle, "fleetId": fleet})
	}
	expect(t, assoc("AssociateVehicleFleet", "a", "f1"), 200, "")
	expect(t, assoc("AssociateVehicleFleet", "a", "f1"), 200, "")
	expect(t, assoc("AssociateVehicleFleet", "a", "f2"), 200, "")
	expect(t, assoc("AssociateVehicleFleet", "b", "f1"), 200, "")
	fwCode(t, assoc("AssociateVehicleFleet", "none", "f1"), 400, "ResourceNotFoundException", "resourceId")
	fwCode(t, assoc("AssociateVehicleFleet", "a", "none"), 400, "ResourceNotFoundException", "resourceId")
	if got := h.fw("ListFleetsForVehicle", map[string]any{"vehicleName": "a"}); fmt.Sprint(got.body["fleets"]) != "[f1 f2]" {
		t.Fatalf("fleets %s", got.raw)
	}
	page := h.fw("ListVehiclesInFleet", map[string]any{"fleetId": "f1", "maxResults": 1})
	if fmt.Sprint(page.body["vehicles"]) != "[a]" || page.body["nextToken"] == nil {
		t.Fatalf("page %s", page.raw)
	}
	if next := h.fw("ListVehiclesInFleet", map[string]any{"fleetId": "f1", "maxResults": 1, "nextToken": page.body["nextToken"]}); fmt.Sprint(next.body["vehicles"]) != "[b]" || next.body["nextToken"] != nil {
		t.Fatalf("next %s", next.raw)
	}
	expect(t, h.fw("ListVehiclesInFleet", map[string]any{"fleetId": "f2", "maxResults": 1, "nextToken": page.body["nextToken"]}), 400, "ValidationException")
	fwCode(t, h.fw("ListVehiclesInFleet", map[string]any{"fleetId": "none"}), 400, "ResourceNotFoundException")
	fwCode(t, h.fw("ListFleetsForVehicle", map[string]any{"vehicleName": "none"}), 400, "ResourceNotFoundException")
	expect(t, h.fw("DeleteFleet", map[string]any{"fleetId": "f2"}), 400, "ValidationException")
	expect(t, assoc("DisassociateVehicleFleet", "a", "f2"), 200, "")
	expect(t, assoc("DisassociateVehicleFleet", "a", "f2"), 200, "")
	expect(t, h.fw("DeleteFleet", map[string]any{"fleetId": "f2"}), 200, "")
	// Deleting a vehicle removes it from its fleets.
	expect(t, h.fw("DeleteVehicle", map[string]any{"vehicleName": "b"}), 200, "")
	if got := h.fw("ListVehiclesInFleet", map[string]any{"fleetId": "f1"}); fmt.Sprint(got.body["vehicles"]) != "[a]" {
		t.Fatalf("after delete %s", got.raw)
	}
	// The documented limit of vehicles in a fleet.
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_resources SELECT 'iotfleetwise','us-east-1','vehicle','','x'||i,'x'||i,'%svehicle/x'||i,
		'{"fleetArns":["%sfleet/f1"]}','{}',5000+i,1 FROM n`, fwMaxFleetVehicles-1, fwPrefix, fwPrefix))
	expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "c", "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
	fwCode(t, assoc("AssociateVehicleFleet", "c", "f1"), 400, "LimitExceededException", "resourceId")
}

func fwCampaignInput(name, target string, extra ...any) map[string]any {
	in := map[string]any{"name": name, "signalCatalogArn": fwPrefix + "signal-catalog/cat", "targetArn": target,
		"collectionScheme":       map[string]any{"conditionBasedCollectionScheme": map[string]any{"expression": "$variable.`Vehicle.Speed` > 100.0"}},
		"signalsToCollect":       []any{map[string]any{"name": "Vehicle.Speed"}, map[string]any{"name": "Vehicle.*"}},
		"dataDestinationConfigs": []any{map[string]any{"timestreamConfig": map[string]any{"timestreamTableArn": "arn:aws:timestream:us-east-1:000000000000:database/fleet/table/speed", "executionRoleArn": "arn:aws:iam::000000000000:role/fleetwise"}}}}
	for i := 0; i+1 < len(extra); i += 2 {
		in[extra[i].(string)] = extra[i+1]
	}
	return in
}

func TestFleetWiseCampaignRulesAndStates(t *testing.T) {
	h := fwHarness(t)
	_, model, decoder := h.fwVehicleSetup()
	expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "car-1", "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
	target := fwPrefix + "vehicle/car-1"
	for _, extra := range [][]any{
		{"collectionScheme", map[string]any{}},
		{"collectionScheme", map[string]any{"timeBasedCollectionScheme": map[string]any{"periodMs": 10000}, "conditionBasedCollectionScheme": map[string]any{"expression": "true"}}},
		{"dataDestinationConfigs", []any{map[string]any{"mqttTopicConfig": map[string]any{"mqttTopicArn": "arn:aws:iot:us-east-1:000000000000:topic/t", "executionRoleArn": "arn:aws:iam::000000000000:role/fleetwise"}}}},
		{"dataDestinationConfigs", []any{map[string]any{"s3Config": map[string]any{"bucketArn": "arn:aws:s3:::fleet-data"}, "timestreamConfig": map[string]any{"timestreamTableArn": "arn:aws:timestream:us-east-1:000000000000:database/d/table/t", "executionRoleArn": "arn:aws:iam::000000000000:role/r"}}}},
		{"dataPartitions", []any{map[string]any{"id": "p1", "storageOptions": map[string]any{"maximumSize": map[string]any{"unit": "MB", "value": 1}, "storageLocation": "x", "minimumTimeToLive": map[string]any{"unit": "HOURS", "value": 1}}}}},
		{"signalsToCollect", []any{map[string]any{"name": "Vehicle.Speed"}, map[string]any{"name": "Vehicle.Speed"}}},
		{"signalsToCollect", []any{map[string]any{"name": "Vehicle.Speed", "dataPartitionId": "p1"}}},
		{"startTime", 2000000000, "expiryTime", 1900000000},
		{"description", "line\nbreak"},
	} {
		expect(t, h.fw("CreateCampaign", fwCampaignInput("c", target, extra...)), 400, "ValidationException")
	}
	many := []any{}
	for i := range 501 {
		many = append(many, map[string]any{"name": fmt.Sprintf("Vehicle.S%d", i)})
	}
	fwCode(t, h.fw("CreateCampaign", fwCampaignInput("c", target, "signalsToCollect", many)), 400, "LimitExceededException", "resourceId")
	expect(t, h.fw("CreateCampaign", fwCampaignInput("c", target, "signalsToCollect", []any{map[string]any{"name": "Vehicle.Gone"}})), 400, "ValidationException")
	expect(t, h.fw("CreateCampaign", fwCampaignInput("c", target, "dataExtraDimensions", []any{"Vehicle.Color"})), 400, "ValidationException")
	fwCode(t, h.fw("CreateCampaign", fwCampaignInput("c", fwPrefix+"vehicle/none")), 400, "ResourceNotFoundException", "resourceId")
	fwCode(t, h.fw("CreateCampaign", fwCampaignInput("c", fwPrefix+"signal-catalog/cat")), 400, "ResourceNotFoundException")
	fwCode(t, h.fw("CreateCampaign", fwCampaignInput("c", target, "signalCatalogArn", fwPrefix+"signal-catalog/none")), 400, "ResourceNotFoundException")
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='campaign'"); n != 0 {
		t.Fatalf("refused campaigns stored %d", n)
	}
	created := h.fw("CreateCampaign", fwCampaignInput("c", target, "dataExtraDimensions", []any{"Vehicle.Make"}, "startTime", 1800000000))
	expect(t, created, 200, "")
	got := h.fw("GetCampaign", map[string]any{"name": "c"})
	if got.body["status"] != "WAITING_FOR_APPROVAL" || got.body["spoolingMode"] != "OFF" || got.body["diagnosticsMode"] != "OFF" || got.body["priority"] != json.Number("0") ||
		got.body["expiryTime"] != json.Number("253402214400") || got.body["startTime"] != json.Number("1800000000") || got.body["postTriggerCollectionDuration"] != json.Number("0") {
		t.Fatalf("defaults %s", got.raw)
	}
	fwCode(t, h.fw("CreateCampaign", fwCampaignInput("c", target)), 400, "ConflictException", "resource", "resourceType")
	moves := []struct {
		action, status string
		ok             bool
	}{
		{"SUSPEND", "", false}, {"RESUME", "", false}, {"APPROVE", "RUNNING", true}, {"APPROVE", "", false}, {"RESUME", "", false},
		{"SUSPEND", "SUSPENDED", true}, {"SUSPEND", "", false}, {"APPROVE", "", false}, {"RESUME", "RUNNING", true},
	}
	for _, move := range moves {
		r := h.fw("UpdateCampaign", map[string]any{"name": "c", "action": move.action})
		if move.ok {
			expect(t, r, 200, "")
			if r.body["status"] != move.status || r.body["arn"] != fwPrefix+"campaign/c" {
				t.Fatalf("%s: %s", move.action, r.raw)
			}
		} else {
			expect(t, r, 400, "ValidationException")
		}
	}
	expect(t, h.fw("UpdateCampaign", map[string]any{"name": "c", "action": "SUSPEND", "description": "x"}), 400, "ValidationException")
	expect(t, h.fw("UpdateCampaign", map[string]any{"name": "c", "action": "UPDATE", "dataExtraDimensions": []any{"Vehicle.Color"}}), 400, "ValidationException")
	expect(t, h.fw("UpdateCampaign", map[string]any{"name": "c", "action": "UPDATE", "description": "Speeding", "dataExtraDimensions": []any{}}), 200, "")
	if got := h.fw("GetCampaign", map[string]any{"name": "c"}); got.body["description"] != "Speeding" || got.body["status"] != "RUNNING" || len(got.body["dataExtraDimensions"].([]any)) != 0 {
		t.Fatalf("updated %s", got.raw)
	}
	fwCode(t, h.fw("UpdateCampaign", map[string]any{"name": "none", "action": "APPROVE"}), 400, "ResourceNotFoundException", "resourceId")
	if got := h.fw("GetVehicleStatus", map[string]any{"vehicleName": "car-1"}); !strings.Contains(got.raw, `"status":"READY"`) || !strings.Contains(got.raw, `"campaignName":"c"`) {
		t.Fatalf("status %s", got.raw)
	}
	if got := h.fw("ListCampaigns", map[string]any{"status": "RUNNING"}); len(got.body["campaignSummaries"].([]any)) != 1 {
		t.Fatalf("running %s", got.raw)
	}
	if got := h.fw("ListCampaigns", map[string]any{"status": "SUSPENDED"}); len(got.body["campaignSummaries"].([]any)) != 0 {
		t.Fatalf("suspended %s", got.raw)
	}
	// The documented quota of 20 campaigns per Region.
	for i := 1; i < 20; i++ {
		expect(t, h.fw("CreateCampaign", fwCampaignInput(fmt.Sprintf("c%d", i), target)), 200, "")
	}
	fwCode(t, h.fw("CreateCampaign", fwCampaignInput("c20", target)), 400, "LimitExceededException", "resourceId", "resourceType")
	expect(t, h.fw("DeleteCampaign", map[string]any{"name": "c"}), 200, "")
	// DeleteCampaign models ResourceNotFoundException, unlike the other deletes.
	fwCode(t, h.fw("DeleteCampaign", map[string]any{"name": "c"}), 400, "ResourceNotFoundException", "resourceId", "resourceType")
}

func TestFleetWiseAuthorizesEveryDocumentedResource(t *testing.T) {
	h := fwHarness(t)
	catalog, model, decoder := h.fwVehicleSetup()
	expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "car-1", "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
	expect(t, h.fw("CreateFleet", map[string]any{"fleetId": "f1", "signalCatalogArn": catalog}), 200, "")
	h.policy.calls = nil
	expect(t, h.fw("AssociateVehicleFleet", map[string]any{"vehicleName": "car-1", "fleetId": "f1"}), 200, "")
	expect(t, h.fw("CreateCampaign", fwCampaignInput("c", fwPrefix+"vehicle/car-1", "tags", []any{map[string]any{"Key": "team", "Value": "a"}})), 200, "")
	var got []string
	for _, call := range h.policy.calls {
		got = append(got, strings.SplitN(call, " ", 2)[1])
	}
	want := []string{"iotfleetwise:AssociateVehicleFleet " + fwPrefix + "fleet/f1", "iotfleetwise:AssociateVehicleFleet " + fwPrefix + "vehicle/car-1",
		"iotfleetwise:CreateCampaign " + fwPrefix + "vehicle/car-1", "iotfleetwise:CreateCampaign " + catalog,
		"iam:PassRole arn:aws:iam::000000000000:role/fleetwise", "iotfleetwise:CreateCampaign " + fwPrefix + "campaign/c", "iotfleetwise:TagResource " + fwPrefix + "campaign/c"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("IAM calls\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// A campaign may only bind resources authorized for CreateCampaign.
	for _, arn := range []string{fwPrefix + "vehicle/car-1", fwPrefix + "fleet/f1", catalog} {
		target := arn
		if arn == catalog {
			target = fwPrefix + "fleet/f1"
		}
		h.policy.deny = map[string]bool{"iotfleetwise:CreateCampaign " + arn: true}
		fwCode(t, h.fw("CreateCampaign", fwCampaignInput("blocked", target)), 400, "AccessDeniedException")
		fwCode(t, h.fw("GetCampaign", map[string]any{"name": "blocked"}), 400, "ResourceNotFoundException")
	}
	// Each one decides; a denial is HTTP 400 and changes nothing.
	for _, deny := range []string{"iam:PassRole arn:aws:iam::000000000000:role/fleetwise", "iotfleetwise:TagResource " + fwPrefix + "campaign/d", "iotfleetwise:CreateCampaign"} {
		h.policy.deny = map[string]bool{deny: true}
		fwCode(t, h.fw("CreateCampaign", fwCampaignInput("d", fwPrefix+"vehicle/car-1", "tags", []any{map[string]any{"Key": "team", "Value": "a"}})), 400, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{"iam:PassRole": true}
	expect(t, h.fw("CreateCampaign", fwCampaignInput("d", fwPrefix+"vehicle/car-1", "dataDestinationConfigs", []any{map[string]any{"s3Config": map[string]any{"bucketArn": "arn:aws:s3:::fleet-data"}}})), 200, "")
	for _, deny := range []string{"iotfleetwise:DisassociateVehicleFleet " + fwPrefix + "vehicle/car-1", "iotfleetwise:DisassociateVehicleFleet " + fwPrefix + "fleet/f1"} {
		h.policy.deny = map[string]bool{deny: true}
		expect(t, h.fw("DisassociateVehicleFleet", map[string]any{"vehicleName": "car-1", "fleetId": "f1"}), 400, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{"iotfleetwise:TagResource": true}
	expect(t, h.fw("CreateFleet", map[string]any{"fleetId": "f2", "signalCatalogArn": catalog, "tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 400, "AccessDeniedException")
	expect(t, h.fw("CreateFleet", map[string]any{"fleetId": "f2", "signalCatalogArn": catalog}), 200, "")
	for action, request := range map[string]func() reply{
		"iotfleetwise:GetVehicle":             func() reply { return h.fw("GetVehicle", map[string]any{"vehicleName": "missing"}) },
		"iotfleetwise:UpdateCampaign":         func() reply { return h.fw("UpdateCampaign", map[string]any{"name": "missing", "action": "APPROVE"}) },
		"iotfleetwise:ListSignalCatalogNodes": func() reply { return h.fw("ListSignalCatalogNodes", map[string]any{"name": "missing"}) },
		"iotfleetwise:GetVehicleStatus":       func() reply { return h.fw("GetVehicleStatus", map[string]any{"vehicleName": "missing"}) },
		"iotfleetwise:UpdateSignalCatalog":    func() reply { return h.fw("UpdateSignalCatalog", map[string]any{"name": "missing"}) },
		"iotfleetwise:ListVehiclesInFleet":    func() reply { return h.fw("ListVehiclesInFleet", map[string]any{"fleetId": "missing"}) },
	} {
		h.policy.deny = map[string]bool{action: true}
		expect(t, request(), 400, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{}
	if got := h.fw("ListVehiclesInFleet", map[string]any{"fleetId": "f1"}); fmt.Sprint(got.body["vehicles"]) != "[car-1]" {
		t.Fatalf("a denied disassociation changed state %s", got.raw)
	}
}

func TestFleetWiseResourcesAreRegionalAndSurviveRestart(t *testing.T) {
	h := fwHarness(t)
	_, model, decoder := h.fwVehicleSetup()
	expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "car-1", "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
	other := func(op string, in map[string]any) reply {
		data, _ := json.Marshal(in)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
		req.Header.Set("X-Amz-Target", "IoTAutobahnControlPlane."+op)
		req.Header.Set("Content-Type", "application/x-amz-json-1.0")
		sign(req, "iotfleetwise", "ap-northeast-1")
		return h.do(req)
	}
	fwCode(t, other("GetVehicle", map[string]any{"vehicleName": "car-1"}), 400, "ResourceNotFoundException")
	expect(t, other("CreateVehicle", map[string]any{"vehicleName": "car-2", "modelManifestArn": model, "decoderManifestArn": decoder}), 400, "ResourceNotFoundException")
	if got := other("ListVehicles", map[string]any{}); len(got.body["vehicleSummaries"].([]any)) != 0 {
		t.Fatalf("other Region %s", got.raw)
	}
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{iotFleetWise, iotCore})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	if got := h.fw("ListDecoderManifestSignals", map[string]any{"name": "car-can"}); len(got.body["signalDecoders"].([]any)) != 2 {
		t.Fatalf("after restart %s", got.raw)
	}
	expect(t, h.fw("GetVehicle", map[string]any{"vehicleName": "car-1"}), 200, "")
}

// Rows the previous release stored for signal catalogs (id = name, zero node
// counts, no nodes) and fleets still load and can be updated.
func TestFleetWiseLoadsRowsOfThePreviousRelease(t *testing.T) {
	h := fwHarness(t)
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('iotfleetwise','us-east-1','signalCatalog','','old','old','`+fwPrefix+`signal-catalog/old',
		'{"name":"old","arn":"`+fwPrefix+`signal-catalog/old","creationTime":"2026-11-01T00:00:00Z","lastModificationTime":"2026-11-01T00:00:00Z","nodeCounts":{"totalNodes":0,"totalBranches":0,"totalSensors":0,"totalAttributes":0,"totalActuators":0,"totalStructs":0,"totalProperties":0}}','{}',7,1)`,
		`INSERT INTO aws_catalog_resources VALUES('iotfleetwise','us-east-1','fleet','','legacy','legacy','`+fwPrefix+`fleet/legacy',
		'{"id":"legacy","arn":"`+fwPrefix+`fleet/legacy","signalCatalogArn":"`+fwPrefix+`signal-catalog/old","creationTime":"2026-11-01T00:00:00Z","lastModificationTime":"2026-11-01T00:00:00Z"}','{}',8,1)`)
	if got := h.fw("GetSignalCatalog", map[string]any{"name": "old"}); got.status != 200 || got.body["nodeCounts"].(map[string]any)["totalNodes"] != json.Number("0") {
		t.Fatalf("old catalog %s", got.raw)
	}
	if got := h.fw("ListSignalCatalogNodes", map[string]any{"name": "old"}); len(got.body["nodes"].([]any)) != 0 {
		t.Fatalf("old nodes %s", got.raw)
	}
	expect(t, h.fw("UpdateSignalCatalog", map[string]any{"name": "old", "nodesToAdd": []any{fwSensor("Vehicle.Speed")}}), 200, "")
	if got := h.fw("GetSignalCatalog", map[string]any{"name": "old"}); got.body["nodeCounts"].(map[string]any)["totalSensors"] != json.Number("1") {
		t.Fatalf("updated old catalog %s", got.raw)
	}
	if got := h.fw("GetFleet", map[string]any{"fleetId": "legacy"}); got.status != 200 || got.body["signalCatalogArn"] != fwPrefix+"signal-catalog/old" {
		t.Fatalf("old fleet %s", got.raw)
	}
	if got := h.fw("ListVehiclesInFleet", map[string]any{"fleetId": "legacy"}); len(got.body["vehicles"].([]any)) != 0 {
		t.Fatalf("old fleet vehicles %s", got.raw)
	}
	expect(t, h.fw("DeleteFleet", map[string]any{"fleetId": "legacy"}), 200, "")
	expect(t, h.fw("DeleteSignalCatalog", map[string]any{"name": "old"}), 200, "")
	// A catalog created again under the same name starts without the old nodes.
	expect(t, h.fw("CreateSignalCatalog", map[string]any{"name": "old"}), 200, "")
	if got := h.fw("ListSignalCatalogNodes", map[string]any{"name": "old"}); len(got.body["nodes"].([]any)) != 0 {
		t.Fatalf("recreated catalog nodes %s", got.raw)
	}
	if n := h.rows("SELECT count(*) FROM aws_fleetwise_nodes"); n != 0 {
		t.Fatalf("orphan nodes %d", n)
	}
}

func TestFleetWiseConcurrentCampaignAndFleetChangesNeverFail(t *testing.T) {
	h := fwHarness(t)
	catalog, model, decoder := h.fwVehicleSetup()
	expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "car-1", "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
	expect(t, h.fw("CreateFleet", map[string]any{"fleetId": "f1", "signalCatalogArn": catalog}), 200, "")
	expect(t, h.fw("CreateCampaign", fwCampaignInput("c", fwPrefix+"fleet/f1")), 200, "")
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var r reply
			switch i % 4 {
			case 0:
				r = h.fw("UpdateCampaign", map[string]any{"name": "c", "action": "APPROVE"})
			case 1:
				r = h.fw("AssociateVehicleFleet", map[string]any{"vehicleName": "car-1", "fleetId": "f1"})
			case 2:
				r = h.fw("DisassociateVehicleFleet", map[string]any{"vehicleName": "car-1", "fleetId": "f1"})
			default:
				r = h.fw("UpdateSignalCatalog", map[string]any{"name": "cat", "nodesToAdd": []any{fwSensor(fmt.Sprintf("Vehicle.X%d", i))}})
			}
			statuses <- r.status
		}()
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status >= 500 {
			t.Fatalf("status %d", status)
		}
	}
}

func TestFleetWiseWritesAreAtomicUnderStorageFaults(t *testing.T) {
	serve := func(e *Engine, op string, in map[string]any) func(context.Context) error {
		return func(ctx context.Context) error {
			data, _ := json.Marshal(in)
			req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
			req.Header.Set("X-Amz-Target", "IoTAutobahnControlPlane."+op)
			req.Header.Set("Content-Type", "application/x-amz-json-1.0")
			sign(req, "iotfleetwise", "us-east-1")
			recorder := httptest.NewRecorder()
			e.ServeHTTP(recorder, req)
			if recorder.Code != 200 {
				return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
			}
			return nil
		}
	}
	scene := func(t *testing.T, db *sql.DB) *Engine {
		now := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
		e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return now }}, []*Service{iotFleetWise, iotCore})
		if err != nil {
			t.Fatal(err)
		}
		for _, step := range []struct {
			op string
			in map[string]any
		}{
			{"CreateSignalCatalog", map[string]any{"name": "cat", "nodes": []any{fwSensor("Vehicle.Speed"), fwSensor("Vehicle.Rpm"), fwSensor("Vehicle.Spare")}}},
			{"CreateModelManifest", map[string]any{"name": "car", "signalCatalogArn": fwPrefix + "signal-catalog/cat", "nodes": []any{"Vehicle.Speed", "Vehicle.Rpm"}}},
			{"UpdateModelManifest", map[string]any{"name": "car", "status": "ACTIVE"}},
			{"CreateDecoderManifest", map[string]any{"name": "dec", "modelManifestArn": fwPrefix + "model-manifest/car", "networkInterfaces": []any{fwCANInterface}, "signalDecoders": []any{fwCAN("Vehicle.Speed", 1)}}},
		} {
			if err := serve(e, step.op, step.in)(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		return e
	}
	for name, request := range map[string]func(e *Engine) func(context.Context) error{
		"catalog nodes": func(e *Engine) func(context.Context) error {
			return serve(e, "UpdateSignalCatalog", map[string]any{"name": "cat", "nodesToAdd": []any{fwSensor("Vehicle.Fuel")}, "nodesToRemove": []any{"Vehicle.Spare"}})
		},
		"decoders": func(e *Engine) func(context.Context) error {
			return serve(e, "UpdateDecoderManifest", map[string]any{"name": "dec", "signalDecodersToAdd": []any{fwCAN("Vehicle.Rpm", 2)}, "status": "ACTIVE"})
		},
		"new catalog with nodes": func(e *Engine) func(context.Context) error {
			return serve(e, "CreateModelManifest", map[string]any{"name": "second", "signalCatalogArn": fwPrefix + "signal-catalog/cat", "nodes": []any{"Vehicle.Rpm"}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error { return request(scene(t, db)) })
		})
	}
	t.Run("vehicle and thing", func(t *testing.T) {
		sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
			e := scene(t, db)
			for _, op := range []func(context.Context) error{
				serve(e, "UpdateDecoderManifest", map[string]any{"name": "dec", "signalDecodersToAdd": []any{fwCAN("Vehicle.Rpm", 2)}, "status": "ACTIVE"}),
			} {
				if err := op(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			return serve(e, "CreateVehicle", map[string]any{"vehicleName": "car-1", "modelManifestArn": fwPrefix + "model-manifest/car", "decoderManifestArn": fwPrefix + "decoder-manifest/dec"})
		})
	})
	for name, request := range map[string]func(e *Engine) func(context.Context) error{
		"list nodes": func(e *Engine) func(context.Context) error {
			return serve(e, "ListSignalCatalogNodes", map[string]any{"name": "cat"})
		},
		"model nodes": func(e *Engine) func(context.Context) error {
			return serve(e, "ListModelManifestNodes", map[string]any{"name": "car"})
		},
		"decoder lists": func(e *Engine) func(context.Context) error {
			return serve(e, "ListDecoderManifestSignals", map[string]any{"name": "dec"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultReported, func(t *testing.T, db *sql.DB) func(context.Context) error { return request(scene(t, db)) })
		})
	}
}

func TestFleetWiseUnimplementedOperationsReturn501(t *testing.T) {
	h := fwHarness(t)
	for _, op := range []string{"RegisterAccount", "ImportSignalCatalog", "ImportDecoderManifest", "BatchCreateVehicle", "CreateStateTemplate", "PutEncryptionConfiguration", "GetLoggingOptions"} {
		expect(t, h.fw(op, map[string]any{}), 501, "UnknownOperationException")
	}
}

// The remaining edit paths of manifests, fleets, campaigns and lists, each
// with the refusal that guards it.
func TestFleetWiseEditPathsAndTheirGuards(t *testing.T) {
	h := fwHarness(t)
	catalog, model, decoder := h.fwVehicleSetup()
	// Model manifests: ACTIVE models cannot be edited, control characters are refused, nodes page.
	expect(t, h.fw("UpdateModelManifest", map[string]any{"name": "car", "description": "late"}), 400, "ValidationException")
	expect(t, h.fw("CreateModelManifest", map[string]any{"name": "ctl", "signalCatalogArn": catalog, "nodes": []any{}, "tags": []any{map[string]any{"Key": "k", "Value": "a\u0001"}}}), 400, "ValidationException")
	page := h.fw("ListModelManifestNodes", map[string]any{"name": "car", "maxResults": 2})
	if len(page.body["nodes"].([]any)) != 2 || page.body["nextToken"] == nil {
		t.Fatalf("model node page %s", page.raw)
	}
	if next := h.fw("ListModelManifestNodes", map[string]any{"name": "car", "maxResults": 2, "nextToken": page.body["nextToken"]}); len(next.body["nodes"].([]any)) != 1 || next.body["nextToken"] != nil {
		t.Fatalf("model node next %s", next.raw)
	}
	fwCode(t, h.fw("ListModelManifestNodes", map[string]any{"name": "none"}), 400, "ResourceNotFoundException")
	// A second, DRAFT decoder manifest exercises every list of UpdateDecoderManifest.
	obd := map[string]any{"interfaceId": "obd0", "type": "OBD_INTERFACE", "obdInterface": map[string]any{"name": "obd", "requestMessageId": 2015}}
	expect(t, h.fw("CreateDecoderManifest", map[string]any{"name": "draft", "modelManifestArn": model, "networkInterfaces": []any{fwCANInterface}, "signalDecoders": []any{fwCAN("Vehicle.Speed", 1)}}), 200, "")
	update := func(in map[string]any) reply {
		in["name"] = "draft"
		return h.fw("UpdateDecoderManifest", in)
	}
	expect(t, update(map[string]any{"status": "VALIDATING"}), 400, "ValidationException")
	expect(t, update(map[string]any{"description": "a\u0002"}), 400, "ValidationException")
	extra := fwCAN("Vehicle.Rpm", 2)
	extra["obdSignal"] = map[string]any{"pidResponseLength": 1, "serviceMode": 1, "pid": 1, "scaling": 1, "offset": 0, "startByte": 0, "byteLength": 1}
	expect(t, update(map[string]any{"signalDecodersToAdd": []any{extra}}), 400, "ValidationException")
	expect(t, update(map[string]any{"signalDecodersToAdd": []any{fwCAN("Vehicle.Rpm", 2)}, "signalDecodersToRemove": []any{"Vehicle.Rpm"}}), 400, "ValidationException")
	expect(t, update(map[string]any{"networkInterfacesToAdd": []any{obd}, "networkInterfacesToRemove": []any{"obd0"}}), 400, "ValidationException")
	if r := update(map[string]any{"networkInterfacesToAdd": []any{fwCANInterface}}); !strings.Contains(r.raw, "NETWORK_INTERFACE_TO_ADD_ALREADY_EXISTS") {
		t.Fatalf("interface exists %s", r.raw)
	}
	expect(t, update(map[string]any{"networkInterfacesToUpdate": []any{obd}}), 400, "ValidationException")
	expect(t, update(map[string]any{"signalDecodersToRemove": []any{"Vehicle.Rpm"}}), 400, "ValidationException")
	expect(t, update(map[string]any{"networkInterfacesToRemove": []any{"obd0"}}), 400, "ValidationException")
	renamed := map[string]any{"interfaceId": "can0", "type": "CAN_INTERFACE", "canInterface": map[string]any{"name": "chassis"}}
	expect(t, update(map[string]any{"networkInterfacesToAdd": []any{obd}, "networkInterfacesToUpdate": []any{renamed}, "description": "Chassis"}), 200, "")
	expect(t, update(map[string]any{"signalDecodersToRemove": []any{"Vehicle.Speed"}, "networkInterfacesToRemove": []any{"can0"}}), 200, "")
	got := h.fw("GetDecoderManifest", map[string]any{"name": "draft"})
	ifaces := h.fw("ListDecoderManifestNetworkInterfaces", map[string]any{"name": "draft"})
	signals := h.fw("ListDecoderManifestSignals", map[string]any{"name": "draft"})
	if got.body["description"] != "Chassis" || strings.Contains(ifaces.raw, "can0") || !strings.Contains(ifaces.raw, "obd0") || len(signals.body["signalDecoders"].([]any)) != 0 {
		t.Fatalf("draft decoder %s %s %s", got.raw, ifaces.raw, signals.raw)
	}
	fwCode(t, h.fw("ListDecoderManifestSignals", map[string]any{"name": "none"}), 400, "ResourceNotFoundException")
	// A decoder manifest of another vehicle model is refused for a vehicle.
	second := h.fw("CreateModelManifest", map[string]any{"name": "truck", "signalCatalogArn": catalog, "nodes": []any{"Vehicle.Make"}})
	expect(t, h.fw("UpdateModelManifest", map[string]any{"name": "truck", "status": "ACTIVE"}), 200, "")
	expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "x", "modelManifestArn": second.body["arn"], "decoderManifestArn": decoder}), 400, "ValidationException")
	// Fleets: UpdateFleet changes the description.
	expect(t, h.fw("CreateFleet", map[string]any{"fleetId": "f1", "signalCatalogArn": catalog}), 200, "")
	expect(t, h.fw("UpdateFleet", map[string]any{"fleetId": "f1", "description": "North"}), 200, "")
	if got := h.fw("GetFleet", map[string]any{"fleetId": "f1"}); got.body["description"] != "North" {
		t.Fatalf("fleet %s", got.raw)
	}
	fwCode(t, h.fw("UpdateFleet", map[string]any{"fleetId": "none", "description": "x"}), 400, "ResourceNotFoundException", "resourceId")
	expect(t, h.fw("ListFleets", map[string]any{"listResponseScope": "METADATA_ONLY"}), 400, "ValidationException")
	// Campaigns: two campaigns on one vehicle page in GetVehicleStatus; actions keep UPDATE's members out.
	expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "car-1", "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
	for _, name := range []string{"c1", "c2"} {
		expect(t, h.fw("CreateCampaign", fwCampaignInput(name, fwPrefix+"vehicle/car-1")), 200, "")
	}
	expect(t, h.fw("UpdateCampaign", map[string]any{"name": "c1", "action": "APPROVE", "dataExtraDimensions": []any{"Vehicle.Make"}}), 400, "ValidationException")
	status := h.fw("GetVehicleStatus", map[string]any{"vehicleName": "car-1", "maxResults": 1})
	if len(status.body["campaigns"].([]any)) != 1 || status.body["nextToken"] == nil {
		t.Fatalf("status page %s", status.raw)
	}
	fwCode(t, h.fw("GetVehicleStatus", map[string]any{"vehicleName": "none"}), 400, "ResourceNotFoundException")
	for action, request := range map[string]func() reply{
		"iotfleetwise:ListModelManifestNodes":               func() reply { return h.fw("ListModelManifestNodes", map[string]any{"name": "car"}) },
		"iotfleetwise:ListDecoderManifestNetworkInterfaces": func() reply { return h.fw("ListDecoderManifestNetworkInterfaces", map[string]any{"name": "draft"}) },
		"iotfleetwise:ListFleetsForVehicle":                 func() reply { return h.fw("ListFleetsForVehicle", map[string]any{"vehicleName": "car-1"}) },
		"iotfleetwise:UpdateFleet":                          func() reply { return h.fw("UpdateFleet", map[string]any{"fleetId": "f1", "description": "y"}) },
	} {
		h.policy.deny = map[string]bool{action: true}
		expect(t, request(), 400, "AccessDeniedException")
	}
	h.policy.deny = map[string]bool{}
	// CreateVehicle answers the iot model's thing limit when it would create one more thing.
	inject(t, h.db, fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
		INSERT INTO aws_catalog_resources SELECT 'iot','us-east-1','thing','','t'||i,'t'||i,'arn:aws:iot:us-east-1:000000000000:thing/t'||i,'{}','{}',9000+i,1 FROM n`, iotCore.resource("thing").liveLimit()))
	fwCode(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "car-2", "modelManifestArn": model, "decoderManifestArn": decoder}), 400, "LimitExceededException", "resourceId")
}

// A vehicle model that gains a node after its decoder manifest became ACTIVE
// gives vehicles no decoder for it, and a node a decoder still decodes cannot
// leave the model.
func TestFleetWiseVehiclesNeedEveryModelSignalDecoded(t *testing.T) {
	h := fwHarness(t)
	catalog, _, _ := h.fwVehicleSetup()
	expect(t, h.fw("CreateModelManifest", map[string]any{"name": "m2", "signalCatalogArn": catalog, "nodes": []any{"Vehicle.Speed"}}), 200, "")
	expect(t, h.fw("CreateDecoderManifest", map[string]any{"name": "d2", "modelManifestArn": fwPrefix + "model-manifest/m2", "networkInterfaces": []any{fwCANInterface}, "signalDecoders": []any{fwCAN("Vehicle.Speed", 1)}}), 200, "")
	fwCode(t, h.fw("UpdateModelManifest", map[string]any{"name": "m2", "nodesToRemove": []any{"Vehicle.Speed"}}), 400, "InvalidSignalsException", "invalidSignals")
	expect(t, h.fw("UpdateDecoderManifest", map[string]any{"name": "d2", "status": "ACTIVE"}), 200, "")
	expect(t, h.fw("UpdateModelManifest", map[string]any{"name": "m2", "nodesToAdd": []any{"Vehicle.Rpm"}, "status": "ACTIVE"}), 200, "")
	r := h.fw("CreateVehicle", map[string]any{"vehicleName": "v", "modelManifestArn": fwPrefix + "model-manifest/m2", "decoderManifestArn": fwPrefix + "decoder-manifest/d2"})
	expect(t, r, 400, "ValidationException")
	if !strings.Contains(r.raw, "Vehicle.Rpm") {
		t.Fatalf("gap message %s", r.raw)
	}
}

// The dependent actions of the service authorization reference refuse a
// create both when no statement allows them (implicit deny) and when one
// denies them (explicit deny); either way nothing is stored, and the decision
// names the cause.
func TestFleetWiseDependentActionsRefuseOnImplicitAndExplicitDeny(t *testing.T) {
	for _, decision := range []string{"implicitDeny", "explicitDeny"} {
		h := fwHarness(t)
		catalog, model, decoder := h.fwVehicleSetup()
		expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "car-1", "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
		refuse := ""
		engine, err := New(h.db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
			Authorize: func(_ context.Context, _, action, _ string) (string, error) {
				if action == refuse {
					return decision, nil
				}
				return "allowed", nil
			}, Now: func() time.Time { return h.now }}, []*Service{iotFleetWise, iotCore})
		if err != nil {
			t.Fatal(err)
		}
		h.engine = engine
		tags := []any{map[string]any{"Key": "team", "Value": "a"}}
		cases := []struct {
			action string
			create func() reply
			read   func() reply
			remove func() reply
		}{
			{"iam:PassRole", func() reply { return h.fw("CreateCampaign", fwCampaignInput("c", fwPrefix+"vehicle/car-1")) },
				func() reply { return h.fw("GetCampaign", map[string]any{"name": "c"}) }, func() reply { return h.fw("DeleteCampaign", map[string]any{"name": "c"}) }},
			{"iotfleetwise:TagResource", func() reply {
				return h.fw("CreateCampaign", fwCampaignInput("c", fwPrefix+"vehicle/car-1", "tags", tags))
			},
				func() reply { return h.fw("GetCampaign", map[string]any{"name": "c"}) }, func() reply { return h.fw("DeleteCampaign", map[string]any{"name": "c"}) }},
			{"iotfleetwise:TagResource", func() reply {
				return h.fw("CreateFleet", map[string]any{"fleetId": "f1", "signalCatalogArn": catalog, "tags": tags})
			}, func() reply { return h.fw("GetFleet", map[string]any{"fleetId": "f1"}) },
				func() reply { return h.fw("DeleteFleet", map[string]any{"fleetId": "f1"}) }},
		}
		for _, c := range cases {
			refuse = c.action
			got := c.create()
			fwCode(t, got, 400, "AccessDeniedException")
			if got.header.Get("X-Simulator-IAM-Decision") != decision {
				t.Fatalf("%s %s: decision %q", decision, c.action, got.header.Get("X-Simulator-IAM-Decision"))
			}
			fwCode(t, c.read(), 400, "ResourceNotFoundException")
			// Allowed, the same request succeeds.
			refuse = ""
			expect(t, c.create(), 200, "")
			expect(t, c.remove(), 200, "")
		}
	}
}

// A campaign keeps the vehicle or fleet it targets and the catalog nodes it
// names: deleting the target, or removing or retyping a named node, is
// refused until the campaign is gone; wildcard names hold no node.
func TestFleetWiseCampaignsHoldTheirTargetsAndSignals(t *testing.T) {
	h := fwHarness(t)
	_, model, decoder := h.fwVehicleSetup()
	expect(t, h.fw("CreateVehicle", map[string]any{"vehicleName": "car-1", "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
	expect(t, h.fw("CreateFleet", map[string]any{"fleetId": "north", "signalCatalogArn": fwPrefix + "signal-catalog/cat"}), 200, "")
	expect(t, h.fw("UpdateSignalCatalog", map[string]any{"name": "cat", "nodesToAdd": []any{fwSensor("Vehicle.Brake"), fwAttribute("Vehicle.Trim"), fwSensor("Vehicle.Spare")}}), 200, "")
	only := func(name, target string, signals []any, dims []any) map[string]any {
		return fwCampaignInput(name, target, "signalsToCollect", signals, "dataExtraDimensions", dims)
	}
	expect(t, h.fw("CreateCampaign", only("fleet-c", fwPrefix+"fleet/north", []any{map[string]any{"name": "Vehicle.Brake"}, map[string]any{"name": "Vehicle.*"}}, []any{"Vehicle.Trim"})), 200, "")
	expect(t, h.fw("CreateCampaign", only("car-c", fwPrefix+"vehicle/car-1", []any{map[string]any{"name": "Vehicle.Brake"}}, []any{})), 200, "")

	// Refusals never name the campaign, which the caller may not read.
	named := func(r reply) bool { return strings.Contains(r.raw, "fleet-c") || strings.Contains(r.raw, "car-c") }
	for _, target := range []struct{ op, member, id string }{{"DeleteFleet", "fleetId", "north"}, {"DeleteVehicle", "vehicleName", "car-1"}} {
		got := h.fw(target.op, map[string]any{target.member: target.id})
		expect(t, got, 400, "ValidationException")
		if named(got) {
			t.Fatalf("%s names the campaign: %s", target.op, got.raw)
		}
	}
	expect(t, h.fw("GetFleet", map[string]any{"fleetId": "north"}), 200, "")
	expect(t, h.fw("GetVehicle", map[string]any{"vehicleName": "car-1"}), 200, "")

	refused := []map[string]any{
		{"name": "cat", "nodesToRemove": []any{"Vehicle.Brake"}},
		{"name": "cat", "nodesToRemove": []any{"Vehicle.Trim"}},
		{"name": "cat", "nodesToUpdate": []any{fwBranch("Vehicle.Brake")}},
	}
	for _, in := range refused {
		got := h.fw("UpdateSignalCatalog", in)
		expect(t, got, 400, "InvalidNodeException")
		if !strings.Contains(str(got.body["message"]), "campaign") || named(got) {
			t.Fatalf("message %s", got.raw)
		}
	}
	// The wildcard Vehicle.* holds no single node, so an unnamed node goes.
	expect(t, h.fw("UpdateSignalCatalog", map[string]any{"name": "cat", "nodesToRemove": []any{"Vehicle.Spare"}}), 200, "")

	expect(t, h.fw("DeleteCampaign", map[string]any{"name": "fleet-c"}), 200, "")
	expect(t, h.fw("DeleteFleet", map[string]any{"fleetId": "north"}), 200, "")
	expect(t, h.fw("UpdateSignalCatalog", map[string]any{"name": "cat", "nodesToRemove": []any{"Vehicle.Trim"}}), 200, "")
	expect(t, h.fw("UpdateSignalCatalog", map[string]any{"name": "cat", "nodesToRemove": []any{"Vehicle.Brake"}}), 400, "InvalidNodeException")
	expect(t, h.fw("DeleteCampaign", map[string]any{"name": "car-c"}), 200, "")
	expect(t, h.fw("UpdateSignalCatalog", map[string]any{"name": "cat", "nodesToRemove": []any{"Vehicle.Brake"}}), 200, "")
	expect(t, h.fw("DeleteVehicle", map[string]any{"vehicleName": "car-1"}), 200, "")
}

// A reference resolves only within the request's Region: another Region's
// catalog cannot back a model or fleet there.
func TestFleetWiseReferencesStayInTheirRegion(t *testing.T) {
	h := fwHarness(t)
	catalog, _, _ := h.fwVehicleSetup()
	tokyo := func(op string, in map[string]any) reply {
		data, _ := json.Marshal(in)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
		req.Header.Set("X-Amz-Target", "IoTAutobahnControlPlane."+op)
		req.Header.Set("Content-Type", "application/x-amz-json-1.0")
		sign(req, "iotfleetwise", "ap-northeast-1")
		return h.do(req)
	}
	fwCode(t, tokyo("CreateModelManifest", map[string]any{"name": "car", "signalCatalogArn": catalog, "nodes": []any{"Vehicle.Speed"}}), 400, "ResourceNotFoundException", "resourceId", "resourceType")
	fwCode(t, tokyo("CreateFleet", map[string]any{"fleetId": "north", "signalCatalogArn": catalog}), 400, "ResourceNotFoundException", "resourceId", "resourceType")
	if got := tokyo("ListModelManifests", map[string]any{}); len(got.body["summaries"].([]any)) != 0 {
		t.Fatalf("Tokyo models %s", got.raw)
	}
}

// UpdateSignalCatalog is the catalog's update operation in the console
// descriptors, so the console can edit the description again; the node
// lists it also offers go through the same validated handler.
func TestFleetWiseConsoleEditsTheCatalogDescription(t *testing.T) {
	h := fwHarness(t)
	for _, d := range h.engine.Describe() {
		if d.Model != fwModel {
			continue
		}
		for _, r := range d.Resources {
			if r.Kind == "signalCatalog" {
				op, ok := r.Ops["update"]
				if !ok || op.Name != "UpdateSignalCatalog" || !slices.Contains(op.Editable, "description") {
					t.Fatalf("signal catalog operations %v", r.Ops)
				}
				return
			}
		}
	}
	t.Fatal("no signal catalog descriptor")
}

// Creating or repointing a resource also needs the action on every resource
// it references, as the service authorization reference lists them; a
// denial on any of them refuses the request and stores nothing.
func TestFleetWiseAuthorizesReferencedResources(t *testing.T) {
	h := fwHarness(t)
	catalog, model, decoder := h.fwVehicleSetup()
	cases := []struct {
		action, arn string
		request     func() reply
		read        func() reply
	}{
		{"iotfleetwise:CreateFleet", catalog, func() reply { return h.fw("CreateFleet", map[string]any{"fleetId": "f9", "signalCatalogArn": catalog}) },
			func() reply { return h.fw("GetFleet", map[string]any{"fleetId": "f9"}) }},
		{"iotfleetwise:CreateModelManifest", catalog, func() reply {
			return h.fw("CreateModelManifest", map[string]any{"name": "m9", "signalCatalogArn": catalog, "nodes": []any{"Vehicle.Speed"}})
		}, func() reply { return h.fw("GetModelManifest", map[string]any{"name": "m9"}) }},
		{"iotfleetwise:CreateDecoderManifest", model, func() reply {
			return h.fw("CreateDecoderManifest", map[string]any{"name": "d9", "modelManifestArn": model, "networkInterfaces": []any{fwCANInterface},
				"signalDecoders": []any{fwCAN("Vehicle.Speed", 1), fwCAN("Vehicle.Rpm", 2)}})
		}, func() reply { return h.fw("GetDecoderManifest", map[string]any{"name": "d9"}) }},
		{"iotfleetwise:CreateVehicle", model, func() reply {
			return h.fw("CreateVehicle", map[string]any{"vehicleName": "v9", "modelManifestArn": model, "decoderManifestArn": decoder})
		}, func() reply { return h.fw("GetVehicle", map[string]any{"vehicleName": "v9"}) }},
		{"iotfleetwise:CreateVehicle", decoder, func() reply {
			return h.fw("CreateVehicle", map[string]any{"vehicleName": "v8", "modelManifestArn": model, "decoderManifestArn": decoder})
		}, func() reply { return h.fw("GetVehicle", map[string]any{"vehicleName": "v8"}) }},
	}
	for _, c := range cases {
		h.policy.deny = map[string]bool{c.action + " " + c.arn: true}
		fwCode(t, c.request(), 400, "AccessDeniedException")
		h.policy.deny = map[string]bool{}
		fwCode(t, c.read(), 400, "ResourceNotFoundException")
		expect(t, c.request(), 200, "")
	}
	// UpdateVehicle checks the manifests only when the request names them.
	for _, arn := range []string{model, decoder} {
		h.policy.deny = map[string]bool{"iotfleetwise:UpdateVehicle " + arn: true}
		fwCode(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "v9", "modelManifestArn": model, "decoderManifestArn": decoder}), 400, "AccessDeniedException")
		expect(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "v9", "attributes": map[string]any{"Vehicle.Make": "Other"}, "attributeUpdateMode": "Merge"}), 200, "")
	}
	h.policy.deny = map[string]bool{}
	expect(t, h.fw("UpdateVehicle", map[string]any{"vehicleName": "v9", "modelManifestArn": model, "decoderManifestArn": decoder}), 200, "")
}
