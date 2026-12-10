package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

// Amazon Verified Permissions: schemas, static Cedar policies and
// authorization requests evaluated by the bounded Cedar subset in
// verifiedpermissions_cedar.go. Policy stores themselves are generic catalog
// rows; the tables below hold their children and are removed with the store.
const vpSchemaSQL = `
CREATE TABLE IF NOT EXISTS aws_vp_schemas(store TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, schema TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS aws_vp_policies(seq INTEGER PRIMARY KEY AUTOINCREMENT, store TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE, id TEXT NOT NULL, effect TEXT NOT NULL, statement TEXT NOT NULL, description TEXT, created TEXT NOT NULL, updated TEXT NOT NULL, UNIQUE(store,id));
CREATE TABLE IF NOT EXISTS aws_vp_tokens(store TEXT NOT NULL, token TEXT NOT NULL, fingerprint TEXT NOT NULL, policy TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(store,token), FOREIGN KEY(store,policy) REFERENCES aws_vp_policies(store,id) ON DELETE CASCADE);
`

// Local simulator budgets. They are not the Amazon Verified Permissions quotas.
const (
	vpMaxSchemaBytes = 100_000
	vpMaxPolicies    = 200
	vpMaxStoredBytes = 16 << 20
	vpMaxEntities    = 1000
	vpMaxBatch       = 30
	vpMaxPage        = 50
	vpDefaultPage    = 10
	vpTokenLifetime  = 8 * 3600 // seconds; Verified Permissions recognizes a client token for eight hours
	vpMaxParents     = 100
	vpMaxAttributes  = 100
)

var (
	vpIdent    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	vpNSName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(::[A-Za-z_][A-Za-z0-9_]*)*$`)
	vpDeferred = map[string]bool{"ipaddr": true, "decimal": true, "datetime": true, "duration": true}
)

func vpFault(kind, code, format string, args ...any) *fault {
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

// ---- schema subset ----

type vpSchema struct {
	namespaces []string
	types      map[string][]string     // entity type -> member-of entity types
	actions    map[cedarUID][]cedarUID // action -> action groups
}

// vpParseSchema accepts only the subset documented for the simulator:
// namespaces holding entityTypes (each with optional memberOfTypes) and
// actions (each with optional memberOf). Every other member is refused.
func vpParseSchema(text string) (*vpSchema, string, error) {
	if len(text) > vpMaxSchemaBytes {
		return nil, "", vpFault("limit", "ServiceQuotaExceededException", "The schema is larger than the local limit of %d bytes.", vpMaxSchemaBytes)
	}
	var doc map[string]any
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil || doc == nil || dec.More() {
		return nil, "", invalid("The schema must be one Cedar JSON object.")
	}
	s := &vpSchema{types: map[string][]string{}, actions: map[cedarUID][]cedarUID{}}
	type pending struct {
		ns     string
		kind   string
		name   string
		member any
	}
	var refs []pending
	names := make([]string, 0, len(doc))
	for ns := range doc {
		names = append(names, ns)
	}
	sort.Strings(names)
	for _, ns := range names {
		if ns != "" && !vpNSName.MatchString(ns) {
			return nil, "", invalid("The schema namespace %q is not a valid Cedar namespace.", ns)
		}
		body, ok := doc[ns].(map[string]any)
		if !ok {
			return nil, "", invalid("The schema namespace %q must be an object.", ns)
		}
		for key := range body {
			if key != "entityTypes" && key != "actions" {
				return nil, "", vpFault("unsupported", "", "The schema member %q is outside the supported Cedar schema subset; only entityTypes and actions are accepted.", key)
			}
		}
		if ns != "" {
			s.namespaces = append(s.namespaces, ns)
		}
		qualify := func(name string) string {
			if ns == "" || strings.Contains(name, "::") {
				return name
			}
			return ns + "::" + name
		}
		types, _ := body["entityTypes"].(map[string]any)
		if _, present := body["entityTypes"]; present && types == nil {
			return nil, "", invalid("entityTypes must be an object.")
		}
		for name, raw := range types {
			if !vpIdent.MatchString(name) || name == "Action" {
				return nil, "", invalid("%q is not a valid entity type name.", name)
			}
			shape, ok := raw.(map[string]any)
			if !ok {
				return nil, "", invalid("The entity type %q must be an object.", name)
			}
			for key := range shape {
				if key != "memberOfTypes" {
					return nil, "", vpFault("unsupported", "", "The entity type member %q is outside the supported Cedar schema subset; only memberOfTypes is accepted.", key)
				}
			}
			full := qualify(name)
			parents := []string{}
			if list, present := shape["memberOfTypes"]; present {
				items, ok := list.([]any)
				if !ok {
					return nil, "", invalid("memberOfTypes of %q must be an array of entity type names.", name)
				}
				for _, item := range items {
					parent, ok := item.(string)
					if !ok || !vpNSName.MatchString(parent) {
						return nil, "", invalid("memberOfTypes of %q must be an array of entity type names.", name)
					}
					parents = append(parents, qualify(parent))
				}
			}
			s.types[full] = parents
		}
		actions, _ := body["actions"].(map[string]any)
		if _, present := body["actions"]; present && actions == nil {
			return nil, "", invalid("actions must be an object.")
		}
		actionType := qualify("Action")
		for name, raw := range actions {
			if name == "" || len(name) > 200 {
				return nil, "", invalid("An action name must be 1 to 200 characters.")
			}
			shape, ok := raw.(map[string]any)
			if !ok {
				return nil, "", invalid("The action %q must be an object.", name)
			}
			for key := range shape {
				if key != "memberOf" {
					return nil, "", vpFault("unsupported", "", "The action member %q is outside the supported Cedar schema subset; only memberOf is accepted.", key)
				}
			}
			s.actions[cedarUID{actionType, name}] = nil
			refs = append(refs, pending{ns: ns, kind: "action", name: name, member: shape["memberOf"]})
		}
	}
	for full, parents := range s.types {
		for _, parent := range parents {
			if _, ok := s.types[parent]; !ok {
				return nil, "", invalid("The entity type %q lists %q in memberOfTypes, but the schema does not declare it.", full, parent)
			}
		}
	}
	for _, ref := range refs {
		actionType := "Action"
		if ref.ns != "" {
			actionType = ref.ns + "::Action"
		}
		self := cedarUID{actionType, ref.name}
		if ref.member == nil {
			continue
		}
		items, ok := ref.member.([]any)
		if !ok {
			return nil, "", invalid("memberOf of action %q must be an array.", ref.name)
		}
		for _, item := range items {
			group, ok := item.(map[string]any)
			id, idOK := group["id"].(string)
			if !ok || !idOK {
				return nil, "", invalid("memberOf of action %q must list objects with an id.", ref.name)
			}
			typ := actionType
			if t, present := group["type"]; present {
				if typ, ok = t.(string); !ok || !vpNSName.MatchString(typ) {
					return nil, "", invalid("memberOf of action %q has an invalid type.", ref.name)
				}
			}
			for key := range group {
				if key != "id" && key != "type" {
					return nil, "", invalid("memberOf of action %q has the unknown member %q.", ref.name, key)
				}
			}
			target := cedarUID{typ, id}
			if _, declared := s.actions[target]; !declared {
				return nil, "", invalid("The action %q is a member of %s, which the schema does not declare.", ref.name, target)
			}
			s.actions[self] = append(s.actions[self], target)
		}
	}
	for start := range s.actions {
		seen := map[cedarUID]bool{}
		queue := slices.Clone(s.actions[start])
		for len(queue) > 0 {
			current := queue[0]
			queue = queue[1:]
			if current == start {
				return nil, "", invalid("The action %s is a member of itself through its action groups.", start)
			}
			if !seen[current] {
				seen[current] = true
				queue = append(queue, s.actions[current]...)
			}
		}
	}
	sort.Strings(s.namespaces)
	canonical, err := json.Marshal(doc)
	if err != nil {
		return nil, "", err
	}
	return s, string(canonical), nil
}

// validatePolicy applies the validation the simulator performs in STRICT mode:
// every entity type, action and `is` type named by the policy must be declared
// by the schema. Cedar's type checking of attributes and operators is not
// performed.
func (s *vpSchema) validatePolicy(p *cedarPolicy) error {
	checkUID := func(uid cedarUID) error {
		if uid.typ == "Action" || strings.HasSuffix(uid.typ, "::Action") {
			if _, ok := s.actions[uid]; !ok {
				return invalid("Policy validation failed (UnrecognizedActionId): %s is not declared by the schema.", uid)
			}
			return nil
		}
		if _, ok := s.types[uid.typ]; !ok {
			return invalid("Policy validation failed (UnrecognizedEntityType): %s is not declared by the schema.", uid.typ)
		}
		return nil
	}
	checkType := func(typ string) error {
		if _, ok := s.types[typ]; !ok {
			return invalid("Policy validation failed (UnrecognizedEntityType): %s is not declared by the schema.", typ)
		}
		return nil
	}
	for _, scope := range []cedarScope{p.principal, p.action, p.resource} {
		switch scope.op {
		case "==", "in":
			if err := checkUID(scope.uid); err != nil {
				return err
			}
		case "is":
			if err := checkType(scope.typ); err != nil {
				return err
			}
		case "isin":
			if err := checkType(scope.typ); err != nil {
				return err
			}
			if err := checkUID(scope.uid); err != nil {
				return err
			}
		case "inset":
			for _, uid := range scope.set {
				if err := checkUID(uid); err != nil {
					return err
				}
			}
		}
	}
	var walk func(*cedarExpr) error
	walk = func(x *cedarExpr) error {
		switch x.op {
		case "uid":
			if err := checkUID(x.val.(cedarUID)); err != nil {
				return err
			}
		case "is":
			if err := checkType(x.name); err != nil {
				return err
			}
		}
		for _, a := range x.args {
			if err := walk(a); err != nil {
				return err
			}
		}
		return nil
	}
	for _, c := range p.conditions {
		if err := walk(c.expr); err != nil {
			return err
		}
	}
	return nil
}

// validateEntities requires every supplied entity to have a declared type and
// every parent to be of a type its child lists in memberOfTypes.
func (s *vpSchema) validateEntities(entities cedarEntities) error {
	for uid, entity := range entities {
		allowed, ok := s.types[uid.typ]
		if !ok {
			return invalid("The entity %s has a type the schema does not declare.", uid)
		}
		for _, parent := range entity.parents {
			if !slices.Contains(allowed, parent.typ) {
				return invalid("The entity %s cannot be a member of %s according to the schema.", uid, parent)
			}
		}
	}
	return nil
}

func (s *vpSchema) actionEntities(into cedarEntities) {
	for uid, groups := range s.actions {
		into[uid] = &cedarEntity{attrs: cedarRecord{}, parents: groups}
	}
}

// ---- request values ----

func vpUID(value any, typeMember, idMember string) (cedarUID, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return cedarUID{}, invalid("An entity identifier must be an object.")
	}
	typ, _ := object[typeMember].(string)
	id, _ := object[idMember].(string)
	if typ == "" || id == "" {
		return cedarUID{}, invalid("An entity identifier needs %s and %s.", typeMember, idMember)
	}
	return cedarUID{typ, id}, nil
}

// vpValue converts one AttributeValue union to a Cedar value.
func vpValue(value any, depth int) (any, error) {
	if depth > cedarMaxDepth {
		return nil, invalid("An attribute value is nested more than %d levels deep.", cedarMaxDepth)
	}
	object, ok := value.(map[string]any)
	if !ok || len(object) != 1 {
		return nil, invalid("An attribute value must set exactly one member.")
	}
	for kind, item := range object {
		switch kind {
		case "boolean":
			if b, ok := item.(bool); ok {
				return b, nil
			}
		case "long":
			if n, ok := item.(int64); ok {
				return n, nil
			}
		case "string":
			if s, ok := item.(string); ok {
				return s, nil
			}
		case "entityIdentifier":
			return vpUID(item, "entityType", "entityId")
		case "set":
			items, ok := item.([]any)
			if !ok {
				break
			}
			out := cedarSet{}
			for _, element := range items {
				v, err := vpValue(element, depth+1)
				if err != nil {
					return nil, err
				}
				if !cedarContains(out, v) {
					out = append(out, v)
				}
			}
			return out, nil
		case "record":
			members, ok := item.(map[string]any)
			if !ok {
				break
			}
			out := cedarRecord{}
			for key, element := range members {
				v, err := vpValue(element, depth+1)
				if err != nil {
					return nil, err
				}
				out[key] = v
			}
			return out, nil
		default:
			if vpDeferred[kind] {
				return nil, vpFault("unsupported", "", "The %s attribute type is outside the supported Cedar subset.", kind)
			}
		}
		return nil, invalid("The attribute value member %q is malformed.", kind)
	}
	return nil, invalid("An attribute value must set exactly one member.")
}

func vpRecord(value any) (cedarRecord, error) {
	members, _ := value.(map[string]any)
	if len(members) > vpMaxAttributes {
		return nil, invalid("At most %d attributes are accepted per entity or context.", vpMaxAttributes)
	}
	out := cedarRecord{}
	for key, item := range members {
		v, err := vpValue(item, 1)
		if err != nil {
			return nil, err
		}
		out[key] = v
	}
	return out, nil
}

func vpContext(definition any) (cedarRecord, error) {
	object, ok := definition.(map[string]any)
	if !ok {
		return cedarRecord{}, nil
	}
	if _, raw := object["cedarJson"]; raw {
		return nil, vpFault("unsupported", "", "cedarJson context is outside the supported subset; use contextMap.")
	}
	return vpRecord(object["contextMap"])
}

func vpEntities(definition any) (cedarEntities, error) {
	out := cedarEntities{}
	object, ok := definition.(map[string]any)
	if !ok {
		return out, nil
	}
	if _, raw := object["cedarJson"]; raw {
		return nil, vpFault("unsupported", "", "cedarJson entities are outside the supported subset; use entityList.")
	}
	items, _ := object["entityList"].([]any)
	if len(items) > vpMaxEntities {
		return nil, invalid("At most %d entities are accepted per request.", vpMaxEntities)
	}
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		uid, err := vpUID(item["identifier"], "entityType", "entityId")
		if err != nil {
			return nil, err
		}
		if uid.typ == "Action" || strings.HasSuffix(uid.typ, "::Action") {
			return nil, invalid("Actions can't be included in entities; declare them in the schema.")
		}
		if _, dup := out[uid]; dup {
			return nil, invalid("The entity %s appears more than once.", uid)
		}
		if tags, _ := item["tags"].(map[string]any); len(tags) > 0 {
			return nil, vpFault("unsupported", "", "Entity tags are outside the supported Cedar subset.")
		}
		attrs, err := vpRecord(item["attributes"])
		if err != nil {
			return nil, err
		}
		entity := &cedarEntity{attrs: attrs}
		parents, _ := item["parents"].([]any)
		if len(parents) > vpMaxParents {
			return nil, invalid("At most %d parents are accepted per entity.", vpMaxParents)
		}
		for _, p := range parents {
			parent, err := vpUID(p, "entityType", "entityId")
			if err != nil {
				return nil, err
			}
			entity.parents = append(entity.parents, parent)
		}
		out[uid] = entity
	}
	return out, nil
}

// vpCheckRequest is the input-only validation of IsAuthorized and each
// BatchIsAuthorized request. Unspecified principals, actions or resources are
// refused because their behavior has not been verified.
func vpCheckRequest(item map[string]any) error {
	for _, member := range []string{"principal", "action", "resource"} {
		if _, ok := item[member].(map[string]any); !ok {
			return Failure("ValidationException", fmt.Sprintf("The simulator requires %s in every authorization request.", member))
		}
	}
	return nil
}

func vpCheckIsAuthorized(input map[string]any) error { return vpCheckRequest(input) }

func vpCheckBatch(input map[string]any) error {
	items, _ := input["requests"].([]any)
	if len(items) > vpMaxBatch {
		return Failure("ValidationException", fmt.Sprintf("A batch holds at most %d requests.", vpMaxBatch))
	}
	var principal, resource any
	samePrincipal, sameResource := true, true
	for i, raw := range items {
		item, _ := raw.(map[string]any)
		if err := vpCheckRequest(item); err != nil {
			return err
		}
		if i == 0 {
			principal, resource = item["principal"], item["resource"]
			continue
		}
		samePrincipal = samePrincipal && fingerprint(map[string]any{"v": item["principal"]}) == fingerprint(map[string]any{"v": principal})
		sameResource = sameResource && fingerprint(map[string]any{"v": item["resource"]}) == fingerprint(map[string]any{"v": resource})
	}
	if !samePrincipal && !sameResource {
		return Failure("ValidationException", "Either the principal or the resource must be identical across all requests of a batch.")
	}
	return nil
}

func vpCheckPolicyDefinition(input map[string]any) error {
	definition, _ := input["definition"].(map[string]any)
	if _, linked := definition["templateLinked"]; linked {
		return Failure("ValidationException", "Template-linked policies are not supported because policy templates are not supported.")
	}
	return nil
}

// ---- storage ----

type vpPolicyRow struct {
	seq                            int64
	id, effect, statement, created string
	description                    sql.NullString
	updated                        string
	policy                         *cedarPolicy
}

type vpReader interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (q *request) vpStoreResource() *Resource { return q.b.spec.resource("policyStore") }

// vpStore resolves and authorizes the policy store of this request. A missing
// store is disclosed only to a caller that may perform the action on it.
func (q *request) vpStore(id string) (row, error) {
	res := q.vpStoreResource()
	r, err := find(q.e.store.db, "verifiedpermissions", q.region, "policyStore", "", id)
	if errors.Is(err, sql.ErrNoRows) {
		if err := q.authorize(q.formatARN(res, id, id, nil)); err != nil {
			return row{}, err
		}
		return row{}, vpFault("notfound", "", "The policy store %s does not exist.", id)
	}
	if err != nil {
		return row{}, err
	}
	if err := q.authorize(r.ARN); err != nil {
		return row{}, err
	}
	return r, nil
}

// vpStoreIn re-reads the authorized store inside a transaction.
func vpStoreIn(tx *sql.Tx, r row) (row, error) {
	current, err := findARN(tx, r.Service, r.ARN)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, vpFault("notfound", "", "The policy store %s does not exist.", r.ID)
	}
	return current, err
}

func vpStrict(store row) bool {
	settings, _ := store.Document["validationSettings"].(map[string]any)
	return settings["mode"] == "STRICT"
}

func vpLoadSchema(tx vpReader, ctx context.Context, store row) (*vpSchema, error) {
	var text string
	err := tx.QueryRowContext(ctx, "SELECT schema FROM aws_vp_schemas WHERE store=?", store.ARN).Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	schema, _, err := vpParseSchema(text)
	if err != nil {
		return nil, fmt.Errorf("stored schema of %s is damaged: %v", store.ID, err)
	}
	return schema, nil
}

func vpLoadPolicies(tx vpReader, ctx context.Context, store row, where string, args ...any) ([]vpPolicyRow, error) {
	rows, err := tx.QueryContext(ctx, "SELECT seq,id,effect,statement,description,created,updated FROM aws_vp_policies WHERE store=?"+where+" ORDER BY seq", append([]any{store.ARN}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []vpPolicyRow
	for rows.Next() {
		var p vpPolicyRow
		if err := rows.Scan(&p.seq, &p.id, &p.effect, &p.statement, &p.description, &p.created, &p.updated); err != nil {
			return nil, err
		}
		if p.policy, err = cedarParsePolicy(p.statement); err != nil || p.policy.effect != p.effect {
			return nil, fmt.Errorf("stored policy %s is damaged", p.id)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---- views ----

func vpEntityView(uid cedarUID) map[string]any {
	return map[string]any{"entityType": uid.typ, "entityId": uid.id}
}

// vpScopeView is the principal or resource a policy names. Scopes that name
// no entity (`is T` and unconstrained) are omitted, as the output is optional.
func vpScopeView(s cedarScope) (map[string]any, bool) {
	switch s.op {
	case "==", "in", "isin":
		return vpEntityView(s.uid), true
	}
	return nil, false
}

func vpActionsView(s cedarScope) []any {
	var uids []cedarUID
	switch s.op {
	case "==", "in":
		uids = []cedarUID{s.uid}
	case "inset":
		uids = s.set
	}
	out := make([]any, 0, len(uids))
	for _, uid := range uids {
		out = append(out, map[string]any{"actionType": uid.typ, "actionId": uid.id})
	}
	return out
}

// vpPolicyView renders a stored policy. Detail selects what the official
// shape carries: "scope" (create and update), "full" (get), "item" (list) or
// "batch" (BatchGetPolicy).
func vpPolicyView(store row, p vpPolicyRow, detail string) map[string]any {
	static := map[string]any{}
	if p.description.Valid && p.description.String != "" {
		static["description"] = p.description.String
	}
	if detail != "item" {
		static["statement"] = p.statement
	}
	out := map[string]any{"policyStoreId": store.ID, "policyId": p.id, "policyType": "STATIC", "createdDate": p.created, "lastUpdatedDate": p.updated}
	if detail != "batch" {
		out["effect"] = p.policy.effect
		if view, ok := vpScopeView(p.policy.principal); ok {
			out["principal"] = view
		}
		if view, ok := vpScopeView(p.policy.resource); ok {
			out["resource"] = view
		}
		if actions := vpActionsView(p.policy.action); len(actions) > 0 {
			out["actions"] = actions
		}
	}
	if detail != "scope" {
		out["definition"] = map[string]any{"static": static}
	}
	return out
}

func (q *request) vpProject(out map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, out, 0)
	if !ok {
		return nil, errors.New("invalid verified permissions output")
	}
	return value.(map[string]any), nil
}

// ---- operations ----

func (q *request) vpOperation() (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "PutSchema":
		out, err = q.vpPutSchema()
	case "GetSchema":
		out, err = q.vpGetSchema()
	case "CreatePolicy":
		out, err = q.vpCreatePolicy()
	case "UpdatePolicy":
		out, err = q.vpUpdatePolicy()
	case "GetPolicy":
		out, err = q.vpGetPolicy()
	case "DeletePolicy":
		out, err = q.vpDeletePolicy()
	case "ListPolicies":
		out, err = q.vpListPolicies()
	case "BatchGetPolicy":
		out, err = q.vpBatchGetPolicy()
	case "IsAuthorized", "BatchIsAuthorized":
		out, err = q.vpIsAuthorized()
	default:
		err = errors.New("unknown verified permissions operation")
	}
	if err != nil {
		return nil, err
	}
	return q.vpProject(out)
}

func (q *request) storeID() string {
	id, _ := q.input["policyStoreId"].(string)
	return id
}

func (q *request) vpPutSchema() (map[string]any, error) {
	definition, _ := q.input["definition"].(map[string]any)
	text, _ := definition["cedarJson"].(string)
	schema, canonical, err := vpParseSchema(text)
	if err != nil {
		return nil, err
	}
	store, err := q.vpStore(q.storeID())
	if err != nil {
		return nil, err
	}
	var created, updated string
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := vpStoreIn(tx, store); err != nil {
			return err
		}
		if err := q.vpBytes(tx, len(canonical), store.ARN, "", true); err != nil {
			return err
		}
		now := q.now().Format(time.RFC3339Nano)
		return tx.QueryRowContext(q.ctx, `INSERT INTO aws_vp_schemas(store,schema,created,updated) VALUES(?,?,?,?)
			ON CONFLICT(store) DO UPDATE SET schema=excluded.schema, updated=excluded.updated RETURNING created,updated`,
			store.ARN, canonical, now, now).Scan(&created, &updated)
	})
	if err != nil {
		return nil, err
	}
	namespaces := make([]any, 0, len(schema.namespaces))
	for _, ns := range schema.namespaces {
		namespaces = append(namespaces, ns)
	}
	return map[string]any{"policyStoreId": store.ID, "namespaces": namespaces, "createdDate": created, "lastUpdatedDate": updated}, nil
}

func (q *request) vpGetSchema() (map[string]any, error) {
	store, err := q.vpStore(q.storeID())
	if err != nil {
		return nil, err
	}
	var text, created, updated string
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT schema,created,updated FROM aws_vp_schemas WHERE store=?", store.ARN).Scan(&text, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, vpFault("notfound", "", "The policy store %s has no schema.", store.ID)
	}
	if err != nil {
		return nil, err
	}
	schema, _, err := vpParseSchema(text)
	if err != nil {
		return nil, fmt.Errorf("stored schema of %s is damaged: %v", store.ID, err)
	}
	namespaces := make([]any, 0, len(schema.namespaces))
	for _, ns := range schema.namespaces {
		namespaces = append(namespaces, ns)
	}
	return map[string]any{"policyStoreId": store.ID, "schema": text, "namespaces": namespaces, "createdDate": created, "lastUpdatedDate": updated}, nil
}

func vpStatement(definition any) (string, string) {
	static, _ := definition.(map[string]any)
	if inner, ok := static["static"].(map[string]any); ok {
		static = inner
	}
	statement, _ := static["statement"].(string)
	description, _ := static["description"].(string)
	return statement, description
}

func vpParse(statement string) (*cedarPolicy, error) {
	policy, err := cedarParsePolicy(statement)
	if err != nil {
		return nil, invalid("The policy is not valid in the supported Cedar subset: %s.", err.Error())
	}
	return policy, nil
}

func vpValidate(tx *sql.Tx, q *request, store row, policy *cedarPolicy) error {
	if !vpStrict(store) {
		return nil
	}
	schema, err := vpLoadSchema(tx, q.ctx, store)
	if err != nil {
		return err
	}
	if schema == nil {
		return invalid("Policy validation failed: the policy store validates in STRICT mode but has no schema.")
	}
	return schema.validatePolicy(policy)
}

// vpBytes enforces the per-team storage budget for policies and schemas. The
// policy and the schema being replaced do not count against the new content.
func (q *request) vpBytes(tx *sql.Tx, adding int, store, policy string, replacesSchema bool) error {
	var used int64
	skip := ""
	if replacesSchema {
		skip = store
	}
	if err := tx.QueryRowContext(q.ctx, `SELECT (SELECT COALESCE(sum(length(CAST(statement AS BLOB))),0) FROM aws_vp_policies WHERE NOT(store=? AND id=?))+(SELECT COALESCE(sum(length(CAST(schema AS BLOB))),0) FROM aws_vp_schemas WHERE store<>?)`, store, policy, skip).Scan(&used); err != nil {
		return err
	}
	if used+int64(adding) > vpMaxStoredBytes {
		return vpFault("limit", "", "The local policy and schema storage budget is %d MiB per team.", vpMaxStoredBytes>>20)
	}
	return nil
}

func (q *request) vpBudget(tx *sql.Tx, store row, adding int) error {
	var count int
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_vp_policies WHERE store=?", store.ARN).Scan(&count); err != nil {
		return err
	}
	if count >= vpMaxPolicies {
		return vpFault("limit", "", "A policy store holds at most %d policies in the simulator.", vpMaxPolicies)
	}
	return q.vpBytes(tx, adding, store.ARN, "", false)
}

func (q *request) vpCreatePolicy() (map[string]any, error) {
	statement, description := vpStatement(q.input["definition"])
	policy, err := vpParse(statement)
	if err != nil {
		return nil, err
	}
	store, err := q.vpStore(q.storeID())
	if err != nil {
		return nil, err
	}
	token, _ := q.input["clientToken"].(string)
	sum := fingerprint(q.input, "clientToken")
	var created vpPolicyRow
	err = q.commit(func(tx *sql.Tx) error {
		current, err := vpStoreIn(tx, store)
		if err != nil {
			return err
		}
		store = current
		now := q.now()
		if token != "" {
			var saved, id string
			err := tx.QueryRowContext(q.ctx, "SELECT fingerprint,policy FROM aws_vp_tokens WHERE store=? AND token=? AND created>?", store.ARN, token, now.Unix()-vpTokenLifetime).Scan(&saved, &id)
			if err == nil {
				if saved != sum {
					return vpFault("conflict", "", "The client token already identifies a different policy definition.")
				}
				rows, err := vpLoadPolicies(tx, q.ctx, store, " AND id=?", id)
				if err != nil || len(rows) != 1 {
					return errors.Join(err, errors.New("the policy of a recorded client token is missing"))
				}
				created = rows[0]
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_vp_tokens WHERE store=? AND token=?", store.ARN, token); err != nil {
				return err
			}
		}
		if err := vpValidate(tx, q, store, policy); err != nil {
			return err
		}
		if err := q.vpBudget(tx, store, len(statement)); err != nil {
			return err
		}
		id, err := newID("alnum:22", "")
		if err != nil {
			return err
		}
		stamp := now.Format(time.RFC3339Nano)
		var desc any
		if description != "" {
			desc = description
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_vp_policies(store,id,effect,statement,description,created,updated) VALUES(?,?,?,?,?,?,?)", store.ARN, id, policy.effect, statement, desc, stamp, stamp)); err != nil {
			return err
		}
		if token != "" {
			if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_vp_tokens VALUES(?,?,?,?,?)", store.ARN, token, sum, id, now.Unix())); err != nil {
				return err
			}
		}
		created = vpPolicyRow{id: id, effect: policy.effect, statement: statement, created: stamp, updated: stamp, policy: policy, description: sql.NullString{String: description, Valid: description != ""}}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return vpPolicyView(store, created, "scope"), nil
}

func vpSameScope(a, b cedarScope) bool {
	return a.op == b.op && a.uid == b.uid && a.typ == b.typ && slices.Equal(a.set, b.set)
}

func (q *request) vpUpdatePolicy() (map[string]any, error) {
	statement, description := vpStatement(q.input["definition"])
	policy, err := vpParse(statement)
	if err != nil {
		return nil, err
	}
	store, err := q.vpStore(q.storeID())
	if err != nil {
		return nil, err
	}
	id, _ := q.input["policyId"].(string)
	var updated vpPolicyRow
	err = q.commit(func(tx *sql.Tx) error {
		current, err := vpStoreIn(tx, store)
		if err != nil {
			return err
		}
		store = current
		rows, err := vpLoadPolicies(tx, q.ctx, store, " AND id=?", id)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			return vpFault("notfound", "", "The policy %s does not exist in policy store %s.", id, store.ID)
		}
		old := rows[0]
		if old.policy.effect != policy.effect || !vpSameScope(old.policy.principal, policy.principal) || !vpSameScope(old.policy.resource, policy.resource) {
			return invalid("Only the action and the when and unless clauses of a static policy can change; the effect, principal and resource must stay the same.")
		}
		if err := vpValidate(tx, q, store, policy); err != nil {
			return err
		}
		if err := q.vpBytes(tx, len(statement), store.ARN, id, false); err != nil {
			return err
		}
		stamp := q.now().Format(time.RFC3339Nano)
		var desc any
		if description != "" {
			desc = description
		}
		if err := exactlyOne(tx.ExecContext(q.ctx, "UPDATE aws_vp_policies SET statement=?,description=?,updated=? WHERE store=? AND id=?", statement, desc, stamp, store.ARN, id)); err != nil {
			return err
		}
		updated = vpPolicyRow{id: id, effect: policy.effect, statement: statement, created: old.created, updated: stamp, policy: policy, description: sql.NullString{String: description, Valid: description != ""}}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return vpPolicyView(store, updated, "scope"), nil
}

func (q *request) vpGetPolicy() (map[string]any, error) {
	store, err := q.vpStore(q.storeID())
	if err != nil {
		return nil, err
	}
	id, _ := q.input["policyId"].(string)
	rows, err := vpLoadPolicies(q.e.store.db, q.ctx, store, " AND id=?", id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, vpFault("notfound", "", "The policy %s does not exist in policy store %s.", id, store.ID)
	}
	return vpPolicyView(store, rows[0], "full"), nil
}

func (q *request) vpDeletePolicy() (map[string]any, error) {
	store, err := q.vpStore(q.storeID())
	if err != nil {
		return nil, err
	}
	id, _ := q.input["policyId"].(string)
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := vpStoreIn(tx, store); err != nil {
			return err
		}
		// Deleting a policy that does not exist succeeds, as documented.
		_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_vp_policies WHERE store=? AND id=?", store.ARN, id)
		return err
	})
	return map[string]any{}, err
}

func (q *request) vpListPolicies() (map[string]any, error) {
	filter, _ := q.input["filter"].(map[string]any)
	scope := q.storeID() + "\x00" + fingerprint(map[string]any{"filter": filter})
	limit := int64(vpDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		if n < 1 || n > vpMaxPage {
			return nil, invalid("maxResults must be between 1 and %d.", vpMaxPage)
		}
		limit = n
	}
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, invalid("The next token does not match this request.")
		}
	}
	store, err := q.vpStore(q.storeID())
	if err != nil {
		return nil, err
	}
	rows, err := vpLoadPolicies(q.e.store.db, q.ctx, store, " AND seq>?", after)
	if err != nil {
		return nil, err
	}
	if t, ok := filter["policyType"].(string); ok && t != "STATIC" {
		rows = nil
	}
	if _, ok := filter["policyTemplateId"]; ok {
		rows = nil // no template-linked policy can exist
	}
	for _, member := range []string{"principal", "resource"} {
		reference, ok := filter[member].(map[string]any)
		if !ok {
			continue
		}
		rows = slices.DeleteFunc(rows, func(p vpPolicyRow) bool {
			named := p.policy.principal
			if member == "resource" {
				named = p.policy.resource
			}
			view, has := vpScopeView(named)
			if want, ok := reference["identifier"].(map[string]any); ok {
				return !has || view["entityType"] != want["entityType"] || view["entityId"] != want["entityId"]
			}
			unspecified, _ := reference["unspecified"].(bool)
			return has == unspecified
		})
	}
	out := map[string]any{}
	page := rows
	if int64(len(rows)) > limit {
		page = rows[:limit]
		out["nextToken"] = pageToken(q.op.Name, q.region, scope, page[len(page)-1].seq)
	}
	items := make([]any, 0, len(page))
	for _, p := range page {
		items = append(items, vpPolicyView(store, p, "item"))
	}
	out["policies"] = items
	return out, nil
}

func (q *request) vpBatchGetPolicy() (map[string]any, error) {
	requests, _ := q.input["requests"].([]any)
	stores := map[string]*row{}
	// Authorize every named store before disclosing whether any exists.
	for _, raw := range requests {
		item, _ := raw.(map[string]any)
		id, _ := item["policyStoreId"].(string)
		if _, seen := stores[id]; seen {
			continue
		}
		store, err := q.vpStore(id)
		var missing *fault
		switch {
		case errors.As(err, &missing) && missing.kind == "notfound":
			stores[id] = nil
		case err != nil:
			return nil, err
		default:
			stores[id] = &store
		}
	}
	results, failures := []any{}, []any{}
	for _, raw := range requests {
		item, _ := raw.(map[string]any)
		id, _ := item["policyStoreId"].(string)
		policyID, _ := item["policyId"].(string)
		store := stores[id]
		if store == nil {
			failures = append(failures, map[string]any{"code": "POLICY_STORE_NOT_FOUND", "policyStoreId": id, "policyId": policyID, "message": "The policy store " + id + " does not exist."})
			continue
		}
		rows, err := vpLoadPolicies(q.e.store.db, q.ctx, *store, " AND id=?", policyID)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			failures = append(failures, map[string]any{"code": "POLICY_NOT_FOUND", "policyStoreId": id, "policyId": policyID, "message": "The policy " + policyID + " does not exist in policy store " + id + "."})
			continue
		}
		results = append(results, vpPolicyView(*store, rows[0], "batch"))
	}
	return map[string]any{"results": results, "errors": failures}, nil
}

func (q *request) vpIsAuthorized() (map[string]any, error) {
	entities, err := vpEntities(q.input["entities"])
	if err != nil {
		return nil, err
	}
	var items []map[string]any
	batch := q.op.Name == "BatchIsAuthorized"
	if batch {
		for _, raw := range q.input["requests"].([]any) {
			items = append(items, raw.(map[string]any))
		}
	} else {
		items = []map[string]any{q.input}
	}
	envs := make([]cedarEnv, len(items))
	for i, item := range items {
		principal, err := vpUID(item["principal"], "entityType", "entityId")
		if err != nil {
			return nil, err
		}
		action, err := vpUID(item["action"], "actionType", "actionId")
		if err != nil {
			return nil, err
		}
		resource, err := vpUID(item["resource"], "entityType", "entityId")
		if err != nil {
			return nil, err
		}
		context, err := vpContext(item["context"])
		if err != nil {
			return nil, err
		}
		envs[i] = cedarEnv{principal: principal, action: action, resource: resource, context: context}
	}
	store, err := q.vpStore(q.storeID())
	if err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	current, err := vpStoreIn(tx, store)
	if err != nil {
		return nil, err
	}
	schema, err := vpLoadSchema(tx, q.ctx, current)
	if err != nil {
		return nil, err
	}
	world := cedarEntities{}
	if schema != nil {
		if err := schema.validateEntities(entities); err != nil {
			return nil, err
		}
		schema.actionEntities(world)
	}
	for uid, entity := range entities {
		world[uid] = entity
	}
	rows, err := vpLoadPolicies(tx, q.ctx, current, "")
	if err != nil {
		return nil, err
	}
	policies := make([]cedarNamedPolicy, len(rows))
	for i, r := range rows {
		policies[i] = cedarNamedPolicy{id: r.id, policy: r.policy}
	}
	results := make([]any, len(items))
	for i, item := range items {
		envs[i].entities = world
		decision := cedarDecide(&envs[i], policies)
		result := map[string]any{"decision": "DENY", "determiningPolicies": []any{}, "errors": []any{}}
		if decision.allow {
			result["decision"] = "ALLOW"
		}
		determining := make([]any, 0, len(decision.determining))
		for _, id := range decision.determining {
			determining = append(determining, map[string]any{"policyId": id})
		}
		failures := make([]any, 0, len(decision.errors))
		for _, text := range decision.errors {
			failures = append(failures, map[string]any{"errorDescription": text})
		}
		result["determiningPolicies"], result["errors"] = determining, failures
		if batch {
			echo := map[string]any{}
			for _, member := range []string{"principal", "action", "resource", "context"} {
				if v, ok := item[member]; ok {
					echo[member] = v
				}
			}
			result["request"] = echo
		}
		results[i] = result
	}
	if batch {
		return map[string]any{"results": results}, nil
	}
	return results[0].(map[string]any), nil
}
