package arm

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

const (
	policyInsights    = "Microsoft.PolicyInsights"
	policyQuerySteps  = 5_000_000 // of all rules for one query
	policyQueryText   = 32 << 20
	policyQueryTime   = 10 * time.Second
	policyPageText    = 4 << 20
	policyStatesKept  = 20_000 // results of one query
	policyFilterBytes = 4 << 10
	pendingFields     = 20
	pendingValues     = 50
)

// policyInsightsProvider reports compliance. It evaluates the stored
// resources when asked, so a result is never older than the resources.
var policyInsightsProvider = &Provider{
	Namespace: policyInsights, APIVersion: "2024-10-01", Title: "Policy compliance", Issues: catalogIssue,
	Handlers: append(policyStateHandlers(
		"ForSubscription", "ForResourceGroup", "ForResource", "ForPolicyDefinition", "ForPolicySetDefinition", "ForSubscriptionLevelPolicyAssignment", "ForResourceGroupLevelPolicyAssignment"),
		Handler{Operation: "PolicyStates_TriggerSubscriptionEvaluation", Action: "Microsoft.PolicyInsights/policyStates/triggerEvaluation/action", Serve: triggerEvaluation},
		Handler{Operation: "PolicyStates_TriggerResourceGroupEvaluation", Action: "Microsoft.PolicyInsights/policyStates/triggerEvaluation/action", Serve: triggerEvaluation},
		Handler{Operation: "PolicyRestrictions_CheckAtSubscriptionScope", Action: "Microsoft.PolicyInsights/checkPolicyRestrictions/read", MaxBody: maxPolicyBytes, Serve: checkRestrictions},
		Handler{Operation: "PolicyRestrictions_CheckAtResourceGroupScope", Action: "Microsoft.PolicyInsights/checkPolicyRestrictions/read", MaxBody: maxPolicyBytes, Serve: checkRestrictions},
	),
	Bounds: []string{
		"States are computed from the current resources and assignments when they are queried, so triggerEvaluation finishes at once. History, policy events, component states, remediations and attestations are refused.",
		"$filter joins comparisons with eq or ne of one member and a literal by 'and', and cannot read PolicyAssignmentParameters, ResourceTags or PolicyDefinitionGroupNames; $apply, $orderby, $select, $expand, $from and $to are refused.",
		"One query keeps at most 20,000 states and needs at most 5,000,000 evaluation steps, 32 MiB of text and 10 seconds. A page of states ends at 4 MiB; with $top such a page is refused.",
		"checkPolicyRestrictions tests at most 20 pending fields with 50 values each. Fields without values report only what append and modify policies set.",
	},
}

func policyStateHandlers(scopes ...string) []Handler {
	var out []Handler
	for _, scope := range scopes {
		out = append(out,
			Handler{Operation: "PolicyStates_ListQueryResults" + scope, Action: "Microsoft.PolicyInsights/policyStates/queryResults/action", Query: []string{"$top", "$filter", "$skiptoken"}, Serve: queryPolicyStates},
			Handler{Operation: "PolicyStates_Summarize" + scope, Action: "Microsoft.PolicyInsights/policyStates/summarize/action", Query: []string{"$top", "$filter"}, Serve: summarizePolicyStates})
	}
	return out
}

// policyState is the compliance of one resource with one definition.
type policyState struct {
	resource *row
	use      *policyUse
	state    string
}

const compliant, nonCompliant, evaluationError = "Compliant", "NonCompliant", "Error"

// document shows a state with the members of the official definition, except
// for the unbounded ones that full adds.
func (s policyState) document(q *request) map[string]any {
	assignment, definition := s.use.assignment.Document, s.use.definition
	parts := splitPath(text(s.resource.Document, "id"))
	out := map[string]any{
		"@odata.id": nil, "@odata.context": q.metadata("latest") + "/$entity",
		"timestamp": q.now.Format(time.RFC3339), "resourceId": text(s.resource.Document, "id"), "resourceType": azureType(s.resource), "resourceLocation": text(s.resource.Document, "location"),
		"resourceGroup": parts[3], "subscriptionId": q.e.cfg.Subscription, "complianceState": s.state, "isCompliant": s.state == compliant,
		"policyAssignmentId": text(assignment, "id"), "policyAssignmentName": text(assignment, "name"), "policyAssignmentScope": text(assignment, "properties.scope"),
		"policyDefinitionId": text(definition, "id"), "policyDefinitionName": text(definition, "name"), "policyDefinitionAction": s.use.effect, "policyDefinitionCategory": text(definition, "properties.metadata.category"),
		"policyDefinitionVersion": text(definition, "properties.version"), "managementGroupIds": "",
	}
	if set := s.use.set; set != nil {
		out["policySetDefinitionId"], out["policySetDefinitionName"] = text(set, "id"), text(set, "name")
		out["policySetDefinitionCategory"], out["policySetDefinitionVersion"] = text(set, "properties.metadata.category"), text(set, "properties.version")
		out["policyDefinitionReferenceId"] = text(s.use.reference, "policyDefinitionReferenceId")
	}
	return out
}

// largeStateMembers can be long, so a filter that would read them for every
// state is refused.
var largeStateMembers = []string{"policyAssignmentParameters", "resourceTags", "policyDefinitionGroupNames"}

func (s policyState) full(q *request) map[string]any {
	encoded := func(value any) string {
		data, _ := json.Marshal(value)
		return string(data)
	}
	out := s.document(q)
	parameters, _ := lookup(s.use.assignment.Document, "properties.parameters")
	if parameters == nil {
		parameters = map[string]any{}
	}
	out["policyAssignmentParameters"], out["resourceTags"] = encoded(parameters), "tbd"
	if tags := s.resource.Document["tags"]; tags != nil {
		out["resourceTags"] = encoded(tags)
	}
	if groups := s.use.reference["groupNames"]; groups != nil {
		out["policyDefinitionGroupNames"] = groups
	}
	return out
}

func azureType(r *row) string {
	if r.Type == groupType {
		return azureGroupType
	}
	return text(r.Document, "type")
}

func (q *request) metadata(entity string) string {
	path := "/" + strings.Join(splitPath(q.r.URL.Path), "/")
	at := strings.LastIndex(strings.ToLower(path), "/policystates/")
	base, _, _ := strings.Cut(q.external(path[:max(at, 0)], ""), "?")
	return base + "/policyStates/$metadata#" + entity
}

var tooMuchToEvaluate = fail(400, "EvaluationLimitExceeded", "The query needs more than the %d evaluation steps, %d MiB of text or %d seconds that the simulator allows; query a smaller scope.", policyQuerySteps, policyQueryText>>20, policyQueryTime/time.Second)

// policyStates evaluates every applicable definition for the resources that
// the request path selects.
func (q *request) policyStates() ([]policyState, error) {
	db := q.e.store.db
	if kind := q.values["policyStatesResource"] + q.values["policyStatesSummaryResource"]; kind != "latest" {
		return nil, fail(400, "InvalidPolicyStatesResource", "The simulator keeps no history of policy states; use 'latest' instead of '%s'.", kind)
	}
	matches, err := policyFilter(q.params["$filter"])
	if err != nil {
		return nil, err
	}
	where, args := "1=1", []any{}
	switch {
	case q.b.scope != "":
		key, _, ok := q.parseID("/" + q.values[q.b.scope])
		if !ok {
			return nil, fail(400, "InvalidResourceId", "The resource ID is not one of the simulator.")
		}
		where, args = "key=?", []any{key}
	case q.b.group != "":
		where, args = `(key=? OR key LIKE ? ESCAPE '\')`, []any{q.groupKey(), escapeLike(q.groupKey()) + "/%"}
	}
	assignments, err := assignmentRecords.all(db)
	if err != nil {
		return nil, err
	}
	loader := newPolicyLoader(q.r.Context(), q.e, db)
	loader.budget = expression.NewBudget(q.r.Context(), policyQueryTime, policyQuerySteps, policyQueryText)
	var uses []*policyUse
	for _, assignment := range assignments {
		if name := q.values["policyAssignmentName"]; name != "" && assignment.Key != assignmentKey(q.assignedAt(), name) {
			continue
		}
		list, err := loader.uses(assignment)
		if err != nil {
			return nil, err
		}
		for _, use := range list {
			if use.effect != "disabled" && q.selects(use) {
				uses = append(uses, use)
			}
		}
	}
	if len(uses) == 0 {
		return nil, nil
	}
	resources, err := rows(db, where+" ORDER BY seq", args...)
	if err != nil {
		return nil, err
	}
	groups := map[string]map[string]any{}
	var out []policyState
	for i := range resources {
		r := &resources[i]
		subject, err := q.e.storedSubject(db, r, groups, q.now)
		if err != nil {
			return nil, err
		}
		if loader.budget.Step(len(uses)/8) != nil {
			return nil, tooMuchToEvaluate
		}
		judge := &policyJudge{e: q.e, budget: loader.budget, subject: subject}
		for _, use := range uses {
			if !below(r.Key, use.scope) || !use.covers(subject) {
				continue
			}
			state, applicable := judge.state(use)
			found := policyState{r, use, state}
			selected := applicable && matches(func() map[string]any {
				document := found.document(q)
				_ = loader.budget.Measure(document) // the check below reports it
				return document
			})
			if loader.budget.Step(1) != nil {
				return nil, tooMuchToEvaluate
			}
			if !selected {
				continue
			}
			if out = append(out, found); len(out) > policyStatesKept {
				return nil, fail(400, "ResponseTooLarge", "The query selects more than %d policy states; query a smaller scope.", policyStatesKept)
			}
		}
	}
	return out, nil
}

// assignedAt is the scope of the assignment that the request path names.
func (q *request) assignedAt() string {
	if q.b.group != "" {
		return q.groupKey()
	}
	return q.e.subscriptionKey()
}

// selects reports whether the path selects the definition or initiative.
func (q *request) selects(use *policyUse) bool {
	if name := q.values["policyDefinitionName"]; name != "" {
		return strings.EqualFold(name, text(use.definition, "name"))
	}
	if name := q.values["policySetDefinitionName"]; name != "" {
		return strings.EqualFold(name, text(use.set, "name"))
	}
	return true
}

// storedSubject describes a stored resource as policies see it.
func (e *Engine) storedSubject(db querier, r *row, groups map[string]map[string]any, now time.Time) (*policySubject, error) {
	bt := e.types[r.Type]
	if bt == nil {
		return nil, errors.New("azure ARM resource has a type without a provider")
	}
	parts := splitPath(r.Key)
	group := "/" + strings.Join(parts[:4], "/")
	if groups[group] == nil {
		g, err := find(db, group)
		if err != nil {
			return nil, err
		}
		groups[group] = g.Document
	}
	s := &policySubject{bt: bt, key: r.Key, group: groups[group], apiVersion: bt.provider.spec.APIVersion, now: now, content: map[string]any{}}
	for name, value := range r.Document {
		s.content[name] = value
	}
	names := splitPath(text(r.Document, "id"))
	s.fullName = names[len(names)-1]
	for i := len(names) - 3; i > 6; i -= 2 {
		s.fullName = names[i] + "/" + s.fullName
	}
	s.identify(text(r.Document, "id"), names[len(names)-1])
	return s, nil
}

// state is the compliance of the subject, and whether the rule applies to it.
func (j *policyJudge) state(use *policyUse) (string, bool) {
	c := j.evaluation(use)
	scope := applicability{}
	scope.scan(use.rule.test)
	if applies, err := scope.holds(c, use.rule.test, false); err != nil || !applies {
		return evaluationError, err != nil
	}
	matched, err := c.holds(use.rule.test)
	switch {
	case err != nil:
		return evaluationError, true
	case matched:
		return nonCompliant, true
	}
	return compliant, true
}

// applicability follows the documented rules: only conditions on the type,
// and with other conditions also on the name and kind, decide whether a rule
// applies to a resource.
type applicability struct{ kinds, others bool }

func (a *applicability) scan(t *policyTest) {
	if t.kind == "field" {
		switch strings.ToLower(t.source) {
		case "type":
			a.kinds = true
			return
		case "name", "kind":
			return
		}
	}
	if t.kind == "field" || t.kind == "value" || t.kind == "count" {
		a.others = true
		return
	}
	for _, inner := range t.inner {
		a.scan(inner)
	}
}

func (a *applicability) holds(c *policyCase, t *policyTest, negated bool) (bool, error) {
	switch t.kind {
	case "not":
		result, err := a.holds(c, t.inner[0], !negated)
		return !result, err
	case "allof", "anyof":
		for _, inner := range t.inner {
			result, err := a.holds(c, inner, negated)
			if err != nil || result == (t.kind == "anyof") {
				return result, err
			}
		}
		return t.kind == "allof", nil
	case "field":
		field := strings.ToLower(t.source)
		if a.kinds && (field == "type" || a.others && equalsAny(field, "name", "kind")) {
			return c.holds(t)
		}
	}
	return !negated, nil
}

// policyFilter parses "Member eq 'value' and …" and returns a test.
func policyFilter(raw any) (func(func() map[string]any) bool, error) {
	filter, _ := raw.(string)
	if len(filter) > policyFilterBytes {
		return nil, fail(400, "InvalidFilterInQueryString", "The $filter is longer than the simulator's %d KiB limit.", policyFilterBytes>>10)
	}
	type clause struct {
		name, value string
		equal       bool
	}
	var clauses []clause
	bad := fail(400, "InvalidFilterInQueryString", "The $filter must join comparisons such as ComplianceState eq 'NonCompliant' by 'and'.")
	for rest := strings.TrimSpace(filter); rest != ""; {
		name, after, _ := strings.Cut(rest, " ")
		operator, after, _ := strings.Cut(strings.TrimSpace(after), " ")
		after = strings.TrimSpace(after)
		value := ""
		if quoted, isText := strings.CutPrefix(after, "'"); isText {
			end := 0
			for ; end < len(quoted); end++ {
				if quoted[end] == '\'' {
					if end+1 >= len(quoted) || quoted[end+1] != '\'' {
						break
					}
					end++
				}
			}
			if end >= len(quoted) {
				return nil, bad
			}
			value, after = strings.ReplaceAll(quoted[:end], "''", "'"), strings.TrimSpace(quoted[end+1:])
		} else {
			value, after, _ = strings.Cut(after, " ")
			after = strings.TrimSpace(after)
		}
		if name == "" || value == "" || !equalsAny(operator, "eq", "ne") {
			return nil, bad
		}
		if equalsAny(name, largeStateMembers...) {
			return nil, fail(400, "InvalidFilterInQueryString", "The simulator does not filter policy states by '%s'.", name)
		}
		clauses = append(clauses, clause{name, value, strings.EqualFold(operator, "eq")})
		if after == "" {
			break
		}
		next, further, _ := strings.Cut(after, " ")
		if rest = strings.TrimSpace(further); !strings.EqualFold(next, "and") || rest == "" {
			return nil, bad
		}
	}
	return func(document func() map[string]any) bool {
		if len(clauses) == 0 {
			return true
		}
		members := document()
		for _, c := range clauses {
			value, _ := expression.Property(members, c.name)
			actual, isText := value.(string)
			if flag, isFlag := value.(bool); isFlag {
				actual, isText = strconv.FormatBool(flag), true
			}
			if (isText && strings.EqualFold(actual, c.value)) != c.equal {
				return false
			}
		}
		return true
	}, nil
}

func queryPolicyStates(q *request) (int, any, error) {
	states, err := q.policyStates()
	if err != nil {
		return 0, nil, err
	}
	size, from := maxPageSize, 0
	if top, ok := q.params["$top"].(int64); ok {
		if top < 0 {
			return 0, nil, fail(400, "InvalidQueryParameterValue", "Query parameter '$top' must not be negative.")
		}
		size = int(min(top, maxPageSize))
	}
	if token, ok := q.params["$skiptoken"].(string); ok {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err == nil {
			from, err = strconv.Atoi(string(raw))
		}
		if err != nil || from < 0 {
			return 0, nil, fail(400, "InvalidSkipToken", "The $skiptoken is invalid for this query.")
		}
	}
	from = min(from, len(states))
	_, limited := q.params["$top"]
	items := []any{}
	// Each state repeats the parameters and tags, so a page also ends by size.
	page := expression.NewBudget(q.r.Context(), policyQueryTime, policyQuerySteps, policyPageText)
	for _, state := range states[from:min(from+size, len(states))] {
		document := state.full(q)
		if page.Measure(document) != nil && len(items) > 0 {
			if limited {
				return 0, nil, fail(400, "ResponseTooLarge", "The policy states exceed the simulator's %d MiB limit; use a smaller $top.", policyPageText>>20)
			}
			break
		}
		items = append(items, document)
	}
	out := map[string]any{"@odata.context": q.metadata("latest"), "@odata.count": int64(len(items)), "value": items, "@odata.nextLink": nil}
	if !limited && from+len(items) < len(states) {
		out["@odata.nextLink"] = q.nextLink(base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(from + len(items)))))
	}
	return 200, out, nil
}

// complianceCount collects the results of one level of a summary.
type complianceCount struct {
	resources map[string]string // the worst state of each resource
	policies  map[string]string // the worst state of each definition
}

// worse orders states as the documented rollup does.
func worse(a, b string) string {
	for _, state := range []string{nonCompliant, compliant, evaluationError} {
		if a == state || b == state {
			return state
		}
	}
	return a
}

func (c *complianceCount) add(s policyState) {
	if c.resources == nil {
		c.resources, c.policies = map[string]string{}, map[string]string{}
	}
	policy := text(s.use.definition, "id") + "#" + s.use.assignment.Key + "#" + text(s.use.reference, "policyDefinitionReferenceId")
	c.resources[s.resource.Key] = worse(c.resources[s.resource.Key], s.state)
	c.policies[policy] = worse(c.policies[policy], s.state)
}

func (c *complianceCount) document(q *request, filter string) map[string]any {
	details := func(states map[string]string) ([]any, int64) {
		counts := map[string]int64{}
		for _, state := range states {
			counts[strings.ToLower(state)]++
		}
		out := []any{}
		for _, state := range sortedKeys(counts) {
			out = append(out, map[string]any{"complianceState": state, "count": counts[state]})
		}
		return out, counts[strings.ToLower(nonCompliant)]
	}
	resources, badResources := details(c.resources)
	policies, badPolicies := details(c.policies)
	link := strings.Replace(q.external("/"+strings.Join(splitPath(q.r.URL.Path), "/"), q.b.provider.spec.APIVersion), "/summarize?", "/queryResults?", 1)
	return map[string]any{"queryResultsUri": link + "&" + url.Values{"$filter": {filter}}.Encode(), "nonCompliantResources": badResources, "nonCompliantPolicies": badPolicies,
		"resourceDetails": resources, "policyDetails": policies, "policyGroupDetails": []any{}}
}

func summarizePolicyStates(q *request) (int, any, error) {
	states, err := q.policyStates()
	if err != nil {
		return 0, nil, err
	}
	type level struct {
		use      *policyUse
		count    complianceCount
		policies map[string]*level
		order    []string
	}
	total, assignments := complianceCount{}, level{policies: map[string]*level{}}
	child := func(parent *level, key string, use *policyUse) *level {
		if parent.policies[key] == nil {
			parent.policies[key] = &level{use: use, policies: map[string]*level{}}
			parent.order = append(parent.order, key)
		}
		return parent.policies[key]
	}
	for _, s := range states {
		total.add(s)
		assignment := child(&assignments, s.use.assignment.Key, s.use)
		assignment.count.add(s)
		child(assignment, text(s.use.definition, "id")+"#"+text(s.use.reference, "policyDefinitionReferenceId"), s.use).count.add(s)
	}
	limit := len(assignments.order)
	if top, ok := q.params["$top"].(int64); ok {
		limit = int(max(0, min(top, int64(limit))))
	}
	list := []any{}
	for _, key := range assignments.order[:limit] {
		assignment := assignments.policies[key]
		filter := "IsCompliant eq false and PolicyAssignmentId eq '" + text(assignment.use.assignment.Document, "id") + "'"
		definitions := []any{}
		for _, id := range assignment.order {
			d := assignment.policies[id]
			entry := map[string]any{"policyDefinitionId": text(d.use.definition, "id"), "effect": d.use.effect, "results": d.count.document(q, filter+" and PolicyDefinitionId eq '"+text(d.use.definition, "id")+"'")}
			if d.use.set != nil {
				entry["policyDefinitionReferenceId"] = text(d.use.reference, "policyDefinitionReferenceId")
			}
			definitions = append(definitions, entry)
		}
		list = append(list, map[string]any{"policyAssignmentId": text(assignment.use.assignment.Document, "id"), "policySetDefinitionId": text(assignment.use.set, "id"), "results": assignment.count.document(q, filter), "policyDefinitions": definitions, "policyGroups": []any{}})
	}
	return 200, map[string]any{"@odata.context": q.metadata("summary"), "@odata.count": int64(1), "value": []any{map[string]any{
		"@odata.id": nil, "@odata.context": q.metadata("summary") + "/$entity", "results": total.document(q, "IsCompliant eq false"), "policyAssignments": list}}}, nil
}

// triggerEvaluation has nothing to start: every query evaluates.
func triggerEvaluation(q *request) (int, any, error) {
	if q.b.group != "" {
		if _, err := q.groupDocument(q.e.store.db); err != nil {
			return 0, nil, err
		}
	}
	return 200, nil, nil
}

// checkRestrictions predicts what policies would do with a resource that is
// not written yet.
func checkRestrictions(q *request) (int, any, error) {
	db := q.e.store.db
	content, _ := lookup(q.body, "resourceDetails.resourceContent")
	resource, ok := content.(map[string]any)
	kind := strings.ToLower(text(resource, "type"))
	if strings.EqualFold(kind, azureGroupType) {
		kind = groupType
	}
	bt := q.e.types[kind]
	if !ok || bt == nil {
		return 0, nil, fail(400, "InvalidRequestContent", "The resource content needs a type of this catalog.")
	}
	var group map[string]any
	if q.b.group != "" {
		var err error
		if group, err = q.groupDocument(db); err != nil {
			return 0, nil, err
		}
	} else if !bt.group {
		return 0, nil, fail(400, "InvalidRequestContent", "At subscription scope the simulator checks resource groups only.")
	}
	pending, _ := q.body["pendingFields"].([]any)
	if len(pending) > pendingFields {
		return 0, nil, fail(400, "InvalidRequestContent", "The simulator allows at most %d pending fields.", pendingFields)
	}
	name := text(resource, "name")
	for _, item := range pending {
		field, _ := item.(map[string]any)
		if values, _ := field["values"].([]any); name == "" && strings.EqualFold(text(field, "field"), "name") && len(values) == 1 {
			name, _ = values[0].(string)
		}
	}
	id := q.e.subscriptionKey() + "/resourceGroups/" + name
	if !bt.group {
		scope := text(q.body, "resourceDetails.scope")
		if scope == "" || !strings.Contains(strings.ToLower(scope), "/providers/") {
			scope = text(group, "id") + "/providers/" + bt.provider.spec.Namespace
		}
		if !below(strings.ToLower(scope), q.groupKey()) {
			return 0, nil, fail(400, "InvalidRequestContent", "The scope is outside the resource group.")
		}
		id = scope + "/" + lastSegment(bt.spec.Name) + "/" + name
	}
	subject := func() *policySubject {
		copied, _ := cloneJSON(resource).(map[string]any)
		s := &policySubject{bt: bt, key: strings.ToLower(id), fullName: name, group: group, apiVersion: bt.provider.spec.APIVersion, now: q.now, content: copied}
		s.identify(id, name)
		if name == "" {
			delete(copied, "name")
		}
		return s
	}
	check := &restrictionCheck{judge: policyJudge{e: q.e, budget: expression.NewBudget(q.r.Context(), policyQueryTime, policyQuerySteps, policyQueryText), subject: subject()}, fields: map[string][]any{}}
	assignments, err := assignmentRecords.all(db)
	if err != nil {
		return 0, nil, err
	}
	loader := newPolicyLoader(q.r.Context(), q.e, db)
	var uses []*policyUse
	for _, assignment := range assignments {
		if !below(strings.ToLower(id), strings.ToLower(text(assignment.Document, "properties.scope"))) {
			continue
		}
		list, err := loader.uses(assignment)
		if err != nil {
			return 0, nil, err
		}
		for _, use := range list {
			if use.enforced && use.covers(check.judge.subject) {
				uses = append(uses, use)
			}
		}
	}
	audit, _ := q.body["includeAuditEffect"].(bool)
	evaluations := []any{}
	denied := map[*policyUse]bool{}
	for _, use := range uses {
		if use.effect != "deny" && !(audit && use.effect == "audit") {
			continue
		}
		matched, trace, err := check.judge.matches(use)
		if err != nil {
			return 0, nil, check.refusal(err)
		}
		if denied[use] = matched; matched {
			evaluation := map[string]any{"policyInfo": use.policyInfo(), "evaluationResult": nonCompliant, "evaluationDetails": map[string]any{"evaluatedExpressions": trace}, "effectDetails": map[string]any{"policyEffect": use.effect}}
			if err := check.judge.budget.Measure(evaluation); err != nil {
				return 0, nil, check.refusal(err)
			}
			evaluations = append(evaluations, evaluation)
		}
	}
	for _, item := range pending {
		field, _ := item.(map[string]any)
		resolved, err := q.e.policyField(text(field, "field"))
		if err != nil {
			return 0, nil, err
		}
		values, _ := field["values"].([]any)
		if len(values) > pendingValues {
			return 0, nil, fail(400, "InvalidRequestContent", "The simulator allows at most %d values of a pending field.", pendingValues)
		}
		for _, use := range uses {
			if err := check.field(use, resolved, values, denied, subject); err != nil {
				return 0, nil, check.refusal(err)
			}
		}
	}
	restrictions := []any{}
	for _, name := range check.order {
		restrictions = append(restrictions, map[string]any{"field": name, "restrictions": check.fields[name]})
	}
	return 200, map[string]any{"fieldRestrictions": restrictions, "contentEvaluationResult": map[string]any{"policyEvaluations": evaluations}}, nil
}

type restrictionCheck struct {
	judge  policyJudge
	fields map[string][]any
	order  []string
}

// refusal tells a used up budget from a fault of a policy.
func (r *restrictionCheck) refusal(err error) error {
	if r.judge.budget.Spent() != nil {
		return tooMuchToEvaluate
	}
	return asPolicyError(err)
}

// add pays for the entry, because many policies can refuse the same values.
func (r *restrictionCheck) add(field, result string, values []any, use *policyUse, extra map[string]any) error {
	if r.fields[field] == nil {
		r.order = append(r.order, field)
	}
	reason := use.message()
	if reason == "" {
		reason = field + " is restricted by the policy '" + displayName(use.definition) + "'"
	}
	entry := map[string]any{"result": result, "policy": use.policyInfo(), "policyEffect": use.effect, "reason": reason}
	if values != nil {
		entry["values"] = values
	}
	for name, value := range extra {
		entry[name] = value
	}
	r.fields[field] = append(r.fields[field], entry)
	return r.judge.budget.Measure(entry)
}

// field tests the values of one pending field with one policy.
func (r *restrictionCheck) field(use *policyUse, field policyField, values []any, denied map[*policyUse]bool, subject func() *policySubject) error {
	edits, err := r.judge.edits(use)
	if err != nil {
		return err
	}
	for _, edit := range edits {
		key := edit.key()
		if own := (policyEdit{field: field}).key(); key != own && !strings.HasPrefix(key, own+".") {
			continue
		}
		if edit.operation == "remove" {
			if err := r.add(edit.field.name, "Removed", nil, use, nil); err != nil {
				return err
			}
			continue
		}
		value, err := r.judge.budget.String(edit.value)
		if err != nil {
			return err
		}
		if err := r.add(edit.field.name, "Required", nil, use, map[string]any{"defaultValue": value}); err != nil {
			return err
		}
	}
	if _, judged := denied[use]; !judged || denied[use] {
		return nil
	}
	refused := []any{}
	for _, value := range values {
		// Each trial copies the resource.
		if err := r.judge.budget.Measure(r.judge.subject.content); err != nil {
			return err
		}
		trial := r.judge
		trial.subject = subject()
		c := trial.evaluation(use)
		if field.name != "" && len(field.steps) == 1 && field.fixed {
			trial.subject.content[field.steps[0].name] = value
		} else if _, err := c.apply(policyEdit{field: field, operation: "addorreplace", value: value}); err != nil {
			return err
		}
		matched, _, err := trial.matches(use)
		if err != nil {
			return err
		}
		if matched {
			refused = append(refused, value)
		}
	}
	if len(refused) > 0 {
		result := "Deny"
		if use.effect == "audit" {
			result = "Audit"
		}
		return r.add(field.name, result, refused, use, nil)
	}
	return nil
}

func (u *policyUse) policyInfo() map[string]any {
	out := map[string]any{"policyDefinitionId": text(u.definition, "id"), "policyAssignmentId": text(u.assignment.Document, "id")}
	if u.set != nil {
		out["policySetDefinitionId"], out["policyDefinitionReferenceId"] = text(u.set, "id"), text(u.reference, "policyDefinitionReferenceId")
	}
	return out
}

// cloneJSON copies a decoded JSON value.
func cloneJSON(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for name, item := range v {
			out[name] = cloneJSON(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = cloneJSON(item)
		}
		return out
	}
	return value
}
