package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Slack and Microsoft Teams channel configurations of Amazon Q Developer in
// chat applications (AWS Chatbot). AWS lets a channel be configured only in a
// workspace or team that was authorized through OAuth with the chat service.
// The simulator contacts no chat service: the operator declares synthetic
// workspaces and teams in a file named at start-up, and a channel
// configuration can only be created in one of them.

// ChatbotWorkspaces is the content of the operator's file. Its members are
// those of the DescribeSlackWorkspaces and ListMicrosoftTeamsConfiguredTeams
// answers. The zero value authorizes nothing.
type ChatbotWorkspaces struct {
	SlackWorkspaces []struct{ SlackTeamId, SlackTeamName string }
	ConfiguredTeams []struct{ TenantId, TeamId, TeamName string }
}

const chatbotFile = "Chatbot workspaces file"

var (
	chatbotFileKeys = map[string]bool{"SlackWorkspaces": true, "SlackTeamId": true, "SlackTeamName": true,
		"ConfiguredTeams": true, "TenantId": true, "TeamId": true, "TeamName": true}
	// The SlackTeamId and UUID patterns of the pinned model.
	chatbotSlackTeam = regexp.MustCompile(`^[0-9A-Z]{1,255}$`)
	chatbotUUID      = regexp.MustCompile(`^[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$`)
)

// LoadChatbotWorkspaces reads and validates the operator file; a file with any
// invalid content is refused whole.
func LoadChatbotWorkspaces(path string) (ChatbotWorkspaces, error) {
	data, err := readOperatorFile(chatbotFile, path, operatorFileLimit)
	if err != nil {
		return ChatbotWorkspaces{}, err
	}
	return ParseChatbotWorkspaces(data)
}

// ParseChatbotWorkspaces validates the document of the operator file.
func ParseChatbotWorkspaces(data []byte) (ChatbotWorkspaces, error) {
	var declared ChatbotWorkspaces
	err := coDecode(data, chatbotFileKeys, &declared)
	if err == nil {
		err = declared.validate()
	}
	if err != nil {
		return ChatbotWorkspaces{}, fmt.Errorf("%s is not valid: %w", chatbotFile, err)
	}
	return declared, nil
}

func (d ChatbotWorkspaces) validate() error {
	named := func(name string) bool {
		n := utf8.RuneCountInString(name)
		return n >= 1 && n <= 255 && !strings.ContainsFunc(name, unicode.IsControl)
	}
	seen := map[string]bool{}
	for i, w := range d.SlackWorkspaces {
		if !chatbotSlackTeam.MatchString(w.SlackTeamId) || !named(w.SlackTeamName) || seen[w.SlackTeamId] {
			return fmt.Errorf("SlackWorkspaces entry %d needs a SlackTeamId of digits and upper-case letters that no other entry has, and a SlackTeamName of 1 to 255 characters", i+1)
		}
		seen[w.SlackTeamId] = true
	}
	for i, t := range d.ConfiguredTeams {
		if !chatbotUUID.MatchString(t.TenantId) || !chatbotUUID.MatchString(t.TeamId) || !named(t.TeamName) || seen[t.TeamId] {
			return fmt.Errorf("ConfiguredTeams entry %d needs a TenantId UUID, a TeamId UUID that no other entry has, and a TeamName of 1 to 255 characters", i+1)
		}
		seen[t.TeamId] = true
	}
	return nil
}

// chatbotUnscoped is the IAM resource of the actions for which the service
// authorization reference lists no resource type.
func chatbotUnscoped(*request, string) string { return "*" }

// chatbotDeclared answers DescribeSlackWorkspaces and
// ListMicrosoftTeamsConfiguredTeams from the operator's file.
func chatbotDeclared(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	declared, member := q.e.cfg.ChatbotWorkspaces, "SlackWorkspaces"
	items := []ctItem{}
	add := func(value map[string]any) {
		value["State"] = "ENABLED"
		items = append(items, ctItem{int64(len(items) + 1), value})
	}
	if q.op.Name == "DescribeSlackWorkspaces" {
		for _, w := range declared.SlackWorkspaces {
			add(map[string]any{"SlackTeamId": w.SlackTeamId, "SlackTeamName": w.SlackTeamName})
		}
	} else {
		member = "ConfiguredTeams"
		for _, t := range declared.ConfiguredTeams {
			add(map[string]any{"TenantId": t.TenantId, "TeamId": t.TeamId, "TeamName": t.TeamName})
		}
	}
	return q.chatbotPage(items, fmt.Sprint(declared), member)
}

// chatbotPage answers one page of items; a token is bound to scope.
func (q *request) chatbotPage(items []ctItem, scope, member string) (map[string]any, error) {
	out := map[string]any{}
	if err := q.ctPage(items, scope, member, "NextToken", "MaxResults", 100, false, out); err != nil {
		return nil, err
	}
	return q.ctOutput(out)
}

// chatbotCreating authorizes the channel role of a new chat configuration and
// binds a channel to its declared workspace or team, whose name it stores. It
// runs after the create itself was authorized, so a denied caller cannot learn
// what is declared.
func (q *request) chatbotCreating(r row) error {
	if err := q.grafanaPassRole(r.Document["IamRoleArn"]); err != nil {
		return err
	}
	switch r.Kind {
	case "slackChannelConfiguration":
		for _, w := range q.e.cfg.ChatbotWorkspaces.SlackWorkspaces {
			if w.SlackTeamId == r.Document["SlackTeamId"] {
				r.Document["SlackTeamName"] = w.SlackTeamName
				return nil
			}
		}
		return Failure("InvalidRequestException", fmt.Sprintf("Slack workspace %v is not authorized with this account; the simulator operator declares workspaces with --chatbot-workspaces-file.", r.Document["SlackTeamId"]))
	case "teamsChannelConfiguration":
		for _, t := range q.e.cfg.ChatbotWorkspaces.ConfiguredTeams {
			if t.TeamId == r.Document["TeamId"] && t.TenantId == r.Document["TenantId"] {
				if r.Document["TeamName"] == nil {
					r.Document["TeamName"] = t.TeamName
				}
				return nil
			}
		}
		return Failure("InvalidRequestException", fmt.Sprintf("Microsoft Teams team %v of tenant %v is not authorized with this account; the simulator operator declares teams with --chatbot-workspaces-file.", r.Document["TeamId"], r.Document["TenantId"]))
	}
	return nil
}

// chatbotUpdating authorizes the role an update supplies. A configuration that
// moves to another channel without naming it loses the name of the old one:
// AWS would read the new name from the chat service.
func (q *request) chatbotUpdating(r row) error {
	for id, name := range map[string]string{"SlackChannelId": "SlackChannelName", "ChannelId": "ChannelName"} {
		if next, ok := q.input[id]; ok && next != r.Document[id] && q.input[name] == nil {
			delete(r.Document, name)
		}
	}
	return q.grafanaPassRole(q.input["IamRoleArn"])
}

// chatbotGuardrail is the GuardrailPolicyArn pattern of the pinned model
// without its lookahead and its {0,1023}, which RE2 cannot compile, so the
// shared validation drops the pattern. The shape's own maximum bounds the
// length, and chatbotGuardrails refuses what the lookahead refuses: AWS service
// role policies.
var chatbotGuardrail = regexp.MustCompile(`^arn:aws:iam:[A-Za-z0-9_/.-]{0,63}:[A-Za-z0-9_/.-]{0,63}:[A-Za-z0-9][A-Za-z0-9:_/+=,@.-]*$`)

func chatbotGuardrails(input map[string]any) error {
	policies, _ := input["GuardrailPolicyArns"].([]any)
	for _, policy := range policies {
		if arn, _ := policy.(string); !chatbotGuardrail.MatchString(arn) || strings.Contains(arn, "/aws-service-role/") {
			return invalid("GuardrailPolicyArns must hold IAM policy ARNs; AWS service role policies cannot be used as guardrail policies.")
		}
	}
	return nil
}

// An association links a custom action to a Slack or Microsoft Teams channel
// configuration. Its foreign keys remove it with either end.
const chatbotAssociationSchema = `CREATE TABLE IF NOT EXISTS aws_chatbot_associations(
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 config_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 action_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 UNIQUE(config_arn, action_arn))`

// chatbotStored checks that arn names a stored resource of one of the kinds.
func chatbotStored(db querier, arn, what string, kinds ...string) error {
	r, err := findARN(db, "chatbot", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !slices.Contains(kinds, r.Kind) {
		return &fault{kind: "notfound", message: fmt.Sprintf("%s is not a %s of this account.", arn, what)}
	}
	return err
}

func chatbotChannel(db querier, arn string) error {
	return chatbotStored(db, arn, "Slack or Microsoft Teams channel configuration", "slackChannelConfiguration", "teamsChannelConfiguration")
}

// chatbotAssociate serves AssociateToConfiguration and
// DisassociateFromConfiguration. Both need the action on both ARNs.
func chatbotAssociate(q *request) (map[string]any, error) {
	config, action := dataText(q.input["ChatConfiguration"]), dataText(q.input["Resource"])
	for _, arn := range []string{config, action} {
		if err := q.authorize(arn); err != nil {
			return nil, err
		}
	}
	err := q.commit(func(tx *sql.Tx) error {
		if err := chatbotChannel(tx, config); err != nil {
			return err
		}
		if err := chatbotStored(tx, action, "custom action", "customAction"); err != nil {
			return err
		}
		if q.op.Name == "AssociateToConfiguration" {
			_, err := tx.ExecContext(q.ctx, "INSERT INTO aws_chatbot_associations(config_arn,action_arn) VALUES(?,?) ON CONFLICT DO NOTHING", config, action)
			return err
		}
		result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_chatbot_associations WHERE config_arn=? AND action_arn=?", config, action)
		if err != nil {
			return err
		}
		if removed, err := result.RowsAffected(); err != nil || removed == 1 {
			return err
		}
		return &fault{kind: "notfound", message: fmt.Sprintf("%s is not associated with %s.", action, config)}
	})
	return map[string]any{}, err
}

func chatbotAssociations(q *request) (map[string]any, error) {
	config := dataText(q.input["ChatConfiguration"])
	if err := q.authorize(config); err != nil {
		return nil, err
	}
	if err := chatbotChannel(q.e.store.db, config); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT seq,action_arn FROM aws_chatbot_associations WHERE config_arn=? ORDER BY seq", config)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ctItem{}
	for rows.Next() {
		var seq int64
		var action string
		if err := rows.Scan(&seq, &action); err != nil {
			return nil, err
		}
		items = append(items, ctItem{seq, map[string]any{"Resource": action}})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return q.chatbotPage(items, config, "Associations")
}
