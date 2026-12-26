package arm

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// Named elements that a resource holds in arrays, such as the probes and rules
// of a load balancer. They have resource IDs, refer to one another, and some
// have operations of their own.

// maxElements bounds each array of named elements of a resource.
const maxElements = 50

// element serves an operation of a type that is Within its parent.
func (q *request) element() (int, any, error) {
	outer, kind := q.outer(), q.b.binding.Kind
	if kind == Put || kind == Delete {
		return q.commit(q.writeElement)
	}
	if err := q.scopeExists(q.e.store.db, len(outer.names)); err != nil {
		return 0, nil, err
	}
	stored, err := outer.read(q.e.store.db)
	if err != nil {
		return 0, nil, err
	}
	items := q.elements(stored.Document)
	if kind == List {
		return 200, map[string]any{q.b.op.Pageable.ItemName: items}, nil
	}
	if at := q.elementAt(items); at >= 0 {
		return 200, items[at], nil
	}
	return 0, nil, q.notFound()
}

// outer is the request for the resource that holds the addressed element.
func (q *request) outer() *request {
	return &request{e: q.e, b: q.rt().parent.kinds[Put][0], r: q.r, subject: q.subject, group: q.group, now: q.now, rehearsal: q.rehearsal, names: q.names[:len(q.chain())-1]}
}

// holder returns the key of the stored resource that a key names: the resource
// itself, or the parent of an element. It is "" if there is no such thing.
func (q *request) holder(tx *sql.Tx, key, kind string) (string, error) {
	t := q.e.types[kind]
	if t == nil {
		return "", nil
	}
	stored := key
	if t.spec.Within != "" {
		stored = key[:strings.LastIndex(key, "/"+strings.ToLower(lastSegment(t.spec.Name))+"/")]
	}
	r, err := find(tx, stored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if t.spec.Within != "" && !t.holds(r.Document, key) {
		return "", nil
	}
	return stored, nil
}

// holds reports whether the document of the parent has the element with a key.
func (t *boundType) holds(document map[string]any, key string) bool {
	return slices.ContainsFunc(objects(document, splitRef(t.spec.Within+"[]")), func(element map[string]any) bool {
		return strings.EqualFold(text(element, "id"), key)
	})
}

// elementUse is a reference of another resource to an element.
type elementUse struct{ key, source, inUse string }

// elementUses lists the references to the elements of a resource. The store
// has a reference to the resource; its source names the element.
func (q *request) elementUses(tx *sql.Tx, owner string) ([]elementUse, error) {
	result, err := tx.Query("SELECT s.key, s.document, r.path, r.in_use FROM azure_arm_references r JOIN azure_arm_resources s ON s.key=r.source WHERE r.target=? AND s.key<>? AND r.in_use<>'' ORDER BY s.seq, r.path", owner, q.key())
	if err != nil {
		return nil, err
	}
	defer result.Close()
	var out []elementUse
	for result.Next() {
		var source, written, path, inUse string
		if err := result.Scan(&source, &written, &path, &inUse); err != nil {
			return nil, err
		}
		var document map[string]any
		if err := json.Unmarshal([]byte(written), &document); err != nil {
			return nil, err
		}
		for _, id := range collect(document, splitRef(path)) {
			if key, _, _ := q.parseID(id); strings.HasPrefix(key, owner+"/") {
				out = append(out, elementUse{key, source, inUse})
			}
		}
	}
	return out, result.Err()
}

// elementsKept refuses to take away an element that another resource needs.
func (q *request) elementsKept(tx *sql.Tx, document map[string]any) error {
	if !slices.ContainsFunc(q.rt().children, func(t *boundType) bool { return t.spec.Within != "" }) {
		return nil
	}
	uses, err := q.elementUses(tx, q.key())
	if err != nil {
		return err
	}
	for _, use := range uses {
		_, kind, _ := q.parseID(use.key)
		if t := q.e.types[kind]; t != nil && t.spec.Within != "" && !t.holds(document, use.key) {
			return fail(409, use.inUse, "'%s' cannot be taken away because '%s' refers to it.", use.key, use.source)
		}
	}
	return nil
}

func (q *request) elements(document map[string]any) []any {
	value, _ := lookup(document, q.rt().spec.Within)
	items, _ := value.([]any)
	return append([]any{}, items...)
}

// elementAt finds the addressed element, -1 if there is none.
func (q *request) elementAt(items []any) int {
	for i, item := range items {
		if element, _ := item.(map[string]any); strings.EqualFold(text(element, "name"), q.names[len(q.names)-1]) {
			return i
		}
	}
	return -1
}

// writeElement replaces, adds or removes one element and writes the parent
// with it, so that every rule of the parent applies.
func (q *request) writeElement(tx *sql.Tx) (int, any, error) {
	outer := q.outer()
	if q.b.binding.Kind == Put {
		if err := q.identityFields(q.body); err != nil {
			return 0, nil, err
		}
	}
	if err := q.scopeExists(tx, len(outer.names)); err != nil {
		return 0, nil, err
	}
	stored, err := outer.read(tx)
	if err != nil {
		return 0, nil, err
	}
	// A second copy, so that the previous document stays as it is.
	next, err := outer.read(tx)
	if err != nil {
		return 0, nil, err
	}
	items := q.elements(next.Document)
	at := q.elementAt(items)
	status := 200
	switch {
	case q.b.binding.Kind == Delete && at < 0:
		return 204, nil, nil
	case q.b.binding.Kind == Delete:
		items = append(items[:at], items[at+1:]...)
	case at < 0:
		q.body["name"] = q.names[len(q.names)-1]
		items = append(items, q.body)
		if _, ok := q.b.op.Responses["201"]; ok {
			status = 201
		}
	default:
		q.body["name"] = items[at].(map[string]any)["name"]
		items[at] = q.body
	}
	assign(next.Document, q.rt().spec.Within, items)
	if err := outer.admitted(next.Document); err != nil {
		return 0, nil, err
	}
	_, out, err := outer.write(tx, next.Document, stored.Document, stored)
	var refused *armError
	if q.b.binding.Kind == Delete && errors.As(err, &refused) && refused.code == "InvalidResourceReference" {
		// Taking an element away can only break the references to it.
		return 0, nil, fail(409, "InUseSubResourceCannotBeDeleted", "'%s' cannot be deleted because another part of the resource refers to it.", q.display())
	}
	if err != nil {
		return 0, nil, err
	}
	if q.b.binding.Kind == Delete {
		return 200, nil, nil
	}
	items = q.elements(out)
	return status, items[q.elementAt(items)], nil
}

// parts collects the named elements of one document while Check runs.
type parts struct {
	c    *Change
	byID map[string]map[string]any // lower-case ID to element
}

func (c *Change) parts() *parts { return &parts{c, map[string]map[string]any{}} }

// add names the elements of an array of the properties: each has a unique
// valid name, and gets its ID, ETag and state. The members in users are lists
// of the elements that refer to it, which link fills in again.
func (p *parts) add(member string, users ...string) ([]map[string]any, error) {
	return p.below(p.c.Document, member, member, users...)
}

// below names the elements of an array in the properties of the document or of
// one of its elements. segment is the name of the collection in their IDs.
func (p *parts) below(owner map[string]any, member, segment string, users ...string) ([]map[string]any, error) {
	list := objects(owner, []string{"properties", member, "[]"})
	if len(list) > maxElements {
		return nil, fail(409, "QuotaExceeded", "The simulator allows at most %d elements in '%s'.", maxElements, member)
	}
	for _, item := range list {
		if err := p.named(owner, item, segment); err != nil {
			return nil, err
		}
		for _, user := range users {
			delete(item["properties"].(map[string]any), user)
		}
	}
	return list, nil
}

// named gives one element its ID, ETag and state.
func (p *parts) named(owner, item map[string]any, segment string) error {
	name := text(item, "name")
	if len(name) > 80 || !networkName.MatchString(name) {
		return fail(400, "InvalidRequestFormat", "Each element of '%s' needs a valid name of at most 80 characters.", segment)
	}
	id := owner["id"].(string) + "/" + segment + "/" + name
	if p.byID[strings.ToLower(id)] != nil {
		return fail(400, "InvalidRequestFormat", "The name '%s' is used twice in '%s'.", name, segment)
	}
	p.byID[strings.ToLower(id)] = item
	item["id"], item["etag"], item["type"] = id, p.c.Document["etag"], text(owner, "type")+"/"+segment
	properties, _ := item["properties"].(map[string]any)
	if properties == nil {
		properties = map[string]any{}
		item["properties"] = properties
	}
	properties["provisioningState"] = "Succeeded"
	return nil
}

// target returns the element of a collection that a member of the properties
// of another element refers to, nil if the member is absent.
func (p *parts) target(holder map[string]any, member, collection string) (map[string]any, error) {
	value, ok := lookup(holder, "properties."+member)
	if !ok {
		return nil, nil
	}
	return p.resolve(value, member, collection)
}

// targets resolves a member that is a list of references.
func (p *parts) targets(holder map[string]any, member, collection string) ([]map[string]any, error) {
	value, _ := lookup(holder, "properties."+member)
	items, _ := value.([]any)
	var out []map[string]any
	for _, item := range items {
		found, err := p.resolve(item, member, collection)
		if err != nil {
			return nil, err
		}
		out = append(out, found)
	}
	return out, nil
}

func (p *parts) resolve(value any, member, collection string) (map[string]any, error) {
	reference, _ := value.(map[string]any)
	id := text(reference, "id")
	found := p.byID[strings.ToLower(id)]
	if found == nil || !strings.EqualFold(id, p.c.Document["id"].(string)+"/"+collection+"/"+text(found, "name")) {
		return nil, fail(400, "InvalidResourceReference", "Member '%s' refers to '%s', which is not one of the %s of this resource.", member, id, collection)
	}
	reference["id"] = found["id"]
	return found, nil
}

// link records in the target that an element refers to it.
func link(target map[string]any, users string, from map[string]any) {
	if target == nil {
		return
	}
	properties := target["properties"].(map[string]any)
	list, _ := properties[users].([]any)
	properties[users] = append(list, map[string]any{"id": from["id"]})
}
