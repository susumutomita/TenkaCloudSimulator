package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func bkPlanInput(name, vault string, rules ...map[string]any) map[string]any {
	if len(rules) == 0 {
		rules = []map[string]any{{"RuleName": "daily", "TargetBackupVaultName": vault}}
	}
	list := []any{}
	for _, r := range rules {
		list = append(list, r)
	}
	return map[string]any{"BackupPlanName": name, "Rules": list}
}

func (h *harness) bkPlan(name, vault string) string {
	h.t.Helper()
	r := h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput(name, vault)})
	expect(h.t, r, 200, "")
	return str(r.body["BackupPlanId"])
}

func bkSelectionBody(name string) map[string]any {
	return map[string]any{"BackupSelection": map[string]any{"SelectionName": name, "IamRoleArn": bkRole, "Resources": []any{"arn:aws:timestream:us-east-1:000000000000:database/db/table/t"}}}
}

func (h *harness) bkCatalogRows() int { return h.bkRows("aws_catalog_resources") }

// bkImplicit makes the authorizer answer implicit-deny for one action.
func (h *harness) bkImplicit(action string) {
	h.engine.cfg.Authorize = func(ctx context.Context, principal, a, resource string) (string, error) {
		if a == action {
			return "implicit-deny", nil
		}
		return h.policy.authorize(ctx, principal, a, resource)
	}
}

func TestBackupPlanVersionsKeepRuleIdentityAndRefuseUnsupportedRules(t *testing.T) {
	h := newBackupHarness(t)
	h.bkVault("vault-a")
	created := h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("nightly", "vault-a"), "BackupPlanTags": map[string]any{"env": "dev"}, "CreatorRequestId": "req-1"})
	expect(t, created, 200, "")
	id, first := str(created.body["BackupPlanId"]), str(created.body["VersionId"])
	if created.body["BackupPlanArn"] != "arn:aws:backup:us-east-1:000000000000:backup-plan:"+id || created.body["CreationDate"] != json.Number("1793966400.123") {
		t.Fatalf("create: %s", created.raw)
	}
	// The same CreatorRequestId returns the plan it created.
	again := h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("other", "vault-a"), "CreatorRequestId": "req-1"})
	if again.body["BackupPlanId"] != id || again.body["VersionId"] != first {
		t.Fatalf("creator request id: %s", again.raw)
	}
	expect(t, h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("nightly", "vault-a")}), 400, "AlreadyExistsException")
	got := h.bk("GET", "/backup/plans/"+id+"/", nil)
	plan := got.body["BackupPlan"].(map[string]any)
	rule := plan["Rules"].([]any)[0].(map[string]any)
	if rule["ScheduleExpression"] != bkDefaultSchedule || got.body["CreatorRequestId"] != "req-1" {
		t.Fatalf("get: %s", got.raw)
	}
	tags := h.bk("GET", "/tags/"+bkPath(str(created.body["BackupPlanArn"]))+"/", nil)
	if !strings.Contains(tags.raw, `"dev"`) {
		t.Fatalf("plan tags: %s", tags.raw)
	}
	h.now = h.now.Add(time.Hour)
	updated := h.bk("POST", "/backup/plans/"+id, map[string]any{"BackupPlan": bkPlanInput("nightly2", "vault-a",
		map[string]any{"RuleName": "daily", "TargetBackupVaultName": "vault-a", "ScheduleExpression": "cron(0 3 ? * * *)", "StartWindowMinutes": 60},
		map[string]any{"RuleName": "weekly", "TargetBackupVaultName": "vault-a"})})
	expect(t, updated, 200, "")
	second := str(updated.body["VersionId"])
	if second == first || updated.body["CreationDate"] != json.Number("1793970000.123") {
		t.Fatalf("update: %s", updated.raw)
	}
	now := h.bk("GET", "/backup/plans/"+id+"/", nil).body["BackupPlan"].(map[string]any)["Rules"].([]any)
	if now[0].(map[string]any)["RuleId"] != rule["RuleId"] || now[1].(map[string]any)["RuleId"] == rule["RuleId"] {
		t.Fatalf("rule ids: %v", now)
	}
	old := h.bk("GET", "/backup/plans/"+id+"/?versionId="+first, nil)
	if old.body["VersionId"] != first || old.body["BackupPlan"].(map[string]any)["BackupPlanName"] != "nightly" || old.body["CreationDate"] != json.Number("1793966400.123") {
		t.Fatalf("old version: %s", old.raw)
	}
	expect(t, h.bk("GET", "/backup/plans/"+id+"/?versionId=nope", nil), 400, "ResourceNotFoundException")
	versions := h.bk("GET", "/backup/plans/"+id+"/versions/?maxResults=1", nil)
	if list := versions.body["BackupPlanVersionsList"].([]any); len(list) != 1 || list[0].(map[string]any)["VersionId"] != first || versions.body["NextToken"] == nil {
		t.Fatalf("versions: %s", versions.raw)
	}
	next := h.bk("GET", "/backup/plans/"+id+"/versions/?maxResults=1&nextToken="+str(versions.body["NextToken"]), nil)
	if list := next.body["BackupPlanVersionsList"].([]any); len(list) != 1 || list[0].(map[string]any)["VersionId"] != second || next.body["NextToken"] != nil {
		t.Fatalf("versions page 2: %s", next.raw)
	}
	expect(t, h.bk("GET", "/backup/plans/"+id+"/?MaxScheduledRunsPreview=1", nil), 400, "InvalidParameterValueException")
	rows := h.bkCatalogRows()
	for name, rule := range map[string]map[string]any{
		"copy":       {"RuleName": "r", "TargetBackupVaultName": "vault-a", "CopyActions": []any{map[string]any{"DestinationBackupVaultArn": "arn:aws:backup:us-east-1:000000000000:backup-vault:x"}}},
		"continuous": {"RuleName": "r", "TargetBackupVaultName": "vault-a", "EnableContinuousBackup": true},
		"cron":       {"RuleName": "r", "TargetBackupVaultName": "vault-a", "ScheduleExpression": "rate(1 day)"},
		"window":     {"RuleName": "r", "TargetBackupVaultName": "vault-a", "StartWindowMinutes": 59},
		"vault":      {"RuleName": "r", "TargetBackupVaultName": "missing"},
		"lifecycle":  {"RuleName": "r", "TargetBackupVaultName": "vault-a", "Lifecycle": map[string]any{"MoveToColdStorageAfterDays": 10, "DeleteAfterDays": 99}},
		"rulename":   {"RuleName": "bad name", "TargetBackupVaultName": "vault-a"},
	} {
		if r := h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("p-"+name, "vault-a", rule)}); r.status != 400 || r.code() != "InvalidParameterValueException" {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	eleven := []map[string]any{}
	for i := range 11 {
		eleven = append(eleven, map[string]any{"RuleName": fmt.Sprint("r", i), "TargetBackupVaultName": "vault-a"})
	}
	expect(t, h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("big", "vault-a", eleven...)}), 400, "InvalidParameterValueException")
	expect(t, h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("dup", "vault-a",
		map[string]any{"RuleName": "a", "TargetBackupVaultName": "vault-a"}, map[string]any{"RuleName": "a", "TargetBackupVaultName": "vault-a"})}), 400, "InvalidParameterValueException")
	expect(t, h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": map[string]any{"BackupPlanName": "adv", "Rules": []any{map[string]any{"RuleName": "a", "TargetBackupVaultName": "vault-a"}},
		"AdvancedBackupSettings": []any{map[string]any{"ResourceType": "EC2", "BackupOptions": map[string]any{"WindowsVSS": "enabled"}}}}}), 400, "InvalidParameterValueException")
	if h.bkCatalogRows() != rows {
		t.Fatal("a refused plan was stored")
	}
	// A plan with a selection cannot be deleted; deleting it removes every version.
	sel := h.bk("PUT", "/backup/plans/"+id+"/selections/", bkSelectionBody("all"))
	expect(t, sel, 200, "")
	expect(t, h.bk("DELETE", "/backup/plans/"+id, nil), 400, "InvalidRequestException")
	expect(t, h.bk("DELETE", "/backup/plans/"+id+"/selections/"+str(sel.body["SelectionId"]), nil), 200, "")
	deleted := h.bk("DELETE", "/backup/plans/"+id, nil)
	if deleted.status != 200 || deleted.body["VersionId"] != second || deleted.body["DeletionDate"] == nil {
		t.Fatalf("delete: %s", deleted.raw)
	}
	expect(t, h.bk("GET", "/backup/plans/"+id+"/", nil), 400, "ResourceNotFoundException")
	if h.bkRows("aws_backup_plan_versions") != 0 {
		t.Fatal("versions outlived their plan")
	}
	expect(t, h.bk("GET", "/backup/plans/not-a-plan/", nil), 400, "ResourceNotFoundException")
}

func TestBackupSelectionsEnforceQuotasAndPassRole(t *testing.T) {
	h := newBackupHarness(t)
	h.bkVault("vault-a")
	id := h.bkPlan("p", "vault-a")
	h.policy.deny["iam:PassRole"] = true
	expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", bkSelectionBody("s")), 403, "AccessDeniedException")
	delete(h.policy.deny, "iam:PassRole")
	h.bkImplicit("iam:PassRole")
	expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", bkSelectionBody("s")), 403, "AccessDeniedException")
	h.engine.cfg.Authorize = h.policy.authorize
	if h.bkRows("aws_backup_selections") != 0 {
		t.Fatal("a refused selection was stored")
	}
	h.policy.calls = nil
	created := h.bk("PUT", "/backup/plans/"+id+"/selections/", map[string]any{"BackupSelection": bkSelectionBody("s")["BackupSelection"], "CreatorRequestId": "c1"})
	expect(t, created, 200, "")
	if strings.Join(h.policy.calls, "|") != "simulator-admin backup:CreateBackupSelection arn:aws:backup:us-east-1:000000000000:backup-plan:"+id+"|simulator-admin iam:PassRole "+bkRole {
		t.Fatalf("checked %v", h.policy.calls)
	}
	again := h.bk("PUT", "/backup/plans/"+id+"/selections/", map[string]any{"BackupSelection": bkSelectionBody("other")["BackupSelection"], "CreatorRequestId": "c1"})
	if again.body["SelectionId"] != created.body["SelectionId"] || h.bkRows("aws_backup_selections") != 1 {
		t.Fatalf("creator request id: %s", again.raw)
	}
	got := h.bk("GET", "/backup/plans/"+id+"/selections/"+str(created.body["SelectionId"]), nil)
	if got.body["BackupSelection"].(map[string]any)["IamRoleArn"] != bkRole || got.body["CreatorRequestId"] != "c1" {
		t.Fatalf("get: %s", got.raw)
	}
	expect(t, h.bk("GET", "/backup/plans/"+id+"/selections/00000000-0000-4000-8000-000000000000", nil), 400, "ResourceNotFoundException")
	tagged := func(i int) map[string]any {
		return map[string]any{"BackupSelection": map[string]any{"SelectionName": fmt.Sprint("t", i), "IamRoleArn": bkRole,
			"ListOfTags": []any{map[string]any{"ConditionType": "STRINGEQUALS", "ConditionKey": "backup", "ConditionValue": "daily"}}}}
	}
	for i := range 10 {
		expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", tagged(i)), 200, "")
	}
	expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", tagged(10)), 400, "LimitExceededException")
	for i := 11; i < 100; i++ {
		expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", bkSelectionBody(fmt.Sprint("a", i))), 200, "")
	}
	expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", bkSelectionBody("over")), 400, "LimitExceededException")
	page := h.bk("GET", "/backup/plans/"+id+"/selections/?maxResults=60", nil)
	next := h.bk("GET", "/backup/plans/"+id+"/selections/?maxResults=60&nextToken="+str(page.body["NextToken"]), nil)
	if len(page.body["BackupSelectionsList"].([]any)) != 60 || len(next.body["BackupSelectionsList"].([]any)) != 40 || next.body["NextToken"] != nil {
		t.Fatalf("pages: %d %s", len(page.body["BackupSelectionsList"].([]any)), next.raw)
	}
	wild := []any{}
	for i := range 31 {
		wild = append(wild, fmt.Sprintf("arn:aws:timestream:us-east-1:000000000000:database/d%d/table/*", i))
	}
	other := h.bkPlan("q", "vault-a")
	for name, selection := range map[string]map[string]any{
		"wildcards": {"SelectionName": "w", "IamRoleArn": bkRole, "Resources": wild},
		"arn":       {"SelectionName": "w", "IamRoleArn": bkRole, "Resources": []any{"table"}},
		"role":      {"SelectionName": "w", "IamRoleArn": "arn:aws:iam::000000000000:user/u"},
		"type":      {"SelectionName": "w", "IamRoleArn": bkRole, "ListOfTags": []any{map[string]any{"ConditionType": "STRINGLIKE", "ConditionKey": "k", "ConditionValue": "v"}}},
		"condition": {"SelectionName": "w", "IamRoleArn": bkRole, "Conditions": map[string]any{"StringEquals": []any{map[string]any{"ConditionKey": "backup", "ConditionValue": "v"}}}},
		"name":      {"SelectionName": "a b", "IamRoleArn": bkRole},
	} {
		if r := h.bk("PUT", "/backup/plans/"+other+"/selections/", map[string]any{"BackupSelection": selection}); r.status != 400 {
			t.Fatalf("%s: %s", name, r.raw)
		}
	}
	expect(t, h.bk("PUT", "/backup/plans/"+other+"/selections/", map[string]any{"BackupSelection": map[string]any{"SelectionName": "w", "IamRoleArn": bkRole, "Resources": wild[:30],
		"Conditions": map[string]any{"StringLike": []any{map[string]any{"ConditionKey": "aws:ResourceTag/backup", "ConditionValue": "d*"}}}}}), 200, "")
	expect(t, h.bk("PUT", "/backup/plans/00000000-0000-4000-8000-000000000000/selections/", bkSelectionBody("s")), 400, "InvalidParameterValueException")
}

func TestBackupJobAuthorizationPrecedesDisclosureAndChangesNothing(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 2)
	h.bkVault("vault-a")
	before := h.bkCatalogRows()
	vaultARN := "arn:aws:backup:us-east-1:000000000000:backup-vault:vault-a"
	h.policy.deny["backup:StartBackupJob "+vaultARN] = true
	expect(t, h.bkBackup("vault-a", source, nil), 403, "AccessDeniedException")
	// A denied caller learns nothing about a vault that does not exist either.
	h.policy.deny["backup:StartBackupJob"] = true
	expect(t, h.bkBackup("missing", source, nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{"iam:PassRole " + bkRole: true}
	expect(t, h.bkBackup("vault-a", source, nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	h.bkImplicit("iam:PassRole")
	expect(t, h.bkBackup("vault-a", source, nil), 403, "AccessDeniedException")
	h.engine.cfg.Authorize = h.policy.authorize
	if h.bkCatalogRows() != before || h.bkRows("aws_backup_jobs") != 0 || h.bkRows("aws_backup_rp_records") != 0 {
		t.Fatal("a refused backup stored state")
	}
	h.policy.calls = nil
	started := h.bkBackup("vault-a", source, nil)
	expect(t, started, 200, "")
	if strings.Join(h.policy.calls, "|") != "simulator-admin backup:StartBackupJob "+vaultARN+"|simulator-admin iam:PassRole "+bkRole {
		t.Fatalf("checked %v", h.policy.calls)
	}
	point := str(started.body["RecoveryPointArn"])
	h.policy.deny["backup:DescribeRecoveryPoint "+point] = true
	expect(t, h.bk("GET", "/backup-vaults/vault-a/recovery-points/"+bkPath(point), nil), 403, "AccessDeniedException")
	h.policy.deny["backup:DeleteRecoveryPoint "+point] = true
	expect(t, h.bk("DELETE", "/backup-vaults/vault-a/recovery-points/"+bkPath(point), nil), 403, "AccessDeniedException")
	h.policy.deny["backup:StartRestoreJob "+point] = true
	expect(t, h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "Metadata": map[string]any{"DatabaseName": "db", "TableName": "copy"}}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{"iam:PassRole " + bkRole: true}
	expect(t, h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "IamRoleArn": bkRole, "Metadata": map[string]any{"DatabaseName": "db", "TableName": "copy"}}), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{"backup:DeleteBackupVault": true}
	expect(t, h.bk("DELETE", "/backup-vaults/vault-a", nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{"backup:ListBackupJobs": true, "backup:DescribeBackupJob": true}
	expect(t, h.bk("GET", "/backup-jobs/", nil), 403, "AccessDeniedException")
	expect(t, h.bk("GET", "/backup-jobs/"+str(started.body["BackupJobId"]), nil), 403, "AccessDeniedException")
	h.policy.deny = map[string]bool{}
	if h.bkRows("aws_backup_restore_jobs") != 0 || h.bkCatalogRows() != before+1 {
		t.Fatal("a refused restore stored state")
	}
	// A recovery point is reached only through its own vault.
	h.bkVault("vault-b")
	expect(t, h.bk("GET", "/backup-vaults/vault-b/recovery-points/"+bkPath(point), nil), 400, "ResourceNotFoundException")
	expect(t, h.bk("DELETE", "/backup-vaults/vault-b/recovery-points/"+bkPath(point), nil), 400, "ResourceNotFoundException")
	expect(t, h.bk("DELETE", "/backup-vaults/vault-a", nil), 400, "InvalidRequestException")
	if v := h.bk("GET", "/backup-vaults/vault-a", nil); v.body["NumberOfRecoveryPoints"] != json.Number("1") {
		t.Fatalf("vault: %s", v.raw)
	}
}

func TestBackupJobInputsAreValidatedBeforeAnyWrite(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 1)
	h.bkVault("vault-a")
	before := h.bkCatalogRows()
	for name, c := range map[string]struct {
		vault, resource string
		extra           map[string]any
		code            string
	}{
		"bucket":        {"vault-a", "arn:aws:s3:::bucket", nil, "InvalidParameterValueException"},
		"other region":  {"vault-a", strings.Replace(source, "us-east-1", "us-west-2", 1), nil, "InvalidParameterValueException"},
		"other account": {"vault-a", strings.Replace(source, "000000000000", "111111111111", 1), nil, "InvalidParameterValueException"},
		"missing table": {"vault-a", strings.Replace(source, "/tbl", "/nope", 1), nil, "ResourceNotFoundException"},
		"missing vault": {"vault-z", source, nil, "ResourceNotFoundException"},
		"role":          {"vault-a", source, map[string]any{"IamRoleArn": "role"}, "InvalidParameterValueException"},
		"start window":  {"vault-a", source, map[string]any{"StartWindowMinutes": 59}, "InvalidParameterValueException"},
		"long window":   {"vault-a", source, map[string]any{"CompleteWindowMinutes": 52560001}, "InvalidParameterValueException"},
		"options":       {"vault-a", source, map[string]any{"BackupOptions": map[string]any{"WindowsVSS": "enabled"}}, "InvalidParameterValueException"},
		"index":         {"vault-a", source, map[string]any{"Index": "ENABLED"}, "InvalidParameterValueException"},
		"air gapped":    {"vault-a", source, map[string]any{"LogicallyAirGappedBackupVaultArn": "arn:aws:backup:us-east-1:000000000000:backup-vault:lag"}, "InvalidParameterValueException"},
		"event":         {"vault-a", source, map[string]any{"Lifecycle": map[string]any{"DeleteAfterEvent": "DELETE_AFTER_COPY"}}, "InvalidParameterValueException"},
		"zero days":     {"vault-a", source, map[string]any{"Lifecycle": map[string]any{"DeleteAfterDays": 0}}, "InvalidParameterValueException"},
		"too long":      {"vault-a", source, map[string]any{"Lifecycle": map[string]any{"DeleteAfterDays": 36501}}, "InvalidParameterValueException"},
		"half forever":  {"vault-a", source, map[string]any{"Lifecycle": map[string]any{"DeleteAfterDays": -1, "MoveToColdStorageAfterDays": 5}}, "InvalidParameterValueException"},
		"cold 89":       {"vault-a", source, map[string]any{"Lifecycle": map[string]any{"MoveToColdStorageAfterDays": 1, "DeleteAfterDays": 90}}, "InvalidParameterValueException"},
		"tag prefix":    {"vault-a", source, map[string]any{"RecoveryPointTags": map[string]any{"aws:x": "v"}}, "InvalidParameterValueException"},
		"bad vault":     {"v", source, nil, "InvalidParameterValueException"},
	} {
		if r := h.bkBackup(c.vault, c.resource, c.extra); r.status != 400 || r.code() != c.code {
			t.Fatalf("%s: %d %s", name, r.status, r.raw)
		}
	}
	if h.bkCatalogRows() != before || h.bkRows("aws_backup_jobs") != 0 {
		t.Fatal("a refused backup stored state")
	}
	expect(t, h.bkBackup("vault-a", source, map[string]any{"StartWindowMinutes": 60, "CompleteWindowMinutes": 0,
		"Lifecycle": map[string]any{"MoveToColdStorageAfterDays": 1, "DeleteAfterDays": 91, "OptInToArchiveForSupportedResources": true}}), 200, "")
	expect(t, h.bkBackup("vault-a", source, map[string]any{"Lifecycle": map[string]any{"MoveToColdStorageAfterDays": -1, "DeleteAfterDays": -1}, "Index": "DISABLED"}), 200, "")
	for _, op := range []struct{ method, path string }{{"POST", "/backup-jobs/ABC"}, {"PUT", "/copy-jobs"}, {"POST", "/backup/template/json/toPlan"}, {"GET", "/resources/"}} {
		expect(t, h.bk(op.method, op.path, map[string]any{}), 501, "UnknownOperationException")
	}
}

func TestBackupRetentionIsEvaluatedOnReadAndPurgedOnWrite(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 2)
	h.bkVault("vault-a")
	started := h.bkBackup("vault-a", source, map[string]any{"Lifecycle": map[string]any{"MoveToColdStorageAfterDays": 1, "DeleteAfterDays": 91}, "RecoveryPointTags": map[string]any{"k": "v"}})
	point := str(started.body["RecoveryPointArn"])
	kept := str(h.bkBackup("vault-a", source, nil).body["RecoveryPointArn"])
	path := "/backup-vaults/vault-a/recovery-points/" + bkPath(point)
	view := h.bk("GET", path, nil)
	calculated := view.body["CalculatedLifecycle"].(map[string]any)
	if view.body["StorageClass"] != "WARM" || calculated["MoveToColdStorageAt"] != json.Number("1794052800.123") || calculated["DeleteAt"] != json.Number("1801828800.123") {
		t.Fatalf("lifecycle: %s", view.raw)
	}
	h.now = h.now.Add(24*time.Hour - time.Millisecond)
	if v := h.bk("GET", path, nil); v.body["StorageClass"] != "WARM" {
		t.Fatalf("cold too early: %s", v.raw)
	}
	h.now = h.now.Add(time.Millisecond)
	if v := h.bk("GET", path, nil); v.body["StorageClass"] != "COLD" {
		t.Fatalf("not cold: %s", v.raw)
	}
	expect(t, h.bk("POST", path, map[string]any{"Lifecycle": map[string]any{"MoveToColdStorageAfterDays": 2, "DeleteAfterDays": 120}}), 400, "InvalidRequestException")
	extended := h.bk("POST", path, map[string]any{"Lifecycle": map[string]any{"MoveToColdStorageAfterDays": 1, "DeleteAfterDays": 120}})
	if extended.status != 200 || extended.body["CalculatedLifecycle"].(map[string]any)["DeleteAt"] != json.Number("1804334400.123") {
		t.Fatalf("extend: %s", extended.raw)
	}
	unchanged := h.bk("POST", path, map[string]any{})
	if unchanged.body["Lifecycle"].(map[string]any)["DeleteAfterDays"] != json.Number("120") {
		t.Fatalf("no lifecycle: %s", unchanged.raw)
	}
	// One millisecond before DeleteAt the point is retained; at DeleteAt it is gone from every read.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC).Add(120*24*time.Hour - time.Millisecond)
	expect(t, h.bk("GET", path, nil), 200, "")
	h.now = h.now.Add(time.Millisecond)
	expect(t, h.bk("GET", path, nil), 400, "ResourceNotFoundException")
	expect(t, h.bk("GET", path+"/restore-metadata", nil), 400, "ResourceNotFoundException")
	expect(t, h.bk("GET", "/tags/"+bkPath(point)+"/", nil), 400, "ResourceNotFoundException")
	expect(t, h.bk("POST", "/tags/"+bkPath(point), map[string]any{"Tags": map[string]any{"a": "b"}}), 400, "ResourceNotFoundException")
	expect(t, h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "Metadata": map[string]any{"DatabaseName": "db", "TableName": "copy"}}), 400, "ResourceNotFoundException")
	listed := h.bk("GET", "/backup-vaults/vault-a/recovery-points/", nil)
	if l := listed.body["RecoveryPoints"].([]any); len(l) != 1 || l[0].(map[string]any)["RecoveryPointArn"] != kept {
		t.Fatalf("list after expiry: %s", listed.raw)
	}
	if v := h.bk("GET", "/backup-vaults/vault-a", nil); v.body["NumberOfRecoveryPoints"] != json.Number("1") {
		t.Fatalf("vault count: %s", v.raw)
	}
	if h.bkRows("aws_backup_rp_records") != 4 {
		t.Fatal("a read removed records")
	}
	// The next AWS Backup write removes the expired recovery point and its records.
	h.bkPlan("next-write", "vault-a")
	if h.bkRows("aws_backup_rp_records") != 2 {
		t.Fatalf("expired records kept: %d", h.bkRows("aws_backup_rp_records"))
	}
	// Ten years later the recovery point without a lifecycle is still retained.
	h.now = h.now.Add(3650 * 24 * time.Hour)
	expect(t, h.bk("GET", "/backup-vaults/vault-a/recovery-points/"+bkPath(kept), nil), 200, "")
	// A lifecycle that already ended deletes the recovery point at once.
	gone := h.bk("POST", "/backup-vaults/vault-a/recovery-points/"+bkPath(kept), map[string]any{"Lifecycle": map[string]any{"DeleteAfterDays": 1}})
	expect(t, gone, 200, "")
	if h.bkRows("aws_backup_rp_records") != 0 {
		t.Fatal("an ended lifecycle kept the recovery point")
	}
	expect(t, h.bk("DELETE", "/backup-vaults/vault-a", nil), 200, "")
}

func TestBackupRestoreFailuresLeaveTheDestinationUnchanged(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 3)
	h.bkVault("vault-a")
	point := str(h.bkBackup("vault-a", source, nil).body["RecoveryPointArn"])
	restore := func(metadata map[string]any) reply {
		return h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "Metadata": metadata})
	}
	for name, metadata := range map[string]map[string]any{
		"unknown key":  {"DatabaseName": "db", "TableName": "xx", "BucketName": "b"},
		"hours":        {"DatabaseName": "db", "TableName": "xx", "MemoryStoreRetentionPeriodInHours": "8767"},
		"zero hours":   {"DatabaseName": "db", "TableName": "xx", "MemoryStoreRetentionPeriodInHours": "0"},
		"days":         {"DatabaseName": "db", "TableName": "xx", "MagneticStoreRetentionPeriodInDays": "07"},
		"many days":    {"DatabaseName": "db", "TableName": "xx", "MagneticStoreRetentionPeriodInDays": "73001"},
		"writes":       {"DatabaseName": "db", "TableName": "xx", "EnableMagneticStoreWrites": "yes"},
		"json tail":    {"DatabaseName": "db", "TableName": "xx", "MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":true}]`},
		"json two":     {"DatabaseName": "db", "TableName": "xx", "MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":true}{}`},
		"json array":   {"DatabaseName": "db", "TableName": "xx", "MagneticStoreWriteProperties": `[]`},
		"json member":  {"DatabaseName": "db", "TableName": "xx", "MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":true,"Other":1}`},
		"json enabled": {"DatabaseName": "db", "TableName": "xx", "MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":"true"}`},
		"disagree":     {"DatabaseName": "db", "TableName": "xx", "EnableMagneticStoreWrites": "false", "MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":true}`},
		"location":     {"DatabaseName": "db", "TableName": "xx", "MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":true,"MagneticStoreRejectedDataLocation":{"Bucket":"b"}}`},
		"s3 member":    {"DatabaseName": "db", "TableName": "xx", "MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":true,"MagneticStoreRejectedDataLocation":{"S3Configuration":{"Region":"x"}}}`},
		"s3 type":      {"DatabaseName": "db", "TableName": "xx", "MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":true,"MagneticStoreRejectedDataLocation":{"S3Configuration":{"BucketName":1}}}`},
		"s3":           {"DatabaseName": "db", "TableName": "xx", "MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":true,"MagneticStoreRejectedDataLocation":{"S3Configuration":{"EncryptionOption":"NONE"}}}`},
		"table":        {"DatabaseName": "db", "TableName": "x y"},
		"short table":  {"DatabaseName": "db", "TableName": "x"},
		"database":     {"DatabaseName": "d b", "TableName": "xx"},
	} {
		if r := restore(metadata); r.status != 400 || r.code() != "InvalidParameterValueException" {
			t.Fatalf("%s: %s", name, r.raw)
		}
		// Each refusal is the rule under test, not an earlier one.
		if name != "table" && name != "short table" && name != "database" && strings.Contains(restore(metadata).raw, "TableName consists") {
			t.Fatalf("%s was refused for its table name", name)
		}
	}
	expect(t, h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "IamRoleArn": "role", "Metadata": map[string]any{"DatabaseName": "db", "TableName": "xx"}}), 400, "InvalidParameterValueException")
	expect(t, restore(map[string]any{"DatabaseName": "db"}), 400, "MissingParameterValueException")
	expect(t, h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "ResourceType": "DynamoDB", "Metadata": map[string]any{}}), 400, "InvalidParameterValueException")
	expect(t, h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": "arn:aws:backup:us-east-1:000000000000:recovery-point:nope", "Metadata": map[string]any{}}), 400, "ResourceNotFoundException")
	if h.bkRows("aws_backup_restore_jobs") != 0 {
		t.Fatal("a refused restore was recorded")
	}
	tables := func() int {
		var n int
		_ = h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='timestream-write' AND kind='table'").Scan(&n)
		return n
	}
	before, records := tables(), h.bkRows("aws_timestream_records")
	failed := func(metadata map[string]any, message string) {
		t.Helper()
		r := restore(metadata)
		expect(t, r, 200, "")
		job := h.bk("GET", "/restore-jobs/"+str(r.body["RestoreJobId"]), nil)
		if job.body["Status"] != "FAILED" || !strings.Contains(str(job.body["StatusMessage"]), message) || job.body["CreatedResourceArn"] != nil {
			t.Fatalf("job: %s", job.raw)
		}
		if tables() != before || h.bkRows("aws_timestream_records") != records {
			t.Fatal("a failed restore changed the destination")
		}
	}
	failed(map[string]any{"DatabaseName": "nodb", "TableName": "copy"}, "does not exist")
	failed(map[string]any{"DatabaseName": "db", "TableName": "tbl"}, "already exists")
	// Fill the team's Timestream record budget so the restored records no longer fit.
	h.bkTable("db", "filler", 0)
	for i := range 1021 - records {
		expect(t, h.json1("timestream-write", "WriteRecords", map[string]any{"DatabaseName": "db", "TableName": fmt.Sprint("fill", i/100), "Records": []any{}}), 400, "")
		break
	}
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_timestream_records SELECT t.seq, ?+i, '{}', 'm', 'BIGINT', '1', 1, ? FROM n, aws_catalog_resources t WHERE t.arn=?`,
		1022-records, h.now.UnixNano()-int64(time.Hour), h.now.UnixNano()+int64(time.Hour), "arn:aws:timestream:us-east-1:000000000000:database/db/table/filler"); err != nil {
		t.Fatal(err)
	}
	before, records = tables(), h.bkRows("aws_timestream_records")
	failed(map[string]any{"DatabaseName": "db", "TableName": "copy"}, "1024")
	if _, err := h.db.Exec("DELETE FROM aws_timestream_records WHERE measure='m'"); err != nil {
		t.Fatal(err)
	}
	before, records = tables(), h.bkRows("aws_timestream_records")
	// A memory window shorter than the records' age restores none of them.
	h.now = h.now.Add(2 * time.Hour)
	ok := restore(map[string]any{"DatabaseName": "db", "TableName": "short", "MemoryStoreRetentionPeriodInHours": "1", "MagneticStoreRetentionPeriodInDays": "5", "EnableMagneticStoreWrites": "true",
		"MagneticStoreWriteProperties": `{"EnableMagneticStoreWrites":true,"MagneticStoreRejectedDataLocation":{"S3Configuration":{"BucketName":"b","EncryptionOption":"SSE_S3"}}}`, "aws:backup:request-id": "r"})
	expect(t, ok, 200, "")
	if n := h.bkTableRecords("arn:aws:timestream:us-east-1:000000000000:database/db/table/short"); n != 0 || tables() != before+1 {
		t.Fatalf("short window restored %d records", n)
	}
	desc := h.json1("timestream-write", "DescribeTable", map[string]any{"DatabaseName": "db", "TableName": "short"})
	if !strings.Contains(desc.raw, `"MagneticStoreWriteProperties":{"EnableMagneticStoreWrites":true,"MagneticStoreRejectedDataLocation":{"S3Configuration":{"BucketName":"b","EncryptionOption":"SSE_S3"}}}`) ||
		!strings.Contains(desc.raw, `"MagneticStoreRetentionPeriodInDays":5`) {
		t.Fatalf("writes: %s", desc.raw)
	}
	statuses := h.bk("GET", "/restore-jobs/?status=FAILED", nil)
	if len(statuses.body["RestoreJobs"].([]any)) != 3 {
		t.Fatalf("failed jobs: %s", statuses.raw)
	}
}

func TestBackupIdempotencyTokensReplayWithoutAction(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 1)
	h.bkVault("vault-a")
	first := h.bkBackup("vault-a", source, map[string]any{"IdempotencyToken": "t1"})
	second := h.bkBackup("vault-a", source, map[string]any{"IdempotencyToken": "t1"})
	if first.raw != second.raw || h.bkRows("aws_backup_jobs") != 1 {
		t.Fatalf("replay: %s %s", first.raw, second.raw)
	}
	expect(t, h.bkBackup("vault-a", source, map[string]any{"IdempotencyToken": "t1", "StartWindowMinutes": 90}), 400, "InvalidRequestException")
	point := str(first.body["RecoveryPointArn"])
	input := map[string]any{"RecoveryPointArn": point, "IdempotencyToken": "r1", "Metadata": map[string]any{"DatabaseName": "db", "TableName": "copy"}}
	a, b := h.bk("PUT", "/restore-jobs", input), h.bk("PUT", "/restore-jobs", input)
	if a.raw != b.raw || h.bkRows("aws_backup_restore_jobs") != 1 {
		t.Fatalf("restore replay: %s %s", a.raw, b.raw)
	}
	// After 24 hours the token starts a new job.
	h.now = h.now.Add(24*time.Hour + time.Second)
	if third := h.bkBackup("vault-a", source, map[string]any{"IdempotencyToken": "t1"}); third.body["BackupJobId"] == first.body["BackupJobId"] {
		t.Fatalf("expired token replayed: %s", third.raw)
	}
}

func TestBackupJobListsFilterAndPageWithBoundTokens(t *testing.T) {
	h := newBackupHarness(t)
	a := h.bkTable("db", "a", 1)
	b := h.bkTable("db", "b", 1)
	h.bkVault("vault-a")
	h.bkVault("vault-b")
	ids := []string{}
	for i, target := range []string{a, b, a} {
		vault := []string{"vault-a", "vault-a", "vault-b"}[i]
		ids = append(ids, str(h.bkBackup(vault, target, nil).body["BackupJobId"]))
		h.now = h.now.Add(time.Minute)
	}
	page := h.bk("GET", "/backup-jobs/?maxResults=1", nil)
	if l := page.body["BackupJobs"].([]any); len(l) != 1 || l[0].(map[string]any)["BackupJobId"] != ids[0] {
		t.Fatalf("page 1: %s", page.raw)
	}
	page2 := h.bk("GET", "/backup-jobs/?maxResults=1&nextToken="+str(page.body["NextToken"]), nil)
	page3 := h.bk("GET", "/backup-jobs/?maxResults=1&nextToken="+str(page2.body["NextToken"]), nil)
	if page2.body["BackupJobs"].([]any)[0].(map[string]any)["BackupJobId"] != ids[1] || page3.body["BackupJobs"].([]any)[0].(map[string]any)["BackupJobId"] != ids[2] || page3.body["NextToken"] != nil {
		t.Fatalf("pages: %s %s", page2.raw, page3.raw)
	}
	expect(t, h.bk("GET", "/backup-jobs/?maxResults=1&nextToken=1.00", nil), 400, "InvalidParameterValueException")
	expect(t, h.bk("GET", "/backup-jobs/?maxResults=1&state=COMPLETED&nextToken="+str(page.body["NextToken"]), nil), 400, "InvalidParameterValueException")
	expect(t, h.bk("GET", "/backup-jobs/?messageCategory=SUCCESS", nil), 400, "InvalidParameterValueException")
	count := func(query string) int {
		t.Helper()
		r := h.bk("GET", "/backup-jobs/?"+query, nil)
		expect(t, r, 200, "")
		return len(r.body["BackupJobs"].([]any))
	}
	cases := map[string]int{"resourceArn=" + a: 2, "backupVaultName=vault-b": 1, "state=FAILED": 0, "state=COMPLETED": 3, "resourceType=Timestream": 3,
		"accountId=000000000000": 3, "accountId=111111111111": 0, "parentJobId=x": 0,
		"createdAfter=1793966400.123": 2, "createdBefore=1793966460.123": 1, "completeAfter=1793966520": 1, "completeBefore=1793966400.124": 1}
	for query, want := range cases {
		if got := count(query); got != want {
			t.Fatalf("%s: %d, want %d", query, got, want)
		}
	}
	byResource := h.bk("GET", "/resources/"+bkPath(a)+"/recovery-points/", nil)
	if l := byResource.body["RecoveryPoints"].([]any); len(l) != 2 || l[0].(map[string]any)["BackupSizeBytes"] == nil {
		t.Fatalf("by resource: %s", byResource.raw)
	}
	byVault := map[string]int{"": 2, "?resourceArn=" + a: 1, "?resourceType=Timestream": 2, "?backupPlanId=x": 0, "?parentRecoveryPointArn=x": 0,
		"?createdAfter=1793966400.123": 1, "?createdBefore=1793966400.124": 1}
	for query, want := range byVault {
		r := h.bk("GET", "/backup-vaults/vault-a/recovery-points/"+query, nil)
		if got := len(r.body["RecoveryPoints"].([]any)); got != want {
			t.Fatalf("by vault %s: %d", query, got)
		}
	}
	// Job records are kept for 30 days after completion.
	h.now = time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC).Add(30 * 24 * time.Hour)
	if count("") != 3 {
		t.Fatal("job pruned early")
	}
	h.now = h.now.Add(time.Millisecond)
	if count("") != 2 {
		t.Fatal("old job listed")
	}
	expect(t, h.bk("GET", "/backup-jobs/"+ids[0], nil), 400, "ResourceNotFoundException")
	expect(t, h.bk("GET", "/backup-jobs/"+ids[2], nil), 200, "")
}

func TestBackupRegionsAreIsolated(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 1)
	h.bkVault("vault-a")
	started := h.bkBackup("vault-a", source, nil)
	point := str(started.body["RecoveryPointArn"])
	plan := h.bkPlan("p", "vault-a")
	tokyo := func(method, path string, input any) reply { return h.bkIn("ap-northeast-1", method, path, input) }
	expect(t, tokyo("GET", "/backup-vaults/vault-a", nil), 400, "ResourceNotFoundException")
	expect(t, tokyo("GET", "/backup/plans/"+plan+"/", nil), 400, "ResourceNotFoundException")
	expect(t, tokyo("GET", "/backup-jobs/"+str(started.body["BackupJobId"]), nil), 400, "ResourceNotFoundException")
	expect(t, tokyo("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "Metadata": map[string]any{"DatabaseName": "db", "TableName": "x"}}), 400, "ResourceNotFoundException")
	tokyoPoint := strings.Replace(point, "us-east-1", "ap-northeast-1", 1)
	expect(t, tokyo("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": tokyoPoint, "Metadata": map[string]any{"DatabaseName": "db", "TableName": "x"}}), 400, "ResourceNotFoundException")
	expect(t, tokyo("PUT", "/backup-vaults/vault-a", map[string]any{}), 200, "")
	expect(t, tokyo("PUT", "/backup-jobs", map[string]any{"BackupVaultName": "vault-a", "ResourceArn": source, "IamRoleArn": bkRole}), 400, "InvalidParameterValueException")
	for _, path := range []string{"/backup-jobs/", "/backup/plans/", "/backup-vaults/vault-a/recovery-points/"} {
		r := tokyo("GET", path, nil)
		if strings.Contains(r.raw, "us-east-1") {
			t.Fatalf("%s leaked: %s", path, r.raw)
		}
	}
	if v := tokyo("GET", "/backup-vaults/vault-a", nil); v.body["NumberOfRecoveryPoints"] != json.Number("0") {
		t.Fatalf("tokyo vault: %s", v.raw)
	}
}

func TestBackupStateSurvivesRestartAndPreviousVaultRows(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 2)
	// A vault row exactly as the previous release stored it through the generic create.
	if _, err := h.db.Exec(`INSERT INTO aws_catalog_resources(service,region,kind,parent,id,name,arn,document,tags,seq,generation) VALUES('backup','us-east-1','backupVault','','legacy','legacy',
		'arn:aws:backup:us-east-1:000000000000:backup-vault:legacy',
		'{"BackupVaultArn":"arn:aws:backup:us-east-1:000000000000:backup-vault:legacy","BackupVaultName":"legacy","CreationDate":"2026-11-01T00:00:00Z","EncryptionKeyArn":"arn:aws:kms:us-east-1:000000000000:key/k","Locked":false,"NumberOfRecoveryPoints":0,"VaultState":"AVAILABLE","VaultType":"BACKUP_VAULT"}',
		'{"old":"tag"}',900,1)`); err != nil {
		t.Fatal(err)
	}
	started := h.bkBackup("legacy", source, map[string]any{"Lifecycle": map[string]any{"DeleteAfterDays": 7}})
	expect(t, started, 200, "")
	plan := h.bkPlan("p", "legacy")
	restarted := &harness{t: t, db: h.db, policy: h.policy, now: h.now.Add(time.Hour)}
	engine, err := New(h.db, Config{Regions: []string{"us-east-1", "ap-northeast-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
		Authorize: h.policy.authorize, Now: func() time.Time { return restarted.now }}, []*Service{awsBackup, timestreamWrite})
	if err != nil {
		t.Fatal(err)
	}
	restarted.engine = engine
	vault := restarted.bk("GET", "/backup-vaults/legacy", nil)
	if vault.body["NumberOfRecoveryPoints"] != json.Number("1") || vault.body["EncryptionKeyArn"] == nil {
		t.Fatalf("legacy vault: %s", vault.raw)
	}
	listed := restarted.bk("GET", "/backup-vaults/", nil)
	if l := listed.body["BackupVaultList"].([]any); len(l) != 1 || l[0].(map[string]any)["NumberOfRecoveryPoints"] != json.Number("1") {
		t.Fatalf("list: %s", listed.raw)
	}
	expect(t, restarted.bk("GET", "/backup/plans/"+plan+"/", nil), 200, "")
	expect(t, restarted.bk("GET", "/backup-jobs/"+str(started.body["BackupJobId"]), nil), 200, "")
	restore := restarted.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": started.body["RecoveryPointArn"], "Metadata": map[string]any{"DatabaseName": "db", "TableName": "after"}})
	expect(t, restore, 200, "")
	if n := restarted.bkTableRecords("arn:aws:timestream:us-east-1:000000000000:database/db/table/after"); n != 2 {
		t.Fatalf("restored %d records after restart", n)
	}
	restarted.now = restarted.now.Add(7 * 24 * time.Hour)
	expect(t, restarted.bk("GET", "/backup-vaults/legacy/recovery-points/"+bkPath(str(started.body["RecoveryPointArn"])), nil), 400, "ResourceNotFoundException")
	expect(t, restarted.bk("DELETE", "/backup-vaults/legacy", nil), 200, "")
}

func TestBackupDamagedRowsFailWithoutChange(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 1)
	h.bkVault("vault-a")
	started := h.bkBackup("vault-a", source, nil)
	point := str(started.body["RecoveryPointArn"])
	plan := h.bkPlan("p", "vault-a")
	selection := str(h.bk("PUT", "/backup/plans/"+plan+"/selections/", bkSelectionBody("s")).body["SelectionId"])
	if _, err := h.db.Exec("UPDATE aws_catalog_resources SET document='{\"CreationDate\":5}' WHERE arn=?", point); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("UPDATE aws_backup_jobs SET job='['"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("UPDATE aws_backup_plan_versions SET plan='['"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.Exec("UPDATE aws_backup_selections SET selection='null'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.bk("GET", "/backup/plans/"+plan+"/versions/", nil), 500, "")
	expect(t, h.bk("GET", "/backup/plans/"+plan+"/?versionId=nope", nil), 400, "ResourceNotFoundException")
	expect(t, h.bk("GET", "/backup/plans/"+plan+"/selections/"+selection, nil), 500, "")
	expect(t, h.bk("GET", "/backup/plans/"+plan+"/selections/", nil), 500, "")
	before := h.bkCatalogRows()
	expect(t, h.bk("GET", "/backup-vaults/vault-a/recovery-points/"+bkPath(point), nil), 500, "")
	expect(t, h.bk("GET", "/tags/"+bkPath(point)+"/", nil), 500, "")
	expect(t, h.bk("GET", "/backup-vaults/vault-a", nil), 500, "")
	expect(t, h.bk("GET", "/backup-jobs/"+str(started.body["BackupJobId"]), nil), 500, "")
	expect(t, h.bk("GET", "/backup-jobs/", nil), 500, "")
	expect(t, h.bk("PUT", "/backup-vaults/vault-b", map[string]any{}), 200, "")
	expect(t, h.bkBackup("vault-a", source, nil), 500, "")
	if h.bkCatalogRows() != before+1 {
		t.Fatal("a damaged row was changed")
	}
}

func TestBackupConcurrentWritesNeverFailInternally(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 2)
	h.bkVault("vault-a")
	var wg sync.WaitGroup
	statuses := make(chan int, 40)
	for i := range 20 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			statuses <- h.bkBackup("vault-a", source, nil).status
		}()
		go func() {
			defer wg.Done()
			statuses <- h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput(fmt.Sprint("p", i%3), "vault-a")}).status
		}()
	}
	wg.Wait()
	close(statuses)
	for s := range statuses {
		if s != 200 && s != 400 {
			t.Fatalf("status %d", s)
		}
	}
	if h.bkRows("aws_backup_jobs") != 20 {
		t.Fatalf("jobs %d", h.bkRows("aws_backup_jobs"))
	}
	if plans := h.bk("GET", "/backup/plans/", nil); len(plans.body["BackupPlansList"].([]any)) != 3 {
		t.Fatalf("plans: %s", plans.raw)
	}
}

func TestBackupLimitsCountLiveRecoveryPoints(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 1)
	h.bkVault("vault-a")
	first := str(h.bkBackup("vault-a", source, map[string]any{"Lifecycle": map[string]any{"DeleteAfterDays": 1}}).body["RecoveryPointArn"])
	// Copy the stored recovery point until the Region holds the simulator's budget.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_catalog_resources SELECT service,region,kind,parent,printf('%08X-0000-4000-8000-000000000000',i),printf('%08X-0000-4000-8000-000000000000',i),
		'arn:aws:backup:us-east-1:000000000000:recovery-point:'||printf('%08X-0000-4000-8000-000000000000',i),document,tags,seq+i,1 FROM n, aws_catalog_resources WHERE arn=?`,
		bkRecoveryPointsPerRegion-1, first); err != nil {
		t.Fatal(err)
	}
	expect(t, h.bkBackup("vault-a", source, nil), 400, "LimitExceededException")
	h.now = h.now.Add(24 * time.Hour)
	expect(t, h.bkBackup("vault-a", source, nil), 200, "")
	var points int
	if err := h.db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE kind='recoveryPoint'").Scan(&points); err != nil || points != 1 {
		t.Fatalf("expired recovery points kept: %d %v", points, err)
	}
}

func TestBackupAndRestoreAreAtomicUnderStorageFaults(t *testing.T) {
	setup := func(restore bool) func(t *testing.T, db *sql.DB) func(context.Context) error {
		return func(t *testing.T, db *sql.DB) func(context.Context) error {
			h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
			e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
				Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{awsBackup, timestreamWrite})
			if err != nil {
				t.Fatal(err)
			}
			h.engine = e
			source := h.bkTable("db", "tbl", 2)
			h.bkVault("vault-a")
			body := fmt.Sprintf(`{"BackupVaultName":"vault-a","ResourceArn":%q,"IamRoleArn":%q}`, source, bkRole)
			path := "/backup-jobs"
			if restore {
				point := str(h.bkBackup("vault-a", source, nil).body["RecoveryPointArn"])
				body = fmt.Sprintf(`{"RecoveryPointArn":%q,"Metadata":{"DatabaseName":"db","TableName":"copy"}}`, point)
				path = "/restore-jobs"
			}
			return func(ctx context.Context) error {
				req := httptest.NewRequest("PUT", path, strings.NewReader(body)).WithContext(ctx)
				sign(req, "backup", "us-east-1")
				recorder := httptest.NewRecorder()
				e.ServeHTTP(recorder, req)
				if recorder.Code != 200 {
					return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
				}
				return nil
			}
		}
	}
	for _, restore := range []bool{false, true} {
		t.Run(fmt.Sprint("restore=", restore), func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, setup(restore))
			sweepFaultsMode(t, faultRecover, setup(restore))
		})
	}
}

// bkScene creates one of everything and returns the identifiers.
type bkScene struct{ source, plan, selection, point, job, restore string }

func (h *harness) bkScene() bkScene {
	h.t.Helper()
	var s bkScene
	s.source = h.bkTable("db", "tbl", 2)
	h.bkVault("vault-a")
	s.plan = h.bkPlan("p", "vault-a")
	sel := h.bk("PUT", "/backup/plans/"+s.plan+"/selections/", bkSelectionBody("s"))
	expect(h.t, sel, 200, "")
	s.selection = str(sel.body["SelectionId"])
	started := h.bkBackup("vault-a", s.source, nil)
	expect(h.t, started, 200, "")
	s.point, s.job = str(started.body["RecoveryPointArn"]), str(started.body["BackupJobId"])
	restored := h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": s.point, "Metadata": map[string]any{"DatabaseName": "db", "TableName": "copy"}})
	expect(h.t, restored, 200, "")
	s.restore = str(restored.body["RestoreJobId"])
	return s
}

type bkCall struct {
	method, path string
	body         any
	action       string
	resource     string
}

func (s bkScene) calls() []bkCall {
	plan := "arn:aws:backup:us-east-1:000000000000:backup-plan:" + s.plan
	vault := "arn:aws:backup:us-east-1:000000000000:backup-vault:vault-a"
	rp := "/backup-vaults/vault-a/recovery-points/" + bkPath(s.point)
	return []bkCall{
		{"GET", "/backup-vaults/vault-a", nil, "DescribeBackupVault", vault},
		{"GET", "/backup-vaults/", nil, "ListBackupVaults", "*"},
		{"DELETE", "/backup-vaults/vault-a", nil, "DeleteBackupVault", vault},
		{"PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("q", "vault-a")}, "CreateBackupPlan", ""},
		{"GET", "/backup/plans/" + s.plan + "/", nil, "GetBackupPlan", plan},
		{"GET", "/backup/plans/", nil, "ListBackupPlans", "*"},
		{"GET", "/backup/plans/" + s.plan + "/versions/", nil, "ListBackupPlanVersions", plan},
		{"POST", "/backup/plans/" + s.plan, map[string]any{"BackupPlan": bkPlanInput("p", "vault-a")}, "UpdateBackupPlan", plan},
		{"DELETE", "/backup/plans/" + s.plan, nil, "DeleteBackupPlan", plan},
		{"PUT", "/backup/plans/" + s.plan + "/selections/", bkSelectionBody("t"), "CreateBackupSelection", plan},
		{"GET", "/backup/plans/" + s.plan + "/selections/" + s.selection, nil, "GetBackupSelection", plan},
		{"GET", "/backup/plans/" + s.plan + "/selections/", nil, "ListBackupSelections", plan},
		{"DELETE", "/backup/plans/" + s.plan + "/selections/" + s.selection, nil, "DeleteBackupSelection", plan},
		{"PUT", "/backup-jobs", map[string]any{"BackupVaultName": "vault-a", "ResourceArn": s.source, "IamRoleArn": bkRole}, "StartBackupJob", vault},
		{"GET", "/backup-jobs/" + s.job, nil, "DescribeBackupJob", "*"},
		{"GET", "/backup-jobs/", nil, "ListBackupJobs", "*"},
		{"PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": s.point, "Metadata": map[string]any{"DatabaseName": "db", "TableName": "c2"}}, "StartRestoreJob", s.point},
		{"GET", "/restore-jobs/" + s.restore, nil, "DescribeRestoreJob", "*"},
		{"GET", "/restore-jobs/", nil, "ListRestoreJobs", "*"},
		{"GET", rp, nil, "DescribeRecoveryPoint", s.point},
		{"GET", rp + "/restore-metadata", nil, "GetRecoveryPointRestoreMetadata", s.point},
		{"GET", "/backup-vaults/vault-a/recovery-points/", nil, "ListRecoveryPointsByBackupVault", vault},
		{"GET", "/resources/" + bkPath(s.source) + "/recovery-points/", nil, "ListRecoveryPointsByResource", "*"},
		{"POST", rp, map[string]any{"Lifecycle": map[string]any{"DeleteAfterDays": 30}}, "UpdateRecoveryPointLifecycle", s.point},
		{"DELETE", rp, nil, "DeleteRecoveryPoint", s.point},
	}
}

func TestBackupEveryNativeOperationChecksItsDocumentedActionFirst(t *testing.T) {
	h := newBackupHarness(t)
	s := h.bkScene()
	rows, jobs, restores := h.bkCatalogRows(), h.bkRows("aws_backup_jobs"), h.bkRows("aws_backup_restore_jobs")
	seen := map[string]bool{}
	for _, c := range s.calls() {
		seen[c.action] = true
		action := "backup:" + c.action
		for _, decision := range []string{"explicit", "implicit"} {
			h.policy.calls = nil
			if decision == "explicit" {
				h.policy.deny[action] = true
			} else {
				h.bkImplicit(action)
			}
			r := h.bk(c.method, c.path, c.body)
			delete(h.policy.deny, action)
			h.engine.cfg.Authorize = h.policy.authorize
			if r.status != 403 || r.code() != "AccessDeniedException" {
				t.Fatalf("%s %s: %d %s", decision, c.action, r.status, r.raw)
			}
			if decision == "explicit" && (len(h.policy.calls) != 1 || c.resource != "" && h.policy.calls[0] != "simulator-admin "+action+" "+c.resource) {
				t.Fatalf("%s checked %v", c.action, h.policy.calls)
			}
		}
	}
	if h.bkCatalogRows() != rows || h.bkRows("aws_backup_jobs") != jobs || h.bkRows("aws_backup_restore_jobs") != restores || h.bkRows("aws_backup_selections") != 1 {
		t.Fatal("a denied call changed state")
	}
	for _, op := range awsBackup.Ops {
		if op.Handle != nil && !seen[op.Name] {
			t.Fatalf("%s is not covered", op.Name)
		}
	}
	// Allowed, every call succeeds in this order.
	for _, c := range s.calls() {
		if c.action == "DeleteBackupVault" || c.action == "DeleteBackupPlan" {
			continue
		}
		expect(t, h.bk(c.method, c.path, c.body), 200, "")
	}
}

func TestBackupOperationsReportStorageFaults(t *testing.T) {
	var calls []bkCall
	{
		h := newBackupHarness(t)
		calls = h.bkScene().calls()
	}
	for i := range calls {
		mode := faultReported
		if calls[i].method != "GET" {
			mode = faultAtomic
		}
		t.Run(calls[i].action, func(t *testing.T) {
			sweepFaultsMode(t, mode, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 123_000_000, time.UTC)}
				e, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin",
					Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{awsBackup, timestreamWrite})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = e
				c := h.bkScene().calls()[i]
				if c.action == "DeleteBackupVault" {
					expect(t, h.bk("PUT", "/backup-vaults/empty", map[string]any{}), 200, "")
					c.path = "/backup-vaults/empty"
				}
				if c.action == "DeleteBackupPlan" {
					c.path = "/backup/plans/" + h.bkPlan("empty", "vault-a")
				}
				var body []byte
				if c.body != nil {
					body, _ = json.Marshal(c.body)
				}
				return func(ctx context.Context) error {
					req := httptest.NewRequest(c.method, c.path, strings.NewReader(string(body))).WithContext(ctx)
					sign(req, "backup", "us-east-1")
					recorder := httptest.NewRecorder()
					e.ServeHTTP(recorder, req)
					if recorder.Code != 200 {
						return fmt.Errorf("status %d: %s", recorder.Code, recorder.Body.String())
					}
					return nil
				}
			})
		})
	}
}

func TestBackupPlanRulesRoundTripAndQuotas(t *testing.T) {
	h := newBackupHarness(t)
	h.bkVault("vault-a")
	rule := map[string]any{"RuleName": "full", "TargetBackupVaultName": "vault-a", "ScheduleExpression": "cron(0 5 ? * MON *)", "ScheduleExpressionTimezone": "Asia/Tokyo",
		"StartWindowMinutes": 120, "CompletionWindowMinutes": 600, "Lifecycle": map[string]any{"MoveToColdStorageAfterDays": 7, "DeleteAfterDays": 97},
		"RecoveryPointTags": map[string]any{"k": "v"}, "EnableContinuousBackup": false}
	created := h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("full", "vault-a", rule)})
	expect(t, created, 200, "")
	id := str(created.body["BackupPlanId"])
	got := h.bk("GET", "/backup/plans/"+id+"/", nil).body["BackupPlan"].(map[string]any)
	stored := got["Rules"].([]any)[0].(map[string]any)
	for k, v := range rule {
		want, _ := json.Marshal(v)
		have, _ := json.Marshal(stored[k])
		if string(want) != string(have) {
			t.Fatalf("%s: %s != %s", k, have, want)
		}
	}
	// What GetBackupPlan returns is accepted back by UpdateBackupPlan.
	delete(stored, "RuleId")
	expect(t, h.bk("POST", "/backup/plans/"+id, map[string]any{"BackupPlan": got}), 200, "")
	for name, c := range map[string]map[string]any{
		"plan name":    {"BackupPlan": bkPlanInput("bad name", "vault-a")},
		"creator":      {"BackupPlan": bkPlanInput("ok", "vault-a"), "CreatorRequestId": "bad id"},
		"plan tags":    {"BackupPlan": bkPlanInput("ok", "vault-a"), "BackupPlanTags": map[string]any{"aws:k": "v"}},
		"air gapped":   {"BackupPlan": bkPlanInput("ok", "vault-a", map[string]any{"RuleName": "r", "TargetBackupVaultName": "vault-a", "TargetLogicallyAirGappedBackupVaultArn": "arn:aws:backup:us-east-1:000000000000:backup-vault:l"})},
		"completion":   {"BackupPlan": bkPlanInput("ok", "vault-a", map[string]any{"RuleName": "r", "TargetBackupVaultName": "vault-a", "CompletionWindowMinutes": 52560001})},
		"point tags":   {"BackupPlan": bkPlanInput("ok", "vault-a", map[string]any{"RuleName": "r", "TargetBackupVaultName": "vault-a", "RecoveryPointTags": map[string]any{"": "v"}})},
		"scan setting": {"BackupPlan": map[string]any{"BackupPlanName": "ok", "Rules": []any{map[string]any{"RuleName": "r", "TargetBackupVaultName": "vault-a"}}, "ScanSettings": []any{map[string]any{"MalwareScanner": "GUARDDUTY"}}}},
	} {
		if r := h.bk("PUT", "/backup/plans/", c); r.status != 400 || r.code() != "InvalidParameterValueException" {
			t.Fatalf("%s: %s", name, r.raw)
		}
	}
	// Tagging a new plan needs backup:TagResource on it, and only when tags are given.
	h.policy.deny["backup:TagResource"] = true
	expect(t, h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("tagged", "vault-a"), "BackupPlanTags": map[string]any{"k": "v"}}), 403, "AccessDeniedException")
	expect(t, h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("untagged", "vault-a")}), 200, "")
	delete(h.policy.deny, "backup:TagResource")
	other := h.bkPlan("other", "vault-a")
	expect(t, h.bk("POST", "/backup/plans/"+other, map[string]any{"BackupPlan": bkPlanInput("full", "vault-a")}), 400, "InvalidParameterValueException")
	expect(t, h.bk("POST", "/backup/plans/00000000-0000-4000-8000-000000000000", map[string]any{"BackupPlan": bkPlanInput("x", "vault-a")}), 400, "ResourceNotFoundException")
	// 2,000 versions per plan.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_backup_plan_versions SELECT plan_arn, 'v'||i, plan, created_ms, seq+i FROM n, aws_backup_plan_versions WHERE plan_arn=?`,
		bkVersionsPerPlan-1, "arn:aws:backup:us-east-1:000000000000:backup-plan:"+other); err != nil {
		t.Fatal(err)
	}
	// UpdateBackupPlan models no LimitExceededException; its validation exception reports the quota.
	expect(t, h.bk("POST", "/backup/plans/"+other, map[string]any{"BackupPlan": bkPlanInput("other", "vault-a")}), 400, "InvalidParameterValueException")
	// 300 backup plans per Region.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_catalog_resources SELECT service,region,kind,parent,id||'-'||i,name||'-'||i,arn||'-'||i,document,tags,seq+1000+i,1 FROM n, aws_catalog_resources WHERE arn=?`,
		bkPlansPerRegion-3, "arn:aws:backup:us-east-1:000000000000:backup-plan:"+other); err != nil {
		t.Fatal(err)
	}
	expect(t, h.bk("PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("one-more", "vault-a")}), 400, "LimitExceededException")
	expect(t, h.bkIn("ap-northeast-1", "PUT", "/backup-vaults/vault-a", map[string]any{}), 200, "")
	expect(t, h.bkIn("ap-northeast-1", "PUT", "/backup/plans/", map[string]any{"BackupPlan": bkPlanInput("one-more", "vault-a")}), 200, "")
	page := h.bk("GET", "/backup/plans/?maxResults=250", nil)
	rest := h.bk("GET", "/backup/plans/?maxResults=250&nextToken="+str(page.body["NextToken"]), nil)
	if len(page.body["BackupPlansList"].([]any))+len(rest.body["BackupPlansList"].([]any)) != bkPlansPerRegion || rest.body["NextToken"] != nil {
		t.Fatalf("plan pages: %s", rest.raw)
	}
}

func TestBackupSelectionConditionLimits(t *testing.T) {
	h := newBackupHarness(t)
	h.bkVault("vault-a")
	id := h.bkPlan("p", "vault-a")
	cond := func(n int, key string) []any {
		out := []any{}
		for i := range n {
			out = append(out, map[string]any{"ConditionKey": fmt.Sprint(key, i), "ConditionValue": "v"})
		}
		return out
	}
	tags := func(n int) []any {
		out := []any{}
		for i := range n {
			out = append(out, map[string]any{"ConditionType": "STRINGEQUALS", "ConditionKey": fmt.Sprint("k", i), "ConditionValue": "v"})
		}
		return out
	}
	long := []any{}
	for i := range 500 {
		long = append(long, fmt.Sprintf("arn:aws:timestream:us-east-1:000000000000:database/%0120d/table/t%d", i, i))
	}
	for name, selection := range map[string]map[string]any{
		"31 tags":       {"ListOfTags": tags(31)},
		"empty key":     {"ListOfTags": []any{map[string]any{"ConditionType": "STRINGEQUALS", "ConditionKey": "", "ConditionValue": "v"}}},
		"no value":      {"Conditions": map[string]any{"StringEquals": []any{map[string]any{"ConditionKey": "aws:ResourceTag/k"}}}},
		"31 conditions": {"Conditions": map[string]any{"StringEquals": cond(16, "aws:ResourceTag/a"), "StringNotLike": cond(15, "aws:ResourceTag/b")}},
		"64 KiB":        {"Resources": long},
		"501 resources": {"NotResources": append(long[:500:500], "arn:aws:timestream:us-east-1:000000000000:database/d/table/t")},
	} {
		selection["SelectionName"], selection["IamRoleArn"] = "s", bkRole
		if r := h.bk("PUT", "/backup/plans/"+id+"/selections/", map[string]any{"BackupSelection": selection}); r.status != 400 || r.code() != "InvalidParameterValueException" {
			t.Fatalf("%s: %s", name, r.raw)
		}
	}
	expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", map[string]any{"BackupSelection": map[string]any{"SelectionName": "c", "IamRoleArn": bkRole,
		"ListOfTags": tags(30), "Conditions": map[string]any{"StringEquals": cond(15, "aws:ResourceTag/a"), "StringNotEquals": cond(15, "aws:ResourceTag/b")}}}), 200, "")
	// A selection whose only tag rule is a condition counts toward the 10 tag-based selections.
	for i := range 9 {
		expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", map[string]any{"BackupSelection": map[string]any{"SelectionName": fmt.Sprint("c", i), "IamRoleArn": bkRole,
			"Conditions": map[string]any{"StringLike": cond(1, "aws:ResourceTag/x")}}}), 200, "")
	}
	expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", map[string]any{"BackupSelection": map[string]any{"SelectionName": "c10", "IamRoleArn": bkRole,
		"Conditions": map[string]any{"StringLike": cond(1, "aws:ResourceTag/x")}}}), 400, "LimitExceededException")
	expect(t, h.bk("PUT", "/backup/plans/"+id+"/selections/", map[string]any{"BackupSelection": map[string]any{"SelectionName": "plain", "IamRoleArn": bkRole,
		"Conditions": map[string]any{"StringLike": []any{}}}}), 200, "")
}

func TestBackupBudgetsAndTimestreamLimitsRefuseWithoutChange(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 2)
	h.bkVault("vault-a")
	tags := map[string]any{}
	for i := range 51 {
		tags[fmt.Sprint("k", i)] = "v"
	}
	expect(t, h.bkBackup("vault-a", source, map[string]any{"RecoveryPointTags": tags}), 400, "InvalidParameterValueException")
	expect(t, h.bk("GET", "/backup-vaults/?vaultType=LOGICALLY_AIR_GAPPED_BACKUP_VAULT", nil), 200, "")
	if r := h.bk("GET", "/backup-vaults/?vaultType=LOGICALLY_AIR_GAPPED_BACKUP_VAULT", nil); len(r.body["BackupVaultList"].([]any)) != 0 {
		t.Fatalf("vault type: %s", r.raw)
	}
	point := str(h.bkBackup("vault-a", source, nil).body["RecoveryPointArn"])
	// 16,384 backed-up records per team.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_backup_rp_records SELECT ?, i, '{}', 'm', 'BIGINT', '1', 1 FROM n`, bkRecordRowsPerTeam-3, point); err != nil {
		t.Fatal(err)
	}
	expect(t, h.bkBackup("vault-a", source, nil), 400, "LimitExceededException")
	if _, err := h.db.Exec("DELETE FROM aws_backup_rp_records WHERE measure='m'"); err != nil {
		t.Fatal(err)
	}
	// 10,000 job records and 10,000 idempotency tokens per team.
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_backup_jobs(id,region,job,vault,resource_arn,resource_type,state,created_ms,completed_ms) SELECT 'j'||i,'us-east-1','{}','v','r','Timestream','COMPLETED',?,? FROM n`,
		bkJobRowsPerTeam, h.now.UnixMilli(), h.now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	expect(t, h.bkBackup("vault-a", source, nil), 400, "LimitExceededException")
	expect(t, h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "Metadata": map[string]any{"DatabaseName": "db", "TableName": "copy"}}), 400, "InvalidParameterValueException")
	if _, err := h.db.Exec("DELETE FROM aws_backup_jobs WHERE vault='v'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.bkBackup("vault-a", source, map[string]any{"IdempotencyToken": "real"}), 200, "")
	if _, err := h.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<?)
		INSERT INTO aws_backup_tokens SELECT 'us-east-1','StartBackupJob','t'||i,'f','{}',? FROM n`, maxIdempotencyRows-1, h.now.Unix()); err != nil {
		t.Fatal(err)
	}
	expect(t, h.bkBackup("vault-a", source, map[string]any{"IdempotencyToken": "new"}), 400, "LimitExceededException")
	if _, err := h.db.Exec("UPDATE aws_backup_tokens SET result='[' WHERE token='real'"); err != nil {
		t.Fatal(err)
	}
	expect(t, h.bkBackup("vault-a", source, map[string]any{"IdempotencyToken": "real"}), 500, "")
	if _, err := h.db.Exec("DELETE FROM aws_backup_tokens"); err != nil {
		t.Fatal(err)
	}
	// 100 tables per Timestream database: the restore fails and creates nothing.
	for i := range 99 {
		h.bkTable("db", fmt.Sprint("t", i), 0)
	}
	r := h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "Metadata": map[string]any{"DatabaseName": "db", "TableName": "copy"}})
	expect(t, r, 200, "")
	if job := h.bk("GET", "/restore-jobs/"+str(r.body["RestoreJobId"]), nil); job.body["Status"] != "FAILED" || !strings.Contains(str(job.body["StatusMessage"]), "100 tables") {
		t.Fatalf("table limit: %s", job.raw)
	}
}

func TestBackupRestoreMetadataRoundTripsTheTableConfiguration(t *testing.T) {
	h := newBackupHarness(t)
	expect(t, h.json1("timestream-write", "CreateDatabase", map[string]any{"DatabaseName": "db"}), 200, "")
	writes := map[string]any{"EnableMagneticStoreWrites": true, "MagneticStoreRejectedDataLocation": map[string]any{"S3Configuration": map[string]any{"BucketName": "rejected", "EncryptionOption": "SSE_S3"}}}
	schema := map[string]any{"CompositePartitionKey": []any{map[string]any{"Type": "DIMENSION", "Name": "host", "EnforcementInRecord": "OPTIONAL"}}}
	expect(t, h.json1("timestream-write", "CreateTable", map[string]any{"DatabaseName": "db", "TableName": "mag",
		"RetentionProperties":          map[string]any{"MemoryStoreRetentionPeriodInHours": 24, "MagneticStoreRetentionPeriodInDays": 30},
		"MagneticStoreWriteProperties": writes, "Schema": schema}), 200, "")
	h.bkVault("vault-a")
	point := str(h.bkBackup("vault-a", "arn:aws:timestream:us-east-1:000000000000:database/db/table/mag", nil).body["RecoveryPointArn"])
	metadata := h.bk("GET", "/backup-vaults/vault-a/recovery-points/"+bkPath(point)+"/restore-metadata", nil)
	got := metadata.body["RestoreMetadata"].(map[string]any)
	wantWrites, _ := json.Marshal(writes)
	if got["EnableMagneticStoreWrites"] != "true" || got["MagneticStoreWriteProperties"] != string(wantWrites) || got["MemoryStoreRetentionPeriodInHours"] != "24" ||
		got["MagneticStoreRetentionPeriodInDays"] != "30" || metadata.body["ResourceType"] != "Timestream" {
		t.Fatalf("metadata: %s", metadata.raw)
	}
	table := func(name string) map[string]any {
		t.Helper()
		r := h.json1("timestream-write", "DescribeTable", map[string]any{"DatabaseName": "db", "TableName": name})
		expect(t, r, 200, "")
		return r.body["Table"].(map[string]any)
	}
	same := func(name, key string, want any) {
		t.Helper()
		a, _ := json.Marshal(table(name)[key])
		b, _ := json.Marshal(want)
		if string(a) != string(b) {
			t.Fatalf("%s %s: %s, want %s", name, key, a, b)
		}
	}
	restore := func(metadata map[string]any) {
		t.Helper()
		r := h.bk("PUT", "/restore-jobs", map[string]any{"RecoveryPointArn": point, "Metadata": metadata, "ResourceType": "Timestream"})
		expect(t, r, 200, "")
		if job := h.bk("GET", "/restore-jobs/"+str(r.body["RestoreJobId"]), nil); job.body["Status"] != "COMPLETED" {
			t.Fatalf("restore: %s", job.raw)
		}
	}
	// The returned metadata with a new TableName restores the table configuration.
	input := map[string]any{"TableName": "mag2"}
	for k, v := range got {
		if k != "TableName" {
			input[k] = v
		}
	}
	restore(input)
	same("mag2", "MagneticStoreWriteProperties", writes)
	same("mag2", "Schema", schema)
	same("mag2", "RetentionProperties", map[string]any{"MagneticStoreRetentionPeriodInDays": 30, "MemoryStoreRetentionPeriodInHours": 24})
	// Without either key the backed-up properties are kept; the flag alone keeps the location.
	restore(map[string]any{"DatabaseName": "db", "TableName": "mag3"})
	same("mag3", "MagneticStoreWriteProperties", writes)
	restore(map[string]any{"DatabaseName": "db", "TableName": "mag4", "EnableMagneticStoreWrites": "false"})
	same("mag4", "MagneticStoreWriteProperties", map[string]any{"EnableMagneticStoreWrites": false, "MagneticStoreRejectedDataLocation": writes["MagneticStoreRejectedDataLocation"]})
	same("mag4", "Schema", schema)
}

func TestBackupCreatesWithTagsNeedTagResource(t *testing.T) {
	h := newBackupHarness(t)
	creates := []struct {
		name, method, path string
		tagged, plain      map[string]any
		arn                string
	}{
		{"vault", "PUT", "/backup-vaults/", map[string]any{"BackupVaultTags": map[string]any{"k": "v"}}, map[string]any{}, "arn:aws:backup:us-east-1:000000000000:backup-vault:"},
		{"framework", "POST", "/audit/frameworks", map[string]any{"FrameworkControls": []any{map[string]any{"ControlName": "BACKUP_RECOVERY_POINT_ENCRYPTED"}}, "FrameworkTags": map[string]any{"k": "v"}},
			map[string]any{"FrameworkControls": []any{map[string]any{"ControlName": "BACKUP_RECOVERY_POINT_ENCRYPTED"}}}, "arn:aws:backup:us-east-1:000000000000:framework:"},
		{"report", "POST", "/audit/report-plans", map[string]any{"ReportDeliveryChannel": map[string]any{"S3BucketName": "b"}, "ReportSetting": map[string]any{"ReportTemplate": "BACKUP_JOB_REPORT"}, "ReportPlanTags": map[string]any{"k": "v"}},
			map[string]any{"ReportDeliveryChannel": map[string]any{"S3BucketName": "b"}, "ReportSetting": map[string]any{"ReportTemplate": "BACKUP_JOB_REPORT"}}, "arn:aws:backup:us-east-1:000000000000:report-plan:"},
	}
	send := func(i int, name string, input map[string]any) reply {
		c := creates[i]
		body := map[string]any{}
		for k, v := range input {
			body[k] = v
		}
		path := c.path
		switch c.name {
		case "vault":
			path += name
		case "framework":
			body["FrameworkName"] = name
		case "report":
			body["ReportPlanName"] = name
		}
		return h.bk(c.method, path, body)
	}
	for i, c := range creates {
		rows := h.bkCatalogRows()
		h.policy.deny["backup:TagResource"] = true
		expect(t, send(i, "denied_"+c.name, c.tagged), 403, "AccessDeniedException")
		delete(h.policy.deny, "backup:TagResource")
		h.bkImplicit("backup:TagResource")
		expect(t, send(i, "implicit_"+c.name, c.tagged), 403, "AccessDeniedException")
		// Without tags no TagResource decision is needed.
		expect(t, send(i, "plain_"+c.name, c.plain), 200, "")
		h.engine.cfg.Authorize = h.policy.authorize
		if h.bkCatalogRows() != rows+1 {
			t.Fatalf("%s: a denied create was stored", c.name)
		}
		h.policy.calls = nil
		expect(t, send(i, "tagged_"+c.name, c.tagged), 200, "")
		if len(h.policy.calls) != 2 || !strings.Contains(h.policy.calls[1], "backup:TagResource "+c.arn+"tagged_"+c.name) {
			t.Fatalf("%s checked %v", c.name, h.policy.calls)
		}
	}
}

func TestBackupCopiesOnlyRecordsTheTableStillHolds(t *testing.T) {
	h := newBackupHarness(t)
	source := h.bkTable("db", "tbl", 1)
	var seq int64
	if err := h.db.QueryRow("SELECT seq FROM aws_catalog_resources WHERE arn=?", source).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	now := h.now.UnixNano()
	window := int64(6 * time.Hour)
	// One record past its expiry with a recent time, and one older than the
	// memory window whose expiry has not been rewritten yet.
	for _, r := range []struct {
		stamp, expires int64
		host           string
	}{{now - int64(time.Minute), now, "expired"}, {now - window, now + int64(time.Hour), "outside"}} {
		if _, err := h.db.Exec("INSERT INTO aws_timestream_records VALUES(?,?,?,?,?,?,?,?)", seq, r.stamp, `{"host":"`+r.host+`"}`, "cpu", "BIGINT", "1", 1, r.expires); err != nil {
			t.Fatal(err)
		}
	}
	h.bkVault("vault-a")
	point := str(h.bkBackup("vault-a", source, nil).body["RecoveryPointArn"])
	rows, err := h.db.Query("SELECT dims FROM aws_backup_rp_records WHERE rp_arn=?", point)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var kept []string
	for rows.Next() {
		var dims string
		if err := rows.Scan(&dims); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, dims)
	}
	if len(kept) != 1 || strings.Contains(kept[0], "expired") || strings.Contains(kept[0], "outside") {
		t.Fatalf("backed up %v", kept)
	}
	if size := h.bk("GET", "/backup-vaults/vault-a/recovery-points/"+bkPath(point), nil).body["BackupSizeInBytes"]; size != json.Number(fmt.Sprint(len(kept[0])+len("cpu")+len("0")+16)) {
		t.Fatalf("size %v", size)
	}
}
