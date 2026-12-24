package server

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// One vehicle's fixture reaches the campaigns' own S3 bucket and Timestream
// table: only what each RUNNING campaign collects, and only with its role.
func TestFleetWiseTelemetryReachesCampaignDestinations(t *testing.T) {
	operator, closeOwner := openSESDomainClient(t, filepath.Join(t.TempDir(), "fleet.db"), "a")
	defer closeOwner()
	send := func(contentType, target, body string) map[string]any {
		t.Helper()
		r := httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(body))
		r.Header.Set("X-Simulator-Token", operator.token)
		r.Header.Set("X-Simulator-Region", "us-east-1")
		r.Header.Set("Content-Type", contentType)
		if target == "" {
			r.Header.Set("X-Simulator-Service", "iam")
		} else {
			r.Header.Set("X-Amz-Target", target)
		}
		w := httptest.NewRecorder()
		operator.h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %s", target, body, w.Code, w.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	timestream := func(op, body string) map[string]any {
		return send("application/x-amz-json-1.0", "Timestream_20181101."+op, body)
	}
	fleetwise := func(op, format string, args ...any) string {
		arn, _ := send("application/x-amz-json-1.0", "IoTAutobahnControlPlane."+op, fmt.Sprintf(format, args...))["arn"].(string)
		return arn
	}
	const table = "arn:aws:timestream:us-east-1:000000000000:database/fleet/table/telemetry"
	for _, role := range []string{"fleet", "closed"} {
		send("application/x-www-form-urlencoded", "", url.Values{"Version": {"2010-05-08"}, "Action": {"CreateRole"}, "RoleName": {role},
			"AssumeRolePolicyDocument": {`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"iotfleetwise.amazonaws.com"},"Action":"sts:AssumeRole"}]}`}}.Encode())
	}
	send("application/x-www-form-urlencoded", "", url.Values{"Version": {"2010-05-08"}, "Action": {"PutRolePolicy"}, "RoleName": {"fleet"}, "PolicyName": {"write"},
		"PolicyDocument": {`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"timestream:WriteRecords","Resource":"` + table + `"}]}`}}.Encode())
	operator.call("s3", "PUT", "/fleet-data", "", 200)
	timestream("CreateDatabase", `{"DatabaseName":"fleet"}`)
	timestream("CreateTable", `{"DatabaseName":"fleet","TableName":"telemetry"}`)

	signals := fleetwise("CreateSignalCatalog", `{"name":"cat","nodes":[{"sensor":{"fullyQualifiedName":"Vehicle.Speed","dataType":"DOUBLE"}},{"sensor":{"fullyQualifiedName":"Vehicle.Door","dataType":"BOOLEAN"}},{"attribute":{"fullyQualifiedName":"Vehicle.Make","dataType":"STRING"}}]}`)
	model := fleetwise("CreateModelManifest", `{"name":"car","signalCatalogArn":%q,"nodes":["Vehicle.Speed","Vehicle.Door","Vehicle.Make"]}`, signals)
	fleetwise("UpdateModelManifest", `{"name":"car","status":"ACTIVE"}`)
	const can = `{"fullyQualifiedName":%q,"type":"CAN_SIGNAL","interfaceId":"can0","canSignal":{"messageId":%d,"isBigEndian":false,"isSigned":false,"startBit":0,"offset":0,"factor":1,"length":8}}`
	decoder := fleetwise("CreateDecoderManifest", `{"name":"can","modelManifestArn":%q,"networkInterfaces":[{"interfaceId":"can0","type":"CAN_INTERFACE","canInterface":{"name":"can0"}}],"signalDecoders":[`+can+`,`+can+`]}`, model, "Vehicle.Speed", 1, "Vehicle.Door", 2)
	fleetwise("UpdateDecoderManifest", `{"name":"can","status":"ACTIVE"}`)
	vehicle := fleetwise("CreateVehicle", `{"vehicleName":"car-1","modelManifestArn":%q,"decoderManifestArn":%q,"attributes":{"Vehicle.Make":"Example"}}`, model, decoder)
	const periodic = `{"timeBasedCollectionScheme":{"periodMs":10000}}`
	const fast = "{\"conditionBasedCollectionScheme\":{\"triggerMode\":\"RISING_EDGE\",\"expression\":\"$variable.`Vehicle.Speed` > 100.0 && !$variable.`Vehicle.Door`\"}}"
	toRole := func(role string) string {
		return `{"timestreamConfig":{"timestreamTableArn":"` + table + `","executionRoleArn":"arn:aws:iam::000000000000:role/` + role + `"}}`
	}
	for _, c := range []struct{ name, scheme, signals, destination string }{
		{"periodic", periodic, `{"name":"Vehicle.Speed","maxSampleCount":1}`, `{"s3Config":{"bucketArn":"arn:aws:s3:::fleet-data","dataFormat":"JSON","prefix":"cars"}}`},
		{"fast", fast, `{"name":"Vehicle.*"}`, toRole("fleet")},
		{"denied", fast, `{"name":"Vehicle.*"}`, toRole("closed")},
		{"waiting", periodic, `{"name":"Vehicle.Speed"}`, toRole("fleet")},
	} {
		fleetwise("CreateCampaign", `{"name":%q,"signalCatalogArn":%q,"targetArn":%q,"collectionScheme":%s,"signalsToCollect":[%s],"dataExtraDimensions":["Vehicle.Make"],"dataDestinationConfigs":[%s]}`, c.name, signals, vehicle, c.scheme, c.signals, c.destination)
		if c.name != "waiting" {
			fleetwise("UpdateCampaign", `{"name":%q,"action":"APPROVE"}`, c.name)
		}
	}

	start := time.Now().Add(-time.Minute).Truncate(10 * time.Second).UnixMilli()
	var samples []string
	sample := func(after int64, signal, value string) {
		samples = append(samples, fmt.Sprintf(`{"signal":%q,"timeMs":%d,"value":%s}`, signal, start+after, value))
	}
	sample(0, "Vehicle.Speed", "50")
	sample(0, "Vehicle.Door", "false")
	sample(1000, "Vehicle.Speed", "120.5") // the condition holds: one event with this sample
	sample(2000, "Vehicle.Speed", "130")   // it still holds, so no new edge
	sample(11000, "Vehicle.Speed", "140")
	sample(11000, "Vehicle.Door", "true")
	sample(12000, "Vehicle.Door", "false") // it holds again
	fixture := `{"region":"us-east-1","vehicleName":"car-1","samples":[` + strings.Join(samples, ",") + `]}`

	const control = "/_simulator/v1/iotfleetwise/telemetry"
	operator.call("", "POST", control, strings.Replace(fixture, `"Vehicle.Door"`, `"Vehicle.Make"`, 1), 400)
	var got catalog.FleetWiseIngestion
	if err := json.Unmarshal(operator.call("", "POST", control, fixture, 200), &got); err != nil || len(got.Campaigns) != 4 {
		t.Fatalf("ingestion %+v %v", got, err)
	}
	for i, want := range []struct{ events, collected, delivered int }{{2, 2, 2}, {2, 2, 2}, {2, 2, 0}, {0, 0, 0}} {
		c, delivered, reason := got.Campaigns[i], 0, got.Campaigns[i].Reason
		for _, d := range c.Deliveries {
			delivered, reason = delivered+d.DeliveredRows, reason+d.Reason
		}
		if c.Events != want.events || c.CollectedRows != want.collected || delivered != want.delivered || (reason == "") != (delivered > 0) {
			t.Errorf("campaign %+v", c)
		}
	}
	key := strings.TrimPrefix(got.Campaigns[0].Deliveries[0].Destination, "s3://fleet-data/")
	zipped, err := gzip.NewReader(bytes.NewReader(operator.call("s3", "GET", "/fleet-data/"+key, "", 200)))
	if err != nil || !strings.HasPrefix(key, "cars/processed-data/year=") {
		t.Fatal(key, err)
	}
	lines, _ := io.ReadAll(zipped)
	if text := string(lines); strings.Count(text, "\n") != 2 || !strings.Contains(text, `"measure_value_DOUBLE":130,"name":"periodic"`) || !strings.Contains(text, `"measure_value_DOUBLE":140,`) {
		t.Fatalf("object %s", lines)
	}
	rows, _ := json.Marshal(timestream("Query", `{"QueryString":"SELECT name, \"Vehicle.Make\", measure_name, measure_value::double, measure_value::boolean FROM \"fleet\".\"telemetry\" ORDER BY time"}`)["Rows"])
	if want := `[{"Data":[{"ScalarValue":"fast"},{"ScalarValue":"Example"},{"ScalarValue":"Vehicle.Speed"},{"ScalarValue":"120.5"},{"NullValue":true}]},` +
		`{"Data":[{"ScalarValue":"fast"},{"ScalarValue":"Example"},{"ScalarValue":"Vehicle.Door"},{"NullValue":true},{"ScalarValue":"false"}]}]`; string(rows) != want {
		t.Fatalf("rows %s", rows)
	}
}
