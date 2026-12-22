package provision

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The AWS Emulator runs a state machine but cannot start a CodeBuild build from
// one. Tenka runs the builds, so a task that starts one becomes a message to
// Tenka that waits for the task's token.

const (
	stateMachineType = "AWS::StepFunctions::StateMachine"

	buildTask    = ":states:::codebuild:startBuild"
	buildAndWait = buildTask + ".sync"
	sendAndWait  = "arn:aws:states:::sqs:sendMessage.waitForTaskToken"

	// BuildPolicy is the inline policy that lets a state machine's role send
	// its builds to Tenka.
	BuildPolicy = "tenka-builds"
	// builderService is the principal that a build's role trusts.
	builderService = "codebuild.amazonaws.com"
)

// BuildQueue receives the builds that state machines start.
type BuildQueue struct{ URL, ARN string }

// BuildRequest is the message of one task. Input holds the task's parameters.
type BuildRequest struct {
	TaskToken, Role string
	Wait            bool
	Input           json.RawMessage
}

// AdaptStateMachines changes the definitions that the AWS Emulator cannot run,
// and reports any change:
//   - A task that starts a build sends its parameters to the queue that open
//     returns.
//   - A JSONPath filter quotes the text it compares with. Step Functions accepts
//     it without quotes.
func (t *Template) AdaptStateMachines(selected []string, open func() (BuildQueue, error)) (bool, error) {
	changed := false
	err := t.each(selected, func(_, kind string, _, properties map[string]any) error {
		if kind != stateMachineType {
			return nil
		}
		machine, write, err := t.machine(properties)
		if err != nil || machine == nil {
			return err
		}
		flow := &workflow{template: t, open: open}
		flow.visit(machine, false)
		if flow.err != nil || !flow.changed {
			return flow.err
		}
		if flow.queue.ARN != "" {
			if err := t.allowBuildQueue(properties["RoleArn"], flow.queue.ARN); err != nil {
				return err
			}
		}
		changed = true
		return write(machine)
	})
	return changed, err
}

// allowBuildQueue lets the role of a state machine send messages to queue. The
// queue's own policy is not enough for the AWS Emulator.
func (t *Template) allowBuildQueue(role any, queue string) error {
	id, attribute := attributeOf(role)
	resource := fields(t.resources[id])
	if attribute != "Arn" || resource["Type"] != roleType {
		return errors.New("the role of a state machine that starts builds must be in the same stack")
	}
	properties := fields(resource["Properties"])
	policies, ok := properties["Policies"].([]any)
	if properties == nil || !ok && properties["Policies"] != nil {
		return fmt.Errorf("the policies of the role %s must be a list", id)
	}
	for _, policy := range policies {
		if fields(policy)["PolicyName"] == BuildPolicy {
			return nil // another state machine has the same role
		}
	}
	properties["Policies"] = append(policies, map[string]any{"PolicyName": BuildPolicy, "PolicyDocument": map[string]any{
		"Version": "2012-10-17", "Statement": []any{map[string]any{"Effect": "Allow", "Action": "sqs:SendMessage", "Resource": queue}},
	}})
	return nil
}

// TrustBuilder lets the identity that builder returns assume each role that
// CodeBuild may assume, and reports any change. Tenka runs builds and is not an
// AWS service to the AWS Emulator, which issues the credentials of the role.
func (t *Template) TrustBuilder(selected []string, builder func() (string, error)) (bool, error) {
	changed := false
	err := t.each(selected, func(_, kind string, _, properties map[string]any) error {
		document := fields(properties["AssumeRolePolicyDocument"])
		if kind != roleType || document == nil {
			return nil
		}
		statements, _ := document["Statement"].([]any)
		if one := fields(document["Statement"]); one != nil {
			statements = []any{one}
		}
		if !slices.ContainsFunc(statements, trustsBuilds) {
			return nil
		}
		identity, err := builder()
		if err != nil {
			return err
		}
		document["Statement"] = append(statements, map[string]any{"Effect": "Allow", "Principal": map[string]any{"AWS": identity}, "Action": "sts:AssumeRole"})
		changed = true
		return nil
	})
	return changed, err
}

func trustsBuilds(statement any) bool {
	services := fields(fields(statement)["Principal"])["Service"]
	list, _ := services.([]any)
	return fields(statement)["Effect"] == "Allow" && slices.Contains(append(list, services), any(builderService))
}

// machine returns a state machine's definition and a function that puts a new
// one in its place. The definition is nil when it is not in the template or
// when nothing in it can need Tenka.
func (t *Template) machine(properties map[string]any) (map[string]any, func(map[string]any) error, error) {
	if object := fields(properties["Definition"]); object != nil {
		return object, func(map[string]any) error { return nil }, nil
	}
	text, compose := t.definitionText(properties["DefinitionString"])
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var machine map[string]any
	err := decoder.Decode(&machine)
	if err == nil {
		if _, end := decoder.Token(); end != io.EOF {
			err = errors.New("trailing data")
		}
	}
	if err != nil {
		if strings.Contains(text, buildTask) {
			return nil, nil, errors.New("cannot read the definition that starts a build. Put each value that CloudFormation fills in inside a JSON string")
		}
		return nil, nil, nil // The emulator owns errors in a definition.
	}
	return machine, func(machine map[string]any) error {
		var output bytes.Buffer
		encoder := json.NewEncoder(&output)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(machine); err != nil {
			return err
		}
		properties["DefinitionString"] = compose(strings.TrimSpace(output.String()))
		return nil
	}, nil
}

// A hole stands for a part of a text that only CloudFormation knows. The marks
// are private characters, which have no meaning in a definition.
var hole = regexp.MustCompile("\ue000([0-9]+)\ue001")

// definitionText returns the text of a definition and the function that turns a
// changed text back into a template value.
func (t *Template) definitionText(value any) (string, func(string) any) {
	if text, ok := value.(string); ok {
		return text, func(text string) any { return text }
	}
	switch substitution := fields(value)["Fn::Sub"].(type) {
	case string:
		return substitution, func(text string) any { return map[string]any{"Fn::Sub": text} }
	case []any:
		if text, ok := substitution[0].(string); ok && len(substitution) == 2 {
			return text, func(text string) any { return map[string]any{"Fn::Sub": []any{text, substitution[1]}} }
		}
	}
	var holes []any
	var flatten func(value any) string
	flatten = func(value any) string {
		if text, ok := t.constant(value); ok {
			return text
		}
		if arguments, _ := fields(value)["Fn::Join"].([]any); len(arguments) == 2 {
			separator, okSeparator := arguments[0].(string)
			parts, okParts := arguments[1].([]any)
			if okSeparator && okParts {
				texts := make([]string, len(parts))
				for i, part := range parts {
					texts[i] = flatten(part)
				}
				return strings.Join(texts, separator)
			}
		}
		holes = append(holes, value)
		return "\ue000" + strconv.Itoa(len(holes)-1) + "\ue001"
	}
	text := flatten(value)
	return text, func(text string) any {
		var parts []any
		end := 0
		for _, match := range hole.FindAllStringSubmatchIndex(text, -1) {
			index, err := strconv.Atoi(text[match[2]:match[3]])
			if err != nil || index >= len(holes) {
				continue // the definition's own text
			}
			parts = append(parts, text[end:match[0]], holes[index])
			end = match[1]
		}
		return map[string]any{"Fn::Join": []any{"", append(parts, text[end:])}}
	}
}

// workflow changes one definition.
type workflow struct {
	template *Template
	open     func() (BuildQueue, error)
	queue    BuildQueue
	changed  bool
	err      error
}

// payload names the fields whose content belongs to a service. Only names that
// end in ".$" hold a path there.
var payload = []string{"Parameters", "ResultSelector", "ItemSelector", "ItemBatcher", "Assign"}

// visit walks a definition. States can contain further machines, in the branches
// of a Parallel state and the iterator of a Map state.
func (w *workflow) visit(value any, inPayload bool) {
	if list, ok := value.([]any); ok {
		for _, item := range list {
			w.visit(item, inPayload)
		}
	}
	node := fields(value)
	if !inPayload {
		w.startBuild(node)
	}
	for name, child := range node {
		if states := fields(child); name == "States" && !inPayload {
			for _, state := range states {
				w.visit(state, false)
			}
			continue
		}
		if name == "Result" && !inPayload {
			continue // constant data
		}
		path := strings.HasSuffix(name, ".$")
		if !inPayload {
			path = name == "Variable" || strings.HasSuffix(name, "Path")
		}
		if text, ok := child.(string); ok && path {
			if quoted := quoteFilters(text); quoted != text {
				node[name], w.changed = quoted, true
			}
			continue
		}
		w.visit(child, inPayload || slices.Contains(payload, name))
	}
}

// startBuild changes a task that starts a build.
func (w *workflow) startBuild(state map[string]any) {
	resource, _ := w.template.constant(state["Resource"])
	if state["Type"] != "Task" || !strings.HasPrefix(resource, "arn:") {
		return
	}
	wait := strings.HasSuffix(resource, buildAndWait)
	if !wait && !strings.HasSuffix(resource, buildTask) {
		return
	}
	if state["Arguments"] != nil {
		w.err = errors.New("tenka cannot start a build from a task that uses JSONata. Use JSONPath for the task")
		return
	}
	queue, err := w.open()
	if err != nil {
		w.err = err
		return
	}
	input := state["Parameters"]
	if input == nil {
		input = map[string]any{}
	}
	state["Resource"] = sendAndWait
	state["Parameters"] = map[string]any{"QueueUrl": queue.URL, "MessageBody": map[string]any{
		"TaskToken.$": "$$.Task.Token", "Role.$": "$$.Execution.RoleArn", "Wait": wait, "Input": input,
	}}
	w.queue, w.changed = queue, true
}

var (
	pathFilter = regexp.MustCompile(`\[\?\((?:'[^']*'|"[^"]*"|[^'"])*?\)\]`)
	comparison = regexp.MustCompile(`'[^']*'|"[^"]*"|([=!]=\s*)([A-Za-z_][A-Za-z0-9_-]*)`)
)

// quoteFilters puts quotes around the text that a filter compares with, as in
// $.items[?(@.name==first)].
func quoteFilters(path string) string {
	return pathFilter.ReplaceAllStringFunc(path, func(filter string) string {
		return comparison.ReplaceAllStringFunc(filter, func(part string) string {
			match := comparison.FindStringSubmatch(part)
			if match[2] == "" || match[2] == "true" || match[2] == "false" || match[2] == "null" {
				return part
			}
			return match[1] + "'" + match[2] + "'"
		})
	})
}
