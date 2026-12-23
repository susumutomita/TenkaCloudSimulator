package catalog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// appStreamHarness opens a file-backed store so a test can close and reopen it.
func appStreamHarness(t *testing.T, path string) (*harness, func()) {
	t.Helper()
	store, err := core.New(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, db: store.Database(), policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 12, 13, 9, 30, 15, 123_000_000, time.UTC)}
	engine, err := New(store.Database(), Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{appStream})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	closed := false
	closeStore := func() {
		if !closed {
			closed = true
			_ = store.Close()
		}
	}
	t.Cleanup(closeStore)
	return h, closeStore
}

func (h *harness) as(op string, input any) reply {
	h.t.Helper()
	return h.json1("appstream", op, input)
}

func (h *harness) asOK(op string, input any) map[string]any {
	h.t.Helper()
	r := h.as(op, input)
	if r.status != 200 {
		h.t.Fatalf("%s: %d %s", op, r.status, r.raw)
	}
	return r.body
}

func elasticFleet(name string) map[string]any {
	return map[string]any{"Name": name, "FleetType": "ELASTIC", "InstanceType": "stream.standard.small", "Platform": "AMAZON_LINUX2",
		"MaxConcurrentSessions": 5, "VpcConfig": map[string]any{"SubnetIds": []any{"subnet-0a", "subnet-0b"}, "SecurityGroupIds": []any{"sg-01"}}}
}

func with(base map[string]any, changes ...any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i+1 < len(changes); i += 2 {
		if changes[i+1] == nil {
			delete(out, changes[i].(string))
		} else {
			out[changes[i].(string)] = changes[i+1]
		}
	}
	return out
}

func appStreamSnapshot(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out strings.Builder
	for _, query := range []string{
		"SELECT arn||document||tags||generation FROM aws_catalog_resources ORDER BY arn",
		"SELECT fleet||stack FROM aws_appstream_fleet_stacks ORDER BY fleet,stack",
		"SELECT region||name||coalesce(first,'')||enabled||created FROM aws_appstream_users ORDER BY seq",
		"SELECT user||stack FROM aws_appstream_user_stacks ORDER BY user,stack",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out.WriteString(s + "\n")
		}
		rows.Close()
	}
	return out.String()
}

func TestAppStreamElasticFleetLifecycle(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	role := "arn:aws:iam::000000000000:role/fleet"
	created := h.as("CreateFleet", with(elasticFleet("kiosk"), "IamRoleArn", role, "Tags", map[string]any{"team": "a"}, "DisplayName", "Kiosk"))
	expect(t, created, 200, "")
	fleet := created.body["Fleet"].(map[string]any)
	if fleet["Arn"] != "arn:aws:appstream:us-east-1:000000000000:fleet/kiosk" || fleet["State"] != "STOPPED" || fleet["StreamView"] != "APP" ||
		fleet["IdleDisconnectTimeoutInSeconds"] != json.Number("0") || fleet["FleetType"] != "ELASTIC" || fleet["MaxConcurrentSessions"] != json.Number("5") ||
		fmt.Sprint(fleet["ComputeCapacityStatus"]) != "map[Available:0 Desired:0 InUse:0 Running:0]" {
		t.Fatalf("fleet %s", created.raw)
	}
	// rest of the JSON protocol: CreatedTime is epoch seconds with milliseconds.
	if fleet["CreatedTime"] != json.Number("1797154215.123") {
		t.Fatalf("created %v", fleet["CreatedTime"])
	}
	if tags := h.asOK("ListTagsForResource", map[string]any{"ResourceArn": fleet["Arn"]}); fmt.Sprint(tags["Tags"]) != "map[team:a]" {
		t.Fatal(tags)
	}
	listed := h.asOK("DescribeFleets", map[string]any{"Names": []any{"kiosk"}})["Fleets"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["DisplayName"] != "Kiosk" {
		t.Fatal(listed)
	}
	expect(t, h.as("CreateFleet", elasticFleet("kiosk")), 400, "ResourceAlreadyExistsException")

	updated := h.asOK("UpdateFleet", map[string]any{"Name": "kiosk", "MaxConcurrentSessions": 8, "Description": "front desk",
		"AttributesToDelete": []any{"IAM_ROLE_ARN", "VPC_CONFIGURATION_SECURITY_GROUP_IDS"}})["Fleet"].(map[string]any)
	if updated["MaxConcurrentSessions"] != json.Number("8") || updated["Description"] != "front desk" || updated["IamRoleArn"] != nil ||
		fmt.Sprint(updated["VpcConfig"]) != "map[SubnetIds:[subnet-0a subnet-0b]]" || updated["State"] != "STOPPED" || updated["CreatedTime"] != fleet["CreatedTime"] {
		t.Fatalf("update %v", updated)
	}
	if got := h.asOK("DescribeFleets", map[string]any{"Names": []any{"kiosk"}})["Fleets"].([]any)[0].(map[string]any); got["MaxConcurrentSessions"] != json.Number("8") {
		t.Fatal(got)
	}
	// The quota follows the instance type: 8 sessions do not fit a large instance.
	expect(t, h.as("UpdateFleet", map[string]any{"Name": "kiosk", "InstanceType": "stream.standard.large"}), 400, "LimitExceededException")
	h.asOK("UpdateFleet", map[string]any{"Name": "kiosk", "InstanceType": "stream.standard.large", "MaxConcurrentSessions": 5})
	expect(t, h.as("UpdateFleet", map[string]any{"Name": "absent"}), 400, "ResourceNotFoundException")
	h.asOK("DeleteFleet", map[string]any{"Name": "kiosk"})
	expect(t, h.as("DeleteFleet", map[string]any{"Name": "kiosk"}), 400, "ResourceNotFoundException")
	if n := len(h.asOK("DescribeFleets", map[string]any{})["Fleets"].([]any)); n != 0 {
		t.Fatal(n)
	}
}

func TestAppStreamFleetRefusalsChangeNothing(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	h.asOK("CreateFleet", elasticFleet("kiosk"))
	before := appStreamSnapshot(t, h.db)
	base := elasticFleet("other")
	for name, c := range map[string]struct {
		input map[string]any
		code  string
	}{
		"always on":         {with(base, "FleetType", "ALWAYS_ON", "MaxConcurrentSessions", nil, "VpcConfig", nil, "ComputeCapacity", map[string]any{"DesiredInstances": 1}), "InvalidParameterCombinationException"},
		"no type":           {with(base, "FleetType", nil), "InvalidParameterCombinationException"},
		"image":             {with(base, "ImageName", "AppStream-WinServer2019"), "ResourceNotFoundException"},
		"image arn":         {with(base, "ImageArn", "arn:aws:appstream:us-east-1::image/base"), "ResourceNotFoundException"},
		"capacity":          {with(base, "ComputeCapacity", map[string]any{"DesiredInstances": 1}), "InvalidParameterCombinationException"},
		"domain join":       {with(base, "DomainJoinInfo", map[string]any{"DirectoryName": "corp.example.com"}), "InvalidParameterCombinationException"},
		"compute instance":  {with(base, "InstanceType", "stream.compute.large"), "InvalidParameterCombinationException"},
		"windows platform":  {with(base, "Platform", "WINDOWS"), "InvalidParameterCombinationException"},
		"no platform":       {with(base, "Platform", nil), "InvalidParameterCombinationException"},
		"no sessions":       {with(base, "MaxConcurrentSessions", nil), "InvalidParameterCombinationException"},
		"zero sessions":     {with(base, "MaxConcurrentSessions", 0), "InvalidParameterCombinationException"},
		"small quota":       {with(base, "MaxConcurrentSessions", 11), "LimitExceededException"},
		"2xlarge quota":     {with(base, "InstanceType", "stream.standard.2xlarge", "MaxConcurrentSessions", 3), "LimitExceededException"},
		"no vpc":            {with(base, "VpcConfig", nil), "InvalidParameterCombinationException"},
		"one subnet":        {with(base, "VpcConfig", map[string]any{"SubnetIds": []any{"subnet-0a"}}), "InvalidParameterCombinationException"},
		"same subnet twice": {with(base, "VpcConfig", map[string]any{"SubnetIds": []any{"subnet-0a", "subnet-0a"}}), "InvalidParameterCombinationException"},
		"short duration":    {with(base, "MaxUserDurationInSeconds", 599), "InvalidParameterCombinationException"},
		"long duration":     {with(base, "MaxUserDurationInSeconds", 432001), "InvalidParameterCombinationException"},
		"short disconnect":  {with(base, "DisconnectTimeoutInSeconds", 59), "InvalidParameterCombinationException"},
		"long disconnect":   {with(base, "DisconnectTimeoutInSeconds", 36001), "InvalidParameterCombinationException"},
		"idle 59":           {with(base, "IdleDisconnectTimeoutInSeconds", 59), "InvalidParameterCombinationException"},
		"idle 36001":        {with(base, "IdleDisconnectTimeoutInSeconds", 36001), "InvalidParameterCombinationException"},
		"small volume":      {with(base, "RootVolumeConfig", map[string]any{"VolumeSizeInGb": 199}), "InvalidParameterCombinationException"},
		"large volume":      {with(base, "RootVolumeConfig", map[string]any{"VolumeSizeInGb": 501}), "InvalidParameterCombinationException"},
		"aws tag":           {with(base, "Tags", map[string]any{"aws:owner": "x"}), "InvalidParameterCombinationException"},
		"tag symbol":        {with(base, "Tags", map[string]any{"k@x#": "x"}), "InvalidParameterCombinationException"},
		"nul description":   {with(base, "Description", "a\u0000b"), "InvalidParameterCombinationException"},
		"control tag key":   {with(base, "Tags", map[string]any{"k\u0001": "x"}), "InvalidParameterCombinationException"},
		"nul subnet":        {with(base, "VpcConfig", map[string]any{"SubnetIds": []any{"subnet-0a", "subnet\u0000"}}), "InvalidParameterCombinationException"},
	} {
		if r := h.as("CreateFleet", c.input); r.status != 400 || r.code() != c.code {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	for name, input := range map[string]map[string]any{
		"no name":         {"Description": "x"},
		"delete vpc":      {"Name": "kiosk", "DeleteVpcConfig": true},
		"delete vpc attr": {"Name": "kiosk", "AttributesToDelete": []any{"VPC_CONFIGURATION"}},
		"image":           {"Name": "kiosk", "ImageName": "base"},
		"platform":        {"Name": "kiosk", "Platform": "WINDOWS_SERVER_2022"},
		"capacity":        {"Name": "kiosk", "ComputeCapacity": map[string]any{"DesiredInstances": 1}},
		"sessions":        {"Name": "kiosk", "MaxConcurrentSessions": 11},
		"one subnet":      {"Name": "kiosk", "VpcConfig": map[string]any{"SubnetIds": []any{"subnet-0c"}}},
		"control":         {"Name": "kiosk", "DisplayName": "a\u0001"},
	} {
		if r := h.as("UpdateFleet", input); r.status != 400 {
			t.Errorf("update %s: %d %s", name, r.status, r.raw)
		}
	}
	// "only applies to multi-session fleets" is accepted and echoed, not refused.
	h.asOK("UpdateFleet", map[string]any{"Name": "kiosk", "MaxSessionsPerInstance": 2})
	h.asOK("UpdateFleet", map[string]any{"Name": "kiosk", "AttributesToDelete": []any{"MAX_SESSIONS_PER_INSTANCE"}})
	if after := appStreamSnapshot(t, h.db); strings.Count(after, "\n") != strings.Count(before, "\n") {
		t.Fatalf("refusals added state\n%s\n%s", before, after)
	}
	// Ten fleets per Region, the documented quota.
	for i := range 9 {
		h.asOK("CreateFleet", elasticFleet(fmt.Sprint("f", i)))
	}
	expect(t, h.as("CreateFleet", elasticFleet("eleventh")), 400, "LimitExceededException")
	h.asOK("DeleteFleet", map[string]any{"Name": "f0"})
	h.asOK("CreateFleet", elasticFleet("eleventh"))
}

func TestAppStreamFleetPassRoleAndTagOnCreate(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	role := "arn:aws:iam::000000000000:role/fleet"
	fleetARN := "arn:aws:appstream:us-east-1:000000000000:fleet/"
	for _, deny := range []string{"iam:PassRole", "iam:PassRole " + role, "appstream:CreateFleet", "appstream:TagResource", "appstream:TagResource " + fleetARN + "tagged"} {
		h.policy.deny = map[string]bool{deny: true}
		before := appStreamSnapshot(t, h.db)
		expect(t, h.as("CreateFleet", with(elasticFleet("tagged"), "IamRoleArn", role, "Tags", map[string]any{"team": "a"})), 403, "AccessDeniedException")
		if appStreamSnapshot(t, h.db) != before {
			t.Fatalf("denied by %s changed state", deny)
		}
	}
	// Without tags or a role, neither dependent action is evaluated.
	h.policy.deny = map[string]bool{"iam:PassRole": true, "appstream:TagResource": true}
	h.policy.calls = nil
	h.asOK("CreateFleet", elasticFleet("plain"))
	if strings.Join(h.policy.calls, ",") != "simulator-admin appstream:CreateFleet "+fleetARN+"plain" {
		t.Fatal(h.policy.calls)
	}
	h.policy.deny = map[string]bool{}
	h.policy.calls = nil
	h.asOK("CreateFleet", with(elasticFleet("tagged"), "IamRoleArn", role, "Tags", map[string]any{"team": "a"}))
	if want := []string{"iam:PassRole " + role, "appstream:CreateFleet " + fleetARN + "tagged", "appstream:TagResource " + fleetARN + "tagged"}; len(h.policy.calls) != 3 ||
		!strings.HasSuffix(h.policy.calls[0], want[0]) || !strings.HasSuffix(h.policy.calls[1], want[1]) || !strings.HasSuffix(h.policy.calls[2], want[2]) {
		t.Fatal(h.policy.calls)
	}
	// UpdateFleet checks PassRole on a new role, after UpdateFleet itself.
	for _, deny := range []string{"iam:PassRole " + role + "2", "appstream:UpdateFleet " + fleetARN + "plain"} {
		h.policy.deny = map[string]bool{deny: true}
		before := appStreamSnapshot(t, h.db)
		expect(t, h.as("UpdateFleet", map[string]any{"Name": "plain", "IamRoleArn": role + "2"}), 403, "AccessDeniedException")
		if appStreamSnapshot(t, h.db) != before {
			t.Fatalf("denied update by %s changed state", deny)
		}
	}
	h.policy.deny = map[string]bool{"iam:PassRole": true}
	h.asOK("UpdateFleet", map[string]any{"Name": "plain", "Description": "no role"})
	h.policy.deny = map[string]bool{}
	if got := h.asOK("UpdateFleet", map[string]any{"Name": "plain", "IamRoleArn": role + "2"})["Fleet"].(map[string]any); got["IamRoleArn"] != role+"2" {
		t.Fatal(got)
	}
	// Tagged creates of stacks, app blocks and applications need TagResource too.
	h.policy.deny = map[string]bool{"appstream:TagResource": true}
	expect(t, h.as("CreateStack", map[string]any{"Name": "s", "Tags": map[string]any{"a": "b"}}), 403, "AccessDeniedException")
	h.asOK("CreateStack", map[string]any{"Name": "s"})
	h.policy.deny = map[string]bool{}
	expect(t, h.as("CreateStack", map[string]any{"Name": "t", "Tags": map[string]any{"aws:x": "b"}}), 400, "InvalidParameterCombinationException")
	expect(t, h.as("TagResource", map[string]any{"ResourceArn": fleetARN + "plain", "Tags": map[string]any{"has space%": "b"}}), 400, "ValidationException")
	h.asOK("TagResource", map[string]any{"ResourceArn": fleetARN + "plain", "Tags": map[string]any{"has space": "b"}})
	expect(t, h.as("CreateAppBlock", map[string]any{"Name": "blk", "SourceS3Location": map[string]any{"S3Bucket": "bucket", "S3Key": "a.vhdx"},
		"SetupScriptDetails": map[string]any{"ScriptS3Location": map[string]any{"S3Bucket": "bucket", "S3Key": "s.ps1"}, "ExecutablePath": "x", "TimeoutInSeconds": 60},
		"Tags":               map[string]any{"aws:x": "y"}}), 400, "")
	// A supplied StreamView is kept; the documented default fills only an omitted one.
	if got := h.asOK("CreateFleet", with(elasticFleet("desk"), "StreamView", "DESKTOP"))["Fleet"].(map[string]any); got["StreamView"] != "DESKTOP" {
		t.Fatal(got)
	}
}

func TestAppStreamFleetStackAssociations(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	h.asOK("CreateFleet", elasticFleet("kiosk"))
	h.asOK("CreateFleet", elasticFleet("lab"))
	h.asOK("CreateStack", map[string]any{"Name": "front"})
	h.asOK("CreateStack", map[string]any{"Name": "back"})
	expect(t, h.as("AssociateFleet", map[string]any{"FleetName": "absent", "StackName": "front"}), 400, "ResourceNotFoundException")
	expect(t, h.as("AssociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "absent"}), 400, "ResourceNotFoundException")
	h.policy.calls = nil
	h.asOK("AssociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "front"})
	if strings.Join(h.policy.calls, ",") != "simulator-admin appstream:AssociateFleet arn:aws:appstream:us-east-1:000000000000:fleet/kiosk,simulator-admin appstream:AssociateFleet arn:aws:appstream:us-east-1:000000000000:stack/front" {
		t.Fatal(h.policy.calls)
	}
	h.asOK("AssociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "front"})
	h.asOK("AssociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "back"})
	h.asOK("AssociateFleet", map[string]any{"FleetName": "lab", "StackName": "front"})
	if got := h.asOK("ListAssociatedStacks", map[string]any{"FleetName": "kiosk"}); fmt.Sprint(got["Names"]) != "[back front]" || got["NextToken"] != nil {
		t.Fatal(got)
	}
	if got := h.asOK("ListAssociatedFleets", map[string]any{"StackName": "front"}); fmt.Sprint(got["Names"]) != "[kiosk lab]" {
		t.Fatal(got)
	}
	if got := h.asOK("ListAssociatedFleets", map[string]any{"StackName": "absent"}); fmt.Sprint(got["Names"]) != "[]" {
		t.Fatal(got)
	}
	expect(t, h.as("ListAssociatedFleets", map[string]any{"StackName": "front", "NextToken": "1"}), 400, "")
	before := appStreamSnapshot(t, h.db)
	expect(t, h.as("DeleteFleet", map[string]any{"Name": "kiosk"}), 400, "ResourceInUseException")
	expect(t, h.as("DeleteStack", map[string]any{"Name": "back"}), 400, "ResourceInUseException")
	if appStreamSnapshot(t, h.db) != before {
		t.Fatal("refused delete changed state")
	}
	h.asOK("DisassociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "back"})
	h.asOK("DisassociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "back"})
	h.asOK("DeleteStack", map[string]any{"Name": "back"})
	h.asOK("DisassociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "front"})
	h.asOK("DeleteFleet", map[string]any{"Name": "kiosk"})
	if got := h.asOK("ListAssociatedFleets", map[string]any{"StackName": "front"}); fmt.Sprint(got["Names"]) != "[lab]" {
		t.Fatal(got)
	}
	// Denials: each resource the reference lists is checked, and a denied
	// caller learns nothing about whether either exists.
	for _, deny := range []string{"appstream:AssociateFleet arn:aws:appstream:us-east-1:000000000000:stack/front", "appstream:DisassociateFleet arn:aws:appstream:us-east-1:000000000000:fleet/lab", "appstream:ListAssociatedFleets"} {
		h.policy.deny = map[string]bool{deny: true}
		before := appStreamSnapshot(t, h.db)
		op := strings.TrimPrefix(strings.Fields(deny)[0], "appstream:")
		input := map[string]any{"FleetName": "lab", "StackName": "front"}
		if op == "ListAssociatedFleets" {
			input = map[string]any{"StackName": "front"}
		}
		expect(t, h.as(op, input), 403, "AccessDeniedException")
		if strings.HasSuffix(deny, "stack/front") {
			expect(t, h.as(op, map[string]any{"FleetName": "nobody", "StackName": "front"}), 403, "AccessDeniedException")
		} else if strings.HasSuffix(deny, "fleet/lab") {
			expect(t, h.as(op, map[string]any{"FleetName": "lab", "StackName": "nobody"}), 403, "AccessDeniedException")
		}
		if appStreamSnapshot(t, h.db) != before {
			t.Fatalf("%s changed state", deny)
		}
	}
}

func TestAppStreamDescribeSessionsHasNoFabricatedSessions(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	h.asOK("CreateFleet", elasticFleet("kiosk"))
	h.asOK("CreateStack", map[string]any{"Name": "front"})
	h.asOK("AssociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "front"})
	h.policy.calls = nil
	r := h.as("DescribeSessions", map[string]any{"StackName": "front", "FleetName": "kiosk", "Limit": 50})
	expect(t, r, 200, "")
	if r.raw != `{"Sessions":[]}` || len(h.policy.calls) != 2 || !strings.HasSuffix(h.policy.calls[0], "fleet/kiosk") || !strings.HasSuffix(h.policy.calls[1], "stack/front") {
		t.Fatalf("%s %v", r.raw, h.policy.calls)
	}
	expect(t, h.as("DescribeSessions", map[string]any{"StackName": "front", "FleetName": "kiosk", "UserId": "user1"}), 400, "InvalidParameterCombinationException")
	h.asOK("DescribeSessions", map[string]any{"StackName": "front", "FleetName": "kiosk", "UserId": "user1", "AuthenticationType": "API"})
	for _, limit := range []int{0, 51} {
		expect(t, h.as("DescribeSessions", map[string]any{"StackName": "front", "FleetName": "kiosk", "Limit": limit}), 400, "InvalidParameterCombinationException")
	}
	expect(t, h.as("DescribeSessions", map[string]any{"StackName": "front", "FleetName": "kiosk", "NextToken": "x"}), 400, "InvalidParameterCombinationException")
	h.policy.deny = map[string]bool{"appstream:DescribeSessions arn:aws:appstream:us-east-1:000000000000:stack/front": true}
	expect(t, h.as("DescribeSessions", map[string]any{"StackName": "front", "FleetName": "kiosk"}), 403, "AccessDeniedException")
}

func TestAppStreamImageAndApplicationFleetAPIsAreNotImplemented(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	h.asOK("CreateFleet", elasticFleet("kiosk"))
	for op, input := range map[string]map[string]any{
		"CreateImageBuilder":        {"Name": "b", "InstanceType": "stream.standard.small"},
		"DescribeImages":            {},
		"AssociateApplicationFleet": {"FleetName": "kiosk", "ApplicationArn": "arn:aws:appstream:us-east-1:000000000000:application/a"},
	} {
		expect(t, h.as(op, input), 501, "UnknownOperationException")
	}
}

// A start fails with its reason on the fleet, which stays STOPPED, so nothing
// ever offers a streaming URL or a session.
func TestAppStreamStartFailsAndNothingStreams(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	h.asOK("CreateFleet", elasticFleet("kiosk"))
	h.asOK("CreateStack", map[string]any{"Name": "front"})
	h.asOK("CreateStack", map[string]any{"Name": "other"})
	h.asOK("AssociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "front"})
	fleet := func() (state string, errors []any) {
		t.Helper()
		described := h.asOK("DescribeFleets", map[string]any{"Names": []string{"kiosk"}})["Fleets"].([]any)[0].(map[string]any)
		if running := described["ComputeCapacityStatus"].(map[string]any)["Running"]; running != json.Number("0") {
			t.Fatalf("running instances %v", running)
		}
		errors, _ = described["FleetErrors"].([]any)
		return described["State"].(string), errors
	}
	url := func(changes ...any) map[string]any {
		return with(map[string]any{"StackName": "front", "FleetName": "kiosk", "UserId": "user1"}, changes...)
	}
	const fleetARN, stackARN = "arn:aws:appstream:us-east-1:000000000000:fleet/kiosk", "arn:aws:appstream:us-east-1:000000000000:stack/front"

	h.policy.calls = nil
	if r := h.as("StartFleet", map[string]any{"Name": "kiosk"}); r.status != 200 || r.raw != "{}" || len(h.policy.calls) != 1 || h.policy.calls[0] != "simulator-admin appstream:StartFleet "+fleetARN {
		t.Fatalf("%d %s %v", r.status, r.raw, h.policy.calls)
	}
	state, errors := fleet()
	if state != "STOPPED" || len(errors) != 1 || errors[0].(map[string]any)["ErrorCode"] != "FLEET_INSTANCE_PROVISIONING_FAILURE" {
		t.Fatalf("%s %v", state, errors)
	}

	before := appStreamSnapshot(t, h.db)
	refused := h.as("CreateStreamingURL", url("Validity", 604800))
	expect(t, refused, 400, "ResourceNotAvailableException")
	for name, c := range map[string]struct {
		op    string
		input map[string]any
		code  string
	}{
		"validity 0":        {"CreateStreamingURL", url("Validity", 0), "InvalidParameterCombinationException"},
		"validity too long": {"CreateStreamingURL", url("Validity", 604801), "InvalidParameterCombinationException"},
		"not associated":    {"CreateStreamingURL", url("StackName", "other"), "InvalidParameterCombinationException"},
		"missing fleet URL": {"CreateStreamingURL", url("FleetName", "none"), "ResourceNotFoundException"},
		"missing session":   {"ExpireSession", map[string]any{"SessionId": "s"}, "ResourceNotFoundException"},
		"missing fleet":     {"StartFleet", map[string]any{"Name": "none"}, "ResourceNotFoundException"},
		"stop missing":      {"StopFleet", map[string]any{"Name": "none"}, "ResourceNotFoundException"},
	} {
		if r := h.as(c.op, c.input); r.status != 400 || r.code() != c.code {
			t.Errorf("%s: %d %s", name, r.status, r.raw)
		}
	}
	for denied, call := range map[string]map[string]any{
		"appstream:StartFleet " + fleetARN:         {"Name": "kiosk"},
		"appstream:StopFleet " + fleetARN:          {"Name": "kiosk"},
		"appstream:CreateStreamingURL " + fleetARN: url(),
		"appstream:CreateStreamingURL " + stackARN: url(),
		"appstream:ExpireSession *":                {"SessionId": "s"},
	} {
		h.policy.deny = map[string]bool{denied: true}
		op, _, _ := strings.Cut(strings.TrimPrefix(denied, "appstream:"), " ")
		expect(t, h.as(op, call), 403, "AccessDeniedException")
	}
	h.policy.deny = nil
	if after := appStreamSnapshot(t, h.db); after != before {
		t.Fatalf("a refused request changed the state:\n%s\n%s", before, after)
	}

	h.asOK("StopFleet", map[string]any{"Name": "kiosk"})
	if state, errors := fleet(); state != "STOPPED" || len(errors) != 0 {
		t.Fatalf("%s %v", state, errors)
	}
}

func TestAppStreamRegionsAreIsolatedAndStateSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	h, closeStore := appStreamHarness(t, path)
	h.asOK("CreateFleet", elasticFleet("kiosk"))
	h.asOK("CreateStack", map[string]any{"Name": "front"})
	h.asOK("AssociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "front"})
	h.asOK("CreateUser", map[string]any{"UserName": "ana@example.com", "AuthenticationType": "USERPOOL", "MessageAction": "SUPPRESS"})
	h.asOK("BatchAssociateUserStack", map[string]any{"UserStackAssociations": []any{map[string]any{"StackName": "front", "UserName": "ana@example.com", "AuthenticationType": "USERPOOL"}}})
	tokyo := func(op string, input any) reply { return h.jsonIn("ap-northeast-1", "appstream", op, input) }
	before := appStreamSnapshot(t, h.db)
	if r := tokyo("DescribeFleets", map[string]any{}); r.raw != `{"Fleets":[]}` {
		t.Fatal(r.raw)
	}
	expect(t, tokyo("UpdateFleet", map[string]any{"Name": "kiosk", "Description": "x"}), 400, "ResourceNotFoundException")
	expect(t, tokyo("AssociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "front"}), 400, "ResourceNotFoundException")
	expect(t, tokyo("DeleteUser", map[string]any{"UserName": "ana@example.com", "AuthenticationType": "USERPOOL"}), 400, "ResourceNotFoundException")
	if r := tokyo("ListAssociatedStacks", map[string]any{"FleetName": "kiosk"}); r.raw != `{"Names":[]}` {
		t.Fatal(r.raw)
	}
	if r := tokyo("DescribeUsers", map[string]any{"AuthenticationType": "USERPOOL"}); r.raw != `{"Users":[]}` {
		t.Fatal(r.raw)
	}
	if r := tokyo("DescribeUserStackAssociations", map[string]any{"StackName": "front"}); r.raw != `{"UserStackAssociations":[]}` {
		t.Fatal(r.raw)
	}
	if appStreamSnapshot(t, h.db) != before {
		t.Fatal("another Region changed state")
	}
	// The same names are independent in another Region.
	if r := tokyo("CreateFleet", elasticFleet("kiosk")); r.status != 200 {
		t.Fatal(r.raw)
	}
	if r := tokyo("CreateUser", map[string]any{"UserName": "ana@example.com", "AuthenticationType": "USERPOOL", "MessageAction": "SUPPRESS"}); r.status != 200 {
		t.Fatal(r.raw)
	}
	snapshot := appStreamSnapshot(t, h.db)
	closeStore()
	h, _ = appStreamHarness(t, path)
	if appStreamSnapshot(t, h.db) != snapshot {
		t.Fatal("restart changed state")
	}
	if got := h.asOK("ListAssociatedStacks", map[string]any{"FleetName": "kiosk"}); fmt.Sprint(got["Names"]) != "[front]" {
		t.Fatal(got)
	}
	if got := h.asOK("DescribeUserStackAssociations", map[string]any{"UserName": "ana@example.com", "AuthenticationType": "USERPOOL"}); len(got["UserStackAssociations"].([]any)) != 1 {
		t.Fatal(got)
	}
}

// Stack rows of the previous release (up to 100 per Region) still load; the
// documented quota of 10 applies to new stacks.
func TestAppStreamPreviousStackRowsLoadAndTheQuotaAppliesToNewOnes(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	for i := range 12 {
		name := fmt.Sprintf("old%02d", i)
		arn := "arn:aws:appstream:us-east-1:000000000000:stack/" + name
		inject(t, h.db, fmt.Sprintf(`INSERT INTO aws_catalog_resources VALUES('appstream','us-east-1','stack','','%s','%s','%s','{"Arn":"%s","CreatedTime":"2026-11-20T01:02:03.456789Z","Name":"%s","StackErrors":[]}','{}',%d,1)`, name, name, arn, arn, name, 100+i))
	}
	if n := len(h.asOK("DescribeStacks", map[string]any{})["Stacks"].([]any)); n != 12 {
		t.Fatal(n)
	}
	expect(t, h.as("CreateStack", map[string]any{"Name": "new"}), 400, "LimitExceededException")
	h.asOK("CreateFleet", elasticFleet("kiosk"))
	h.asOK("AssociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "old03"})
	h.asOK("DisassociateFleet", map[string]any{"FleetName": "kiosk", "StackName": "old03"})
	h.asOK("DeleteStack", map[string]any{"Name": "old03"})
}

func TestAppStreamConcurrentWritesDoNotFail(t *testing.T) {
	h, _ := appStreamHarness(t, filepath.Join(t.TempDir(), "state.db"))
	h.asOK("CreateFleet", elasticFleet("kiosk"))
	h.asOK("CreateStack", map[string]any{"Name": "front"})
	var wg sync.WaitGroup
	failures := make(chan string, 64)
	for i := range 12 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			if r := h.as("UpdateFleet", map[string]any{"Name": "kiosk", "Description": fmt.Sprint("d", i)}); r.status != 200 && r.code() != "ConcurrentModificationException" {
				failures <- r.raw
			}
		}()
		go func() {
			defer wg.Done()
			op := "AssociateFleet"
			if i%2 == 1 {
				op = "DisassociateFleet"
			}
			if r := h.as(op, map[string]any{"FleetName": "kiosk", "StackName": "front"}); r.status != 200 {
				failures <- r.raw
			}
		}()
		go func() {
			defer wg.Done()
			if r := h.as("CreateUser", map[string]any{"UserName": fmt.Sprint("u", i, "@example.com"), "AuthenticationType": "USERPOOL", "MessageAction": "SUPPRESS"}); r.status != 200 {
				failures <- r.raw
			}
		}()
	}
	wg.Wait()
	close(failures)
	for f := range failures {
		t.Error(f)
	}
}
