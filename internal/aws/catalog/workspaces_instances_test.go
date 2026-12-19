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

type wsiTest struct{ *harness }

func newWSITest(t *testing.T) *wsiTest {
	t.Helper()
	w := &wsiTest{newHarness(t, workspacesInstances)}
	// Non-zero milliseconds so a revert to second precision is noticed.
	w.now = time.Date(2026, 12, 13, 9, 0, 0, 457_000_000, time.UTC)
	return w
}

// send performs one JSON 1.0 request signed for a Region. It never calls
// t.Fatal, so it is safe in goroutines.
func (w *wsiTest) send(region, op string, input any) reply {
	b := w.binding(wsiModel)
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-"+b.model.Metadata.JSONVersion)
	sign(req, b.signingName(), region)
	recorder := httptest.NewRecorder()
	w.engine.ServeHTTP(recorder, req)
	out := reply{status: recorder.Code, header: recorder.Header(), raw: recorder.Body.String()}
	decoder := json.NewDecoder(bytes.NewReader(recorder.Body.Bytes()))
	decoder.UseNumber()
	_ = decoder.Decode(&out.body)
	return out
}

func (w *wsiTest) call(op string, input any) reply {
	return w.send("us-east-1", op, input)
}

func (w *wsiTest) ok(op string, input any) map[string]any {
	w.t.Helper()
	r := w.call(op, input)
	if r.status != 200 {
		w.t.Fatalf("%s: %d %s", op, r.status, r.raw)
	}
	return r.body
}

// fail checks the status, the code and the modeled members of a refusal.
func (w *wsiTest) fail(r reply, status int, code string, members ...string) {
	w.t.Helper()
	if r.status != status || r.code() != code {
		w.t.Fatalf("want %d %s, got %d %s", status, code, r.status, r.raw)
	}
	for _, member := range append([]string{"Message"}, members...) {
		if _, ok := r.body[member]; !ok {
			w.t.Fatalf("%s lacks %s: %s", code, member, r.raw)
		}
	}
}

func (w *wsiTest) instance(tags ...string) string {
	w.t.Helper()
	input := map[string]any{"ManagedInstance": map[string]any{}}
	if len(tags) > 0 {
		list := []any{}
		for i := 0; i+1 < len(tags); i += 2 {
			list = append(list, map[string]any{"Key": tags[i], "Value": tags[i+1]})
		}
		input["Tags"] = list
	}
	return str(w.ok("CreateWorkspaceInstance", input)["WorkspaceInstanceId"])
}

func (w *wsiTest) volume() string {
	w.t.Helper()
	return str(w.ok("CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a"})["VolumeId"])
}

func (w *wsiTest) state(id string) string {
	w.t.Helper()
	return str(w.ok("GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id})["ProvisionState"])
}

func (w *wsiTest) dump() string {
	w.t.Helper()
	var out strings.Builder
	for _, table := range []string{"aws_wsi_instances", "aws_wsi_volumes", "aws_wsi_tokens"} {
		rows, err := w.db.Query("SELECT * FROM " + table + " ORDER BY 1,2")
		if err != nil {
			w.t.Fatal(err)
		}
		columns, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				w.t.Fatal(err)
			}
			fmt.Fprintln(&out, table, values)
		}
		rows.Close()
	}
	return out.String()
}

func (w *wsiTest) count(table string) int {
	w.t.Helper()
	var n int
	if err := w.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func TestWSIInstanceLifecycleAndWireShapes(t *testing.T) {
	w := newWSITest(t)
	created := w.ok("CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}, "Tags": []any{map[string]any{"Key": "team", "Value": "vdi"}, map[string]any{"Key": "empty"}}})
	id := str(created["WorkspaceInstanceId"])
	if len(created) != 1 || !regexp.MustCompile(`^wsinst-[0-9a-z]{17}$`).MatchString(id) {
		t.Fatalf("create %v", created)
	}
	got := w.ok("GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id})
	if len(got) != 2 || got["ProvisionState"] != "ALLOCATING" || got["WorkspaceInstanceId"] != id {
		t.Fatalf("get %v", got)
	}
	tags := w.ok("ListTagsForResource", map[string]any{"WorkspaceInstanceId": id})["Tags"].([]any)
	if fmt.Sprint(tags) != "[map[Key:team Value:vdi] map[Key:empty]]" {
		t.Fatalf("tags %v", tags)
	}
	// Associating needs an ALLOCATED instance.
	vol := w.volume()
	w.fail(w.call("AssociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol, "Device": "xvdf"}), 409, "ConflictException", "ResourceId", "ResourceType")
	w.now = w.now.Add(wsiTransition - time.Millisecond)
	if w.state(id) != "ALLOCATING" {
		t.Fatal("allocated early")
	}
	w.now = w.now.Add(time.Millisecond)
	if w.state(id) != "ALLOCATED" {
		t.Fatal("not allocated")
	}
	w.ok("DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id})
	if w.state(id) != "DEALLOCATING" {
		t.Fatal("not deallocating")
	}
	r := w.call("DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id})
	w.fail(r, 409, "ConflictException", "ResourceId", "ResourceType")
	if r.body["ResourceId"] != id || r.body["ResourceType"] != "WorkspaceInstance" {
		t.Fatalf("conflict members %v", r.body)
	}
	w.now = w.now.Add(wsiTransition)
	if w.state(id) != "DEALLOCATED" {
		t.Fatal("not deallocated")
	}
	w.fail(w.call("DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id}), 409, "ConflictException", "ResourceId", "ResourceType")
	list := w.ok("ListWorkspaceInstances", map[string]any{})["WorkspaceInstances"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["ProvisionState"] != "DEALLOCATED" {
		t.Fatalf("list %v", list)
	}
	// A DEALLOCATED instance is kept for one hour, then it is gone.
	w.now = w.now.Add(wsiRetention - time.Millisecond)
	w.state(id)
	w.now = w.now.Add(time.Millisecond)
	r = w.call("GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id})
	w.fail(r, 404, "ResourceNotFoundException", "ResourceId", "ResourceType")
	if r.body["ResourceId"] != id || r.body["ResourceType"] != "WorkspaceInstance" {
		t.Fatalf("not-found members %v", r.body)
	}
	if n := len(w.ok("ListWorkspaceInstances", map[string]any{})["WorkspaceInstances"].([]any)); n != 0 {
		t.Fatalf("listed %d gone instances", n)
	}
	w.fail(w.call("ListTagsForResource", map[string]any{"WorkspaceInstanceId": id}), 404, "ResourceNotFoundException", "ResourceId", "ResourceType")
	// The next create forgets it.
	w.instance()
	var n int
	if err := w.db.QueryRow("SELECT count(*) FROM aws_wsi_instances WHERE id=?", id).Scan(&n); err != nil || n != 0 {
		t.Fatalf("gone instance kept: %d %v", n, err)
	}
	// Deleting an instance that is still ALLOCATING is allowed.
	early := w.instance()
	w.ok("DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": early})
	if w.state(early) != "DEALLOCATING" {
		t.Fatal("early delete")
	}
	w.fail(w.call("GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": "wsinst-missing123"}), 404, "ResourceNotFoundException", "ResourceId", "ResourceType")
}

func TestWSIRefusesSettingsItCannotHonour(t *testing.T) {
	w := newWSITest(t)
	b := w.binding(wsiModel)
	request := b.model.Shapes[b.model.Operations["CreateWorkspaceInstance"].Input]
	managed := b.model.Shapes[request.Members["ManagedInstance"].Shape]
	if len(managed.Members) < 30 {
		t.Fatalf("ManagedInstance has %d members", len(managed.Members))
	}
	samples := map[string]any{"string": "x", "boolean": false, "integer": 1, "structure": map[string]any{}, "list": []any{}}
	for name, member := range managed.Members {
		value := samples[b.model.Shapes[member.Shape].Type]
		if name == "ImageId" {
			value = "ami-0abc"
		} else if name == "InstanceType" {
			value = "t3.large"
		} else if name == "SubnetId" {
			value = "subnet-0abc"
		} else if name == "PrivateIpAddress" {
			value = "10.0.0.4"
		} else if name == "VirtualName" {
			value = "ephemeral0"
		}
		r := w.call("CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{name: value}})
		w.fail(r, 400, "ValidationException", "Reason")
		if r.body["Reason"] != "FIELD_VALIDATION_FAILED" {
			t.Fatalf("%s: %v", name, r.body)
		}
	}
	// ManagedInstance is required.
	w.fail(w.call("CreateWorkspaceInstance", map[string]any{}), 400, "ValidationException", "Reason")
	for name, value := range map[string]any{"Encrypted": false, "Iops": 3000, "KmsKeyId": "k", "SizeInGB": 8, "SnapshotId": "snap-0abc", "Throughput": 125, "VolumeType": "gp3",
		"TagSpecifications": []any{map[string]any{"ResourceType": "volume", "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}}} {
		w.fail(w.call("CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a", name: value}), 400, "ValidationException", "Reason")
	}
	for _, zone := range []string{"us-east-1", "us-west-2a", "us-east-1ab", "us-east-1A", "", "us-east-11"} {
		w.fail(w.call("CreateVolume", map[string]any{"AvailabilityZone": zone}), 400, "ValidationException", "Reason")
	}
	for _, token := range []string{"a\x00b", "a\nb"} {
		w.fail(w.call("CreateVolume", map[string]any{"AvailabilityZone": "us-east-1b", "ClientToken": token}), 400, "ValidationException", "Reason")
		w.fail(w.call("CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}, "ClientToken": token}), 400, "ValidationException", "Reason")
	}
	tag := func(key string) map[string]any { return map[string]any{"Key": key, "Value": "v"} }
	many := []any{}
	for i := 0; i <= wsiMaxTags; i++ {
		many = append(many, tag(fmt.Sprint("k", i)))
	}
	for name, tags := range map[string][]any{"reserved": {tag("aws:owner")}, "reserved upper": {tag("AWS:owner")}, "duplicate": {tag("a"), tag("a")},
		"no key": {map[string]any{"Value": "v"}}, "too many": many, "pattern": {tag("has space?")}, "empty key": {tag("")}} {
		r := w.call("CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}, "Tags": tags})
		if r.status != 400 || r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if w.dump() != "" {
		t.Fatalf("refusals stored %s", w.dump())
	}
	// A key with a space and the documented characters is accepted.
	w.instance("cost center:/=+-@_.", "v")
	id := w.instance()
	w.now = w.now.Add(wsiTransition)
	vol := w.volume()
	for _, device := range []string{"", "xvd\x00f", "xvd\tf"} {
		w.fail(w.call("AssociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol, "Device": device}), 400, "ValidationException", "Reason")
	}
	w.ok("AssociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol, "Device": "xvdf"})
	w.fail(w.call("DisassociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol, "DisassociateMode": "FORCE"}), 400, "ValidationException", "Reason")
	w.ok("DisassociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol, "DisassociateMode": "NO_FORCE"})
}

func TestWSIVolumesFollowTheirInstance(t *testing.T) {
	w := newWSITest(t)
	a, other := w.instance(), w.instance()
	w.now = w.now.Add(wsiTransition)
	v1, v2 := w.volume(), w.volume()
	if !regexp.MustCompile(`^vol-[0-9a-z]{17}$`).MatchString(v1) {
		t.Fatalf("volume id %s", v1)
	}
	link := func(op, instance, volume, device string) reply {
		input := map[string]any{"WorkspaceInstanceId": instance, "VolumeId": volume}
		if device != "" {
			input["Device"] = device
		}
		return w.call(op, input)
	}
	w.fail(link("AssociateVolume", a, "vol-missing", "xvdf"), 404, "ResourceNotFoundException", "ResourceId", "ResourceType")
	w.fail(link("AssociateVolume", "wsinst-missing123", v1, "xvdf"), 404, "ResourceNotFoundException", "ResourceId", "ResourceType")
	if r := link("AssociateVolume", a, v1, "xvdf"); r.status != 200 || r.raw != "{}" {
		t.Fatalf("associate %d %s", r.status, r.raw)
	}
	w.fail(link("AssociateVolume", other, v1, "xvdg"), 409, "ConflictException", "ResourceId", "ResourceType")
	w.fail(link("AssociateVolume", a, v1, "xvdg"), 409, "ConflictException", "ResourceId", "ResourceType")
	w.fail(link("AssociateVolume", a, v2, "xvdf"), 409, "ConflictException", "ResourceId", "ResourceType")
	w.ok("AssociateVolume", map[string]any{"WorkspaceInstanceId": other, "VolumeId": v2, "Device": "xvdf"})
	r := w.call("DeleteVolume", map[string]any{"VolumeId": v1})
	w.fail(r, 409, "ConflictException", "ResourceId", "ResourceType")
	if r.body["ResourceType"] != "Volume" || r.body["ResourceId"] != v1 {
		t.Fatalf("volume conflict %v", r.body)
	}
	w.fail(link("DisassociateVolume", other, v1, ""), 409, "ConflictException", "ResourceId", "ResourceType")
	w.fail(link("DisassociateVolume", a, v1, "xvdg"), 409, "ConflictException", "ResourceId", "ResourceType")
	w.fail(link("DisassociateVolume", a, "vol-missing", ""), 404, "ResourceNotFoundException", "ResourceId", "ResourceType")
	w.ok("DisassociateVolume", map[string]any{"WorkspaceInstanceId": a, "VolumeId": v1, "Device": "xvdf"})
	w.fail(link("DisassociateVolume", a, v1, ""), 409, "ConflictException", "ResourceId", "ResourceType")
	// The device is free again.
	w.ok("AssociateVolume", map[string]any{"WorkspaceInstanceId": a, "VolumeId": v1, "Device": "xvdf"})
	// Deleting an instance disassociates its volumes, which stay.
	w.ok("DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": a})
	w.fail(link("AssociateVolume", a, v1, "xvdh"), 409, "ConflictException", "ResourceId", "ResourceType")
	w.fail(link("DisassociateVolume", a, v1, ""), 409, "ConflictException", "ResourceId", "ResourceType")
	w.ok("DeleteVolume", map[string]any{"VolumeId": v1})
	r = w.call("DeleteVolume", map[string]any{"VolumeId": v1})
	w.fail(r, 404, "ResourceNotFoundException", "ResourceId", "ResourceType")
	if r.body["ResourceType"] != "Volume" {
		t.Fatalf("volume not found %v", r.body)
	}
	if w.count("aws_wsi_volumes") != 1 {
		t.Fatal("volumes")
	}
}

func TestWSIClientTokensReplayWithinTheirLifetime(t *testing.T) {
	w := newWSITest(t)
	input := map[string]any{"ManagedInstance": map[string]any{}, "ClientToken": "launch-1", "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}
	first := str(w.ok("CreateWorkspaceInstance", input)["WorkspaceInstanceId"])
	w.now = w.now.Add(wsiTokenLifetime - time.Millisecond)
	if again := str(w.ok("CreateWorkspaceInstance", input)["WorkspaceInstanceId"]); again != first || w.count("aws_wsi_instances") != 1 {
		t.Fatalf("replay gave %s, %d rows", again, w.count("aws_wsi_instances"))
	}
	changed := map[string]any{"ManagedInstance": map[string]any{}, "ClientToken": "launch-1"}
	r := w.call("CreateWorkspaceInstance", changed)
	w.fail(r, 409, "ConflictException", "ResourceId", "ResourceType")
	if r.body["ResourceType"] != "ClientToken" {
		t.Fatalf("token conflict %v", r.body)
	}
	// The same token on the other create operation is another token.
	vol := str(w.ok("CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a", "ClientToken": "launch-1"})["VolumeId"])
	if again := str(w.ok("CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a", "ClientToken": "launch-1"})["VolumeId"]); again != vol {
		t.Fatal("volume replay")
	}
	w.fail(w.call("CreateVolume", map[string]any{"AvailabilityZone": "us-east-1b", "ClientToken": "launch-1"}), 409, "ConflictException", "ResourceId", "ResourceType")
	// At its lifetime the token is forgotten: the request creates a new instance.
	w.now = w.now.Add(time.Millisecond)
	if again := str(w.ok("CreateWorkspaceInstance", input)["WorkspaceInstanceId"]); again == first || w.count("aws_wsi_instances") != 2 {
		t.Fatal("expired token replayed")
	}
	// A replay answers even after the instance was deleted, and changes nothing.
	second := str(w.ok("CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}, "ClientToken": "launch-2"})["WorkspaceInstanceId"])
	w.ok("DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": second})
	before := w.dump()
	if again := str(w.ok("CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}, "ClientToken": "launch-2"})["WorkspaceInstanceId"]); again != second || w.dump() != before {
		t.Fatal("replay after delete")
	}
}

func TestWSIQuotasAndRetention(t *testing.T) {
	w := newWSITest(t)
	for i := 0; i < wsiMaxAllocating; i++ {
		w.instance()
	}
	r := w.call("CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}})
	w.fail(r, 402, "ServiceQuotaExceededException", "ResourceId", "ResourceType", "ServiceCode", "QuotaCode")
	if r.body["QuotaCode"] != "Concurrent WorkSpaces Managed Instances in allocating state" || r.body["ServiceCode"] != "workspaces-instances" {
		t.Fatalf("allocating quota %v", r.body)
	}
	w.now = w.now.Add(wsiTransition)
	for i := wsiMaxAllocating; i < wsiMaxInstances; i++ {
		w.instance()
	}
	r = w.call("CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}})
	w.fail(r, 402, "ServiceQuotaExceededException", "ResourceId", "ResourceType", "ServiceCode", "QuotaCode")
	if r.body["QuotaCode"] != "WorkSpaces Core Managed Instances" {
		t.Fatalf("instance quota %v", r.body)
	}
	// A DEALLOCATING instance still counts; a DEALLOCATED one does not.
	var some string
	if err := w.db.QueryRow("SELECT id FROM aws_wsi_instances LIMIT 1").Scan(&some); err != nil {
		t.Fatal(err)
	}
	w.ok("DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": some})
	w.fail(w.call("CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}}), 402, "ServiceQuotaExceededException")
	w.now = w.now.Add(wsiTransition)
	w.instance()
	// Volumes.
	for i := 0; i < wsiMaxVolumes; i++ {
		w.volume()
	}
	w.fail(w.call("CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a"}), 402, "ServiceQuotaExceededException", "ResourceId", "ResourceType", "ServiceCode", "QuotaCode")
	// The other Region has its own quotas.
	if r := w.send("ap-northeast-1", "CreateVolume", map[string]any{"AvailabilityZone": "ap-northeast-1a"}); r.status != 200 {
		t.Fatalf("other Region %d %s", r.status, r.raw)
	}
}

func TestWSIRetainsAtMostAThousandDeallocatedInstances(t *testing.T) {
	w := newWSITest(t)
	now := w.now.UnixMilli()
	tx, err := w.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < wsiRetained+5; i++ {
		if _, err := tx.Exec("INSERT INTO aws_wsi_instances(region,id,seq,created_ms,deleted_ms,tags) VALUES('us-east-1',?,?,?,?,'[]')", fmt.Sprintf("wsinst-old%08d", i), 1_000_000+i, now-60_000, now-50_000+int64(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	w.instance()
	var retained int
	if err := w.db.QueryRow("SELECT count(*) FROM aws_wsi_instances WHERE deleted_ms IS NOT NULL").Scan(&retained); err != nil || retained != wsiRetained {
		t.Fatalf("retained %d %v", retained, err)
	}
	// The oldest were forgotten.
	w.fail(w.call("GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": "wsinst-old00000000"}), 404, "ResourceNotFoundException")
	if w.state(fmt.Sprintf("wsinst-old%08d", wsiRetained+4)) != "DEALLOCATED" {
		t.Fatal("newest lost")
	}
}

func TestWSIListsPageAndFilter(t *testing.T) {
	w := newWSITest(t)
	var ids []string
	for i := 0; i < 27; i++ {
		ids = append(ids, w.instance())
	}
	w.now = w.now.Add(wsiTransition)
	ids = append(ids, w.instance(), w.instance())
	page := w.ok("ListWorkspaceInstances", map[string]any{})
	first := page["WorkspaceInstances"].([]any)
	if len(first) != 25 || first[0].(map[string]any)["WorkspaceInstanceId"] != ids[0] || page["NextToken"] == nil {
		t.Fatalf("first page %d %v", len(first), page["NextToken"])
	}
	rest := w.ok("ListWorkspaceInstances", map[string]any{"NextToken": page["NextToken"]})
	if n := len(rest["WorkspaceInstances"].([]any)); n != 4 || rest["NextToken"] != nil {
		t.Fatalf("second page %d", n)
	}
	// MaxResults 2, followed twice.
	token := any(nil)
	seen := []string{}
	for i := 0; i < 3; i++ {
		input := map[string]any{"MaxResults": 2, "ProvisionStates": []any{"ALLOCATED"}}
		if token != nil {
			input["NextToken"] = token
		}
		page := w.ok("ListWorkspaceInstances", input)
		for _, item := range page["WorkspaceInstances"].([]any) {
			if item.(map[string]any)["ProvisionState"] != "ALLOCATED" {
				t.Fatal("filter")
			}
			seen = append(seen, str(item.(map[string]any)["WorkspaceInstanceId"]))
		}
		token = page["NextToken"]
	}
	if len(seen) != 6 || seen[0] != ids[0] || seen[5] != ids[5] {
		t.Fatalf("pages %v", seen)
	}
	allocating := w.ok("ListWorkspaceInstances", map[string]any{"ProvisionStates": []any{"ALLOCATING"}})["WorkspaceInstances"].([]any)
	if len(allocating) != 2 || allocating[0].(map[string]any)["WorkspaceInstanceId"] != ids[27] {
		t.Fatalf("allocating %v", allocating)
	}
	if n := len(w.ok("ListWorkspaceInstances", map[string]any{"ProvisionStates": []any{"ERROR_ALLOCATING"}})["WorkspaceInstances"].([]any)); n != 0 {
		t.Fatal("error state listed")
	}
	tokenText := str(page["NextToken"])
	altered := tokenText[:len(tokenText)-1] + "f"
	if altered == tokenText {
		altered = tokenText[:len(tokenText)-1] + "e"
	}
	for _, bad := range []map[string]any{
		{"NextToken": altered + "0"}, {"NextToken": "0000000000000000" + tokenText[16:]}, {"NextToken": tokenText[:16] + "000000000000001G"},
		{"NextToken": tokenText, "ProvisionStates": []any{"ALLOCATED"}},
	} {
		w.fail(w.call("ListWorkspaceInstances", bad), 400, "ValidationException", "Reason")
	}
	// Another caller cannot use the token.
	w.fail(w.send("ap-northeast-1", "ListWorkspaceInstances", map[string]any{"NextToken": tokenText}), 400, "ValidationException")
	// ListRegions lists the endpoints page's Regions in its order.
	regions := w.ok("ListRegions", map[string]any{})
	if list := regions["Regions"].([]any); len(list) != 20 || list[0].(map[string]any)["RegionName"] != "us-east-1" || list[19].(map[string]any)["RegionName"] != "sa-east-1" || regions["NextToken"] != nil {
		t.Fatalf("regions %v", regions)
	}
	names := []string{}
	token = nil
	for i := 0; i < 3; i++ {
		input := map[string]any{"MaxResults": 7}
		if token != nil {
			input["NextToken"] = token
		}
		page := w.ok("ListRegions", input)
		for _, item := range page["Regions"].([]any) {
			names = append(names, str(item.(map[string]any)["RegionName"]))
		}
		token = page["NextToken"]
	}
	if strings.Join(names, ",") != strings.Join(wsiRegions, ",") || token != nil {
		t.Fatalf("region pages %v %v", names, token)
	}
	w.fail(w.call("ListRegions", map[string]any{"NextToken": tokenText}), 400, "ValidationException")
	regionScope := str(w.ok("ListRegions", map[string]any{"MaxResults": 1})["NextToken"])[:16]
	w.fail(w.call("ListRegions", map[string]any{"NextToken": regionScope + fmt.Sprintf("%016x", 21)}), 400, "ValidationException")
	if r := w.call("ListRegions", map[string]any{"NextToken": regionScope + fmt.Sprintf("%016x", 20)}); r.status != 200 || len(r.body["Regions"].([]any)) != 0 {
		t.Fatalf("token at the end %d %s", r.status, r.raw)
	}
}

func TestWSITagsAreLimitedAndRoundTrip(t *testing.T) {
	w := newWSITest(t)
	id := w.instance("a", "1")
	w.ok("TagResource", map[string]any{"WorkspaceInstanceId": id, "Tags": []any{map[string]any{"Key": "a", "Value": "2"}, map[string]any{"Key": "b"}}})
	tags := w.ok("ListTagsForResource", map[string]any{"WorkspaceInstanceId": id})["Tags"]
	if fmt.Sprint(tags) != "[map[Key:a Value:2] map[Key:b]]" {
		t.Fatalf("tags %v", tags)
	}
	w.ok("UntagResource", map[string]any{"WorkspaceInstanceId": id, "TagKeys": []any{"a", "missing"}})
	if fmt.Sprint(w.ok("ListTagsForResource", map[string]any{"WorkspaceInstanceId": id})["Tags"]) != "[map[Key:b]]" {
		t.Fatal("untag")
	}
	more := []any{}
	for i := 0; i < wsiMaxTags-1; i++ {
		more = append(more, map[string]any{"Key": fmt.Sprint("k", i), "Value": "v"})
	}
	w.ok("TagResource", map[string]any{"WorkspaceInstanceId": id, "Tags": more})
	before := w.dump()
	w.fail(w.call("TagResource", map[string]any{"WorkspaceInstanceId": id, "Tags": []any{map[string]any{"Key": "one-more", "Value": "v"}}}), 400, "ValidationException", "Reason")
	// Replacing a value is not a new tag.
	w.ok("TagResource", map[string]any{"WorkspaceInstanceId": id, "Tags": []any{map[string]any{"Key": "k0", "Value": "w"}}})
	if w.dump() == before {
		t.Fatal("replace")
	}
	w.fail(w.call("TagResource", map[string]any{"WorkspaceInstanceId": id, "Tags": []any{map[string]any{"Key": "aws:x", "Value": "v"}}}), 400, "ValidationException", "Reason")
	w.fail(w.call("TagResource", map[string]any{"WorkspaceInstanceId": "wsinst-missing123", "Tags": []any{map[string]any{"Key": "a", "Value": "v"}}}), 404, "ResourceNotFoundException", "ResourceId", "ResourceType")
	w.fail(w.call("UntagResource", map[string]any{"WorkspaceInstanceId": "wsinst-missing123", "TagKeys": []any{"a"}}), 404, "ResourceNotFoundException", "ResourceId", "ResourceType")
}

func TestWSIAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	w := newWSITest(t)
	id := w.instance()
	w.now = w.now.Add(wsiTransition)
	vol := w.volume()
	arn := "arn:aws:workspaces-instances:us-east-1:000000000000:workspaceinstance/" + id
	volARN := "arn:aws:ec2:us-east-1:000000000000:volume/" + vol
	missing := "arn:aws:workspaces-instances:us-east-1:000000000000:workspaceinstance/wsinst-missing123"
	cases := []struct {
		deny, op string
		input    map[string]any
	}{
		{"workspaces-instances:CreateWorkspaceInstance *", "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}}},
		{"workspaces-instances:TagResource", "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}},
		{"workspaces-instances:CreateVolume *", "CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a"}},
		{"workspaces-instances:GetWorkspaceInstance " + arn, "GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id}},
		{"workspaces-instances:GetWorkspaceInstance " + missing, "GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": "wsinst-missing123"}},
		{"workspaces-instances:ListWorkspaceInstances *", "ListWorkspaceInstances", map[string]any{}},
		{"workspaces-instances:ListRegions *", "ListRegions", map[string]any{}},
		{"workspaces-instances:DeleteWorkspaceInstance " + arn, "DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id}},
		{"workspaces-instances:AssociateVolume " + arn, "AssociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol, "Device": "xvdf"}},
		{"workspaces-instances:DeleteVolume " + volARN, "DeleteVolume", map[string]any{"VolumeId": vol}},
		{"workspaces-instances:DeleteVolume arn:aws:ec2:us-east-1:000000000000:volume/vol-missing", "DeleteVolume", map[string]any{"VolumeId": "vol-missing"}},
		{"workspaces-instances:TagResource " + arn, "TagResource", map[string]any{"WorkspaceInstanceId": id, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}},
		{"workspaces-instances:UntagResource " + arn, "UntagResource", map[string]any{"WorkspaceInstanceId": id, "TagKeys": []any{"a"}}},
		{"workspaces-instances:ListTagsForResource " + arn, "ListTagsForResource", map[string]any{"WorkspaceInstanceId": id}},
	}
	for _, c := range cases {
		before := w.dump()
		w.policy.deny = map[string]bool{c.deny: true}
		r := w.call(c.op, c.input)
		w.fail(r, 403, "AccessDeniedException")
		if w.dump() != before {
			t.Fatalf("denied %s changed state", c.op)
		}
	}
	w.policy.deny = map[string]bool{}
	w.ok("AssociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol, "Device": "xvdf"})
	w.policy.deny = map[string]bool{"workspaces-instances:DisassociateVolume " + arn: true}
	w.fail(w.call("DisassociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol}), 403, "AccessDeniedException")
	// An implicit deny is refused like an explicit one.
	w.policy.deny = map[string]bool{}
	w.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
		if action == "workspaces-instances:GetWorkspaceInstance" {
			return "implicit-deny", nil
		}
		return w.policy.authorize(ctx, principal, action, resource)
	}
	w.fail(w.call("GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id}), 403, "AccessDeniedException")
	w.engine.cfg.Authorize = w.policy.authorize
	// The resources checked, and TagResource only for a tagged create.
	w.policy.calls = nil
	w.instance()
	tagged := w.instance("a", "b")
	w.ok("DisassociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol})
	w.ok("DeleteVolume", map[string]any{"VolumeId": vol})
	want := []string{"simulator-admin workspaces-instances:CreateWorkspaceInstance *", "simulator-admin workspaces-instances:CreateWorkspaceInstance *",
		"simulator-admin workspaces-instances:TagResource arn:aws:workspaces-instances:us-east-1:000000000000:workspaceinstance/" + tagged,
		"simulator-admin workspaces-instances:DisassociateVolume " + arn, "simulator-admin workspaces-instances:DeleteVolume " + volARN}
	if strings.Join(w.policy.calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls\n%s", strings.Join(w.policy.calls, "\n"))
	}
}

func TestWSIRegionsAreIsolatedAndStateSurvivesRestart(t *testing.T) {
	w := newWSITest(t)
	id := w.instance("team", "vdi")
	w.now = w.now.Add(wsiTransition)
	vol := w.volume()
	w.ok("AssociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": vol, "Device": "xvdf"})
	other := func(op string, input map[string]any) reply { return w.send("ap-northeast-1", op, input) }
	w.fail(other("GetWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id}), 404, "ResourceNotFoundException")
	w.fail(other("DeleteVolume", map[string]any{"VolumeId": vol}), 404, "ResourceNotFoundException")
	w.fail(other("TagResource", map[string]any{"WorkspaceInstanceId": id, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}), 404, "ResourceNotFoundException")
	if n := len(other("ListWorkspaceInstances", map[string]any{}).body["WorkspaceInstances"].([]any)); n != 0 {
		t.Fatal("listed in another Region")
	}
	restarted := &wsiTest{&harness{t: t, db: w.db, policy: &policy{deny: map[string]bool{}}, now: w.now}}
	engine, err := New(w.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: restarted.policy.authorize, Now: func() time.Time { return restarted.now }}, []*Service{workspacesInstances})
	if err != nil {
		t.Fatal(err)
	}
	restarted.engine = engine
	if restarted.state(id) != "ALLOCATED" || fmt.Sprint(restarted.ok("ListTagsForResource", map[string]any{"WorkspaceInstanceId": id})["Tags"]) != "[map[Key:team Value:vdi]]" {
		t.Fatal("state lost")
	}
	restarted.fail(restarted.call("DeleteVolume", map[string]any{"VolumeId": vol}), 409, "ConflictException")
}

func TestWSIStartupStoresNothing(t *testing.T) {
	w := newWSITest(t)
	if w.dump() != "" || w.count("aws_catalog_resources") != 0 {
		t.Fatal("start-up stored rows")
	}
}

func TestWSIConcurrentWritesNeverFailInternally(t *testing.T) {
	w := newWSITest(t)
	id := w.instance()
	w.now = w.now.Add(wsiTransition)
	var volumes []string
	for i := 0; i < 8; i++ {
		volumes = append(volumes, w.volume())
	}
	var wg sync.WaitGroup
	statuses := make(chan int, 64)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ops := []struct {
				op    string
				input map[string]any
			}{
				{"AssociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": volumes[i], "Device": "xvdf"}},
				{"CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}, "ClientToken": "same"}},
				{"TagResource", map[string]any{"WorkspaceInstanceId": id, "Tags": []any{map[string]any{"Key": fmt.Sprint("k", i), "Value": "v"}}}},
				{"DeleteVolume", map[string]any{"VolumeId": volumes[(i+1)%8]}},
				{"DeleteWorkspaceInstance", map[string]any{"WorkspaceInstanceId": id}},
			}
			for _, o := range ops {
				statuses <- w.call(o.op, o.input).status
			}
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status >= 500 {
			t.Fatalf("concurrent write answered %d", status)
		}
	}
	if w.count("aws_wsi_tokens") != 1 {
		t.Fatal("one token")
	}
}

func TestWSIWritesAreAtomicUnderStorageFaults(t *testing.T) {
	steps := []struct {
		name  string
		input func(id, volume string) map[string]any
		write bool
	}{
		{"CreateWorkspaceInstance", func(string, string) map[string]any {
			return map[string]any{"ManagedInstance": map[string]any{}, "ClientToken": "t", "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}}
		}, true},
		{"CreateVolume", func(string, string) map[string]any {
			return map[string]any{"AvailabilityZone": "us-east-1a", "ClientToken": "t"}
		}, true},
		{"AssociateVolume", func(id, volume string) map[string]any {
			return map[string]any{"WorkspaceInstanceId": id, "VolumeId": volume, "Device": "xvdg"}
		}, true},
		{"DisassociateVolume", func(id, volume string) map[string]any {
			return map[string]any{"WorkspaceInstanceId": id, "VolumeId": "attached"}
		}, true},
		{"DeleteWorkspaceInstance", func(id, _ string) map[string]any { return map[string]any{"WorkspaceInstanceId": id} }, true},
		{"DeleteVolume", func(_, volume string) map[string]any { return map[string]any{"VolumeId": volume} }, true},
		{"TagResource", func(id, _ string) map[string]any {
			return map[string]any{"WorkspaceInstanceId": id, "Tags": []any{map[string]any{"Key": "c", "Value": "d"}}}
		}, true},
		{"UntagResource", func(id, _ string) map[string]any {
			return map[string]any{"WorkspaceInstanceId": id, "TagKeys": []any{"a"}}
		}, true},
		{"GetWorkspaceInstance", func(id, _ string) map[string]any { return map[string]any{"WorkspaceInstanceId": id} }, false},
		{"ListWorkspaceInstances", func(string, string) map[string]any { return map[string]any{} }, false},
		{"ListTagsForResource", func(id, _ string) map[string]any { return map[string]any{"WorkspaceInstanceId": id} }, false},
	}
	for _, s := range steps {
		t.Run(s.name, func(t *testing.T) {
			setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
				clock := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
				cfg := Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Now: func() time.Time { return clock },
					Authorize: func(context.Context, string, string, string) (string, error) { return "allowed", nil }}
				engine, err := New(db, cfg, []*Service{workspacesInstances})
				if err != nil {
					t.Fatal(err)
				}
				send := func(ctx context.Context, op string, input any) (map[string]any, error) {
					data, _ := json.Marshal(input)
					req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
					req.Header.Set("X-Amz-Target", "EUCMIFrontendAPIService."+op)
					req.Header.Set("Content-Type", "application/x-amz-json-1.0")
					sign(req, "workspaces-instances", "us-east-1")
					w := httptest.NewRecorder()
					engine.ServeHTTP(w, req)
					var out map[string]any
					_ = json.Unmarshal(w.Body.Bytes(), &out)
					if w.Code >= 400 {
						return nil, errors.New(w.Body.String())
					}
					return out, nil
				}
				created, err := send(context.Background(), "CreateWorkspaceInstance", map[string]any{"ManagedInstance": map[string]any{}, "Tags": []any{map[string]any{"Key": "a", "Value": "b"}}})
				if err != nil {
					t.Fatal(err)
				}
				id := created["WorkspaceInstanceId"].(string)
				clock = clock.Add(wsiTransition)
				attached, err := send(context.Background(), "CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := send(context.Background(), "AssociateVolume", map[string]any{"WorkspaceInstanceId": id, "VolumeId": attached["VolumeId"], "Device": "xvdf"}); err != nil {
					t.Fatal(err)
				}
				free, err := send(context.Background(), "CreateVolume", map[string]any{"AvailabilityZone": "us-east-1a"})
				if err != nil {
					t.Fatal(err)
				}
				return func(ctx context.Context) error {
					input := s.input(id, free["VolumeId"].(string))
					if input["VolumeId"] == "attached" {
						input["VolumeId"] = attached["VolumeId"]
					}
					_, err := send(ctx, s.name, input)
					return err
				}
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

func TestWSIDamagedRowsAreReported(t *testing.T) {
	w := newWSITest(t)
	id := w.instance()
	inject(t, w.db, "UPDATE aws_wsi_instances SET tags='{' WHERE id='"+id+"'")
	before := w.dump()
	for _, op := range []string{"GetWorkspaceInstance", "ListTagsForResource", "TagResource", "DeleteWorkspaceInstance"} {
		input := map[string]any{"WorkspaceInstanceId": id}
		if op == "TagResource" {
			input["Tags"] = []any{map[string]any{"Key": "a", "Value": "b"}}
		}
		if r := w.call(op, input); r.status != 500 || r.code() != "InternalServerException" {
			t.Fatalf("%s on a damaged row: %d %s", op, r.status, r.raw)
		}
	}
	if r := w.call("ListWorkspaceInstances", map[string]any{}); r.status != 500 {
		t.Fatalf("list %d", r.status)
	}
	if w.dump() != before {
		t.Fatal("damaged row changed")
	}
}

func TestWSIUnboundOperationAndServedReference(t *testing.T) {
	w := newWSITest(t)
	if r := w.call("ListInstanceTypes", map[string]any{}); r.status != 501 || r.code() != "UnknownOperationException" {
		t.Fatalf("ListInstanceTypes %d %s", r.status, r.raw)
	}
	responses := map[string]bool{}
	spec := w.engine.OpenAPI()[wsiModel]
	for _, path := range spec["paths"].(map[string]any) {
		for _, op := range path.(map[string]any) {
			for status := range op.(map[string]any)["responses"].(map[string]any) {
				responses[status] = true
			}
		}
	}
	for _, code := range []string{"ValidationException", "AccessDeniedException", "ResourceNotFoundException", "ConflictException", "ServiceQuotaExceededException"} {
		status := w.binding(wsiModel).status(code, "")
		if !responses[fmt.Sprint(status)] {
			t.Fatalf("served reference lacks %d for %s: %v", status, code, responses)
		}
	}
}
