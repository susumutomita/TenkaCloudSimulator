package arm

import (
	"errors"
	"strings"
)

// Named elements that a resource holds in arrays, such as the probes and rules
// of a load balancer. They have resource IDs, refer to one another, and some
// have operations of their own.

// maxElements bounds each array of named elements of a resource.
const maxElements = 50

// element serves an operation of a type that is Within its parent.
func (q *request) element() (int, any, error) {
	parents := len(q.chain()) - 1
	outer := &request{e: q.e, b: q.rt().parent.kinds[Put][0], r: q.r, subject: q.subject, group: q.group, now: q.now, names: q.names[:parents]}
	kind := q.b.binding.Kind
	if kind == Put || kind == Delete {
		return q.writeElement(outer)
	}
	if err := q.scopeExists(q.e.store.db, parents); err != nil {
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
	if at := q.position(items); at >= 0 {
		return 200, items[at], nil
	}
	return 0, nil, q.notFound()
}

func (q *request) elements(document map[string]any) []any {
	value, _ := lookup(document, q.rt().spec.Within)
	items, _ := value.([]any)
	return append([]any{}, items...)
}

// position finds the addressed element, -1 if there is none.
func (q *request) position(items []any) int {
	for i, item := range items {
		if element, _ := item.(map[string]any); strings.EqualFold(text(element, "name"), q.names[len(q.names)-1]) {
			return i
		}
	}
	return -1
}

// writeElement replaces, adds or removes one element and writes the parent
// with it, so that every rule of the parent applies.
func (q *request) writeElement(outer *request) (int, any, error) {
	if q.b.binding.Kind == Put {
		if err := q.identityFields(q.body); err != nil {
			return 0, nil, err
		}
	}
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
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
	at := q.position(items)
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
		return 200, nil, tx.Commit()
	}
	items = q.elements(out)
	return status, items[q.position(items)], tx.Commit()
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
