package aws

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

const wafStackResources = `  Filter:
    Type: AWS::WAFv2::WebACL
    Properties:
      Name: learner
      Scope: REGIONAL
      VisibilityConfig: {SampledRequestsEnabled: false, CloudWatchMetricsEnabled: false, MetricName: Filter}
      DefaultAction: {Allow: {}}
      Tags: [{Key: class, Value: !Ref AWS::StackName}]
      Rules:
        - Name: Observe
          Priority: 0
          Action: {Count: {}}
          VisibilityConfig: {SampledRequestsEnabled: false, CloudWatchMetricsEnabled: false, MetricName: Observe}
          Statement:
            ByteMatchStatement:
              FieldToMatch: {UriPath: {}}
              PositionalConstraint: ENDS_WITH
              SearchString: /config
              TextTransformations: [{Priority: 0, Type: NONE}]
  Binding:
    Type: AWS::WAFv2::WebACLAssociation
    Properties:
      ResourceArn: !Sub 'arn:aws:apigateway:${AWS::Region}::/restapis/${Api}/stages/${Stage}'
      WebACLArn: !GetAtt Filter.Arn
`
const wafStackOutputs = `Outputs:
  FilterId: {Value: !GetAtt Filter.Id}
  FilterArn: {Value: !GetAtt Filter.Arn}
  Capacity: {Value: !GetAtt Filter.Capacity}
  Namespace: {Value: !GetAtt Filter.LabelNamespace}
  FilterRef: {Value: !Ref Filter}
  BindingRef: {Value: !Ref Binding}
  StageArn: {Value: !Sub 'arn:aws:apigateway:${AWS::Region}::/restapis/${Api}/stages/${Stage}'}
`

func compileWAFStack(t *testing.T) StackRecord {
	t.Helper()
	template := strings.Replace(apiStackTemplate, "Outputs:\n", wafStackResources+wafStackOutputs, 1)
	stack, err := compileStack(wafTestRegion, "lab", template, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	return stack
}

func TestCFNWAFNativeLifecycle(t *testing.T) {
	ctx := context.Background()
	db, _, stacks, _ := s3StackState(t)
	record := compileWAFStack(t)
	if err := stacks.Create(record); err != nil {
		t.Fatal(err)
	}
	waf, err := NewWAFStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	aclID, arn, stage := record.Outputs["FilterId"], record.Outputs["FilterArn"], record.Outputs["StageArn"]
	acl, token, err := waf.Get(ctx, record.Region, aclID, "learner")
	if err != nil || acl.ARN != arn || acl.Rules[0].Statement.ByteMatchStatement.SearchString != base64.StdEncoding.EncodeToString([]byte("/config")) || token == "" {
		t.Fatal(acl, err)
	}
	ref := "learner|" + acl.ID + "|REGIONAL"
	if record.Outputs["FilterRef"] != ref || record.Outputs["BindingRef"] != ref ||
		record.Outputs["Namespace"] != "awswaf:000000000000:webacl:learner:" || record.Outputs["Capacity"] != fmt.Sprint(acl.Capacity) {
		t.Fatal(record.Outputs)
	}
	tags, err := waf.Tags(ctx, record.Region, arn)
	if err != nil || !slices.Equal(tags, []WAFTag{{Key: "class", Value: "lab"}}) {
		t.Fatal(tags, err)
	}
	resources, err := waf.Resources(ctx, record.Region, arn, wafAPIStage)
	if err != nil || !slices.Equal(resources, []string{stage}) {
		t.Fatal(resources, err)
	}
	decision, err := waf.Evaluate(ctx, record.Region, stage, WAFTraffic{Path: "/config"})
	if err != nil || decision.Action != "ALLOW" || !slices.Equal(decision.CountedRules, []string{"Observe"}) {
		t.Fatal(decision, err)
	}
	other, _, _, _ := s3StackState(t)
	otherWAF, err := NewWAFStore(other.Database())
	if err != nil {
		t.Fatal(err)
	}
	for _, lookup := range []struct {
		waf    *WAFStore
		region string
	}{{otherWAF, record.Region}, {waf, "ap-northeast-1"}} {
		got, err := lookup.waf.List(ctx, lookup.region, "", 10)
		if err != nil || len(got) != 0 {
			t.Fatal(got, err)
		}
	}
	// Reconstruct the store before cleanup to exercise the persisted claims.
	reopened, err := NewStackStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	if err = reopened.Delete(record.Region, record.ID); err != nil {
		t.Fatal(err)
	}
	if a, _, err := waf.Get(ctx, record.Region, acl.ID, acl.Name); err == nil {
		t.Fatal(a)
	}
	if a, err := waf.ForResource(ctx, record.Region, stage); err != nil || a != nil {
		t.Fatal(a, err)
	}
}

func TestCFNWAFAssociationNeverAdoptsNativeBinding(t *testing.T) {
	ctx := context.Background()
	db, _, stacks, _ := s3StackState(t)
	r := compileWAFStack(t)
	if err := stacks.Create(r); err != nil {
		t.Fatal(err)
	}
	waf, err := NewWAFStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	stage, arn := r.Outputs["StageArn"], r.Outputs["FilterArn"]
	native, err := waf.Create(ctx, r.Region, WAFWebACL{Name: "outside", DefaultAction: WAFAction{Allow: &WAFEmpty{}}, VisibilityConfig: WAFVisibility{MetricName: "outside"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{native.ARN, arn} {
		if err := waf.Associate(ctx, r.Region, stage, next); err != nil {
			t.Fatal(err)
		}
		if err := stacks.Delete(r.Region, r.ID); err == nil {
			t.Fatal("removed a replaced association", next)
		}
		got, err := waf.ForResource(ctx, r.Region, stage)
		if err != nil || got == nil || got.ARN != next {
			t.Fatal(got, err)
		}
	}
	if err := waf.Disassociate(ctx, r.Region, stage); err != nil {
		t.Fatal(err)
	}
	if err := waf.Associate(ctx, r.Region, stage, arn); err != nil {
		t.Fatal(err)
	}
	if err := stacks.Delete(r.Region, r.ID); err == nil {
		t.Fatal("recreated same-ACL binding adopted")
	}
	if err := waf.Disassociate(ctx, r.Region, stage); err != nil {
		t.Fatal(err)
	}
	if err := stacks.Delete(r.Region, r.ID); err != nil {
		t.Fatal(err)
	}
	if err := waf.Delete(ctx, r.Region, native.ID, native.Name, native.LockToken); err != nil {
		t.Fatal(err)
	}
}

func TestCFNWAFDriftAndAtomicCleanup(t *testing.T) {
	ctx := context.Background()
	db, _, stacks, _ := s3StackState(t)
	r := compileWAFStack(t)
	if err := stacks.Create(r); err != nil {
		t.Fatal(err)
	}
	elsewhere, err := compileStack(wafTestRegion, "elsewhere", strings.Replace(apiStackTemplate, "Outputs:\n", "Outputs:\n  StageArn: {Value: !Sub 'arn:aws:apigateway:${AWS::Region}::/restapis/${Api}/stages/${Stage}'}\n", 1), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(elsewhere); err != nil {
		t.Fatal(err)
	}
	waf, err := NewWAFStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	stage, other, id := r.Outputs["StageArn"], elsewhere.Outputs["StageArn"], r.Outputs["FilterId"]
	a, token, err := waf.Get(ctx, r.Region, id, "learner")
	if err != nil {
		t.Fatal(err)
	}
	a.Rules[0].Action = WAFAction{Block: &WAFEmpty{}}
	if _, err = waf.Update(ctx, r.Region, a, token); err != nil {
		t.Fatal(err)
	}
	if err = waf.Associate(ctx, r.Region, other, a.ARN); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Delete(r.Region, r.ID); err == nil {
		t.Fatal("deleted an ACL that protects a stage of another stack")
	}
	for _, arn := range []string{stage, other} {
		if decision, err := waf.Evaluate(ctx, r.Region, arn, WAFTraffic{Path: "/config"}); err != nil || decision.Action != "BLOCK" {
			t.Fatal("association removal did not roll back", arn, decision, err)
		}
	}
	if err = waf.Disassociate(ctx, r.Region, other); err != nil {
		t.Fatal(err)
	}
	// The updated ACL is still the stack's own.
	if err = stacks.Delete(r.Region, r.ID); err != nil {
		t.Fatal(err)
	}
	if left, err := waf.List(ctx, r.Region, "", 100); err != nil || len(left) != 0 {
		t.Fatal("stack ACL left behind", left, err)
	}

	// A stack may declare the association of its ACL with a stage of another stack.
	filter, _, _ := strings.Cut(wafStackResources, "  Binding:\n")
	guard, err := compileStack(wafTestRegion, "guard", "Resources:\n"+filter+"  Binding: {Type: AWS::WAFv2::WebACLAssociation, Properties: {ResourceArn: '"+other+"', WebACLArn: !GetAtt Filter.Arn}}\n", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(guard); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Delete(guard.Region, guard.ID); err != nil {
		t.Fatal("the declared association blocked its own stack", err)
	}
	// Somebody else can associate the ACL with the stage of the same stack.
	own, err := compileStack(wafTestRegion, "own", strings.Replace(apiStackTemplate, "Outputs:\n", filter+"Outputs:\n  FilterArn: {Value: !GetAtt Filter.Arn}\n  StageArn: {Value: !Sub 'arn:aws:apigateway:${AWS::Region}::/restapis/${Api}/stages/${Stage}'}\n", 1), nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(own); err != nil {
		t.Fatal(err)
	}
	if err = waf.Associate(ctx, own.Region, own.Outputs["StageArn"], own.Outputs["FilterArn"]); err != nil {
		t.Fatal(err)
	}
	if err = checkStackFree(ctx, db.Database(), own); err == nil || !strings.Contains(err.Error(), "is in use by "+own.Outputs["StageArn"]) {
		t.Fatal(err)
	}
	if err = waf.Disassociate(ctx, own.Region, own.Outputs["StageArn"]); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Delete(own.Region, own.ID); err != nil {
		t.Fatal(err)
	}
}

func TestCFNWAFReplacementSurvivesStackDeletion(t *testing.T) {
	ctx := context.Background()
	db, _, stacks, _ := s3StackState(t)
	r := compileWAFStack(t)
	if err := stacks.Create(r); err != nil {
		t.Fatal(err)
	}
	waf, err := NewWAFStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	a, token, err := waf.Get(ctx, r.Region, r.Outputs["FilterId"], "learner")
	if err != nil {
		t.Fatal(err)
	}
	if err = waf.Disassociate(ctx, r.Region, r.Outputs["StageArn"]); err != nil {
		t.Fatal(err)
	}
	if err = waf.Delete(ctx, r.Region, a.ID, a.Name, token); err != nil {
		t.Fatal(err)
	}
	replacement, err := waf.Create(ctx, r.Region, a)
	if err != nil {
		t.Fatal(err)
	}
	if err = stacks.Delete(r.Region, r.ID); err != nil {
		t.Fatal(err)
	}
	if err = waf.Delete(ctx, r.Region, replacement.ID, replacement.Name, replacement.LockToken); err != nil {
		t.Fatal("same-name replacement lost", err)
	}
}

func TestCFNWAFAdmissionRollbackAndCancellation(t *testing.T) {
	ctx := context.Background()
	db, _, stacks, _ := s3StackState(t)
	waf, err := NewWAFStore(db.Database())
	if err != nil {
		t.Fatal(err)
	}
	r := compileWAFStack(t)
	assertState := func(want int) {
		t.Helper()
		acls, err := waf.List(ctx, r.Region, "", 100)
		if err != nil || len(acls) != want {
			t.Fatal("native ACL", acls, err)
		}
		rows, err := stacks.Records(r.Region, "")
		if err != nil || len(rows) != want {
			t.Fatal("stack", rows, err)
		}
		var resources, bindings int
		if err = db.Database().QueryRow("SELECT (SELECT count(*) FROM aws_cfn_ownership WHERE stack_id=?),(SELECT count(*) FROM aws_cfn_waf_bindings WHERE stack_id=?)", r.ID, r.ID).Scan(&resources, &bindings); err != nil || resources != want*len(r.Resources) || bindings != want {
			t.Fatal("ownership", resources, bindings, err)
		}
	}
	failure := errors.New("denied")
	authorize := func(action, arn string) error {
		if action == "apigateway:SetWebACL" && arn == r.Outputs["StageArn"] {
			return failure
		}
		return nil
	}
	if err = stacks.createChecked(r, authorize); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	assertState(0)
	canceled, cancel := context.WithCancel(ctx)
	if err = stacks.createCheckedContext(canceled, r, func(string, string) error { cancel(); return nil }); err == nil {
		t.Fatal("cancelled create committed")
	}
	assertState(0)
	if _, err = db.Database().Exec("CREATE TRIGGER fail_binding BEFORE INSERT ON aws_cfn_waf_bindings BEGIN SELECT RAISE(ABORT,'binding error'); END"); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(r); err == nil {
		t.Fatal("binding fault was ignored")
	}
	assertState(0)
	if _, err = db.Database().Exec("DROP TRIGGER fail_binding"); err != nil {
		t.Fatal(err)
	}
	for _, ignored := range []string{
		"BEFORE UPDATE OF document ON aws_cfn_stacks",
		"BEFORE INSERT ON aws_cfn_ownership WHEN NEW.kind='AWS::WAFv2::WebACL'",
	} {
		if _, err = db.Database().Exec("CREATE TRIGGER ignore_waf_write " + ignored + " BEGIN SELECT RAISE(IGNORE); END"); err != nil {
			t.Fatal(err)
		}
		if err = stacks.Create(r); err == nil {
			t.Fatal("acknowledged an ignored stack write", ignored)
		}
		assertState(0)
		if _, err = db.Database().Exec("DROP TRIGGER ignore_waf_write"); err != nil {
			t.Fatal(err)
		}
	}
	if err = stacks.Create(r); err != nil {
		t.Fatal(err)
	}
	if err = stacks.deleteChecked(r.Region, r.ID, func(record StackRecord) error { return stackResourcePermissions(record, true, authorize) }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	assertState(1)
	canceled, cancel = context.WithCancel(ctx)
	calls := 0
	if err = stacks.deleteCheckedContext(canceled, r.Region, r.ID, func(StackRecord) error {
		calls++
		if calls == 2 {
			cancel()
		}
		return nil
	}); err == nil || calls != 2 {
		t.Fatal("cancelled delete", calls, err)
	}
	assertState(1)
	if _, err = db.Database().Exec("CREATE TRIGGER ignore_binding_delete BEFORE DELETE ON aws_wafv2_associations BEGIN SELECT RAISE(IGNORE); END"); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Delete(r.Region, r.ID); err == nil {
		t.Fatal("ignored native delete committed")
	}
	assertState(1)
	if _, err = db.Database().Exec("DROP TRIGGER ignore_binding_delete"); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Delete(r.Region, r.ID); err != nil {
		t.Fatal(err)
	}
	assertState(0)
}

func TestCFNWAFRejectsOccupiedNativeStageAndQuota(t *testing.T) {
	ctx := context.Background()
	waf, stage := wafFixture(t)
	stacks, err := NewStackStore(waf.db)
	if err != nil {
		t.Fatal(err)
	}
	native := WAFWebACL{Name: "owner", DefaultAction: WAFAction{Allow: &WAFEmpty{}}, VisibilityConfig: WAFVisibility{MetricName: "owner"}}
	sentinel, err := waf.Create(ctx, wafTestRegion, native)
	if err != nil {
		t.Fatal(err)
	}
	if err = waf.Associate(ctx, wafTestRegion, stage, sentinel.ARN); err != nil {
		t.Fatal(err)
	}
	template := fmt.Sprintf("Resources:\n  Binding:\n    Type: AWS::WAFv2::WebACLAssociation\n    Properties: {ResourceArn: '%s', WebACLArn: '%s'}", stage, sentinel.ARN)
	binding, err := compileStack(wafTestRegion, "separate", template, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(binding); err == nil {
		t.Fatal("adopted existing identical native binding")
	}
	got, err := waf.ForResource(ctx, wafTestRegion, stage)
	if err != nil || got == nil || got.ARN != sentinel.ARN {
		t.Fatal(got, err)
	}
	if err = waf.Disassociate(ctx, wafTestRegion, stage); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Create(binding); err != nil {
		t.Fatal(err)
	}
	if err = stacks.Delete(wafTestRegion, binding.ID); err != nil {
		t.Fatal(err)
	}
	var created []WAFSummary
	for i := 1; i < 100; i++ {
		native.Name = fmt.Sprintf("quota-%d", i)
		acl, err := waf.Create(ctx, wafTestRegion, native)
		if err != nil {
			t.Fatal(err)
		}
		created = append(created, acl)
	}
	r := compileWAFStack(t)
	if err = stacks.Create(r); err == nil || !strings.Contains(err.Error(), "100 Web ACLs") {
		t.Fatal("native quota", err)
	}
	if rows, err := stacks.Records(wafTestRegion, ""); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	for _, a := range append(created, sentinel) {
		if err := waf.Delete(ctx, wafTestRegion, a.ID, a.Name, a.LockToken); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCFNWAFTemplateAndPermissionContract(t *testing.T) {
	template := strings.Replace(apiStackTemplate, "Outputs:\n", wafStackResources+wafStackOutputs, 1)
	for _, tc := range []struct{ old, new string }{
		{"Scope: REGIONAL", "Scope: CLOUDFRONT"},
		{"Type: NONE", "Type: UNSUPPORTED"},
		{"Priority: 0", "Priority: -1"},
		{"MetricName: Filter", "MetricName: Filter, Unsupported: false"},
		{"Name: learner", "Name: learner\n      Capacity: 1"},
		{"Name: learner", "Name: {}"},
		{"SearchString: /config", "SearchStringBase64: not_base64"},
		{"SearchString: /config", "SearchString: /config\n              SearchStringBase64: YQ=="},
		{"Filter.Id", "Filter.Unknown"},
		{"arn:aws:apigateway:${AWS::Region}::/restapis", "arn:aws:apigateway:eu-west-1::/restapis"},
		{"WebACLArn: !GetAtt Filter.Arn", "WebACLArn: !Ref Filter"},
	} {
		input := strings.Replace(template, tc.old, tc.new, 1)
		if input == template {
			t.Fatal("test setup", tc.old)
		}
		if _, err := compileStack(wafTestRegion, "invalid", input, nil, ""); err == nil {
			t.Fatal("accepted", tc.new)
		}
	}
	for _, input := range []string{strings.Replace(template, "SearchString: /config", "SearchStringBase64: L2NvbmZpZw==", 1), strings.Replace(template, "      Name: learner\n", "", 1)} {
		if _, err := compileStack(wafTestRegion, "valid", input, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	r := compileWAFStack(t)
	for _, deleting := range []bool{false, true} {
		seen := map[string]string{}
		if err := stackResourcePermissions(r, deleting, func(action, res string) error { seen[action] = res; return nil }); err != nil {
			t.Fatal(err)
		}
		if seen["apigateway:SetWebACL"] != r.Outputs["StageArn"] {
			t.Fatal(seen)
		}
		if deleting {
			if seen["wafv2:DisassociateWebACL"] != r.Outputs["FilterArn"] || seen["wafv2:GetWebACL"] != r.Outputs["FilterArn"] || seen["wafv2:DeleteWebACL"] != r.Outputs["FilterArn"] {
				t.Fatal(seen)
			}
		} else if seen["wafv2:AssociateWebACL"] != r.Outputs["FilterArn"] || seen["wafv2:CreateWebACL"] != "*" {
			t.Fatal(seen)
		}
	}
}
