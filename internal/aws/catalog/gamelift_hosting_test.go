package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const glRole = "arn:aws:iam::000000000000:role/gamelift-build"

// glHarness serves GameLift with a recording build-object bridge.
type glHarness struct {
	*harness
	objects []GameLiftBuildObjectRequest
	refuse  error
}

func newGLHarness(t *testing.T) *glHarness {
	h := &glHarness{harness: newHarness(t, gameLift)}
	// Non-zero milliseconds so a revert to second precision is visible.
	h.now = h.now.Add(123 * time.Millisecond)
	h.engine.cfg.GameLiftBuildObject = h.object
	return h
}

func (h *glHarness) object(_ context.Context, _ *sql.Tx, req GameLiftBuildObjectRequest) error {
	h.objects = append(h.objects, req)
	return h.refuse
}

func (h *glHarness) glIn(region, op string, input map[string]any) reply {
	h.t.Helper()
	b := h.binding("gamelift")
	if input == nil {
		input = map[string]any{}
	}
	data, _ := json.Marshal(input)
	req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
	req.Header.Set("X-Amz-Target", b.model.Metadata.TargetPrefix+"."+op)
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	sign(req, b.signingName(), region)
	return h.do(req)
}

func (h *glHarness) gl(op string, input map[string]any) reply {
	h.t.Helper()
	return h.glIn("us-east-1", op, input)
}

func glBuildInput(extra map[string]any) map[string]any {
	input := map[string]any{"Name": "arena", "Version": "1.0", "OperatingSystem": "AMAZON_LINUX_2023",
		"StorageLocation": map[string]any{"Bucket": "game-builds", "Key": "arena.zip", "RoleArn": glRole}}
	for k, v := range extra {
		input[k] = v
	}
	return input
}

func (h *glHarness) build(region string) map[string]any {
	h.t.Helper()
	r := h.glIn(region, "CreateBuild", glBuildInput(nil))
	expect(h.t, r, 200, "")
	return r.body["Build"].(map[string]any)
}

func (h *glHarness) location(region, name string) {
	h.t.Helper()
	expect(h.t, h.glIn(region, "CreateLocation", map[string]any{"LocationName": name}), 200, "")
}

func (h *glHarness) fleet(region string, locations ...string) map[string]any {
	h.t.Helper()
	var list []any
	for _, l := range locations {
		list = append(list, map[string]any{"Location": l})
	}
	r := h.glIn(region, "CreateFleet", map[string]any{"Name": "anywhere", "ComputeType": "ANYWHERE", "Locations": list,
		"AnywhereConfiguration": map[string]any{"Cost": "0.5"}})
	expect(h.t, r, 200, "")
	return r.body["FleetAttributes"].(map[string]any)
}

func (h *glHarness) count(query string, args ...any) int {
	h.t.Helper()
	var n int
	if err := h.db.QueryRow(query, args...).Scan(&n); err != nil {
		h.t.Fatal(err)
	}
	return n
}

func (h *glHarness) catalogRows() int {
	return h.count("SELECT count(*) FROM aws_catalog_resources WHERE service='gamelift'")
}

func (h *glHarness) computes() int { return h.count("SELECT count(*) FROM aws_gamelift_computes") }

func glEpoch(t *testing.T, value any, want time.Time) {
	t.Helper()
	number, ok := value.(json.Number)
	if !ok || number.String() != fmt.Sprintf("%d.%03d", want.Unix(), want.Nanosecond()/1e6) {
		t.Fatalf("timestamp on the wire = %#v, want epoch seconds of %s", value, want)
	}
}

func TestGameLiftBuildLifecycleOverTheWire(t *testing.T) {
	h := newGLHarness(t)
	h.faults = nil // The test counts what its doubles are asked.
	created := h.gl("CreateBuild", glBuildInput(map[string]any{"Tags": []any{map[string]any{"Key": "team", "Value": "red"}},
		"StorageLocation": map[string]any{"Bucket": "game-builds", "Key": "arena.zip", "RoleArn": glRole, "ObjectVersion": "v1"}}))
	expect(t, created, 200, "")
	build := created.body["Build"].(map[string]any)
	id, arn := build["BuildId"].(string), build["BuildArn"].(string)
	if !strings.HasPrefix(id, "build-") || arn != "arn:aws:gamelift:us-east-1:000000000000:build/"+id {
		t.Fatalf("identity %s %s", id, arn)
	}
	if build["Status"] != "READY" || build["SizeOnDisk"] != json.Number("0") || build["ServerSdkVersion"] != "4.0.2" ||
		build["OperatingSystem"] != "AMAZON_LINUX_2023" || build["Name"] != "arena" || build["Version"] != "1.0" {
		t.Fatalf("created build %v", build)
	}
	glEpoch(t, build["CreationTime"], h.now)
	if loc := created.body["StorageLocation"].(map[string]any); loc["Bucket"] != "game-builds" || loc["ObjectVersion"] != "v1" {
		t.Fatalf("storage location echo %v", created.body)
	}
	if len(h.objects) != 1 || h.objects[0] != (GameLiftBuildObjectRequest{Region: "us-east-1", Role: glRole, Bucket: "game-builds", Key: "arena.zip", Version: "v1"}) {
		t.Fatalf("bridge requests %v", h.objects)
	}
	for _, ident := range []string{id, arn} {
		got := h.gl("DescribeBuild", map[string]any{"BuildId": ident})
		expect(t, got, 200, "")
		if got.body["Build"].(map[string]any)["BuildId"] != id {
			t.Fatal(got.raw)
		}
	}
	sdk := h.gl("CreateBuild", glBuildInput(map[string]any{"ServerSdkVersion": "5.1.0"}))
	expect(t, sdk, 200, "")
	if sdk.body["Build"].(map[string]any)["ServerSdkVersion"] != "5.1.0" {
		t.Fatal(sdk.raw)
	}
	ready := h.gl("ListBuilds", map[string]any{"Status": "READY"})
	expect(t, ready, 200, "")
	if len(ready.body["Builds"].([]any)) != 2 {
		t.Fatal(ready.raw)
	}
	if failed := h.gl("ListBuilds", map[string]any{"Status": "FAILED"}); len(failed.body["Builds"].([]any)) != 0 {
		t.Fatal(failed.raw)
	}
	updated := h.gl("UpdateBuild", map[string]any{"BuildId": arn, "Name": "arena-2", "Version": "2.0"})
	expect(t, updated, 200, "")
	if b := updated.body["Build"].(map[string]any); b["Name"] != "arena-2" || b["Version"] != "2.0" || b["Status"] != "READY" {
		t.Fatal(updated.raw)
	}
	expect(t, h.gl("TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": "stage", "Value": "beta"}}}), 200, "")
	tags := h.gl("ListTagsForResource", map[string]any{"ResourceARN": arn})
	if len(tags.body["Tags"].([]any)) != 2 {
		t.Fatal(tags.raw)
	}
	expect(t, h.gl("DeleteBuild", map[string]any{"BuildId": id}), 200, "")
	expect(t, h.gl("DescribeBuild", map[string]any{"BuildId": id}), 400, "NotFoundException")
	expect(t, h.gl("DeleteBuild", map[string]any{"BuildId": id}), 400, "NotFoundException")
	expect(t, h.gl("UpdateBuild", map[string]any{"BuildId": id, "Name": "x"}), 400, "NotFoundException")
	expect(t, h.gl("ListTagsForResource", map[string]any{"ResourceARN": arn}), 400, "NotFoundException")
}

func TestGameLiftCreateBuildRefusesWithoutSideEffects(t *testing.T) {
	h := newGLHarness(t)
	withLocation := func(location map[string]any) map[string]any {
		return glBuildInput(map[string]any{"StorageLocation": location})
	}
	cases := map[string]map[string]any{
		"no operating system": func() map[string]any { in := glBuildInput(nil); delete(in, "OperatingSystem"); return in }(),
		"no storage location": func() map[string]any { in := glBuildInput(nil); delete(in, "StorageLocation"); return in }(),
		"no bucket":           withLocation(map[string]any{"Key": "a.zip", "RoleArn": glRole}),
		"no key":              withLocation(map[string]any{"Bucket": "b", "RoleArn": glRole}),
		"no role":             withLocation(map[string]any{"Bucket": "b", "Key": "a.zip"}),
		"dotted bucket":       withLocation(map[string]any{"Bucket": "game.builds", "Key": "a.zip", "RoleArn": glRole}),
		"control in name":     glBuildInput(map[string]any{"Name": "a\x00b"}),
		"control in version":  glBuildInput(map[string]any{"Version": "1\n"}),
		"control in key":      withLocation(map[string]any{"Bucket": "b", "Key": "a\x01.zip", "RoleArn": glRole}),
		"bad sdk version":     glBuildInput(map[string]any{"ServerSdkVersion": "5"}),
		"unknown os":          glBuildInput(map[string]any{"OperatingSystem": "DOS"}),
	}
	for name, input := range cases {
		r := h.gl("CreateBuild", input)
		if r.status != 400 || r.code() != "InvalidRequestException" && r.code() != "ValidationException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if h.catalogRows() != 0 || len(h.objects) != 0 {
		t.Fatalf("refusals stored %d rows and read %d objects", h.catalogRows(), len(h.objects))
	}
	h.refuse = &GameLiftBuildObjectError{Message: "The object s3://game-builds/arena.zip does not exist."}
	r := h.gl("CreateBuild", glBuildInput(nil))
	expect(t, r, 400, "InvalidRequestException")
	if !strings.Contains(r.raw, "does not exist") || h.catalogRows() != 0 {
		t.Fatal(r.raw)
	}
	h.refuse = errors.New("disk failure")
	expect(t, h.gl("CreateBuild", glBuildInput(nil)), 500, "InternalServiceException")
	if h.catalogRows() != 0 {
		t.Fatal("a failed store read stored a build")
	}
	h.refuse = nil
	h.engine.cfg.GameLiftBuildObject = nil
	expect(t, h.gl("CreateBuild", glBuildInput(nil)), 400, "InvalidRequestException")
	if h.catalogRows() != 0 {
		t.Fatal("a build was stored without a storage bridge")
	}
}

func TestGameLiftCreateBuildAuthorizesTheCallerAndPassRole(t *testing.T) {
	for _, denied := range []string{"gamelift:CreateBuild *", "iam:PassRole " + glRole} {
		h := newGLHarness(t)
		h.policy.deny[denied] = true
		expect(t, h.gl("CreateBuild", glBuildInput(nil)), 403, "AccessDeniedException")
		if h.catalogRows() != 0 || len(h.objects) != 0 {
			t.Fatalf("%s: denied create changed state", denied)
		}
	}
	h := newGLHarness(t)
	// Implicit deny of PassRole refuses too.
	h.engine.cfg.Authorize = func(_ context.Context, _, action, resource string) (string, error) {
		if action == "iam:PassRole" {
			return "implicitDeny", nil
		}
		return "allowed", nil
	}
	expect(t, h.gl("CreateBuild", glBuildInput(nil)), 403, "AccessDeniedException")
	h.engine.cfg.Authorize = h.policy.authorize
	h.build("us-east-1")
	calls := strings.Join(h.policy.calls, "\n")
	if !strings.Contains(calls, "gamelift:CreateBuild *") || !strings.Contains(calls, "iam:PassRole "+glRole) || strings.Contains(calls, "TagResource") {
		t.Fatal(calls)
	}
}

func TestGameLiftBuildAuthorizationPrecedesDisclosure(t *testing.T) {
	h := newGLHarness(t)
	id := h.build("us-east-1")["BuildId"].(string)
	missing := "build-00000000-0000-4000-8000-000000000000"
	for _, op := range []string{"DescribeBuild", "UpdateBuild", "DeleteBuild"} {
		for _, target := range []string{id, missing} {
			h.policy.deny["gamelift:"+op+" arn:aws:gamelift:us-east-1:000000000000:build/"+target] = true
			input := map[string]any{"BuildId": target}
			if op == "UpdateBuild" {
				input["Name"] = "x"
			}
			expect(t, h.gl(op, input), 403, "AccessDeniedException")
		}
	}
	if h.gl("ListBuilds", nil).body["Builds"].([]any)[0].(map[string]any)["Name"] != "arena" {
		t.Fatal("denied update changed the build")
	}
	h.policy.deny["gamelift:ListBuilds"] = true
	expect(t, h.gl("ListBuilds", nil), 403, "AccessDeniedException")
	// An ARN of another Region names nothing here and reads nothing.
	other := "arn:aws:gamelift:ap-northeast-1:000000000000:build/" + id
	expect(t, h.gl("DescribeBuild", map[string]any{"BuildId": other}), 400, "NotFoundException")
	expect(t, h.gl("DescribeBuild", map[string]any{"BuildId": "arn:aws:gamelift:us-east-1:111111111111:build/" + id}), 400, "NotFoundException")
	expect(t, h.gl("TagResource", map[string]any{"ResourceARN": other, "Tags": []any{map[string]any{"Key": "k", "Value": "v"}}}), 400, "NotFoundException")
}

func TestGameLiftBuildPagesAndLimits(t *testing.T) {
	h := newGLHarness(t)
	var ids []string
	for i := 0; i < 3; i++ {
		ids = append(ids, h.build("us-east-1")["BuildId"].(string))
	}
	first := h.gl("ListBuilds", map[string]any{"Limit": 2})
	expect(t, first, 200, "")
	token, _ := first.body["NextToken"].(string)
	if len(first.body["Builds"].([]any)) != 2 || token == "" {
		t.Fatal(first.raw)
	}
	second := h.gl("ListBuilds", map[string]any{"Limit": 2, "NextToken": token})
	if b := second.body["Builds"].([]any); len(b) != 1 || b[0].(map[string]any)["BuildId"] != ids[2] || second.body["NextToken"] != nil {
		t.Fatal(second.raw)
	}
	// A token is bound to its filter, operation and Region.
	expect(t, h.gl("ListBuilds", map[string]any{"NextToken": token, "Status": "READY"}), 400, "InvalidRequestException")
	expect(t, h.gl("ListFleets", map[string]any{"NextToken": token}), 400, "InvalidRequestException")
	expect(t, h.glIn("ap-northeast-1", "ListBuilds", map[string]any{"NextToken": token}), 400, "InvalidRequestException")
	expect(t, h.gl("ListBuilds", map[string]any{"NextToken": "not-a-token"}), 400, "InvalidRequestException")
	// Region isolation.
	if tokyo := h.glIn("ap-northeast-1", "ListBuilds", nil); len(tokyo.body["Builds"].([]any)) != 0 {
		t.Fatal(tokyo.raw)
	}
	expect(t, h.glIn("ap-northeast-1", "DescribeBuild", map[string]any{"BuildId": ids[0]}), 400, "NotFoundException")
	// The documented quota of 1,000 builds per Region, counted in the write.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 4 UNION ALL SELECT i+1 FROM n WHERE i<1000)
		INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation)
		SELECT 'gamelift','us-east-1','build','','build-x'||i,'','arn:aws:gamelift:us-east-1:000000000000:build/build-x'||i,'{"Status":"READY"}','{}',100000+i,1 FROM n`); err != nil {
		t.Fatal(err)
	}
	expect(t, h.gl("CreateBuild", glBuildInput(nil)), 400, "InvalidRequestException")
	if h.count("SELECT count(*) FROM aws_catalog_resources WHERE kind='build' AND region='us-east-1'") != 1000 {
		t.Fatal("the build quota was exceeded")
	}
	h.build("ap-northeast-1")
	// The default page is 100 and every build is reachable through NextToken.
	seen, token := 0, ""
	for pages := 0; ; pages++ {
		input := map[string]any{}
		if token != "" {
			input["NextToken"] = token
		}
		page := h.gl("ListBuilds", input)
		expect(t, page, 200, "")
		seen += len(page.body["Builds"].([]any))
		if len(page.body["Builds"].([]any)) > 100 || pages > 20 {
			t.Fatal("page too large or endless")
		}
		token, _ = page.body["NextToken"].(string)
		if token == "" {
			break
		}
	}
	if seen != 1000 {
		t.Fatalf("listed %d of 1000 builds", seen)
	}
}

func TestGameLiftAnywhereFleetAndComputeLifecycle(t *testing.T) {
	h := newGLHarness(t)
	h.location("us-east-1", "custom-home")
	h.location("us-east-1", "custom-lab")
	fleet := h.fleet("us-east-1", "custom-home", "custom-lab")
	id, arn := fleet["FleetId"].(string), fleet["FleetArn"].(string)
	if !strings.HasPrefix(id, "fleet-") || arn != "arn:aws:gamelift:us-east-1:000000000000:fleet/"+id || fleet["Status"] != "ACTIVE" ||
		fleet["ComputeType"] != "ANYWHERE" || fleet["NewGameSessionProtectionPolicy"] != "NoProtection" ||
		fleet["CertificateConfiguration"].(map[string]any)["CertificateType"] != "DISABLED" || fleet["AnywhereConfiguration"].(map[string]any)["Cost"] != "0.5" {
		t.Fatalf("fleet %v", fleet)
	}
	if _, leaked := fleet["Locations"]; leaked {
		t.Fatal("internal location list leaked onto the wire")
	}
	glEpoch(t, fleet["CreationTime"], h.now)
	attributes := h.gl("DescribeFleetAttributes", map[string]any{"FleetIds": []any{arn, "fleet-00000000-0000-4000-8000-000000000000", "arn:aws:gamelift:ap-northeast-1:000000000000:fleet/" + id}})
	expect(t, attributes, 200, "")
	if list := attributes.body["FleetAttributes"].([]any); len(list) != 1 || list[0].(map[string]any)["FleetId"] != id {
		t.Fatal(attributes.raw)
	}
	all := h.gl("DescribeFleetAttributes", nil)
	if len(all.body["FleetAttributes"].([]any)) != 1 {
		t.Fatal(all.raw)
	}
	ids := h.gl("ListFleets", nil)
	if list := ids.body["FleetIds"].([]any); len(list) != 1 || list[0] != id {
		t.Fatal(ids.raw)
	}
	if byBuild := h.gl("ListFleets", map[string]any{"BuildId": "build-1"}); len(byBuild.body["FleetIds"].([]any)) != 0 {
		t.Fatal(byBuild.raw)
	}
	if byScript := h.gl("ListFleets", map[string]any{"ScriptId": "script-1"}); len(byScript.body["FleetIds"].([]any)) != 0 {
		t.Fatal(byScript.raw)
	}
	locations := h.gl("DescribeFleetLocationAttributes", map[string]any{"FleetId": id})
	expect(t, locations, 200, "")
	if list := locations.body["LocationAttributes"].([]any); len(list) != 2 || list[1].(map[string]any)["LocationState"].(map[string]any)["Location"] != "custom-lab" {
		t.Fatal(locations.raw)
	}
	one := h.gl("DescribeFleetLocationAttributes", map[string]any{"FleetId": id, "Limit": 1, "Locations": []any{"custom-lab", "custom-home"}})
	token, _ := one.body["NextToken"].(string)
	if len(one.body["LocationAttributes"].([]any)) != 1 || token == "" {
		t.Fatal(one.raw)
	}
	rest := h.gl("DescribeFleetLocationAttributes", map[string]any{"FleetId": id, "Limit": 1, "Locations": []any{"custom-home", "custom-lab"}, "NextToken": token})
	if list := rest.body["LocationAttributes"].([]any); len(list) != 1 || list[0].(map[string]any)["LocationState"].(map[string]any)["Location"] != "custom-lab" {
		t.Fatal(rest.raw)
	}
	expect(t, h.gl("DescribeFleetLocationAttributes", map[string]any{"FleetId": id, "Locations": []any{"custom-lab"}, "NextToken": token}), 400, "InvalidRequestException")
	update := h.gl("UpdateFleetAttributes", map[string]any{"FleetId": arn, "Name": "renamed", "Description": "lab", "NewGameSessionProtectionPolicy": "FullProtection",
		"ResourceCreationLimitPolicy": map[string]any{"NewGameSessionsPerCreator": 3, "PolicyPeriodInMinutes": 15}, "MetricGroups": []any{"arena"},
		"AnywhereConfiguration": map[string]any{"Cost": "1.25"}})
	expect(t, update, 200, "")
	if update.body["FleetId"] != id || update.body["FleetArn"] != arn {
		t.Fatal(update.raw)
	}
	described := h.gl("DescribeFleetAttributes", map[string]any{"FleetIds": []any{id}}).body["FleetAttributes"].([]any)[0].(map[string]any)
	if described["Name"] != "renamed" || described["Description"] != "lab" || described["NewGameSessionProtectionPolicy"] != "FullProtection" ||
		described["ResourceCreationLimitPolicy"].(map[string]any)["PolicyPeriodInMinutes"] != json.Number("15") ||
		described["MetricGroups"].([]any)[0] != "arena" || described["AnywhereConfiguration"].(map[string]any)["Cost"] != "1.25" {
		t.Fatalf("updated fleet %v", described)
	}

	register := func(name, location string, extra map[string]any) reply {
		input := map[string]any{"FleetId": id, "ComputeName": name, "IpAddress": "10.0.0.5", "Location": location}
		for k, v := range extra {
			input[k] = v
		}
		return h.gl("RegisterCompute", input)
	}
	h.now = h.now.Add(time.Second)
	compute := register("box-1", "custom-home", map[string]any{"DnsName": "box1.example.test", "CertificatePath": "/certs/box.pem"})
	expect(t, compute, 200, "")
	c := compute.body["Compute"].(map[string]any)
	if c["ComputeArn"] != "arn:aws:gamelift:us-east-1:000000000000:compute/box-1" || c["ComputeStatus"] != "Active" || c["FleetArn"] != arn ||
		c["DnsName"] != "box1.example.test" || c["Location"] != "custom-home" || c["IpAddress"] != "10.0.0.5" {
		t.Fatalf("compute %v", c)
	}
	if _, ok := c["GameLiftServiceSdkEndpoint"]; ok {
		t.Fatal("the simulator serves no server SDK endpoint")
	}
	glEpoch(t, c["CreationTime"], h.now)
	expect(t, register("box-1", "custom-lab", nil), 400, "ConflictException")
	expect(t, register("box-2", "custom-elsewhere", nil), 400, "InvalidRequestException")
	expect(t, h.gl("RegisterCompute", map[string]any{"FleetId": id, "ComputeName": "box-2", "Location": "custom-lab"}), 400, "InvalidRequestException")
	expect(t, h.gl("RegisterCompute", map[string]any{"FleetId": id, "ComputeName": "box-2", "IpAddress": "10.0.0.6"}), 400, "InvalidRequestException")
	expect(t, register("box\x00", "custom-lab", nil), 400, "InvalidRequestException")
	expect(t, register("box-2", "custom-lab", map[string]any{"CertificatePath": "/a\tb"}), 400, "InvalidRequestException")
	expect(t, register("box-2", "custom-lab", nil), 200, "")
	expect(t, register("box-3", "custom-lab", nil), 200, "")
	for _, name := range []string{"box-1", "arn:aws:gamelift:us-east-1:000000000000:compute/box-1"} {
		got := h.gl("DescribeCompute", map[string]any{"FleetId": id, "ComputeName": name})
		expect(t, got, 200, "")
		if got.body["Compute"].(map[string]any)["ComputeName"] != "box-1" {
			t.Fatal(got.raw)
		}
	}
	expect(t, h.gl("DescribeCompute", map[string]any{"FleetId": id, "ComputeName": "arn:aws:gamelift:ap-northeast-1:000000000000:compute/box-1"}), 400, "NotFoundException")
	expect(t, h.gl("DescribeCompute", map[string]any{"FleetId": id, "ComputeName": "box-9"}), 400, "NotFoundException")
	lab := h.gl("ListCompute", map[string]any{"FleetId": id, "Location": "custom-lab"})
	if list := lab.body["ComputeList"].([]any); len(list) != 2 || list[0].(map[string]any)["ComputeName"] != "box-2" {
		t.Fatal(lab.raw)
	}
	page := h.gl("ListCompute", map[string]any{"FleetId": id, "Limit": 2})
	token, _ = page.body["NextToken"].(string)
	if len(page.body["ComputeList"].([]any)) != 2 || token == "" {
		t.Fatal(page.raw)
	}
	last := h.gl("ListCompute", map[string]any{"FleetId": id, "Limit": 2, "NextToken": token})
	if list := last.body["ComputeList"].([]any); len(list) != 1 || list[0].(map[string]any)["ComputeName"] != "box-3" || last.body["NextToken"] != nil {
		t.Fatal(last.raw)
	}
	expect(t, h.gl("ListCompute", map[string]any{"FleetId": id, "Location": "custom-home", "NextToken": token}), 400, "InvalidRequestException")
	expect(t, h.gl("ListCompute", map[string]any{"FleetId": id, "ComputeStatus": "ACTIVE"}), 400, "InvalidRequestException")
	expect(t, h.gl("ListCompute", map[string]any{"FleetId": id, "ContainerGroupDefinitionName": "group"}), 400, "InvalidRequestException")
	expect(t, h.gl("ListCompute", map[string]any{"FleetId": "fleet-00000000-0000-4000-8000-000000000000"}), 400, "InvalidRequestException")

	// A location used by a fleet cannot be deleted; an unused one can.
	h.location("us-east-1", "custom-spare")
	expect(t, h.gl("DeleteLocation", map[string]any{"LocationName": "custom-home"}), 400, "InvalidRequestException")
	expect(t, h.gl("DeleteLocation", map[string]any{"LocationName": "custom-spare"}), 200, "")

	expect(t, h.gl("DeregisterCompute", map[string]any{"FleetId": id, "ComputeName": "box-3"}), 200, "")
	expect(t, h.gl("DeregisterCompute", map[string]any{"FleetId": id, "ComputeName": "box-3"}), 400, "NotFoundException")
	expect(t, h.gl("TagResource", map[string]any{"ResourceARN": arn, "Tags": []any{map[string]any{"Key": "env", "Value": "lab"}}}), 200, "")
	expect(t, h.gl("TagResource", map[string]any{"ResourceARN": c["ComputeArn"], "Tags": []any{map[string]any{"Key": "env", "Value": "lab"}}}), 400, "NotFoundException")
	if h.computes() != 2 {
		t.Fatal(h.computes())
	}
	expect(t, h.gl("DeleteFleet", map[string]any{"FleetId": arn}), 200, "")
	if h.computes() != 0 || h.count("SELECT count(*) FROM aws_catalog_resources WHERE kind='fleet'") != 0 {
		t.Fatal("deleting the fleet left computes or the fleet")
	}
	expect(t, h.gl("DeleteFleet", map[string]any{"FleetId": id}), 400, "NotFoundException")
	expect(t, h.gl("RegisterCompute", map[string]any{"FleetId": id, "ComputeName": "box-4", "IpAddress": "10.0.0.7", "Location": "custom-home"}), 400, "InvalidRequestException")
	expect(t, h.gl("DescribeFleetLocationAttributes", map[string]any{"FleetId": id}), 400, "NotFoundException")
	expect(t, h.gl("UpdateFleetAttributes", map[string]any{"FleetId": id, "Name": "x"}), 400, "NotFoundException")
	expect(t, h.gl("DeleteLocation", map[string]any{"LocationName": "custom-home"}), 200, "")
}

func TestGameLiftCreateFleetRefusesWhatItCannotHost(t *testing.T) {
	h := newGLHarness(t)
	h.location("us-east-1", "custom-home")
	base := func(extra map[string]any) map[string]any {
		input := map[string]any{"Name": "f", "ComputeType": "ANYWHERE", "Locations": []any{map[string]any{"Location": "custom-home"}}}
		for k, v := range extra {
			if v == nil {
				delete(input, k)
			} else {
				input[k] = v
			}
		}
		return input
	}
	var eleven []any
	for i := 0; i < 11; i++ {
		eleven = append(eleven, map[string]any{"Location": fmt.Sprintf("custom-l%d", i)})
	}
	cases := map[string]struct {
		input map[string]any
		code  string
	}{
		"default EC2":           {base(map[string]any{"ComputeType": nil}), "InvalidRequestException"},
		"EC2":                   {base(map[string]any{"ComputeType": "EC2"}), "InvalidRequestException"},
		"build":                 {base(map[string]any{"BuildId": "build-1"}), "InvalidRequestException"},
		"instance type":         {base(map[string]any{"EC2InstanceType": "c5.large"}), "InvalidRequestException"},
		"runtime":               {base(map[string]any{"RuntimeConfiguration": map[string]any{}}), "InvalidRequestException"},
		"fleet type":            {base(map[string]any{"FleetType": "SPOT"}), "InvalidRequestException"},
		"instance role":         {base(map[string]any{"InstanceRoleArn": glRole}), "InvalidRequestException"},
		"peer vpc":              {base(map[string]any{"PeerVpcId": "vpc-1"}), "InvalidRequestException"},
		"certificate":           {base(map[string]any{"CertificateConfiguration": map[string]any{"CertificateType": "GENERATED"}}), "InvalidRequestException"},
		"no locations":          {base(map[string]any{"Locations": nil}), "InvalidRequestException"},
		"region location":       {base(map[string]any{"Locations": []any{map[string]any{"Location": "us-east-1"}}}), "InvalidRequestException"},
		"duplicate location":    {base(map[string]any{"Locations": []any{map[string]any{"Location": "custom-home"}, map[string]any{"Location": "custom-home"}}}), "InvalidRequestException"},
		"unknown location":      {base(map[string]any{"Locations": []any{map[string]any{"Location": "custom-none"}}}), "NotFoundException"},
		"eleven locations":      {base(map[string]any{"Locations": eleven}), "LimitExceededException"},
		"sessions per creator":  {base(map[string]any{"ResourceCreationLimitPolicy": map[string]any{"NewGameSessionsPerCreator": 11}}), "LimitExceededException"},
		"policy period":         {base(map[string]any{"ResourceCreationLimitPolicy": map[string]any{"PolicyPeriodInMinutes": 61}}), "LimitExceededException"},
		"control in name":       {base(map[string]any{"Name": "f\x00"}), "InvalidRequestException"},
		"control in desc":       {base(map[string]any{"Description": "d\x1b"}), "InvalidRequestException"},
		"bad anywhere cost":     {base(map[string]any{"AnywhereConfiguration": map[string]any{"Cost": "abc"}}), "InvalidRequestException"},
		"denied create":         {base(nil), "AccessDeniedException"},
		"location of other rgn": {base(nil), "NotFoundException"},
	}
	for name, c := range cases {
		region := "us-east-1"
		switch name {
		case "denied create":
			h.policy.deny["gamelift:CreateFleet"] = true
		case "location of other rgn":
			region = "ap-northeast-1"
		}
		r := h.glIn(region, "CreateFleet", c.input)
		delete(h.policy.deny, "gamelift:CreateFleet")
		if r.code() != c.code && !(c.code == "InvalidRequestException" && r.code() == "ValidationException") {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if h.count("SELECT count(*) FROM aws_catalog_resources WHERE kind='fleet'") != 0 {
		t.Fatal("a refused fleet was stored")
	}
	// The limit policy at the documented maximum is accepted.
	expect(t, h.gl("CreateFleet", base(map[string]any{"ResourceCreationLimitPolicy": map[string]any{"NewGameSessionsPerCreator": 10, "PolicyPeriodInMinutes": 60},
		"CertificateConfiguration": map[string]any{"CertificateType": "DISABLED"}, "NewGameSessionProtectionPolicy": "FullProtection"})), 200, "")
	expect(t, h.gl("UpdateFleetAttributes", map[string]any{"FleetId": h.gl("ListFleets", nil).body["FleetIds"].([]any)[0], "ResourceCreationLimitPolicy": map[string]any{"PolicyPeriodInMinutes": 61}}), 400, "LimitExceededException")
	// Thirty Anywhere fleets per Region, counted in the write.
	for i := 1; i < glAnywhereFleetLimit; i++ {
		expect(t, h.gl("CreateFleet", base(nil)), 200, "")
	}
	expect(t, h.gl("CreateFleet", base(nil)), 400, "LimitExceededException")
	if h.count("SELECT count(*) FROM aws_catalog_resources WHERE kind='fleet'") != glAnywhereFleetLimit {
		t.Fatal("the fleet quota was exceeded")
	}
}

func TestGameLiftComputeQuotaAndFleetAuthorization(t *testing.T) {
	h := newGLHarness(t)
	h.location("us-east-1", "custom-home")
	id := h.fleet("us-east-1", "custom-home")["FleetId"].(string)
	arn := "arn:aws:gamelift:us-east-1:000000000000:fleet/" + id
	register := func(name string) reply {
		return h.gl("RegisterCompute", map[string]any{"FleetId": id, "ComputeName": name, "IpAddress": "10.0.0.1", "Location": "custom-home"})
	}
	for _, op := range []string{"RegisterCompute", "DescribeCompute", "ListCompute", "DeregisterCompute", "UpdateFleetAttributes", "DeleteFleet", "DescribeFleetLocationAttributes"} {
		h.policy.deny["gamelift:"+op+" "+arn] = true
		input := map[string]any{"FleetId": id}
		switch op {
		case "RegisterCompute":
			input["ComputeName"], input["IpAddress"], input["Location"] = "c1", "10.0.0.1", "custom-home"
		case "DescribeCompute", "DeregisterCompute":
			input["ComputeName"] = "c1"
		case "UpdateFleetAttributes":
			input["Name"] = "denied"
		}
		r := h.gl(op, input)
		expect(t, r, 403, "AccessDeniedException")
		delete(h.policy.deny, "gamelift:"+op+" "+arn)
	}
	// An explicit deny on a missing fleet answers alike.
	missing := "fleet-00000000-0000-4000-8000-000000000000"
	h.policy.deny["gamelift:DeleteFleet arn:aws:gamelift:us-east-1:000000000000:fleet/"+missing] = true
	expect(t, h.gl("DeleteFleet", map[string]any{"FleetId": missing}), 403, "AccessDeniedException")
	if h.computes() != 0 || h.gl("DescribeFleetAttributes", nil).body["FleetAttributes"].([]any)[0].(map[string]any)["Name"] != "anywhere" {
		t.Fatal("a denied request changed state")
	}
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<99)
		INSERT INTO aws_gamelift_computes(region,fleet_id,name,location,ip,dns,certificate,created_ms) SELECT 'us-east-1',?,'c'||i,'custom-home','10.0.0.1','','',0 FROM n`, id); err != nil {
		t.Fatal(err)
	}
	expect(t, register("c100"), 200, "")
	expect(t, register("c101"), 400, "LimitExceededException")
	if h.computes() != glComputeLimit {
		t.Fatal(h.computes())
	}
	// The quota is per fleet.
	other := h.fleet("us-east-1", "custom-home")["FleetId"].(string)
	expect(t, h.gl("RegisterCompute", map[string]any{"FleetId": other, "ComputeName": "c1", "IpAddress": "10.0.0.1", "Location": "custom-home"}), 200, "")
	// The default page holds 100 computes with no token for the last page.
	page := h.gl("ListCompute", map[string]any{"FleetId": id})
	if len(page.body["ComputeList"].([]any)) != 100 || page.body["NextToken"] != nil {
		t.Fatal(len(page.body["ComputeList"].([]any)))
	}
}

// A write reads its target only inside its transaction, after authorization:
// a resource deleted while the caller is authorized is not found and nothing
// is written.
func TestGameLiftResourceDeletedDuringAuthorizationIsNotFound(t *testing.T) {
	h := newGLHarness(t)
	h.location("us-east-1", "custom-home")
	inputs := map[string]map[string]any{
		"UpdateFleetAttributes": {"Name": "late"},
		"RegisterCompute":       {"ComputeName": "c1", "IpAddress": "10.0.0.1", "Location": "custom-home"},
		"DeleteFleet":           {},
		"UpdateBuild":           {"Name": "late"},
		"DeleteBuild":           {},
	}
	for op, input := range inputs {
		kind, member := "fleet", "FleetId"
		var id string
		if strings.HasSuffix(op, "Build") {
			kind, member, id = "build", "BuildId", h.build("us-east-1")["BuildId"].(string)
		} else {
			id = h.fleet("us-east-1", "custom-home")["FleetId"].(string)
		}
		input[member] = id
		h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
			if action == "gamelift:"+op {
				if _, err := h.db.Exec("DELETE FROM aws_catalog_resources WHERE kind=? AND id=?", kind, id); err != nil {
					return "", err
				}
			}
			return h.policy.authorize(ctx, principal, action, resource)
		}
		r := h.gl(op, input)
		h.engine.cfg.Authorize = h.policy.authorize
		if r.status != 400 || r.code() != "NotFoundException" && r.code() != "InvalidRequestException" {
			t.Fatalf("%s: %s", op, r.raw)
		}
		if h.computes() != 0 || h.count("SELECT count(*) FROM aws_catalog_resources WHERE id=?", id) != 0 {
			t.Fatalf("%s wrote after its target was deleted", op)
		}
	}
}

func TestGameLiftConcurrentWritesNeverFail(t *testing.T) {
	h := newGLHarness(t)
	h.location("us-east-1", "custom-home")
	id := h.fleet("us-east-1", "custom-home")["FleetId"].(string)
	build := h.build("us-east-1")["BuildId"].(string)
	var wg sync.WaitGroup
	statuses := make(chan string, 60)
	for i := 0; i < 20; i++ {
		wg.Add(3)
		go func(i int) {
			defer wg.Done()
			r := h.gl("UpdateFleetAttributes", map[string]any{"FleetId": id, "Name": fmt.Sprintf("n%d", i)})
			statuses <- fmt.Sprint(r.status, r.code())
		}(i)
		go func(i int) {
			defer wg.Done()
			r := h.gl("RegisterCompute", map[string]any{"FleetId": id, "ComputeName": fmt.Sprintf("c%d", i%5), "IpAddress": "10.0.0.1", "Location": "custom-home"})
			statuses <- fmt.Sprint(r.status, r.code())
		}(i)
		go func(i int) {
			defer wg.Done()
			r := h.gl("UpdateBuild", map[string]any{"BuildId": build, "Version": fmt.Sprintf("v%d", i)})
			statuses <- fmt.Sprint(r.status, r.code())
		}(i)
	}
	wg.Wait()
	close(statuses)
	for status := range statuses {
		if status != "200" && status != "400ConflictException" {
			t.Fatalf("concurrent write answered %s", status)
		}
	}
	if h.computes() != 5 {
		t.Fatal(h.computes())
	}
}

func TestGameLiftStateSurvivesRestartAndKeepsEarlierRows(t *testing.T) {
	h := newGLHarness(t)
	// Rows the previous release stored through the generic operations.
	h.location("us-east-1", "custom-home")
	expect(t, h.gl("CreateAlias", map[string]any{"Name": "old", "RoutingStrategy": map[string]any{"Type": "TERMINAL", "Message": "closed"}}), 200, "")
	build := h.build("us-east-1")["BuildId"].(string)
	fleet := h.fleet("us-east-1", "custom-home")["FleetId"].(string)
	expect(t, h.gl("RegisterCompute", map[string]any{"FleetId": fleet, "ComputeName": "c1", "IpAddress": "10.0.0.1", "Location": "custom-home"}), 200, "")
	reopened, err := New(h.db, h.engine.cfg, []*Service{gameLift})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	expect(t, h.gl("DescribeBuild", map[string]any{"BuildId": build}), 200, "")
	expect(t, h.gl("DescribeCompute", map[string]any{"FleetId": fleet, "ComputeName": "c1"}), 200, "")
	if aliases := h.gl("ListAliases", nil); len(aliases.body["Aliases"].([]any)) != 1 {
		t.Fatal(aliases.raw)
	}
	if fleets := h.gl("ListFleets", nil); len(fleets.body["FleetIds"].([]any)) != 1 {
		t.Fatal(fleets.raw)
	}
	// A fresh store holds no GameLift row and no compute after start-up.
	fresh := newGLHarness(t)
	if fresh.catalogRows() != 0 || fresh.computes() != 0 {
		t.Fatal("start-up stored rows")
	}
}

func TestGameLiftFleetListsPageAndAuthorize(t *testing.T) {
	h := newGLHarness(t)
	h.location("us-east-1", "custom-home")
	first := h.fleet("us-east-1", "custom-home")["FleetId"].(string)
	second := h.fleet("us-east-1", "custom-home")["FleetId"].(string)
	for op, member := range map[string]string{"DescribeFleetAttributes": "FleetAttributes", "ListFleets": "FleetIds"} {
		page := h.gl(op, map[string]any{"Limit": 1})
		expect(t, page, 200, "")
		token, _ := page.body["NextToken"].(string)
		if len(page.body[member].([]any)) != 1 || token == "" {
			t.Fatalf("%s: %s", op, page.raw)
		}
		rest := h.gl(op, map[string]any{"Limit": 1, "NextToken": token})
		items := rest.body[member].([]any)
		got := fmt.Sprint(items[0])
		if len(items) != 1 || !strings.Contains(got, second) || rest.body["NextToken"] != nil {
			t.Fatalf("%s second page: %s", op, rest.raw)
		}
		expect(t, h.gl(op, map[string]any{"NextToken": "bogus"}), 400, "InvalidRequestException")
		h.policy.deny["gamelift:"+op] = true
		expect(t, h.gl(op, nil), 403, "AccessDeniedException")
		delete(h.policy.deny, "gamelift:"+op)
	}
	// A build filter is bound into the ListFleets token.
	expect(t, h.gl("ListFleets", map[string]any{"BuildId": "build-1", "NextToken": h.gl("ListFleets", map[string]any{"Limit": 1}).body["NextToken"]}), 400, "InvalidRequestException")
	expect(t, h.gl("ListCompute", map[string]any{"FleetId": first, "NextToken": "bogus"}), 400, "InvalidRequestException")
	expect(t, h.gl("DescribeFleetLocationAttributes", map[string]any{"FleetId": first, "NextToken": "bogus"}), 400, "InvalidRequestException")
	// Deregistering from a missing fleet, or by an ARN of another Region, finds nothing.
	expect(t, h.gl("DeregisterCompute", map[string]any{"FleetId": "fleet-00000000-0000-4000-8000-000000000000", "ComputeName": "c1"}), 400, "NotFoundException")
	expect(t, h.gl("RegisterCompute", map[string]any{"FleetId": first, "ComputeName": "c1", "IpAddress": "10.0.0.1", "Location": "custom-home"}), 200, "")
	expect(t, h.gl("DeregisterCompute", map[string]any{"FleetId": first, "ComputeName": "arn:aws:gamelift:ap-northeast-1:000000000000:compute/c1"}), 400, "NotFoundException")
	expect(t, h.gl("DeregisterCompute", map[string]any{"FleetId": first, "ComputeName": "arn:aws:gamelift:us-east-1:000000000000:compute/c1"}), 200, "")
	if h.computes() != 0 {
		t.Fatal(h.computes())
	}
	// Fifty tags fit on a new fleet or build; fifty-one fail with nothing stored.
	tags := func(n int) []any {
		var list []any
		for i := 0; i < n; i++ {
			list = append(list, map[string]any{"Key": fmt.Sprintf("k%d", i), "Value": "v"})
		}
		return list
	}
	before := h.catalogRows()
	expect(t, h.gl("CreateFleet", map[string]any{"Name": "t", "ComputeType": "ANYWHERE", "Locations": []any{map[string]any{"Location": "custom-home"}}, "Tags": tags(51)}), 400, "TaggingFailedException")
	expect(t, h.gl("CreateBuild", glBuildInput(map[string]any{"Tags": tags(51)})), 400, "TaggingFailedException")
	if h.catalogRows() != before || len(h.objects) != 0 {
		t.Fatal("an over-tagged create stored a resource")
	}
	expect(t, h.gl("CreateBuild", glBuildInput(map[string]any{"Tags": tags(50)})), 200, "")
}

// The service authorization reference lists gamelift:TagResource as a
// dependent action of CreateBuild and CreateFleet: a tagged create needs it.
func TestGameLiftTaggedCreatesNeedTagResource(t *testing.T) {
	h := newGLHarness(t)
	h.location("us-east-1", "custom-home")
	tags := []any{map[string]any{"Key": "team", "Value": "red"}}
	fleet := func(extra map[string]any) map[string]any {
		input := map[string]any{"Name": "f", "ComputeType": "ANYWHERE", "Locations": []any{map[string]any{"Location": "custom-home"}}}
		for k, v := range extra {
			input[k] = v
		}
		return input
	}
	creates := map[string]func(map[string]any) reply{
		"CreateBuild": func(extra map[string]any) reply { return h.gl("CreateBuild", glBuildInput(extra)) },
		"CreateFleet": func(extra map[string]any) reply { return h.gl("CreateFleet", fleet(extra)) },
	}
	for name, create := range creates {
		// Explicit deny.
		h.policy.deny["gamelift:TagResource"] = true
		expect(t, create(map[string]any{"Tags": tags}), 403, "AccessDeniedException")
		// An untagged create asks for no tagging permission.
		expect(t, create(nil), 200, "")
		delete(h.policy.deny, "gamelift:TagResource")
		// Implicit deny.
		h.engine.cfg.Authorize = func(ctx context.Context, principal, action, resource string) (string, error) {
			if action == "gamelift:TagResource" {
				return "implicitDeny", nil
			}
			return h.policy.authorize(ctx, principal, action, resource)
		}
		expect(t, create(map[string]any{"Tags": tags}), 403, "AccessDeniedException")
		h.engine.cfg.Authorize = h.policy.authorize
		// Reserved keys are refused in any letter case.
		expect(t, create(map[string]any{"Tags": []any{map[string]any{"Key": "AWS:team", "Value": "red"}}}), 400, "TaggingFailedException")
		// Allowed: the tag permission is checked on the new resource's ARN.
		h.policy.calls = nil
		created := create(map[string]any{"Tags": tags})
		expect(t, created, 200, "")
		arn := ""
		if name == "CreateBuild" {
			arn = created.body["Build"].(map[string]any)["BuildArn"].(string)
		} else {
			arn = created.body["FleetAttributes"].(map[string]any)["FleetArn"].(string)
		}
		if !strings.Contains(strings.Join(h.policy.calls, "\n"), "gamelift:TagResource "+arn) {
			t.Fatalf("%s: %v", name, h.policy.calls)
		}
		if tagged := h.gl("ListTagsForResource", map[string]any{"ResourceARN": arn}); len(tagged.body["Tags"].([]any)) != 1 {
			t.Fatal(tagged.raw)
		}
	}
	// Denied and refused creates stored nothing: one untagged and one tagged of each.
	if h.count("SELECT count(*) FROM aws_catalog_resources WHERE kind IN ('build','fleet')") != 4 {
		t.Fatal(h.count("SELECT count(*) FROM aws_catalog_resources WHERE kind IN ('build','fleet')"))
	}
	if h.count("SELECT count(*) FROM aws_catalog_resources WHERE kind IN ('build','fleet') AND tags!='{}'") != 2 {
		t.Fatal("a denied create stored tags")
	}
	// Control characters are refused on update too.
	id := h.gl("ListFleets", nil).body["FleetIds"].([]any)[0].(string)
	for _, member := range []string{"Name", "Description"} {
		expect(t, h.gl("UpdateFleetAttributes", map[string]any{"FleetId": id, member: "x\x00"}), 400, "InvalidRequestException")
	}
	if h.gl("DescribeFleetAttributes", map[string]any{"FleetIds": []any{id}}).body["FleetAttributes"].([]any)[0].(map[string]any)["Name"] != "f" {
		t.Fatal("a refused update changed the fleet")
	}
}

func TestGameLiftUnboundOperationsAnswer501(t *testing.T) {
	h := newGLHarness(t)
	for _, op := range []string{"StartGameSessionPlacement", "StartMatchmaking", "AcceptMatch", "GetGameSessionLogUrl",
		"RequestUploadCredentials", "GetComputeAuthToken", "CreateScript", "CreateContainerFleet", "DescribeFleetCapacity", "UpdateFleetCapacity"} {
		expect(t, h.gl(op, map[string]any{}), 501, "UnknownOperationException")
	}
	expect(t, h.gl("ProcessReady", map[string]any{}), 400, "UnknownOperationException")
}
