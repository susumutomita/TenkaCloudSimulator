package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Amazon Connect flows in the Flow language. The structure and action rules
// below are taken from the Amazon Connect Flow language pages of the
// Administrator Guide (flow-language-actions, flow-language-example and the
// action pages of UpdateContactAttributes, Compare, UpdateContactTargetQueue,
// TransferContactToQueue and DisconnectParticipant). Only those five action
// types can be published, because they are the ones the simulator can run
// against its own state; every other type is reported as a problem.
const (
	connectFlowVersion       = "2019-10-30" // "Currently the only supported version is 2019-10-30."
	connectFlowMaxActions    = 250          // "A single Flow may have no more than 250 Actions defined."
	connectFlowIdentifierMax = 50           // "This Identifier can be up to 50 characters long"
	connectFlowMaxConditions = 50           // "a single Condition may not contain more than 50 sub-Conditions"
	connectContentMaxLength  = 256000       // CreateContactFlow Content: maximum length of 256000.
	// connectContentMaxBytes is a simulator limit: a flow is stored in one
	// catalog row, which holds at most 64 KiB of metadata.
	connectContentMaxBytes = 48 << 10
	connectProblemMax      = 256 // ProblemDetail message: maximum length 256.
	connectProblemsShown   = 10  // simulator choice: the first ten problems are reported.
	connectAttributesBytes = 32768
)

// connectIdentifierForbidden are the characters and strings the Flow language
// does not allow in an action Identifier.
const connectIdentifierForbidden = "%:(\\/)=$,;[]{}"

var connectIdentifierReserved = []string{"__proto__", "constructor", "__defineGetter__", "__defineSetter__", "toString", "hasOwnProperty", "isPrototypeOf", "propertyIsEnumerable", "toLocaleString", "valueOf"}

// connectAttributeKey is the documented attribute key rule: "Keys may contain
// only alphanumeric, dash, and underscore characters."
var connectAttributeKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// connectCompareOperators are the operators of the Flow language Condition
// table; each takes exactly one string operand.
var connectCompareOperators = []string{"Equals", "TextStartsWith", "TextEndsWith", "TextContains", "NumberGreaterThan", "NumberGreaterOrEqualTo", "NumberLessThan", "NumberLessOrEqualTo"}

// connectActionErrors are the error types each runnable action documents.
var connectActionErrors = map[string][]string{
	"UpdateContactAttributes":  {"NoMatchingError"},
	"Compare":                  {"NoMatchingCondition"},
	"UpdateContactTargetQueue": {"NoMatchingError"},
	"TransferContactToQueue":   {"QueueAtCapacity", "NoMatchingError"},
	"DisconnectParticipant":    {},
}

type connectCondition struct {
	next, operator, operand string
}

type connectAction struct {
	id, kind   string
	next       string
	errors     map[string]string
	conditions []connectCondition
	attributes map[string]string // UpdateContactAttributes
	compareKey string            // Compare: the attribute named by $.Attributes.<key>
	queueID    string            // UpdateContactTargetQueue
}

type connectFlow struct {
	start   string
	actions map[string]*connectAction
}

// connectFlowFailure is InvalidContactFlowException with its problems member.
func connectFlowFailure(problems []string) error {
	if len(problems) > connectProblemsShown {
		problems = problems[:connectProblemsShown]
	}
	details := make([]any, 0, len(problems))
	for _, problem := range problems {
		if utf8.RuneCountInString(problem) > connectProblemMax {
			problem = string([]rune(problem)[:connectProblemMax])
		}
		details = append(details, map[string]any{"message": problem})
	}
	return &fault{kind: "validation", code: "InvalidContactFlowException", message: "The flow is not valid.", fields: map[string]any{"problems": details}}
}

// connectContentSize refuses content outside the documented length and the
// simulator's storage limit.
func connectContentSize(content string) error {
	n := utf8.RuneCountInString(content)
	if n < 1 || n > connectContentMaxLength {
		return Failure("InvalidParameterException", "Content must be 1 to 256000 characters long.")
	}
	if len(content) > connectContentMaxBytes {
		return Failure("InvalidParameterException", fmt.Sprintf("The simulator stores flow content of at most %d bytes.", connectContentMaxBytes))
	}
	return nil
}

// connectText refuses text the simulator would store with a control character.
func connectText(member, value string) error {
	for _, r := range value {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0x7f {
			return Failure("InvalidParameterException", member+" must not contain control characters.")
		}
	}
	return nil
}

// parseConnectFlow validates a Flow language document and returns the runnable
// flow, or the list of problems found.
func parseConnectFlow(content string) (*connectFlow, []string) {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	decoder := json.NewDecoder(strings.NewReader(content))
	decoder.UseNumber()
	var document map[string]any
	if err := decoder.Decode(&document); err != nil || document == nil {
		return nil, []string{"The content is not a JSON object."}
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, []string{"The content holds more than one JSON value."}
	}
	for key := range document {
		if !slices.Contains([]string{"Version", "StartAction", "Metadata", "Actions"}, key) {
			add("The top-level member %s is not supported by the simulator.", key)
		}
	}
	if document["Version"] != connectFlowVersion {
		add("Version must be %s.", connectFlowVersion)
	}
	if meta, ok := document["Metadata"]; ok {
		if _, object := meta.(map[string]any); !object {
			add("Metadata must be an object.")
		}
	}
	start, _ := document["StartAction"].(string)
	list, ok := document["Actions"].([]any)
	if !ok || len(list) == 0 {
		add("Actions must be a non-empty list.")
		return nil, problems
	}
	if len(list) > connectFlowMaxActions {
		add("A flow may have no more than %d actions.", connectFlowMaxActions)
		return nil, problems
	}
	flow := &connectFlow{start: start, actions: map[string]*connectAction{}}
	order := []string{}
	for i, item := range list {
		object, ok := item.(map[string]any)
		if !ok {
			add("Action %d is not an object.", i)
			continue
		}
		action := parseConnectAction(i, object, add)
		if action == nil {
			continue
		}
		if _, dup := flow.actions[action.id]; dup {
			add("The action identifier %s is not unique.", action.id)
			continue
		}
		flow.actions[action.id] = action
		order = append(order, action.id)
	}
	if _, ok := flow.actions[start]; !ok {
		add("StartAction must name an action of the flow.")
	}
	for _, id := range order {
		action := flow.actions[id]
		targets := []string{action.next}
		for _, target := range action.errors {
			targets = append(targets, target)
		}
		for _, condition := range action.conditions {
			targets = append(targets, condition.next)
		}
		for _, target := range targets {
			if _, ok := flow.actions[target]; target != "" && !ok {
				add("Action %s transitions to %s, which is not an action of the flow.", id, target)
			}
		}
	}
	if len(problems) == 0 && connectFlowCycle(flow, order) {
		add("The simulator runs flows without cycles: a transition leads back to an earlier action.")
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return flow, nil
}

func parseConnectAction(i int, object map[string]any, add func(string, ...any)) *connectAction {
	for key := range object {
		if !slices.Contains([]string{"Identifier", "Type", "Parameters", "Transitions"}, key) {
			add("Action %d has the unknown member %s.", i, key)
		}
	}
	id, _ := object["Identifier"].(string)
	if n := utf8.RuneCountInString(id); n < 1 || n > connectFlowIdentifierMax || strings.ContainsAny(id, connectIdentifierForbidden) || slices.Contains(connectIdentifierReserved, id) {
		add("Action %d needs an Identifier of 1 to 50 characters without %s or a reserved name.", i, connectIdentifierForbidden)
		return nil
	}
	action := &connectAction{id: id, errors: map[string]string{}}
	action.kind, _ = object["Type"].(string)
	allowed, runnable := connectActionErrors[action.kind]
	if !runnable {
		add("Action %s has type %q, which the simulator cannot run.", id, action.kind)
		return action
	}
	params := map[string]any{}
	if raw, ok := object["Parameters"]; ok {
		if params, ok = raw.(map[string]any); !ok {
			add("Action %s Parameters must be an object.", id)
			return action
		}
	}
	transitions := map[string]any{}
	if raw, ok := object["Transitions"]; ok {
		if transitions, ok = raw.(map[string]any); !ok {
			add("Action %s Transitions must be an object.", id)
			return action
		}
	} else {
		add("Action %s needs a Transitions object.", id)
	}
	parseConnectTransitions(action, transitions, allowed, add)
	parseConnectParameters(action, params, add)
	return action
}

func parseConnectTransitions(action *connectAction, transitions map[string]any, allowed []string, add func(string, ...any)) {
	id := action.id
	for key := range transitions {
		if key != "NextAction" && key != "Errors" && key != "Conditions" {
			add("Action %s Transitions has the unknown member %s.", id, key)
		}
	}
	if raw, ok := transitions["NextAction"]; ok {
		if action.next, ok = raw.(string); !ok || action.next == "" {
			add("Action %s NextAction must name an action.", id)
		}
	}
	errorsList, _ := transitions["Errors"].([]any)
	if raw, ok := transitions["Errors"]; ok && errorsList == nil && raw != nil {
		if _, isList := raw.([]any); !isList {
			add("Action %s Errors must be a list.", id)
		}
	}
	for _, item := range errorsList {
		entry, _ := item.(map[string]any)
		kind, _ := entry["ErrorType"].(string)
		next, _ := entry["NextAction"].(string)
		if entry == nil || len(entry) != 2 || next == "" || !slices.Contains(allowed, kind) {
			add("Action %s has an error transition that is not one of %v with a NextAction.", id, allowed)
			continue
		}
		if _, dup := action.errors[kind]; dup {
			add("Action %s lists the error %s twice.", id, kind)
		}
		action.errors[kind] = next
	}
	conditions, _ := transitions["Conditions"].([]any)
	if raw, ok := transitions["Conditions"]; ok && conditions == nil {
		if _, isList := raw.([]any); !isList {
			add("Action %s Conditions must be a list.", id)
		}
	}
	if len(conditions) > 0 && action.kind != "Compare" {
		add("Action %s of type %s supports no conditions.", id, action.kind)
		return
	}
	if len(conditions) > connectFlowMaxConditions {
		add("Action %s has more than %d conditions.", id, connectFlowMaxConditions)
		return
	}
	for _, item := range conditions {
		entry, _ := item.(map[string]any)
		next, _ := entry["NextAction"].(string)
		condition, _ := entry["Condition"].(map[string]any)
		operator, _ := condition["Operator"].(string)
		operands, _ := condition["Operands"].([]any)
		operand := ""
		if len(operands) == 1 {
			operand, _ = operands[0].(string)
		}
		if entry == nil || len(entry) != 2 || next == "" || condition == nil || len(condition) != 2 || !slices.Contains(connectCompareOperators, operator) || len(operands) != 1 || operands[0] != operand {
			add("Action %s has a condition that is not a NextAction with one of the operators %v and one string operand.", id, connectCompareOperators)
			continue
		}
		action.conditions = append(action.conditions, connectCondition{next: next, operator: operator, operand: operand})
	}
	switch action.kind {
	case "DisconnectParticipant":
		if len(transitions) != 0 {
			add("Action %s ends the flow, so its Transitions must be an empty object.", id)
		}
	case "TransferContactToQueue":
		if action.next != "" {
			add("Action %s: after a contact is queued the simulator runs no further action, so NextAction is not supported.", id)
		}
	case "Compare":
		if len(conditions) == 0 {
			add("Action %s compares a value and needs at least one condition.", id)
		}
	}
}

func parseConnectParameters(action *connectAction, params map[string]any, add func(string, ...any)) {
	id := action.id
	only := func(names ...string) {
		for key := range params {
			if !slices.Contains(names, key) {
				add("Action %s parameter %s is not supported by the simulator.", id, key)
			}
		}
	}
	switch action.kind {
	case "UpdateContactAttributes":
		only("Attributes", "TargetContact")
		if params["TargetContact"] != "Current" {
			add("Action %s: TargetContact must be Current; related contacts do not exist in the simulator.", id)
		}
		attributes, ok := params["Attributes"].(map[string]any)
		if !ok || len(attributes) == 0 {
			add("Action %s needs a non-empty Attributes object.", id)
			return
		}
		action.attributes = map[string]string{}
		for key, raw := range attributes {
			value, ok := raw.(string)
			switch {
			case !connectAttributeKey.MatchString(key):
				add("Action %s attribute key %q may contain only alphanumeric, dash and underscore characters.", id, key)
			case !ok:
				add("Action %s attribute %s must be a string.", id, key)
			case strings.Contains(value, "$."):
				add("Action %s attribute %s uses a JSONPath reference; the simulator sets static values only.", id, key)
			case connectText("attribute value", value) != nil:
				add("Action %s attribute %s contains a control character.", id, key)
			default:
				action.attributes[key] = value
			}
		}
	case "Compare":
		only("ComparisonValue")
		value, _ := params["ComparisonValue"].(string)
		key, found := strings.CutPrefix(value, "$.Attributes.")
		if !found || !connectAttributeKey.MatchString(key) {
			add("Action %s: the simulator compares only a user-defined contact attribute, written $.Attributes.<key>.", id)
		}
		action.compareKey = key
	case "UpdateContactTargetQueue":
		only("QueueId")
		queue, ok := params["QueueId"].(string)
		if !ok || queue == "" || strings.Contains(queue, "$.") {
			add("Action %s needs a static QueueId; agent queues and JSONPath references are not supported by the simulator.", id)
		}
		action.queueID = queue
	default:
		only()
	}
}

// connectFlowCycle reports whether any transition reaches an action already
// on the current path, so a run visits each action at most once.
func connectFlowCycle(flow *connectFlow, order []string) bool {
	state := map[string]int{} // 0 unvisited, 1 on path, 2 done
	var visit func(id string) bool
	visit = func(id string) bool {
		switch state[id] {
		case 1:
			return true
		case 2:
			return false
		}
		state[id] = 1
		action := flow.actions[id]
		targets := []string{action.next}
		for _, target := range action.errors {
			targets = append(targets, target)
		}
		for _, condition := range action.conditions {
			targets = append(targets, condition.next)
		}
		for _, target := range targets {
			if target != "" && visit(target) {
				return true
			}
		}
		state[id] = 2
		return false
	}
	for _, id := range order {
		if visit(id) {
			return true
		}
	}
	return false
}

// connectFlowCheck validates CreateContactFlow and UpdateContactFlowContent
// input. Content is validated as a published flow unless it is created SAVED:
// "The PUBLISHED status will initiate validation on the content. SAVED does
// not initiate validation of the content."
func connectFlowCheck(input map[string]any) error {
	if id, ok := input["ContactFlowId"].(string); ok && connectFlowQualified(id) {
		return Failure("InvalidRequestException", "Flow aliases and versions ($SAVED, :<version>) are not supported by the simulator.")
	}
	for _, member := range []string{"Name", "Description"} {
		if text, ok := input[member].(string); ok {
			if err := connectText(member, text); err != nil {
				return err
			}
		}
	}
	if err := connectTagKeys(input); err != nil {
		return err
	}
	content, ok := input["Content"].(string)
	if !ok {
		return nil
	}
	if err := connectContentSize(content); err != nil {
		return err
	}
	if input["Status"] == "SAVED" {
		if strings.ContainsRune(content, 0) {
			return Failure("InvalidParameterException", "Content must not contain NUL characters.")
		}
		return nil
	}
	if _, problems := parseConnectFlow(content); len(problems) > 0 {
		return connectFlowFailure(problems)
	}
	return nil
}

// connectFlowQualified reports whether a ContactFlowId, a flow ID or a flow
// ARN, carries the $SAVED alias or a version qualifier (<id>:$SAVED,
// <id>:<version>), which the simulator does not serve. The colons of the ARN
// itself are not a qualifier: only the segment after the last slash counts.
func connectFlowQualified(id string) bool {
	if strings.HasPrefix(id, "arn:") {
		id = id[strings.LastIndex(id, "/")+1:]
	}
	return strings.Contains(id, ":")
}

// connectAlias applies the InstanceAlias pattern of the pinned model,
// ^(?!d-)([\da-zA-Z]+)([-]*[\da-zA-Z])*$, whose lookahead Go's RE2 cannot
// compile: letters, digits and hyphens, starting and ending with a letter or
// digit, and not starting with d-.
var connectAliasPattern = regexp.MustCompile(`^[0-9A-Za-z]+(-*[0-9A-Za-z])*$`)

func connectAlias(alias string) bool {
	return connectAliasPattern.MatchString(alias) && !strings.HasPrefix(alias, "d-")
}

// connectTagKey is the TagKey pattern of the pinned model without its
// negative lookahead, which Go's RE2 cannot compile; the aws: prefix is
// checked separately.
var connectTagKey = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]{1,128}$`)

// connectTagKeys applies the full TagKey rule of the model to a Tags map.
func connectTagKeys(input map[string]any) error {
	tags, _ := input["tags"].(map[string]any)
	if tags == nil {
		tags, _ = input["Tags"].(map[string]any)
	}
	for key, value := range tags {
		if !connectTagKey.MatchString(key) || utf8.RuneCountInString(key) > 128 || strings.HasPrefix(key, "aws:") {
			return Failure("InvalidParameterException", "Tag keys must match ^(?!aws:)[\\p{L}\\p{Z}\\p{N}_.:/=+\\-@]*$ and be 1 to 128 characters long.")
		}
		if text, _ := value.(string); strings.ContainsRune(text, 0) {
			return Failure("InvalidParameterException", "Tag values must not contain NUL characters.")
		}
	}
	return nil
}

// connectFlowInit derives the stored members of a new flow: the documented
// FlowContentSha256 and, when Status is omitted, PUBLISHED (the API reference
// documents no default; a flow created without Status is validated, so it is
// stored as published).
func connectFlowInit(document map[string]any) {
	if _, ok := document["Status"]; !ok {
		document["Status"] = "PUBLISHED"
	}
	content, _ := document["Content"].(string)
	document["FlowContentSha256"] = connectSHA256(content)
}

func connectSHA256(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// connectFlowContentMerged publishes the replaced content of a flow: the plain
// flow identifier names the published content (DescribeContactFlow: "After a
// flow is published, $SAVED needs to be supplied to view saved content that
// has not been published"), so the content was validated by the Check hook.
func connectFlowContentMerged(document, _ map[string]any) error {
	content, _ := document["Content"].(string)
	document["Status"] = "PUBLISHED"
	document["FlowContentSha256"] = connectSHA256(content)
	return nil
}

// connectFlowContentCheck validates UpdateContactFlowContent input as content
// that will be published.
func connectFlowContentCheck(input map[string]any) error {
	clone := map[string]any{}
	for key, value := range input {
		if key != "Status" {
			clone[key] = value
		}
	}
	return connectFlowCheck(clone)
}

// connectFlowSummary adds the list summary members, which name the type, state
// and status differently from the full description.
func connectFlowSummary(document map[string]any) {
	document["ContactFlowType"] = document["Type"]
	document["ContactFlowState"] = document["State"]
	document["ContactFlowStatus"] = document["Status"]
}

// connectCompare evaluates one Flow language condition against a value.
func connectCompare(operator, operand, value string) bool {
	switch operator {
	case "Equals":
		return value == operand
	case "TextStartsWith":
		return strings.HasPrefix(value, operand)
	case "TextEndsWith":
		return strings.HasSuffix(value, operand)
	case "TextContains":
		return strings.Contains(value, operand)
	}
	left, okLeft := connectNumber(value)
	right, okRight := connectNumber(operand)
	if !okLeft || !okRight {
		// "If either the result or the specified string are not numeric, returns false."
		return false
	}
	switch operator {
	case "NumberGreaterThan":
		return left > right
	case "NumberGreaterOrEqualTo":
		return left >= right
	case "NumberLessThan":
		return left < right
	}
	return left <= right
}

// connectNumber parses a decimal number written as a JSON number; the
// simulator does not treat Inf, NaN, hexadecimal or padded text as numeric.
func connectNumber(text string) (float64, bool) {
	if !connectDecimal.MatchString(text) {
		return 0, false
	}
	number, err := strconv.ParseFloat(text, 64)
	return number, err == nil
}

var connectDecimal = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

// connectAttributeBytes is the size the documented 32,768-byte limit counts:
// the UTF-8 bytes of every key and value.
func connectAttributeBytes(attributes map[string]string) int {
	total := 0
	for key, value := range attributes {
		total += len(key) + len(value)
	}
	return total
}

// connectFlowTyped applies the ContactFlowTypes filter of ListContactFlows:
// without it every flow is listed, with it the flows of any listed type.
func connectFlowTyped(document map[string]any, filter any) bool {
	types, ok := filter.([]any)
	if !ok {
		return true
	}
	return slices.Contains(types, document["Type"])
}

// connectFlowRename keeps a renamed flow's name unique within its instance, as
// DuplicateResourceException documents, and moves the stored name column with
// the document so later creates and renames compare against the current name.
func connectFlowRename(tx querier, previous, next row) error {
	name, _ := next.Document["Name"].(string)
	if name == previous.Name {
		return nil
	}
	siblings, err := list(tx, next.Service, next.Region, next.Kind, next.Parent)
	if err != nil {
		return err
	}
	for _, sibling := range siblings {
		if sibling.ARN != next.ARN && (sibling.Name == name || sibling.Document["Name"] == name) {
			return Failure("DuplicateResourceException", "A flow named "+name+" already exists in the instance.")
		}
	}
	writer, ok := tx.(interface {
		Exec(string, ...any) (sql.Result, error)
	})
	if !ok {
		return errors.New("flow rename needs a write transaction")
	}
	return exactlyOne(writer.Exec("UPDATE aws_catalog_resources SET name=? WHERE service=? AND arn=? AND seq=? AND generation=?", name, next.Service, next.ARN, previous.Seq, previous.Generation))
}
