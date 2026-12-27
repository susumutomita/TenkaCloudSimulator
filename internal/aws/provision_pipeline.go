package aws

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/provision"
)

// The operations of the CodePipeline API, and what they work on.
const (
	readsPipeline   = "GetPipeline"
	createsPipeline = "CreatePipeline"
	updatesPipeline = "UpdatePipeline"
	deletesPipeline = "DeletePipeline"
	startsPipeline  = "StartPipelineExecution"
	pipelineField   = "Name"
)

// pipelineProperties are the properties of AWS::CodePipeline::Pipeline that are
// no part of the declaration, and the declaration of the CodePipeline API.
type pipelineProperties struct {
	name        string
	restart     bool
	tags        map[string]string
	declaration map[string]any
}

var errPipelineProperties = provision.NewFault(createsPipeline, "ResourceProperties", "invalid properties of a pipeline")

// parsePipeline turns properties into a declaration, whose members have the same
// names with a small first letter.
func parsePipeline(properties json.RawMessage) (wanted pipelineProperties, err error) {
	var stated struct {
		Name                     string
		RestartExecutionOnUpdate looseValue
		Tags                     []struct{ Key, Value string }
		ArtifactStores           []struct {
			Region        string
			ArtifactStore any
		}
	}
	var all map[string]any
	if json.Unmarshal(properties, &stated) != nil || json.Unmarshal(properties, &all) != nil {
		return wanted, errPipelineProperties
	}
	for _, name := range []string{"Name", "RestartExecutionOnUpdate", "Tags", "ArtifactStores", "DisableInboundStageTransitions", "ServiceToken", "ServiceTimeout", "TenkaSeal"} {
		delete(all, name)
	}
	wanted.name, wanted.restart, wanted.tags = stated.Name, stated.RestartExecutionOnUpdate == "true", map[string]string{}
	for _, tag := range stated.Tags {
		wanted.tags[tag.Key] = tag.Value
	}
	declaration, err := pipelineMember("", all)
	if err != nil {
		return wanted, err
	}
	wanted.declaration = declaration.(map[string]any)
	if stated.ArtifactStores != nil {
		stores := map[string]any{}
		for _, one := range stated.ArtifactStores {
			if stores[one.Region], err = pipelineMember("", one.ArtifactStore); err != nil {
				return wanted, err
			}
		}
		wanted.declaration["artifactStores"] = stores
	}
	return wanted, nil
}

// pipelineMember converts one value. A custom resource gets every number as text.
func pipelineMember(name string, value any) (any, error) {
	var err error
	switch value := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(value))
		for key, one := range value {
			if name == "Configuration" {
				switch one.(type) {
				case string, bool, float64:
					result[key] = fmt.Sprint(one)
				default:
					return nil, errPipelineProperties
				}
				continue
			}
			if key == "" {
				return nil, errPipelineProperties
			}
			if result[strings.ToLower(key[:1])+key[1:]], err = pipelineMember(key, one); err != nil {
				return nil, err
			}
		}
		return result, nil
	case []any:
		result := make([]any, len(value))
		for i, one := range value {
			if result[i], err = pipelineMember(name, one); err != nil {
				return nil, err
			}
		}
		return result, nil
	case string:
		if name != "RunOrder" && name != "TimeoutInMinutes" {
			return value, nil
		}
		number, err := strconv.Atoi(value)
		if err != nil {
			return nil, errPipelineProperties
		}
		return float64(number), nil // as in an answer of the API
	}
	return value, nil
}

// newPipelineName is the name of a pipeline whose template states none. It is
// the same if the queue delivers a request again.
func newPipelineName(request customRequest) string {
	_, stack, _ := strings.Cut(request.StackId, ":stack/")
	stack, _, _ = strings.Cut(stack, "/")
	sum := sha256.Sum256([]byte(request.StackId + "\n" + request.LogicalResourceId + "\n" + request.RequestId))
	end := "-" + base32.StdEncoding.EncodeToString(sum[:])[:12]
	start := stack + "-" + request.LogicalResourceId
	return start[:min(len(start), 100-len(end))] + end
}

// presentPipeline is a pipeline that exists.
type presentPipeline struct {
	arn, name, version string
	created            time.Time
	declaration        map[string]any
	tags               map[string]string
}

// madeFor reports whether CloudFormation created the pipeline for a resource. It
// sets these tags, and no other caller can.
func (p presentPipeline) madeFor(request customRequest) bool {
	for key, value := range stackTags(request) {
		if p.tags[key] != value {
			return false
		}
	}
	return p.arn != ""
}

func stackTags(request customRequest) map[string]string {
	_, stack, _ := strings.Cut(request.StackId, ":stack/")
	stack, _, _ = strings.Cut(stack, "/")
	return map[string]string{"aws:cloudformation:stack-id": request.StackId, "aws:cloudformation:stack-name": stack, "aws:cloudformation:logical-id": request.LogicalResourceId}
}

func (p presentPipeline) attributes() map[string]any {
	return map[string]any{"Arn": p.arn, "Version": p.version}
}

// is reports whether the pipeline has this declaration already.
func (p presentPipeline) is(declaration map[string]any) bool {
	plain := func(declaration map[string]any) map[string]any {
		declaration = maps.Clone(declaration)
		delete(declaration, "version")
		if declaration["executionMode"] == nil {
			declaration["executionMode"] = "SUPERSEDED"
		}
		return declaration
	}
	return reflect.DeepEqual(plain(p.declaration), plain(declaration))
}

// ownTags leaves out the tags that CloudFormation sets itself.
func (p presentPipeline) ownTags() map[string]string {
	tags := maps.Clone(p.tags)
	maps.DeleteFunc(tags, func(key, _ string) bool { return strings.HasPrefix(key, "aws:") })
	return tags
}

// callPipeline sends one request to Tenka's own CodePipeline.
func (c *provisionChannel) callPipeline(ctx context.Context, region, operation string, input, output any) error {
	if c.owned == nil {
		return provision.NewFault(provision.Word(operation), "", "Tenka does not serve CodePipeline")
	}
	body, err := json.Marshal(input)
	if err != nil {
		return err
	}
	status, _, answer := c.owned.serve(ctx, region, "", "codepipeline", routeTargets["codepipeline"]+operation, body)
	if status != http.StatusOK {
		var failure struct {
			Type string `json:"__type"`
		}
		_ = json.Unmarshal(answer, &failure)
		return emulatorFailure{operation, failure.Type[strings.LastIndexByte(failure.Type, '#')+1:], "", status}
	}
	if output == nil {
		return nil
	}
	return publicly(unanswered(provision.Word(operation), "", status), json.Unmarshal(answer, output))
}

// presentPipeline returns nothing if there is no pipeline with this name.
func (c *provisionChannel) presentPipeline(ctx context.Context, region, name string) (found presentPipeline, err error) {
	if !codePipelineName.MatchString(name) {
		return found, nil
	}
	var answer struct {
		Pipeline map[string]any
		Metadata struct {
			PipelineArn string
			Created     float64
		}
	}
	err = c.callPipeline(ctx, region, readsPipeline, map[string]string{"name": name}, &answer)
	if failure := (emulatorFailure{}); errors.As(err, &failure) && failure.code == "PipelineNotFoundException" {
		return found, nil
	}
	if err != nil {
		return found, err
	}
	version, _ := answer.Pipeline["version"].(float64)
	found = presentPipeline{arn: answer.Metadata.PipelineArn, name: name, version: strconv.Itoa(int(version)), created: time.UnixMilli(int64(answer.Metadata.Created * 1000)), declaration: answer.Pipeline, tags: map[string]string{}}
	delete(found.declaration, "name")
	for token := ""; ; {
		var page struct {
			Tags      []struct{ Key, Value string }
			NextToken string
		}
		input := map[string]string{"resourceArn": found.arn}
		if token != "" {
			input["nextToken"] = token
		}
		if err := c.callPipeline(ctx, region, "ListTagsForResource", input, &page); err != nil {
			return presentPipeline{}, err
		}
		for _, tag := range page.Tags {
			found.tags[tag.Key] = tag.Value
		}
		if token = page.NextToken; token == "" {
			return found, nil
		}
	}
}

// pipelinesOf returns the pipelines that CloudFormation created for a resource,
// the newest one first. A pipeline that replaces another one exists beside it for
// a while.
func (c *provisionChannel) pipelinesOf(ctx context.Context, region string, request customRequest) (found []presentPipeline, err error) {
	for token := ""; ; {
		var page struct {
			Pipelines []struct{ Name string }
			NextToken string
		}
		input := map[string]string{}
		if token != "" {
			input["nextToken"] = token
		}
		if err := c.callPipeline(ctx, region, "ListPipelines", input, &page); err != nil {
			return nil, err
		}
		for _, one := range page.Pipelines {
			present, err := c.presentPipeline(ctx, region, one.Name)
			if err != nil {
				return nil, err
			}
			if present.madeFor(request) {
				found = append(found, present)
			}
		}
		if token = page.NextToken; token == "" {
			slices.SortStableFunc(found, func(a, b presentPipeline) int { return b.created.Compare(a.created) })
			return found, nil
		}
	}
}

// pipeline creates, changes and deletes the pipeline of a stack in Tenka's
// CodePipeline. The name is the physical ID.
func (c *provisionChannel) pipeline(ctx context.Context, region string, request customRequest) (string, map[string]any, error) {
	if request.RequestType == "Delete" {
		return "", nil, c.deletePipeline(ctx, region, request)
	}
	status, _, err := c.asks(ctx, region, request)
	if err != nil {
		return "", nil, about(createsPipeline, "StackId", err)
	}
	wanted, err := parsePipeline(request.ResourceProperties)
	if err != nil {
		return "", nil, err
	}
	name := wanted.name
	if name == "" {
		if name, err = c.unnamedPipeline(ctx, region, request, status); err != nil {
			return "", nil, err
		}
	}
	if !codePipelineName.MatchString(name) {
		return "", nil, provision.NewFault(createsPipeline, pipelineField, "invalid name of a pipeline")
	}
	wanted.name = name
	present, err := c.presentPipeline(ctx, region, name)
	switch {
	case err != nil:
		return "", nil, err
	case present.arn != "" && !present.madeFor(request):
		return "", nil, provision.NewFault(createsPipeline, pipelineField, "a pipeline with this name already exists")
	case present.arn == "" && request.RequestType == "Update" && name == request.PhysicalResourceId:
		return "", nil, provision.NewFault(updatesPipeline, pipelineField, "the pipeline does not exist")
	case present.arn == "":
		return c.createPipeline(ctx, region, request, wanted)
	}
	// An earlier delivery of this request can have made the pipeline.
	if err := c.updatePipeline(ctx, region, request, present, wanted, status); err != nil {
		return "", nil, err
	}
	present, err = c.presentPipeline(ctx, region, name)
	return name, present.attributes(), err
}

// unnamedPipeline returns the name of a pipeline whose template states none.
func (c *provisionChannel) unnamedPipeline(ctx context.Context, region string, request customRequest, status string) (string, error) {
	if request.RequestType == "Create" {
		return newPipelineName(request), nil
	}
	old, err := parsePipeline(request.OldResourceProperties)
	if err != nil {
		return "", err
	}
	if old.name == "" {
		return request.PhysicalResourceId, nil
	}
	if status == "UPDATE_ROLLBACK_IN_PROGRESS" {
		// CloudFormation goes back to the pipeline that it had before.
		found, err := c.pipelinesOf(ctx, region, request)
		if err != nil {
			return "", err
		}
		for _, one := range found {
			if one.name != request.PhysicalResourceId {
				return one.name, nil
			}
		}
	}
	return newPipelineName(request), nil
}

// pipelineActions returns what AWS asks a caller for that creates or changes a
// pipeline with this declaration.
func pipelineActions(operation provision.Word, arn string, declaration map[string]any) []stackAction {
	pass := func(role string) stackAction {
		return stackAction{"iam:PassRole", role, map[string]string{"iam:passedtoservice": "codepipeline.amazonaws.com"}}
	}
	text := func(value any) string { text, _ := value.(string); return text }
	actions := []stackAction{{"codepipeline:" + operation, arn, nil}, pass(text(declaration["roleArn"]))}
	stages, _ := declaration["stages"].([]any)
	for _, stage := range stages {
		stage, _ := stage.(map[string]any)
		list, _ := stage["actions"].([]any)
		for _, action := range list {
			action, _ := action.(map[string]any)
			configuration, _ := action["configuration"].(map[string]any)
			kind, _ := action["actionTypeId"].(map[string]any)
			switch connection, role := text(configuration["ConnectionArn"]), text(configuration["RoleArn"]); {
			case kind["provider"] == "CodeStarSourceConnection" && connection != "":
				actions = append(actions, stackAction{"codestar-connections:PassConnection", connection, map[string]string{"codestar-connections:passedtoservice": "codepipeline.amazonaws.com"}})
			case kind["provider"] == "CloudFormation" && role != "":
				actions = append(actions, stackAction{"iam:PassRole", role, map[string]string{"iam:passedtoservice": "cloudformation.amazonaws.com"}})
			}
		}
	}
	return actions
}

func pipelineInput(wanted pipelineProperties) map[string]any {
	declaration := maps.Clone(wanted.declaration)
	declaration["name"] = wanted.name
	return map[string]any{"pipeline": declaration}
}

func tagList(tags map[string]string) []map[string]string {
	var list []map[string]string
	for _, key := range slices.Sorted(maps.Keys(tags)) {
		list = append(list, map[string]string{"key": key, "value": tags[key]})
	}
	return list
}

func (c *provisionChannel) createPipeline(ctx context.Context, region string, request customRequest, wanted pipelineProperties) (string, map[string]any, error) {
	arn := "arn:aws:codepipeline:" + region + ":" + strings.Split(request.StackId, ":")[4] + ":" + wanted.name
	actions, input := pipelineActions(createsPipeline, arn, wanted.declaration), pipelineInput(wanted)
	if len(wanted.tags) != 0 {
		actions = append(actions, stackAction{"codepipeline:TagResource", arn, nil})
		input["tags"] = tagList(wanted.tags)
	}
	if err := c.allowAll(ctx, region, request, pipelineField, actions...); err != nil {
		return "", nil, err
	}
	if err := c.callPipeline(catalog.WithStackTags(ctx, stackTags(request)), region, createsPipeline, input, nil); err != nil {
		return "", nil, err
	}
	return wanted.name, map[string]any{"Arn": arn, "Version": "1"}, nil
}

// declares reports whether the properties have this declaration.
func declares(properties json.RawMessage, declaration map[string]any) bool {
	old, err := parsePipeline(properties)
	return err != nil || reflect.DeepEqual(old.declaration, declaration)
}

// updatePipeline makes only the changes that are left. So the rollback of a
// refused change needs no permission.
func (c *provisionChannel) updatePipeline(ctx context.Context, region string, request customRequest, present presentPipeline, wanted pipelineProperties, status string) error {
	var actions []stackAction
	changed := !present.is(wanted.declaration)
	// An earlier delivery of this request can have changed the declaration and
	// ended before the start. The token keeps a second start from having an effect. A
	// pipeline that this request made has started by itself.
	restart := wanted.restart && status == "UPDATE_IN_PROGRESS" && present.name == request.PhysicalResourceId && (changed || !declares(request.OldResourceProperties, wanted.declaration))
	token := sha256.Sum256([]byte(request.StackId + "\n" + request.LogicalResourceId + "\n" + request.RequestId))
	if changed {
		actions = pipelineActions(updatesPipeline, present.arn, wanted.declaration)
	}
	if restart {
		actions = append(actions, stackAction{"codepipeline:" + startsPipeline, present.arn, nil})
	}
	added, removed := maps.Clone(wanted.tags), []string{}
	for key, value := range present.ownTags() {
		if now, kept := wanted.tags[key]; !kept {
			removed = append(removed, key)
		} else if now == value {
			delete(added, key)
		}
	}
	slices.Sort(removed)
	if len(added) != 0 {
		actions = append(actions, stackAction{"codepipeline:TagResource", present.arn, nil})
	}
	if len(removed) != 0 {
		actions = append(actions, stackAction{"codepipeline:UntagResource", present.arn, nil})
	}
	if len(actions) == 0 {
		return nil
	}
	if err := c.allowAll(ctx, region, request, pipelineField, actions...); err != nil {
		return err
	}
	for _, call := range []struct {
		needed    bool
		operation string
		input     map[string]any
	}{
		{changed, updatesPipeline, pipelineInput(wanted)},
		{len(added) != 0, "TagResource", map[string]any{"resourceArn": present.arn, "tags": tagList(added)}},
		{len(removed) != 0, "UntagResource", map[string]any{"resourceArn": present.arn, "tagKeys": removed}},
		{restart, startsPipeline, map[string]any{"name": present.name, "clientRequestToken": hex.EncodeToString(token[:])}},
	} {
		if call.needed {
			if err := c.callPipeline(ctx, region, call.operation, call.input, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *provisionChannel) deletePipeline(ctx context.Context, region string, request customRequest) error {
	const field = "PhysicalResourceId"
	status, _, err := c.asks(ctx, region, request)
	if err != nil {
		return about(deletesPipeline, "StackId", err)
	}
	present, err := c.presentPipeline(ctx, region, request.PhysicalResourceId)
	if err != nil {
		return err
	}
	if !present.madeFor(request) {
		if present, err = c.undonePipeline(ctx, region, request, status); err != nil || present.arn == "" {
			return err
		}
	}
	if err := c.allow(ctx, region, request, "codepipeline:"+deletesPipeline, field, present.arn, nil); err != nil {
		return err
	}
	return c.callPipeline(ctx, region, deletesPipeline, map[string]string{"name": present.name}, nil)
}

// undonePipeline returns the pipeline that the last change of a stack created, or
// nothing. If the creation failed or an update is undone, the emulator sends a
// name of its own instead of the physical ID. No other deletion may use this: the
// newest pipeline is then the one that the stack keeps.
func (c *provisionChannel) undonePipeline(ctx context.Context, region string, request customRequest, status string) (none presentPipeline, err error) {
	if !strings.Contains(status, "ROLLBACK") && status != "DELETE_IN_PROGRESS" {
		return none, nil
	}
	found, err := c.pipelinesOf(ctx, region, request)
	if err != nil || len(found) == 0 {
		return none, err
	}
	last, err := c.lastChange(ctx, region, request.StackId)
	if err != nil || found[0].created.Before(last.start().Truncate(time.Millisecond)) {
		return none, about(deletesPipeline, "StackId", err)
	}
	return found[0], nil
}
