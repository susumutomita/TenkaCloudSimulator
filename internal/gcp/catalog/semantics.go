package catalog

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

var resourceID = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

type request struct {
	ctx      context.Context
	e        *Engine
	b        *binding
	bound    *Binding
	method   *Method
	subject  string
	w        http.ResponseWriter
	path     string
	project  string
	location string
	params   map[string]any
	body     map[string]any
	// scopePath is global, regions/{region} or zones/{zone} for the
	// "zonal" scope; zone marks a zones/{zone} path.
	scopePath string
	zone      bool
	// targetName is the resource a create, patch, set or delete acts on.
	targetName string
}

func (q *request) collection() *Collection { return q.b.api.collection(q.bound.Collection) }

func (q *request) permission() string {
	verbs := map[Kind]string{Create: "create", Get: "get", List: "list", Patch: "update", Replace: "update", Delete: "delete", OperationGet: "get", OperationList: "list"}
	if q.bound.Permission != "" {
		return q.bound.Permission
	}
	if q.bound.Kind == OperationGet || q.bound.Kind == OperationList {
		// The operations resource names the permission, such as
		// "operations" (AIP) or "zoneOperations" (Compute Engine).
		parts := strings.Split(q.method.ID, ".")
		return q.b.model.Name + "." + parts[len(parts)-2] + "." + verbs[q.bound.Kind]
	}
	if q.bound.Kind == Set {
		return q.collection().Permission + "." + q.verb()
	}
	return q.collection().Permission + "." + verbs[q.bound.Kind]
}

func (q *request) now() time.Time { return q.e.cfg.Now().UTC().Truncate(time.Millisecond) }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func uuid() string {
	h := randomHex(16)
	return h[:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

func (q *request) execute() (any, error) {
	q.path = q.e.normalize(q.path)
	if q.bound.Read != nil {
		return q.bound.Read(q)
	}
	switch q.bound.Kind {
	case Create:
		return q.mutate(q.create)
	case Patch, Replace:
		return q.mutate(q.patch)
	case Delete:
		return q.mutate(q.remove)
	case Set:
		return q.mutate(q.set)
	case Get:
		r, err := q.target(q.e.store.db)
		if err != nil {
			return nil, err
		}
		return r.Document, q.derive([]row{r})
	case List:
		return q.list()
	case OperationGet:
		return q.operation()
	}
	return q.operations()
}

// normalize names the configured project by ID rather than number.
func (e *Engine) normalize(name string) string {
	if strings.HasPrefix(name, "projects/"+e.cfg.ProjectNumber+"/") {
		return "projects/" + e.cfg.Project + strings.TrimPrefix(name, "projects/"+e.cfg.ProjectNumber)
	}
	return name
}

func (q *request) find(db querier, name string) (row, error) {
	r, err := findName(db, q.b.model.Name, name)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &status{"NOT_FOUND", fmt.Sprintf("Resource '%s' was not found.", name)}
	}
	return r, err
}

// target finds the resource the request path names in the bound collection.
func (q *request) target(db querier) (row, error) {
	r, err := q.find(db, q.path)
	if err == nil && r.Collection != q.bound.Collection {
		return row{}, &status{"NOT_FOUND", fmt.Sprintf("Resource '%s' was not found.", q.path)}
	}
	q.targetName = r.Name
	return r, err
}

// parentName validates the parent of a collection path and that it exists.
func (q *request) parentName(db querier, parent string) error {
	c := q.collection()
	if c.Implicit != "" {
		segments := strings.Split(parent, "/")
		n := len(segments)
		pattern := resourceID
		if c.ImplicitPattern != nil {
			pattern = c.ImplicitPattern
		}
		if n < 4 || segments[n-2] != c.Implicit || !pattern.MatchString(segments[n-1]) {
			return invalid("Parent %q is not a valid %s parent.", parent, c.ID)
		}
		parent = strings.Join(segments[:n-2], "/")
	}
	if c.Parent == "" {
		if root := q.root(); parent != root {
			return invalid("Parent %q is not a valid %s parent.", parent, c.ID)
		}
		return nil
	}
	p, err := q.find(db, parent)
	if err != nil {
		return err
	}
	if p.Collection != c.Parent {
		return &status{"NOT_FOUND", fmt.Sprintf("Parent '%s' is not a %s resource.", parent, c.Parent)}
	}
	return nil
}

func (q *request) required(schema string) error {
	relaxed := map[string]bool{}
	for _, field := range q.collection().Relax {
		relaxed[field] = true
	}
	s := q.b.model.Schemas[schema]
	keys := make([]string, 0, len(s.Properties))
	for key := range s.Properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		p := s.Properties[key]
		if q.b.requiredFor(p, q.method.ID) && !p.ReadOnly && key != "name" && !relaxed[key] {
			if _, ok := q.body[key]; !ok {
				return invalid("Field '%s' is required.", key)
			}
		}
	}
	for _, need := range q.collection().Needs {
		if !slices.ContainsFunc(strings.Split(need, "|"), func(field string) bool { return q.body[field] != nil }) {
			return invalid("Field '%s' is required.", strings.ReplaceAll(need, "|", "' or '"))
		}
	}
	return nil
}

func (q *request) generated(value any, name, id, parent string) any {
	text, ok := value.(string)
	if !ok || !strings.HasPrefix(text, "$") {
		return value
	}
	switch text {
	case "$name":
		return name
	case "$now":
		return q.now().Format(time.RFC3339Nano)
	case "$uid":
		return uuid()
	case "$etag":
		return randomHex(8)
	case "$fingerprint":
		return fingerprint()
	case "$id":
		return id
	case "$project":
		return q.e.cfg.Project
	case "$location":
		return q.location
	case "$parent":
		return parent
	}
	return nil
}

// A mutation, its operation and its retry receipt share one transaction. Look
// up the receipt before reading the target: a successful delete removes it.
func (q *request) mutate(apply func(*sql.Tx) (any, error)) (any, error) {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	requestID, _ := q.params["requestId"].(string)
	if requestID == "" || q.params["validateOnly"] == true {
		out, err := apply(tx)
		if err != nil {
			return nil, err
		}
		return out, tx.Commit()
	}
	sum := sha256.Sum256([]byte(fmt.Sprint(q.path, q.params, mustJSON(q.body))))
	fingerprint := hex.EncodeToString(sum[:])
	var previous, stored string
	err = tx.QueryRow("SELECT fingerprint, response FROM gcp_catalog_requests WHERE api=? AND method=? AND request_id=? AND created>?",
		q.b.model.Name, q.method.ID, requestID, q.now().Unix()-requestIDLifetime).Scan(&previous, &stored)
	if err == nil {
		if previous != fingerprint {
			return nil, invalid("requestId %q was already used with a different request.", requestID)
		}
		var out any
		if err := json.Unmarshal([]byte(stored), &out); err != nil {
			return nil, err
		}
		// An operation that waited then may have ended since.
		if op, _ := out.(map[string]any); op["done"] == false {
			err := tx.QueryRow("SELECT document FROM gcp_catalog_operations WHERE name=?", op["name"]).Scan(&stored)
			if errors.Is(err, sql.ErrNoRows) {
				// Only an ended operation leaves the log, and one that waited ends with its resource.
				op["done"], op["error"] = true, map[string]any{"code": codeAborted, "message": withdrawn}
				op["metadata"].(map[string]any)["statusMessage"] = withdrawn
				return out, nil
			}
			if err != nil {
				return nil, err
			}
			clear(op)
			if err := json.Unmarshal([]byte(stored), &op); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	out, err := apply(tx)
	if err != nil {
		return nil, err
	}
	if _, err = tx.Exec("INSERT OR REPLACE INTO gcp_catalog_requests VALUES(?,?,?,?,?,?)", q.b.model.Name, requestID, q.method.ID, fingerprint, mustJSON(out), q.now().Unix()); err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

// respond wraps a result in a long-running operation when the official method
// returns one. It is completed unless the collection awaits something.
func (q *request) respond(result map[string]any, typeName string, tx *sql.Tx) (any, error) {
	q.projectView(result)
	if q.flatOperation() {
		return q.completed(result, tx)
	}
	if !q.longRunning() {
		return result, nil
	}
	scope := q.root()
	if anchor := q.collection().Operations; anchor != "" {
		scope = ancestor(q.targetName, anchor)
	}
	opName := scope + "/operations/operation-" + randomHex(10)
	response := map[string]any{"@type": "type.googleapis.com/google.protobuf.Empty"}
	if typeName != "" {
		response = map[string]any{"@type": q.b.api.TypeURL + typeName}
		if strings.HasPrefix(typeName, "type.googleapis.com/") {
			response["@type"] = typeName
		}
		for k, v := range result {
			response[k] = v
		}
	}
	op := map[string]any{"name": opName, "done": true, "response": response}
	if reason := q.collection().Awaits; reason != "" {
		permission, now := q.permission(), q.now().Format(time.RFC3339Nano)
		metadata := map[string]any{"@type": q.b.api.TypeURL + "OperationMetadata", "apiVersion": q.b.model.Version, "target": q.targetName,
			"verb": permission[strings.LastIndex(permission, ".")+1:], "requestedCancellation": false, "createTime": now}
		op["metadata"] = metadata
		switch q.bound.Kind {
		case Create:
			delete(op, "response")
			op["done"], metadata["statusMessage"] = false, reason
		case Delete:
			metadata["endTime"] = now
		default:
			metadata["endTime"], metadata["statusMessage"] = now, "Only the stored configuration changed. "+reason
		}
	}
	return q.storeOperation(tx, opName, scope, op)
}

// storeOperation keeps an operation readable under its scope, pruning the
// oldest completed one beyond the operation budget. One that is not done
// waits for the resource it creates, which it cannot outlive.
func (q *request) storeOperation(tx *sql.Tx, opName, scope string, op map[string]any) (any, error) {
	if q.params["validateOnly"] == true {
		return op, nil
	}
	if err := RecordOperation(tx, q.b.model.Name, opName, scope, op); err != nil {
		return nil, err
	}
	if op["done"] == false {
		return op, exactlyOne(tx.Exec("INSERT INTO gcp_catalog_waiting VALUES(?,?,?)", opName, q.b.model.Name, q.targetName))
	}
	return op, nil
}

// RecordOperation keeps a completed operation readable through the operations
// methods of an API. A provider that serves other resources of the API calls
// it in the transaction of the change.
func RecordOperation(tx *sql.Tx, api, name, scope string, op map[string]any) error {
	seq, err := nextSeq(tx)
	if err != nil {
		return err
	}
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM gcp_catalog_operations").Scan(&count); err != nil {
		return err
	}
	if count >= maxOperations {
		if _, err := tx.Exec("DELETE FROM gcp_catalog_operations WHERE seq=(SELECT min(seq) FROM gcp_catalog_operations WHERE name NOT IN (SELECT operation FROM gcp_catalog_waiting))"); err != nil {
			return err
		}
	}
	return exactlyOne(tx.Exec("INSERT INTO gcp_catalog_operations VALUES(?,?,?,?,?)", api, name, scope, mustJSON(op), seq))
}

const withdrawn = "The resource was deleted before this operation could finish."

// withdraw ends the operations that wait for a deleted resource or for one
// below it. Each takes a new place in the sequence, as its end is news: in its
// old place a full operation log would drop it before anyone reads the end.
func (q *request) withdraw(tx *sql.Tx, api, name string) error {
	failure, now := mustJSON(map[string]any{"code": codeAborted, "message": withdrawn}), q.now().Format(time.RFC3339Nano)
	for {
		var operation string
		err := tx.QueryRow("SELECT operation FROM gcp_catalog_waiting WHERE api=? AND (resource=? OR resource LIKE ? ESCAPE '\\') LIMIT 1", api, name, escapeLike(name)+"/%").Scan(&operation)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE gcp_catalog_operations SET seq=?, document=json_set(document, '$.done', json('true'), '$.error', json(?), '$.metadata.endTime', ?, '$.metadata.statusMessage', ?) WHERE name=?", seq, failure, now, withdrawn, operation); err != nil {
			return err
		}
		if err := exactlyOne(tx.Exec("DELETE FROM gcp_catalog_waiting WHERE operation=?", operation)); err != nil {
			return err
		}
	}
}

// ancestor returns the prefix of a resource name that ends with an ID of
// the named collection; collection segments sit at even positions.
func ancestor(name, collection string) string {
	segments := strings.Split(name, "/")
	for i := len(segments) - 2; i >= 0; i -= 2 {
		if segments[i] == collection {
			return strings.Join(segments[:i+2], "/")
		}
	}
	return name
}

func (q *request) longRunning() bool {
	schema := q.b.model.Schemas[q.method.Response]
	if schema == nil {
		return false
	}
	_, done := schema.Properties["done"]
	_, response := schema.Properties["response"]
	return done && response
}

// newID returns the new resource and its ID. An Unwrap hook may derive
// both from a wrapped request; without a derived key the ID comes from
// IDParam, or from IDField of the (unwrapped) resource, which carries the
// full resource name under the request parent when FullName is set.
// Server-generated IDs are opaque; client-chosen IDs follow AIP-122 unless
// IDPattern replaces it.
func (q *request) newID(parent string) (string, map[string]any, error) {
	c := q.collection()
	id, body := "", q.body
	if q.bound.Unwrap != nil {
		var err error
		if body, id, err = q.bound.Unwrap(q.body); err != nil {
			return "", nil, err
		}
	}
	if id == "" {
		switch {
		case c.IDParam != "":
			if id, _ = q.params[c.IDParam].(string); id == "" {
				return "", nil, invalid("Query parameter %q is required.", c.IDParam)
			}
		case c.IDField != "":
			if id, _ = body[c.IDField].(string); id == "" {
				return "", nil, invalid("Field '%s' is required.", c.IDField)
			}
			if c.FullName {
				full := q.e.normalize(id)
				if id = strings.TrimPrefix(full, parent+"/"+q.segment()+"/"); id == full {
					return "", nil, invalid("Field '%s' must name a resource under %s/%s.", c.IDField, parent, q.segment())
				}
			}
		case q.bound.Unwrap != nil:
			return "", nil, invalid("The request does not name the new %s ID.", c.ID)
		default:
			return randomHex(8), body, nil
		}
	}
	pattern := resourceID
	if c.IDPattern != nil {
		pattern = c.IDPattern
	}
	if !pattern.MatchString(id) {
		return "", nil, invalid("Resource ID %q must match %s.", id, pattern.String())
	}
	return id, body, nil
}

func (q *request) create(tx *sql.Tx) (any, error) {
	c := q.collection()
	parent, segment := q.path, q.segment()
	if !strings.HasSuffix(parent, "/"+segment) {
		return nil, invalid("The create path must name the %s collection.", c.ID)
	}
	parent = strings.TrimSuffix(parent, "/"+segment)
	if err := q.parentName(tx, parent); err != nil {
		return nil, err
	}
	id, body, err := q.newID(parent)
	if err != nil {
		return nil, err
	}
	if err := q.required(q.method.Request); err != nil {
		return nil, err
	}
	name := parent + "/" + segment + "/" + id
	q.targetName = name
	document := map[string]any{}
	schema := q.b.model.Schemas[c.Schema]
	defaults(schema, document)
	for k, v := range body {
		document[k] = v
	}
	if c.FullName {
		document[c.IDField] = name
	}
	document["name"] = name
	if c.ShortName {
		document["name"] = id
	}
	for key, value := range c.Generate {
		if _, supplied := document[key]; supplied && !strings.HasPrefix(fmt.Sprint(value), "$") {
			continue
		}
		if generated := q.generated(value, name, id, parent); generated != nil {
			document[key] = generated
		}
	}
	q.flatFields(schema, document, name)
	// References resolve, conflicts are checked and the document is
	// encoded inside the writing transaction, so a concurrent delete
	// of a referenced resource cannot slip in between.
	if err := q.references(tx, c, document, nil); err != nil {
		return nil, err
	}
	if c.Fit != nil {
		if err := c.Fit(q, tx, nil, document); err != nil {
			return nil, err
		}
	}
	if err := q.conflicts(tx, c, name, document); err != nil {
		return nil, err
	}
	data, err := encode(document)
	if err != nil {
		return nil, err
	}
	if _, err := findName(tx, q.b.model.Name, name); err == nil {
		return nil, &status{"ALREADY_EXISTS", fmt.Sprintf("Resource '%s' already exists.", name)}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	limit := c.Limit
	if limit == 0 {
		limit = defaultLimit
	}
	var count int
	scope, within, bounds := "parent", "parent=?", parent
	if c.ProjectLimit {
		scope, within, bounds = "project", "name LIKE ? ESCAPE '\\'", escapeLike("projects/"+q.e.cfg.Project)+"/%"
	}
	if err := tx.QueryRow("SELECT count(*) FROM gcp_catalog_resources WHERE api=? AND collection=? AND "+within, q.b.model.Name, c.ID, bounds).Scan(&count); err != nil {
		return nil, err
	}
	if count >= limit {
		return nil, &status{"RESOURCE_EXHAUSTED", fmt.Sprintf("The simulator allows at most %d %s per %s.", limit, c.ID, scope)}
	}
	// Check the parent in the same transaction that inserts its child.
	if c.Parent != "" {
		if err := liveParent(tx, q.b.model.Name, q.storedParent(parent)); err != nil {
			return nil, err
		}
	}
	if q.params["validateOnly"] != true {
		seq, err := nextSeq(tx)
		if err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.Exec("INSERT INTO gcp_catalog_resources VALUES(?,?,?,?,?,?,?,1)", q.b.model.Name, name, parent, c.ID, id, data, seq)); err != nil {
			return nil, err
		}
		if err := q.settle(tx, c, name, document); err != nil {
			return nil, err
		}
		if err := withinBudget(tx); err != nil {
			return nil, err
		}
	}
	return q.respond(document, c.message(), tx)
}

// settle runs the collection's Settle hook after a stored write.
func (q *request) settle(tx *sql.Tx, c *Collection, name string, document map[string]any) error {
	if c.Settle == nil {
		return nil
	}
	return c.Settle(q, tx, name, document)
}

// projectView runs on fresh read results or after a write has been encoded.
func (q *request) projectView(document map[string]any) {
	if q.bound.Kind == Get && q.params["view"] == "FULL" {
		return
	}
	for _, field := range q.collection().FullViewFields {
		delete(document, field)
	}
}

// derive runs the collection's Derive hook on every resource about to be returned.
func (q *request) derive(rows []row) error {
	for _, r := range rows {
		q.projectView(r.Document)
		if fill := q.collection().Derive; fill != nil {
			if err := fill(q, q.e.store.db, r); err != nil {
				return err
			}
		}
	}
	return nil
}

type pageToken struct {
	Parent string `json:"p"`
	Kind   string `json:"k"`
	After  int64  `json:"a"`
}

func (q *request) list() (any, error) {
	c := q.collection()
	parent := strings.TrimSuffix(q.path, "/"+q.segment())
	if parent == q.path {
		return nil, invalid("The list path must name the %s collection.", c.ID)
	}
	for _, unsupported := range []string{"filter", "orderBy"} {
		if text, _ := q.params[unsupported].(string); text != "" && !(c.NameOrderedPages && unsupported == "orderBy" && text == "name") {
			return nil, invalid("Parameter %q is not supported by the simulator.", unsupported)
		}
	}
	if err := q.parentName(q.e.store.db, parent); err != nil {
		return nil, err
	}
	var rows []row
	var err error
	if q.location == "-" {
		rows, err = collectionRows(q.e.store.db, q.b.model.Name, c.ID)
		// The database may hold resources of a project configured before.
		rows = slices.DeleteFunc(rows, func(r row) bool { return !strings.HasPrefix(r.Name, "projects/"+q.e.cfg.Project+"/") })
	} else {
		rows, err = listChildren(q.e.store.db, q.b.model.Name, parent, c.ID)
	}
	if err != nil {
		return nil, err
	}
	var selected []row
	var next string
	if c.NameOrderedPages {
		selected, next, err = q.namePage(rows, parent, c.ID)
	} else {
		selected, next, err = q.sequencePage(rows, parent, c.ID)
	}
	if err != nil {
		return nil, err
	}
	if err := q.derive(selected); err != nil {
		return nil, err
	}
	items := make([]any, 0, len(selected))
	for _, r := range selected {
		items = append(items, r.Document)
	}
	out := map[string]any{}
	response := q.b.model.Schemas[q.method.Response]
	defaults(response, out)
	if q.b.api.SelfLink != "" && response.Properties["selfLink"] != nil {
		out["selfLink"] = q.link(q.path)
	}
	for field, p := range response.Properties {
		if p.Type == "array" && p.Items != nil && p.Items.Ref == c.Schema {
			out[field] = items
		}
	}
	if next != "" {
		out["nextPageToken"] = next
	}
	return out, nil
}

func encodeCursor(value any) string {
	data, _ := json.Marshal(value)
	return base64.RawURLEncoding.EncodeToString(data)
}

func (q *request) sequencePage(rows []row, parent, kind string) ([]row, string, error) {
	size, after, err := q.page(parent, kind)
	if err != nil {
		return nil, "", err
	}
	start := sort.Search(len(rows), func(i int) bool { return rows[i].Seq > after })
	rows = rows[start:]
	if int64(len(rows)) <= size {
		return rows, "", nil
	}
	return rows[:size], encodeCursor(pageToken{parent, kind, rows[size-1].Seq}), nil
}

type nameCursor struct {
	Parent string `json:"p"`
	Kind   string `json:"k"`
	After  string `json:"name"`
}

func (q *request) namePage(rows []row, parent, kind string) ([]row, string, error) {
	size, _ := q.params["maxResults"].(int64)
	if size < 0 || size > 500 {
		return nil, "", invalid("maxResults must be between 0 and 500.")
	}
	if size == 0 {
		size = 500
	}
	after := ""
	if token, supplied := q.params["pageToken"].(string); supplied && token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		var cursor nameCursor
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.Parent != parent || cursor.Kind != kind || !resourceID.MatchString(cursor.After) {
			return nil, "", invalid("Invalid page token.")
		}
		after = cursor.After
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	start := sort.Search(len(rows), func(i int) bool { return rows[i].ID > after })
	rows = rows[start:]
	if int64(len(rows)) <= size {
		return rows, "", nil
	}
	return rows[:size], encodeCursor(nameCursor{parent, kind, rows[size-1].ID}), nil
}

// page reads pageSize (AIP) or maxResults (Compute Engine) and pageToken.
func (q *request) page(parent, kind string) (int64, int64, error) {
	size := int64(defaultPageSize)
	for _, key := range []string{"pageSize", "maxResults"} {
		if n, ok := q.params[key].(int64); ok {
			if n < 0 {
				return 0, 0, invalid("%s must not be negative.", key)
			}
			if n > 0 {
				size = min(n, maxPageSize)
			}
		}
	}
	after := int64(0)
	if text, _ := q.params["pageToken"].(string); text != "" {
		raw, err := base64.RawURLEncoding.DecodeString(text)
		var token pageToken
		if err != nil || json.Unmarshal(raw, &token) != nil || token.Parent != parent || token.Kind != kind {
			return 0, 0, invalid("Invalid page token.")
		}
		after = token.After
	}
	return size, after, nil
}

func (q *request) patch(tx *sql.Tx) (any, error) {
	c := q.collection()
	r, err := q.target(tx)
	if err != nil {
		return nil, err
	}
	if q.params["allowMissing"] == true {
		return nil, invalid("allowMissing is not supported by the simulator.")
	}
	mutable := map[string]bool{}
	for _, f := range c.Mutable {
		mutable[f] = true
	}
	fields := []string{}
	mask, _ := q.params["updateMask"].(string)
	if q.bound.Unwrap != nil {
		if q.body, mask, err = q.bound.Unwrap(q.body); err != nil {
			return nil, err
		}
	}
	replace := q.bound.Kind == Replace
	if replace {
		// A full replacement keeps the resource ID and output fields and
		// replaces every writable field, clearing those the body omits. It
		// takes no update mask, whether as a parameter or a wrapped field.
		if mask != "" {
			return nil, invalid("A full replacement does not take an update mask.")
		}
		if given, ok := q.body[c.IDField].(string); ok && c.IDField != "" {
			if given = q.e.normalize(given); given != r.Document[c.IDField] {
				return nil, invalid("Field '%s' cannot change the resource ID.", c.IDField)
			}
		}
		// A wrapped replacement carries the resource, not the request schema.
		schema := q.method.Request
		if q.bound.Unwrap != nil {
			schema = c.Schema
		}
		if err := q.required(schema); err != nil {
			return nil, err
		}
		for key, p := range q.b.model.Schemas[c.Schema].Properties {
			if !p.ReadOnly && key != "name" && key != "etag" && key != c.IDField {
				fields = append(fields, key)
			}
		}
		sort.Strings(fields)
	} else if mask != "" {
		fields = strings.Split(mask, ",")
	} else {
		for key := range q.body {
			fields = append(fields, key)
		}
		sort.Strings(fields)
	}
	if etag, ok := q.body["etag"].(string); ok && r.Document["etag"] != nil && etag != r.Document["etag"] {
		return nil, &status{"ABORTED", "The etag does not match the current resource."}
	}
	if err := q.guard(r.Document); err != nil {
		return nil, err
	}
	// Flat APIs merge objects of a mask-less patch (RFC 7396).
	merge := q.b.api.SelfLink != "" && mask == "" && !replace
	written := map[string]bool{}
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if field == "etag" || q.bound.Fingerprint != "" && field == q.bound.Fingerprint {
			continue
		}
		if given, ok := q.body[field].(string); ok && c.IDField != "" && field == c.IDField && q.e.normalize(given) == r.Document[field] {
			// Sending the unchanged body ID back is not an update.
			continue
		}
		if merge && !mutable[field] && mustJSON(q.body[field]) == mustJSON(r.Document[field]) {
			// A merge patch may restate an immutable field unchanged.
			continue
		}
		if !replace && !mutable[field] {
			return nil, invalid("Field %q cannot be updated by the simulator.", field)
		}
		written[field] = true
		value, ok := q.body[field]
		patch, isObject := value.(map[string]any)
		existing, wasObject := r.Document[field].(map[string]any)
		switch {
		case !ok:
			delete(r.Document, field)
		case merge && isObject && wasObject:
			mergePatch(existing, patch)
		default:
			r.Document[field] = value
		}
	}
	return q.save(tx, c, r, written)
}

// set writes every writable request field of a custom method onto the
// resource; an omitted field is cleared, as setLabels clears labels.
func (q *request) set(tx *sql.Tx) (any, error) {
	c := q.collection()
	r, err := q.target(tx)
	if err != nil {
		return nil, err
	}
	if err := q.guard(r.Document); err != nil {
		return nil, err
	}
	written := map[string]bool{}
	for field, p := range q.b.model.Schemas[q.method.Request].Properties {
		if p.ReadOnly || field == q.bound.Fingerprint {
			continue
		}
		written[field] = true
		if value, ok := q.body[field]; ok {
			r.Document[field] = value
		} else {
			delete(r.Document, field)
		}
	}
	return q.save(tx, c, r, written)
}

// guard applies the binding's fingerprint and transition checks.
func (q *request) guard(current map[string]any) error {
	if fp := q.bound.Fingerprint; fp != "" {
		if value, ok := q.body[fp]; ok && value != current[fp] {
			return &status{"ABORTED", "The fingerprint does not match the current resource; read it again before retrying."}
		}
	}
	if q.bound.Transition != nil {
		return q.bound.Transition(current, q.body)
	}
	return nil
}

// save stores an updated resource and returns it or its operation. The
// written reference fields resolve, conflicts are checked, the document is
// encoded and the metadata budget is checked inside the transaction.
func (q *request) save(tx *sql.Tx, c *Collection, r row, written map[string]bool) (any, error) {
	if fp := q.bound.Fingerprint; fp != "" {
		r.Document[fp] = fingerprint()
	}
	if _, ok := r.Document["updateTime"]; ok || c.Generate["updateTime"] != nil {
		r.Document["updateTime"] = q.now().Format(time.RFC3339Nano)
	}
	if _, ok := r.Document["etag"]; ok {
		r.Document["etag"] = randomHex(8)
	}
	q.targetName = r.Name
	if err := q.references(tx, c, r.Document, written); err != nil {
		return nil, err
	}
	if c.Fit != nil {
		previous, err := findName(tx, r.API, r.Name)
		if err != nil {
			return nil, err
		}
		if err := c.Fit(q, tx, previous.Document, r.Document); err != nil {
			return nil, err
		}
	}
	if err := q.conflicts(tx, c, r.Name, r.Document); err != nil {
		return nil, err
	}
	data, err := encode(r.Document)
	if err != nil {
		return nil, err
	}
	if q.params["validateOnly"] != true {
		if err := exactlyOne(tx.Exec("UPDATE gcp_catalog_resources SET document=?, generation=generation+1 WHERE api=? AND name=? AND generation=?", data, r.API, r.Name, r.Generation)); err != nil {
			return nil, err
		}
		if err := q.settle(tx, c, r.Name, r.Document); err != nil {
			return nil, err
		}
		if err := withinBudget(tx); err != nil {
			return nil, err
		}
	}
	return q.respond(r.Document, c.message(), tx)
}

func (q *request) remove(tx *sql.Tx) (any, error) {
	c := q.collection()
	r, err := q.target(tx)
	if err != nil {
		return nil, err
	}
	if etag, ok := q.params["etag"].(string); ok && etag != "" && etag != r.Document["etag"] {
		return nil, &status{"ABORTED", "The etag does not match the current resource."}
	}
	if field := protectedBy(c, r.Document); field != "" {
		return nil, &status{"FAILED_PRECONDITION", fmt.Sprintf("Resource '%s' is protected by '%s'; disable it before deleting.", r.Name, field)}
	}
	_, optional := q.method.Parameters["force"]
	force := q.params["force"] == true || !optional
	if holder, err := q.referrer(tx, r); err != nil {
		return nil, err
	} else if holder != "" && q.b.api.SelfLink != "" {
		return nil, &status{"FAILED_PRECONDITION", fmt.Sprintf("The resource '%s' is already being used by '%s'.", r.Name, holder)}
	} else if holder != "" {
		return nil, &status{"FAILED_PRECONDITION", fmt.Sprintf("Resource '%s' is still referenced by '%s'.", r.Name, holder)}
	}
	var children int
	if err := tx.QueryRow("SELECT count(*) FROM gcp_catalog_resources WHERE api=? AND name LIKE ? ESCAPE '\\'", r.API, escapeLike(r.Name)+"/%").Scan(&children); err != nil {
		return nil, err
	}
	if children > 0 && !(force && c.Cascade) {
		return nil, &status{"FAILED_PRECONDITION", fmt.Sprintf("Resource '%s' still has child resources.", r.Name)}
	}
	if children > 0 {
		if child, err := q.protectedChild(tx, r); err != nil {
			return nil, err
		} else if child != "" {
			return nil, &status{"FAILED_PRECONDITION", fmt.Sprintf("Resource '%s' has the protected child '%s'.", r.Name, child)}
		}
	}
	if q.params["validateOnly"] != true {
		if _, err := tx.Exec("DELETE FROM gcp_catalog_resources WHERE api=? AND name LIKE ? ESCAPE '\\'", r.API, escapeLike(r.Name)+"/%"); err != nil {
			return nil, err
		}
		if err := exactlyOne(tx.Exec("DELETE FROM gcp_catalog_resources WHERE api=? AND name=? AND generation=?", r.API, r.Name, r.Generation)); err != nil {
			return nil, err
		}
		if err := q.settle(tx, c, r.Name, r.Document); err != nil {
			return nil, err
		}
		if err := q.withdraw(tx, r.API, r.Name); err != nil {
			return nil, err
		}
	}
	// Methods such as BigLake catalogs.delete return the deleted
	// resource, and flat operations name it as their target.
	deleted := map[string]any{}
	if q.method.Response == c.Schema || q.flatOperation() {
		deleted = r.Document
	}
	return q.respond(deleted, "", tx)
}

// protectedBy names the field whose stored value protects a resource.
func protectedBy(c *Collection, document map[string]any) string {
	fields := make([]string, 0, len(c.Protection))
	for field := range c.Protection {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		if document[field] == c.Protection[field] {
			return field
		}
	}
	return ""
}

// protectedChild names a protected resource that a cascade would remove.
func (q *request) protectedChild(tx *sql.Tx, target row) (string, error) {
	rows, err := tx.Query("SELECT "+columns+" FROM gcp_catalog_resources WHERE api=? AND name LIKE ? ESCAPE '\\' ORDER BY seq", target.API, escapeLike(target.Name)+"/%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		child, err := scanRow(rows)
		if err != nil {
			return "", err
		}
		if c := q.b.api.collection(child.Collection); c != nil && protectedBy(c, child.Document) != "" {
			return child.Name, nil
		}
	}
	return "", rows.Err()
}

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (q *request) operation() (any, error) {
	var document string
	err := q.e.store.db.QueryRow("SELECT document FROM gcp_catalog_operations WHERE api=? AND name=?", q.b.model.Name, q.path).Scan(&document)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &status{"NOT_FOUND", fmt.Sprintf("Operation '%s' was not found.", q.path)}
	}
	if err != nil {
		return nil, err
	}
	var out any
	return out, json.Unmarshal([]byte(document), &out)
}

func (q *request) operations() (any, error) {
	scope := strings.TrimSuffix(q.path, "/operations")
	if scope == q.path {
		return nil, invalid("The list path must name the operations collection.")
	}
	for _, unsupported := range []string{"filter", "orderBy"} {
		if text, _ := q.params[unsupported].(string); text != "" {
			return nil, invalid("Parameter %q is not supported by the simulator.", unsupported)
		}
	}
	// Flat operation lists page with maxResults; AIP lists return every
	// operation of the scope unless the request asks for a page.
	size, after := int64(-1), int64(0)
	if q.b.api.SelfLink != "" || q.params["pageSize"] != nil || q.params["pageToken"] != nil {
		var err error
		if size, after, err = q.page(scope, "operations"); err != nil {
			return nil, err
		}
	}
	rows, err := q.e.store.db.Query("SELECT document, seq FROM gcp_catalog_operations WHERE api=? AND scope=? AND seq>? ORDER BY seq", q.b.model.Name, scope, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items, next, last := []any{}, "", int64(0)
	for rows.Next() {
		if int64(len(items)) == size {
			data, _ := json.Marshal(pageToken{scope, "operations", last})
			next = base64.RawURLEncoding.EncodeToString(data)
			break
		}
		var document string
		var op any
		if err := rows.Scan(&document, &last); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(document), &op); err != nil {
			return nil, err
		}
		items = append(items, op)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	response := q.b.model.Schemas[q.method.Response]
	field := "operations"
	for name, p := range response.Properties {
		if p.Type == "array" && p.Items != nil && p.Items.Ref != "" {
			field = name
		}
	}
	out := map[string]any{field: items}
	defaults(response, out)
	if next != "" {
		out["nextPageToken"] = next
	}
	return out, nil
}

// storedParent strips an implicit, unstored collection segment such as a
// Firestore collection group, naming the stored parent resource.
func (q *request) storedParent(parent string) string {
	if c := q.collection(); c.Implicit != "" {
		if segments := strings.Split(parent, "/"); len(segments) >= 4 && segments[len(segments)-2] == c.Implicit {
			return strings.Join(segments[:len(segments)-2], "/")
		}
	}
	return parent
}

// liveParent reports whether a parent resource still exists inside tx.
func liveParent(tx *sql.Tx, api, parent string) error {
	if _, err := findName(tx, api, parent); errors.Is(err, sql.ErrNoRows) {
		return &status{"NOT_FOUND", fmt.Sprintf("Parent '%s' no longer exists.", parent)}
	} else if err != nil {
		return err
	}
	return nil
}
