package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

const wspRoleARN = "arn:aws:iam::000000000000:role/workspaces_DefaultRole"

// wspNetwork is a test double of the native EC2 and IAM stores.
type wspNetwork struct {
	role    string
	subnets map[string]WorkSpacesSubnet
	err     error
}

func (n *wspNetwork) read(_ context.Context, _ *sql.Tx, region string, ids []string) (WorkSpacesNetwork, error) {
	out := WorkSpacesNetwork{DefaultRoleARN: n.role}
	for _, id := range ids {
		if s, ok := n.subnets[region+"/"+id]; ok {
			out.Subnets = append(out.Subnets, s)
		}
	}
	return out, n.err
}

type wspHarness struct {
	*harness
	net *wspNetwork
}

func newWSPHarness(t *testing.T) *wspHarness {
	t.Helper()
	h := newHarness(t, workSpaces)
	// A clock with milliseconds, so a revert to second precision shows.
	h.now = h.now.Add(123 * time.Millisecond)
	net := &wspNetwork{role: wspRoleARN, subnets: map[string]WorkSpacesSubnet{
		"us-east-1/subnet-0000000a": {ID: "subnet-0000000a", VPCID: "vpc-1", AvailabilityZone: "us-east-1a"},
		"us-east-1/subnet-0000000b": {ID: "subnet-0000000b", VPCID: "vpc-1", AvailabilityZone: "us-east-1b"},
		"us-east-1/subnet-0000000c": {ID: "subnet-0000000c", VPCID: "vpc-1", AvailabilityZone: "us-east-1a"},
		"us-east-1/subnet-0000000d": {ID: "subnet-0000000d", VPCID: "vpc-2", AvailabilityZone: "us-east-1c"},
	}}
	w := &wspHarness{harness: h, net: net}
	w.reopen()
	return w
}

// reopen composes a new engine over the same database, as a restart does.
func (w *wspHarness) reopen() {
	w.t.Helper()
	cfg := w.engine.cfg
	cfg.WorkSpacesReferences = w.net.read
	engine, err := New(w.db, cfg, []*Service{workSpaces})
	if err != nil {
		w.t.Fatal(err)
	}
	w.engine = engine
}

func (w *wspHarness) call(op string, input map[string]any) reply {
	w.t.Helper()
	return w.callIn("us-east-1", op, input)
}

func (w *wspHarness) callIn(region, op string, input map[string]any) reply {
	w.t.Helper()
	if input == nil {
		input = map[string]any{}
	}
	return w.jsonIn(region, "workspaces", op, input)
}

func (w *wspHarness) ok(op string, input map[string]any) map[string]any {
	w.t.Helper()
	r := w.call(op, input)
	expect(w.t, r, 200, "")
	return r.body
}

func wspNum(v any) float64 {
	n, ok := v.(json.Number)
	if !ok {
		return -1
	}
	f, _ := n.Float64()
	return f
}

func (w *wspHarness) step() { w.now = w.now.Add(wspSettleInterval) }

func (w *wspHarness) register(extra map[string]any) string {
	w.t.Helper()
	input := map[string]any{"WorkspaceDirectoryName": "corp", "UserIdentityType": "CUSTOMER_MANAGED", "SubnetIds": []any{"subnet-0000000a", "subnet-0000000b"}}
	for k, v := range extra {
		input[k] = v
	}
	out := w.ok("RegisterWorkspaceDirectory", input)
	if out["State"] != "REGISTERING" || !strings.HasPrefix(str(out["DirectoryId"]), "wsd-") {
		w.t.Fatalf("register: %v", out)
	}
	return str(out["DirectoryId"])
}

func (w *wspHarness) image(name, process string) string {
	w.t.Helper()
	out := w.ok("ImportWorkspaceImage", map[string]any{"Ec2ImageId": "ami-0123456789abcdef0", "IngestionProcess": process, "ImageName": name, "ImageDescription": "Windows 11"})
	return str(out["ImageId"])
}

func (w *wspHarness) bundle(name, image, compute string) string {
	w.t.Helper()
	out := w.ok("CreateWorkspaceBundle", map[string]any{"BundleName": name, "BundleDescription": "Standard", "ImageId": image,
		"ComputeType": map[string]any{"Name": compute}, "UserStorage": map[string]any{"Capacity": "50"}, "RootStorage": map[string]any{"Capacity": "80"}})
	return str(out["WorkspaceBundle"].(map[string]any)["BundleId"])
}

// scene registers a directory and makes an available bundle.
func (w *wspHarness) scene() (directory, image, bundle string) {
	directory = w.register(nil)
	image = w.image("win11", "BYOL_REGULAR_WSP")
	w.step()
	bundle = w.bundle("standard", image, "STANDARD")
	return
}

func (w *wspHarness) workspace(directory, bundle string, properties map[string]any) reply {
	w.t.Helper()
	request := map[string]any{"DirectoryId": directory, "BundleId": bundle, "UserName": "Alice"}
	if properties != nil {
		request["WorkspaceProperties"] = properties
	}
	return w.call("CreateWorkspaces", map[string]any{"Workspaces": []any{request}})
}

func (w *wspHarness) describeOne(id string) map[string]any {
	w.t.Helper()
	list := w.ok("DescribeWorkspaces", map[string]any{"WorkspaceIds": []any{id}})["Workspaces"].([]any)
	if len(list) != 1 {
		return nil
	}
	return list[0].(map[string]any)
}

func (w *wspHarness) count(table string) int {
	w.t.Helper()
	var n int
	if err := w.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		w.t.Fatal(err)
	}
	return n
}

func (w *wspHarness) snapshot() string {
	w.t.Helper()
	parts := []string{}
	for _, table := range []string{"aws_wsp_directories", "aws_wsp_images", "aws_wsp_bundles", "aws_wsp_workspaces"} {
		rows, err := w.db.Query("SELECT * FROM " + table + " ORDER BY 1,2")
		if err != nil {
			w.t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			values := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range values {
				ptrs[i] = &values[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				w.t.Fatal(err)
			}
			parts = append(parts, fmt.Sprint(table, values))
		}
		rows.Close()
	}
	return strings.Join(parts, "\n")
}

func TestWorkSpacesWorkflowSettlesOnTheEngineClock(t *testing.T) {
	w := newWSPHarness(t)
	directory := w.register(map[string]any{"WorkspaceDirectoryDescription": "Local users", "Tenancy": "DEDICATED"})
	dirs := w.ok("DescribeWorkspaceDirectories", nil)["Directories"].([]any)
	d := dirs[0].(map[string]any)
	if len(dirs) != 1 || d["State"] != "REGISTERING" || d["IamRoleId"] != wspRoleARN || d["DirectoryType"] != "CUSTOMER_MANAGED" || d["WorkspaceType"] != "PERSONAL" || d["Tenancy"] != "DEDICATED" {
		t.Fatalf("directory: %v", d)
	}
	image := w.image("win11", "BYOL_REGULAR_WSP")
	images := w.ok("DescribeWorkspaceImages", nil)["Images"].([]any)
	if img := images[0].(map[string]any); img["State"] != "PENDING" || img["RequiredTenancy"] != "DEDICATED" || img["OwnerAccountId"] != "000000000000" || img["Ec2ImageId"] != nil {
		t.Fatalf("image: %v", img)
	}
	unavailable := w.call("CreateWorkspaceBundle", map[string]any{"BundleName": "b", "BundleDescription": "d", "ImageId": image, "ComputeType": map[string]any{"Name": "STANDARD"}, "UserStorage": map[string]any{"Capacity": "50"}})
	expect(t, unavailable, 400, "ResourceUnavailableException")
	if unavailable.body["ResourceId"] != image || w.count("aws_wsp_bundles") != 0 {
		t.Fatalf("unavailable image: %s", unavailable.raw)
	}
	// A workspace cannot be created while its directory is still registering.
	w.now = w.now.Add(wspSettleInterval - time.Millisecond)
	if d := w.ok("DescribeWorkspaceDirectories", nil)["Directories"].([]any)[0].(map[string]any); d["State"] != "REGISTERING" {
		t.Fatalf("settled early: %v", d)
	}
	w.now = w.now.Add(time.Millisecond)
	if d := w.ok("DescribeWorkspaceDirectories", nil)["Directories"].([]any)[0].(map[string]any); d["State"] != "REGISTERED" {
		t.Fatalf("not settled: %v", d)
	}
	created := w.ok("CreateWorkspaceBundle", map[string]any{"BundleName": "standard", "BundleDescription": "Standard", "ImageId": image,
		"ComputeType": map[string]any{"Name": "STANDARD"}, "UserStorage": map[string]any{"Capacity": "50"}, "RootStorage": map[string]any{"Capacity": "80"}})["WorkspaceBundle"].(map[string]any)
	bundle := str(created["BundleId"])
	if wspNum(created["CreationTime"]) != float64(w.now.UnixMilli())/1000 || created["State"] != "AVAILABLE" || created["Owner"] != "000000000000" {
		t.Fatalf("bundle wire: %#v", created)
	}
	if !strings.Contains(w.call("DescribeWorkspaceBundles", nil).raw, `"CreationTime":`+strconv.FormatFloat(float64(w.now.UnixMilli())/1000, 'f', -1, 64)) {
		t.Fatal("bundle timestamp is not epoch seconds with milliseconds on the wire")
	}
	out := w.ok("CreateWorkspaces", map[string]any{"Workspaces": []any{map[string]any{"DirectoryId": directory, "BundleId": bundle, "UserName": "Alice", "WorkspaceProperties": map[string]any{"RunningMode": "AUTO_STOP"}}}})
	pending := out["PendingRequests"].([]any)
	if len(pending) != 1 || len(out["FailedRequests"].([]any)) != 0 {
		t.Fatalf("create: %v", out)
	}
	ws := pending[0].(map[string]any)
	id := str(ws["WorkspaceId"])
	props := ws["WorkspaceProperties"].(map[string]any)
	if ws["State"] != "PENDING" || ws["SubnetId"] != "subnet-0000000a" || wspNum(props["RunningModeAutoStopTimeoutInMinutes"]) != 60 || wspNum(props["RootVolumeSizeGib"]) != 80 ||
		wspNum(props["UserVolumeSizeGib"]) != 50 || props["ComputeTypeName"] != "STANDARD" || fmt.Sprint(props["Protocols"]) != "[WSP]" {
		t.Fatalf("pending workspace: %v", ws)
	}
	// The documented default quota is one WorkSpace per Region.
	second := w.workspace(directory, bundle, nil).body
	if f := second["FailedRequests"].([]any); len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "ResourceLimitExceededException" || w.count("aws_wsp_workspaces") != 1 {
		t.Fatalf("quota: %v", second)
	}
	stop := map[string]any{"StopWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}}
	start := map[string]any{"StartWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}}
	if f := w.ok("StopWorkspaces", stop)["FailedRequests"].([]any); len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "InvalidResourceStateException" {
		t.Fatalf("stop while pending: %v", f)
	}
	w.step()
	// Several stop and start cycles, each one settling after one interval.
	for cycle := 0; cycle < 3; cycle++ {
		if s := w.describeOne(id)["State"]; s != "AVAILABLE" {
			t.Fatalf("cycle %d: %v", cycle, s)
		}
		if f := w.ok("StartWorkspaces", start)["FailedRequests"].([]any); len(f) != 1 {
			t.Fatalf("start while available: %v", f)
		}
		if f := w.ok("StopWorkspaces", stop)["FailedRequests"].([]any); len(f) != 0 {
			t.Fatal(f)
		}
		if s := w.describeOne(id)["State"]; s != "STOPPING" {
			t.Fatal(s)
		}
		w.now = w.now.Add(10 * wspSettleInterval)
		if s := w.describeOne(id)["State"]; s != "STOPPED" {
			t.Fatal(s)
		}
		if f := w.ok("StartWorkspaces", start)["FailedRequests"].([]any); len(f) != 0 {
			t.Fatal(f)
		}
		if s := w.describeOne(id)["State"]; s != "STARTING" {
			t.Fatal(s)
		}
		w.now = w.now.Add(time.Hour)
	}
	// Dependencies refuse removal while in use and change nothing.
	before := w.snapshot()
	expect(t, w.call("DeregisterWorkspaceDirectory", map[string]any{"DirectoryId": directory}), 400, "OperationNotSupportedException")
	expect(t, w.call("DeleteWorkspaceBundle", map[string]any{"BundleId": bundle}), 400, "ResourceAssociatedException")
	expect(t, w.call("DeleteWorkspaceImage", map[string]any{"ImageId": image}), 400, "ResourceAssociatedException")
	if w.snapshot() != before {
		t.Fatal("refused removals changed state")
	}
	terminate := map[string]any{"TerminateWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}, map[string]any{"WorkspaceId": id}, map[string]any{"WorkspaceId": "ws-000000000"}}}
	failed := w.ok("TerminateWorkspaces", terminate)["FailedRequests"].([]any)
	if len(failed) != 1 || failed[0].(map[string]any)["WorkspaceId"] != "ws-000000000" || failed[0].(map[string]any)["ErrorCode"] != "ResourceNotFoundException" {
		t.Fatalf("terminate: %v", failed)
	}
	if s := w.describeOne(id)["State"]; s != "TERMINATING" {
		t.Fatal(s)
	}
	expect(t, w.call("DeregisterWorkspaceDirectory", map[string]any{"DirectoryId": directory}), 400, "OperationNotSupportedException")
	w.step()
	if s := w.describeOne(id)["State"]; s != "TERMINATED" {
		t.Fatal(s)
	}
	// A terminated WorkSpace frees the quota and no longer blocks removal.
	replacement := w.workspace(directory, bundle, nil).body
	if len(replacement["PendingRequests"].([]any)) != 1 {
		t.Fatalf("quota after termination: %v", replacement)
	}
	other := str(replacement["PendingRequests"].([]any)[0].(map[string]any)["WorkspaceId"])
	if f := w.ok("TerminateWorkspaces", map[string]any{"TerminateWorkspaceRequests": []any{map[string]any{"WorkspaceId": other}}})["FailedRequests"].([]any); len(f) != 0 {
		t.Fatal(f)
	}
	w.step()
	w.step()
	if w.describeOne(id) != nil || w.describeOne(other) != nil {
		t.Fatal("terminated WorkSpaces are still described after the retention interval")
	}
	w.ok("DeleteWorkspaceBundle", map[string]any{"BundleId": bundle})
	w.ok("DeleteWorkspaceImage", map[string]any{"ImageId": image})
	w.ok("DeregisterWorkspaceDirectory", map[string]any{"DirectoryId": directory})
	expect(t, w.call("DeregisterWorkspaceDirectory", map[string]any{"DirectoryId": directory}), 400, "InvalidResourceStateException")
	w.step()
	if d := w.ok("DescribeWorkspaceDirectories", nil)["Directories"].([]any); len(d) != 1 || d[0].(map[string]any)["State"] != "DEREGISTERED" {
		t.Fatalf("deregistered: %v", d)
	}
	w.step()
	if d := w.ok("DescribeWorkspaceDirectories", nil)["Directories"].([]any); len(d) != 0 {
		t.Fatalf("deregistered directory still described: %v", d)
	}
	expect(t, w.call("DeregisterWorkspaceDirectory", map[string]any{"DirectoryId": directory}), 400, "ResourceNotFoundException")
	// A refused write rolls its purge back; the next successful write
	// removes the ended directory.
	w.register(nil)
	if w.count("aws_wsp_workspaces")+w.count("aws_wsp_directories")+w.count("aws_wsp_bundles")+w.count("aws_wsp_images") != 1 {
		t.Fatal("ended records were not purged")
	}
}

func TestWorkSpacesStateSurvivesRestartAndRegionsAreIsolated(t *testing.T) {
	w := newWSPHarness(t)
	directory, _, bundle := w.scene()
	w.step()
	id := str(w.workspace(directory, bundle, map[string]any{"RunningMode": "AUTO_STOP"}).body["PendingRequests"].([]any)[0].(map[string]any)["WorkspaceId"])
	w.step()
	w.ok("StopWorkspaces", map[string]any{"StopWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}})
	w.reopen()
	w.step()
	if s := w.describeOne(id)["State"]; s != "STOPPED" {
		t.Fatalf("after restart: %v", s)
	}
	for _, op := range []string{"DescribeWorkspaces", "DescribeWorkspaceDirectories", "DescribeWorkspaceBundles", "DescribeWorkspaceImages"} {
		r := w.callIn("ap-northeast-1", op, nil)
		expect(t, r, 200, "")
		for _, v := range r.body {
			if list, ok := v.([]any); ok && len(list) != 0 {
				t.Fatalf("%s leaks across Regions: %s", op, r.raw)
			}
		}
	}
	expect(t, w.callIn("ap-northeast-1", "DeregisterWorkspaceDirectory", map[string]any{"DirectoryId": directory}), 400, "ResourceNotFoundException")
	expect(t, w.callIn("ap-northeast-1", "DeleteWorkspaceBundle", map[string]any{"BundleId": bundle}), 400, "ResourceNotFoundException")
	r := w.callIn("ap-northeast-1", "StartWorkspaces", map[string]any{"StartWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}})
	if f := r.body["FailedRequests"].([]any); len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "ResourceNotFoundException" {
		t.Fatal(r.raw)
	}
	// A request in the other Region cannot name this Region's directory or bundle.
	created := w.callIn("ap-northeast-1", "CreateWorkspaces", map[string]any{"Workspaces": []any{map[string]any{"DirectoryId": directory, "BundleId": bundle, "UserName": "Bob"}}})
	if f := created.body["FailedRequests"].([]any); len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "ResourceNotFoundException" {
		t.Fatal(created.raw)
	}
	if s := w.describeOne(id)["State"]; s != "STOPPED" {
		t.Fatal(s)
	}
}

func TestWorkSpacesDirectoryRegistrationRefusals(t *testing.T) {
	w := newWSPHarness(t)
	base := func(extra map[string]any) map[string]any {
		in := map[string]any{"WorkspaceDirectoryName": "corp", "UserIdentityType": "CUSTOMER_MANAGED"}
		for k, v := range extra {
			in[k] = v
		}
		return in
	}
	cases := []struct {
		name  string
		input map[string]any
		code  string
	}{
		{"directory service", map[string]any{"DirectoryId": "d-0123456789"}, "ResourceNotFoundException"},
		{"no name", map[string]any{"UserIdentityType": "CUSTOMER_MANAGED"}, "InvalidParameterValuesException"},
		{"no identity type", map[string]any{"WorkspaceDirectoryName": "corp"}, "InvalidParameterValuesException"},
		{"directory service type", base(map[string]any{"UserIdentityType": "AWS_DIRECTORY_SERVICE"}), "InvalidParameterValuesException"},
		{"identity center without instance", base(map[string]any{"UserIdentityType": "AWS_IAM_IDENTITY_CENTER"}), "InvalidParameterValuesException"},
		{"self service", base(map[string]any{"EnableSelfService": true}), "InvalidParameterValuesException"},
		{"tags", base(map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "a"}}}), "InvalidParameterValuesException"},
		{"tab in name", base(map[string]any{"WorkspaceDirectoryName": "co\trp"}), "InvalidParameterValuesException"},
		{"newline in description", base(map[string]any{"WorkspaceDirectoryDescription": "a\nb"}), "InvalidParameterValuesException"},
		{"repeated subnet", base(map[string]any{"SubnetIds": []any{"subnet-0000000a", "subnet-0000000a"}}), "InvalidParameterValuesException"},
		{"missing subnet", base(map[string]any{"SubnetIds": []any{"subnet-0000000f"}}), "InvalidParameterValuesException"},
		{"same zone", base(map[string]any{"SubnetIds": []any{"subnet-0000000a", "subnet-0000000c"}}), "OperationNotSupportedException"},
		{"two VPCs", base(map[string]any{"SubnetIds": []any{"subnet-0000000a", "subnet-0000000d"}}), "UnsupportedNetworkConfigurationException"},
	}
	for _, c := range cases {
		r := w.call("RegisterWorkspaceDirectory", c.input)
		if r.status != 400 || r.code() != c.code {
			t.Fatalf("%s: %d %s %s", c.name, r.status, r.code(), r.raw)
		}
	}
	r := w.call("RegisterWorkspaceDirectory", map[string]any{"DirectoryId": "d-0123456789"})
	if r.body["ResourceId"] != "d-0123456789" {
		t.Fatalf("missing ResourceId: %s", r.raw)
	}
	w.net.role = ""
	expect(t, w.call("RegisterWorkspaceDirectory", base(nil)), 400, "WorkspacesDefaultRoleNotFoundException")
	w.net.role = wspRoleARN
	w.net.err = fmt.Errorf("injected store failure")
	expect(t, w.call("RegisterWorkspaceDirectory", base(nil)), 500, "")
	w.net.err = nil
	if w.count("aws_wsp_directories") != 0 {
		t.Fatal("a refused registration was stored")
	}
	idc := w.register(map[string]any{"UserIdentityType": "AWS_IAM_IDENTITY_CENTER", "IdcInstanceArn": "arn:aws:sso:::instance/ssoins-0123456789abcdef", "WorkspaceType": "POOLS", "SubnetIds": []any{}})
	expect(t, w.call("RegisterWorkspaceDirectory", map[string]any{"DirectoryId": idc}), 400, "ResourceAlreadyExistsException")
	got := w.ok("DescribeWorkspaceDirectories", map[string]any{"Filters": []any{map[string]any{"Name": "USER_IDENTITY_TYPE", "Values": []any{"AWS_IAM_IDENTITY_CENTER"}}}})["Directories"].([]any)
	if len(got) != 1 || got[0].(map[string]any)["IDCConfig"].(map[string]any)["InstanceArn"] != "arn:aws:sso:::instance/ssoins-0123456789abcdef" {
		t.Fatalf("filter: %v", got)
	}
	if n := len(w.ok("DescribeWorkspaceDirectories", map[string]any{"Filters": []any{map[string]any{"Name": "WORKSPACE_TYPE", "Values": []any{"PERSONAL"}}}})["Directories"].([]any)); n != 0 {
		t.Fatalf("WORKSPACE_TYPE filter matched %d", n)
	}
	if n := len(w.ok("DescribeWorkspaceDirectories", map[string]any{"WorkspaceDirectoryNames": []any{"other"}})["Directories"].([]any)); n != 0 {
		t.Fatal("name filter ignored")
	}
	if n := len(w.ok("DescribeWorkspaceDirectories", map[string]any{"DirectoryIds": []any{"wsd-0000000000"}})["Directories"].([]any)); n != 0 {
		t.Fatal("id filter ignored")
	}
	// A POOLS directory takes no personal WorkSpaces.
	w.step()
	image := w.image("img", "BYOL_REGULAR")
	w.step()
	bundle := w.bundle("b", image, "VALUE")
	if f := w.workspace(idc, bundle, nil).body["FailedRequests"].([]any); len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "InvalidParameterValuesException" {
		t.Fatal(f)
	}
	// The documented quota of 50 registered directories.
	for i := w.count("aws_wsp_directories"); i < wspQuotaDirectories; i++ {
		w.register(nil)
	}
	expect(t, w.call("RegisterWorkspaceDirectory", base(nil)), 400, "ResourceLimitExceededException")
}

func TestWorkSpacesImagesAndBundlesValidateAndPage(t *testing.T) {
	w := newWSPHarness(t)
	imp := func(extra map[string]any) reply {
		in := map[string]any{"Ec2ImageId": "ami-0123456789abcdef0", "IngestionProcess": "BYOL_REGULAR", "ImageName": "img", "ImageDescription": "d"}
		for k, v := range extra {
			in[k] = v
		}
		return w.call("ImportWorkspaceImage", in)
	}
	for _, process := range []string{"BYOL_GRAPHICS", "BYOL_GRAPHICSPRO", "BYOL_REGULAR_BYOP", "BYOL_GRAPHICS_G4DN_BYOP"} {
		expect(t, imp(map[string]any{"IngestionProcess": process}), 400, "InvalidParameterValuesException")
	}
	expect(t, imp(map[string]any{"Applications": []any{"Microsoft_Office_2019"}}), 400, "InvalidParameterValuesException")
	expect(t, imp(map[string]any{"Tags": []any{map[string]any{"Key": "k"}}}), 400, "InvalidParameterValuesException")
	regular := w.image("regular", "BYOL_REGULAR")
	g4dn := w.image("g4dn", "BYOL_GRAPHICS_G4DN")
	expect(t, imp(map[string]any{"ImageName": "regular"}), 400, "ResourceAlreadyExistsException")
	expect(t, w.call("DeleteWorkspaceImage", map[string]any{"ImageId": regular}), 400, "InvalidResourceStateException")
	w.step()
	mk := func(name, image, compute string, extra map[string]any) reply {
		in := map[string]any{"BundleName": name, "BundleDescription": "d", "ImageId": image, "ComputeType": map[string]any{"Name": compute}, "UserStorage": map[string]any{"Capacity": "50"}}
		for k, v := range extra {
			in[k] = v
		}
		return w.call("CreateWorkspaceBundle", in)
	}
	for _, c := range []struct {
		image, compute string
		extra          map[string]any
		code           string
	}{
		{regular, "GRAPHICS", nil, "InvalidParameterValuesException"},
		{regular, "GRAPHICSPRO", nil, "InvalidParameterValuesException"},
		{regular, "GRAPHICS_G4DN", nil, "InvalidParameterValuesException"},
		{g4dn, "STANDARD", nil, "InvalidParameterValuesException"},
		{regular, "", nil, "InvalidParameterValuesException"},
		{regular, "STANDARD", map[string]any{"UserStorage": map[string]any{"Capacity": "fifty"}}, "InvalidParameterValuesException"},
		{regular, "STANDARD", map[string]any{"RootStorage": map[string]any{"Capacity": "080"}}, "InvalidParameterValuesException"},
		{regular, "STANDARD", map[string]any{"Tags": []any{map[string]any{"Key": "k"}}}, "InvalidParameterValuesException"},
		{"wsi-000000000", "STANDARD", nil, "ResourceNotFoundException"},
	} {
		in := mk("x", c.image, c.compute, c.extra)
		if c.compute == "" {
			in = w.call("CreateWorkspaceBundle", map[string]any{"BundleName": "x", "BundleDescription": "d", "ImageId": regular, "ComputeType": map[string]any{}, "UserStorage": map[string]any{"Capacity": "50"}})
		}
		if in.status != 400 || in.code() != c.code {
			t.Fatalf("%s %s: %s", c.image, c.compute, in.raw)
		}
	}
	if w.count("aws_wsp_bundles") != 0 {
		t.Fatal("refused bundle stored")
	}
	g := mk("graphics", g4dn, "GRAPHICS_G4DN", nil)
	expect(t, g, 200, "")
	expect(t, mk("graphics", regular, "VALUE", nil), 400, "ResourceAlreadyExistsException")
	// Graphics.g4dn WorkSpaces have a documented default quota of 0.
	directory := w.register(nil)
	w.step()
	gb := str(g.body["WorkspaceBundle"].(map[string]any)["BundleId"])
	if f := w.workspace(directory, gb, nil).body["FailedRequests"].([]any); len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "ResourceLimitExceededException" {
		t.Fatal(f)
	}
	expect(t, w.call("DescribeWorkspaceBundles", map[string]any{"Owner": "AMAZON"}), 400, "InvalidParameterValuesException")
	expect(t, w.call("DescribeWorkspaceBundles", map[string]any{"Owner": "000000000000"}), 400, "InvalidParameterValuesException")
	expect(t, w.call("DeleteWorkspaceBundle", map[string]any{}), 400, "InvalidParameterValuesException")
	expect(t, w.call("DeleteWorkspaceBundle", map[string]any{"BundleId": "wsb-000000000"}), 400, "ResourceNotFoundException")
	expect(t, w.call("DeleteWorkspaceImage", map[string]any{"ImageId": "wsi-000000000"}), 400, "ResourceNotFoundException")
	// Images page with MaxResults and the documented quota of 40.
	for i := w.count("aws_wsp_images"); i < wspQuotaImages; i++ {
		w.image(fmt.Sprintf("img-%02d", i), "BYOL_REGULAR")
	}
	expect(t, imp(map[string]any{"ImageName": "one-more"}), 400, "ResourceLimitExceededException")
	seen := map[string]bool{}
	var token any
	pages := 0
	for {
		in := map[string]any{"MaxResults": 7}
		if token != nil {
			in["NextToken"] = token
		}
		out := w.ok("DescribeWorkspaceImages", in)
		for _, item := range out["Images"].([]any) {
			id := str(item.(map[string]any)["ImageId"])
			if seen[id] {
				t.Fatalf("image %s on two pages", id)
			}
			seen[id] = true
		}
		pages++
		if token = out["NextToken"]; token == nil {
			break
		}
	}
	if len(seen) != wspQuotaImages || pages != 6 {
		t.Fatalf("paged %d images in %d pages", len(seen), pages)
	}
	if n := len(w.ok("DescribeWorkspaceImages", map[string]any{"ImageType": "SHARED"})["Images"].([]any)); n != 0 {
		t.Fatal("shared images described")
	}
	if n := len(w.ok("DescribeWorkspaceImages", map[string]any{"ImageIds": []any{regular}})["Images"].([]any)); n != 1 {
		t.Fatal("image id filter")
	}
	// DescribeWorkspaceImages models no validation exception; the engine's
	// common ValidationException answers a foreign token.
	expect(t, w.call("DescribeWorkspaceImages", map[string]any{"NextToken": "wsp1.ws-xyz"}), 400, "ValidationException")
	expect(t, w.call("DescribeWorkspaceImages", map[string]any{"NextToken": "elsewhere"}), 400, "ValidationException")
	// Custom bundles: the documented quota of 50, paged by 25.
	for i := w.count("aws_wsp_bundles"); i < wspQuotaBundles; i++ {
		expect(t, mk(fmt.Sprintf("b-%02d", i), regular, "VALUE", nil), 200, "")
	}
	expect(t, mk("one-more", regular, "VALUE", nil), 400, "ResourceLimitExceededException")
	first := w.ok("DescribeWorkspaceBundles", nil)
	second := w.ok("DescribeWorkspaceBundles", map[string]any{"NextToken": first["NextToken"]})
	if len(first["Bundles"].([]any)) != 25 || len(second["Bundles"].([]any)) != 25 || second["NextToken"] != nil {
		t.Fatalf("bundle pages: %v %v", len(first["Bundles"].([]any)), second["NextToken"])
	}
	if n := len(w.ok("DescribeWorkspaceBundles", map[string]any{"BundleIds": []any{gb}})["Bundles"].([]any)); n != 1 {
		t.Fatal("bundle id filter")
	}
}

func TestWorkSpacesCreateRequestRefusalsAndFilters(t *testing.T) {
	w := newWSPHarness(t)
	directory, _, bundle := w.scene()
	req := func(extra map[string]any) map[string]any {
		in := map[string]any{"DirectoryId": directory, "BundleId": bundle, "UserName": "Alice"}
		for k, v := range extra {
			in[k] = v
		}
		return map[string]any{"Workspaces": []any{in}}
	}
	for name, extra := range map[string]map[string]any{
		"tags":         {"Tags": []any{map[string]any{"Key": "k"}}},
		"decoupled":    {"UserName": "[UNDEFINED]", "WorkspaceName": "kiosk"},
		"name":         {"WorkspaceName": "kiosk"},
		"control":      {"UserName": "Al\x00ice"},
		"ipv6":         {"Ipv6Address": "2001:db8::1"},
		"key":          {"VolumeEncryptionKey": "arn:aws:kms:us-east-1:000000000000:key/k"},
		"root crypt":   {"RootVolumeEncryptionEnabled": true},
		"user crypt":   {"UserVolumeEncryptionEnabled": true},
		"os":           {"WorkspaceProperties": map[string]any{"OperatingSystemName": "WINDOWS_11"}},
		"accelerator":  {"WorkspaceProperties": map[string]any{"GlobalAccelerator": map[string]any{"Mode": "DISABLED"}}},
		"manual":       {"WorkspaceProperties": map[string]any{"RunningMode": "MANUAL"}},
		"timeout":      {"WorkspaceProperties": map[string]any{"RunningMode": "AUTO_STOP", "RunningModeAutoStopTimeoutInMinutes": 90}},
		"zero timeout": {"WorkspaceProperties": map[string]any{"RunningMode": "AUTO_STOP", "RunningModeAutoStopTimeoutInMinutes": 0}},
	} {
		r := w.call("CreateWorkspaces", req(extra))
		if r.status != 400 || r.code() != "InvalidParameterValuesException" {
			t.Fatalf("%s: %s", name, r.raw)
		}
	}
	for name, props := range map[string]map[string]any{
		"compute":   {"ComputeTypeName": "POWER"},
		"root":      {"RootVolumeSizeGib": 175},
		"user":      {"UserVolumeSizeGib": 100},
		"protocols": {"Protocols": []any{"PCOIP"}},
	} {
		f := w.call("CreateWorkspaces", req(map[string]any{"WorkspaceProperties": props})).body["FailedRequests"].([]any)
		if len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "InvalidParameterValuesException" {
			t.Fatalf("%s: %v", name, f)
		}
	}
	// A directory that is still registering takes no WorkSpaces.
	registering := w.register(nil)
	if f := w.call("CreateWorkspaces", req(map[string]any{"DirectoryId": registering})).body["FailedRequests"].([]any); len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "InvalidResourceStateException" {
		t.Fatal(f)
	}
	for _, missing := range []map[string]any{{"DirectoryId": "wsd-0000000000"}, {"BundleId": "wsb-000000000"}} {
		if f := w.call("CreateWorkspaces", req(missing)).body["FailedRequests"].([]any); len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "ResourceNotFoundException" {
			t.Fatal(f)
		}
	}
	if w.count("aws_wsp_workspaces") != 0 {
		t.Fatal("refused requests stored WorkSpaces")
	}
	matching := map[string]any{"ComputeTypeName": "STANDARD", "RootVolumeSizeGib": 80, "UserVolumeSizeGib": 50, "Protocols": []any{"WSP"}}
	out := w.call("CreateWorkspaces", req(map[string]any{"WorkspaceProperties": matching})).body
	ws := out["PendingRequests"].([]any)[0].(map[string]any)
	id := str(ws["WorkspaceId"])
	if ws["WorkspaceProperties"].(map[string]any)["RunningMode"] != "ALWAYS_ON" || ws["RootVolumeEncryptionEnabled"] != false {
		t.Fatalf("defaults: %v", ws)
	}
	// AlwaysOn WorkSpaces are neither stopped nor started.
	w.step()
	if f := w.ok("StopWorkspaces", map[string]any{"StopWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}, map[string]any{}}})["FailedRequests"].([]any); len(f) != 2 || f[1].(map[string]any)["ErrorCode"] != "OperationNotSupportedException" {
		t.Fatalf("always-on stop: %v", f)
	}
	if f := w.ok("StartWorkspaces", map[string]any{"StartWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}})["FailedRequests"].([]any); len(f) != 1 || f[0].(map[string]any)["ErrorCode"] != "OperationNotSupportedException" {
		t.Fatal(f)
	}
	for name, c := range map[string]struct {
		input map[string]any
		n     int
	}{
		"user any case":  {map[string]any{"DirectoryId": directory, "UserName": "aLiCe"}, 1},
		"other user":     {map[string]any{"DirectoryId": directory, "UserName": "bob"}, 0},
		"directory":      {map[string]any{"DirectoryId": directory}, 1},
		"other dir":      {map[string]any{"DirectoryId": "wsd-0000000000"}, 0},
		"bundle":         {map[string]any{"BundleId": bundle}, 1},
		"other bundle":   {map[string]any{"BundleId": "wsb-000000000"}, 0},
		"decoupled name": {map[string]any{"WorkspaceName": "kiosk"}, 0},
		"ids":            {map[string]any{"WorkspaceIds": []any{"ws-000000000"}}, 0},
		"all":            {map[string]any{}, 1},
	} {
		if n := len(w.ok("DescribeWorkspaces", c.input)["Workspaces"].([]any)); n != c.n {
			t.Fatalf("%s: %d", name, n)
		}
	}
	expect(t, w.call("DescribeWorkspaces", map[string]any{"DirectoryId": directory, "BundleId": bundle}), 400, "InvalidParameterValuesException")
	expect(t, w.call("DescribeWorkspaces", map[string]any{"UserName": "alice"}), 400, "InvalidParameterValuesException")
	expect(t, w.call("DescribeWorkspaces", map[string]any{"NextToken": "nope"}), 400, "InvalidParameterValuesException")
}

func TestWorkSpacesAuthorizationPrecedesDisclosureAndChange(t *testing.T) {
	w := newWSPHarness(t)
	directory, image, bundle := w.scene()
	w.step()
	id := str(w.workspace(directory, bundle, map[string]any{"RunningMode": "AUTO_STOP"}).body["PendingRequests"].([]any)[0].(map[string]any)["WorkspaceId"])
	w.step()
	arn := func(kind, id string) string { return "arn:aws:workspaces:us-east-1:000000000000:" + kind + "/" + id }
	policies := map[string]string{
		"allow":    `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"workspaces:*","Resource":"*"}]}`,
		"implicit": `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"workspaces:*","Resource":"arn:aws:workspaces:us-east-1:000000000000:unrelated/%s"}]}`,
		"explicit": `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"workspaces:*","Resource":"*"},{"Effect":"Deny","Action":"workspaces:*","Resource":"%s"}]}`,
	}
	use := func(document string) {
		parsed, err := core.ParsePolicy([]byte(document))
		if err != nil {
			t.Fatal(err)
		}
		w.engine.cfg.Authorize = func(_ context.Context, _ string, action, resource string) (string, error) {
			return core.Evaluate(parsed, action, resource), nil
		}
	}
	cases := []struct {
		op       string
		input    map[string]any
		resource string
	}{
		{"RegisterWorkspaceDirectory", map[string]any{"WorkspaceDirectoryName": "xy", "UserIdentityType": "CUSTOMER_MANAGED"}, arn("directory", "*")},
		{"DeregisterWorkspaceDirectory", map[string]any{"DirectoryId": directory}, arn("directory", directory)},
		{"DeleteWorkspaceImage", map[string]any{"ImageId": image}, arn("workspaceimage", image)},
		{"CreateWorkspaceBundle", map[string]any{"BundleName": "n", "BundleDescription": "d", "ImageId": image, "ComputeType": map[string]any{"Name": "VALUE"}, "UserStorage": map[string]any{"Capacity": "10"}}, arn("workspaceimage", image)},
		{"CreateWorkspaceBundle", map[string]any{"BundleName": "n", "BundleDescription": "d", "ImageId": image, "ComputeType": map[string]any{"Name": "VALUE"}, "UserStorage": map[string]any{"Capacity": "10"}}, arn("workspacebundle", "*")},
		{"DeleteWorkspaceBundle", map[string]any{"BundleId": bundle}, arn("workspacebundle", bundle)},
		{"CreateWorkspaces", map[string]any{"Workspaces": []any{map[string]any{"DirectoryId": directory, "BundleId": bundle, "UserName": "b"}}}, arn("directory", directory)},
		{"CreateWorkspaces", map[string]any{"Workspaces": []any{map[string]any{"DirectoryId": directory, "BundleId": bundle, "UserName": "b"}}}, arn("workspacebundle", bundle)},
		{"CreateWorkspaces", map[string]any{"Workspaces": []any{map[string]any{"DirectoryId": directory, "BundleId": bundle, "UserName": "b"}}}, arn("workspace", "*")},
		{"StopWorkspaces", map[string]any{"StopWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}}, arn("workspace", id)},
		{"StartWorkspaces", map[string]any{"StartWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}}, arn("workspace", id)},
		{"TerminateWorkspaces", map[string]any{"TerminateWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}}, arn("workspace", id)},
		{"DescribeWorkspaces", nil, "*"},
		{"DescribeWorkspaceBundles", nil, "*"},
		{"DescribeWorkspaceImages", nil, "*"},
		{"DescribeWorkspaceDirectories", nil, "*"},
		{"ImportWorkspaceImage", map[string]any{"Ec2ImageId": "ami-0123456789abcdef0", "IngestionProcess": "BYOL_REGULAR", "ImageName": "denied", "ImageDescription": "d"}, "*"},
	}
	for _, c := range cases {
		for _, mode := range []string{"implicit", "explicit"} {
			use(fmt.Sprintf(policies[mode], c.resource))
			before := w.snapshot()
			r := w.call(c.op, c.input)
			if r.status != 400 || r.code() != "AccessDeniedException" {
				t.Fatalf("%s %s on %s: %s", mode, c.op, c.resource, r.raw)
			}
			if w.snapshot() != before {
				t.Fatalf("%s %s changed state", mode, c.op)
			}
		}
	}
	// Denials do not depend on whether the resource exists.
	use(fmt.Sprintf(policies["explicit"], arn("workspaceimage", "wsi-000000000")))
	expect(t, w.call("DeleteWorkspaceImage", map[string]any{"ImageId": "wsi-000000000"}), 400, "AccessDeniedException")
	use(policies["allow"])
	if f := w.ok("StopWorkspaces", map[string]any{"StopWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}})["FailedRequests"].([]any); len(f) != 0 {
		t.Fatal(f)
	}
	w.policy.deny = map[string]bool{}
	expect(t, w.call("RebootWorkspaces", map[string]any{"RebootWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}}), 501, "UnknownOperationException")
	expect(t, w.call("CreateTags", map[string]any{"ResourceId": id, "Tags": []any{map[string]any{"Key": "k"}}}), 501, "UnknownOperationException")
}

func TestWorkSpacesConcurrentCreatesRespectTheQuota(t *testing.T) {
	w := newWSPHarness(t)
	directory, _, bundle := w.scene()
	w.step()
	var wg sync.WaitGroup
	var mu sync.Mutex
	created, statuses := 0, map[int]int{}
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, _ := json.Marshal(map[string]any{"Workspaces": []any{map[string]any{"DirectoryId": directory, "BundleId": bundle, "UserName": "u"}}})
			r := w.jsonIn("us-east-1", "workspaces", "CreateWorkspaces", json.RawMessage(data))
			mu.Lock()
			defer mu.Unlock()
			statuses[r.status]++
			if pending, ok := r.body["PendingRequests"].([]any); ok {
				created += len(pending)
			}
		}()
	}
	wg.Wait()
	if statuses[200] != 16 || created != 1 || w.count("aws_wsp_workspaces") != 1 {
		t.Fatalf("statuses %v, created %d", statuses, created)
	}
}

func TestWorkSpacesStorageFailuresAreReported(t *testing.T) {
	w := newWSPHarness(t)
	directory, _, bundle := w.scene()
	w.step()
	if _, err := w.db.Exec("CREATE TRIGGER wsp_fail BEFORE INSERT ON aws_wsp_workspaces BEGIN SELECT RAISE(ABORT, 'injected'); END"); err != nil {
		t.Fatal(err)
	}
	before := w.snapshot()
	expect(t, w.workspace(directory, bundle, nil), 500, "")
	if w.snapshot() != before {
		t.Fatal("failed create changed state")
	}
	if _, err := w.db.Exec("UPDATE aws_wsp_bundles SET doc='{\"ComputeType\":' WHERE id=?", bundle); err == nil {
		t.Fatal("a damaged document was accepted by the schema")
	}
}

// Generic IP access control groups keep working beside the native records.
func TestWorkSpacesGenericIPGroupsStillServed(t *testing.T) {
	w := newWSPHarness(t)
	w.scene()
	out := w.ok("CreateIpGroup", map[string]any{"GroupName": "office", "UserRules": []any{map[string]any{"ipRule": "10.0.0.0/16"}}})
	if !strings.HasPrefix(str(out["GroupId"]), "wsipg-") {
		t.Fatal(out)
	}
	if len(w.ok("DescribeIpGroups", nil)["Result"].([]any)) != 1 {
		t.Fatal("ip group not listed")
	}
}

// A second TerminateWorkspaces on a terminating WorkSpace changes nothing:
// the termination still completes one interval after the first request.
func TestWorkSpacesRepeatedTerminateKeepsTheFirstSchedule(t *testing.T) {
	w := newWSPHarness(t)
	directory, _, bundle := w.scene()
	w.step()
	id := str(w.workspace(directory, bundle, nil).body["PendingRequests"].([]any)[0].(map[string]any)["WorkspaceId"])
	w.step()
	terminate := map[string]any{"TerminateWorkspaceRequests": []any{map[string]any{"WorkspaceId": id}}}
	w.ok("TerminateWorkspaces", terminate)
	w.now = w.now.Add(wspSettleInterval / 2)
	if f := w.ok("TerminateWorkspaces", terminate)["FailedRequests"].([]any); len(f) != 0 {
		t.Fatal(f)
	}
	w.now = w.now.Add(wspSettleInterval / 2)
	if s := w.describeOne(id)["State"]; s != "TERMINATED" {
		t.Fatalf("a repeated terminate delayed the termination: %v", s)
	}
	if f := w.ok("TerminateWorkspaces", terminate)["FailedRequests"].([]any); len(f) != 0 {
		t.Fatal(f)
	}
	w.now = w.now.Add(wspSettleInterval)
	if w.describeOne(id) != nil {
		t.Fatal("a terminate of a TERMINATED WorkSpace extended its retention")
	}
}

func TestWorkSpacesStoredMembersRoundTrip(t *testing.T) {
	w := newWSPHarness(t)
	entra := map[string]any{"TenantId": "tenant-1", "ApplicationConfigSecretArn": "arn:aws:secretsmanager:us-east-1:000000000000:secret:entra-config-abc"}
	ad := map[string]any{"DomainName": "corp.example.com", "ServiceAccountSecretArn": "arn:aws:secretsmanager:us-east-1:000000000000:secret:svc-account-abc"}
	directory := w.register(map[string]any{"MicrosoftEntraConfig": entra, "ActiveDirectoryConfig": ad})
	d := w.ok("DescribeWorkspaceDirectories", map[string]any{"DirectoryIds": []any{directory}})["Directories"].([]any)[0].(map[string]any)
	if fmt.Sprint(d["MicrosoftEntraConfig"]) != fmt.Sprint(entra) || fmt.Sprint(d["ActiveDirectoryConfig"]) != fmt.Sprint(ad) {
		t.Fatalf("configs not echoed: %v", d)
	}
	image := w.image("img", "BYOL_REGULAR")
	w.step()
	bundle := w.bundle("b", image, "VALUE")
	out := w.workspace(directory, bundle, map[string]any{"RunningMode": "AUTO_STOP", "RunningModeAutoStopTimeoutInMinutes": 120}).body
	id := str(out["PendingRequests"].([]any)[0].(map[string]any)["WorkspaceId"])
	if got := wspNum(w.describeOne(id)["WorkspaceProperties"].(map[string]any)["RunningModeAutoStopTimeoutInMinutes"]); got != 120 {
		t.Fatalf("explicit AutoStop timeout read back as %v", got)
	}
}

func TestWorkSpacesDeniedRegistrationWithDirectoryID(t *testing.T) {
	w := newWSPHarness(t)
	w.policy.deny["workspaces:RegisterWorkspaceDirectory arn:aws:workspaces:us-east-1:000000000000:directory/d-0123456789"] = true
	r := w.call("RegisterWorkspaceDirectory", map[string]any{"DirectoryId": "d-0123456789"})
	if r.status != 400 || r.code() != "AccessDeniedException" || r.body["ResourceId"] != nil {
		t.Fatalf("denied registration: %s", r.raw)
	}
}

func TestWorkSpacesWithoutNativeReferencesRefusesRegistration(t *testing.T) {
	h := newHarness(t, workSpaces)
	expect(t, h.jsonIn("us-east-1", "workspaces", "RegisterWorkspaceDirectory", map[string]any{"WorkspaceDirectoryName": "corp", "UserIdentityType": "CUSTOMER_MANAGED"}), 400, "InvalidParameterValuesException")
	var n int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_wsp_directories").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

// wspFaultScene composes an engine over a fault-injecting database, prepares
// a registered directory, two available images and a bundle without faults,
// and returns a call helper and the clock.
func wspFaultScene(t *testing.T, db *sql.DB) (func(context.Context, string, string, map[string]any) error, *time.Time, map[string]string) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)
	net := &wspNetwork{role: wspRoleARN, subnets: map[string]WorkSpacesSubnet{"us-east-1/subnet-0000000a": {ID: "subnet-0000000a", VPCID: "vpc-1", AvailabilityZone: "us-east-1a"}}}
	e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: (&policy{deny: map[string]bool{}}).authorize, Now: func() time.Time { return now }, WorkSpacesReferences: net.read}, []*Service{workSpaces})
	if err != nil {
		t.Fatal(err)
	}
	saved := map[string]string{}
	call := func(ctx context.Context, op, want string, input map[string]any) error {
		data, _ := json.Marshal(input)
		req := httptest.NewRequest("POST", "/", bytes.NewReader(data)).WithContext(ctx)
		req.Header.Set("X-Amz-Target", "WorkspacesService."+op)
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		sign(req, "workspaces", "us-east-1")
		recorder := httptest.NewRecorder()
		e.ServeHTTP(recorder, req)
		var body map[string]any
		_ = json.Unmarshal(recorder.Body.Bytes(), &body)
		got := ""
		if recorder.Code != 200 {
			got, _ = body["__type"].(string)
		}
		if got != want {
			return fmt.Errorf("%s: %d %s", op, recorder.Code, recorder.Body.String())
		}
		for _, key := range []string{"DirectoryId", "ImageId"} {
			if v, ok := body[key].(string); ok {
				saved[op+key] = v
			}
		}
		if b, ok := body["WorkspaceBundle"].(map[string]any); ok {
			saved["bundle"] = b["BundleId"].(string)
		}
		if p, ok := body["PendingRequests"].([]any); ok && len(p) == 1 {
			saved["workspace"] = p[0].(map[string]any)["WorkspaceId"].(string)
		}
		return nil
	}
	ctx := context.Background()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(call(ctx, "RegisterWorkspaceDirectory", "", map[string]any{"WorkspaceDirectoryName": "corp", "UserIdentityType": "CUSTOMER_MANAGED", "SubnetIds": []any{"subnet-0000000a"}}))
	saved["directory"] = saved["RegisterWorkspaceDirectoryDirectoryId"]
	must(call(ctx, "ImportWorkspaceImage", "", map[string]any{"Ec2ImageId": "ami-0123456789abcdef0", "IngestionProcess": "BYOL_REGULAR", "ImageName": "one", "ImageDescription": "d"}))
	saved["image"] = saved["ImportWorkspaceImageImageId"]
	must(call(ctx, "ImportWorkspaceImage", "", map[string]any{"Ec2ImageId": "ami-0123456789abcdef0", "IngestionProcess": "BYOL_REGULAR", "ImageName": "spare", "ImageDescription": "d"}))
	saved["spare"] = saved["ImportWorkspaceImageImageId"]
	now = now.Add(wspSettleInterval)
	must(call(ctx, "CreateWorkspaceBundle", "", map[string]any{"BundleName": "b", "BundleDescription": "d", "ImageId": saved["image"], "ComputeType": map[string]any{"Name": "VALUE"}, "UserStorage": map[string]any{"Capacity": "10"}}))
	return call, &now, saved
}

func TestWorkSpacesStorageFaultsSurfaceInEveryOperation(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		call, now, saved := wspFaultScene(t, db)
		return func(ctx context.Context) error {
			step := func(op, want string, input map[string]any) error { return call(ctx, op, want, input) }
			ws := func() []any { return []any{map[string]any{"WorkspaceId": saved["workspace"]}} }
			for _, s := range []func() error{
				func() error {
					return step("RegisterWorkspaceDirectory", "ResourceAlreadyExistsException", map[string]any{"DirectoryId": saved["directory"]})
				},
				func() error {
					return step("RegisterWorkspaceDirectory", "", map[string]any{"WorkspaceDirectoryName": "second", "UserIdentityType": "CUSTOMER_MANAGED", "SubnetIds": []any{"subnet-0000000a"}})
				},
				func() error { return step("DescribeWorkspaceDirectories", "", map[string]any{}) },
				func() error { return step("DescribeWorkspaceImages", "", map[string]any{}) },
				func() error { return step("DescribeWorkspaceBundles", "", map[string]any{}) },
				func() error {
					return step("CreateWorkspaceBundle", "", map[string]any{"BundleName": "second", "BundleDescription": "d", "ImageId": saved["image"], "ComputeType": map[string]any{"Name": "VALUE"}, "UserStorage": map[string]any{"Capacity": "10"}})
				},
				func() error {
					return step("ImportWorkspaceImage", "", map[string]any{"Ec2ImageId": "ami-0123456789abcdef0", "IngestionProcess": "BYOL_REGULAR", "ImageName": "third", "ImageDescription": "d"})
				},
				func() error {
					return step("CreateWorkspaces", "", map[string]any{"Workspaces": []any{map[string]any{"DirectoryId": saved["directory"], "BundleId": saved["bundle"], "UserName": "u", "WorkspaceProperties": map[string]any{"RunningMode": "AUTO_STOP"}}}})
				},
				func() error { return step("DescribeWorkspaces", "", map[string]any{}) },
				func() error {
					*now = now.Add(wspSettleInterval)
					return step("StopWorkspaces", "", map[string]any{"StopWorkspaceRequests": ws()})
				},
				func() error {
					*now = now.Add(wspSettleInterval)
					return step("StartWorkspaces", "", map[string]any{"StartWorkspaceRequests": ws()})
				},
				func() error {
					return step("TerminateWorkspaces", "", map[string]any{"TerminateWorkspaceRequests": ws()})
				},
				func() error {
					*now = now.Add(2 * wspSettleInterval)
					return step("DeleteWorkspaceBundle", "", map[string]any{"BundleId": saved["bundle"]})
				},
				func() error { return step("DeleteWorkspaceImage", "", map[string]any{"ImageId": saved["spare"]}) },
				func() error {
					return step("DeregisterWorkspaceDirectory", "", map[string]any{"DirectoryId": saved["directory"]})
				},
			} {
				if err := s(); err != nil {
					return err
				}
			}
			return nil
		}
	}
	sweepFaultsMode(t, faultReported, setup)
}

func TestWorkSpacesCreateIsAtomicUnderStorageFaults(t *testing.T) {
	setup := func(t *testing.T, db *sql.DB) func(context.Context) error {
		call, _, saved := wspFaultScene(t, db)
		return func(ctx context.Context) error {
			return call(ctx, "CreateWorkspaces", "", map[string]any{"Workspaces": []any{map[string]any{"DirectoryId": saved["directory"], "BundleId": saved["bundle"], "UserName": "u"}}})
		}
	}
	t.Run("all writes survive failure", func(t *testing.T) { sweepFaultsMode(t, faultAtomic, setup) })
	t.Run("explicit retry", func(t *testing.T) { sweepFaultsMode(t, faultRecover, setup) })
}

func TestWorkSpacesForeignNextTokensAreRefused(t *testing.T) {
	w := newWSPHarness(t)
	for _, op := range []string{"DescribeWorkspaceBundles", "DescribeWorkspaceDirectories", "DescribeWorkspaces"} {
		for _, token := range []string{"elsewhere", "wsp1.ws-xyz", "wsp1.WSB-000000000"} {
			r := w.call(op, map[string]any{"NextToken": token})
			expect(t, r, 400, "InvalidParameterValuesException")
			if r.body["message"] != "The NextToken was not returned by this operation." {
				t.Fatalf("%s %s: %s", op, token, r.raw)
			}
		}
	}
}
