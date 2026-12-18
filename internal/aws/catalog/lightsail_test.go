package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// ls sends one Lightsail operation signed for a Region.
func (h *harness) ls(region, op string, input map[string]any) reply {
	h.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	b := h.binding("lightsail")
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *harness) lightsail(op string, input map[string]any) reply {
	h.t.Helper()
	return h.ls("us-east-1", op, input)
}

func lightsailHarness(t *testing.T) *harness { return newHarness(t, lightsail) }

func lightsailRows(t *testing.T, h *harness) string {
	t.Helper()
	rows, err := h.db.Query("SELECT region,kind,name,id,document,tags FROM aws_lightsail_resources ORDER BY seq")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out strings.Builder
	for rows.Next() {
		var a, b, c, d, e, f string
		if err := rows.Scan(&a, &b, &c, &d, &e, &f); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(&out, a, b, c, d, e, f)
	}
	return out.String()
}

func (h *harness) disk(name string) reply {
	h.t.Helper()
	return h.lightsail("CreateDisk", map[string]any{"diskName": name, "availabilityZone": "us-east-1a", "sizeInGb": 32})
}

func TestLightsailDiskWireShapesAndLifecycle(t *testing.T) {
	h := lightsailHarness(t)
	created := h.lightsail("CreateDisk", map[string]any{"diskName": "data-1", "availabilityZone": "us-east-1b", "sizeInGb": 64,
		"tags": []any{map[string]any{"key": "team", "value": "a"}, map[string]any{"key": "novalue"}}})
	expect(t, created, 200, "")
	if created.header.Get("Content-Type") != "application/x-amz-json-1.1" {
		t.Fatalf("content type %v", created.header)
	}
	operations, _ := created.body["operations"].([]any)
	if len(operations) != 1 {
		t.Fatalf("operations %v", created.body)
	}
	op := operations[0].(map[string]any)
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	if !uuid.MatchString(str(op["id"])) || op["operationType"] != "CreateDisk" || op["status"] != "Succeeded" || op["isTerminal"] != true ||
		op["resourceName"] != "data-1" || op["resourceType"] != "Disk" {
		t.Fatalf("operation %v", op)
	}
	// Timestamps are epoch seconds on the JSON wire, never strings.
	for _, member := range []string{"createdAt", "statusChangedAt"} {
		if _, ok := op[member].(json.Number); !ok {
			t.Fatalf("%s is %T, want a number", member, op[member])
		}
	}
	if location := op["location"].(map[string]any); location["regionName"] != "us-east-1" || location["availabilityZone"] != "us-east-1b" {
		t.Fatalf("operation location %v", location)
	}
	got := h.lightsail("GetDisk", map[string]any{"diskName": "data-1"})
	expect(t, got, 200, "")
	disk := got.body["disk"].(map[string]any)
	if !regexp.MustCompile(`^arn:aws:lightsail:us-east-1:000000000000:Disk/[0-9a-f-]{36}$`).MatchString(str(disk["arn"])) ||
		disk["name"] != "data-1" || disk["resourceType"] != "Disk" || disk["state"] != "available" || disk["isAttached"] != false ||
		disk["isSystemDisk"] != false || disk["sizeInGb"] != json.Number("64") {
		t.Fatalf("disk %v", disk)
	}
	if location := disk["location"].(map[string]any); location["availabilityZone"] != "us-east-1b" || location["regionName"] != "us-east-1" {
		t.Fatalf("disk location %v", location)
	}
	if _, ok := disk["createdAt"].(json.Number); !ok {
		t.Fatalf("createdAt %T", disk["createdAt"])
	}
	for _, absent := range []string{"iops", "path", "supportCode", "attachedTo", "attachmentState", "gbInUse", "autoMountStatus"} {
		if _, present := disk[absent]; present {
			t.Fatalf("%s is invented data for a record with no volume: %v", absent, disk)
		}
	}
	if tags := disk["tags"].([]any); len(tags) != 2 || tags[0].(map[string]any)["value"] != "a" || tags[1].(map[string]any)["key"] != "novalue" {
		t.Fatalf("tags %v", disk["tags"])
	} else if _, has := tags[1].(map[string]any)["value"]; has {
		t.Fatalf("a tag sent without a value must stay without one: %v", tags[1])
	}
	if list := h.lightsail("GetDisks", nil); len(list.body["disks"].([]any)) != 1 || list.body["nextPageToken"] != nil {
		t.Fatalf("list %v", list.body)
	}
	deleted := h.lightsail("DeleteDisk", map[string]any{"diskName": "data-1", "forceDeleteAddOns": true})
	expect(t, deleted, 200, "")
	if op := deleted.body["operations"].([]any)[0].(map[string]any); op["operationType"] != "DeleteDisk" || op["status"] != "Succeeded" ||
		op["location"].(map[string]any)["availabilityZone"] != "us-east-1b" {
		t.Fatalf("delete operation %v", op)
	}
	expect(t, h.lightsail("GetDisk", map[string]any{"diskName": "data-1"}), 400, "NotFoundException")
	expect(t, h.lightsail("DeleteDisk", map[string]any{"diskName": "data-1"}), 400, "NotFoundException")
	if list := h.lightsail("GetDisks", nil); len(list.body["disks"].([]any)) != 0 {
		t.Fatalf("list after delete %v", list.body)
	}
	// The name is free again.
	expect(t, h.disk("data-1"), 200, "")
}

func TestLightsailStaticIPLifecycle(t *testing.T) {
	h := lightsailHarness(t)
	allocated := h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "ip-1"})
	expect(t, allocated, 200, "")
	if op := allocated.body["operations"].([]any)[0].(map[string]any); op["operationType"] != "AllocateStaticIp" || op["resourceType"] != "StaticIp" || op["status"] != "Succeeded" ||
		op["location"].(map[string]any)["availabilityZone"] != "all" {
		t.Fatalf("operation %v", op)
	}
	got := h.lightsail("GetStaticIp", map[string]any{"staticIpName": "ip-1"})
	expect(t, got, 200, "")
	ip := got.body["staticIp"].(map[string]any)
	if ip["ipAddress"] != "203.0.113.1" || ip["isAttached"] != false || ip["resourceType"] != "StaticIp" || ip["name"] != "ip-1" ||
		!regexp.MustCompile(`^arn:aws:lightsail:us-east-1:000000000000:StaticIp/[0-9a-f-]{36}$`).MatchString(str(ip["arn"])) {
		t.Fatalf("static ip %v", ip)
	}
	if _, present := ip["attachedTo"]; present {
		t.Fatalf("an unattached address has no attachedTo: %v", ip)
	}
	if _, present := ip["supportCode"]; present {
		t.Fatalf("supportCode is invented: %v", ip)
	}
	if location := ip["location"].(map[string]any); location["regionName"] != "us-east-1" || location["availabilityZone"] != "all" {
		t.Fatalf("location %v", location)
	}
	// The kinds do not answer for each other.
	expect(t, h.lightsail("GetDisk", map[string]any{"diskName": "ip-1"}), 400, "NotFoundException")
	expect(t, h.lightsail("DeleteDisk", map[string]any{"diskName": "ip-1"}), 400, "NotFoundException")
	expect(t, h.lightsail("GetStaticIp", map[string]any{"staticIpName": "missing"}), 400, "NotFoundException")
	expect(t, h.lightsail("ReleaseStaticIp", map[string]any{"staticIpName": "missing"}), 400, "NotFoundException")
	released := h.lightsail("ReleaseStaticIp", map[string]any{"staticIpName": "ip-1"})
	expect(t, released, 200, "")
	// A static IP is not in one zone, so its release reports the zone "all".
	if op := released.body["operations"].([]any)[0].(map[string]any); op["operationType"] != "ReleaseStaticIp" || op["resourceType"] != "StaticIp" || op["resourceName"] != "ip-1" || op["status"] != "Succeeded" ||
		op["location"].(map[string]any)["regionName"] != "us-east-1" || op["location"].(map[string]any)["availabilityZone"] != "all" {
		t.Fatalf("release operation %v", op)
	}
	expect(t, h.lightsail("GetStaticIp", map[string]any{"staticIpName": "ip-1"}), 400, "NotFoundException")
	// A released address is handed out again.
	expect(t, h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "ip-2"}), 200, "")
	if h.lightsail("GetStaticIp", map[string]any{"staticIpName": "ip-2"}).body["staticIp"].(map[string]any)["ipAddress"] != "203.0.113.1" {
		t.Fatal("the lowest free address is reused")
	}
}

func TestLightsailRefusalsChangeNothing(t *testing.T) {
	h := lightsailHarness(t)
	expect(t, h.disk("keep"), 200, "")
	expect(t, h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "keep-ip"}), 200, "")
	before := lightsailRows(t, h)
	create := func(mutate func(map[string]any)) reply {
		input := map[string]any{"diskName": "new-disk", "availabilityZone": "us-east-1a", "sizeInGb": 32}
		mutate(input)
		return h.lightsail("CreateDisk", input)
	}
	cases := map[string]reply{
		"size below the documented minimum": create(func(i map[string]any) { i["sizeInGb"] = 7 }),
		"size above the documented maximum": create(func(i map[string]any) { i["sizeInGb"] = 16001 }),
		"zero size":                         create(func(i map[string]any) { i["sizeInGb"] = 0 }),
		"zone of another Region":            create(func(i map[string]any) { i["availabilityZone"] = "ap-northeast-1a" }),
		"zone without a letter":             create(func(i map[string]any) { i["availabilityZone"] = "us-east-1" }),
		"zone with two letters":             create(func(i map[string]any) { i["availabilityZone"] = "us-east-1ab" }),
		"zone in upper case":                create(func(i map[string]any) { i["availabilityZone"] = "us-east-1A" }),
		"add-ons that would do nothing":     create(func(i map[string]any) { i["addOns"] = []any{map[string]any{"addOnType": "AutoSnapshot"}} }),
		"duplicate tag keys": create(func(i map[string]any) {
			i["tags"] = []any{map[string]any{"key": "a"}, map[string]any{"key": "a", "value": "x"}}
		}),
		"tag without key":               create(func(i map[string]any) { i["tags"] = []any{map[string]any{"value": "x"}} }),
		"tag character outside the set": create(func(i map[string]any) { i["tags"] = []any{map[string]any{"key": "a#b"}} }),
		"tag key over 128 characters":   create(func(i map[string]any) { i["tags"] = []any{map[string]any{"key": strings.Repeat("k", 129)}} }),
		"tag value over 256 characters": create(func(i map[string]any) {
			i["tags"] = []any{map[string]any{"key": "k", "value": strings.Repeat("v", 257)}}
		}),
		"name already used by a disk":      create(func(i map[string]any) { i["diskName"] = "keep" }),
		"name already used by a static IP": create(func(i map[string]any) { i["diskName"] = "keep-ip" }),
		"name against the pattern":         create(func(i map[string]any) { i["diskName"] = "-bad" }),
		"name of one character":            create(func(i map[string]any) { i["diskName"] = "a" }),
		"name over the local limit":        create(func(i map[string]any) { i["diskName"] = strings.Repeat("n", 256) }),
		"unknown member":                   create(func(i map[string]any) { i["iops"] = 3000 }),
	}
	for name, got := range cases {
		if got.status != 400 || got.code() != "InvalidInputException" {
			t.Errorf("%s: want 400 InvalidInputException, got %d %s %s", name, got.status, got.code(), got.raw)
		}
	}
	for name, got := range map[string]reply{
		"static IP name used by a disk":      h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "keep"}),
		"static IP name used by a static IP": h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "keep-ip"}),
		"static IP name against the pattern": h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "bad name"}),
		"missing name":                       h.lightsail("AllocateStaticIp", nil),
	} {
		if got.status != 400 || got.code() != "InvalidInputException" {
			t.Errorf("%s: want 400 InvalidInputException, got %d %s %s", name, got.status, got.code(), got.raw)
		}
	}
	if after := lightsailRows(t, h); after != before {
		t.Fatalf("a refused request changed state:\n%s\n%s", before, after)
	}
	// A single-character-per-side name at the pattern's minimum is accepted.
	expect(t, h.disk("ab"), 200, "")
}

func TestLightsailLimits(t *testing.T) {
	h := lightsailHarness(t)
	for i := 1; i <= lightsailStaticLimit; i++ {
		expect(t, h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": fmt.Sprintf("ip-%d", i)}), 200, "")
	}
	seen := map[string]bool{}
	for i := 1; i <= lightsailStaticLimit; i++ {
		address := str(h.lightsail("GetStaticIp", map[string]any{"staticIpName": fmt.Sprintf("ip-%d", i)}).body["staticIp"].(map[string]any)["ipAddress"])
		if !strings.HasPrefix(address, "203.0.113.") || seen[address] {
			t.Fatalf("address %s repeats or leaves the documentation block", address)
		}
		seen[address] = true
	}
	over := h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "ip-6"})
	expect(t, over, 400, "InvalidInputException")
	// The quota is per Region.
	expect(t, h.ls("ap-northeast-1", "AllocateStaticIp", map[string]any{"staticIpName": "ip-6"}), 200, "")
	if address := h.ls("ap-northeast-1", "GetStaticIp", map[string]any{"staticIpName": "ip-6"}).body["staticIp"].(map[string]any)["ipAddress"]; seen[str(address)] {
		t.Fatalf("an address handed out in another Region is served again: %v", address)
	}
	expect(t, h.lightsail("ReleaseStaticIp", map[string]any{"staticIpName": "ip-3"}), 200, "")
	expect(t, h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "ip-6"}), 200, "")

	for i := 1; i <= lightsailDiskLimit; i++ {
		expect(t, h.disk(fmt.Sprintf("disk-%03d", i)), 200, "")
	}
	expect(t, h.disk("one-too-many"), 400, "InvalidInputException")
	expect(t, h.ls("ap-northeast-1", "CreateDisk", map[string]any{"diskName": "one-too-many", "availabilityZone": "ap-northeast-1a", "sizeInGb": 8}), 200, "")
	// Size bounds are inclusive.
	expect(t, h.ls("ap-northeast-1", "CreateDisk", map[string]any{"diskName": "biggest", "availabilityZone": "ap-northeast-1c", "sizeInGb": 16000}), 200, "")
	// Tags: 50 per resource.
	tags := []any{}
	for i := 0; i < 51; i++ {
		tags = append(tags, map[string]any{"key": fmt.Sprintf("k%d", i)})
	}
	expect(t, h.ls("ap-northeast-1", "CreateDisk", map[string]any{"diskName": "tagged", "availabilityZone": "ap-northeast-1a", "sizeInGb": 8, "tags": tags}), 400, "InvalidInputException")
	expect(t, h.ls("ap-northeast-1", "CreateDisk", map[string]any{"diskName": "tagged", "availabilityZone": "ap-northeast-1a", "sizeInGb": 8, "tags": tags[:50]}), 200, "")
}

func TestLightsailRegionsAreIsolated(t *testing.T) {
	h := lightsailHarness(t)
	expect(t, h.disk("shared"), 200, "")
	expect(t, h.ls("ap-northeast-1", "CreateDisk", map[string]any{"diskName": "shared", "availabilityZone": "ap-northeast-1a", "sizeInGb": 8}), 200, "")
	other := h.ls("ap-northeast-1", "GetDisk", map[string]any{"diskName": "shared"}).body["disk"].(map[string]any)
	if other["sizeInGb"] != json.Number("8") || !strings.Contains(str(other["arn"]), ":ap-northeast-1:") {
		t.Fatalf("other Region disk %v", other)
	}
	expect(t, h.lightsail("TagResource", map[string]any{"resourceName": "shared", "tags": []any{map[string]any{"key": "only", "value": "east"}}}), 200, "")
	if tags := h.ls("ap-northeast-1", "GetDisk", map[string]any{"diskName": "shared"}).body["disk"].(map[string]any)["tags"].([]any); len(tags) != 0 {
		t.Fatalf("a tag crossed Regions: %v", tags)
	}
	expect(t, h.ls("ap-northeast-1", "DeleteDisk", map[string]any{"diskName": "shared"}), 200, "")
	expect(t, h.lightsail("GetDisk", map[string]any{"diskName": "shared"}), 200, "")
	h.ls("ap-northeast-1", "AllocateStaticIp", map[string]any{"staticIpName": "west-ip"})
	expect(t, h.lightsail("GetStaticIp", map[string]any{"staticIpName": "west-ip"}), 400, "NotFoundException")
	if list := h.lightsail("GetStaticIps", nil); len(list.body["staticIps"].([]any)) != 0 {
		t.Fatalf("static IPs of another Region listed: %v", list.body)
	}
	expect(t, h.ls("eu-west-1", "GetDisks", nil), 400, "")
}

func TestLightsailAuthorizationFollowsTheServiceAuthorizationReference(t *testing.T) {
	h := lightsailHarness(t)
	expect(t, h.disk("d1"), 200, "")
	expect(t, h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "s1"}), 200, "")
	var diskARN string
	h.policy.calls = nil
	diskARN = str(h.lightsail("GetDisk", map[string]any{"diskName": "d1"}).body["disk"].(map[string]any)["arn"])
	h.lightsail("GetStaticIp", map[string]any{"staticIpName": "s1"})
	wantCalls := []string{"simulator-admin lightsail:GetDisk *", "simulator-admin lightsail:GetStaticIp *"}
	if strings.Join(h.policy.calls, "|") != strings.Join(wantCalls, "|") {
		t.Fatalf("Get operations authorize against *: %v", h.policy.calls)
	}
	h.policy.calls = nil
	h.lightsail("GetDisks", nil)
	h.lightsail("GetStaticIps", nil)
	h.disk("d2")
	h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "s2"})
	h.lightsail("DeleteDisk", map[string]any{"diskName": "d2"})
	h.lightsail("ReleaseStaticIp", map[string]any{"staticIpName": "s2"})
	h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{"key": "k"}}})
	h.lightsail("UntagResource", map[string]any{"resourceName": "d1", "tagKeys": []any{"k"}})
	got := strings.Join(h.policy.calls, "\n")
	for _, want := range []string{
		"lightsail:GetDisks *", "lightsail:GetStaticIps *", "lightsail:CreateDisk *", "lightsail:AllocateStaticIp *",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing authorization %q in\n%s", want, got)
		}
	}
	for _, want := range []string{"lightsail:DeleteDisk arn:aws:lightsail:us-east-1:000000000000:Disk/", "lightsail:ReleaseStaticIp arn:aws:lightsail:us-east-1:000000000000:StaticIp/",
		"lightsail:TagResource " + diskARN, "lightsail:UntagResource " + diskARN} {
		if !strings.Contains(got, want) {
			t.Errorf("missing authorization %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "TagResource *") || strings.Count(got, "lightsail:TagResource") != 1 || strings.Count(got, "lightsail:UntagResource") != 1 {
		t.Errorf("CreateDisk must not check TagResource and TagResource only itself:\n%s", got)
	}

	// A denied action is refused before anything is read or written.
	rows := lightsailRows(t, h)
	for _, op := range []string{"CreateDisk", "AllocateStaticIp", "GetDisks", "GetStaticIps", "GetDisk", "GetStaticIp", "DeleteDisk", "ReleaseStaticIp", "TagResource", "UntagResource"} {
		h.policy.deny["lightsail:"+op] = true
		input := map[string]map[string]any{
			"CreateDisk":       {"diskName": "denied", "availabilityZone": "us-east-1a", "sizeInGb": 8},
			"AllocateStaticIp": {"staticIpName": "denied"},
			"GetDisk":          {"diskName": "d1"}, "DeleteDisk": {"diskName": "d1"},
			"GetStaticIp": {"staticIpName": "s1"}, "ReleaseStaticIp": {"staticIpName": "s1"},
			"TagResource":   {"resourceName": "d1", "tags": []any{map[string]any{"key": "x"}}},
			"UntagResource": {"resourceName": "d1", "tagKeys": []any{"k"}},
		}[op]
		got := h.lightsail(op, input)
		if got.status != 400 || got.code() != "AccessDeniedException" {
			t.Errorf("%s: want AccessDeniedException, got %d %s", op, got.status, got.raw)
		}
		delete(h.policy.deny, "lightsail:"+op)
	}
	if after := lightsailRows(t, h); after != rows {
		t.Fatalf("a denied request changed state:\n%s\n%s", rows, after)
	}
	// An explicit deny on one resource ARN protects that resource only.
	h.policy.deny["lightsail:DeleteDisk "+diskARN] = true
	expect(t, h.lightsail("DeleteDisk", map[string]any{"diskName": "d1"}), h.lightsail("DeleteDisk", map[string]any{"diskName": "d1"}).status, "AccessDeniedException")
	expect(t, h.disk("d3"), 200, "")
	expect(t, h.lightsail("DeleteDisk", map[string]any{"diskName": "d3"}), 200, "")
	if h.lightsail("GetDisk", map[string]any{"diskName": "d1"}).status != 200 {
		t.Fatal("the denied disk was deleted")
	}
	delete(h.policy.deny, "lightsail:DeleteDisk "+diskARN)

	// A caller denied on the wildcard of a kind learns nothing about names.
	h.policy.deny["lightsail:DeleteDisk arn:aws:lightsail:us-east-1:000000000000:Disk/*"] = true
	missing := h.lightsail("DeleteDisk", map[string]any{"diskName": "no-such-disk"})
	expect(t, missing, missing.status, "AccessDeniedException")
	h.policy.err = errors.New("policy store unavailable")
	if got := h.lightsail("GetDisks", nil); got.status != 500 {
		t.Fatalf("an authorizer failure must not be an allow: %d %s", got.status, got.raw)
	}
}

func TestLightsailPaginationTokens(t *testing.T) {
	h := lightsailHarness(t)
	total := lightsailPageSize + 7
	for i := 1; i <= total; i++ {
		expect(t, h.disk(fmt.Sprintf("disk-%03d", i)), 200, "")
	}
	first := h.lightsail("GetDisks", nil)
	expect(t, first, 200, "")
	if len(first.body["disks"].([]any)) != lightsailPageSize || str(first.body["nextPageToken"]) == "" {
		t.Fatalf("first page %d token %v", len(first.body["disks"].([]any)), first.body["nextPageToken"])
	}
	token := str(first.body["nextPageToken"])
	// A disk deleted between pages does not make the listing skip or repeat.
	expect(t, h.lightsail("DeleteDisk", map[string]any{"diskName": "disk-001"}), 200, "")
	second := h.lightsail("GetDisks", map[string]any{"pageToken": token})
	expect(t, second, 200, "")
	rest := second.body["disks"].([]any)
	if len(rest) != 7 || second.body["nextPageToken"] != nil {
		t.Fatalf("second page %d token %v", len(rest), second.body["nextPageToken"])
	}
	if rest[0].(map[string]any)["name"] != fmt.Sprintf("disk-%03d", lightsailPageSize+1) {
		t.Fatalf("the second page starts at %v", rest[0])
	}
	for name, got := range map[string]reply{
		"tampered":          h.lightsail("GetDisks", map[string]any{"pageToken": token + "0"}),
		"other digest":      h.lightsail("GetDisks", map[string]any{"pageToken": "5.0000000000000000"}),
		"not a token":       h.lightsail("GetDisks", map[string]any{"pageToken": "abc"}),
		"empty":             h.lightsail("GetDisks", map[string]any{"pageToken": ""}),
		"zero":              h.lightsail("GetDisks", map[string]any{"pageToken": "0." + strings.Repeat("0", 16)}),
		"another operation": h.lightsail("GetStaticIps", map[string]any{"pageToken": token}),
		"another Region":    h.ls("ap-northeast-1", "GetDisks", map[string]any{"pageToken": token}),
	} {
		if got.status != 400 || got.code() != "InvalidInputException" {
			t.Errorf("%s: want 400 InvalidInputException, got %d %s", name, got.status, got.raw)
		}
	}
	// A token is bound to the principal that received it.
	b := h.binding("lightsail")
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"pageToken":"`+token+`"}`))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+".GetDisks")
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Simulator-Principal", "someone-else")
	sign(req, b.signingName(), "us-east-1")
	if got := h.do(req); got.status != 400 || got.code() != "InvalidInputException" {
		t.Errorf("another principal: %d %s", got.status, got.raw)
	}
}

func TestLightsailTags(t *testing.T) {
	h := lightsailHarness(t)
	expect(t, h.disk("d1"), 200, "")
	expect(t, h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "s1"}), 200, "")
	tagsOf := func(op, member, name string) []any {
		key := map[string]string{"GetDisk": "diskName", "GetStaticIp": "staticIpName"}[op]
		return h.lightsail(op, map[string]any{key: name}).body[member].(map[string]any)["tags"].([]any)
	}
	tagged := h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{"key": "a", "value": "1"}, map[string]any{"key": "b"}}})
	expect(t, tagged, 200, "")
	if _, present := tagged.body["operations"]; present {
		t.Fatalf("the model has no operation type for tagging, so none is invented: %v", tagged.body)
	}
	// An existing key takes the new value and keeps its place.
	expect(t, h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{"key": "a", "value": "2"}, map[string]any{"key": "c"}}}), 200, "")
	got := tagsOf("GetDisk", "disk", "d1")
	if len(got) != 3 || got[0].(map[string]any)["value"] != "2" || got[1].(map[string]any)["key"] != "b" || got[2].(map[string]any)["key"] != "c" {
		t.Fatalf("tags %v", got)
	}
	// The StaticIp shape has no tags member, so a tag on it could never be seen.
	expect(t, h.lightsail("TagResource", map[string]any{"resourceName": "s1", "tags": []any{map[string]any{"key": "ip"}}}), 400, "NotFoundException")
	expect(t, h.lightsail("UntagResource", map[string]any{"resourceName": "s1", "tagKeys": []any{"ip"}}), 400, "NotFoundException")
	// resourceArn, when sent, must name the same resource.
	diskARN := str(h.lightsail("GetDisk", map[string]any{"diskName": "d1"}).body["disk"].(map[string]any)["arn"])
	ipARN := str(h.lightsail("GetStaticIp", map[string]any{"staticIpName": "s1"}).body["staticIp"].(map[string]any)["arn"])
	expect(t, h.lightsail("TagResource", map[string]any{"resourceName": "d1", "resourceArn": diskARN, "tags": []any{map[string]any{"key": "arn"}}}), 200, "")
	before := lightsailRows(t, h)
	for name, got := range map[string]reply{
		"arn of another resource": h.lightsail("TagResource", map[string]any{"resourceName": "d1", "resourceArn": ipARN, "tags": []any{map[string]any{"key": "z"}}}),
		"untag arn mismatch":      h.lightsail("UntagResource", map[string]any{"resourceName": "d1", "resourceArn": ipARN, "tagKeys": []any{"a"}}),
		"bad key":                 h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{"key": "ok"}, map[string]any{"key": "bad!"}}}),
		"repeated key":            h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{"key": "r"}, map[string]any{"key": "r"}}}),
		"empty tag list":          h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{}}}),
		"missing name":            h.lightsail("TagResource", map[string]any{"resourceName": "ghost", "tags": []any{map[string]any{"key": "z"}}}),
		"untag missing name":      h.lightsail("UntagResource", map[string]any{"resourceName": "ghost", "tagKeys": []any{"z"}}),
	} {
		want := "InvalidInputException"
		if strings.Contains(name, "missing name") {
			want = "NotFoundException"
		}
		if got.status != 400 || got.code() != want {
			t.Errorf("%s: want 400 %s, got %d %s", name, want, got.status, got.raw)
		}
	}
	// Past the limit the whole request is refused, not truncated.
	many := []any{}
	for i := 0; i < 46; i++ {
		many = append(many, map[string]any{"key": fmt.Sprintf("n%d", i)})
	}
	expect(t, h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": many}), 200, "")
	before = lightsailRows(t, h)
	expect(t, h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{"key": "x1"}}}), 400, "InvalidInputException")
	if lightsailRows(t, h) != before {
		t.Fatal("a refused tag request changed state")
	}
	// Untag removes only the listed keys and ignores keys that are not there.
	expect(t, h.lightsail("UntagResource", map[string]any{"resourceName": "d1", "tagKeys": []any{"a", "never-set"}}), 200, "")
	for _, tag := range tagsOf("GetDisk", "disk", "d1") {
		if tag.(map[string]any)["key"] == "a" {
			t.Fatal("tag a survived")
		}
	}
	expect(t, h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{"key": "x1"}}}), 200, "")
}

func TestLightsailUnboundOperationsAnswer501(t *testing.T) {
	h := lightsailHarness(t)
	for _, op := range []string{"CreateInstances", "StartInstance", "StopInstance", "DeleteInstance", "GetInstances", "AttachDisk", "DetachDisk", "AttachStaticIp",
		"DetachStaticIp", "GetOperation", "GetOperations", "CreateKeyPair", "ImportKeyPair", "GetBlueprints", "GetBundles", "OpenInstancePublicPorts",
		"CreateDiskSnapshot", "CreateDiskFromSnapshot", "EnableAddOn", "CreateDomain"} {
		got := h.lightsail(op, map[string]any{})
		if got.status != 501 || got.code() != "UnknownOperationException" {
			t.Errorf("%s: want 501 UnknownOperationException, got %d %s", op, got.status, got.raw)
		}
	}
	got := h.lightsail("NotAnOperation", nil)
	if got.status != 400 {
		t.Errorf("an operation the model does not have: %d %s", got.status, got.raw)
	}
}

func TestLightsailStateSurvivesRestartAndStartupWritesNoRow(t *testing.T) {
	h := lightsailHarness(t)
	var rows int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("start-up wrote %d catalog rows (%v)", rows, err)
	}
	if err := h.db.QueryRow("SELECT count(*) FROM aws_lightsail_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("start-up wrote %d Lightsail rows (%v)", rows, err)
	}
	expect(t, h.lightsail("CreateDisk", map[string]any{"diskName": "d1", "availabilityZone": "us-east-1a", "sizeInGb": 8, "tags": []any{map[string]any{"key": "k", "value": "v"}}}), 200, "")
	expect(t, h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "s1"}), 200, "")
	arn := str(h.lightsail("GetDisk", map[string]any{"diskName": "d1"}).body["disk"].(map[string]any)["arn"])
	reopened, err := New(h.db, h.engine.cfg, []*Service{lightsail})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	disk := h.lightsail("GetDisk", map[string]any{"diskName": "d1"}).body["disk"].(map[string]any)
	if disk["arn"] != arn || len(disk["tags"].([]any)) != 1 || disk["sizeInGb"] != json.Number("8") {
		t.Fatalf("disk after restart %v", disk)
	}
	if h.lightsail("GetStaticIp", map[string]any{"staticIpName": "s1"}).body["staticIp"].(map[string]any)["ipAddress"] != "203.0.113.1" {
		t.Fatal("static IP lost its address")
	}
	// The address is not given out twice after the restart.
	expect(t, h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": "s2"}), 200, "")
	if h.lightsail("GetStaticIp", map[string]any{"staticIpName": "s2"}).body["staticIp"].(map[string]any)["ipAddress"] != "203.0.113.2" {
		t.Fatal("the address in use was handed out again")
	}
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("Lightsail wrote %d generic catalog rows (%v)", rows, err)
	}
}

func TestLightsailConcurrentWritersNeverFail(t *testing.T) {
	h := lightsailHarness(t)
	run := func(count int, call func(i int) reply) []reply {
		out := make([]reply, count)
		var wg sync.WaitGroup
		for i := range out {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out[i] = call(i)
			}()
		}
		wg.Wait()
		return out
	}
	// The same name from many goroutines: exactly one creation.
	won := 0
	for _, got := range run(12, func(int) reply { return h.disk("same") }) {
		switch {
		case got.status == 200:
			won++
		case got.status != 400 || got.code() != "InvalidInputException":
			t.Fatalf("concurrent create: %d %s", got.status, got.raw)
		}
	}
	if won != 1 {
		t.Fatalf("%d creations of one name won", won)
	}
	// Static IP quota and address uniqueness under contention.
	addresses := map[string]bool{}
	granted := 0
	for i, got := range run(12, func(i int) reply {
		return h.lightsail("AllocateStaticIp", map[string]any{"staticIpName": fmt.Sprintf("ip-%d", i)})
	}) {
		switch {
		case got.status == 200:
			granted++
			address := str(h.lightsail("GetStaticIp", map[string]any{"staticIpName": fmt.Sprintf("ip-%d", i)}).body["staticIp"].(map[string]any)["ipAddress"])
			if addresses[address] {
				t.Fatalf("address %s given twice", address)
			}
			addresses[address] = true
		case got.status != 400 || got.code() != "InvalidInputException":
			t.Fatalf("concurrent allocate: %d %s", got.status, got.raw)
		}
	}
	if granted != lightsailStaticLimit {
		t.Fatalf("%d static IPs granted, want %d", granted, lightsailStaticLimit)
	}
	// Concurrent tagging and deleting never reaches a 500.
	for _, got := range run(16, func(i int) reply {
		switch i % 4 {
		case 0:
			return h.lightsail("DeleteDisk", map[string]any{"diskName": "same"})
		case 1:
			return h.lightsail("TagResource", map[string]any{"resourceName": "same", "tags": []any{map[string]any{"key": fmt.Sprintf("k%d", i)}}})
		case 2:
			return h.lightsail("UntagResource", map[string]any{"resourceName": "same", "tagKeys": []any{"k1"}})
		}
		return h.lightsail("GetDisks", nil)
	}) {
		if got.status >= 500 {
			t.Fatalf("concurrent change: %d %s", got.status, got.raw)
		}
	}
}

func TestLightsailDamagedRowsAreReportedAndKept(t *testing.T) {
	h := lightsailHarness(t)
	expect(t, h.disk("d1"), 200, "")
	for _, statement := range []string{
		"UPDATE aws_lightsail_resources SET document='not json'",
		"UPDATE aws_lightsail_resources SET document='null'",
		"UPDATE aws_lightsail_resources SET document='{}', tags='{'",
	} {
		inject(t, h.db, statement)
		before := lightsailRows(t, h)
		for _, call := range []func() reply{
			func() reply { return h.lightsail("GetDisk", map[string]any{"diskName": "d1"}) },
			func() reply { return h.lightsail("GetDisks", nil) },
		} {
			if got := call(); got.status != 500 {
				t.Fatalf("%s: want 500, got %d %s", statement, got.status, got.raw)
			}
		}
		if got := h.lightsail("TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{"key": "x"}}}); got.status != 500 {
			t.Fatalf("tagging a damaged row: %d %s", got.status, got.raw)
		}
		if lightsailRows(t, h) != before {
			t.Fatal("a failed request changed a damaged row")
		}
		inject(t, h.db, `UPDATE aws_lightsail_resources SET document='{"createdAt":"2026-11-06T12:00:00Z","location":{"regionName":"us-east-1","availabilityZone":"us-east-1a"},"sizeInGb":32,"isSystemDisk":false,"isAttached":false,"state":"available","addOns":[]}', tags='[]'`)
	}
	// A row of an unknown kind cannot be stored.
	if _, err := h.db.Exec("INSERT INTO aws_lightsail_resources(region,kind,name,id,document,tags) VALUES('us-east-1','Instance','x','1','{}','[]')"); err == nil {
		t.Fatal("the table accepts kinds this service does not own")
	}
}

func TestLightsailEveryOperationReportsStorageFaults(t *testing.T) {
	steps := []struct {
		name  string
		op    string
		input map[string]any
		write bool
	}{
		{"CreateDisk", "CreateDisk", map[string]any{"diskName": "new", "availabilityZone": "us-east-1a", "sizeInGb": 8, "tags": []any{map[string]any{"key": "k"}}}, true},
		{"AllocateStaticIp", "AllocateStaticIp", map[string]any{"staticIpName": "new-ip"}, true},
		{"DeleteDisk", "DeleteDisk", map[string]any{"diskName": "d1"}, true},
		{"ReleaseStaticIp", "ReleaseStaticIp", map[string]any{"staticIpName": "s1"}, true},
		{"TagResource", "TagResource", map[string]any{"resourceName": "d1", "tags": []any{map[string]any{"key": "n"}}}, true},
		{"UntagResource", "UntagResource", map[string]any{"resourceName": "d1", "tagKeys": []any{"k"}}, true},
		{"GetDisk", "GetDisk", map[string]any{"diskName": "d1"}, false},
		{"GetDisks", "GetDisks", nil, false},
		{"GetStaticIp", "GetStaticIp", map[string]any{"staticIpName": "s1"}, false},
		{"GetStaticIps", "GetStaticIps", nil, false},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return now },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				e, err := New(db, cfg, []*Service{lightsail})
				if err != nil {
					t.Fatal(err)
				}
				b := e.bindings[0]
				send := func(ctx context.Context, op string, input map[string]any) error {
					if input == nil {
						input = map[string]any{}
					}
					data, _ := json.Marshal(input)
					req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
					req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
					req.Header.Set("Content-Type", "application/x-amz-json-1.1")
					sign(req, b.signingName(), "us-east-1")
					w := httptest.NewRecorder()
					e.ServeHTTP(w, req)
					if w.Code >= 400 {
						return errors.New(w.Body.String())
					}
					return nil
				}
				bg := context.Background()
				for op, input := range map[string]map[string]any{
					"CreateDisk":       {"diskName": "d1", "availabilityZone": "us-east-1a", "sizeInGb": 8, "tags": []any{map[string]any{"key": "k"}}},
					"AllocateStaticIp": {"staticIpName": "s1"},
				} {
					if err := send(bg, op, input); err != nil {
						t.Fatal(err)
					}
				}
				return func(ctx context.Context) error { return send(ctx, s.op, s.input) }
			}
			mode := faultReported
			if s.write {
				mode = faultAtomic
			}
			sweepFaultsMode(t, mode, setup)
			if s.write {
				sweepFaultsMode(t, faultRecover, setup)
			}
		})
	}
}

func TestLightsailUpgradeLeavesOtherServicesAndOldDatabasesAlone(t *testing.T) {
	// A database written before this service existed has no Lightsail table;
	// binding creates it and touches nothing else.
	h := newHarness(t, outposts)
	expect(t, h.rest("outposts", "POST", "/sites", map[string]any{"Name": "hq"}), 200, "")
	var before int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&before); err != nil || before == 0 {
		t.Fatalf("setup rows %d %v", before, err)
	}
	if _, err := h.db.Exec("DROP TABLE IF EXISTS aws_lightsail_resources"); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(h.db, h.engine.cfg, []*Service{outposts, lightsail})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	var after int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources").Scan(&after); err != nil || after != before {
		t.Fatalf("binding Lightsail changed %d catalog rows to %d (%v)", before, after, err)
	}
	expect(t, h.lightsail("GetDisks", nil), 200, "")
}

// The authorization decision is made for the resource that holds the name when
// the request is checked. If another resource takes the name before the change
// is committed, the caller was never authorized for it.
func TestLightsailDeleteRefusesAResourceThatReplacedTheAuthorizedOne(t *testing.T) {
	for _, tc := range []struct {
		name, op, member, create string
		recreate                 string
	}{
		{"disk", "DeleteDisk", "diskName", "CreateDisk", "INSERT INTO aws_lightsail_resources(region,kind,name,id,document,tags) VALUES('us-east-1','Disk','victim','11111111-1111-1111-1111-111111111111','{\"createdAt\":\"2026-11-06T12:00:00Z\",\"location\":{\"regionName\":\"us-east-1\",\"availabilityZone\":\"us-east-1a\"},\"sizeInGb\":8,\"isSystemDisk\":false,\"isAttached\":false,\"state\":\"available\",\"addOns\":[]}','[]')"},
		{"static IP", "ReleaseStaticIp", "staticIpName", "AllocateStaticIp", "INSERT INTO aws_lightsail_resources(region,kind,name,id,document,tags) VALUES('us-east-1','StaticIp','victim','11111111-1111-1111-1111-111111111111','{\"createdAt\":\"2026-11-06T12:00:00Z\",\"location\":{\"regionName\":\"us-east-1\"},\"ipAddress\":\"203.0.113.9\",\"isAttached\":false}','[]')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := lightsailHarness(t)
			input := map[string]any{"staticIpName": "victim"}
			if tc.member == "diskName" {
				input = map[string]any{"diskName": "victim", "availabilityZone": "us-east-1a", "sizeInGb": 8}
			}
			expect(t, h.lightsail(tc.create, input), 200, "")
			swapped := false
			allowed := h.engine.cfg.Authorize
			h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
				decision, err := allowed(ctx, principal, action, resource)
				if action == "lightsail:"+tc.op && !swapped {
					swapped = true
					// An administrator deletes the authorized resource and a new one takes its name.
					inject(t, h.db, "DELETE FROM aws_lightsail_resources WHERE name='victim'", tc.recreate)
				}
				return decision, err
			}
			got := h.lightsail(tc.op, map[string]any{tc.member: "victim"})
			if got.status != 400 || got.code() != "NotFoundException" {
				t.Fatalf("want NotFoundException, got %d %s", got.status, got.raw)
			}
			var id string
			if err := h.db.QueryRow("SELECT id FROM aws_lightsail_resources WHERE name='victim'").Scan(&id); err != nil || id != "11111111-1111-1111-1111-111111111111" {
				t.Fatalf("the replacement resource was deleted: %q %v", id, err)
			}
		})
	}
}
