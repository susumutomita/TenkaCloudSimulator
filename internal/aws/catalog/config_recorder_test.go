package catalog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const configRole = "arn:aws:iam::000000000000:role/config-recorder"

type configTest struct{ *harness }

var configServices = []*Service{awsConfig, acm, athena, cloudTrail, codeBuild, eventBridge, rds, redshift}

func newConfigTest(t *testing.T) *configTest {
	t.Helper()
	c := &configTest{newHarness(t, configServices...)}
	// A clock with milliseconds, so a comparison in whole seconds would show.
	c.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	return c
}

// call sends one JSON 1.1 operation of a bound model, signed for a Region.
func (c *configTest) call(region, model, op string, input any) reply {
	c.t.Helper()
	b := c.binding(model)
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	return c.do(req)
}

func (c *configTest) in(region, op string, input any) reply {
	c.t.Helper()
	return c.call(region, "config", op, input)
}

func (c *configTest) config(op string, input any) reply {
	c.t.Helper()
	return c.in("us-east-1", op, input)
}

func (c *configTest) ok(op string, input any) map[string]any {
	c.t.Helper()
	r := c.config(op, input)
	expect(c.t, r, 200, "")
	return r.body
}

func (c *configTest) tick(d time.Duration) { c.now = c.now.Add(d) }

// record creates the recorder and delivery channel of a Region and starts it.
func (c *configTest) record(region string, group map[string]any) {
	c.t.Helper()
	recorder := map[string]any{"roleARN": configRole}
	if group != nil {
		recorder["recordingGroup"] = group
	}
	expect(c.t, c.in(region, "PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": recorder}), 200, "")
	expect(c.t, c.in(region, "PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{"s3BucketName": "config-bucket"}}), 200, "")
	expect(c.t, c.in(region, "StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
}

func (c *configTest) workGroup(region, name string, tags map[string]string) {
	c.t.Helper()
	input := map[string]any{"Name": name}
	if tags != nil {
		list := []any{}
		for key, value := range tags {
			list = append(list, map[string]any{"Key": key, "Value": value})
		}
		input["Tags"] = list
	}
	expect(c.t, c.call(region, "athena", "CreateWorkGroup", input), 200, "")
}

func (c *configTest) history(resourceType, id string, more map[string]any) []map[string]any {
	c.t.Helper()
	input := map[string]any{"resourceType": resourceType, "resourceId": id}
	for key, value := range more {
		input[key] = value
	}
	body := c.ok("GetResourceConfigHistory", input)
	items := []map[string]any{}
	for _, item := range body["configurationItems"].([]any) {
		items = append(items, item.(map[string]any))
	}
	return items
}

func configStatuses(items []map[string]any) string {
	names := make([]string, len(items))
	for i, item := range items {
		names[i] = str(item["configurationItemStatus"])
	}
	return strings.Join(names, ",")
}

// dump renders every AWS Config table and every catalog row, so a refused
// call can be compared with the state before it.
func (c *configTest) dump() string {
	c.t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT service, region, kind, id, name, arn, document, tags, generation FROM aws_catalog_resources ORDER BY arn",
		"SELECT * FROM aws_config_delivery_channels ORDER BY region", "SELECT * FROM aws_config_recorder_status ORDER BY region",
		"SELECT * FROM aws_config_reevaluations ORDER BY region", "SELECT * FROM aws_config_resources ORDER BY region, resource_type, resource_id",
		"SELECT * FROM aws_config_items ORDER BY state_id", "SELECT * FROM aws_config_evaluations ORDER BY id",
		"SELECT * FROM aws_config_rule_status ORDER BY rule_arn"} {
		rows, err := c.db.Query(query)
		if err != nil {
			c.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				c.t.Fatal(err)
			}
			fmt.Fprintln(&out, values...)
		}
		rows.Close()
		fmt.Fprintln(&out, "--")
	}
	return out.String()
}

// restart builds a new engine on the same database, as a process restart does.
func (c *configTest) restart(authorize Authorizer) {
	c.t.Helper()
	cfg := c.engine.cfg
	if authorize != nil {
		cfg.Authorize = authorize
	}
	engine, err := New(c.db, cfg, configServices)
	if err != nil {
		c.t.Fatal(err)
	}
	c.engine = engine
}

// epoch asserts the JSON 1.1 wire type of a timestamp: epoch seconds as a
// number, with the engine clock's milliseconds.
func (c *configTest) epoch(value any, want time.Time) {
	c.t.Helper()
	number, ok := value.(json.Number)
	if !ok || number.String() != fmt.Sprintf("%d.%03d", want.Unix(), want.Nanosecond()/1_000_000) {
		c.t.Fatalf("timestamp %T %v, want epoch seconds of %s", value, value, want)
	}
}

func TestConfigRecorderLifecycleOverTheWire(t *testing.T) {
	c := newConfigTest(t)
	if got := c.ok("DescribeConfigurationRecorders", map[string]any{}); len(got["ConfigurationRecorders"].([]any)) != 0 {
		t.Fatalf("a fresh Region has no recorder: %v", got)
	}
	if got := c.ok("DescribeConfigurationRecorderStatus", map[string]any{}); len(got["ConfigurationRecordersStatus"].([]any)) != 0 {
		t.Fatalf("a fresh Region has no recorder status: %v", got)
	}
	expect(t, c.config("DescribeConfigurationRecorders", map[string]any{"ConfigurationRecorderNames": []any{"default"}}), 400, "NoSuchConfigurationRecorderException")
	expect(t, c.config("StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 400, "NoSuchConfigurationRecorderException")
	expect(t, c.config("PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{"s3BucketName": "b"}}), 400, "NoAvailableConfigurationRecorderException")

	expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole},
		"Tags": []any{map[string]any{"Key": "team", "Value": "audit"}}}), 200, "")
	described := c.ok("DescribeConfigurationRecorders", map[string]any{})["ConfigurationRecorders"].([]any)[0].(map[string]any)
	arn := str(described["arn"])
	if !strings.HasPrefix(arn, "arn:aws:config:us-east-1:000000000000:configuration-recorder/default/") || len(arn) != len("arn:aws:config:us-east-1:000000000000:configuration-recorder/default/")+16 {
		t.Fatalf("recorder ARN %q", arn)
	}
	want := map[string]any{"arn": arn, "name": "default", "roleARN": configRole, "recordingScope": "PAID",
		"recordingMode": map[string]any{"recordingFrequency": "CONTINUOUS"},
		"recordingGroup": map[string]any{"allSupported": true, "includeGlobalResourceTypes": false, "resourceTypes": []any{},
			"recordingStrategy": map[string]any{"useOnly": "ALL_SUPPORTED_RESOURCE_TYPES"}}}
	if fmt.Sprint(described) != fmt.Sprint(want) {
		t.Fatalf("described %v\nwant %v", described, want)
	}
	if tags := c.ok("ListTagsForResource", map[string]any{"ResourceArn": arn})["Tags"].([]any); fmt.Sprint(tags) != "[map[Key:team Value:audit]]" {
		t.Fatalf("creation tags %v", tags)
	}
	// What Describe returns is accepted again; tags of a later request are ignored.
	expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": described, "Tags": []any{map[string]any{"Key": "team", "Value": "other"}}}), 200, "")
	if tags := c.ok("ListTagsForResource", map[string]any{"ResourceArn": arn})["Tags"].([]any); fmt.Sprint(tags) != "[map[Key:team Value:audit]]" {
		t.Fatalf("a second PutConfigurationRecorder must not change tags: %v", tags)
	}
	for _, by := range []map[string]any{{"ConfigurationRecorderNames": []any{"default"}}, {"Arn": arn}} {
		if got := c.ok("DescribeConfigurationRecorders", by)["ConfigurationRecorders"].([]any); len(got) != 1 {
			t.Fatalf("describe by %v: %v", by, got)
		}
	}
	expect(t, c.config("DescribeConfigurationRecorders", map[string]any{"Arn": arn + "x"}), 400, "NoSuchConfigurationRecorderException")
	expect(t, c.config("DescribeConfigurationRecorders", map[string]any{"ConfigurationRecorderNames": []any{"default", "other"}}), 400, "ValidationException")
	expect(t, c.config("DescribeConfigurationRecorders", map[string]any{"ConfigurationRecorderNames": []any{"default"}, "Arn": arn}), 400, "ValidationException")
	expect(t, c.config("DescribeConfigurationRecorderStatus", map[string]any{"ServicePrincipal": "securityhub.amazonaws.com"}), 400, "ValidationException")
	expect(t, c.config("DescribeConfigurationRecorderStatus", map[string]any{"ConfigurationRecorderNames": []any{"other"}}), 400, "NoSuchConfigurationRecorderException")

	status := c.ok("DescribeConfigurationRecorderStatus", map[string]any{})["ConfigurationRecordersStatus"].([]any)[0].(map[string]any)
	if fmt.Sprint(status) != fmt.Sprint(map[string]any{"arn": arn, "name": "default", "recording": false}) {
		t.Fatalf("status before the first start %v", status)
	}
	// One recorder per Region: another name is refused, the same name updates.
	expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"name": "second", "roleARN": configRole}}), 400, "MaxNumberOfConfigurationRecordersExceededException")
	expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole + "-2"}}), 200, "")
	if got := c.ok("DescribeConfigurationRecorders", map[string]any{})["ConfigurationRecorders"].([]any)[0].(map[string]any); got["roleARN"] != configRole+"-2" || got["arn"] != arn {
		t.Fatalf("update in place %v", got)
	}

	// A recorder starts only with a delivery channel.
	expect(t, c.config("StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 400, "NoAvailableDeliveryChannelException")
	expect(t, c.config("PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{}}), 400, "NoSuchBucketException")
	expect(t, c.config("PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{"s3BucketName": "config-bucket", "s3KeyPrefix": "logs"}}), 200, "")
	channels := c.ok("DescribeDeliveryChannels", map[string]any{})["DeliveryChannels"].([]any)
	if fmt.Sprint(channels) != fmt.Sprint([]any{map[string]any{"name": "default", "s3BucketName": "config-bucket", "s3KeyPrefix": "logs"}}) {
		t.Fatalf("delivery channels %v", channels)
	}
	expect(t, c.config("PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{"name": "second", "s3BucketName": "b"}}), 400, "MaxNumberOfDeliveryChannelsExceededException")
	expect(t, c.config("PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{"s3BucketName": "other-bucket"}}), 200, "")
	if got := c.ok("DescribeDeliveryChannels", map[string]any{"DeliveryChannelNames": []any{"default"}})["DeliveryChannels"].([]any)[0].(map[string]any); fmt.Sprint(got) != "map[name:default s3BucketName:other-bucket]" {
		t.Fatalf("PutDeliveryChannel replaces the channel: %v", got)
	}
	expect(t, c.config("DescribeDeliveryChannels", map[string]any{"DeliveryChannelNames": []any{"missing"}}), 400, "NoSuchDeliveryChannelException")
	for _, member := range []map[string]any{{"snsTopicARN": "arn:aws:sns:us-east-1:000000000000:t"}, {"s3KmsKeyArn": "arn:aws:kms:us-east-1:000000000000:key/k"},
		{"configSnapshotDeliveryProperties": map[string]any{"deliveryFrequency": "One_Hour"}}} {
		member["s3BucketName"] = "b"
		before := c.dump()
		r := c.config("PutDeliveryChannel", map[string]any{"DeliveryChannel": member})
		if r.status != 400 || r.code() != "ValidationException" || !strings.Contains(r.raw, "not supported") || c.dump() != before {
			t.Fatalf("a delivery member that would be ignored must be refused: %d %s", r.status, r.raw)
		}
	}

	started := c.now
	expect(t, c.config("StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	c.tick(90 * time.Second)
	// Starting a running recorder changes nothing.
	expect(t, c.config("StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	status = c.ok("DescribeConfigurationRecorderStatus", map[string]any{"ConfigurationRecorderNames": []any{"default"}})["ConfigurationRecordersStatus"].([]any)[0].(map[string]any)
	if status["recording"] != true || status["lastStatus"] != "Success" || status["lastStopTime"] != nil {
		t.Fatalf("status of a running recorder %v", status)
	}
	c.epoch(status["lastStartTime"], started)
	c.epoch(status["lastStatusChangeTime"], started)
	expect(t, c.config("DeleteDeliveryChannel", map[string]any{"DeliveryChannelName": "default"}), 400, "LastDeliveryChannelDeleteFailedException")
	expect(t, c.config("DeleteDeliveryChannel", map[string]any{"DeliveryChannelName": "missing"}), 400, "NoSuchDeliveryChannelException")

	stopped := c.now
	expect(t, c.config("StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	c.tick(time.Minute)
	expect(t, c.config("StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	status = c.ok("DescribeConfigurationRecorderStatus", map[string]any{"Arn": arn})["ConfigurationRecordersStatus"].([]any)[0].(map[string]any)
	if status["recording"] != false {
		t.Fatalf("status of a stopped recorder %v", status)
	}
	c.epoch(status["lastStopTime"], stopped)
	c.epoch(status["lastStartTime"], started)
	expect(t, c.config("StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "other"}), 400, "NoSuchConfigurationRecorderException")
	expect(t, c.config("DeleteConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "other"}), 400, "NoSuchConfigurationRecorderException")
	expect(t, c.config("DeleteDeliveryChannel", map[string]any{"DeliveryChannelName": "default"}), 200, "")
	expect(t, c.config("DeleteConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	if got := c.ok("DescribeConfigurationRecorders", map[string]any{}); len(got["ConfigurationRecorders"].([]any)) != 0 {
		t.Fatalf("recorder survived its deletion: %v", got)
	}
	// A new recorder starts from a clean status and a new ARN.
	expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"name": "again", "roleARN": configRole}}), 200, "")
	status = c.ok("DescribeConfigurationRecorderStatus", map[string]any{})["ConfigurationRecordersStatus"].([]any)[0].(map[string]any)
	if status["name"] != "again" || status["arn"] == arn || len(status) != 3 || status["recording"] != false {
		t.Fatalf("a new recorder inherits no status: %v", status)
	}
}

func TestConfigRecorderInputIsValidatedBeforeAnythingIsStored(t *testing.T) {
	c := newConfigTest(t)
	recorder := func(members map[string]any) map[string]any {
		members["roleARN"] = configRole
		return map[string]any{"ConfigurationRecorder": members}
	}
	types := []any{"AWS::Athena::WorkGroup"}
	exclusion := map[string]any{"resourceTypes": types}
	strategy := func(name string) map[string]any { return map[string]any{"useOnly": name} }
	for name, test := range map[string]struct {
		input map[string]any
		code  string
	}{
		"missing role":                {map[string]any{"ConfigurationRecorder": map[string]any{}}, "InvalidRoleException"},
		"empty role":                  {map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": ""}}, "InvalidRoleException"},
		"reserved name":               {recorder(map[string]any{"name": "AWSConfigurationRecorderForSecurityHub"}), "InvalidConfigurationRecorderNameException"},
		"service-linked":              {recorder(map[string]any{"servicePrincipal": "securityhub.amazonaws.com"}), "UnmodifiableEntityException"},
		"empty group":                 {recorder(map[string]any{"recordingGroup": map[string]any{}}), "InvalidRecordingGroupException"},
		"all false":                   {recorder(map[string]any{"recordingGroup": map[string]any{"allSupported": false, "includeGlobalResourceTypes": false, "resourceTypes": []any{}}}), "InvalidRecordingGroupException"},
		"all with types":              {recorder(map[string]any{"recordingGroup": map[string]any{"allSupported": true, "resourceTypes": types}}), "InvalidRecordingGroupException"},
		"all with exclusion strategy": {recorder(map[string]any{"recordingGroup": map[string]any{"allSupported": true, "recordingStrategy": strategy("EXCLUSION_BY_RESOURCE_TYPES")}}), "InvalidRecordingGroupException"},
		"all with excluded types":     {recorder(map[string]any{"recordingGroup": map[string]any{"allSupported": true, "exclusionByResourceTypes": exclusion}}), "InvalidRecordingGroupException"},
		"global without all":          {recorder(map[string]any{"recordingGroup": map[string]any{"includeGlobalResourceTypes": true, "resourceTypes": types}}), "InvalidRecordingGroupException"},
		"exclusion without strategy":  {recorder(map[string]any{"recordingGroup": map[string]any{"exclusionByResourceTypes": exclusion}}), "InvalidRecordingGroupException"},
		"included and excluded":       {recorder(map[string]any{"recordingGroup": map[string]any{"resourceTypes": types, "exclusionByResourceTypes": exclusion, "recordingStrategy": strategy("EXCLUSION_BY_RESOURCE_TYPES")}}), "InvalidRecordingGroupException"},
		"all strategy without all":    {recorder(map[string]any{"recordingGroup": map[string]any{"resourceTypes": types, "recordingStrategy": strategy("ALL_SUPPORTED_RESOURCE_TYPES")}}), "InvalidRecordingGroupException"},
		"inclusion with all":          {recorder(map[string]any{"recordingGroup": map[string]any{"allSupported": true, "recordingStrategy": strategy("INCLUSION_BY_RESOURCE_TYPES")}}), "InvalidRecordingGroupException"},
		"inclusion without types":     {recorder(map[string]any{"recordingGroup": map[string]any{"recordingStrategy": strategy("INCLUSION_BY_RESOURCE_TYPES")}}), "InvalidRecordingGroupException"},
		"exclusion without types":     {recorder(map[string]any{"recordingGroup": map[string]any{"recordingStrategy": strategy("EXCLUSION_BY_RESOURCE_TYPES")}}), "InvalidRecordingGroupException"},
		"repeated type":               {recorder(map[string]any{"recordingGroup": map[string]any{"resourceTypes": []any{"AWS::Athena::WorkGroup", "AWS::Athena::WorkGroup"}}}), "InvalidRecordingGroupException"},
		"repeated excluded type":      {recorder(map[string]any{"recordingGroup": map[string]any{"exclusionByResourceTypes": map[string]any{"resourceTypes": []any{"AWS::ACM::Certificate", "AWS::ACM::Certificate"}}, "recordingStrategy": strategy("EXCLUSION_BY_RESOURCE_TYPES")}}), "InvalidRecordingGroupException"},
		"unknown type":                {recorder(map[string]any{"recordingGroup": map[string]any{"resourceTypes": []any{"AWS::Nope::Thing"}}}), "ValidationException"},
		"daily":                       {recorder(map[string]any{"recordingMode": map[string]any{"recordingFrequency": "DAILY"}}), "ValidationException"},
		"daily override":              {recorder(map[string]any{"recordingMode": map[string]any{"recordingFrequency": "CONTINUOUS", "recordingModeOverrides": []any{map[string]any{"resourceTypes": types, "recordingFrequency": "DAILY"}}}}), "ValidationException"},
		"arn on create":               {recorder(map[string]any{"arn": "arn:aws:config:us-east-1:000000000000:configuration-recorder/default/abc"}), "ValidationException"},
		"internal scope":              {recorder(map[string]any{"recordingScope": "INTERNAL"}), "ValidationException"},
	} {
		before := c.dump()
		r := c.config("PutConfigurationRecorder", test.input)
		if r.status != 400 || r.code() != test.code || c.dump() != before {
			t.Errorf("%s: want 400 %s and no change, got %d %s: %s", name, test.code, r.status, r.code(), r.raw)
		}
	}
	// The documented forms are stored as DescribeConfigurationRecorders reports them.
	for name, test := range map[string]struct{ group, want map[string]any }{
		"inclusion, strategy implied": {map[string]any{"resourceTypes": types},
			map[string]any{"allSupported": false, "includeGlobalResourceTypes": false, "resourceTypes": types, "recordingStrategy": strategy("INCLUSION_BY_RESOURCE_TYPES")}},
		"exclusion": {map[string]any{"exclusionByResourceTypes": exclusion, "recordingStrategy": strategy("EXCLUSION_BY_RESOURCE_TYPES")},
			map[string]any{"allSupported": false, "includeGlobalResourceTypes": false, "resourceTypes": []any{}, "exclusionByResourceTypes": exclusion, "recordingStrategy": strategy("EXCLUSION_BY_RESOURCE_TYPES")}},
		"all with global": {map[string]any{"allSupported": true, "includeGlobalResourceTypes": true, "recordingStrategy": strategy("ALL_SUPPORTED_RESOURCE_TYPES")},
			map[string]any{"allSupported": true, "includeGlobalResourceTypes": true, "resourceTypes": []any{}, "recordingStrategy": strategy("ALL_SUPPORTED_RESOURCE_TYPES")}},
	} {
		expect(t, c.config("PutConfigurationRecorder", recorder(map[string]any{"recordingGroup": test.group})), 200, "")
		got := c.ok("DescribeConfigurationRecorders", map[string]any{})["ConfigurationRecorders"].([]any)[0].(map[string]any)
		if fmt.Sprint(got["recordingGroup"]) != fmt.Sprint(test.want) {
			t.Errorf("%s: group %v, want %v", name, got["recordingGroup"], test.want)
		}
		// The described recorder round-trips through PutConfigurationRecorder.
		expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": got}), 200, "")
	}
	override := map[string]any{"recordingFrequency": "CONTINUOUS", "recordingModeOverrides": []any{map[string]any{"description": "same", "resourceTypes": types, "recordingFrequency": "CONTINUOUS"}}}
	expect(t, c.config("PutConfigurationRecorder", recorder(map[string]any{"recordingMode": override})), 200, "")
	if got := c.ok("DescribeConfigurationRecorders", map[string]any{})["ConfigurationRecorders"].([]any)[0].(map[string]any); fmt.Sprint(got["recordingMode"]) != fmt.Sprint(override) {
		t.Fatalf("a continuous override is echoed: %v", got["recordingMode"])
	}
}

func TestConfigRecordsActualResourceChanges(t *testing.T) {
	c := newConfigTest(t)
	const workGroup = "AWS::Athena::WorkGroup"
	c.workGroup("us-east-1", "before", map[string]string{"env": "prod"})
	expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole}}), 200, "")
	expect(t, c.config("PutDeliveryChannel", map[string]any{"DeliveryChannel": map[string]any{"s3BucketName": "config-bucket"}}), 200, "")
	// A recorder that was never started has recorded nothing.
	expect(t, c.config("GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "before"}), 400, "ResourceNotDiscoveredException")
	if got := c.ok("ListDiscoveredResources", map[string]any{"resourceType": workGroup})["resourceIdentifiers"].([]any); len(got) != 0 {
		t.Fatalf("discovered before the recorder started: %v", got)
	}
	started := c.now
	expect(t, c.config("StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")

	// The resource that already existed is discovered when recording starts.
	items := c.history(workGroup, "before", nil)
	if len(items) != 1 {
		t.Fatalf("items %v", items)
	}
	first := items[0]
	var configuration map[string]any
	if err := json.Unmarshal([]byte(str(first["configuration"])), &configuration); err != nil || configuration["Name"] != "before" || configuration["State"] != "ENABLED" {
		t.Fatalf("configuration is the stored document of the resource: %v %v", err, first["configuration"])
	}
	c.epoch(first["configurationItemCaptureTime"], started)
	delete(first, "configuration")
	delete(first, "configurationItemCaptureTime")
	hash := str(first["configurationItemMD5Hash"])
	delete(first, "configurationItemMD5Hash")
	want := map[string]any{"version": "1.3", "accountId": "000000000000", "configurationItemStatus": "ResourceDiscovered", "configurationStateId": "1",
		"arn": "arn:aws:athena:us-east-1:000000000000:workgroup/before", "resourceType": workGroup, "resourceId": "before", "resourceName": "before",
		"awsRegion": "us-east-1", "tags": map[string]any{"env": "prod"}}
	if fmt.Sprint(first) != fmt.Sprint(want) || len(hash) != 32 {
		t.Fatalf("item %v (hash %q)\nwant %v", first, hash, want)
	}

	// An unchanged resource gets no further item, whatever is read and however
	// much time passes.
	c.tick(time.Hour)
	c.ok("ListDiscoveredResources", map[string]any{"resourceType": workGroup})
	if got := configStatuses(c.history(workGroup, "before", nil)); got != "ResourceDiscovered" {
		t.Fatalf("an unchanged resource was recorded again: %s", got)
	}

	// A document change, a tag change, a deletion and a re-creation each
	// produce one item at the engine clock of the next AWS Config request.
	expect(t, c.call("us-east-1", "athena", "UpdateWorkGroup", map[string]any{"WorkGroup": "before", "Description": "changed"}), 200, "")
	c.tick(time.Minute)
	updated := c.now
	if got := configStatuses(c.history(workGroup, "before", nil)); got != "OK,ResourceDiscovered" {
		t.Fatalf("after an update, newest first: %s", got)
	}
	expect(t, c.call("us-east-1", "athena", "TagResource", map[string]any{"ResourceARN": "arn:aws:athena:us-east-1:000000000000:workgroup/before",
		"Tags": []any{map[string]any{"Key": "owner", "Value": "data"}}}), 200, "")
	c.tick(time.Minute)
	tagged := c.history(workGroup, "before", map[string]any{"chronologicalOrder": "Forward"})
	if configStatuses(tagged) != "ResourceDiscovered,OK,OK" || fmt.Sprint(tagged[2]["tags"]) != "map[env:prod owner:data]" || fmt.Sprint(tagged[1]["tags"]) != "map[env:prod]" {
		t.Fatalf("after a tag change, oldest first: %v", tagged)
	}
	c.epoch(tagged[1]["configurationItemCaptureTime"], updated)
	if tagged[0]["configurationItemMD5Hash"] == tagged[1]["configurationItemMD5Hash"] || tagged[1]["configurationItemMD5Hash"] == tagged[2]["configurationItemMD5Hash"] {
		t.Fatalf("each state has its own hash: %v", tagged)
	}
	if !strings.Contains(str(tagged[1]["configuration"]), `"Description":"changed"`) || strings.Contains(str(tagged[0]["configuration"]), "changed") {
		t.Fatalf("each item keeps the document of its own state: %v", tagged)
	}
	expect(t, c.call("us-east-1", "athena", "DeleteWorkGroup", map[string]any{"WorkGroup": "before"}), 200, "")
	c.tick(time.Minute)
	deletedAt := c.now
	deleted := c.history(workGroup, "before", nil)
	if configStatuses(deleted) != "ResourceDeleted,OK,OK,ResourceDiscovered" || deleted[0]["configuration"] != nil || fmt.Sprint(deleted[0]["tags"]) != "map[]" {
		t.Fatalf("after a deletion: %v", deleted)
	}
	if got := c.ok("ListDiscoveredResources", map[string]any{"resourceType": workGroup})["resourceIdentifiers"].([]any); len(got) != 0 {
		t.Fatalf("deleted resources are not listed by default: %v", got)
	}
	listed := c.ok("ListDiscoveredResources", map[string]any{"resourceType": workGroup, "includeDeletedResources": true})["resourceIdentifiers"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["resourceId"] != "before" {
		t.Fatalf("deleted resources are listed on request: %v", listed)
	}
	c.epoch(listed[0].(map[string]any)["resourceDeletionTime"], deletedAt)
	if got := c.ok("BatchGetResourceConfig", map[string]any{"resourceKeys": []any{map[string]any{"resourceType": workGroup, "resourceId": "before"}}}); len(got["baseConfigurationItems"].([]any)) != 0 || len(got["unprocessedResourceKeys"].([]any)) != 0 {
		t.Fatalf("BatchGetResourceConfig returns nothing for a deleted resource: %v", got)
	}
	c.workGroup("us-east-1", "before", nil)
	c.tick(time.Minute)
	if got := configStatuses(c.history(workGroup, "before", nil)); got != "ResourceDiscovered,ResourceDeleted,OK,OK,ResourceDiscovered" {
		t.Fatalf("after a re-creation: %s", got)
	}
	// A resource deleted and created again between two passes is a deletion
	// followed by a discovery, not an update.
	expect(t, c.call("us-east-1", "athena", "DeleteWorkGroup", map[string]any{"WorkGroup": "before"}), 200, "")
	c.workGroup("us-east-1", "before", nil)
	if got := configStatuses(c.history(workGroup, "before", map[string]any{"limit": 2})); got != "ResourceDiscovered,ResourceDeleted" {
		t.Fatalf("a replaced resource: %s", got)
	}
	current := c.ok("BatchGetResourceConfig", map[string]any{"resourceKeys": []any{
		map[string]any{"resourceType": workGroup, "resourceId": "before"}, map[string]any{"resourceType": workGroup, "resourceId": "before"},
		map[string]any{"resourceType": workGroup, "resourceId": "unknown"}, map[string]any{"resourceType": "AWS::EC2::Instance", "resourceId": "before"}}})
	base := current["baseConfigurationItems"].([]any)
	if len(base) != 1 || base[0].(map[string]any)["configurationItemStatus"] != "ResourceDiscovered" || base[0].(map[string]any)["configurationStateId"] != "7" ||
		base[0].(map[string]any)["tags"] != nil || base[0].(map[string]any)["configurationItemMD5Hash"] != nil || base[0].(map[string]any)["configuration"] == nil {
		t.Fatalf("BatchGetResourceConfig returns the current base item once: %v", current)
	}

	// While the recorder is stopped nothing is recorded; a change made
	// meanwhile is recorded as the state found when it starts again.
	expect(t, c.config("StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	c.workGroup("us-east-1", "while-stopped", nil)
	expect(t, c.call("us-east-1", "athena", "UpdateWorkGroup", map[string]any{"WorkGroup": "before", "Description": "offline"}), 200, "")
	c.tick(time.Hour)
	expect(t, c.config("GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "while-stopped"}), 400, "ResourceNotDiscoveredException")
	if got := configStatuses(c.history(workGroup, "before", map[string]any{"limit": 1})); got != "ResourceDiscovered" {
		t.Fatalf("a stopped recorder recorded a change: %s", got)
	}
	restarted := c.now
	expect(t, c.config("StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	c.tick(time.Hour)
	if got := c.history(workGroup, "while-stopped", nil); configStatuses(got) != "ResourceDiscovered" {
		t.Fatalf("resource created while stopped: %v", got)
	} else {
		c.epoch(got[0]["configurationItemCaptureTime"], restarted)
	}
	if got := configStatuses(c.history(workGroup, "before", map[string]any{"limit": 1})); got != "OK" {
		t.Fatalf("change made while stopped: %s", got)
	}

	// Deleting the recorder keeps the recorded history readable and stops recording.
	expect(t, c.config("StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	expect(t, c.config("DeleteConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	c.workGroup("us-east-1", "after-delete", nil)
	if got := configStatuses(c.history(workGroup, "while-stopped", nil)); got != "ResourceDiscovered" {
		t.Fatalf("history after the recorder was deleted: %s", got)
	}
	expect(t, c.config("GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "after-delete"}), 400, "ResourceNotDiscoveredException")
}

func TestConfigRecordingGroupSelectsTheRecordedTypes(t *testing.T) {
	const workGroup, bus = "AWS::Athena::WorkGroup", "AWS::Events::EventBus"
	discovered := func(c *configTest, resourceType string) int {
		return len(c.ok("ListDiscoveredResources", map[string]any{"resourceType": resourceType})["resourceIdentifiers"].([]any))
	}
	create := func(c *configTest, suffix string) {
		c.workGroup("us-east-1", "wg"+suffix, nil)
		expect(t, c.call("us-east-1", "events", "CreateEventBus", map[string]any{"Name": "bus" + suffix}), 200, "")
	}
	inclusion := map[string]any{"resourceTypes": []any{workGroup}}
	exclusion := map[string]any{"exclusionByResourceTypes": map[string]any{"resourceTypes": []any{workGroup}}, "recordingStrategy": map[string]any{"useOnly": "EXCLUSION_BY_RESOURCE_TYPES"}}
	c := newConfigTest(t)
	create(c, "1")
	c.record("us-east-1", inclusion)
	if discovered(c, workGroup) != 1 || discovered(c, bus) != 0 {
		t.Fatalf("inclusion records only the listed type: %d %d", discovered(c, workGroup), discovered(c, bus))
	}
	// A new group applies from the request that stores it; what the old group
	// recorded stays, frozen, and is not recorded as deleted.
	expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole, "recordingGroup": exclusion}}), 200, "")
	create(c, "2")
	expect(t, c.call("us-east-1", "athena", "DeleteWorkGroup", map[string]any{"WorkGroup": "wg1"}), 200, "")
	if discovered(c, workGroup) != 1 || discovered(c, bus) != 2 {
		t.Fatalf("exclusion records every other type: %d %d", discovered(c, workGroup), discovered(c, bus))
	}
	if got := configStatuses(c.history(workGroup, "wg1", nil)); got != "ResourceDiscovered" {
		t.Fatalf("a type that left the group is no longer recorded: %s", got)
	}
	// Back in the group, the deletion that happened meanwhile is recorded.
	expect(t, c.config("PutConfigurationRecorder", map[string]any{"ConfigurationRecorder": map[string]any{"roleARN": configRole}}), 200, "")
	if got := configStatuses(c.history(workGroup, "wg1", nil)); got != "ResourceDeleted,ResourceDiscovered" {
		t.Fatalf("a type that returned to the group: %s", got)
	}
	if discovered(c, workGroup) != 1 || discovered(c, bus) != 2 {
		t.Fatalf("all supported types: %d %d", discovered(c, workGroup), discovered(c, bus))
	}
}

func TestConfigHistoryFiltersAndPages(t *testing.T) {
	c := newConfigTest(t)
	const workGroup = "AWS::Athena::WorkGroup"
	c.workGroup("us-east-1", "paged", nil)
	c.record("us-east-1", nil)
	times := []time.Time{c.now}
	for i := 1; i <= 4; i++ {
		c.tick(time.Minute)
		expect(t, c.call("us-east-1", "athena", "UpdateWorkGroup", map[string]any{"WorkGroup": "paged", "Description": fmt.Sprint("v", i)}), 200, "")
		times = append(times, c.now)
		c.history(workGroup, "paged", nil)
	}
	states := func(input map[string]any) (string, string) {
		input["resourceType"], input["resourceId"] = workGroup, "paged"
		body := c.ok("GetResourceConfigHistory", input)
		ids := []string{}
		for _, item := range body["configurationItems"].([]any) {
			ids = append(ids, str(item.(map[string]any)["configurationStateId"]))
		}
		return strings.Join(ids, ","), str(body["nextToken"])
	}
	seconds := func(at time.Time) float64 { return float64(at.UnixMilli()) / 1000 }
	if ids, token := states(map[string]any{}); ids != "5,4,3,2,1" || token != "" {
		t.Fatalf("default order is newest first, default limit 10: %s %q", ids, token)
	}
	if ids, token := states(map[string]any{"limit": 0}); ids != "5,4,3,2,1" || token != "" {
		t.Fatalf("limit 0 is the default: %s %q", ids, token)
	}
	// A captured time read back selects its own item at both ends.
	if ids, _ := states(map[string]any{"earlierTime": seconds(times[1]), "laterTime": seconds(times[3])}); ids != "4,3,2" {
		t.Fatalf("both ends of the time range are inclusive: %s", ids)
	}
	if ids, _ := states(map[string]any{"laterTime": seconds(times[1])}); ids != "2,1" {
		t.Fatalf("laterTime alone: %s", ids)
	}
	if ids, _ := states(map[string]any{"earlierTime": seconds(times[3]), "chronologicalOrder": "Forward"}); ids != "4,5" {
		t.Fatalf("earlierTime alone, laterTime defaulting to now: %s", ids)
	}
	for _, later := range []time.Time{times[2], times[2].Add(-time.Millisecond)} {
		expect(t, c.config("GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "paged", "earlierTime": seconds(times[2]), "laterTime": seconds(later)}), 400, "InvalidTimeRangeException")
	}
	expect(t, c.config("GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "paged", "limit": 101}), 400, "ValidationException")
	for _, order := range []string{"Reverse", "Forward"} {
		want := map[string][]string{"Reverse": {"5,4", "3,2", "1"}, "Forward": {"1,2", "3,4", "5"}}[order]
		token := ""
		for page, expected := range want {
			input := map[string]any{"limit": 2, "chronologicalOrder": order}
			if token != "" {
				input["nextToken"] = token
			}
			var ids string
			if ids, token = states(input); ids != expected || (token == "") != (page == 2) {
				t.Fatalf("%s page %d: %s token %q", order, page, ids, token)
			}
		}
	}
	// A token belongs to its operation, Region, resource and filters.
	_, token := states(map[string]any{"limit": 2})
	for name, input := range map[string]map[string]any{
		"other order":    {"resourceType": workGroup, "resourceId": "paged", "limit": 2, "chronologicalOrder": "Forward", "nextToken": token},
		"other resource": {"resourceType": workGroup, "resourceId": "other", "limit": 2, "nextToken": token},
		"other range":    {"resourceType": workGroup, "resourceId": "paged", "limit": 2, "laterTime": seconds(times[4]), "nextToken": token},
		"garbage":        {"resourceType": workGroup, "resourceId": "paged", "nextToken": "not-a-token"},
	} {
		if r := c.config("GetResourceConfigHistory", input); r.status != 400 || r.code() != "InvalidNextTokenException" {
			t.Errorf("%s: want InvalidNextTokenException, got %d %s", name, r.status, r.raw)
		}
	}
	expect(t, c.in("ap-northeast-1", "GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "paged", "limit": 2, "nextToken": token}), 400, "InvalidNextTokenException")
	expect(t, c.config("ListDiscoveredResources", map[string]any{"resourceType": workGroup, "nextToken": token}), 400, "InvalidNextTokenException")
}

// A clock that moves between the reading that defaults laterTime and the
// recording pass of the same request must not hide the item that pass writes.
func TestConfigHistoryIncludesTheItemCapturedByItsOwnRequest(t *testing.T) {
	c := newConfigTest(t)
	c.workGroup("us-east-1", "moving", nil)
	c.record("us-east-1", nil)
	expect(t, c.call("us-east-1", "athena", "UpdateWorkGroup", map[string]any{"WorkGroup": "moving", "Description": "later"}), 200, "")
	base := c.now
	var readings int64
	cfg := c.engine.cfg
	cfg.Now = func() time.Time { readings++; return base.Add(time.Duration(readings) * time.Millisecond) }
	engine, err := New(c.db, cfg, configServices)
	if err != nil {
		t.Fatal(err)
	}
	c.engine = engine
	if got := configStatuses(c.history("AWS::Athena::WorkGroup", "moving", nil)); got != "OK,ResourceDiscovered" {
		t.Fatalf("history read by the request that captured the change: %s", got)
	}
}

func TestConfigDiscoveredResourcesFilterAndPage(t *testing.T) {
	c := newConfigTest(t)
	const workGroup = "AWS::Athena::WorkGroup"
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		c.workGroup("us-east-1", name, nil)
	}
	c.record("us-east-1", nil)
	expect(t, c.call("us-east-1", "athena", "DeleteWorkGroup", map[string]any{"WorkGroup": "c"}), 200, "")
	names := func(input map[string]any) (string, string) {
		input["resourceType"] = workGroup
		body := c.ok("ListDiscoveredResources", input)
		ids := []string{}
		for _, item := range body["resourceIdentifiers"].([]any) {
			identifier := item.(map[string]any)
			if identifier["resourceType"] != workGroup || identifier["resourceName"] != identifier["resourceId"] {
				t.Fatalf("identifier %v", identifier)
			}
			ids = append(ids, str(identifier["resourceId"]))
		}
		return strings.Join(ids, ","), str(body["nextToken"])
	}
	if ids, token := names(map[string]any{}); ids != "a,b,d,e" || token != "" {
		t.Fatalf("live resources in discovery order: %s %q", ids, token)
	}
	if ids, _ := names(map[string]any{"includeDeletedResources": true, "limit": 0}); ids != "a,b,c,d,e" {
		t.Fatalf("with deleted resources, limit 0 being the default: %s", ids)
	}
	if ids, _ := names(map[string]any{"resourceIds": []any{"e", "a", "c", "zz"}}); ids != "a,e" {
		t.Fatalf("resourceIds keeps only the named live resources: %s", ids)
	}
	if ids, _ := names(map[string]any{"resourceName": "d"}); ids != "d" {
		t.Fatalf("resourceName: %s", ids)
	}
	if ids, _ := names(map[string]any{"resourceName": "c"}); ids != "" {
		t.Fatalf("resourceName of a deleted resource: %s", ids)
	}
	many := make([]any, 21)
	for i := range many {
		many[i] = fmt.Sprint("id", i)
	}
	for name, input := range map[string]map[string]any{
		"ids and name": {"resourceType": workGroup, "resourceIds": []any{"a"}, "resourceName": "a"},
		"no ids":       {"resourceType": workGroup, "resourceIds": []any{}},
		"21 ids":       {"resourceType": workGroup, "resourceIds": many},
		"limit 101":    {"resourceType": workGroup, "limit": 101},
	} {
		if r := c.config("ListDiscoveredResources", input); r.status != 400 || r.code() != "ValidationException" {
			t.Errorf("%s: want ValidationException, got %d %s", name, r.status, r.raw)
		}
	}
	token := ""
	for page, expected := range []string{"a,b", "c,d", "e"} {
		input := map[string]any{"limit": 2, "includeDeletedResources": true}
		if token != "" {
			input["nextToken"] = token
		}
		var ids string
		if ids, token = names(input); ids != expected || (token == "") != (page == 2) {
			t.Fatalf("page %d: %s token %q", page, ids, token)
		}
	}
	_, token = names(map[string]any{"limit": 2, "includeDeletedResources": true})
	for name, input := range map[string]map[string]any{
		"other filter": {"resourceType": workGroup, "limit": 2, "nextToken": token},
		"other type":   {"resourceType": "AWS::Events::EventBus", "limit": 2, "includeDeletedResources": true, "nextToken": token},
		"other ids":    {"resourceType": workGroup, "limit": 2, "includeDeletedResources": true, "resourceIds": []any{"a"}, "nextToken": token},
		"other name":   {"resourceType": workGroup, "limit": 2, "includeDeletedResources": true, "resourceName": "a", "nextToken": token},
	} {
		if r := c.config("ListDiscoveredResources", input); r.status != 400 || r.code() != "InvalidNextTokenException" {
			t.Errorf("%s: want InvalidNextTokenException, got %d %s", name, r.status, r.raw)
		}
	}
	// A type the simulator does not record is a valid type with no resources.
	if got := c.ok("ListDiscoveredResources", map[string]any{"resourceType": "AWS::EC2::Instance"})["resourceIdentifiers"].([]any); len(got) != 0 {
		t.Fatalf("unrecorded type: %v", got)
	}
}

func TestConfigHistoryBoundKeepsTheCurrentItemOfLiveResources(t *testing.T) {
	previous := configHistoryLimit
	configHistoryLimit = 3
	t.Cleanup(func() { configHistoryLimit = previous })
	c := newConfigTest(t)
	const workGroup = "AWS::Athena::WorkGroup"
	c.workGroup("us-east-1", "kept", nil)
	c.workGroup("us-east-1", "idle", nil)
	c.workGroup("us-east-1", "gone", nil)
	c.record("us-east-1", nil)
	expect(t, c.call("us-east-1", "athena", "DeleteWorkGroup", map[string]any{"WorkGroup": "gone"}), 200, "")
	c.history(workGroup, "kept", nil)
	for i := 1; i <= 5; i++ {
		expect(t, c.call("us-east-1", "athena", "UpdateWorkGroup", map[string]any{"WorkGroup": "kept", "Description": fmt.Sprint("v", i)}), 200, "")
		c.history(workGroup, "kept", nil)
	}
	// Items 1-3 are the discoveries, 4 the deletion of "gone", 5-9 the updates.
	// Nine items exist; the three newest superseded ones (6, 7, 8) stay beside
	// the current items of the two live resources (9 and 2).
	ids := func(id string) string {
		out := []string{}
		for _, item := range c.history(workGroup, id, nil) {
			out = append(out, str(item["configurationStateId"]))
		}
		return strings.Join(out, ",")
	}
	if got := ids("kept"); got != "9,8,7,6" {
		t.Fatalf("history of the busy resource: %s", got)
	}
	if got := ids("idle"); got != "2" {
		t.Fatalf("the current item of a live resource is never removed: %s", got)
	}
	// The deleted resource lost every item and is forgotten.
	expect(t, c.config("GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "gone"}), 400, "ResourceNotDiscoveredException")
	if got := c.ok("ListDiscoveredResources", map[string]any{"resourceType": workGroup, "includeDeletedResources": true})["resourceIdentifiers"].([]any); len(got) != 2 {
		t.Fatalf("discovered resources after the bound applied: %v", got)
	}
	// State IDs are never reused after removal.
	expect(t, c.call("us-east-1", "athena", "UpdateWorkGroup", map[string]any{"WorkGroup": "idle", "Description": "now"}), 200, "")
	// Item 2 is superseded now and is the oldest of four, so it goes.
	if got := ids("idle") + " " + ids("kept"); got != "10 9,8,7,6" {
		t.Fatalf("a new item after removals: %s", got)
	}
}

func TestConfigStateSurvivesRestartAndRegionsAreIsolated(t *testing.T) {
	c := newConfigTest(t)
	const workGroup = "AWS::Athena::WorkGroup"
	c.workGroup("us-east-1", "east", nil)
	c.workGroup("ap-northeast-1", "tokyo", nil)
	c.record("us-east-1", nil)
	before := c.dump()
	c.restart(nil)
	if after := c.dump(); after != before {
		t.Fatalf("a restart changed stored state:\n%s\n%s", before, after)
	}
	if got := configStatuses(c.history(workGroup, "east", nil)); got != "ResourceDiscovered" {
		t.Fatalf("history after a restart: %s", got)
	}
	status := c.ok("DescribeConfigurationRecorderStatus", map[string]any{})["ConfigurationRecordersStatus"].([]any)[0].(map[string]any)
	if status["recording"] != true || status["lastStatus"] != "Success" {
		t.Fatalf("the recorder keeps recording after a restart: %v", status)
	}
	// The other Region has no recorder, no channel and no recorded resource,
	// and the recorder of this Region never records the other's resources.
	for _, op := range []string{"DescribeConfigurationRecorders", "DescribeConfigurationRecorderStatus", "DescribeDeliveryChannels"} {
		r := c.in("ap-northeast-1", op, map[string]any{})
		expect(t, r, 200, "")
		for member, value := range r.body {
			if len(value.([]any)) != 0 {
				t.Fatalf("%s in the other Region: %s %v", op, member, value)
			}
		}
	}
	expect(t, c.in("ap-northeast-1", "StartConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 400, "NoSuchConfigurationRecorderException")
	expect(t, c.in("ap-northeast-1", "GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "east"}), 400, "ResourceNotDiscoveredException")
	expect(t, c.config("GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "tokyo"}), 400, "ResourceNotDiscoveredException")
	c.record("ap-northeast-1", nil)
	tokyo := c.in("ap-northeast-1", "GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "tokyo"})
	expect(t, tokyo, 200, "")
	if item := tokyo.body["configurationItems"].([]any)[0].(map[string]any); item["awsRegion"] != "ap-northeast-1" || item["arn"] != "arn:aws:athena:ap-northeast-1:000000000000:workgroup/tokyo" {
		t.Fatalf("item of the other Region: %v", item)
	}
	expect(t, c.in("ap-northeast-1", "GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "east"}), 400, "ResourceNotDiscoveredException")
	if got := c.ok("ListDiscoveredResources", map[string]any{"resourceType": workGroup})["resourceIdentifiers"].([]any); len(got) != 1 {
		t.Fatalf("discovered in us-east-1: %v", got)
	}
	// Stopping one Region's recorder leaves the other recording.
	expect(t, c.in("ap-northeast-1", "StopConfigurationRecorder", map[string]any{"ConfigurationRecorderName": "default"}), 200, "")
	c.workGroup("us-east-1", "east-2", nil)
	c.workGroup("ap-northeast-1", "tokyo-2", nil)
	if got := configStatuses(c.history(workGroup, "east-2", nil)); got != "ResourceDiscovered" {
		t.Fatalf("us-east-1 still records: %s", got)
	}
	expect(t, c.in("ap-northeast-1", "GetResourceConfigHistory", map[string]any{"resourceType": workGroup, "resourceId": "tokyo-2"}), 400, "ResourceNotDiscoveredException")
}

func TestConfigRecordedTypesNameStoredKindsAndOfficialTypes(t *testing.T) {
	c := newConfigTest(t)
	official := map[string]bool{}
	for _, value := range c.binding("config").model.shape("ResourceType").Enum {
		official[value] = true
	}
	seen := map[string]bool{}
	for _, recorded := range configRecordedTypes {
		var kind *Resource
		for _, spec := range Services() {
			if spec.Model == recorded.service {
				kind = spec.resource(recorded.kind)
			}
		}
		if kind == nil || !official[recorded.resourceType] || seen[recorded.resourceType] || kind.Parent != "" || kind.Singleton {
			t.Fatalf("%v does not name one stored top-level kind and one official resource type", recorded)
		}
		seen[recorded.resourceType] = true
		// The resource name is the resourceId only where it is unique.
		if !recorded.byARN && (kind.ID != "name" || !kind.Unique) {
			t.Fatalf("%v is identified by a name that is not unique", recorded)
		}
		bound := false
		for _, spec := range configServices {
			bound = bound || spec.Model == recorded.service
		}
		if !bound {
			t.Fatalf("%v is not exercised by the AWS Config tests", recorded)
		}
	}
	for resourceType := range configRequiredTagsTypes {
		if !official[resourceType] {
			t.Fatalf("%s is not an official resource type", resourceType)
		}
	}
}

func TestConfigRecordsEveryMappedKindThroughItsOwnAPI(t *testing.T) {
	c := newConfigTest(t)
	c.record("us-east-1", nil)
	requested := c.call("us-east-1", "acm", "RequestCertificate", map[string]any{"DomainName": "example.com"})
	expect(t, requested, 200, "")
	certificate := str(requested.body["CertificateArn"])
	c.workGroup("us-east-1", "wg", nil)
	expect(t, c.call("us-east-1", "cloudtrail", "CreateTrail", map[string]any{"Name": "trail-one", "S3BucketName": "logs"}), 200, "")
	expect(t, c.call("us-east-1", "codebuild", "CreateProject", map[string]any{"name": "build", "serviceRole": "arn:aws:iam::000000000000:role/build",
		"source": map[string]any{"type": "NO_SOURCE", "buildspec": "version: 0.2"}, "artifacts": map[string]any{"type": "NO_ARTIFACTS"},
		"environment": map[string]any{"type": "LINUX_CONTAINER", "image": "aws/codebuild/standard:7.0", "computeType": "BUILD_GENERAL1_SMALL"}}), 200, "")
	expect(t, c.call("us-east-1", "events", "CreateEventBus", map[string]any{"Name": "bus"}), 200, "")
	for _, query := range []string{
		"Action=CreateDBSubnetGroup&Version=2014-10-31&DBSubnetGroupName=subnets&DBSubnetGroupDescription=d&SubnetIds.SubnetIdentifier.1=subnet-0123456789abcdef0&SubnetIds.SubnetIdentifier.2=subnet-0123456789abcdef1",
	} {
		if r := c.form(query, map[string]string{"Authorization": "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/rds/aws4_request, SignedHeaders=host, Signature=0"}); r.status != 200 {
			t.Fatalf("%s: %d %s", query, r.status, r.raw)
		}
	}
	for _, query := range []string{
		"Action=CreateClusterParameterGroup&Version=2012-12-01&ParameterGroupName=params&ParameterGroupFamily=redshift-1.0&Description=d",
		"Action=CreateClusterSubnetGroup&Version=2012-12-01&ClusterSubnetGroupName=rsubnets&Description=d&SubnetIds.SubnetIdentifier.1=subnet-0123456789abcdef0",
	} {
		if r := c.form(query, map[string]string{"Authorization": "AWS4-HMAC-SHA256 Credential=TCSIMEXAMPLE/20261106/us-east-1/redshift/aws4_request, SignedHeaders=host, Signature=0"}); r.status != 200 {
			t.Fatalf("%s: %d %s", query, r.status, r.raw)
		}
	}
	for resourceType, id := range map[string]string{"AWS::ACM::Certificate": certificate, "AWS::Athena::WorkGroup": "wg", "AWS::CloudTrail::Trail": "trail-one",
		"AWS::CodeBuild::Project": "build", "AWS::Events::EventBus": "bus", "AWS::RDS::DBSubnetGroup": "subnets",
		"AWS::Redshift::ClusterParameterGroup": "params", "AWS::Redshift::ClusterSubnetGroup": "rsubnets"} {
		listed := c.ok("ListDiscoveredResources", map[string]any{"resourceType": resourceType})["resourceIdentifiers"].([]any)
		if len(listed) != 1 || listed[0].(map[string]any)["resourceId"] != id {
			t.Fatalf("%s: discovered %v, want %s", resourceType, listed, id)
		}
		// A certificate is identified by its ARN and has no resource name.
		if name := listed[0].(map[string]any)["resourceName"]; resourceType == "AWS::ACM::Certificate" && name != nil || resourceType != "AWS::ACM::Certificate" && name != id {
			t.Fatalf("%s: resourceName %v", resourceType, name)
		}
		if got := configStatuses(c.history(resourceType, id, nil)); got != "ResourceDiscovered" {
			t.Fatalf("%s: %s", resourceType, got)
		}
	}
	if len(configRecordedTypes) != 8 {
		t.Fatalf("this test covers 8 recorded types, the table has %d", len(configRecordedTypes))
	}
}

func TestConfigRefusesCorruptStoredRowsWithoutChangingThem(t *testing.T) {
	c := newConfigTest(t)
	c.workGroup("us-east-1", "wg", nil)
	c.record("us-east-1", nil)
	inject(t, c.db, `UPDATE aws_catalog_resources SET tags='not json' WHERE name='wg'`)
	before := c.dump()
	r := c.config("ListDiscoveredResources", map[string]any{"resourceType": "AWS::Athena::WorkGroup"})
	if r.status != 500 || c.dump() != before {
		t.Fatalf("a corrupt recorded row: %d %s", r.status, r.raw)
	}
	inject(t, c.db, `UPDATE aws_catalog_resources SET tags='{}' WHERE name='wg'`, `UPDATE aws_config_items SET tags='null'`)
	before = c.dump()
	r = c.config("GetResourceConfigHistory", map[string]any{"resourceType": "AWS::Athena::WorkGroup", "resourceId": "wg"})
	if r.status != 500 || c.dump() != before {
		t.Fatalf("a corrupt configuration item: %d %s", r.status, r.raw)
	}
	// Start-up never fails on a stored row.
	c.restart(nil)
}

// A history request for an unknown resource is refused inside its write
// transaction, so the recording pass it ran is rolled back with it.
func TestConfigRefusedHistoryKeepsNoRecordingPass(t *testing.T) {
	c := newConfigTest(t)
	c.record("us-east-1", nil)
	c.workGroup("us-east-1", "known", nil)
	c.tick(time.Second)
	c.workGroup("us-east-1", "later", nil)
	before := c.dump()
	expect(t, c.config("GetResourceConfigHistory", map[string]any{"resourceType": "AWS::Athena::WorkGroup", "resourceId": "missing"}), 400, "ResourceNotDiscoveredException")
	if c.dump() != before {
		t.Fatal("a refused history request kept its recording pass")
	}
	if items := c.history("AWS::Athena::WorkGroup", "later", nil); len(items) != 1 {
		t.Fatalf("the next pass records the change: %v", items)
	}
}
