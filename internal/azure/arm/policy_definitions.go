package arm

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/expression"
)

const (
	policyNamespace     = "Microsoft.Authorization"
	maxPolicyBytes      = 64 << 10
	maxPolicyRecord     = 96 << 10
	policyDefinitions   = 100 // of the subscription
	policySets          = 50
	policyAssignments   = 50 // of one scope
	policyAssignmentsIn = 200
	policyReferences    = 100 // of one initiative
	policySetParameters = 100
	policyExclusions    = 100
	policyNameLength    = 64
	policyExpanded      = 1000 // definitions that all assignments apply together
)

var (
	policyRecords     = recordKind{name: "policy definition", limit: maxPolicyRecord}
	policySetRecords  = recordKind{name: "policy set definition", limit: maxPolicyRecord}
	assignmentRecords = recordKind{name: "policy assignment", limit: maxPolicyRecord}
)

// policyDefinitionProvider serves custom definitions, initiatives and
// assignments. Every write of a catalog resource applies them in enforce.
var policyDefinitionProvider = &Provider{
	Namespace: policyNamespace, APIVersion: "2026-06-01", Title: "Policy", Issues: catalogIssue,
	Handlers: []Handler{
		{Operation: "PolicyDefinitions_CreateOrUpdate", Action: "Microsoft.Authorization/policyDefinitions/write", MaxBody: maxPolicyBytes, Serve: putPolicyDefinition},
		{Operation: "PolicyDefinitions_Get", Action: "Microsoft.Authorization/policyDefinitions/read", Serve: getPolicyDefinition},
		{Operation: "PolicyDefinitions_List", Action: "Microsoft.Authorization/policyDefinitions/read", Query: []string{"$top"}, Serve: listPolicyDefinitions},
		{Operation: "PolicyDefinitions_Delete", Action: "Microsoft.Authorization/policyDefinitions/delete", Serve: deletePolicyDefinition},
		{Operation: "PolicySetDefinitions_CreateOrUpdate", Action: "Microsoft.Authorization/policySetDefinitions/write", MaxBody: maxPolicyBytes, Serve: putPolicyDefinition},
		{Operation: "PolicySetDefinitions_Get", Action: "Microsoft.Authorization/policySetDefinitions/read", Serve: getPolicyDefinition},
		{Operation: "PolicySetDefinitions_List", Action: "Microsoft.Authorization/policySetDefinitions/read", Query: []string{"$top"}, Serve: listPolicyDefinitions},
		{Operation: "PolicySetDefinitions_Delete", Action: "Microsoft.Authorization/policySetDefinitions/delete", Serve: deletePolicyDefinition},
		{Operation: "PolicyAssignments_Create", Action: "Microsoft.Authorization/policyAssignments/write", MaxBody: maxPolicyBytes, Serve: putPolicyAssignment},
		{Operation: "PolicyAssignments_Get", Action: "Microsoft.Authorization/policyAssignments/read", Serve: getPolicyAssignment},
		{Operation: "PolicyAssignments_Delete", Action: "Microsoft.Authorization/policyAssignments/delete", Serve: deletePolicyAssignment},
		{Operation: "PolicyAssignments_List", Action: "Microsoft.Authorization/policyAssignments/read", Query: []string{"$filter"}, Serve: listPolicyAssignments},
		{Operation: "PolicyAssignments_ListForResourceGroup", Action: "Microsoft.Authorization/policyAssignments/read", Query: []string{"$filter"}, Serve: listPolicyAssignments},
	},
	Bounds: []string{
		"Custom definitions and initiatives at subscription scope, assigned to the subscription, a resource group or one resource. Built-in definitions, management groups, exemptions, versions, selectors and overrides are refused.",
		"Every create or update of a catalog resource, direct or from a template, is evaluated in the transaction that stores it. Deployments and policy resources themselves are not evaluated.",
		"Effects are deny, audit, append, modify and disabled; deployIfNotExists, auditIfNotExists, denyAction, manual and others are refused. Audit results appear in policy states only.",
		"At most 100 definitions, 50 initiatives of 100 policies, 50 assignments of each scope and 200 in total. One rule has at most 512 conditions nested 16 deep and 20 parameters.",
		"A rule that fails to evaluate, or a write that needs more than 200,000 evaluation steps, is denied. Aliases are derived from the official definitions of the types of this catalog.",
		"A managed identity on an assignment receives an ID but no permissions, because the simulator has no Azure RBAC and no remediation tasks.",
	},
}

// policyKind tells definitions and initiatives apart by the operation.
type policyKind struct {
	records  recordKind
	name     string // the path variable
	resource string // the type below the namespace
	missing  string
	limit    int
}

var (
	singlePolicy = policyKind{policyRecords, "policyDefinitionName", "policyDefinitions", "PolicyDefinitionNotFound", policyDefinitions}
	policySet    = policyKind{policySetRecords, "policySetDefinitionName", "policySetDefinitions", "PolicySetDefinitionNotFound", policySets}
)

func (q *request) policyKind() policyKind {
	if strings.HasPrefix(q.b.op.ID, "PolicySet") {
		return policySet
	}
	return singlePolicy
}

func (e *Engine) policyID(kind policyKind, name string) string {
	return e.subscriptionKey() + "/providers/" + policyNamespace + "/" + kind.resource + "/" + name
}

func (e *Engine) subscriptionKey() string { return "/subscriptions/" + e.cfg.Subscription }

// policyProperties returns the properties of a write after checking the name.
func (q *request) policyProperties(name string) (map[string]any, error) {
	properties, ok := q.body["properties"].(map[string]any)
	if !ok {
		return nil, invalidContent("member 'properties' is missing.")
	}
	if len([]rune(name)) > policyNameLength || strings.HasSuffix(name, ".") {
		return nil, fail(400, "InvalidRequestContent", "The name of a policy resource has 1 to %d characters and does not end with a period.", policyNameLength)
	}
	return properties, nil
}

// described checks the members that definitions, initiatives and assignments
// have in common.
func described(properties map[string]any) error {
	if len([]rune(text(properties, "displayName"))) > 128 || len([]rune(text(properties, "description"))) > 512 {
		return fail(400, "InvalidRequestContent", "A display name has at most 128 characters and a description at most 512.")
	}
	metadata, given := properties["metadata"]
	object, ok := metadata.(map[string]any)
	if given && !ok {
		return fail(400, "InvalidRequestContent", "The metadata must be an object.")
	}
	for name, value := range object {
		if text, _ := value.(string); len([]rune(text)) > 1024 {
			return fail(400, "InvalidRequestContent", "The metadata property '%s' exceeds 1,024 characters.", name)
		}
	}
	return nil
}

func putPolicyDefinition(q *request) (int, any, error) {
	kind := q.policyKind()
	name := q.values[kind.name]
	properties, err := q.policyProperties(name)
	if err != nil {
		return 0, nil, err
	}
	members := []string{"policyType", "displayName", "description", "metadata", "parameters", "version"}
	if kind.resource == singlePolicy.resource {
		members = append(members, "mode", "policyRule")
	} else {
		members = append(members, "policyDefinitions", "policyDefinitionGroups")
	}
	if err := errors.Join(supported(q.body, "", "properties"), supported(properties, "properties.", members...)); err != nil {
		return 0, nil, err
	}
	if kindOf := text(properties, "policyType"); !equalsAny(kindOf, "", "Custom", "NotSpecified") {
		return 0, nil, fail(400, "InvalidPolicyDefinitionType", "The policy type '%s' cannot be set; a definition is Custom.", kindOf)
	}
	if err := described(properties); err != nil {
		return 0, nil, err
	}
	version := text(properties, "version")
	if version == "" {
		version = "1.0.0"
	} else if len(version) > 32 || !contentVersion.MatchString(version+".0") {
		return 0, nil, fail(400, "InvalidRequestContent", "The version must have the form major.minor.patch.")
	}
	properties["policyType"], properties["version"], properties["versions"] = "Custom", version, []any{version}
	var declared map[string]policyParameter
	if kind.resource == singlePolicy.resource {
		if text(properties, "mode") == "" {
			properties["mode"] = "Indexed"
		}
		rule, err := q.e.compilePolicy(properties)
		if err != nil {
			return 0, nil, err
		}
		declared = rule.parameters
	}
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	key, scope := strings.ToLower(q.e.policyID(kind, name)), q.e.subscriptionKey()
	previous, err := kind.records.find(tx, key)
	creating := errors.Is(err, sql.ErrNoRows)
	if err != nil && !creating {
		return 0, nil, err
	}
	if creating {
		if n, err := kind.records.count(tx, scope); err != nil {
			return 0, nil, err
		} else if n >= kind.limit {
			return 0, nil, fail(409, "QuotaExceeded", "The simulator allows at most %d %s in a subscription.", kind.limit, kind.resource)
		}
	}
	uses := newPolicyLoader(q.r.Context(), q.e, tx)
	if kind.resource == policySet.resource {
		if declared, err = uses.checkSet(name, properties); err != nil {
			return 0, nil, err
		}
	}
	// An assignment can set any parameter, so a stored one is never removed.
	before, _ := lookup(previous.Document, "properties.parameters")
	stored, _ := before.(map[string]any)
	for parameter, declaration := range stored {
		old, _ := declaration.(map[string]any)
		if next, ok := declared[strings.ToLower(parameter)]; !ok || !strings.EqualFold(next.kind, text(old, "type")) {
			return 0, nil, fail(400, "InvalidPolicyParameterUpdate", "The parameter '%s' of the policy '%s' cannot be removed or change its type.", parameter, name)
		}
	}
	document := map[string]any{"id": q.e.policyID(kind, name), "name": name, "type": policyNamespace + "/" + kind.resource, "properties": properties, "systemData": q.systemData(previous.Document)}
	if err := kind.records.save(tx, key, scope, document); err != nil {
		return 0, nil, err
	}
	if !creating {
		// The new version applies to existing assignments at once.
		if err := uses.recheck(key, "still uses the definition"); err != nil {
			return 0, nil, err
		}
	}
	status := 201
	if !creating && q.b.op.Responses["200"] != "" {
		status = 200
	}
	return status, document, tx.Commit()
}

func (q *request) policy() (record, error) {
	kind := q.policyKind()
	name := q.values[kind.name]
	r, err := kind.records.find(q.e.store.db, strings.ToLower(q.e.policyID(kind, name)))
	if errors.Is(err, sql.ErrNoRows) {
		return r, fail(404, kind.missing, "The policy definition '%s' could not be found.", name)
	}
	return r, err
}

func getPolicyDefinition(q *request) (int, any, error) {
	r, err := q.policy()
	return 200, r.Document, err
}

func listPolicyDefinitions(q *request) (int, any, error) {
	return q.page(q.policyKind().records, q.e.subscriptionKey(), nil, func(r record) any { return r.Document })
}

func deletePolicyDefinition(q *request) (int, any, error) {
	kind := q.policyKind()
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	key := strings.ToLower(q.e.policyID(kind, q.values[kind.name]))
	found, err := kind.records.remove(tx, key)
	if err != nil {
		return 0, nil, err
	}
	if !found {
		return 204, nil, nil
	}
	var used *armError
	if err := newPolicyLoader(q.r.Context(), q.e, tx).recheck(key, "uses it"); err != nil {
		if !errors.As(err, &used) {
			return 0, nil, err
		}
		return 0, nil, fail(400, "InvalidDeletePolicyDefinitionRequest", "The policy definition '%s' cannot be deleted. %s", q.values[kind.name], used.message)
	}
	return 200, nil, tx.Commit()
}

// assignmentScope returns the ID and key of the scope in the request path.
func (q *request) assignmentScope(db querier) (string, string, error) {
	path := "/" + strings.Trim(q.values[q.b.scope], "/")
	if q.b.scope == "" {
		path = q.e.subscriptionKey()
		if q.b.group != "" {
			path = q.groupKey()
		}
	}
	if strings.EqualFold(path, q.e.subscriptionKey()) {
		return q.e.subscriptionKey(), q.e.subscriptionKey(), nil
	}
	key, kind, ok := q.parseID(path)
	if !ok {
		return "", "", fail(400, "InvalidPolicyAssignmentScope", "The scope '%s' is not a subscription, a resource group or a resource of the simulator.", path)
	}
	r, err := find(db, key)
	if errors.Is(err, sql.ErrNoRows) {
		if kind == groupType {
			return "", "", fail(404, "ResourceGroupNotFound", "Resource group '%s' could not be found.", lastSegment(path))
		}
		return "", "", fail(404, "ResourceNotFound", "The Resource '%s' was not found.", path)
	}
	return text(r.Document, "id"), key, err
}

func assignmentKey(scope, name string) string {
	return strings.ToLower(scope + "/providers/" + policyNamespace + "/policyAssignments/" + name)
}

func putPolicyAssignment(q *request) (int, any, error) {
	name := q.values["policyAssignmentName"]
	properties, err := q.policyProperties(name)
	if err != nil {
		return 0, nil, err
	}
	if err := errors.Join(supported(q.body, "", "properties", "identity", "location"),
		supported(properties, "properties.", "displayName", "description", "metadata", "policyDefinitionId", "notScopes", "parameters", "enforcementMode", "nonComplianceMessages")); err != nil {
		return 0, nil, err
	}
	if err := described(properties); err != nil {
		return 0, nil, err
	}
	switch text(properties, "enforcementMode") {
	case "":
		properties["enforcementMode"] = "Default"
	case "Default", "DoNotEnforce":
	default:
		return 0, nil, fail(400, "InvalidRequestContent", "The enforcement mode '%s' is not supported by the simulator.", text(properties, "enforcementMode"))
	}
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	scope, scopeKey, err := q.assignmentScope(tx)
	if err != nil {
		return 0, nil, err
	}
	messages, _ := properties["nonComplianceMessages"].([]any)
	if len(messages) > policyReferences+1 {
		return 0, nil, fail(400, "InvalidRequestContent", "The simulator allows at most %d non-compliance messages.", policyReferences+1)
	}
	for _, item := range messages {
		entry, _ := item.(map[string]any)
		if message := text(entry, "message"); message == "" || len([]rune(message)) > 1024 {
			return 0, nil, fail(400, "InvalidRequestContent", "The simulator allows 1 to 1,024 characters in a non-compliance message.")
		}
	}
	excluded, _ := properties["notScopes"].([]any)
	if len(excluded) > policyExclusions {
		return 0, nil, fail(400, "InvalidRequestContent", "The simulator allows at most %d excluded scopes.", policyExclusions)
	}
	for _, item := range excluded {
		if path, _ := item.(string); !below(strings.ToLower(path), scopeKey) {
			return 0, nil, fail(400, "InvalidPolicyAssignmentNotScopes", "The excluded scope '%s' is not below the scope of the assignment.", item)
		}
	}
	key := assignmentKey(scopeKey, name)
	previous, err := assignmentRecords.find(tx, key)
	if errors.Is(err, sql.ErrNoRows) {
		if err := q.assignmentCapacity(tx, scopeKey); err != nil {
			return 0, nil, err
		}
	} else if err != nil {
		return 0, nil, err
	}
	document := map[string]any{"id": scope + "/providers/" + policyNamespace + "/policyAssignments/" + name, "name": name, "type": policyNamespace + "/policyAssignments", "systemData": q.systemData(previous.Document)}
	identity, _ := q.body["identity"].(map[string]any)
	if identity != nil && !strings.EqualFold(text(identity, "type"), "None") {
		location, ok := q.e.locations[normalizeLocation(text(q.body, "location"))]
		if !ok {
			return 0, nil, fail(400, "LocationRequired", "An assignment with a managed identity needs an available location.")
		}
		document["identity"], document["location"] = identity, location
		if err := q.identity(tx, document, previous.Document); err != nil {
			return 0, nil, err
		}
	}
	properties["scope"], properties["instanceId"] = scope, newUUID()
	if prior := text(previous.Document, "properties.instanceId"); prior != "" {
		properties["instanceId"] = prior
	}
	document["properties"] = properties
	if _, err := newPolicyLoader(q.r.Context(), q.e, tx).uses(record{Key: key, Document: document}); err != nil {
		return 0, nil, err
	}
	if err := assignmentRecords.save(tx, key, scopeKey, document); err != nil {
		return 0, nil, err
	}
	// Every write reads all assignments in its scope, so they must fit together.
	if err := newPolicyLoader(q.r.Context(), q.e, tx).recheck("", "cannot be applied"); err != nil {
		return 0, nil, err
	}
	return 201, document, tx.Commit()
}

func (q *request) assignmentCapacity(tx *sql.Tx, scope string) error {
	n, err := assignmentRecords.count(tx, scope)
	if err != nil {
		return err
	}
	all, err := assignmentRecords.all(tx)
	if err != nil {
		return err
	}
	if n >= policyAssignments || len(all) >= policyAssignmentsIn {
		return fail(409, "QuotaExceeded", "The simulator allows at most %d policy assignments of one scope and %d in total.", policyAssignments, policyAssignmentsIn)
	}
	return nil
}

// below reports whether a lower-case ID is the scope or inside it.
func below(key, scope string) bool { return key == scope || strings.HasPrefix(key, scope+"/") }

func getPolicyAssignment(q *request) (int, any, error) {
	name := q.values["policyAssignmentName"]
	_, scope, err := q.assignmentScope(q.e.store.db)
	if err != nil {
		return 0, nil, err
	}
	r, err := assignmentRecords.find(q.e.store.db, assignmentKey(scope, name))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, fail(404, "PolicyAssignmentNotFound", "The policy assignment '%s' is not found.", name)
	}
	return 200, r.Document, err
}

func deletePolicyAssignment(q *request) (int, any, error) {
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	_, scope, err := q.assignmentScope(tx)
	if err != nil {
		return 0, nil, err
	}
	key := assignmentKey(scope, q.values["policyAssignmentName"])
	r, err := assignmentRecords.find(tx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return 204, nil, nil
	} else if err != nil {
		return 0, nil, err
	}
	if _, err := assignmentRecords.remove(tx, key); err != nil {
		return 0, nil, err
	}
	return 200, r.Document, tx.Commit()
}

// listPolicyAssignments answers for a scope. Without a filter it includes the
// assignments above and below the scope.
func listPolicyAssignments(q *request) (int, any, error) {
	_, scope, err := q.assignmentScope(q.e.store.db)
	if err != nil {
		return 0, nil, err
	}
	filter, _ := q.params["$filter"].(string)
	definition, byDefinition := strings.CutPrefix(filter, "policyDefinitionId eq '")
	if byDefinition {
		definition, byDefinition = strings.CutSuffix(definition, "'")
	}
	if !byDefinition && !equalsAny(filter, "", "atScope()", "atExactScope()") {
		return 0, nil, fail(400, "InvalidFilterInQueryString", "The $filter must be atScope(), atExactScope() or policyDefinitionId eq '{id}'.")
	}
	all, err := assignmentRecords.all(q.e.store.db)
	if err != nil {
		return 0, nil, err
	}
	items := []any{}
	for _, r := range all {
		at := strings.ToLower(text(r.Document, "properties.scope"))
		switch {
		case strings.EqualFold(filter, "atExactScope()") && at != scope,
			strings.EqualFold(filter, "atScope()") && !below(scope, at),
			byDefinition && !strings.EqualFold(definition, text(r.Document, "properties.policyDefinitionId")),
			!below(scope, at) && !below(at, scope):
			continue
		}
		items = append(items, r.Document)
	}
	return 200, map[string]any{"value": items}, nil
}

// policyUse is one definition as one assignment applies it.
type policyUse struct {
	assignment record
	scope      string
	excluded   []string // lower-case notScopes
	enforced   bool
	definition map[string]any
	set        map[string]any // the initiative, if any
	reference  map[string]any // its entry for the definition
	rule       *policyRule
	parameters map[string]any
	effect     string
}

// policyLoader reads definitions once for many assignments.
type policyLoader struct {
	e     *Engine
	db    querier
	rules map[string]*policyRule
	docs  map[string]map[string]any
	// applied holds the expanded assignments of each scope read so far.
	applied map[string][]*policyUse
	// expanded counts the definitions of the assignments read so far.
	expanded int
	// budget pays for the parameter expressions of initiatives.
	budget *expression.Budget
}

func newPolicyLoader(ctx context.Context, e *Engine, db querier) *policyLoader {
	return &policyLoader{e: e, db: db, rules: map[string]*policyRule{}, docs: map[string]map[string]any{}, applied: map[string][]*policyUse{}, budget: writeBudget(ctx)}
}

// at expands the assignments of a scope once.
func (l *policyLoader) at(scope string) ([]*policyUse, error) {
	if uses, found := l.applied[scope]; found {
		return uses, nil
	}
	assignments, err := assignmentRecords.after(l.db, scope, 0, policyAssignments)
	if err != nil {
		return nil, err
	}
	var out []*policyUse
	for _, assignment := range assignments {
		list, err := l.uses(assignment)
		if err != nil {
			return nil, err
		}
		out = append(out, list...)
	}
	l.applied[scope] = out
	return out, nil
}

// document reads a definition or an initiative by its ID.
func (l *policyLoader) document(id string, kind policyKind) (map[string]any, error) {
	key := strings.ToLower(id)
	if document := l.docs[key]; document != nil {
		return document, nil
	}
	r, err := kind.records.find(l.db, key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail(404, kind.missing, "The policy definition specified in policy assignment or policy set definition '%s' could not be found. The simulator has custom definitions only.", id)
	} else if err != nil {
		return nil, err
	}
	l.docs[key] = r.Document
	return r.Document, nil
}

func (l *policyLoader) rule(id string) (map[string]any, *policyRule, error) {
	document, err := l.document(id, singlePolicy)
	if err != nil {
		return nil, nil, err
	}
	key := strings.ToLower(id)
	if l.rules[key] == nil {
		properties, _ := document["properties"].(map[string]any)
		if l.rules[key], err = l.e.compilePolicy(properties); err != nil {
			return nil, nil, err
		}
	}
	return document, l.rules[key], nil
}

// uses expands an assignment to the definitions it applies.
func (l *policyLoader) uses(assignment record) ([]*policyUse, error) {
	properties, _ := assignment.Document["properties"].(map[string]any)
	base := policyUse{assignment: assignment, scope: strings.ToLower(text(properties, "scope")), enforced: text(properties, "enforcementMode") != "DoNotEnforce"}
	for _, path := range strings_(properties, "notScopes") {
		base.excluded = append(base.excluded, strings.ToLower(path))
	}
	id := text(properties, "policyDefinitionId")
	supplied, _ := properties["parameters"].(map[string]any)
	if !strings.Contains(strings.ToLower(id), "/policysetdefinitions/") {
		use, err := l.use(base, id, supplied, nil)
		return []*policyUse{use}, err
	}
	set, err := l.document(id, policySet)
	if err != nil {
		return nil, err
	}
	base.set = set
	body, _ := set["properties"].(map[string]any)
	raw, _ := body["parameters"].(map[string]any)
	declared, err := declarePolicyParameters(raw, policySetParameters)
	if err != nil {
		return nil, err
	}
	values, err := bindPolicyParameters(declared, supplied, text(set, "name"), func(v any) (any, error) { return v, nil })
	if err != nil {
		return nil, err
	}
	var out []*policyUse
	references, _ := body["policyDefinitions"].([]any)
	for _, item := range references {
		base.reference, _ = item.(map[string]any)
		supplied, _ := base.reference["parameters"].(map[string]any)
		use, err := l.use(base, text(base.reference, "policyDefinitionId"), supplied, func(v any) (any, error) {
			compiled, err := (&policyCompiler{e: l.e, declared: declared, used: map[string]bool{}}).value(v)
			if err != nil {
				return nil, err
			}
			return (&policyCase{e: l.e, budget: l.budget, parameters: values}).resolve(compiled)
		})
		if err != nil {
			return nil, err
		}
		out = append(out, use)
	}
	return out, nil
}

func (l *policyLoader) use(base policyUse, id string, supplied map[string]any, evaluate func(any) (any, error)) (*policyUse, error) {
	if l.expanded++; l.expanded > policyExpanded {
		return nil, fail(409, "QuotaExceeded", "The policy assignments of the simulator apply at most %d definitions together.", policyExpanded)
	}
	if evaluate == nil {
		evaluate = func(v any) (any, error) { return v, nil }
	}
	var err error
	if base.definition, base.rule, err = l.rule(id); err != nil {
		return nil, err
	}
	if base.parameters, err = bindPolicyParameters(base.rule.parameters, supplied, text(base.definition, "name"), evaluate); err != nil {
		return nil, asPolicyError(err)
	}
	effect, err := (&policyCase{e: l.e, budget: l.budget, parameters: base.parameters}).resolve(base.rule.effect)
	if err != nil {
		return nil, asPolicyError(err)
	}
	name, _ := effect.(string)
	base.effect = strings.ToLower(name)
	if base.effect == "modify" && base.assignment.Document["identity"] == nil {
		return nil, fail(400, "ResourceIdentityRequired", "The policy assignment '%s' request is invalid. Policy assignments must include a 'managed identity' when assigning 'Modify' effect policies.", text(base.assignment.Document, "name"))
	}
	return &base, base.rule.supports(l.e, name)
}

// asPolicyError reports a failed expression of a definition or assignment.
func asPolicyError(err error) error {
	var fault *expression.Error
	if errors.As(err, &fault) {
		return fail(400, "InvalidPolicyParameters", "%s", fault.Message)
	}
	return err
}

// checkSet checks an initiative before it is stored.
func (l *policyLoader) checkSet(name string, properties map[string]any) (map[string]policyParameter, error) {
	raw, _ := properties["parameters"].(map[string]any)
	declared, err := declarePolicyParameters(raw, policySetParameters)
	if err != nil {
		return nil, err
	}
	groups := map[string]bool{}
	list, _ := properties["policyDefinitionGroups"].([]any)
	if len(list) > policyReferences {
		return nil, fail(400, "InvalidPolicySetDefinition", "The simulator allows at most %d policy groups.", policyReferences)
	}
	for _, item := range list {
		group, _ := item.(map[string]any)
		groups[strings.ToLower(text(group, "name"))] = true
	}
	references, _ := properties["policyDefinitions"].([]any)
	if len(references) == 0 || len(references) > policyReferences {
		return nil, fail(400, "InvalidPolicySetDefinition", "The policy set '%s' needs 1 to %d policy definitions.", name, policyReferences)
	}
	taken := map[string]bool{}
	for _, item := range references {
		reference, _ := item.(map[string]any)
		if err := supported(reference, "policyDefinitions.", "policyDefinitionId", "parameters", "policyDefinitionReferenceId", "groupNames"); err != nil {
			return nil, err
		}
		id := text(reference, "policyDefinitionReferenceId")
		if id == "" {
			id = strings.ReplaceAll(newUUID(), "-", "")
			reference["policyDefinitionReferenceId"] = id
		}
		if lower := strings.ToLower(id); taken[lower] || len(id) > 128 {
			return nil, fail(400, "InvalidPolicySetDefinition", "The policy definition reference '%s' appears twice or is longer than 128 characters.", id)
		} else {
			taken[lower] = true
		}
		names, _ := reference["groupNames"].([]any)
		for _, group := range names {
			if label, _ := group.(string); !groups[strings.ToLower(label)] {
				return nil, fail(400, "InvalidPolicySetDefinition", "The policy group '%v' is not defined.", group)
			}
		}
		definition, rule, err := l.rule(text(reference, "policyDefinitionId"))
		if err != nil {
			return nil, err
		}
		supplied, _ := reference["parameters"].(map[string]any)
		if _, err := bindPolicyParameters(rule.parameters, supplied, text(definition, "name"), nil); err != nil {
			return nil, err
		}
		if _, err := (&policyCompiler{e: l.e, declared: declared, used: map[string]bool{}}).value(supplied); err != nil {
			return nil, err
		}
	}
	return declared, nil
}

// recheck refuses a change that would break an initiative or assignment that
// refers to the changed definition.
func (l *policyLoader) recheck(changed, reason string) error {
	sets, err := policySetRecords.all(l.db)
	if err != nil {
		return err
	}
	for _, set := range sets {
		properties, _ := set.Document["properties"].(map[string]any)
		references, _ := properties["policyDefinitions"].([]any)
		if slices.ContainsFunc(references, func(item any) bool {
			reference, _ := item.(map[string]any)
			return strings.EqualFold(text(reference, "policyDefinitionId"), changed)
		}) {
			if _, err := l.checkSet(text(set.Document, "name"), properties); err != nil {
				return inUse(err, set, reason)
			}
		}
	}
	assignments, err := assignmentRecords.all(l.db)
	if err != nil {
		return err
	}
	for _, assignment := range assignments {
		if _, err := l.uses(assignment); err != nil {
			return inUse(err, assignment, reason)
		}
	}
	return nil
}

func inUse(err error, user record, reason string) error {
	var refused *armError
	if !errors.As(err, &refused) {
		return err
	}
	return fail(refused.status, refused.code, "'%s' %s: %s", text(user.Document, "id"), reason, refused.message)
}
