package arm

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
)

const recordSuffix = "$recordsetnamesuffix"

// Rules between resources that a type declares: collections of several types,
// children that hold their parent, exclusive targets, cascading deletion,
// entity tags and derived members.

// set lists the types that share the collection, limit and list of t.
func (t *boundType) set() []string {
	if t.spec.Set == "" {
		return []string{t.key}
	}
	var keys []string
	for _, other := range t.parent.children {
		if other.spec.Set == t.spec.Set {
			keys = append(keys, other.key)
		}
	}
	return keys
}

// collection names what Limit counts, for error text.
func (t *boundType) collection() string {
	if t.spec.Set == "" {
		return t.full
	}
	return t.parent.full + " " + t.spec.Set
}

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func anys(list []string) []any {
	out := make([]any, len(list))
	for i, item := range list {
		out[i] = item
	}
	return out
}

// children counts the live resources of some types below one parent.
func children(q querier, parent string, types ...string) (int, error) {
	var count int
	err := q.QueryRow("SELECT count(*) FROM azure_arm_resources WHERE parent=? AND type IN ("+marks(len(types))+")", append([]any{parent}, anys(types)...)...).Scan(&count)
	return count, err
}

// referrers returns the resources of a type, except one, that refer to a key.
func referrers(q querier, target, resourceType, except string) ([]map[string]any, error) {
	list, err := rows(q, "type=? AND key<>? AND key IN (SELECT source FROM azure_arm_references WHERE target=?) ORDER BY seq", resourceType, except, target)
	documents := make([]map[string]any, len(list))
	for i, r := range list {
		documents[i] = r.Document
	}
	return documents, err
}

// observed sets the derived members of a document that is returned.
func (q *request) observed(db querier, document map[string]any) (map[string]any, error) {
	q.endpoints(document)
	for _, field := range sortedKeys(q.rt().spec.Derived) {
		value, err := q.rt().spec.Derived[field](q, db, strings.ToLower(text(document, "id")))
		if err != nil {
			return nil, err
		}
		if value != nil {
			assign(document, field, value)
		}
	}
	return document, nil
}

// endsWithLabel is the filter of the $recordsetnamesuffix parameter.
func endsWithLabel(name, suffix string) bool {
	return strings.HasSuffix(strings.ToLower(name), "."+strings.ToLower(suffix))
}

// counted derives the number of children of the types.
func counted(types ...string) Derive {
	return func(_ *request, db querier, key string) (any, error) {
		count, err := children(db, key, types...)
		return int64(count), err
	}
}

// referring derives the IDs of the resources of a type that refer to this one.
func referring(resourceType string) Derive {
	return func(_ *request, db querier, key string) (any, error) {
		list, err := referrers(db, key, strings.ToLower(resourceType), "")
		return identifiers(list), err
	}
}

// filled leaves an empty list out.
func filled(derive Derive) Derive {
	return func(q *request, db querier, key string) (any, error) {
		value, err := derive(q, db, key)
		if list, ok := value.([]any); ok && len(list) == 0 {
			return nil, err
		}
		return value, err
	}
}

// parentsReferring derives the parents of the resources that refer to this one.
func parentsReferring(resourceType string) Derive {
	return func(_ *request, db querier, key string) (any, error) {
		list, err := rows(db, "key IN (SELECT parent FROM azure_arm_resources WHERE type=? AND key IN (SELECT source FROM azure_arm_references WHERE target=?)) ORDER BY seq", strings.ToLower(resourceType), key)
		documents := make([]map[string]any, len(list))
		for i, r := range list {
			documents[i] = r.Document
		}
		return identifiers(documents), err
	}
}

// containing derives the IDs of the children of a type.
func containing(resourceType string) Derive {
	return func(_ *request, db querier, key string) (any, error) {
		list, err := within(db, key, resourceType)
		return identifiers(list), err
	}
}

// nested derives the children of a type with all of their members.
func nested(resourceType string) Derive {
	return func(_ *request, db querier, key string) (any, error) {
		list, err := within(db, key, resourceType)
		out := make([]any, len(list))
		for i, document := range list {
			out[i] = document
		}
		return out, err
	}
}

func within(db querier, key, resourceType string) ([]map[string]any, error) {
	list, err := rows(db, "parent=? AND type=? ORDER BY seq", key, strings.ToLower(resourceType))
	documents := make([]map[string]any, len(list))
	for i, r := range list {
		documents[i] = r.Document
	}
	return documents, err
}

func identifiers(list []map[string]any) []any {
	ids := make([]any, len(list))
	for i, document := range list {
		ids[i] = map[string]any{"id": document["id"]}
	}
	return ids
}

// users returns the elements of the members with one of the names that refer to
// a resource: for "ipConfigurations" and the reference
// "properties.ipConfigurations[].properties.subnet.id" the IP configurations. A
// reference without such a member is not counted.
func (q *request) users(db querier, key string, holders []string) ([]any, error) {
	result, err := db.Query("SELECT r.source, r.path FROM azure_arm_references r JOIN azure_arm_resources s ON s.key=r.source WHERE r.target=? ORDER BY s.seq, r.path", key)
	if err != nil {
		return nil, err
	}
	defer result.Close()
	var uses [][2]string
	for result.Next() {
		var source, path string
		if err := result.Scan(&source, &path); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(splitRef(path), func(name string) bool { return slices.Contains(holders, name) }) {
			uses = append(uses, [2]string{source, path})
		}
	}
	if err := result.Err(); err != nil {
		return nil, err
	}
	var out []any
	for _, use := range uses {
		elements, ok := q.holding[use]
		if !ok {
			if elements, err = elementsOf(db, use[0], splitRef(use[1]), holders); err != nil {
				return nil, err
			}
			if q.holding == nil {
				q.holding = map[[2]string]map[string][]any{}
			}
			q.holding[use] = elements
		}
		out = append(out, elements[key]...)
	}
	return out, nil
}

// elementsOf returns, for each resource that a reference of a document names,
// the elements that name it. A list needs the same document for each of its
// items, so the request keeps them.
func elementsOf(db querier, source string, member, holders []string) (map[string][]any, error) {
	found, err := find(db, source)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // It was deleted just now.
	}
	if err != nil {
		return nil, err
	}
	at := slices.IndexFunc(member, func(name string) bool { return slices.Contains(holders, name) }) + 1
	if member[at] == "[]" {
		at++
	}
	out := map[string][]any{}
	for _, element := range objects(found.Document, member[:at]) {
		named := collect(element, member[at:])
		for i, id := range named {
			if key := strings.ToLower(id); !slices.ContainsFunc(named[:i], func(other string) bool { return strings.EqualFold(other, id) }) {
				out[key] = append(out[key], map[string]any{"id": element["id"]})
			}
		}
	}
	return out, nil
}

// userOf derives the first element that uses a resource, usersOf all of them. A
// resource without users has no such member.
func userOf(holders ...string) Derive {
	return func(q *request, db querier, key string) (any, error) {
		list, err := q.users(db, key, holders)
		if err != nil || len(list) == 0 {
			return nil, err
		}
		return list[0], nil
	}
}

func usersOf(holders ...string) Derive {
	return func(q *request, db querier, key string) (any, error) {
		list, err := q.users(db, key, holders)
		if err != nil || len(list) == 0 {
			return nil, err
		}
		return list, nil
	}
}

// ownerOf derives the one resource of a type that refers to this one.
func ownerOf(resourceType string) Derive {
	return func(_ *request, db querier, key string) (any, error) {
		list, err := referrers(db, key, strings.ToLower(resourceType), "")
		if err != nil || len(list) == 0 {
			return nil, err
		}
		return map[string]any{"id": list[0]["id"]}, nil
	}
}

// throughReference lists the resources that refer to the addressed one with
// the reference of the binding, in the form that the operation returns.
func (q *request) throughReference() (int, any, error) {
	outer := &request{e: q.e, b: q.b.through.kinds[Get][0], r: q.r, subject: q.subject, group: q.group, now: q.now, names: q.names}
	db := q.e.store.db
	if _, err := outer.read(db); err != nil {
		return 0, nil, err
	}
	list, err := referrers(db, outer.key(), q.rt().key, "")
	if err != nil {
		return 0, nil, err
	}
	items := []any{}
	for _, document := range list {
		if !slices.ContainsFunc(collect(document, splitRef(q.b.binding.Through)), func(id string) bool { return strings.EqualFold(id, outer.key()) }) {
			continue
		}
		if document, err = q.observed(db, document); err != nil {
			return 0, nil, err
		}
		items = append(items, document)
	}
	return 200, projectValue(q.rt().provider.model, &Schema{Ref: q.b.op.Responses["200"]}, map[string]any{q.b.op.Pageable.ItemName: items}, 0), nil
}

// conditions compares the ETag of the stored document, nil if there is none,
// with the condition headers that the operation declares.
func (q *request) conditions(stored map[string]any) error {
	for _, p := range q.b.op.Parameters {
		if p.In != "header" {
			continue
		}
		value := q.r.Header.Get(p.Name)
		switch {
		case p.Name == "If-None-Match" && value == "*" && stored != nil:
			return fail(412, "PreconditionFailed", "The resource '%s' exists already and hence cannot be created again.", q.display())
		case p.Name == "If-Match" && value != "" && (stored == nil || value != "*" && value != text(stored, "etag")):
			return fail(412, "PreconditionFailed", "The condition in the If-Match header does not hold for '%s'.", q.display())
		}
	}
	return nil
}

// removable refuses to delete a child that exists as long as its parent, and
// a parent that children still hold.
func (q *request) removable(tx *sql.Tx) error {
	t := q.rt()
	if t.parent != nil {
		for _, first := range t.parent.spec.First {
			if first.Fixed && first.Type == t.spec.Name && strings.EqualFold(first.Name, q.names[len(q.names)-1]) {
				return fail(400, "BadRequest", "'%s' exists as long as its parent and cannot be deleted.", q.display())
			}
		}
	}
	for _, child := range t.children {
		if child.spec.Holds == "" {
			continue
		}
		count, err := children(tx, q.key(), child.key)
		if err != nil {
			return err
		}
		if count > 0 {
			return fail(409, child.spec.Holds, "Cannot delete '%s' while nested resources of type %s exist. Delete them first.", q.display(), child.full)
		}
	}
	return nil
}

// exclusive refuses a second user of a target that serves only one. stored is
// the parent of a target that is an element.
func (q *request) exclusive(tx *sql.Tx, ref Ref, id, key, stored string, repeated bool) error {
	if ref.Exclusive == "" {
		return nil
	}
	var source string
	err := tx.QueryRow("SELECT source FROM azure_arm_references WHERE target=? AND source<>? AND in_use<>'' LIMIT 1", key, q.key()).Scan(&source)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if stored != key {
		uses, err := q.elementUses(tx, stored)
		if err != nil {
			return err
		}
		if at := slices.IndexFunc(uses, func(use elementUse) bool { return use.key == key }); at >= 0 {
			source = uses[at].source
		}
	}
	if repeated {
		source = "another element of this resource"
	}
	if source != "" {
		return fail(400, ref.Exclusive, "'%s' is already in use by %s.", id, source)
	}
	return nil
}

// dedicated refuses a target that resources of two types would use although one
// of the types needs it for itself. A reference that does not block deletion,
// such as a subnet that a firewall rule allows, is not a use.
func (q *request) dedicated(tx *sql.Tx, ref Ref, id, key string) error {
	if ref.InUse == "" {
		return nil
	}
	result, err := tx.Query("SELECT s.id, s.type, r.path FROM azure_arm_references r JOIN azure_arm_resources s ON s.key=r.source WHERE r.target=? AND s.type<>? AND r.in_use<>'' ORDER BY s.seq", key, q.rt().key)
	if err != nil {
		return err
	}
	defer result.Close()
	for result.Next() {
		var source, kind, path string
		if err := result.Scan(&source, &kind, &path); err != nil {
			return err
		}
		code := ref.Dedicated
		if other := q.e.types[kind]; other != nil {
			for _, declared := range other.spec.Refs {
				if declared.Path == path && code == "" {
					code = declared.Dedicated
				}
			}
		}
		if code != "" {
			return fail(400, code, "'%s' cannot be used together with '%s', because one of them needs it for itself.", id, source)
		}
	}
	return result.Err()
}

// cascade deletes the resources outside a deleted tree whose reference to it
// does not outlive the target.
func (q *request) cascade(tx *sql.Tx, key, below string) error {
	result, err := tx.Query(`SELECT r.source, r.path, s.type FROM azure_arm_references r JOIN azure_arm_resources s ON s.key=r.source
 WHERE (r.target=? OR r.target LIKE ? ESCAPE '\') AND NOT (r.source=? OR r.source LIKE ? ESCAPE '\')`, key, below, key, below)
	if err != nil {
		return err
	}
	defer result.Close()
	doomed := map[string]bool{}
	for result.Next() {
		var source, path, kind string
		if err := result.Scan(&source, &path, &kind); err != nil {
			return err
		}
		referring := q.e.types[kind]
		if referring == nil {
			continue
		}
		for _, ref := range referring.spec.Refs {
			if ref.Cascade && ref.Path == path {
				doomed[source] = true
			}
		}
	}
	if err := errors.Join(result.Err(), result.Close()); err != nil {
		return err
	}
	for _, source := range sortedKeys(doomed) {
		if err := exactlyOne(tx.Exec("DELETE FROM azure_arm_resources WHERE key=?", source)); err != nil {
			return err
		}
	}
	return nil
}

// objects returns every object addressed by a Ref path with "[]".
func objects(value any, parts []string) []map[string]any {
	if len(parts) == 0 {
		if object, ok := value.(map[string]any); ok {
			return []map[string]any{object}
		}
		return nil
	}
	if parts[0] == "[]" {
		var out []map[string]any
		items, _ := value.([]any)
		for _, item := range items {
			out = append(out, objects(item, parts[1:])...)
		}
		return out
	}
	object, _ := value.(map[string]any)
	return objects(object[parts[0]], parts[1:])
}
