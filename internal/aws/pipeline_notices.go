package aws

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

const noticeService = "codestar-notifications.amazonaws.com"

// noticeTypes are the event types of a pipeline, in "Events for notification
// rules on pipelines".
var noticeTypes = func() (types []string) {
	const prefix = "codepipeline-pipeline-"
	for kind, states := range map[string][]string{
		"action-execution":   {"succeeded", "failed", "canceled", "started"},
		"stage-execution":    {"started", "succeeded", "resumed", "canceled", "failed"},
		"pipeline-execution": {"failed", "canceled", "started", "resumed", "succeeded", "superseded"},
		"manual-approval":    {"failed", "needed", "succeeded"},
	} {
		for _, state := range states {
			types = append(types, prefix+kind+"-"+state)
		}
	}
	return types
}()

// noticeType is the event type of an event, which can be unknown to AWS.
func noticeType(event catalog.PipelineEvent) string {
	kind, state := strings.ToLower(strings.Fields(event.DetailType)[1]), strings.ToLower(event.State)
	if event.Category != "Approval" {
		return "codepipeline-pipeline-" + kind + "-execution-" + state
	}
	if state == "started" {
		state = "needed"
	}
	return "codepipeline-pipeline-manual-approval-" + state
}

// PipelineNotices are the notification rules that stacks of the AWS Emulator
// have for pipelines of Tenka. The emulator does not serve AWS CodeStar
// Notifications.
type PipelineNotices struct{ db *sql.DB }

// pipelineNotice is one rule. Stack and Resource name what CloudFormation made it
// for.
type pipelineNotice struct {
	ARN, Name, Pipeline string `json:"-"`
	Stack, Resource     string `json:"-"`
	DetailType          string
	Enabled             bool
	Events, Topics      []string
	Tags                map[string]string
}

func newPipelineNotices(db *sql.DB) (*PipelineNotices, error) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS aws_pipeline_notices(
 seq INTEGER PRIMARY KEY AUTOINCREMENT, arn TEXT NOT NULL UNIQUE, region TEXT NOT NULL, name TEXT NOT NULL,
 pipeline TEXT NOT NULL, stack TEXT NOT NULL, resource TEXT NOT NULL, rule TEXT NOT NULL,
 UNIQUE(region,name), UNIQUE(stack,resource,pipeline))`)
	return &PipelineNotices{db}, err
}

func (n *PipelineNotices) of(ctx context.Context, where string, values ...any) (found []pipelineNotice, err error) {
	rows, err := n.db.QueryContext(ctx, "SELECT arn,name,pipeline,stack,resource,rule FROM aws_pipeline_notices WHERE "+where+" ORDER BY seq", values...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var one pipelineNotice
		var rule string
		if err := rows.Scan(&one.ARN, &one.Name, &one.Pipeline, &one.Stack, &one.Resource, &rule); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(rule), &one); err != nil {
			return nil, err
		}
		found = append(found, one)
	}
	return found, rows.Err()
}

func (n *PipelineNotices) save(ctx context.Context, one pipelineNotice) error {
	rule, err := json.Marshal(one)
	if err != nil {
		return err
	}
	_, err = n.db.ExecContext(ctx, `INSERT INTO aws_pipeline_notices(arn,region,name,pipeline,stack,resource,rule) VALUES(?,?,?,?,?,?,?)
 ON CONFLICT(arn) DO UPDATE SET name=excluded.name,rule=excluded.rule`, one.ARN, strings.Split(one.ARN, ":")[3], one.Name, one.Pipeline, one.Stack, one.Resource, string(rule))
	return err
}

const (
	createsNotice = "CreateNotificationRule"
	updatesNotice = "UpdateNotificationRule"
	deletesNotice = "DeleteNotificationRule"
)

var noticeName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func invalidNotice(field, reason provision.Word) error {
	return provision.NewFault(createsNotice, field, reason)
}

func parseNotice(properties json.RawMessage) (wanted pipelineNotice, err error) {
	var stated struct {
		Name, Resource, DetailType, Status string
		EventTypeIds                       []string
		Targets                            []struct{ TargetType, TargetAddress string }
		Tags                               map[string]string
	}
	if json.Unmarshal(properties, &stated) != nil {
		return wanted, invalidNotice("ResourceProperties", "invalid properties of a notification rule")
	}
	wanted = pipelineNotice{Name: stated.Name, Pipeline: stated.Resource, DetailType: stated.DetailType, Enabled: stated.Status != "DISABLED", Events: stated.EventTypeIds, Tags: stated.Tags}
	switch {
	case !noticeName.MatchString(stated.Name):
		return wanted, invalidNotice("Name", "invalid name of a notification rule")
	case stated.DetailType != "BASIC" && stated.DetailType != "FULL":
		return wanted, invalidNotice("DetailType", "the detail type is BASIC or FULL")
	case !slices.Contains([]string{"", "ENABLED", "DISABLED"}, stated.Status):
		return wanted, invalidNotice("Status", "the status is ENABLED or DISABLED")
	case len(stated.EventTypeIds) == 0 || slices.ContainsFunc(stated.EventTypeIds, func(id string) bool { return !slices.Contains(noticeTypes, id) }):
		return wanted, invalidNotice("EventTypeIds", "the simulator knows the event types of pipelines only")
	case len(stated.Targets) > 10:
		return wanted, invalidNotice("Targets", "a notification rule has at most 10 targets")
	}
	for _, target := range stated.Targets {
		if target.TargetType != "SNS" {
			return wanted, invalidNotice("Targets", "the simulator sends notifications to SNS topics only")
		}
		if !slices.Contains(wanted.Topics, target.TargetAddress) {
			wanted.Topics = append(wanted.Topics, target.TargetAddress)
		}
	}
	return wanted, nil
}

// notificationRule creates, changes and deletes a notification rule of a stack.
// The ARN is the physical ID. Another pipeline needs another rule.
func (c *provisionChannel) notificationRule(ctx context.Context, region string, request customRequest) (string, map[string]any, error) {
	if c.notices == nil {
		return "", nil, invalidNotice("ResourceType", "Tenka does not serve CodePipeline")
	}
	status, _, err := c.asks(ctx, region, request)
	if err != nil {
		return "", nil, about(createsNotice, "StackId", err)
	}
	mine, err := c.notices.of(ctx, "stack=? AND resource=?", request.StackId, request.LogicalResourceId)
	if err != nil {
		return "", nil, err
	}
	if request.RequestType == "Delete" {
		return "", nil, c.deleteNotices(ctx, region, request, mine, status)
	}
	wanted, err := parseNotice(request.ResourceProperties)
	if err != nil {
		return "", nil, err
	}
	name, ok := strings.CutPrefix(wanted.Pipeline, "arn:aws:codepipeline:"+region+":"+localAccount+":")
	if !ok {
		return "", nil, invalidNotice("Resource", "the simulator has notification rules for pipelines of the same Region only")
	}
	pipeline, err := c.presentPipeline(ctx, region, name)
	if err != nil {
		return "", nil, err
	}
	// The rollback of a change can come when the pipeline is gone.
	if pipeline.arn == "" && !strings.Contains(status, "ROLLBACK") {
		return "", nil, invalidNotice("Resource", "the pipeline does not exist")
	}
	action, present := provision.Word(createsNotice), pipelineNotice{}
	wanted.Stack, wanted.Resource = request.StackId, request.LogicalResourceId
	for _, one := range mine {
		// It is the present rule, the one before a change that is undone, or the
		// work of an earlier delivery of this request.
		if one.Pipeline == wanted.Pipeline {
			action, present = updatesNotice, one
		}
	}
	if wanted.ARN = present.ARN; wanted.ARN == "" {
		var id [20]byte
		_, _ = rand.Read(id[:])
		wanted.ARN = fmt.Sprintf("arn:aws:codestar-notifications:%s:%s:notificationrule/%x", region, localAccount, id)
	}
	answer := map[string]any{"Arn": wanted.ARN}
	if present.same(wanted) {
		return wanted.ARN, answer, nil
	}
	taken, err := c.notices.of(ctx, "region=? AND name=? AND arn<>?", region, wanted.Name, wanted.ARN)
	if err != nil {
		return "", nil, err
	}
	if len(taken) != 0 {
		return "", nil, provision.NewFault(action, "Name", "a notification rule with this name already exists")
	}
	actions := []stackAction{{"codestar-notifications:" + action, wanted.ARN, map[string]string{"codestar-notifications:notificationsforresource": wanted.Pipeline}}}
	if len(wanted.Tags) != 0 && !reflect.DeepEqual(wanted.Tags, present.Tags) {
		actions = append(actions, stackAction{"codestar-notifications:TagResource", wanted.ARN, nil})
	}
	if err := c.allowAll(ctx, region, request, "Name", actions...); err != nil {
		return "", nil, err
	}
	for _, topic := range wanted.Topics {
		if !strings.HasPrefix(topic, "arn:aws:sns:"+region+":"+localAccount+":") {
			return "", nil, provision.NewFault(action, "Targets", "the topic is not in this account and Region")
		}
		if err := c.emulator.topicAllows(ctx, region, topic, serviceRequest{service: noticeService, source: wanted.ARN}); err != nil {
			return "", nil, provision.NewFault(action, "Targets", "the policy of the topic does not allow "+noticeService+" to publish")
		}
	}
	return wanted.ARN, answer, c.notices.save(ctx, wanted)
}

func (n pipelineNotice) same(other pipelineNotice) bool {
	a, _ := json.Marshal(n)
	b, _ := json.Marshal(other)
	return n.ARN == other.ARN && n.Name == other.Name && string(a) == string(b)
}

func (c *provisionChannel) deleteNotices(ctx context.Context, region string, request customRequest, mine []pipelineNotice, status string) error {
	// If the creation failed or an update is undone, the emulator sends a name of
	// its own. A stack that goes keeps no rule. Otherwise the last one of two rules
	// is the one that the update made.
	unknown := !strings.HasPrefix(request.PhysicalResourceId, "arn:")
	for i, one := range mine {
		undone := unknown && strings.Contains(status, "ROLLBACK") && i > 0 && i == len(mine)-1
		if one.ARN != request.PhysicalResourceId && !undone && !(unknown && (status == "DELETE_IN_PROGRESS" || status == "ROLLBACK_IN_PROGRESS")) {
			continue
		}
		if err := c.allow(ctx, region, request, "codestar-notifications:"+deletesNotice, "PhysicalResourceId", one.ARN, nil); err != nil {
			return err
		}
		if _, err := c.notices.db.ExecContext(ctx, "DELETE FROM aws_pipeline_notices WHERE arn=?", one.ARN); err != nil {
			return err
		}
	}
	return nil
}
