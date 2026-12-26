// Package table serves the data plane of Azure Table Storage: tables, typed
// entities, filters, pages and entity group transactions of one storage account
// that the host configures. Only the configured local owner may call it. No
// shared key, shared access signature, Microsoft Entra token or role is checked.
package table

import (
	"database/sql"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// APIVersion is the only version of the protocol that is served.
const APIVersion = "2019-02-02"

// Config names the storage account, which is not a resource of the resource
// catalog, and its owner.
type Config struct {
	dataplane.Config
	Account, Environment string
}

// Handler serves the account below "/<account>/".
type Handler struct {
	db  *sql.DB
	cfg Config
}

var accountName = regexp.MustCompile(`^[a-z0-9]{3,24}$`)

// New creates the tables of the service and binds them to the account.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	common, err := cfg.Ready(db)
	if cfg.Config = common; err == nil && (!accountName.MatchString(cfg.Account) || cfg.Environment == "") {
		err = errors.New("Table Storage needs an account and an environment")
	}
	if err == nil {
		err = initialize(db, cfg)
	}
	return &Handler{db, cfg}, err
}

// call is one operation, which came alone or in a batch.
type call struct {
	*Handler
	tx     *sql.Tx
	base   *url.URL // the account
	method string
	path   string // below the account, as it was sent
	query  url.Values
	header http.Header
	body   []byte

	run    func(*call) (*response, error)
	change bool // writes an entity
	table  string
	entity // its keys, and the properties of the body
}

// operation is one operation of the protocol.
type operation struct {
	dataplane.Operation
	run func(*call) (*response, error)
}

const (
	pathTables   = "/Tables"
	pathTable    = "/Tables('{table}')"
	pathEntities = "/{table}"
	pathQuery    = "/{table}()"
	pathEntity   = "/{table}(PartitionKey='{partitionKey}',RowKey='{rowKey}')"
)

// queryOne is a form of Table_Query. The official specification has no name for
// it, so it is only in the API reference.
const queryOne = "Table_Query_One"

var (
	version       = map[string]string{"x-ms-version": APIVersion}
	conditional   = map[string]string{"x-ms-version": APIVersion, "If-Match": "*"}
	entityExample = map[string]any{"PartitionKey": "sales", "RowKey": "0001", "Amount": 12.5, "Count@odata.type": "Edm.Int64", "Count": "3"}
	changeExample = map[string]any{"Amount": 15.5}
)

var operations = []operation{
	{dataplane.Operation{ID: "Table_Query", Method: "GET", Path: pathTables, Query: []string{"$filter", "$select", "$top", "NextTableName"}, Headers: version}, (*call).listTables},
	{dataplane.Operation{ID: "Table_Create", Method: "POST", Path: pathTables, Headers: version, Body: map[string]any{"TableName": "Orders"}}, (*call).createTable},
	{dataplane.Operation{ID: queryOne, Method: "GET", Path: pathTable, Headers: version}, (*call).getTable},
	{dataplane.Operation{ID: "Table_Delete", Method: "DELETE", Path: pathTable, Headers: version}, (*call).deleteTable},
	{dataplane.Operation{ID: "Table_QueryEntities", Method: "GET", Path: pathQuery, Query: []string{"$filter", "$select", "$top", "NextPartitionKey", "NextRowKey"}, Headers: version}, (*call).listEntities},
	{dataplane.Operation{ID: "Table_InsertEntity", Method: "POST", Path: pathEntities, Headers: version, Body: entityExample}, (*call).insertEntity},
	{dataplane.Operation{ID: "Table_QueryEntityWithPartitionAndRowKey", Method: "GET", Path: pathEntity, Query: []string{"$select"}, Headers: version}, (*call).getEntity},
	{dataplane.Operation{ID: "Table_UpdateEntity", Method: "PUT", Path: pathEntity, Headers: conditional, Body: changeExample}, (*call).updateEntity},
	{dataplane.Operation{ID: "Table_MergeEntity", Method: "PATCH", Path: pathEntity, Headers: conditional, Body: changeExample}, (*call).updateEntity},
	{dataplane.Operation{ID: "Table_DeleteEntity", Method: "DELETE", Path: pathEntity, Headers: conditional}, (*call).deleteEntity},
}

// Reference is the OpenAPI document of the operations of the account.
func Reference(base, account string) map[string]any {
	list := make([]dataplane.Operation, 0, len(operations))
	for _, o := range operations {
		list = append(list, o.Operation)
	}
	return dataplane.Reference("Table Storage", APIVersion, base+"/"+account,
		"Send x-ms-version: "+APIVersion+". An entity group transaction is a POST of multipart/mixed to /$batch; use an official client for it.", list)
}

// Operations are the names of the operations in the official specification.
func Operations() []string {
	names := []string{}
	for _, o := range operations {
		if o.ID != queryOne {
			names = append(names, o.ID)
		}
	}
	return append(names, "EntityGroupTransaction")
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	out, err := h.serve(r)
	if err != nil {
		out = refusal(err, "")
	}
	for name, values := range out.header {
		w.Header()[name] = values
	}
	w.Header().Set("x-ms-version", APIVersion)
	w.Header().Set("x-ms-request-id", newID())
	w.WriteHeader(out.status)
	_, _ = w.Write(out.body)
}

func (h *Handler) serve(r *http.Request) (*response, error) {
	switch h.cfg.Refused(r) {
	case http.StatusUnauthorized:
		return nil, refuse("NoAuthenticationInformation")
	case http.StatusForbidden:
		return nil, refuse("AuthorizationFailure")
	}
	if r.Header.Get("x-ms-version") != APIVersion {
		return nil, because("InvalidHeaderValue", "The header x-ms-version must be "+APIVersion+".")
	}
	account, path, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	if account != h.cfg.Account {
		return nil, refuse("ResourceNotFound")
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, refuse("InvalidQueryParameterValue")
	}
	body, err := dataplane.Body(r, maxRequest)
	if errors.Is(err, dataplane.ErrTooLarge) {
		err = refuse("RequestBodyTooLarge")
	}
	if err != nil {
		return nil, err
	}
	c := &call{Handler: h, base: outside(r, path), method: r.Method, path: path, query: query, header: r.Header, body: body}
	if c.tx, err = h.db.BeginTx(r.Context(), nil); err != nil {
		return nil, err
	}
	defer c.tx.Rollback()
	var out *response
	if path == "$batch" && r.Method == http.MethodPost {
		out, err = c.batch()
	} else {
		out, err = c.alone()
	}
	if err != nil {
		return nil, err
	}
	if out.failed {
		err = c.tx.Rollback()
	} else {
		err = c.tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	return out.written()
}

// outside is the URL of the account as the caller sees it. path is the part of
// the request below the account.
func outside(r *http.Request, path string) *url.URL {
	sent, err := url.ParseRequestURI(r.RequestURI) // a proxy gets the whole URL here
	if err != nil {
		sent = r.URL
	}
	base := &url.URL{Scheme: "http", Host: r.Host}
	if r.TLS != nil {
		base.Scheme = "https"
	}
	base.Path = strings.TrimSuffix(strings.TrimSuffix(sent.EscapedPath(), path), "/")
	return base
}

func (c *call) alone() (*response, error) {
	if err := c.prepare(); err != nil {
		return nil, err
	}
	return c.run(c)
}

// The texts in these patterns have no length limit of their own; the server
// limits the request line, and Go matches in linear time.
var (
	resource  = regexp.MustCompile(`(?s)^([^()']*)(\(.*\))?$`)
	oneName   = regexp.MustCompile(`^\('([^']*)'\)$`)
	keys      = regexp.MustCompile(`(?s)^\(PartitionKey='((?:[^']|'')*)', ?RowKey='((?:[^']|'')*)'\)$`)
	tableName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)
)

// prepare finds the operation of a call and reads its address, its query and
// the entity in its body. It does not read the database.
func (c *call) prepare() error {
	path, err := url.PathUnescape(c.path)
	parts := resource.FindStringSubmatch(path)
	if err != nil || strings.Contains(c.path, "/") || parts == nil || !utf8.ValidString(path) {
		return refuse("InvalidUri")
	}
	if parts[1] == "" || c.query.Has("comp") || c.query.Has("restype") || len(c.header.Values("X-HTTP-Method")) > 0 {
		return refuse("NotImplemented") // the account itself, access policies, service properties, tunneled verbs
	}
	kind := pathEntities
	if c.table = parts[1]; strings.EqualFold(c.table, "Tables") {
		kind = pathTables
		if one := oneName.FindStringSubmatch(parts[2]); one != nil {
			kind, c.table = pathTable, one[1]
		} else if parts[2] != "" && parts[2] != "()" {
			return refuse("InvalidUri")
		}
	} else if pair := keys.FindStringSubmatch(parts[2]); pair != nil {
		kind = pathEntity
		c.partition, c.row = strings.ReplaceAll(pair[1], "''", "'"), strings.ReplaceAll(pair[2], "''", "'")
		if err := errors.Join(checkKey(c.partition), checkKey(c.row)); err != nil {
			return err
		}
	} else if parts[2] != "" && parts[2] != "()" {
		return because("InvalidInput", "The number of keys specified in the URI does not match number of key properties for the resource.")
	}
	if kind != pathTables {
		if err := checkTableName(c.table); err != nil {
			return err
		}
	}
	method := c.method
	if method == "MERGE" {
		method = http.MethodPatch
	}
	if kind == pathEntities && method == http.MethodGet {
		kind = pathQuery
	}
	at := slices.IndexFunc(operations, func(o operation) bool { return o.Path == kind && o.Method == method })
	if at < 0 {
		return refuse("MethodNotAllowed")
	}
	c.run = operations[at].run
	c.change = method != http.MethodGet && (kind == pathEntities || kind == pathEntity)
	if err := c.checkQuery(operations[at].Query); err != nil {
		return err
	}
	if err := c.checkConditions(kind == pathEntity && c.change); err != nil {
		return err
	}
	if method == http.MethodGet || method == http.MethodDelete {
		return nil
	}
	if media, _, err := mime.ParseMediaType(c.header.Get("Content-Type")); err != nil || media != "application/json" {
		return because("InvalidHeaderValue", "The Content-Type of the body must be application/json.")
	}
	if !c.change {
		return nil
	}
	return c.readEntity(kind == pathEntity)
}

func checkTableName(name string) error {
	switch {
	case len(name) < 3 || len(name) > 63:
		return because("OutOfRangeInput", "The specified resource name length is not within the permissible limits.")
	case !tableName.MatchString(name):
		return refuse("InvalidResourceName")
	}
	return nil
}

// checkQuery refuses every parameter that the operation does not have.
func (c *call) checkQuery(allowed []string) error {
	for name, values := range c.query {
		switch {
		case !slices.Contains(allowed, name) && name != "timeout" && name != "$format":
			return because("UnsupportedQueryParameter", "The operation does not support a query parameter of the request.")
		case len(values) != 1:
			return refuse("InvalidQueryParameterValue")
		}
	}
	// The time limit of a request has no effect: every operation here is short.
	if n, err := strconv.Atoi(c.query.Get("timeout")); c.query.Has("timeout") && (err != nil || n < 1) {
		return refuse("InvalidQueryParameterValue")
	}
	return nil
}

var entityTag = regexp.MustCompile(`^W/"[^"]*"$`)

func (c *call) checkConditions(allowed bool) error {
	match := c.header.Values("If-Match")
	switch {
	case len(c.header.Values("If-None-Match")) > 0 || len(match) > 0 && !allowed:
		return because("InvalidInput", "The operation does not support this condition header.")
	case len(match) > 1 || len(match) == 1 && match[0] != "*" && !entityTag.MatchString(match[0]):
		return because("InvalidInput", "The etag value specified in one of the request headers is not valid. Please make sure only one etag value is specified and is valid.")
	}
	return nil
}

// top is the greatest number of items on the page.
func (c *call) top() (int, error) {
	if !c.query.Has("$top") {
		return pageSize, nil
	}
	n, err := strconv.Atoi(c.query.Get("$top"))
	if err != nil {
		return 0, refuse("InvalidQueryParameterValue")
	}
	if n < 1 || n > pageSize {
		return 0, refuse("OutOfRangeQueryParameterValue")
	}
	return n, nil
}

// selected are the names in $select, or nil for all properties.
func (c *call) selected() ([]string, error) {
	text := strings.TrimSpace(c.query.Get("$select"))
	if text == "" || text == "*" {
		return nil, nil
	}
	names := strings.SplitN(text, ",", maxProperties+2)
	if len(names) > maxProperties {
		return nil, because("InvalidInput", "$select names too many properties.")
	}
	for i := range names {
		names[i] = strings.TrimSpace(names[i])
		if err := checkName(names[i]); err != nil {
			return nil, err
		}
	}
	return names, nil
}

func (c *call) listTables() (*response, error) {
	top, err := c.top()
	if err != nil {
		return nil, err
	}
	where, err := parseFilter(c.query.Get("$filter"))
	if err != nil {
		return nil, err
	}
	names, err := c.selected()
	if err != nil {
		return nil, err
	}
	if names != nil && !slices.Equal(names, []string{"TableName"}) {
		return nil, because("InvalidInput", "A table has only the property TableName.")
	}
	level, err := c.level()
	if err != nil {
		return nil, err
	}
	from, err := token(c.query, "NextTableName")
	if err != nil {
		return nil, err
	}
	rows, err := c.tx.Query("SELECT name FROM azure_tables WHERE name>=? ORDER BY name", from)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if where.matches(func(property string) (value, bool) { return value{edmString, name}, property == "TableName" }) {
			found = append(found, name)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return c.page(level, "Tables", top, len(found), func(i int) map[string]any { return c.describeTable(found[i], level) },
		func(i int, header http.Header) { header.Set("x-ms-continuation-NextTableName", continuation(found[i])) }), nil
}

func (c *call) describeTable(name string, level int) map[string]any {
	out := map[string]any{"TableName": name}
	if level == fullMetadata {
		link := "Tables('" + name + "')"
		out["odata.type"], out["odata.id"], out["odata.editLink"] = c.cfg.Account+".Tables", c.base.String()+"/"+link, link
	}
	return out
}

func (c *call) getTable() (*response, error) {
	level, err := c.level()
	if err != nil {
		return nil, err
	}
	_, name, err := c.find()
	if err != nil {
		return nil, err
	}
	return c.answer(200, level, "Tables/@Element", func() map[string]any { return c.describeTable(name, level) }, nil), nil
}

func (c *call) createTable() (*response, error) {
	var body struct {
		TableName string
		Type      string `json:"odata.type"`
	}
	if err := dataplane.Object(c.body, &body); err != nil {
		return nil, because("InvalidInput", "The body must be a JSON object with TableName only.")
	}
	if err := checkTableName(body.TableName); err != nil {
		return nil, err
	}
	if strings.EqualFold(body.TableName, "tables") {
		return nil, because("InvalidResourceName", "The table name is reserved.")
	}
	if err := c.addTable(body.TableName); err != nil {
		return nil, err
	}
	link := "Tables('" + body.TableName + "')"
	return c.created(link, "Tables/@Element", "", func(level int) map[string]any { return c.describeTable(body.TableName, level) })
}

func (c *call) deleteTable() (*response, error) {
	id, _, err := c.find()
	if err == nil {
		err = one(c.tx.Exec("DELETE FROM azure_tables WHERE id=?", id))
	}
	return &response{status: http.StatusNoContent}, err
}

func (c *call) listEntities() (*response, error) {
	top, err := c.top()
	if err != nil {
		return nil, err
	}
	where, err := parseFilter(c.query.Get("$filter"))
	if err != nil {
		return nil, err
	}
	names, err := c.selected()
	if err != nil {
		return nil, err
	}
	level, err := c.level()
	if err != nil {
		return nil, err
	}
	partition, err := token(c.query, "NextPartitionKey")
	if err != nil {
		return nil, err
	}
	row, err := token(c.query, "NextRowKey")
	if err != nil {
		return nil, err
	}
	id, name, err := c.find()
	if err != nil {
		return nil, err
	}
	var found []*entity
	size := int64(0)
	err = c.scan(id, partition, row, func(e *entity, bytes int64) (bool, error) {
		if !where.matches(e.get) {
			return true, nil
		}
		found = append(found, e)
		if size += bytes; len(found) > 1 && size > maxPageBytes {
			top = min(top, len(found)-1)
		}
		return len(found) <= top, nil
	})
	if err != nil {
		return nil, err
	}
	return c.page(level, name, top, len(found), func(i int) map[string]any { return c.describe(name, found[i], names, level) },
		func(i int, header http.Header) {
			header.Set("x-ms-continuation-NextPartitionKey", continuation(found[i].partition))
			header.Set("x-ms-continuation-NextRowKey", continuation(found[i].row))
		}), nil
}

func (c *call) getEntity() (*response, error) {
	names, err := c.selected()
	if err != nil {
		return nil, err
	}
	level, err := c.level()
	if err != nil {
		return nil, err
	}
	id, name, err := c.find()
	if err != nil {
		return nil, err
	}
	e, err := c.load(id)
	if err == nil && e == nil {
		err = refuse("ResourceNotFound")
	}
	if err != nil {
		return nil, err
	}
	return c.answer(200, level, name+"/@Element", func() map[string]any { return c.describe(name, e, names, level) }, http.Header{"Etag": {e.tag()}}), nil
}

func (c *call) insertEntity() (*response, error) {
	id, name, err := c.find()
	if err != nil {
		return nil, err
	}
	old, err := c.load(id)
	if err == nil && old != nil {
		err = refuse("EntityAlreadyExists")
	}
	if err == nil {
		err = c.save(id, &c.entity)
	}
	if err != nil {
		return nil, err
	}
	return c.created(link(name, &c.entity), name+"/@Element", c.tag(), func(level int) map[string]any { return c.describe(name, &c.entity, nil, level) })
}

// matching finds the entity of a change and checks If-Match. Without this
// header the entity can be missing.
func (c *call) matching(id int64) (*entity, error) {
	old, err := c.load(id)
	if err != nil {
		return nil, err
	}
	match := c.header.Get("If-Match")
	switch {
	case match != "" && old == nil:
		return nil, refuse("ResourceNotFound")
	case match != "" && match != "*" && match != old.tag():
		return nil, refuse("UpdateConditionNotSatisfied")
	}
	return old, nil
}

// updateEntity replaces an entity with PUT and merges into it with PATCH.
// Without If-Match it inserts an entity that does not exist.
func (c *call) updateEntity() (*response, error) {
	id, _, err := c.find()
	if err != nil {
		return nil, err
	}
	old, err := c.matching(id)
	if err != nil {
		return nil, err
	}
	if old != nil && c.method != http.MethodPut {
		for name, v := range old.properties {
			if _, given := c.properties[name]; !given {
				c.properties[name] = v
			}
		}
	}
	if err := c.save(id, &c.entity); err != nil {
		return nil, err
	}
	return &response{status: http.StatusNoContent, header: http.Header{"Etag": {c.tag()}}}, nil
}

func (c *call) deleteEntity() (*response, error) {
	if c.header.Get("If-Match") == "" {
		return nil, because("MissingRequiredHeader", "The header If-Match is required to delete an entity.")
	}
	id, _, err := c.find()
	if err != nil {
		return nil, err
	}
	if _, err := c.matching(id); err != nil {
		return nil, err
	}
	err = one(c.tx.Exec("DELETE FROM azure_table_entities WHERE table_id=? AND partition_key=? AND row_key=?", id, c.partition, c.row))
	return &response{status: http.StatusNoContent}, err
}
