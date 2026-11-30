package aws

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

func TestBudgetActionAdmissionAndCurrentIAMGenerations(t *testing.T) {
	state, storage := s3TestState(t)
	db := state.Database()
	roles, err := NewIAMRoleStore(db)
	if err != nil {
		t.Fatal(err)
	}
	const trust = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":["ec2.amazonaws.com","budgets.amazonaws.com"]},"Action":"sts:AssumeRole"}]}`
	const deny = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"budgets.amazonaws.com"},"Action":"sts:AssumeRole"},{"Effect":"Deny","Principal":{"Service":"budgets.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	ctx := t.Context()
	execution, err := roles.Create(ctx, "ReviewExecution", trust, "", 3600)
	if err != nil {
		t.Fatal(err)
	}
	target := managedRole(t, roles, "ReviewTarget")
	policy := managedPolicy(t, roles, "ReviewPolicy", managedAllow)
	identities := core.NewIdentities(state)
	cfg := catalog.Config{DefaultPrincipal: core.Administrator, Account: "000000000000", Regions: Regions, Authorize: identities.DecisionContext, AuthorizeSnapshot: identities.DecisionSnapshot, BudgetActionTargets: LocalBudgetActionTargets}
	var services []*catalog.Service
	for _, svc := range catalog.Services() {
		if svc.Model == "budgets" {
			services = append(services, svc)
		}
	}
	engine, err := catalog.New(db, cfg, services)
	if err != nil {
		t.Fatal(err)
	}
	rpc := func(principal, op string, input map[string]any, status int, code string) map[string]any {
		t.Helper()
		body := maps.Clone(input)
		body["AccountId"] = cfg.Account
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", "/", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("X-Amz-Target", "AWSBudgetServiceGateway."+op)
		req.Header.Set("X-Simulator-Principal", principal)
		response := httptest.NewRecorder()
		engine.ServeHTTP(response, req)
		var out map[string]any
		if response.Code != status || json.Unmarshal(response.Body.Bytes(), &out) != nil || code != "" && out["__type"] != code {
			t.Fatalf("%s returned %d %s", op, response.Code, response.Body.String())
		}
		return out
	}
	const budgetName = "storage"
	const budgetARN = "arn:aws:budgets::000000000000:budget/storage"
	budget := map[string]any{"BudgetName": budgetName, "BudgetType": "USAGE", "TimeUnit": "MONTHLY", "BudgetLimit": map[string]string{"Amount": "10", "Unit": "Bytes"}}
	key := map[string]any{"BudgetName": budgetName}
	subscriber := map[string]string{"SubscriptionType": "EMAIL", "Address": "usage@example.test"}
	rule := map[string]any{"NotificationType": "ACTUAL", "ComparisonOperator": "GREATER_THAN", "ThresholdType": "ABSOLUTE_VALUE", "Threshold": 10}
	s3Put(t, storage, "12345")
	rpc(core.Administrator, "CreateBudget", map[string]any{"Budget": budget, "NotificationsWithSubscribers": []any{map[string]any{"Notification": rule, "Subscribers": []any{subscriber}}}}, 200, "")
	proposal := func(role, name, policyARN string) map[string]any {
		return map[string]any{"BudgetName": budgetName, "NotificationType": "ACTUAL", "ApprovalModel": "MANUAL", "ActionType": "APPLY_IAM_POLICY",
			"ActionThreshold": map[string]any{"ActionThresholdValue": 10, "ActionThresholdType": "ABSOLUTE_VALUE"}, "ExecutionRoleArn": role,
			"Definition": map[string]any{"IamActionDefinition": map[string]any{"PolicyArn": policyARN, "Roles": []string{name}}}, "Subscribers": []any{subscriber}}
	}
	valid := proposal(execution.Arn, target.RoleName, policy.Arn)
	grant := func(role string) {
		t.Helper()
		if err := identities.Set("reviewer", core.Policy{Version: "2012-10-17", Statement: core.Statements{
			{Effect: "Allow", Action: core.StringList{"budgets:CreateBudgetAction"}, Resource: core.StringList{budgetARN + "/action/*"}},
			{Effect: "Allow", Action: core.StringList{"iam:PassRole"}, Resource: core.StringList{role}},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	before := func() []any {
		t.Helper()
		notices, err := engine.BudgetNotices(ctx, core.Administrator, budgetName)
		if err != nil {
			t.Fatal(err)
		}
		return []any{rpc(core.Administrator, "DescribeBudget", key, 200, ""), rpc(core.Administrator, "DescribeNotificationsForBudget", key, 200, ""), rpc(core.Administrator, "DescribeBudgetActionsForBudget", key, 200, ""), notices}
	}
	initial := before()
	grant(target.Arn)
	beforeDeniedGrant := managedFrame(t, db)
	rpc("reviewer", "CreateBudgetAction", valid, 403, "AccessDeniedException")
	if !reflect.DeepEqual(initial, before()) || beforeDeniedGrant != managedFrame(t, db) {
		t.Fatal("wrong PassRole grant changed the budget or IAM")
	}
	grant(execution.Arn)
	sameIAM := managedFrame(t, db)
	for _, tc := range []struct{ name, role, target, policy string }{
		{"foreign execution account", strings.Replace(execution.Arn, cfg.Account, "111111111111", 1), target.RoleName, policy.Arn},
		{"missing execution", execution.Arn + "Missing", target.RoleName, policy.Arn},
		{"noncanonical execution case", strings.ToLower(execution.Arn), target.RoleName, policy.Arn},
		{"execution trusts Lambda", target.Arn, target.RoleName, policy.Arn},
		{"missing target", execution.Arn, target.RoleName + "Missing", policy.Arn},
		{"missing local policy", execution.Arn, target.RoleName, policy.Arn + "Missing"},
		{"AWS-managed policy", execution.Arn, target.RoleName, "arn:aws:iam::aws:policy/ReadOnlyAccess"},
	} {
		rpc(core.Administrator, "CreateBudgetAction", proposal(tc.role, tc.target, tc.policy), 400, "InvalidParameterException")
		if !reflect.DeepEqual(initial, before()) || managedFrame(t, db) != sameIAM {
			t.Fatalf("%s: rejected targets changed budget or IAM state", tc.name)
		}
	}
	add := func() string {
		t.Helper()
		result := rpc("reviewer", "CreateBudgetAction", valid, 200, "")
		id, ok := result["ActionId"].(string)
		if !ok || id == "" {
			t.Fatal("missing action ID", result)
		}
		return id
	}
	id := add()
	detail := map[string]any{"BudgetName": budgetName, "ActionId": id}
	previous := before()
	history := rpc(core.Administrator, "DescribeBudgetActionHistories", detail, 200, "")
	s3Put(t, storage, "12345678901")
	rejectUpdate := func(status int, code string) {
		t.Helper()
		frame := managedFrame(t, db)
		rpc(core.Administrator, "UpdateBudget", map[string]any{"NewBudget": budget}, status, code)
		if !reflect.DeepEqual(before(), previous) || !reflect.DeepEqual(rpc(core.Administrator, "DescribeBudgetActionHistories", detail, 200, ""), history) || frame != managedFrame(t, db) {
			t.Fatal("failed evaluation changed spend, notices, proposal history or IAM")
		}
	}
	if err := roles.UpdateTrust(ctx, execution.RoleName, deny, execution.RoleID); err != nil {
		t.Fatal(err)
	}
	rejectUpdate(400, "InvalidParameterException")
	if err := roles.UpdateTrust(ctx, execution.RoleName, trust, execution.RoleID); err != nil {
		t.Fatal(err)
	}
	// An unreadable stored policy or trust document is an internal error. It must
	// not be mistaken for an absent target, or publish the pending observation.
	for _, row := range []struct{ read, write, key string }{
		{"SELECT trust FROM aws_iam_roles WHERE name=?", "UPDATE aws_iam_roles SET trust=? WHERE name=?", execution.RoleName},
		{"SELECT document FROM aws_iam_managed_policy_versions WHERE policy_name=? AND version_number=1", "UPDATE aws_iam_managed_policy_versions SET document=? WHERE policy_name=? AND version_number=1", policy.PolicyName},
	} {
		var original string
		if err := db.QueryRow(row.read, row.key).Scan(&original); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(row.write, "{", row.key); err != nil {
			t.Fatal(err)
		}
		rejectUpdate(500, "InternalErrorException")
		if _, err := db.Exec(row.write, original, row.key); err != nil {
			t.Fatal(err)
		}
	}
	renew := func() {
		t.Helper()
		old := detail["ActionId"]
		rpc(core.Administrator, "DeleteBudgetAction", detail, 200, "")
		detail["ActionId"] = add()
		if detail["ActionId"] == old {
			t.Fatal("proposal ID reused")
		}
		previous = before()
		history = rpc(core.Administrator, "DescribeBudgetActionHistories", detail, 200, "")
	}
	for _, oldRole := range []IAMRole{execution, target} {
		if err := roles.Delete(ctx, oldRole.RoleName, oldRole.RoleID); err != nil {
			t.Fatal(err)
		}
		rejectUpdate(400, "InvalidParameterException")
		created, err := roles.Create(ctx, oldRole.RoleName, oldRole.AssumeRolePolicyDocument, "", 3600)
		if err != nil || created.RoleID == oldRole.RoleID || created.Arn != oldRole.Arn {
			t.Fatalf("role replacement: %+v, %v", created, err)
		}
		rejectUpdate(400, "InvalidParameterException")
		renew()
	}
	if err := roles.DeleteManagedPolicy(ctx, policy.Arn); err != nil {
		t.Fatal(err)
	}
	rejectUpdate(400, "InvalidParameterException")
	replacement := managedPolicy(t, roles, "ReviewPolicy", managedAllow)
	if replacement.Arn != policy.Arn || replacement.PolicyID == policy.PolicyID {
		t.Fatal("expected a new generation at the old policy ARN")
	}
	rejectUpdate(400, "InvalidParameterException")
	renew()
	frame := managedFrame(t, db)
	rpc(core.Administrator, "UpdateBudget", map[string]any{"NewBudget": budget}, 200, "")
	action := rpc(core.Administrator, "DescribeBudgetAction", detail, 200, "")["Action"].(map[string]any)
	observed := rpc(core.Administrator, "DescribeBudget", key, 200, "")["Budget"].(map[string]any)["CalculatedSpend"].(map[string]any)["ActualSpend"]
	if !reflect.DeepEqual(observed, map[string]any{"Amount": "11", "Unit": "Bytes"}) || action["Status"] != "PENDING" {
		t.Fatalf("unexpected repaired evaluation: %v %v", observed, action)
	}
	notices, err := engine.BudgetNotices(ctx, core.Administrator, budgetName)
	if err != nil || len(notices) != 2 || notices[0].Bytes != 11 || notices[1].ActionID != detail["ActionId"] || frame != managedFrame(t, db) {
		t.Fatalf("repaired observation did not produce one threshold and one manual proposal: %v, %v", notices, err)
	}
	rpc(core.Administrator, "UpdateBudget", map[string]any{"NewBudget": budget}, 200, "")
	again, err := engine.BudgetNotices(ctx, core.Administrator, budgetName)
	if err != nil || !reflect.DeepEqual(again, notices) {
		t.Fatal("duplicate delivery on retry", again, err)
	}
	rpc(core.Administrator, "DeleteBudget", key, 200, "")
	list, ok := rpc(core.Administrator, "DescribeBudgets", map[string]any{}, 200, "")["Budgets"].([]any)
	if !ok || len(list) != 0 || frame != managedFrame(t, db) {
		t.Fatal("budget cleanup modified IAM", list)
	}
}
