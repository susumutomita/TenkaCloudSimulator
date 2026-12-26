package arm

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// Data ties the resources of a type to the tables of a data plane. The
// functions run in the transaction of the catalog, so that a resource and its
// data appear and disappear together. The errors of the data plane reach the
// client if they have a Refusal method.
type Data struct {
	Create func(tx *sql.Tx, name string) error
	Delete func(tx *sql.Tx, name string) error
	Taken  func(tx *sql.Tx, name string) (bool, error)
	// Endpoints maps members of the response to paths of the simulator, to
	// which the name of the resource is added.
	Endpoints map[string]string
}

// Rows are resources that a data plane keeps in its own tables, so that the
// catalog and the data plane show the same ones. A document has the members
// "name" and "properties". The parent is the outermost resource.
type Rows struct {
	Get    func(tx *sql.Tx, parent, name string) (map[string]any, error) // nil if there is none
	Put    func(tx *sql.Tx, parent, name string, properties map[string]any) error
	Delete func(tx *sql.Tx, parent, name string) error
	List   func(tx *sql.Tx, parent, prefix, after string, limit int) ([]map[string]any, error)
}

// Attach supplies the data of a type with DataPlane, and Keep its rows.
// Without them the operations of the type are not implemented.
func (e *Engine) Attach(resourceType string, data Data) {
	e.types[strings.ToLower(resourceType)].data = &data
}
func (e *Engine) Keep(resourceType string, rows Rows) {
	e.types[strings.ToLower(resourceType)].rows = &rows
}

// refusal turns an error of a data plane into an ARM error.
func refusal(err error) error {
	var refused interface {
		error
		Refusal() (int, string, string)
	}
	if errors.As(err, &refused) {
		status, code, message := refused.Refusal()
		return fail(status, code, "%s", message)
	}
	return err
}

func (q *request) unattached() error {
	return fail(501, "NotImplemented", "The simulator runs without the data plane of %s.", q.rt().full)
}

// release deletes the data of every resource at or below a deleted key.
func (q *request) release(tx *sql.Tx, key, below string) error {
	for _, kind := range sortedKeys(q.e.types) {
		t := q.e.types[kind]
		if t.data == nil {
			continue
		}
		list, err := rows(tx, `type=? AND (key=? OR key LIKE ? ESCAPE '\') ORDER BY seq`, kind, key, below)
		if err != nil {
			return err
		}
		for _, r := range list {
			if err := t.data.Delete(tx, strings.ToLower(text(r.Document, "name"))); err != nil {
				return refusal(err)
			}
		}
	}
	return nil
}

// endpoints adds the addresses of the data plane to a response.
func (q *request) endpoints(document map[string]any) {
	if q.rt().data == nil {
		return
	}
	for member, path := range q.rt().data.Endpoints {
		assign(document, member, q.origin()+path+text(document, "name")+"/")
	}
}

// origin is the address by which the client reached the simulator.
func (q *request) origin() string {
	if q.r.TLS != nil {
		return "https://" + q.r.Host
	}
	return "http://" + q.r.Host
}

// available answers whether a name can be used for a new resource.
func (q *request) available() (int, any, error) {
	name, _ := q.body["name"].(string)
	t := q.rt()
	if !t.spec.NamePattern.MatchString(name) {
		return 200, map[string]any{"nameAvailable": false, "reason": "AccountNameInvalid", "message": "The name is not valid for " + t.full + "."}, nil
	}
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	taken, err := t.data.Taken(tx, name)
	if err != nil {
		return 0, nil, refusal(err)
	}
	if taken {
		return 200, map[string]any{"nameAvailable": false, "reason": "AlreadyExists", "message": "The name '" + name + "' is already taken."}, nil
	}
	return 200, map[string]any{"nameAvailable": true}, nil
}

// kept serves an operation on resources that a data plane keeps.
func (q *request) kept() (int, any, error) {
	kind, own := q.b.binding.Kind, q.rt().rows
	if own == nil {
		return 0, nil, q.unattached()
	}
	tx, err := q.e.store.db.Begin()
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback()
	parents := len(q.chain()) - 1
	if err := q.scopeExists(tx, parents); err != nil {
		return 0, nil, err
	}
	above, err := find(tx, q.parentKey())
	if err != nil {
		return 0, nil, err
	}
	scope := text(above.Document, "id") + "/" + lastSegment(q.rt().spec.Name) + "/"
	outermost := strings.ToLower(q.names[0])
	if kind == List {
		return q.keptList(tx, outermost, scope)
	}
	name := q.names[parents]
	stored, err := own.Get(tx, outermost, name)
	if err != nil {
		return 0, nil, refusal(err)
	}
	status := 200
	switch {
	case kind == Delete:
		if stored != nil {
			if err := own.Delete(tx, outermost, name); err != nil {
				return 0, nil, refusal(err)
			}
		}
		if _, ok := q.b.op.Responses["200"]; !ok || stored == nil {
			status = 204
		}
		return status, nil, tx.Commit()
	case stored == nil && kind != Put:
		return 0, nil, q.notFound()
	case kind == Put || kind == Patch:
		if err := errors.Join(q.admitted(q.body), q.identityFields(q.body)); err != nil {
			return 0, nil, err
		}
		if err := q.rt().spec.Check(&Change{Document: q.body, Name: name}); err != nil {
			return 0, nil, err
		}
		if _, ok := q.b.op.Responses["201"]; ok && stored == nil {
			status = 201
		}
		properties, _ := q.body["properties"].(map[string]any)
		if err := own.Put(tx, outermost, name, properties); err != nil {
			return 0, nil, refusal(err)
		}
		if stored, err = own.Get(tx, outermost, name); err != nil {
			return 0, nil, refusal(err)
		}
	}
	return status, q.shown(stored, scope, &Schema{Ref: q.rt().response}), tx.Commit()
}

// shown completes a document of a data plane as the definition declares.
func (q *request) shown(document map[string]any, scope string, definition *Schema) any {
	document["id"], document["type"] = scope+text(document, "name"), q.rt().full
	return projectValue(q.rt().provider.model, definition, document, 0)
}

const (
	pageSizeParameter = "$maxpagesize"
	prefixParameter   = "$filter"
)

func (q *request) keptList(tx *sql.Tx, outermost, scope string) (int, any, error) {
	size := defaultPageSize
	if written, ok := q.params[pageSizeParameter].(string); ok {
		n, err := strconv.Atoi(written)
		if err != nil || n < 1 {
			return 0, nil, fail(400, "InvalidQueryParameterValue", "Query parameter '%s' must be a positive number.", pageSizeParameter)
		}
		size = min(n, maxPageSize)
	}
	prefix, _ := q.params[prefixParameter].(string)
	within, after := scope+"?"+prefix, ""
	if q.token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(q.token)
		var token keptToken
		if err != nil || json.Unmarshal(raw, &token) != nil || token.Scope != within || token.After == "" {
			return 0, nil, fail(400, "InvalidSkipToken", "The $skiptoken is invalid for this list operation.")
		}
		after = token.After
	}
	list, err := q.rt().rows.List(tx, outermost, prefix, after, size+1)
	if err != nil {
		return 0, nil, refusal(err)
	}
	out := map[string]any{}
	pageable := q.b.op.Pageable
	if len(list) > size {
		list = list[:size]
		data, _ := json.Marshal(keptToken{within, text(list[size-1], "name")})
		out[pageable.NextLinkName] = q.nextLink(base64.RawURLEncoding.EncodeToString(data))
	}
	m := q.rt().provider.model
	element := m.resolve(m.merged(m.Definitions[q.b.op.Responses["200"]]).properties[pageable.ItemName]).Items
	items := make([]any, len(list))
	for i, document := range list {
		items[i] = q.shown(document, scope, element)
	}
	out[pageable.ItemName] = items
	return 200, out, nil
}

type keptToken struct {
	Scope string `json:"s"`
	After string `json:"a"`
}
