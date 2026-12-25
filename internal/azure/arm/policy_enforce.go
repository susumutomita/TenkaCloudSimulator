package arm

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

const (
	policyWriteSteps = 200_000 // of all rules for one write
	policyWriteTime  = 2 * time.Second
	// A rehearsal of a template judges some of its writes more than once.
	policyRehearsalSteps = 1_000_000
	policyRehearsalText  = 4 << 20
	policyRehearsalTime  = 5 * time.Second
	policyText           = 1 << 20
	policyViolations     = 5 // described in one error
	policyDenied         = "RequestDisallowedByPolicy"
	groupType            = "microsoft.resources/resourcegroups"
	// azureGroupType is how policies name resource groups.
	azureGroupType = "Microsoft.Resources/subscriptions/resourceGroups"
)

// supports checks an effect and the details that belong to it.
func (r *policyRule) supports(e *Engine, effect string) error {
	details, _ := r.details.(map[string]any)
	list, isList := r.details.([]any)
	switch strings.ToLower(effect) {
	case "deny", "audit", "disabled":
		return nil
	case "append":
		if !isList || len(list) == 0 || len(list) > policyParameters {
			return invalidRule("the append effect needs an array of 1 to %d details.", policyParameters)
		}
		for _, item := range list {
			detail, _ := item.(map[string]any)
			if err := supported(detail, "details.", "field", "value"); err != nil {
				return err
			}
			if err := e.editable(detail, "append"); err != nil {
				return err
			}
		}
		return nil
	case "modify":
		if err := supported(details, "details.", "roleDefinitionIds", "conflictEffect", "operations"); err != nil {
			return err
		}
		roles, _ := details["roleDefinitionIds"].([]any)
		operations, _ := details["operations"].([]any)
		if len(roles) == 0 || len(operations) == 0 || len(operations) > policyParameters {
			return invalidRule("the modify effect needs roleDefinitionIds and 1 to %d operations.", policyParameters)
		}
		if conflict, given := details["conflictEffect"]; given {
			if name, literal := conflict.(string); literal && !equalsAny(name, "audit", "deny", "disabled") {
				return invalidRule("the conflictEffect '%s' is unknown.", name)
			}
		}
		for _, item := range operations {
			operation, _ := item.(map[string]any)
			if err := supported(operation, "details.operations.", "operation", "field", "value", "condition"); err != nil {
				return err
			}
			name := strings.ToLower(text(operation, "operation"))
			if !slices.Contains([]string{"add", "addorreplace", "remove"}, name) {
				return invalidRule("the operation '%s' is unknown.", name)
			}
			if err := e.editable(operation, name); err != nil {
				return err
			}
		}
		return nil
	}
	return invalidRule("the effect '%s' is not supported by the simulator; use deny, audit, append, modify or disabled.", effect)
}

// editable checks one change that an effect describes.
func (e *Engine) editable(change map[string]any, operation string) error {
	_, hasValue := change["value"]
	if hasValue == (operation == "remove") {
		return invalidRule("the operation '%s' needs a value unless it removes a tag.", operation)
	}
	name, literal := change["field"].(string)
	if _, dynamic := change["field"].(*expression.Node); dynamic {
		return nil
	}
	if !literal {
		return invalidRule("the operation '%s' needs a field.", operation)
	}
	field, err := e.policyField(name)
	if err != nil {
		return err
	}
	if operation == "remove" && field.tag == "" {
		return invalidRule("only tags can be removed.")
	}
	if field.tag == "" && field.bt == nil && !field.location && !strings.EqualFold(name, "tags") || field.fixed {
		return invalidRule("the simulator cannot change the field '%s'.", name)
	}
	return nil
}

// writeBudget bounds the rules of one write. They run inside its transaction,
// so that no assignment can change before the commit.
func writeBudget(ctx context.Context) *expression.Budget {
	return expression.NewBudget(ctx, policyWriteTime, policyWriteSteps, policyText)
}

// approved is content that every assigned policy lets through. Only enforce
// makes it, and build accepts nothing else, so no write can pass around it.
type approved struct{ content map[string]any }

// enforce applies the policies in the scope of a write, inside its
// transaction. It returns the content with the changes of append and modify.
func (q *request) enforce(tx *sql.Tx, content, previous, group map[string]any) (approved, error) {
	scopes := []string{q.e.subscriptionKey()}
	if !q.rt().group || previous != nil {
		scopes = append(scopes, q.groupKey())
	}
	if !q.rt().group {
		for i := range q.names {
			scopes = append(scopes, q.keyAt(i))
		}
	}
	loader := q.policies
	if loader == nil {
		loader = newPolicyLoader(q.r.Context(), q.e, tx)
	}
	loader.db = tx
	var assigned []*policyUse
	for _, scope := range scopes {
		list, err := loader.at(scope)
		if err != nil {
			return approved{}, err
		}
		assigned = append(assigned, list...)
	}
	if len(assigned) == 0 {
		return approved{content}, nil
	}
	subject := q.policySubject(content, group)
	tagsOnly := q.b.binding.Kind == Patch && len(q.body) == 1 && q.body["tags"] != nil
	var uses []*policyUse
	for _, use := range assigned {
		if use.enforced && use.effect != "disabled" && use.covers(subject) && (use.rule.tags || !tagsOnly) {
			uses = append(uses, use)
		}
	}
	judge := &policyJudge{e: q.e, budget: loader.budget, subject: subject, admitted: q.admitted}
	judge.change(uses)
	for _, use := range uses {
		if use.effect != "deny" {
			continue
		}
		matched, trace, err := judge.matches(use)
		if err != nil {
			judge.refuse(use, "The policy could not be evaluated: "+err.Error(), nil)
		} else if matched {
			judge.refuse(use, "", trace)
		}
	}
	if len(judge.violations) > 0 {
		return approved{}, judge.denied(q.names[len(q.names)-1])
	}
	// The path decides these members, not the content.
	for _, name := range []string{"id", "name", "type", "fullName"} {
		delete(subject.content, name)
	}
	return approved{subject.content}, nil
}

// policySubject describes the written resource as policies see it: the
// request with the name, type and ID that the path gives.
func (q *request) policySubject(content, group map[string]any) *policySubject {
	bt := q.rt()
	s := &policySubject{bt: bt, key: q.key(), fullName: strings.Join(q.names, "/"), group: group, apiVersion: q.b.provider.spec.APIVersion, now: q.now}
	s.content = map[string]any{}
	for name, value := range content {
		s.content[name] = value
	}
	id := q.subscriptionKey() + "/resourceGroups/" + q.group
	if !bt.group {
		id += "/providers/" + bt.provider.spec.Namespace
		for i, t := range q.chain() {
			id += "/" + lastSegment(t.spec.Name) + "/" + q.names[i]
		}
	}
	s.identify(id, q.names[len(q.names)-1])
	return s
}

// identify sets the members that the resource ID determines.
func (s *policySubject) identify(id, name string) {
	kind := s.bt.full
	if s.bt.group {
		kind = azureGroupType
	}
	s.content["id"], s.content["name"], s.content["type"], s.content["fullName"] = id, name, kind, s.fullName
	if s.group == nil && s.bt.group {
		s.group = s.content
	}
}

// covers reports whether the assignment evaluates this kind of resource. The
// mode Indexed leaves out types without tags and location, and resource
// groups.
func (u *policyUse) covers(s *policySubject) bool {
	for _, path := range u.excluded {
		if below(s.key, path) {
			return false
		}
	}
	return u.rule.all || s.bt.indexed
}

// policyJudge evaluates many rules against one resource with one budget.
type policyJudge struct {
	e          *Engine
	budget     *expression.Budget
	subject    *policySubject
	violations []*policyViolation
	// admitted applies the checks of a request body to a changed member.
	admitted func(map[string]any) error
}

type policyViolation struct {
	use    *policyUse
	reason string
	trace  []any
}

func (j *policyJudge) refuse(use *policyUse, reason string, trace []any) {
	j.violations = append(j.violations, &policyViolation{use, reason, trace})
}

func (j *policyJudge) evaluation(use *policyUse) *policyCase {
	return &policyCase{e: j.e, budget: j.budget, subject: j.subject, parameters: use.parameters, fields: use.rule.fields, identity: map[string]any{
		"assignmentId": text(use.assignment.Document, "id"), "definitionId": text(use.definition, "id"), "setDefinitionId": text(use.set, "id"),
		"definitionReferenceId": text(use.reference, "policyDefinitionReferenceId")}}
}

func (j *policyJudge) matches(use *policyUse) (bool, []any, error) {
	c := j.evaluation(use)
	matched, err := c.holds(use.rule.test)
	return matched, c.trace, err
}

// change applies append and modify. Every rule sees the original request,
// and edits of one member by several policies conflict unless they agree.
func (j *policyJudge) change(uses []*policyUse) {
	edits := map[string][]policyEdit{}
	var order []string
	for _, use := range uses {
		list, err := j.edits(use)
		if err != nil {
			j.refuse(use, "The policy could not be evaluated: "+err.Error(), nil)
			continue
		}
		for _, edit := range list {
			key := edit.key()
			if edits[key] == nil {
				order = append(order, key)
			}
			edits[key] = append(edits[key], edit)
		}
	}
	for _, key := range order {
		for _, edit := range j.settle(edits[key]) {
			problem, err := j.evaluation(edit.use).apply(edit)
			if err == nil && problem == "" {
				err = j.admitted(edit.probe(j.subject.content))
			}
			if err != nil {
				// What the simulator cannot store is refused in any case.
				problem, edit.conflict = err.Error(), "deny"
			}
			if problem != "" && edit.conflict == "deny" {
				j.refuse(edit.use, "The policy could not change '"+edit.field.shown()+"': "+strings.TrimSuffix(problem, ".")+".", nil)
			}
		}
	}
}

// edits returns the changes of a matching append or modify policy.
func (j *policyJudge) edits(use *policyUse) ([]policyEdit, error) {
	if use.effect != "append" && use.effect != "modify" {
		return nil, nil
	}
	c := j.evaluation(use)
	if matched, err := c.holds(use.rule.test); err != nil || !matched {
		return nil, err
	}
	list, _ := use.rule.details.([]any)
	conflict := "deny"
	if details, ok := use.rule.details.(map[string]any); ok {
		list, _ = details["operations"].([]any)
		if given := details["conflictEffect"]; given != nil {
			value, err := c.resolve(given)
			if err != nil {
				return nil, err
			}
			name, _ := value.(string)
			if conflict = strings.ToLower(name); !slices.Contains([]string{"deny", "audit", "disabled"}, conflict) {
				return nil, expression.Errorf("The conflictEffect is unknown.")
			}
		}
	}
	var out []policyEdit
	for _, item := range list {
		change, _ := item.(map[string]any)
		if condition := change["condition"]; condition != nil {
			value, err := c.resolve(condition)
			if err != nil {
				return nil, err
			}
			if applies, _ := policyTruth(value); !applies {
				continue
			}
		}
		edit := policyEdit{use: use, operation: "append", conflict: conflict}
		if name := text(change, "operation"); name != "" {
			edit.operation = strings.ToLower(name)
		}
		var err error
		if edit.field, err = c.named(change["field"]); err != nil {
			return nil, err
		}
		if edit.operation == "remove" && edit.field.tag == "" {
			return nil, expression.Errorf("Only tags can be removed.")
		}
		if edit.value, err = c.resolve(change["value"]); err != nil {
			return nil, err
		}
		if err := j.budget.Measure(edit.value); err != nil {
			return nil, err
		}
		out = append(out, edit)
	}
	return out, nil
}

// settle chooses among the edits of one member as conflictEffect defines: a
// single policy with deny wins, several are refused, and none change it.
func (j *policyJudge) settle(edits []policyEdit) []policyEdit {
	conflict := false
	for _, edit := range edits[1:] {
		same, err := j.budget.Equal(edit.value, edits[0].value)
		if err != nil {
			j.refuse(edit.use, "The policy could not be evaluated: "+err.Error(), nil)
			return nil
		}
		conflict = conflict || edit.use != edits[0].use && !edit.extends() && (!same || edit.operation != edits[0].operation)
	}
	if !conflict {
		return edits
	}
	var strict []policyEdit
	for _, edit := range edits {
		if edit.conflict == "deny" {
			strict = append(strict, edit)
		}
	}
	for _, edit := range strict {
		if edit.use != strict[0].use {
			j.refuse(edit.use, "Several policies change '"+edit.field.shown()+"' to different values.", nil)
			return nil
		}
	}
	return strict
}

// denied is the documented refusal, with the policies that caused it.
func (j *policyJudge) denied(name string) error {
	identifiers, reasons := []any{}, []string{}
	out := fail(403, policyDenied, "")
	out.target = name
	for i, v := range j.violations {
		if i == policyViolations {
			break
		}
		assignment := map[string]any{"name": v.use.named(), "id": text(v.use.assignment.Document, "id")}
		definition := map[string]any{"name": displayName(v.use.definition), "id": text(v.use.definition, "id")}
		entry := map[string]any{"policyAssignment": assignment, "policyDefinition": definition}
		info := map[string]any{"policyDefinitionDisplayName": definition["name"], "policyDefinitionId": definition["id"], "policyDefinitionName": text(v.use.definition, "name"), "policyDefinitionEffect": v.use.effect,
			"policyAssignmentId": assignment["id"], "policyAssignmentName": text(v.use.assignment.Document, "name"), "policyAssignmentDisplayName": assignment["name"], "policyAssignmentScope": text(v.use.assignment.Document, "properties.scope")}
		if v.use.set != nil {
			set := map[string]any{"name": displayName(v.use.set), "id": text(v.use.set, "id")}
			entry["policySetDefinition"] = set
			info["policySetDefinitionId"], info["policySetDefinitionName"], info["policySetDefinitionDisplayName"] = set["id"], text(v.use.set, "name"), set["name"]
			info["policyDefinitionReferenceId"] = text(v.use.reference, "policyDefinitionReferenceId")
		}
		if len(v.trace) > 0 {
			info["evaluationDetails"] = map[string]any{"evaluatedExpressions": v.trace}
		}
		identifiers = append(identifiers, entry)
		out.info = append(out.info, map[string]any{"type": "PolicyViolation", "info": info})
		for _, reason := range []string{v.use.message(), v.reason} {
			if reason != "" && !slices.Contains(reasons, reason) {
				reasons = append(reasons, reason)
			}
		}
	}
	data, _ := json.Marshal(identifiers)
	out.message = "Resource '" + name + "' was disallowed by policy."
	if len(reasons) > 0 {
		out.message += " Reasons: '" + strings.Join(reasons, "', '") + "'. See error details for policy resource IDs."
	} else {
		out.message += " Policy identifiers: '" + string(data) + "'."
	}
	return out
}

func displayName(document map[string]any) string {
	if name := text(document, "properties.displayName"); name != "" {
		return name
	}
	return text(document, "name")
}

func (u *policyUse) named() string { return displayName(u.assignment.Document) }

// message is the custom non-compliance message for this definition.
func (u *policyUse) message() string {
	list, _ := lookup(u.assignment.Document, "properties.nonComplianceMessages")
	entries, _ := list.([]any)
	out := ""
	for _, item := range entries {
		entry, _ := item.(map[string]any)
		reference := text(entry, "policyDefinitionReferenceId")
		if reference == "" && out == "" || reference != "" && strings.EqualFold(reference, text(u.reference, "policyDefinitionReferenceId")) {
			out = text(entry, "message")
		}
	}
	return out
}
