package catalog

import (
	"context"
	"strings"
	"testing"
)

const chatbotDeclaredJSON = `{"SlackWorkspaces":[{"SlackTeamId":"T0LOCAL","SlackTeamName":"Local 班"}],
 "ConfiguredTeams":[{"TenantId":"11111111-1111-4111-8111-111111111111","TeamId":"22222222-2222-4222-8222-222222222222","TeamName":"Ops"}]}`

// Slack and Teams channels are configured only in what the operator declared,
// carry their guardrail policies, receive local notifications and link custom
// actions; deleting either end removes the link.
func TestChatbotChannelsNeedADeclaredWorkspaceAndLinkCustomActions(t *testing.T) {
	h := newHarness(t, chatbot)
	chatbotSinkTables(t, h)
	post := func(path string, input map[string]any, status int, code string) map[string]any {
		t.Helper()
		r := h.rest("chatbot", "POST", path, input)
		expect(t, r, status, code)
		return r.body
	}
	topic := "arn:aws:sns:us-east-1:000000000000:alerts"
	role := "arn:aws:iam::000000000000:role/chat"
	slack := map[string]any{"ConfigurationName": "ops", "SlackTeamId": "T0LOCAL", "SlackChannelId": "C01", "SlackChannelName": "ops", "IamRoleArn": role, "SnsTopicArns": []any{topic}}
	post("/create-slack-channel-configuration", slack, 400, "InvalidRequestException")

	// The next start declares the workspace, on a database whose cleanup
	// trigger an earlier release wrote for Amazon Chime only.
	inject(t, h.db, `DROP TRIGGER aws_chatbot_deliveries_cleanup`, `CREATE TRIGGER aws_chatbot_deliveries_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='chatbot' AND OLD.kind='chimeWebhookConfiguration' BEGIN DELETE FROM aws_chatbot_deliveries WHERE config_arn=OLD.arn; END`)
	cfg := h.engine.cfg
	var err error
	if cfg.ChatbotWorkspaces, err = ParseChatbotWorkspaces([]byte(chatbotDeclaredJSON)); err != nil {
		t.Fatal(err)
	}
	if h.engine, err = New(h.db, cfg, []*Service{chatbot}); err != nil {
		t.Fatal(err)
	}
	if got := post("/describe-slack-workspaces", map[string]any{}, 200, "")["SlackWorkspaces"].([]any); len(got) != 1 || got[0].(map[string]any)["State"] != "ENABLED" {
		t.Fatalf("workspaces: %v", got)
	}
	h.decide("iam:PassRole", "explicitDeny")
	post("/create-slack-channel-configuration", slack, 403, "AccessDeniedException")
	h.decide("", "")
	created := post("/create-slack-channel-configuration", slack, 201, "")["ChannelConfiguration"].(map[string]any)
	slackARN := "arn:aws:chatbot::000000000000:chat-configuration/slack-channel/ops"
	if created["ChatConfigurationArn"] != slackARN || created["SlackTeamName"] != "Local 班" || created["GuardrailPolicyArns"].([]any)[0] != "arn:aws:iam::aws:policy/AdministratorAccess" {
		t.Fatalf("slack configuration: %v", created)
	}
	teams := map[string]any{"ConfigurationName": "ops", "TenantId": "33333333-3333-4333-8333-333333333333", "TeamId": "22222222-2222-4222-8222-222222222222",
		"ChannelId": "19%3aab%40thread.tacv2", "IamRoleArn": role, "SnsTopicArns": []any{topic}}
	post("/create-ms-teams-channel-configuration", teams, 400, "InvalidRequestException")
	teams["TenantId"] = "11111111-1111-4111-8111-111111111111"
	created = post("/create-ms-teams-channel-configuration", teams, 201, "")["ChannelConfiguration"].(map[string]any)
	teamsARN := created["ChatConfigurationArn"].(string)
	post("/create-ms-teams-channel-configuration", teams, 409, "ConflictException")

	update := map[string]any{"ChatConfigurationArn": slackARN, "SlackChannelId": "C02", "GuardrailPolicyArns": []any{"arn:aws:iam::aws:policy/aws-service-role/X"}}
	post("/update-slack-channel-configuration", update, 400, "InvalidParameterException")
	update["GuardrailPolicyArns"] = []any{"arn:aws:iam::aws:policy/ReadOnlyAccess"}
	changed := post("/update-slack-channel-configuration", update, 200, "")["ChannelConfiguration"].(map[string]any)
	if changed["SlackChannelName"] != nil || changed["GuardrailPolicyArns"].([]any)[0] != "arn:aws:iam::aws:policy/ReadOnlyAccess" {
		t.Fatalf("updated configuration: %v", changed)
	}

	if err := chatbotDeliver(t, h, topic, "m1"); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"slack-channel", "ms-teams-channel"} {
		if list, _, err := h.engine.ChatbotSinkList(context.Background(), kind, "ops"); err != nil || len(list) != 1 || list[0].Message != "body m1" {
			t.Fatalf("%s notifications: %v %v", kind, list, err)
		}
	}

	action := func(name string) string {
		return post("/create-custom-action", map[string]any{"ActionName": name, "Definition": map[string]any{"CommandText": "echo"}}, 201, "")["CustomActionArn"].(string)
	}
	link := func(config, action string) map[string]any {
		return map[string]any{"ChatConfiguration": config, "Resource": action}
	}
	one, two := action("one"), action("two")
	h.decide("chatbot:AssociateToConfiguration", "implicitDeny")
	post("/associate-to-configuration", link(slackARN, one), 403, "AccessDeniedException")
	h.decide("", "")
	h.policy.calls = nil
	for _, pair := range []map[string]any{link(slackARN, one), link(slackARN, one), link(slackARN, two), link(teamsARN, two)} {
		post("/associate-to-configuration", pair, 201, "")
	}
	if calls := strings.Join(h.policy.calls[:2], "\n"); !strings.Contains(calls, slackARN) || !strings.Contains(calls, one) {
		t.Fatalf("both resources are not authorized: %s", calls)
	}
	page := post("/list-associations", map[string]any{"ChatConfiguration": slackARN, "MaxResults": 1}, 200, "")
	rest := post("/list-associations", map[string]any{"ChatConfiguration": slackARN, "NextToken": page["NextToken"]}, 200, "")
	if page["Associations"].([]any)[0].(map[string]any)["Resource"] != one || len(rest["Associations"].([]any)) != 1 || rest["NextToken"] != nil {
		t.Fatalf("pages: %v %v", page, rest)
	}
	post("/disassociate-from-configuration", link(slackARN, one), 204, "")
	post("/disassociate-from-configuration", link(slackARN, one), 400, "InvalidRequestException")
	post("/associate-to-configuration", link("arn:aws:chatbot::000000000000:chat-configuration/chime-webhook/x", one), 400, "InvalidRequestException")
	post("/delete-custom-action", map[string]any{"CustomActionArn": two}, 204, "")
	post("/associate-to-configuration", link(teamsARN, one), 201, "")
	post("/delete-ms-teams-channel-configuration", map[string]any{"ChatConfigurationArn": teamsARN}, 204, "")
	post("/delete-slack-channel-configuration", map[string]any{"ChatConfigurationArn": slackARN}, 204, "")
	var left int
	if err := h.db.QueryRow(`SELECT (SELECT count(*) FROM aws_chatbot_associations)+(SELECT count(*) FROM aws_chatbot_deliveries)`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("deleting both ends left %d rows: %v", left, err)
	}
	for _, bad := range []string{`{"slackWorkspaces":[]}`, `{"SlackWorkspaces":[{"SlackTeamId":"t","SlackTeamName":"x"}]}`, `{"ConfiguredTeams":[{"TeamId":"22222222-2222-4222-8222-222222222222"}]}`} {
		if _, err := ParseChatbotWorkspaces([]byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}
