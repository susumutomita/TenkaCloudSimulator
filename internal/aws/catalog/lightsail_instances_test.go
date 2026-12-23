package catalog

import (
	"encoding/json"
	"strings"
	"testing"
)

// An instance is a record that a start leaves pending: nothing runs. Disks and
// a static IP follow it as attachments, which its deletion ends.
func TestLightsailInstanceLifecycle(t *testing.T) {
	h := lightsailHarness(t)
	// The table of the first release has a disk and no column for a host.
	inject(t, h.db, "DROP TABLE aws_lightsail_resources", `CREATE TABLE aws_lightsail_resources(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('Disk','StaticIp')),
 name TEXT NOT NULL, id TEXT NOT NULL UNIQUE, document TEXT NOT NULL, tags TEXT NOT NULL, UNIQUE(region,name))`,
		`INSERT INTO aws_lightsail_resources(seq,region,kind,name,id,document,tags) VALUES(7,'us-east-1','Disk','data','11111111-1111-1111-1111-111111111111',
 '{"createdAt":"2026-11-06T12:00:00Z","location":{"regionName":"us-east-1","availabilityZone":"us-east-1a"},"sizeInGb":8,"isSystemDisk":false,"isAttached":false,"state":"available","addOns":[]}','[]')`)
	reopened, err := New(h.db, h.engine.cfg, []*Service{lightsail})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened

	call := func(op string, input map[string]any) map[string]any {
		t.Helper()
		got := h.lightsail(op, input)
		expect(t, got, 200, "")
		return got.body
	}
	// has checks that the answer holds each JSON fragment.
	has := func(body map[string]any, fragments ...string) {
		t.Helper()
		raw, _ := json.Marshal(body)
		for _, fragment := range fragments {
			if !strings.Contains(string(raw), fragment) {
				t.Fatalf("no %s in %s", fragment, raw)
			}
		}
	}
	refuse := func(op string, input map[string]any, code string) {
		t.Helper()
		before := lightsailRows(t, h)
		expect(t, h.lightsail(op, input), 400, code)
		if lightsailRows(t, h) != before {
			t.Fatalf("the refused %s changed state", op)
		}
	}
	web := map[string]any{"instanceName": "web"}
	disk := map[string]any{"diskName": "data", "instanceName": "web", "diskPath": "/dev/xvdf"}
	create := func(bundle string, names ...any) map[string]any {
		return map[string]any{"instanceNames": names, "availabilityZone": "us-east-1a", "blueprintId": "nodejs", "bundleId": bundle}
	}

	if n := len(call("GetBlueprints", nil)["blueprints"].([]any)); n != 3 {
		t.Fatalf("%d blueprints", n)
	}
	has(call("GetBundles", map[string]any{"includeInactive": true}), `"bundleId":"nano_3_0"`, `"ramSizeInGb":0.5`)
	if n := len(call("GetBundles", map[string]any{"appCategory": "LfR"})["bundles"].([]any)); n != 0 {
		t.Fatalf("%d bundles for research", n)
	}

	refuse("CreateInstances", create("nano_9_9", "web"), "NotFoundException")
	refuse("CreateInstances", create("nano_3_0", "web", "data"), "InvalidInputException") // the disk has the second name
	script := create("nano_3_0", "web")
	script["userData"] = "reboot"
	refuse("CreateInstances", script, "InvalidInputException")
	has(call("CreateInstances", create("nano_3_0", "web", "spare")), `"operationType":"CreateInstance"`, `"status":"Started"`, `"isTerminal":false`, "runs no virtual machine")
	has(call("GetInstanceState", web), `{"state":{"code":0,"name":"pending"}}`)

	call("AllocateStaticIp", map[string]any{"staticIpName": "ip"})
	call("AttachStaticIp", map[string]any{"staticIpName": "ip", "instanceName": "web"})
	refuse("AttachStaticIp", map[string]any{"staticIpName": "ip", "instanceName": "spare"}, "OperationFailureException")
	has(call("AttachDisk", disk), `"operationDetails":"web"`, `"operationDetails":"data"`, `"status":"Succeeded"`)
	has(call("GetDisk", map[string]any{"diskName": "data"}), `"attachedTo":"web"`, `"path":"/dev/xvdf"`, `"state":"in-use"`)
	has(call("GetInstance", web), `"name":"data"`, `"isStaticIp":true`, `"publicIpAddress":"203.0.113.1"`, `"cpuCount":2`)
	refuse("DeleteDisk", map[string]any{"diskName": "data"}, "OperationFailureException")
	refuse("DetachDisk", map[string]any{"diskName": "data"}, "OperationFailureException") // the instance is not stopped

	refuse("StartInstance", web, "OperationFailureException")
	h.policy.deny["lightsail:StopInstance"] = true
	refuse("StopInstance", web, "AccessDeniedException")
	delete(h.policy.deny, "lightsail:StopInstance")
	has(call("StopInstance", web), `"status":"Succeeded"`)
	has(call("GetInstances", nil), `"state":{"code":80,"name":"stopped"}`, `"state":{"code":0,"name":"pending"}`)
	call("DetachDisk", map[string]any{"diskName": "data"})
	call("AttachDisk", disk)
	has(call("StartInstance", web), `"status":"Started"`)
	call("TagResource", map[string]any{"resourceName": "web", "tags": []any{map[string]any{"key": "team"}}})
	has(call("GetInstance", web), `"key":"team"`, `"name":"pending"`)

	has(call("DeleteInstance", web), `"operationType":"DetachDisk"`, `"operationType":"DetachStaticIp"`, `"operationType":"DeleteInstance"`)
	has(call("GetStaticIp", map[string]any{"staticIpName": "ip"}), `"isAttached":false`)
	call("DeleteDisk", map[string]any{"diskName": "data"})
	refuse("GetInstance", web, "NotFoundException")
	if _, err := h.db.Exec("UPDATE aws_lightsail_resources SET state='running'"); err == nil {
		t.Fatal("the table accepts a running instance")
	}
}
