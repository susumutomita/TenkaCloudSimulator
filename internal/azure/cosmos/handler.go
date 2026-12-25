// Package cosmos serves the data plane of Azure Cosmos DB for NoSQL: documents
// with partition keys, entity tags and lifetimes, and queries in the query
// language. The accounts, databases and containers are resources of the resource
// catalog. Only the configured local owner may call it. No key, resource token,
// Microsoft Entra token or role is checked.
package cosmos

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// APIVersion is the version of the protocol that the documentation describes
// last. The official clients send a later one.
const APIVersion = "2018-12-31"

// The types of the resources in the resource catalog.
const (
	ResourceType  = "Microsoft.DocumentDB/databaseAccounts"
	databaseType  = ResourceType + "/sqlDatabases"
	containerType = databaseType + "/containers"
)

// Config names the owner, and how the resources are found in the resource
// catalog.
type Config = dataplane.Config

// Handler serves the accounts below "/<account>/".
type Handler struct {
	db      *sql.DB
	cfg     Config
	queries chan struct{} // a place for each query that runs
	work    int           // the steps of a query for a page
}

// New creates the tables of the service. The tables of the resource catalog
// must exist.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	cfg, err := cfg.Ready(db)
	if err == nil && (cfg.Resource == nil || cfg.Below == nil) {
		err = errors.New("Azure Cosmos DB needs the resource catalog")
	}
	if err == nil {
		_, err = db.Exec(schema)
	}
	return &Handler{db, cfg, make(chan struct{}, maxQueries), maxWork}, err
}

// item is a resource of the resource catalog. members are what a client sees
// of a database or a container.
type item struct {
	key     string
	members map[string]any
}

func (i item) text(name string) string {
	text, _ := i.members[name].(string)
	return text
}

// call is one request.
type call struct {
	*Handler
	ctx                 context.Context
	tx                  *sql.Tx
	base                string // the URL of the account
	kind                string // the path of the operation
	names               []string
	header              http.Header
	body                []byte
	key                 string // of the account
	account             map[string]any
	database, container item

	document *document // that the body holds
	query    *request
}

// operation is one operation of the protocol. prepare reads the body, and run
// works in a transaction.
type operation struct {
	dataplane.Operation
	prepare func(*call) error
	run     func(*call) (*response, error)
}

const (
	pathAccount    = "/"
	pathDatabases  = "/dbs"
	pathDatabase   = "/dbs/{db-id}"
	pathContainers = "/dbs/{db-id}/colls"
	pathContainer  = "/dbs/{db-id}/colls/{coll-id}"
	pathRanges     = "/dbs/{db-id}/colls/{coll-id}/pkranges"
	pathDocuments  = "/dbs/{db-id}/colls/{coll-id}/docs"
	pathDocument   = "/dbs/{db-id}/colls/{coll-id}/docs/{doc-id}"
	// pathQuery differs from pathDocuments only in the API reference, which has
	// one operation for a method and a path. Both paths are served alike.
	pathQuery = pathDocuments + "/"
)

var (
	partitioned   = map[string]string{"x-ms-documentdb-partitionkey": `["Seattle"]`}
	asQuery       = map[string]string{"x-ms-documentdb-isquery": "True", "x-ms-documentdb-query-enablecrosspartition": "True"}
	example       = map[string]any{"id": "order-1", "city": "Seattle", "total": 12.5, "lines": []any{map[string]any{"sku": "A1", "count": 2}}}
	queryExample  = map[string]any{"query": "SELECT c.id, c.total FROM c WHERE c.total > @least ORDER BY c.total DESC", "parameters": []any{map[string]any{"name": "@least", "value": 10}}}
	queryDocument = operation{dataplane.Operation{ID: "Query Documents", Method: "POST", Path: pathQuery, Headers: asQuery, Body: queryExample, Media: queryMedia}, (*call).readQuery, (*call).runQuery}
)

// The names are the titles of the operations in the documentation.
var operations = []operation{
	{dataplane.Operation{ID: "Get Database Account", Method: "GET", Path: pathAccount}, nil, (*call).getAccount},
	{dataplane.Operation{ID: "List Databases", Method: "GET", Path: pathDatabases}, nil, (*call).listDatabases},
	{dataplane.Operation{ID: "Get a Database", Method: "GET", Path: pathDatabase}, nil, (*call).getDatabase},
	{dataplane.Operation{ID: "List Collections", Method: "GET", Path: pathContainers}, nil, (*call).listContainers},
	{dataplane.Operation{ID: "Get a Collection", Method: "GET", Path: pathContainer}, nil, (*call).getContainer},
	{dataplane.Operation{ID: "Get Partition Key Ranges", Method: "GET", Path: pathRanges}, nil, (*call).listRanges},
	{dataplane.Operation{ID: "Create a Document", Method: "POST", Path: pathDocuments, Headers: partitioned, Body: example}, (*call).readDocument, (*call).createDocument},
	{dataplane.Operation{ID: "List Documents", Method: "GET", Path: pathDocuments}, nil, (*call).listDocuments},
	{dataplane.Operation{ID: "Get a Document", Method: "GET", Path: pathDocument, Headers: partitioned}, nil, (*call).getDocument},
	{dataplane.Operation{ID: "Replace a Document", Method: "PUT", Path: pathDocument, Headers: partitioned, Body: example}, (*call).readDocument, (*call).replaceDocument},
	{dataplane.Operation{ID: "Delete a Document", Method: "DELETE", Path: pathDocument, Headers: partitioned}, nil, (*call).deleteDocument},
}

// Reference is the OpenAPI document of the operations of an account.
func Reference(base string) map[string]any {
	list := []dataplane.Operation{queryDocument.Operation}
	for _, o := range operations {
		list = append(list, o.Operation)
	}
	return dataplane.Reference("Azure Cosmos DB for NoSQL", APIVersion, base+"/{account}",
		"Create the account, the database and the container with Azure Resource Manager. Send no Authorization header.", list)
}

// Operations are the names of the operations.
func Operations() []string {
	names := []string{queryDocument.ID}
	for _, o := range operations {
		names = append(names, o.ID)
	}
	return names
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	out, err := h.serve(r)
	if err != nil {
		out = refusal(err)
	}
	for name, values := range out.header {
		w.Header()[name] = values
	}
	if len(out.body) > 0 {
		w.Header().Set("Content-Type", "application/json")
	}
	activity := r.Header.Get("x-ms-activity-id")
	if len(activity) != 36 {
		activity = newID()
	}
	w.Header().Set("x-ms-activity-id", activity)
	w.WriteHeader(out.status)
	_, _ = w.Write(out.body)
}

func (h *Handler) serve(r *http.Request) (*response, error) {
	switch h.cfg.Refused(r) {
	case http.StatusUnauthorized:
		return nil, because("Unauthorized", "The request has no valid access token of the simulator.")
	case http.StatusForbidden:
		return nil, because("Forbidden", "Only the configured local Azure owner may use Azure Cosmos DB accounts.")
	}
	account, path, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	c := &call{Handler: h, ctx: r.Context(), base: outside(r, path), header: r.Header}
	operation, err := c.find(r.Method, path)
	if err != nil {
		return nil, err
	}
	if r.URL.RawQuery != "" {
		return nil, bad("The operations have no query parameters.")
	}
	if err := c.checkHeaders(); err != nil {
		return nil, err
	}
	c.body, err = dataplane.Body(r, maxRequest)
	if errors.Is(err, dataplane.ErrTooLarge) {
		err = because("RequestEntityTooLarge", "The request is larger than 2 MiB.")
	}
	if err == nil && operation.prepare != nil {
		err = operation.prepare(c)
	}
	if err != nil {
		return nil, err
	}
	if c.tx, err = h.db.BeginTx(c.ctx, nil); err != nil {
		return nil, err
	}
	defer c.tx.Rollback()
	out, err := c.run(account, operation)
	if err != nil {
		return nil, err
	}
	if err := c.tx.Commit(); err != nil {
		return nil, err
	}
	if out.after != nil {
		err = out.after(out)
	}
	return out, err
}

// notHere tells how to do what the data plane of Azure can do and this one
// does not.
const notHere = "Create, change and delete databases and containers with Azure Resource Manager, as with azure-mgmt-cosmosdb or Terraform. The data plane of the simulator only reads them."

// find finds the operation of a path below the account, and the names in it.
func (c *call) find(method, path string) (*operation, error) {
	path = strings.TrimSuffix(path, "/")
	parts := []string{}
	if path != "" {
		parts = strings.Split(path, "/")
	}
	for i, part := range parts {
		name, err := url.PathUnescape(part)
		if err != nil || name == "" || !utf8.ValidString(name) {
			return nil, bad("The path has an empty or invalid part.")
		}
		parts[i] = name
		if i%2 == 1 {
			c.names = append(c.names, name)
		}
	}
	for _, o := range operations {
		if matches(o.Path, parts) {
			c.kind = o.Path
		}
	}
	if method == http.MethodPost && c.kind == pathDocuments && c.header.Get("x-ms-documentdb-isquery") != "" {
		if asked, err := flag(c.header, "x-ms-documentdb-isquery"); asked || err != nil {
			return &queryDocument, err
		}
	}
	at := slices.IndexFunc(operations, func(o operation) bool { return o.Path == c.kind && o.Method == method })
	switch {
	case at >= 0:
		return &operations[at], nil
	case c.kind == "":
		return nil, because("NotImplemented", "The simulator has only accounts, databases, containers, partition key ranges and documents.")
	case c.kind == pathDocument && method == http.MethodPatch:
		return nil, because("NotImplemented", "The simulator does not patch documents. Read the document and replace it.")
	case c.kind != pathDocuments && c.kind != pathDocument && c.kind != pathRanges && c.kind != pathAccount:
		return nil, because("NotImplemented", notHere)
	}
	return nil, because("MethodNotAllowed", "The resource does not have this method.")
}

// matches tells whether the parts of a path are those of a path with names in
// braces.
func matches(pattern string, parts []string) bool {
	wanted := strings.FieldsFunc(pattern, func(r rune) bool { return r == '/' })
	return slices.EqualFunc(wanted, parts, func(want, part string) bool { return want[0] == '{' || want == part })
}

// run finds the resources that the path names, and does the operation.
func (c *call) run(name string, operation *operation) (*response, error) {
	key, document, err := c.cfg.Resource(c.tx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, because("NotFound", "The account does not exist.")
	}
	if err != nil {
		return nil, err
	}
	c.key, c.account = key, document
	if err := c.reachable(); err != nil {
		return nil, err
	}
	if err := c.checkConsistency(); err != nil {
		return nil, err
	}
	if len(c.names) > 0 {
		if c.database, err = c.one(key, databaseType, c.names[0]); err != nil {
			return nil, err
		}
	}
	if len(c.names) > 1 {
		if c.container, err = c.one(c.database.key, containerType, c.names[1]); err != nil {
			return nil, err
		}
		if rid := c.header.Get("x-ms-cosmos-intended-collection-rid"); rid != "" && rid != c.container.text("_rid") {
			return nil, &problem{code: "BadRequest", text: "The container was deleted and created again. Read it again.", substatus: ridMismatch}
		}
		if err := c.expire(); err != nil {
			return nil, err
		}
	}
	return operation.run(c)
}

func (c *call) property(name string) any {
	properties, _ := c.account["properties"].(map[string]any)
	return properties[name]
}

// reachable refuses an account that does not serve the public endpoint or this
// protocol. The simulator has no private endpoint, and no rule can name a local
// address.
func (c *call) reachable() error {
	private, _ := dataplane.Network(c.account)
	rules, _ := c.property("ipRules").([]any)
	if private || len(rules) > 0 || c.property("isVirtualNetworkFilterEnabled") == true {
		return because("Forbidden", "The network settings of the account shut out every caller of the simulator.")
	}
	if kind, _ := c.account["kind"].(string); kind != "" && !strings.EqualFold(kind, "GlobalDocumentDB") {
		return because("NotImplemented", "The simulator serves only the API for NoSQL.")
	}
	return nil
}

func (c *call) consistency() string {
	policy, _ := c.property("consistencyPolicy").(map[string]any)
	level, _ := policy["defaultConsistencyLevel"].(string)
	if level == "" {
		level = "Session"
	}
	return level
}

// below are the databases of an account or the containers of a database. Names
// are compared with their case, as in Azure, although a resource ID has none.
func (c *call) below(parent, kind, name string) ([]item, error) {
	found := []item{}
	err := c.cfg.Below(c.tx, parent, kind, name, func(key string, document map[string]any) {
		properties, _ := document["properties"].(map[string]any)
		members, _ := properties["resource"].(map[string]any)
		if members != nil && (name == "" || members["id"] == name) {
			delete(members, "createMode") // a setting of the management plane
			found = append(found, item{key, members})
		}
	})
	return found, err
}

func (c *call) one(parent, kind, name string) (item, error) {
	found, err := c.below(parent, kind, name)
	if err == nil && len(found) == 0 {
		err = because("NotFound", "The database or the container does not exist.")
	}
	if err != nil {
		return item{}, err
	}
	return found[0], nil
}

func (c *call) getAccount() (*response, error) {
	name, _ := c.account["name"].(string)
	region := ""
	locations, _ := c.property("locations").([]any)
	for _, l := range locations {
		if l, _ := l.(map[string]any); l["failoverPriority"] == int64(0) {
			region, _ = l["locationName"].(string)
		}
	}
	// There is one endpoint, also for an account with more regions.
	here := []any{map[string]any{"name": region, "databaseAccountEndpoint": c.base + "/"}}
	return answer(http.StatusOK, "", map[string]any{"_self": "", "id": name, "_rid": name, "_dbs": "//dbs/",
		"writableLocations": here, "readableLocations": here, "enableMultipleWriteLocations": false,
		"userConsistencyPolicy": map[string]any{"defaultConsistencyLevel": c.consistency()}})
}

func (c *call) describeDatabase(d item) map[string]any {
	d.members["_self"] = "dbs/" + d.text("_rid") + "/"
	return d.members
}

func (c *call) describeContainer(i item) map[string]any {
	i.members["_self"] = "dbs/" + c.database.text("_rid") + "/colls/" + i.text("_rid") + "/"
	for _, name := range []string{"docs", "sprocs", "triggers", "udfs", "conflicts"} {
		i.members["_"+name] = name + "/"
	}
	return i.members
}

func (c *call) getDatabase() (*response, error) {
	return answer(http.StatusOK, c.database.text("_etag"), c.describeDatabase(c.database))
}

func (c *call) getContainer() (*response, error) {
	return answer(http.StatusOK, c.container.text("_etag"), c.describeContainer(c.container))
}

// listAll answers with all resources below a parent on one page. Their number
// is small.
func (c *call) listAll(parent, kind, rid, member string, describe func(item) map[string]any) (*response, error) {
	found, err := c.below(parent, kind, "")
	if err != nil {
		return nil, err
	}
	items := [][]byte{}
	for _, i := range found {
		data, err := json.Marshal(describe(i))
		if err != nil {
			return nil, err
		}
		items = append(items, data)
	}
	return list(rid, member, items, nil), nil
}

func (c *call) listDatabases() (*response, error) {
	return c.listAll(c.key, databaseType, "", "Databases", c.describeDatabase)
}

func (c *call) listContainers() (*response, error) {
	return c.listAll(c.database.key, containerType, c.database.text("_rid"), "DocumentCollections", c.describeContainer)
}

// listRanges answers with the one range of the container. A client reads the
// list as a feed of changes until there is none.
func (c *call) listRanges() (*response, error) {
	const tag = `"0"`
	if c.header.Get("If-None-Match") == tag {
		return &response{status: http.StatusNotModified, header: http.Header{"Etag": {tag}}}, nil
	}
	rid := c.container.text("_rid")
	id := documentRID(rid, 0)
	data, err := json.Marshal(map[string]any{"_rid": id, "id": "0", "_etag": tag, "minInclusive": "", "maxExclusive": "FF",
		"_self": "dbs/" + c.database.text("_rid") + "/colls/" + rid + "/pkranges/" + id + "/", "_ts": c.container.members["_ts"]})
	out := list(rid, "PartitionKeyRanges", [][]byte{data}, nil)
	out.header.Set("etag", tag)
	return out, err
}
