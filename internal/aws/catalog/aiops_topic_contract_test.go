package catalog

import (
	"slices"
	"testing"
)

func TestAIOpsMalformedTopicARNDoesNotStoreGroup(t *testing.T) {
	channel := func(arn string) map[string]any {
		return map[string]any{arn: []any{"arn:aws:chatbot::000000000000:chat-configuration/slack-channel/x"}}
	}
	for _, arn := range []string{
		"arn:aws:sns:us-east-1:badaccount:topic",
		"arn:aws:sqs:us-east-1:000000000000:queue:sns:",
		"arn:aws:sns::000000000000:topic",
		"arn:aws:sns:us-east-1:000000000000:topic/path",
		"arn:aws:sns:us-east-1:000000000000:topic:subscription",
	} {
		t.Run(arn, func(t *testing.T) {
			h := newHarness(t, aiopsGroup)
			created := h.rest("aiops", "POST", "/investigationGroups", map[string]any{
				"name": "group", "roleArn": "arn:aws:iam::000000000000:role/Investigations",
				"chatbotNotificationChannel": channel(arn),
			})
			listed := h.rest("aiops", "GET", "/investigationGroups", nil)
			expect(t, listed, 200, "")
			rows := listed.body["investigationGroups"].([]any)
			t.Logf("create status=%d, stored groups=%d", created.status, len(rows))
			expect(t, created, 400, "ValidationException")
			if len(rows) != 0 {
				t.Fatalf("malformed topic persisted %d groups", len(rows))
			}
		})
	}
	t.Run("valid-fifo-and-update-atomicity", func(t *testing.T) {
		h := newHarness(t, aiopsGroup)
		const good = "arn:aws:sns:us-east-1:000000000000:alerts_Example.fifo"
		const bad = "arn:aws:sns:us-east-1:badaccount:topic"
		created := h.rest("aiops", "POST", "/investigationGroups", map[string]any{
			"name": "group", "roleArn": "arn:aws:iam::000000000000:role/Investigations",
			"chatbotNotificationChannel": channel(good),
		})
		expect(t, created, 201, "")
		arn := str(created.body["arn"])
		path := "/investigationGroups/" + arn[len(arn)-16:]
		updated := h.rest("aiops", "PATCH", path, map[string]any{
			"chatbotNotificationChannel": channel(bad), "isCloudTrailEventHistoryEnabled": false,
		})
		got := h.rest("aiops", "GET", path, nil)
		expect(t, got, 200, "")
		m := got.body["chatbotNotificationChannel"].(map[string]any)
		t.Logf("update status=%d, mixed field=%v old topic present=%t", updated.status, got.body["isCloudTrailEventHistoryEnabled"], m[good] != nil)
		expect(t, updated, 400, "ValidationException")
		if got.body["isCloudTrailEventHistoryEnabled"] != true || m[good] == nil || m[bad] != nil {
			t.Fatal("rejected topic update modified stored metadata")
		}
	})
}

// TestAIOpsPassedRoleAndTagsNeedTheirOwnPermission checks the actions the
// service authorization reference lists beside the operation's own.
func TestAIOpsPassedRoleAndTagsNeedTheirOwnPermission(t *testing.T) {
	h := newHarness(t, aiopsGroup)
	const role, other = "arn:aws:iam::000000000000:role/Investigations", "arn:aws:iam::000000000000:role/Other"
	create := map[string]any{"name": "group", "roleArn": role, "tags": map[string]any{"team": "a"}}
	for _, denied := range []string{"aiops:CreateInvestigationGroup *", "iam:PassRole " + role, "aiops:TagResource"} {
		h.policy.deny = map[string]bool{denied: true}
		expect(t, h.rest("aiops", "POST", "/investigationGroups", create), 403, "AccessDeniedException")
	}
	h.policy.deny = nil
	h.policy.calls = nil
	if rows := h.rest("aiops", "GET", "/investigationGroups", nil).body["investigationGroups"].([]any); len(rows) != 0 {
		t.Fatalf("a refused create stored %v", rows)
	}
	if !slices.Contains(h.policy.calls, "simulator-admin aiops:ListInvestigationGroups *") {
		t.Fatalf("list authorized %v", h.policy.calls)
	}
	arn := str(h.rest("aiops", "POST", "/investigationGroups", create).body["arn"])
	path := "/investigationGroups/" + arn[len(arn)-16:]
	// The record always says which kind of key it names.
	const key = "arn:aws:kms:us-east-1:000000000000:key/k"
	for _, encryption := range []map[string]any{{}, {"kmsKeyId": key}, {"type": "CUSTOMER_MANAGED_KMS_KEY"}, {"type": "AWS_OWNED_KEY", "kmsKeyId": key}} {
		expect(t, h.rest("aiops", "PATCH", path, map[string]any{"encryptionConfiguration": encryption}), 400, "ValidationException")
	}
	h.policy.deny = map[string]bool{"iam:PassRole " + other: true}
	expect(t, h.rest("aiops", "PATCH", path, map[string]any{"roleArn": other}), 403, "AccessDeniedException")
	if got := h.rest("aiops", "GET", path, nil).body["roleArn"]; got != role {
		t.Fatalf("a refused update stored role %v", got)
	}
	expect(t, h.rest("aiops", "PATCH", path, map[string]any{"encryptionConfiguration": map[string]any{"type": "CUSTOMER_MANAGED_KMS_KEY", "kmsKeyId": key}}), 200, "")
	// A statement about the resource policy names the group itself.
	h.policy.deny = map[string]bool{"aiops:PutInvestigationGroupPolicy " + arn: true, "aiops:GetInvestigationGroupPolicy " + arn: true, "aiops:DeleteInvestigationGroupPolicy " + arn: true}
	for method, input := range map[string]any{"POST": map[string]any{"policy": "{}"}, "GET": nil, "DELETE": nil} {
		expect(t, h.rest("aiops", method, path+"/policy", input), 403, "AccessDeniedException")
	}
	// An update that sends no role passes none, and a create without tags tags nothing.
	h.policy.deny = map[string]bool{"iam:PassRole": true}
	expect(t, h.rest("aiops", "PATCH", path, map[string]any{"isCloudTrailEventHistoryEnabled": false}), 200, "")
	expect(t, h.rest("aiops", "DELETE", path, nil), 200, "")
	h.policy.deny = map[string]bool{"aiops:TagResource": true}
	expect(t, h.rest("aiops", "POST", "/investigationGroups", map[string]any{"name": "plain", "roleArn": role}), 201, "")
}
