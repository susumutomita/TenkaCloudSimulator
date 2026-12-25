package firestore

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"math"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/budget"
	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

const (
	maxWrites     = 500 // of one request, a local bound
	maxTransforms = 500 // of one document in one request, a limit of Firestore
	documentIDs   = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
)

type documentMask struct {
	FieldPaths []string `json:"fieldPaths"`
}

type precondition struct {
	Exists     *bool      `json:"exists"`
	UpdateTime *rest.Time `json:"updateTime"`
}

type fieldTransform struct {
	FieldPath             string          `json:"fieldPath"`
	SetToServerValue      json.RawMessage `json:"setToServerValue"`
	Increment             *value          `json:"increment"`
	Maximum               *value          `json:"maximum"`
	Minimum               *value          `json:"minimum"`
	AppendMissingElements *arrayValue     `json:"appendMissingElements"`
	RemoveAllFromArray    *arrayValue     `json:"removeAllFromArray"`
}

type write struct {
	Update    *document `json:"update"`
	Delete    *string   `json:"delete"`
	Transform *struct {
		Document        string           `json:"document"`
		FieldTransforms []fieldTransform `json:"fieldTransforms"`
	} `json:"transform"`
	UpdateMask       *documentMask    `json:"updateMask"`
	UpdateTransforms []fieldTransform `json:"updateTransforms"`
	CurrentDocument  *precondition    `json:"currentDocument"`
}

type writeResult struct {
	UpdateTime       string            `json:"updateTime,omitempty"`
	TransformResults []json.RawMessage `json:"transformResults,omitempty"`
}

// change is a checked write.
type change struct {
	path    string
	kind    string     // update, delete or transform
	fields  fields     // of an update
	masked  bool       // whether an update changes only
	paths   [][]string // these fields
	steps   []step
	exists  *bool
	version *int64 // the update time that the document must have
}

type step struct {
	names   []string
	kind    string
	operand value
}

func (c *change) require(p *precondition) error {
	if p == nil {
		return nil
	}
	if p.Exists != nil && p.UpdateTime != nil {
		return rest.Invalid("currentDocument must hold either exists or updateTime.")
	}
	if c.exists = p.Exists; p.UpdateTime != nil {
		micros := p.UpdateTime.UnixMicro()
		if p.UpdateTime.Nanosecond()%1000 != 0 {
			return rest.Invalid("currentDocument.updateTime must be aligned to microseconds.")
		}
		c.version = &micros
	}
	return nil
}

func (c *change) limitTo(paths []string) error {
	c.masked = true
	for _, path := range paths {
		names, err := parseField(path)
		if err != nil {
			return rest.Invalid("updateMask: %s", err)
		}
		c.paths = append(c.paths, names)
	}
	return nil
}

func (e *Engine) check(database string, w write) (change, error) {
	c, name, transforms := change{}, "", w.UpdateTransforms
	switch {
	case w.Update != nil && w.Delete == nil && w.Transform == nil:
		c.kind, name, c.fields = "update", w.Update.Name, w.Update.Fields
		if w.UpdateMask != nil {
			if err := c.limitTo(w.UpdateMask.FieldPaths); err != nil {
				return c, err
			}
		}
	case w.Update == nil && w.Delete != nil && w.Transform == nil:
		c.kind, name = "delete", *w.Delete
	case w.Update == nil && w.Delete == nil && w.Transform != nil:
		c.kind, name, transforms = "transform", w.Transform.Document, w.Transform.FieldTransforms
		if len(transforms) == 0 {
			return c, rest.Invalid("transform.fieldTransforms must not be empty.")
		}
	default:
		return c, rest.Invalid("A write must have exactly one of update, delete and transform.")
	}
	if c.kind != "update" && (w.UpdateMask != nil || len(w.UpdateTransforms) > 0) {
		return c, rest.Invalid("updateMask and updateTransforms belong to a write with update.")
	}
	var err error
	if c.path, err = e.pathOf(database, c.kind, name); err != nil {
		return c, err
	}
	if len(transforms) > maxTransforms {
		return c, rest.Invalid("A document can have at most %d field transforms in a request.", maxTransforms)
	}
	for _, t := range transforms {
		s, err := t.step()
		if err != nil {
			return c, err
		}
		c.steps = append(c.steps, s)
	}
	return c, c.require(w.CurrentDocument)
}

func (t fieldTransform) step() (step, error) {
	names, err := parseField(t.FieldPath)
	if err != nil {
		return step{}, rest.Invalid("fieldTransforms: %s", err)
	}
	found := []step{}
	server, err := rest.Enum(t.SetToServerValue, "setToServerValue", []string{"SERVER_VALUE_UNSPECIFIED", "REQUEST_TIME"})
	if err != nil {
		return step{}, err
	}
	if server == "REQUEST_TIME" {
		found = append(found, step{names, server, value{}})
	}
	for kind, operand := range map[string]*value{"increment": t.Increment, "maximum": t.Maximum, "minimum": t.Minimum} {
		if operand == nil {
			continue
		}
		if operand.kind != integer && operand.kind != double {
			return step{}, rest.Invalid("%s must be an integer or a double.", kind)
		}
		found = append(found, step{names, kind, *operand})
	}
	for kind, operand := range map[string]*arrayValue{"append": t.AppendMissingElements, "remove": t.RemoveAllFromArray} {
		if operand != nil {
			found = append(found, step{names, kind, value{kind: array, list: *operand}})
		}
	}
	if len(found) != 1 {
		return step{}, rest.Invalid("A field transform must have exactly one operation besides its fieldPath.")
	}
	return found[0], nil
}

// draft is a document while a request changes it.
type draft struct {
	row    // as it will be stored
	stored row
	exists bool
	loaded bool // whether fields holds the fields of the document
	fields fields
	steps  int
}

func newDraft(r row) *draft { return &draft{stored: r, row: r, exists: r.updated != 0} }

// load reads the stored fields when a change keeps some of them.
func (d *draft) load(b *budget.Budget) (err error) {
	if d.loaded {
		return nil
	}
	if err = b.Spend(len(d.stored.fields)); err == nil {
		d.fields, err = decodeFields(d.stored.fields)
	}
	d.loaded = err == nil
	return err
}

// apply makes a change at the time now. It changes nothing if it refuses.
func (d *draft) apply(b *budget.Budget, name string, c change, now int64) ([]json.RawMessage, error) {
	switch {
	case c.exists != nil && *c.exists && !d.exists, c.version != nil && !d.exists:
		return nil, rest.NotFound("No document to update: %s", name)
	case c.exists != nil && !*c.exists && d.exists:
		return nil, rest.Exists("Document already exists: %s", name)
	case c.version != nil && *c.version != d.updated:
		return nil, rest.FailedPrecondition("The document %s was last updated at %s, not at the time in currentDocument.", name, stamped(d.updated))
	}
	if d.steps += len(c.steps); d.steps > maxTransforms {
		return nil, rest.Invalid("A document can have at most %d field transforms in a request.", maxTransforms)
	}
	if c.kind == "delete" {
		d.exists, d.loaded, d.fields, d.updated = false, true, fields{}, 0
		return nil, nil
	}
	if !d.exists {
		d.created, d.loaded, d.fields = now, true, fields{}
	}
	if c.kind == "update" && !c.masked {
		d.loaded, d.fields = true, c.fields
		if d.fields == nil {
			d.fields = fields{}
		}
	} else if err := d.load(b); err != nil {
		return nil, err
	}
	d.exists, d.updated = true, now
	for _, names := range c.paths {
		if v, given := c.fields.at(names); given {
			d.fields.set(names, v)
		} else {
			d.fields.remove(names)
		}
	}
	results := []json.RawMessage{}
	for _, s := range c.steps {
		result, err := d.transform(b, s, now)
		if err != nil {
			return nil, err
		}
		results = append(results, result.json(nil))
	}
	return results, nil
}

func (v value) numeric() bool { return v.kind == integer || v.kind == double }

func (v value) float() float64 {
	if v.kind == integer {
		return float64(v.n)
	}
	return v.f
}

// transform changes one field and returns its result for the reply.
func (d *draft) transform(b *budget.Budget, s step, now int64) (value, error) {
	old, found := d.fields.at(s.names)
	numeric, result := found && old.numeric(), s.operand
	switch s.kind {
	case "REQUEST_TIME":
		result = value{kind: timestamp, n: now / 1000 * 1000}
	case "increment":
		if numeric {
			result = add(old, s.operand)
		}
	case "maximum", "minimum":
		if numeric {
			order := bytes.Compare(s.operand.key(false), old.key(false))
			if s.kind == "minimum" {
				order = -order
			}
			if order <= 0 {
				result = old
			}
			if math.IsNaN(old.f) || math.IsNaN(s.operand.f) {
				result = value{kind: double, f: math.NaN()}
			}
		}
	default:
		if old.kind != array {
			old = value{kind: array}
		}
		seen, kept := map[string]bool{}, []value{}
		first, second := old.list, s.operand.list
		if s.kind == "remove" {
			first, second = second, first
		}
		for i, item := range append(first[:len(first):len(first)], second...) {
			key := string(item.key(false))
			if err := b.Spend(len(key) + 16); err != nil {
				return value{}, err
			}
			// To append, keep all that is there and each new element once. To
			// remove, keep what is there and not among the given elements.
			keep := i >= len(first) && !seen[key]
			if s.kind == "append" {
				keep = keep || i < len(first)
				seen[key] = true
			} else if i < len(first) {
				seen[key] = true
			}
			if keep {
				kept = append(kept, item)
			}
		}
		d.fields.set(s.names, value{kind: array, list: kept})
		return value{kind: null}, nil
	}
	d.fields.set(s.names, result)
	return result, nil
}

func add(a, b value) value {
	if a.kind == double || b.kind == double {
		return value{kind: double, f: a.float() + b.float()}
	}
	sum := a.n + b.n
	if a.n > 0 && b.n > 0 && sum < 0 {
		sum = math.MaxInt64
	} else if a.n < 0 && b.n < 0 && sum >= 0 {
		sum = math.MinInt64
	}
	return value{kind: integer, n: sum}
}

// finish turns the draft into the row to store and reports whether it differs
// from the stored one. A document that did not change keeps its update time.
func (d *draft) finish(b *budget.Budget, name string, now int64) (bool, error) {
	if !d.exists {
		d.row = row{path: d.path}
		return d.stored.updated != 0, nil
	}
	if !d.loaded { // no write reached it
		d.row = d.stored
		return false, nil
	}
	if d.fields.levels() > maxNesting {
		return false, rest.Invalid("The document %s has maps and arrays that are more than %d levels deep.", name, maxNesting)
	}
	if size := nameSize(d.path) + d.fields.size() + 32; size > maxDocumentSize {
		return false, rest.Invalid("The document %s has a size of %d bytes. The most is %d.", name, size, maxDocumentSize)
	}
	raw := d.fields.json(nil)
	if err := b.Spend(len(raw)); err != nil {
		return false, err
	}
	if len(raw) > maxStoredOne {
		return false, rest.Invalid("The JSON text of the document %s is longer than %d bytes, the most that the simulator stores.", name, maxStoredOne)
	}
	if d.stored.updated != 0 && d.created == d.stored.created && bytes.Equal(raw, d.stored.fields) {
		d.row = d.stored
		return false, nil
	}
	d.row = row{path: d.path, created: d.created, updated: now, fields: raw}
	return true, nil
}

// written is what became of the changes of a request.
type written struct {
	results  []writeResult
	failures []error // of each change, when they stand for themselves
	stamp    int64
	last     *draft // the document of the last change
}

// write makes changes, in their order. With alone each of them succeeds or
// fails by itself, otherwise all of them do.
func (e *Engine) write(q *rest.Request, database string, t *transaction, changes []change, alone bool) (*written, error) {
	release, err := e.writing.Take(q.Context)
	if err != nil {
		return nil, err
	}
	defer release()
	before, drafts, order := store{}, map[string]*draft{}, []*draft{}
	if err := e.inside(q.Context, database, func(s *store) error {
		if err := t.verify(s); err != nil {
			return err
		}
		for _, c := range changes {
			if drafts[c.path] != nil {
				continue
			}
			stored, err := s.find(c.path)
			if err != nil {
				return err
			}
			drafts[c.path] = newDraft(stored)
			order = append(order, drafts[c.path])
		}
		before = *s
		return nil
	}); err != nil {
		return nil, err
	}
	b, cancel := budget.New(q.Context)
	defer cancel()
	out := &written{stamp: max(q.Now.UnixMicro(), before.stamp+1), results: make([]writeResult, len(changes)), failures: make([]error, len(changes))}
	changed := []*draft{}
	finish := func(d *draft) error {
		differs, err := d.finish(b, e.documentName(database, d.path), out.stamp)
		if err == nil && differs {
			changed = append(changed, d)
		}
		return err
	}
	for i, c := range changes {
		out.last = drafts[c.path]
		results, err := out.last.apply(b, e.documentName(database, c.path), c, out.stamp)
		if err == nil && alone {
			err = finish(out.last) // no other change has this document
		}
		var refusal *rest.Error
		if err != nil && (!alone || b.Err() != nil || !errors.As(err, &refusal)) {
			return nil, err
		}
		if out.failures[i] = err; err == nil {
			out.results[i].TransformResults = results
		}
	}
	if !alone {
		for _, d := range order {
			if err := finish(d); err != nil {
				return nil, err
			}
		}
	}
	for i, c := range changes {
		if c.kind != "delete" && out.failures[i] == nil {
			out.results[i].UpdateTime = stamped(drafts[c.path].row.updated)
			if drafts[c.path].row.updated == 0 { // deleted by a later write of the request
				out.results[i].UpdateTime = stamped(out.stamp)
			}
		}
	}
	if len(changed) == 0 {
		return out, nil
	}
	return out, e.inside(q.Context, database, func(s *store) error {
		// Only a new database under the same name can differ: this request holds the turn to write.
		if s.uid != before.uid || s.stamp != before.stamp {
			return aborted("The database was replaced during the request.")
		}
		return s.save(changed, out.stamp)
	})
}

// checkAll checks the writes of a request.
func (e *Engine) checkAll(database string, writes []write) ([]change, error) {
	if len(writes) > maxWrites {
		return nil, rest.Invalid("A request can have at most %d writes in the simulator.", maxWrites)
	}
	changes := []change{}
	for _, w := range writes {
		c, err := e.check(database, w)
		if err != nil {
			return nil, err
		}
		changes = append(changes, c)
	}
	return changes, nil
}

func (e *Engine) commit(q *rest.Request) (any, error) {
	var body struct {
		Writes      []write    `json:"writes"`
		Transaction rest.Bytes `json:"transaction"`
	}
	if err := q.Decode("CommitRequest", unread, &body); err != nil {
		return nil, err
	}
	changes, err := e.checkAll(q.IDs[0], body.Writes)
	if err != nil {
		return nil, err
	}
	var t *transaction
	if len(body.Transaction) > 0 {
		// A transaction ends with its commit, whatever comes of it.
		if t, err = e.end(q, body.Transaction); err != nil {
			return nil, err
		}
		if t.readOnly && len(changes) > 0 {
			return nil, rest.Invalid("Cannot modify documents in a read-only transaction.")
		}
		if t.readOnly {
			t = nil // its reads were the same at the last of them, and it ends there
		} else {
			t.Lock()
			defer t.Unlock()
		}
	}
	out, err := e.write(q, q.IDs[0], t, changes, false)
	if err != nil {
		return nil, err
	}
	return struct {
		WriteResults []writeResult `json:"writeResults,omitempty"`
		CommitTime   string        `json:"commitTime"`
	}{out.results, stamped(out.stamp)}, nil
}

// statusNumbers are the numbers in google.rpc.Code of the refusals of a write.
var statusNumbers = map[string]int{"INVALID_ARGUMENT": 3, "NOT_FOUND": 5, "ALREADY_EXISTS": 6, "FAILED_PRECONDITION": 9}

func (e *Engine) batchWrite(q *rest.Request) (any, error) {
	var body struct {
		Writes []write `json:"writes"`
	}
	if err := q.Decode("BatchWriteRequest", unread, &body); err != nil {
		return nil, err
	}
	changes, err := e.checkAll(q.IDs[0], body.Writes)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, c := range changes {
		if seen[c.path] {
			return nil, rest.Invalid("batchWrite takes at most one write for each document. Use commit for more: %s", e.documentName(q.IDs[0], c.path))
		}
		seen[c.path] = true
	}
	out, err := e.write(q, q.IDs[0], nil, changes, true)
	if err != nil {
		return nil, err
	}
	statuses := make([]struct {
		Code    int    `json:"code,omitempty"`
		Message string `json:"message,omitempty"`
	}, len(changes))
	for i, failure := range out.failures {
		var refusal *rest.Error
		if errors.As(failure, &refusal) {
			statuses[i].Code, statuses[i].Message = statusNumbers[refusal.Status], refusal.Message
		}
	}
	return map[string]any{"writeResults": out.results, "status": statuses}, nil
}

// one makes the single change of a method that writes one document.
func (e *Engine) one(q *rest.Request, c change) (any, error) {
	wanted, err := queryMask(q, maskQuery)
	if err != nil {
		return nil, err
	}
	var m mask
	if wanted != nil {
		if m, err = newMask(wanted); err != nil {
			return nil, rest.Invalid("mask: %s", err)
		}
	}
	out, err := e.write(q, q.IDs[0], nil, []change{c}, false)
	if err != nil {
		return nil, err
	}
	return e.reply(q.IDs[0], out.last.row, m)
}

func (e *Engine) create(q *rest.Request) (any, error) {
	var body document
	if err := q.Decode("Document", unread, &body); err != nil {
		return nil, err
	}
	if body.Name != "" {
		return nil, rest.Invalid("name must be empty. The parent is in the path and the ID in documentId.")
	}
	id := q.Query.Get("documentId")
	if id == "" {
		id = newDocumentID()
	}
	path, ok := parsePath(q.IDs[1] + "/" + id)
	if !ok || strings.Contains(id, "/") {
		return nil, rest.Invalid("documentId must have 1 to %d bytes without a slash, and be none of \".\", \"..\" and __.*__.", maxID)
	}
	absent := false
	return e.one(q, change{path: path, kind: "update", fields: body.Fields, exists: &absent})
}

// newDocumentID returns an ID of the form that Firestore generates.
func newDocumentID() string {
	random := make([]byte, 20)
	_, _ = rand.Read(random)
	for i, b := range random {
		random[i] = documentIDs[int(b)%len(documentIDs)]
	}
	return string(random)
}

func (e *Engine) patch(q *rest.Request) (any, error) {
	var body document
	if err := q.Decode("Document", unread, &body); err != nil {
		return nil, err
	}
	path, _ := parsePath(q.IDs[1]) // checked by validID
	if body.Name != "" && body.Name != e.documentName(q.IDs[0], path) {
		return nil, rest.Invalid("name must be the one in the path, or absent.")
	}
	c := change{path: path, kind: "update", fields: body.Fields}
	if err := c.requireQuery(q); err != nil {
		return nil, err
	}
	paths, err := queryMask(q, updateMaskQuery)
	if err != nil {
		return nil, err
	}
	if paths != nil {
		if err := c.limitTo(paths); err != nil {
			return nil, err
		}
	}
	return e.one(q, c)
}

func (e *Engine) delete(q *rest.Request) (any, error) {
	path, _ := parsePath(q.IDs[1]) // checked by validID
	c := change{path: path, kind: "delete"}
	if err := c.requireQuery(q); err != nil {
		return nil, err
	}
	_, err := e.write(q, q.IDs[0], nil, []change{c}, false)
	return struct{}{}, err
}

// requireQuery reads the precondition in the query of a method.
func (c *change) requireQuery(q *rest.Request) error {
	p := precondition{}
	if text := q.Query.Get(existsQuery); text != "" {
		exists, err := queryBool(q, existsQuery)
		if err != nil {
			return err
		}
		p.Exists = &exists
	}
	if text := q.Query.Get(timeQuery); text != "" {
		at, err := parseTime(text)
		if err != nil {
			return rest.Invalid("%s must be an RFC 3339 text.", timeQuery)
		}
		p.UpdateTime = &rest.Time{Time: at}
	}
	return c.require(&p)
}

func queryBool(q *rest.Request, parameter string) (bool, error) {
	switch q.Query.Get(parameter) {
	case "true":
		return true, nil
	case "", "false":
		return false, nil
	}
	return false, rest.Invalid("%s must be true or false.", parameter)
}
