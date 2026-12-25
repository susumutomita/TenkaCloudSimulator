package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

type iwHarness struct{ *harness }

func newIW(t *testing.T) iwHarness {
	h := iwHarness{newHarness(t, iotWireless)}
	// Non-zero milliseconds so a revert to second precision is noticed.
	h.now = time.Date(2026, 12, 13, 9, 30, 15, 123_000_000, time.UTC)
	return h
}

func (h iwHarness) in(region, method, path string, input any) reply {
	h.t.Helper()
	var body []byte
	if input != nil {
		body, _ = json.Marshal(input)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	sign(req, "iotwireless", region)
	return h.do(req)
}

func (h iwHarness) call(method, path string, input any) reply {
	h.t.Helper()
	return h.in("us-east-1", method, path, input)
}

func (h iwHarness) rows(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h iwHarness) catalogRows() int {
	return h.rows("SELECT count(*) FROM aws_catalog_resources WHERE service='iotwireless'")
}

func (h iwHarness) uplinks() int { return h.rows("SELECT count(*) FROM aws_iotwireless_uplinks") }

// iwHex builds a hexadecimal value of n digits at run time from a seed, so no
// literal key appears in the source.
func iwHex(seed, n int) string {
	return strings.Repeat(fmt.Sprintf("%x", seed%16), n)
}

// iwBase creates a destination, a device profile and a service profile in
// region and returns the two profile IDs.
func (h iwHarness) iwBase(region, destination string) (string, string) {
	h.t.Helper()
	r := h.in(region, "POST", "/destinations", map[string]any{"Name": destination, "ExpressionType": "RuleName", "Expression": "ProcessUplinks",
		"RoleArn": "arn:aws:iam::000000000000:role/iotwireless-destination"})
	expect(h.t, r, 201, "")
	dp := h.in(region, "POST", "/device-profiles", map[string]any{"Name": "class-a", "LoRaWAN": map[string]any{"MacVersion": "1.0.3", "RfRegion": "US915", "SupportsJoin": true}})
	expect(h.t, dp, 201, "")
	sp := h.in(region, "POST", "/service-profiles", map[string]any{"Name": "default", "LoRaWAN": map[string]any{"AddGwMetadata": true}})
	expect(h.t, sp, 201, "")
	return str(dp.body["Id"]), str(sp.body["Id"])
}

func iwDevice(destination, devEUI, dp, sp string) map[string]any {
	return map[string]any{"Type": "LoRaWAN", "Name": "sensor", "DestinationName": destination,
		"LoRaWAN": map[string]any{"DevEui": devEUI, "DeviceProfileId": dp, "ServiceProfileId": sp,
			"OtaaV1_0_x": map[string]any{"AppKey": iwHex(3, 32), "AppEui": iwHex(4, 16)}}}
}

func (h iwHarness) device(region, destination, devEUI, dp, sp string) string {
	h.t.Helper()
	r := h.in(region, "POST", "/wireless-devices", iwDevice(destination, devEUI, dp, sp))
	expect(h.t, r, 201, "")
	return str(r.body["Id"])
}

func TestIoTWirelessGatewayLifecycleOverTheWire(t *testing.T) {
	h := newIW(t)
	eui := "a1-b2-c3-d4-e5-f6-07-08"
	r := h.call("POST", "/wireless-gateways", map[string]any{"Name": "roof", "Description": "north",
		"LoRaWAN": map[string]any{"GatewayEui": eui, "RfRegion": "US915", "SubBands": []any{2}}, "Tags": []any{map[string]any{"Key": "team", "Value": "a"}}})
	expect(t, r, 201, "")
	id, arn := str(r.body["Id"]), str(r.body["Arn"])
	if arn != "arn:aws:iotwireless:us-east-1:000000000000:WirelessGateway/"+id || len(r.body) != 2 {
		t.Fatalf("create output %v", r.body)
	}
	for _, lookup := range []string{id + "?identifierType=WirelessGatewayId", "A1B2C3D4E5F60708?identifierType=GatewayEui", url.PathEscape("a1:b2:c3:d4:e5:f6:07:08") + "?identifierType=GatewayEui"} {
		got := h.call("GET", "/wireless-gateways/"+lookup, nil)
		expect(t, got, 200, "")
		lora := got.body["LoRaWAN"].(map[string]any)
		if got.body["Name"] != "roof" || got.body["Arn"] != arn || lora["GatewayEui"] != eui || lora["RfRegion"] != "US915" {
			t.Fatalf("get %s: %v", lookup, got.body)
		}
		if _, ok := got.body["Tags"]; ok {
			t.Fatalf("tags leaked into GetWirelessGateway: %v", got.body)
		}
	}
	expect(t, h.call("GET", "/wireless-gateways/roof?identifierType=ThingName", nil), 404, "ResourceNotFoundException")
	expect(t, h.call("GET", "/wireless-gateways/"+iwHex(9, 16)+"?identifierType=GatewayEui", nil), 404, "ResourceNotFoundException")
	// The same EUI in another notation is a duplicate; nothing is stored.
	dup := h.call("POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{"GatewayEui": "A1B2C3D4E5F60708"}})
	expect(t, dup, 409, "ConflictException")
	if h.catalogRows() != 1 {
		t.Fatalf("a refused gateway was stored")
	}
	// Another Region keeps its own gateways and EUIs.
	expect(t, h.in("ap-northeast-1", "POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{"GatewayEui": eui}}), 201, "")
	expect(t, h.in("ap-northeast-1", "GET", "/wireless-gateways/"+id+"?identifierType=WirelessGatewayId", nil), 404, "ResourceNotFoundException")

	expect(t, h.call("PATCH", "/wireless-gateways/"+id, map[string]any{"Name": "roof-2", "NetIdFilters": []any{"000013"}, "MaxEirp": 20.5,
		"JoinEuiFilters": []any{[]any{iwHex(1, 16), iwHex(2, 16)}}}), 204, "")
	got := h.call("GET", "/wireless-gateways/"+id+"?identifierType=WirelessGatewayId", nil)
	lora := got.body["LoRaWAN"].(map[string]any)
	if got.body["Name"] != "roof-2" || got.body["Description"] != "north" || fmt.Sprint(lora["NetIdFilters"]) != "[000013]" ||
		fmt.Sprint(lora["MaxEirp"]) != "20.5" || lora["GatewayEui"] != eui || fmt.Sprint(lora["SubBands"]) != "[2]" || len(lora["JoinEuiFilters"].([]any)) != 1 {
		t.Fatalf("update not merged into LoRaWAN: %v", got.body)
	}
	expect(t, h.call("PATCH", "/wireless-gateways/missing", map[string]any{"Name": "x"}), 404, "ResourceNotFoundException")
	expect(t, h.call("PATCH", "/wireless-gateways/"+id, map[string]any{"Name": "a#b"}), 400, "ValidationException")

	stats := h.call("GET", "/wireless-gateways/"+id+"/statistics", nil)
	expect(t, stats, 200, "")
	if stats.body["ConnectionStatus"] != "Disconnected" || stats.body["WirelessGatewayId"] != id || stats.body["LastUplinkReceivedAt"] != nil {
		t.Fatalf("statistics %v", stats.body)
	}
	expect(t, h.call("GET", "/wireless-gateways/missing/statistics", nil), 404, "ResourceNotFoundException")

	tags := h.call("GET", "/tags?resourceArn="+url.QueryEscape(arn), nil)
	expect(t, tags, 200, "")
	if fmt.Sprint(tags.body["Tags"]) != "[map[Key:team Value:a]]" {
		t.Fatalf("tags %v", tags.body)
	}
	expect(t, h.call("DELETE", "/wireless-gateways/"+id, nil), 204, "")
	expect(t, h.call("GET", "/wireless-gateways/"+id+"?identifierType=WirelessGatewayId", nil), 404, "ResourceNotFoundException")
	expect(t, h.call("DELETE", "/wireless-gateways/"+id, nil), 404, "ResourceNotFoundException")
}

func TestIoTWirelessGatewayListPagesWithBoundTokens(t *testing.T) {
	h := newIW(t)
	for i := 0; i < 3; i++ {
		expect(t, h.call("POST", "/wireless-gateways", map[string]any{"Name": fmt.Sprint("gw", i), "LoRaWAN": map[string]any{"GatewayEui": iwHex(i, 16)}}), 201, "")
	}
	var names []string
	token := ""
	for page := 0; page < 3; page++ {
		path := "/wireless-gateways?maxResults=1"
		if token != "" {
			path += "&nextToken=" + url.QueryEscape(token)
		}
		r := h.call("GET", path, nil)
		expect(t, r, 200, "")
		for _, item := range r.body["WirelessGatewayList"].([]any) {
			names = append(names, str(item.(map[string]any)["Name"]))
		}
		token = str(r.body["NextToken"])
	}
	if strings.Join(names, ",") != "gw0,gw1,gw2" || token != "" {
		t.Fatalf("pages %v token %q", names, token)
	}
	expect(t, h.call("GET", "/wireless-gateways?maxResults=0", nil), 400, "ValidationException")
}

func TestIoTWirelessDeviceRoutesTheTestUplinkToItsDestination(t *testing.T) {
	h := newIW(t)
	dp, sp := h.iwBase("us-east-1", "uplinks")
	devEUI := iwHex(10, 16)
	id := h.device("us-east-1", "uplinks", devEUI, dp, sp)
	arn := "arn:aws:iotwireless:us-east-1:000000000000:WirelessDevice/" + id
	for _, lookup := range []string{id + "?identifierType=WirelessDeviceId", strings.ToUpper(devEUI) + "?identifierType=DevEui"} {
		got := h.call("GET", "/wireless-devices/"+lookup, nil)
		expect(t, got, 200, "")
		lora := got.body["LoRaWAN"].(map[string]any)
		if got.body["Arn"] != arn || got.body["Type"] != "LoRaWAN" || got.body["DestinationName"] != "uplinks" || lora["DeviceProfileId"] != dp ||
			lora["OtaaV1_0_x"].(map[string]any)["AppKey"] != iwHex(3, 32) {
			t.Fatalf("get %s: %v", lookup, got.body)
		}
	}
	for _, kind := range []string{"ThingName", "SidewalkManufacturingSn"} {
		expect(t, h.call("GET", "/wireless-devices/x?identifierType="+kind, nil), 404, "ResourceNotFoundException")
	}
	stats := h.call("GET", "/wireless-devices/"+id+"/statistics", nil)
	expect(t, stats, 200, "")
	if len(stats.body) != 1 || stats.body["WirelessDeviceId"] != id {
		t.Fatalf("statistics before any uplink %v", stats.body)
	}

	test := h.call("POST", "/wireless-devices/"+id+"/test", nil)
	expect(t, test, 200, "")
	result := str(test.body["Result"])
	if !strings.Contains(result, "routed to destination uplinks (RuleName ProcessUplinks)") || !strings.Contains(result, "Nothing was delivered") {
		t.Fatalf("result %q", result)
	}
	first := "2026-12-13T09:30:15.123Z"
	stats = h.call("GET", "/wireless-devices/"+id+"/statistics", nil)
	lora, _ := stats.body["LoRaWAN"].(map[string]any)
	if stats.body["LastUplinkReceivedAt"] != first || lora["Timestamp"] != first || lora["DevEui"] != devEUI || len(lora) != 2 {
		t.Fatalf("statistics after the test %v", stats.body)
	}
	var payload, destination string
	if err := h.db.QueryRow("SELECT payload, destination FROM aws_iotwireless_uplinks WHERE device_arn=?", arn).Scan(&payload, &destination); err != nil {
		t.Fatal(err)
	}
	if payload != "SGVsbG8=" || destination != "uplinks" {
		t.Fatalf("recorded uplink %q to %q", payload, destination)
	}
	// A later test replaces the last uplink, a day and a half later too.
	h.now = h.now.Add(36*time.Hour + 7*time.Millisecond)
	expect(t, h.call("POST", "/wireless-devices/"+id+"/test", nil), 200, "")
	list := h.call("GET", "/wireless-devices", nil)
	expect(t, list, 200, "")
	items := list.body["WirelessDeviceList"].([]any)
	item := items[0].(map[string]any)
	if len(items) != 1 || item["LastUplinkReceivedAt"] != "2026-12-14T21:30:15.130Z" || item["Id"] != id || item["LoRaWAN"].(map[string]any)["DevEui"] != devEUI ||
		item["DestinationName"] != "uplinks" || item["Type"] != "LoRaWAN" || item["Arn"] != arn {
		t.Fatalf("list %v", list.body)
	}
	if _, leaked := item["LoRaWAN"].(map[string]any)["OtaaV1_0_x"]; leaked || h.uplinks() != 1 {
		t.Fatalf("list leaked keys or uplinks were not replaced: %v", item)
	}
	expect(t, h.call("POST", "/wireless-devices/missing/test", nil), 404, "ResourceNotFoundException")
	expect(t, h.call("GET", "/wireless-devices/missing/statistics", nil), 404, "ResourceNotFoundException")
	expect(t, h.call("DELETE", "/wireless-devices/"+id, nil), 204, "")
	if h.uplinks() != 0 || h.catalogRows() != 3 {
		t.Fatalf("deleting the device left its uplink or row")
	}
	expect(t, h.call("POST", "/wireless-devices/"+id+"/test", nil), 404, "ResourceNotFoundException")
}

func TestIoTWirelessDeviceRefusalsChangeNothing(t *testing.T) {
	h := newIW(t)
	dp, sp := h.iwBase("us-east-1", "uplinks")
	h.device("us-east-1", "uplinks", iwHex(10, 16), dp, sp)
	before := h.catalogRows()
	cases := []struct {
		name   string
		change func(map[string]any)
		status int
		code   string
	}{
		{"missing destination", func(in map[string]any) { in["DestinationName"] = "nowhere" }, 404, "ResourceNotFoundException"},
		{"missing device profile", func(in map[string]any) { in["LoRaWAN"].(map[string]any)["DeviceProfileId"] = "missing" }, 404, "ResourceNotFoundException"},
		{"missing service profile", func(in map[string]any) { in["LoRaWAN"].(map[string]any)["ServiceProfileId"] = "missing" }, 404, "ResourceNotFoundException"},
		{"duplicate DevEui in upper case", func(in map[string]any) { in["LoRaWAN"].(map[string]any)["DevEui"] = strings.ToUpper(iwHex(10, 16)) }, 409, "ConflictException"},
		{"Sidewalk type", func(in map[string]any) { in["Type"] = "Sidewalk"; delete(in, "LoRaWAN") }, 400, "ValidationException"},
		{"Sidewalk member", func(in map[string]any) { in["Sidewalk"] = map[string]any{"DeviceProfileId": dp} }, 400, "ValidationException"},
		{"positioning", func(in map[string]any) { in["Positioning"] = "Enabled" }, 400, "ValidationException"},
		{"geolocation application", func(in map[string]any) {
			in["LoRaWAN"].(map[string]any)["FPorts"] = map[string]any{"Applications": []any{map[string]any{"FPort": 3}}}
		}, 400, "ValidationException"},
		{"positioning ports", func(in map[string]any) {
			in["LoRaWAN"].(map[string]any)["FPorts"] = map[string]any{"Positioning": map[string]any{"Gnss": 3}}
		}, 400, "ValidationException"},
		{"refused name character", func(in map[string]any) { in["Name"] = "a$b" }, 400, "ValidationException"},
		{"NUL in name", func(in map[string]any) { in["Name"] = "a\x00b" }, 400, "ValidationException"},
		{"control character in description", func(in map[string]any) { in["Description"] = "line\nbreak" }, 400, "ValidationException"},
	}
	for _, c := range cases {
		in := iwDevice("uplinks", iwHex(11, 16), dp, sp)
		c.change(in)
		r := h.call("POST", "/wireless-devices", in)
		if r.status != c.status || r.code() != c.code {
			t.Errorf("%s: want %d %s, got %d %s", c.name, c.status, c.code, r.status, r.code())
		}
		if h.catalogRows() != before {
			t.Fatalf("%s stored a row", c.name)
		}
	}
	// Disabled positioning and plain FPorts are stored metadata.
	in := iwDevice("uplinks", iwHex(12, 16), dp, sp)
	in["Positioning"] = "Disabled"
	in["LoRaWAN"].(map[string]any)["FPorts"] = map[string]any{"Fuota": 201}
	r := h.call("POST", "/wireless-devices", in)
	expect(t, r, 201, "")
	got := h.call("GET", "/wireless-devices/"+str(r.body["Id"])+"?identifierType=WirelessDeviceId", nil)
	if got.body["Positioning"] != "Disabled" || fmt.Sprint(got.body["LoRaWAN"].(map[string]any)["FPorts"]) != "map[Fuota:201]" {
		t.Fatalf("metadata not echoed %v", got.body)
	}
	// Gateway names follow the same rule.
	expect(t, h.call("POST", "/wireless-gateways", map[string]any{"Name": "a<b", "LoRaWAN": map[string]any{}}), 400, "ValidationException")
	expect(t, h.call("POST", "/wireless-gateways", map[string]any{"Description": "a\x00", "LoRaWAN": map[string]any{}}), 400, "ValidationException")
	expect(t, h.call("POST", "/destinations", map[string]any{"Name": "d2", "ExpressionType": "RuleName", "Expression": "x\x01", "RoleArn": "arn:aws:iam::000000000000:role/r"}), 400, "ValidationException")
}

func TestIoTWirelessDeviceUpdateValidatesReferencesAndActivation(t *testing.T) {
	h := newIW(t)
	dp, sp := h.iwBase("us-east-1", "uplinks")
	otaa := h.device("us-east-1", "uplinks", iwHex(10, 16), dp, sp)
	abp := iwDevice("uplinks", iwHex(11, 16), dp, sp)
	lora := abp["LoRaWAN"].(map[string]any)
	delete(lora, "OtaaV1_0_x")
	lora["AbpV1_1"] = map[string]any{"DevAddr": iwHex(5, 8), "FCntStart": 1,
		"SessionKeys": map[string]any{"FNwkSIntKey": iwHex(6, 32), "SNwkSIntKey": iwHex(7, 32), "NwkSEncKey": iwHex(8, 32), "AppSKey": iwHex(9, 32)}}
	r := h.call("POST", "/wireless-devices", abp)
	expect(t, r, 201, "")
	abpID := str(r.body["Id"])
	expect(t, h.call("POST", "/destinations", map[string]any{"Name": "second", "ExpressionType": "MqttTopic", "Expression": "lorawan/up", "RoleArn": "arn:aws:iam::000000000000:role/r"}), 201, "")

	read := func(id string) map[string]any {
		got := h.call("GET", "/wireless-devices/"+id+"?identifierType=WirelessDeviceId", nil)
		expect(t, got, 200, "")
		return got.body
	}
	beforeOTAA := fmt.Sprint(read(otaa))
	expect(t, h.call("PATCH", "/wireless-devices/"+otaa, map[string]any{"DestinationName": "nowhere"}), 404, "ResourceNotFoundException")
	expect(t, h.call("PATCH", "/wireless-devices/"+otaa, map[string]any{"LoRaWAN": map[string]any{"DeviceProfileId": "missing"}}), 404, "ResourceNotFoundException")
	expect(t, h.call("PATCH", "/wireless-devices/"+otaa, map[string]any{"LoRaWAN": map[string]any{"AbpV1_1": map[string]any{"FCntStart": 9}}}), 400, "ValidationException")
	expect(t, h.call("PATCH", "/wireless-devices/"+otaa, map[string]any{"Sidewalk": map[string]any{}}), 400, "ValidationException")
	expect(t, h.call("PATCH", "/wireless-devices/"+otaa, map[string]any{"Name": "a^b"}), 400, "ValidationException")
	expect(t, h.call("PATCH", "/wireless-devices/"+otaa, map[string]any{"Description": "\x00"}), 400, "ValidationException")
	expect(t, h.call("PATCH", "/wireless-devices/missing", map[string]any{"Name": "x"}), 404, "ResourceNotFoundException")
	if fmt.Sprint(read(otaa)) != beforeOTAA {
		t.Fatal("a refused update changed the device")
	}
	expect(t, h.call("PATCH", "/wireless-devices/"+otaa, map[string]any{"DestinationName": "second", "Name": "renamed", "Positioning": "Disabled"}), 204, "")
	got := read(otaa)
	if got["DestinationName"] != "second" || got["Name"] != "renamed" || got["LoRaWAN"].(map[string]any)["DevEui"] != iwHex(10, 16) {
		t.Fatalf("update %v", got)
	}
	test := h.call("POST", "/wireless-devices/"+otaa+"/test", nil)
	if !strings.Contains(str(test.body["Result"]), "destination second (MqttTopic lorawan/up)") {
		t.Fatalf("the test did not follow the new destination: %v", test.body)
	}
	expect(t, h.call("PATCH", "/wireless-devices/"+abpID, map[string]any{"LoRaWAN": map[string]any{"AbpV1_1": map[string]any{"FCntStart": 9}}}), 204, "")
	updated := read(abpID)["LoRaWAN"].(map[string]any)["AbpV1_1"].(map[string]any)
	if fmt.Sprint(updated["FCntStart"]) != "9" || updated["DevAddr"] != iwHex(5, 8) || updated["SessionKeys"] == nil {
		t.Fatalf("FCntStart update %v", updated)
	}
}

func TestIoTWirelessRefusesDeletingResourcesDevicesUse(t *testing.T) {
	h := newIW(t)
	dp, sp := h.iwBase("us-east-1", "uplinks")
	id := h.device("us-east-1", "uplinks", iwHex(10, 16), dp, sp)
	// A device in another Region does not hold this Region's resources.
	dp2, sp2 := h.iwBase("ap-northeast-1", "uplinks")
	h.device("ap-northeast-1", "uplinks", iwHex(10, 16), dp2, sp2)
	for _, path := range []string{"/destinations/uplinks", "/device-profiles/" + dp, "/service-profiles/" + sp} {
		expect(t, h.call("DELETE", path, nil), 409, "ConflictException")
	}
	if h.catalogRows() != 8 {
		t.Fatal("a refused delete removed a row")
	}
	expect(t, h.call("DELETE", "/wireless-devices/"+id, nil), 204, "")
	for _, path := range []string{"/destinations/uplinks", "/device-profiles/" + dp, "/service-profiles/" + sp} {
		expect(t, h.call("DELETE", path, nil), 204, "")
	}
	for _, path := range []string{"/destinations/uplinks", "/device-profiles/" + dp2, "/service-profiles/" + sp2} {
		expect(t, h.in("ap-northeast-1", "DELETE", path, nil), 409, "ConflictException")
	}
}

func TestIoTWirelessListDevicesFiltersAndPages(t *testing.T) {
	h := newIW(t)
	dp, sp := h.iwBase("us-east-1", "uplinks")
	expect(t, h.call("POST", "/destinations", map[string]any{"Name": "other", "ExpressionType": "RuleName", "Expression": "R", "RoleArn": "arn:aws:iam::000000000000:role/r"}), 201, "")
	sp2 := h.call("POST", "/service-profiles", map[string]any{"Name": "second"})
	var ids []string
	for i := 0; i < 4; i++ {
		destination, service := "uplinks", sp
		if i == 1 {
			destination = "other"
		}
		if i == 3 {
			service = str(sp2.body["Id"])
		}
		ids = append(ids, h.device("us-east-1", destination, iwHex(i, 16), dp, service))
	}
	listIDs := func(query string) ([]string, string) {
		r := h.call("GET", "/wireless-devices?"+query, nil)
		expect(t, r, 200, "")
		var out []string
		for _, item := range r.body["WirelessDeviceList"].([]any) {
			out = append(out, str(item.(map[string]any)["Id"]))
		}
		return out, str(r.body["NextToken"])
	}
	if got, _ := listIDs("destinationName=other"); fmt.Sprint(got) != fmt.Sprint([]string{ids[1]}) {
		t.Fatalf("destination filter %v", got)
	}
	if got, _ := listIDs("serviceProfileId=" + str(sp2.body["Id"])); fmt.Sprint(got) != fmt.Sprint([]string{ids[3]}) {
		t.Fatalf("service profile filter %v", got)
	}
	if got, _ := listIDs("deviceProfileId=" + dp + "&wirelessDeviceType=LoRaWAN"); len(got) != 4 {
		t.Fatalf("device profile filter %v", got)
	}
	if got, _ := listIDs("deviceProfileId=missing"); len(got) != 0 {
		t.Fatalf("missing profile filter %v", got)
	}
	if got, _ := listIDs("wirelessDeviceType=Sidewalk"); len(got) != 0 {
		t.Fatalf("type filter %v", got)
	}
	var paged []string
	token := ""
	for page := 0; page < 2; page++ {
		query := "destinationName=uplinks&maxResults=2"
		if token != "" {
			query += "&nextToken=" + url.QueryEscape(token)
		}
		got, next := listIDs(query)
		paged = append(paged, got...)
		token = next
		if page == 0 {
			// A token belongs to its filters.
			expect(t, h.call("GET", "/wireless-devices?destinationName=other&nextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
			expect(t, h.in("ap-northeast-1", "GET", "/wireless-devices?destinationName=uplinks&maxResults=2&nextToken="+url.QueryEscape(token), nil), 400, "ValidationException")
		}
	}
	if fmt.Sprint(paged) != fmt.Sprint([]string{ids[0], ids[2], ids[3]}) || token != "" {
		t.Fatalf("pages %v token %q", paged, token)
	}
	expect(t, h.call("GET", "/wireless-devices?nextToken=bogus", nil), 400, "ValidationException")
	expect(t, h.call("GET", "/wireless-devices?maxResults=0", nil), 400, "ValidationException")
	expect(t, h.call("GET", "/wireless-devices?fuotaTaskId=t", nil), 400, "ValidationException")
	expect(t, h.call("GET", "/wireless-devices?multicastGroupId=m", nil), 400, "ValidationException")
	if got, _ := listIDs(""); len(got) != 4 {
		t.Fatalf("unfiltered list %v", got)
	}
	r := h.in("ap-northeast-1", "GET", "/wireless-devices", nil)
	if len(r.body["WirelessDeviceList"].([]any)) != 0 {
		t.Fatal("devices leaked across Regions")
	}
}

func TestIoTWirelessAuthorizationFollowsTheServiceReference(t *testing.T) {
	h := newIW(t)
	dp, sp := h.iwBase("us-east-1", "uplinks")
	prefix := "arn:aws:iotwireless:us-east-1:000000000000:"
	role := "arn:aws:iam::000000000000:role/iotwireless-destination"
	denied := func(key string, method, path string, input any, rows func() int) {
		t.Helper()
		before := rows()
		h.policy.deny[key] = true
		r := h.call(method, path, input)
		delete(h.policy.deny, key)
		expect(t, r, 403, "AccessDeniedException")
		if rows() != before {
			t.Fatalf("denied %s changed state", key)
		}
	}
	device := iwDevice("uplinks", iwHex(10, 16), dp, sp)
	device["Tags"] = []any{map[string]any{"Key": "k", "Value": "v"}}
	denied("iotwireless:CreateWirelessDevice "+prefix+"Destination/uplinks", "POST", "/wireless-devices", device, h.catalogRows)
	denied("iotwireless:CreateWirelessDevice "+prefix+"DeviceProfile/"+dp, "POST", "/wireless-devices", device, h.catalogRows)
	denied("iotwireless:CreateWirelessDevice "+prefix+"ServiceProfile/"+sp, "POST", "/wireless-devices", device, h.catalogRows)
	denied("iotwireless:TagResource", "POST", "/wireless-devices", device, h.catalogRows)
	denied("iam:PassRole "+role, "POST", "/destinations", map[string]any{"Name": "d2", "ExpressionType": "RuleName", "Expression": "R", "RoleArn": role}, h.catalogRows)
	denied("iotwireless:CreateDestination *", "POST", "/destinations", map[string]any{"Name": "d2", "ExpressionType": "RuleName", "Expression": "R", "RoleArn": role}, h.catalogRows)
	denied("iotwireless:CreateWirelessGateway *", "POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{}}, h.catalogRows)
	denied("iotwireless:TagResource", "POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{}, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}, h.catalogRows)
	// A create without tags needs no TagResource.
	h.policy.deny["iotwireless:TagResource"] = true
	delete(device, "Tags")
	r := h.call("POST", "/wireless-devices", device)
	delete(h.policy.deny, "iotwireless:TagResource")
	expect(t, r, 201, "")
	id := str(r.body["Id"])
	own := prefix + "WirelessDevice/" + id
	snapshot := func() int {
		return h.catalogRows()*1000 + h.uplinks()*100 + h.rows("SELECT count(*) FROM aws_catalog_resources WHERE document LIKE '%renamed%'")
	}
	denied("iotwireless:TestWirelessDevice "+own, "POST", "/wireless-devices/"+id+"/test", nil, h.uplinks)
	denied("iotwireless:UpdateWirelessDevice "+own, "PATCH", "/wireless-devices/"+id, map[string]any{"Name": "renamed"}, snapshot)
	denied("iotwireless:UpdateWirelessDevice "+prefix+"Destination/uplinks", "PATCH", "/wireless-devices/"+id, map[string]any{"Name": "renamed", "DestinationName": "uplinks"}, snapshot)
	denied("iotwireless:UpdateWirelessDevice "+prefix+"DeviceProfile/"+dp, "PATCH", "/wireless-devices/"+id, map[string]any{"Name": "renamed", "LoRaWAN": map[string]any{"DeviceProfileId": dp}}, snapshot)
	denied("iam:PassRole "+role, "PATCH", "/destinations/uplinks", map[string]any{"Description": "renamed", "RoleArn": role}, snapshot)
	denied("iotwireless:DeleteWirelessDevice "+own, "DELETE", "/wireless-devices/"+id, nil, h.catalogRows)
	for _, c := range [][3]string{
		{"iotwireless:GetWirelessDevice " + own, "GET", "/wireless-devices/" + id + "?identifierType=WirelessDeviceId"},
		{"iotwireless:GetWirelessDevice " + own, "GET", "/wireless-devices/" + iwHex(10, 16) + "?identifierType=DevEui"},
		{"iotwireless:GetWirelessDevice " + prefix + "WirelessDevice/*", "GET", "/wireless-devices/x?identifierType=ThingName"},
		{"iotwireless:GetWirelessDeviceStatistics " + own, "GET", "/wireless-devices/" + id + "/statistics"},
		{"iotwireless:ListWirelessDevices *", "GET", "/wireless-devices"},
		{"iotwireless:ListWirelessGateways *", "GET", "/wireless-gateways"},
		{"iotwireless:ListDestinations *", "GET", "/destinations"},
	} {
		denied(c[0], c[1], c[2], nil, h.catalogRows)
	}
	// An implicit deny (no matching allow) refuses too; an allow passes.
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		if action == "iotwireless:TestWirelessDevice" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	expect(t, h.call("POST", "/wireless-devices/"+id+"/test", nil), 403, "AccessDeniedException")
	expect(t, h.call("GET", "/wireless-devices/"+id+"/statistics", nil), 200, "")
	if h.uplinks() != 0 {
		t.Fatal("an implicitly denied test recorded an uplink")
	}
	h.engine.cfg.Authorize = h.policy.authorize
	h.policy.calls = nil
	expect(t, h.call("POST", "/wireless-devices/"+id+"/test", nil), 200, "")
	if fmt.Sprint(h.policy.calls) != "[simulator-admin iotwireless:TestWirelessDevice "+own+"]" {
		t.Fatalf("test authorization %v", h.policy.calls)
	}
	h.policy.calls = nil
	expect(t, h.call("POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{}, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 201, "")
	if len(h.policy.calls) != 2 || h.policy.calls[0] != "simulator-admin iotwireless:CreateWirelessGateway *" || !strings.HasPrefix(h.policy.calls[1], "simulator-admin iotwireless:TagResource "+prefix+"WirelessGateway/") {
		t.Fatalf("gateway create authorization %v", h.policy.calls)
	}
}

func TestIoTWirelessStateSurvivesARestart(t *testing.T) {
	h := newIW(t)
	dp, sp := h.iwBase("us-east-1", "uplinks")
	id := h.device("us-east-1", "uplinks", iwHex(10, 16), dp, sp)
	expect(t, h.call("POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{"GatewayEui": iwHex(2, 16)}}), 201, "")
	expect(t, h.call("POST", "/wireless-devices/"+id+"/test", nil), 200, "")
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{iotWireless})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	stats := h.call("GET", "/wireless-devices/"+id+"/statistics", nil)
	if stats.body["LastUplinkReceivedAt"] != "2026-12-13T09:30:15.123Z" {
		t.Fatalf("uplink lost on restart: %v", stats.body)
	}
	expect(t, h.call("GET", "/wireless-gateways/"+iwHex(2, 16)+"?identifierType=GatewayEui", nil), 200, "")
	expect(t, h.call("DELETE", "/destinations/uplinks", nil), 409, "ConflictException")
}

// Rows the previous release stored for destinations and profiles (generic
// catalog rows, written exactly as that code wrote them) keep working with
// the new device operations.
func TestIoTWirelessLoadsRowsOfThePreviousRelease(t *testing.T) {
	h := newIW(t)
	inject(t, h.db,
		`INSERT INTO aws_catalog_resources VALUES('iotwireless','us-east-1','destination','','old','old','arn:aws:iotwireless:us-east-1:000000000000:Destination/old','{"Arn":"arn:aws:iotwireless:us-east-1:000000000000:Destination/old","Expression":"Legacy","ExpressionType":"RuleName","Name":"old","RoleArn":"arn:aws:iam::000000000000:role/r"}','{"team":"a"}',500,1)`,
		`INSERT INTO aws_catalog_resources VALUES('iotwireless','us-east-1','deviceProfile','','11111111-2222-3333-4444-555555555555','p','arn:aws:iotwireless:us-east-1:000000000000:DeviceProfile/11111111-2222-3333-4444-555555555555','{"Arn":"arn:aws:iotwireless:us-east-1:000000000000:DeviceProfile/11111111-2222-3333-4444-555555555555","Id":"11111111-2222-3333-4444-555555555555","LoRaWAN":{"MacVersion":"1.0.3"},"Name":"p"}','{}',501,1)`,
		`UPDATE aws_catalog_sequence SET next=502 WHERE id=1`)
	got := h.call("GET", "/destinations/old", nil)
	expect(t, got, 200, "")
	if got.body["Expression"] != "Legacy" {
		t.Fatalf("legacy destination %v", got.body)
	}
	r := h.call("POST", "/wireless-devices", map[string]any{"Type": "LoRaWAN", "DestinationName": "old", "LoRaWAN": map[string]any{"DevEui": iwHex(1, 16), "DeviceProfileId": "11111111-2222-3333-4444-555555555555"}})
	expect(t, r, 201, "")
	test := h.call("POST", "/wireless-devices/"+str(r.body["Id"])+"/test", nil)
	if !strings.Contains(str(test.body["Result"]), "destination old (RuleName Legacy)") {
		t.Fatalf("test through a legacy destination %v", test.body)
	}
	expect(t, h.call("DELETE", "/device-profiles/11111111-2222-3333-4444-555555555555", nil), 409, "ConflictException")
	// A legacy destination without an expression is reported, not routed.
	inject(t, h.db, `INSERT INTO aws_catalog_resources VALUES('iotwireless','us-east-1','destination','','bare','bare','arn:aws:iotwireless:us-east-1:000000000000:Destination/bare','{"Arn":"arn:aws:iotwireless:us-east-1:000000000000:Destination/bare","Name":"bare"}','{}',600,1)`,
		`UPDATE aws_catalog_sequence SET next=601 WHERE id=1`)
	expect(t, h.call("PATCH", "/wireless-devices/"+str(r.body["Id"]), map[string]any{"DestinationName": "bare"}), 204, "")
	expect(t, h.call("POST", "/wireless-devices/"+str(r.body["Id"])+"/test", nil), 400, "ValidationException")
	if h.uplinks() != 1 || h.rows("SELECT count(*) FROM aws_iotwireless_uplinks WHERE destination='old'") != 1 {
		t.Fatal("a refused test replaced the last uplink")
	}
}

func TestIoTWirelessConcurrentTestsAndUpdatesNeverFail(t *testing.T) {
	h := newIW(t)
	dp, sp := h.iwBase("us-east-1", "uplinks")
	id := h.device("us-east-1", "uplinks", iwHex(10, 16), dp, sp)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []string
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var r reply
			switch i % 3 {
			case 0:
				r = h.call("POST", "/wireless-devices/"+id+"/test", nil)
			case 1:
				r = h.call("PATCH", "/wireless-devices/"+id, map[string]any{"Name": fmt.Sprint("n", i)})
			default:
				r = h.call("POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{"GatewayEui": iwHex(i, 16)}})
			}
			if r.status >= 500 {
				mu.Lock()
				failures = append(failures, r.raw)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("concurrent requests failed: %v", failures)
	}
	if h.uplinks() != 1 {
		t.Fatalf("uplinks %d", h.uplinks())
	}
}

func TestIoTWirelessUnboundOperationsAnswer501(t *testing.T) {
	h := newIW(t)
	for _, c := range [][2]string{{"POST", "/wireless-devices/x/data"}, {"PUT", "/wireless-devices/x/thing"}, {"POST", "/fuota-tasks"}, {"GET", "/multicast-groups"}} {
		var input any
		if c[0] != "GET" {
			input = map[string]any{}
		}
		r := h.call(c[0], c[1], input)
		expect(t, r, 501, "UnknownOperationException")
	}
}

func TestIoTWirelessEdgeReadsAndGatewayDenials(t *testing.T) {
	h := newIW(t)
	h.iwBase("us-east-1", "uplinks")
	// A LoRaWAN device without LoRaWAN members is accepted (the model requires
	// none) and its statistics carry no DevEui.
	r := h.call("POST", "/wireless-devices", map[string]any{"Type": "LoRaWAN", "DestinationName": "uplinks"})
	expect(t, r, 201, "")
	bare := str(r.body["Id"])
	expect(t, h.call("POST", "/wireless-devices/"+bare+"/test", nil), 200, "")
	stats := h.call("GET", "/wireless-devices/"+bare+"/statistics", nil)
	if fmt.Sprint(stats.body["LoRaWAN"]) != "map[Timestamp:2026-12-13T09:30:15.123Z]" {
		t.Fatalf("statistics of a device without DevEui %v", stats.body)
	}
	gw := h.call("POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{"GatewayEui": iwHex(1, 16)}})
	expect(t, gw, 201, "")
	id := str(gw.body["Id"])
	own := "arn:aws:iotwireless:us-east-1:000000000000:WirelessGateway/" + id
	for key, c := range map[string][2]string{
		"iotwireless:UpdateWirelessGateway " + own:                                                    {"PATCH", "/wireless-gateways/" + id},
		"iotwireless:GetWirelessGatewayStatistics " + own:                                             {"GET", "/wireless-gateways/" + id + "/statistics"},
		"iotwireless:GetWirelessGateway arn:aws:iotwireless:us-east-1:000000000000:WirelessGateway/*": {"GET", "/wireless-gateways/" + iwHex(2, 16) + "?identifierType=GatewayEui"},
	} {
		h.policy.deny[key] = true
		var input any
		if c[0] == "PATCH" {
			input = map[string]any{"Name": "denied"}
		}
		expect(t, h.call(c[0], c[1], input), 403, "AccessDeniedException")
		delete(h.policy.deny, key)
	}
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE document LIKE '%denied%'") != 0 {
		t.Fatal("a denied gateway update was stored")
	}
	// A device whose destination row is gone (only reachable through stored
	// state) answers not found and records nothing new.
	inject(t, h.db, `DELETE FROM aws_catalog_resources WHERE kind='destination'`)
	expect(t, h.call("POST", "/wireless-devices/"+bare+"/test", nil), 404, "ResourceNotFoundException")
	// A damaged stored device answers 500 and stays as it was.
	inject(t, h.db, `UPDATE aws_catalog_resources SET document='not json' WHERE id='`+bare+`'`)
	for _, path := range []string{"/wireless-devices/" + bare + "/statistics", "/wireless-devices"} {
		if r := h.call("GET", path, nil); r.status != 500 {
			t.Fatalf("%s over a damaged device: %d %s", path, r.status, r.raw)
		}
	}
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE document='not json'") != 1 {
		t.Fatal("the damaged row was changed")
	}
}

// The served reference must make an unsigned request name the service: the
// IoT Wireless REST paths (/destinations, /wireless-gateways and the others)
// are otherwise claimed by no service, and the server routes them to S3.
func TestIoTWirelessServedReferenceRoutesUnsignedRequests(t *testing.T) {
	h := newIW(t)
	h.iwBase("us-east-1", "uplinks")
	document := h.engine.OpenAPI()["iotwireless"]
	paths := document["paths"].(map[string]any)
	checked := 0
	for path, entry := range paths {
		for method, raw := range entry.(map[string]any) {
			header := raw.(map[string]any)["parameters"].([]any)[0].(map[string]any)
			schema := header["schema"].(map[string]any)
			if header["name"] != "X-Simulator-Service" || header["required"] != true || schema["default"] != "iotwireless" || header["example"] != "iotwireless" {
				t.Fatalf("%s %s: the routing header must be required with a default: %v", method, path, header)
			}
			checked++
		}
	}
	if checked < len(iotWireless.Ops) {
		t.Fatalf("only %d operations in the reference", checked)
	}
	// What Scalar sends: no signature, only the header the reference names.
	for _, path := range []string{"/destinations", "/wireless-gateways", "/wireless-devices", "/device-profiles", "/service-profiles"} {
		bare := httptest.NewRequest("GET", path, nil)
		if h.engine.Owns(bare) {
			t.Fatalf("an unsigned %s without the header is owned; the header would not be needed", path)
		}
		routed := httptest.NewRequest("GET", path, nil)
		routed.Header.Set("X-Simulator-Service", "iotwireless")
		r := h.do(routed)
		expect(t, r, 200, "")
	}
	routed := httptest.NewRequest("POST", "/wireless-gateways", strings.NewReader(`{"LoRaWAN":{}}`))
	routed.Header.Set("X-Simulator-Service", "iotwireless")
	expect(t, h.do(routed), 201, "")
}

func TestIoTWirelessRefusesReservedTagKeys(t *testing.T) {
	h := newIW(t)
	h.iwBase("us-east-1", "uplinks")
	before := h.catalogRows()
	for _, key := range []string{"aws:x", "AWS:x", "Aws:team"} {
		tags := []any{map[string]any{"Key": key, "Value": "v"}}
		expect(t, h.call("POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{}, "Tags": tags}), 400, "ValidationException")
		expect(t, h.call("POST", "/destinations", map[string]any{"Name": "d2", "ExpressionType": "RuleName", "Expression": "R", "RoleArn": "arn:aws:iam::000000000000:role/r", "Tags": tags}), 400, "ValidationException")
		expect(t, h.call("POST", "/tags?resourceArn="+url.QueryEscape("arn:aws:iotwireless:us-east-1:000000000000:Destination/uplinks"), map[string]any{"Tags": tags}), 400, "ValidationException")
	}
	if h.catalogRows() != before || h.rows("SELECT count(*) FROM aws_catalog_resources WHERE tags LIKE '%aws:%' COLLATE NOCASE") != 0 {
		t.Fatal("a reserved tag key was stored")
	}
	// A key the previous release accepted stays removable.
	inject(t, h.db, `UPDATE aws_catalog_resources SET tags='{"aws:old":"v"}' WHERE kind='destination'`)
	expect(t, h.call("DELETE", "/tags?resourceArn="+url.QueryEscape("arn:aws:iotwireless:us-east-1:000000000000:Destination/uplinks")+"&tagKeys=aws%3Aold", nil), 204, "")
	expect(t, h.call("POST", "/wireless-gateways", map[string]any{"LoRaWAN": map[string]any{}, "Tags": []any{map[string]any{"Key": "awsx:ok", "Value": "v"}}}), 201, "")
}
