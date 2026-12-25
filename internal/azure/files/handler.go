// Package files serves the data plane of Azure Files: shares, directories and
// files with ranges, leases, renames and copies in one storage account that the
// host configures. Only the configured local owner may call it. No shared key,
// shared access signature, Microsoft Entra token or role is checked.
package files

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// APIVersion is the newest version of the protocol that is served.
const APIVersion = "2026-10-06"

// The versions with which something changed that the simulator serves.
const (
	createWithContent = "2026-02-06"
	pagedRanges       = "2026-10-06"
)

var versions = []string{"2022-11-02", "2023-01-03", "2023-05-03", "2023-08-03", "2023-11-03", "2024-05-04", "2024-08-04", "2024-11-04", "2025-01-05",
	"2025-05-05", "2025-07-05", "2025-11-05", createWithContent, "2026-04-06", "2026-06-06", APIVersion}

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
		err = errors.New("Azure Files needs an account and an environment")
	}
	if err == nil {
		err = initialize(db, cfg)
	}
	return &Handler{db, cfg}, err
}

// call is one request.
type call struct {
	*http.Request
	h         *Handler
	tx        *sql.Tx
	base      *url.URL // the account
	query     url.Values
	version   string
	body      []byte
	now       int64
	share     string
	names     []string // the path below the share
	directory bool     // the operation is one on a directory
}

// The kinds of resources. They say what the path of an operation is.
const (
	onAccount   = "/"
	onShare     = "/{share}"
	onDirectory = "/{share}/{directory}"
	onFile      = "/{share}/{file}"
)

type operation struct {
	dataplane.Operation
	on, restype, comp string
	headers           []string // x-ms- headers without the prefix, besides the common ones
	run               func(*call) (*response, error)
}

var needed = map[string]string{"x-ms-version": APIVersion}

func op(id, method, on, comp string, query, headers []string, more map[string]string, run func(*call) (*response, error)) operation {
	restype := map[string]string{onShare: "share", onDirectory: "directory"}[on]
	path, separator := on, "?"
	for _, part := range [][2]string{{"restype", restype}, {"comp", comp}} {
		if part[1] != "" {
			path, separator = path+separator+part[0]+"="+part[1], "&"
		}
	}
	example := map[string]string{}
	for name, value := range needed {
		example[name] = value
	}
	for name, value := range more {
		example[name] = value
	}
	return operation{dataplane.Operation{ID: id, Method: method, Path: path, Query: query, Headers: example}, on, restype, comp, headers, run}
}

var (
	listing    = []string{"prefix", "marker", "maxresults", "include"}
	times      = []string{"file-creation-time", "file-last-write-time", "file-change-time", "file-attributes", "file-permission"}
	meta       = []string{"meta-"}
	leased     = []string{"lease-id"}
	quota      = []string{"share-quota", "access-tier"}
	renaming   = slices.Concat(times, meta, []string{"file-rename-source", "file-rename-replace-if-exists", "file-rename-ignore-readonly", "source-lease-id", "destination-lease-id", "source-allow-trailing-dot"})
	describing = []string{"content-type", "content-encoding", "content-language", "content-disposition", "cache-control", "content-md5"}
	copying    = slices.Concat(times, meta, leased, []string{"copy-source", "file-permission-copy-mode", "file-copy-ignore-readonly", "file-copy-set-archive", "source-allow-trailing-dot"})
)

var operations = []operation{
	op("Service_ListSharesSegment", "GET", onAccount, "list", listing, nil, nil, (*call).listShares),
	op("Share_Create", "PUT", onShare, "", nil, slices.Concat(quota, meta, []string{"enabled-protocols"}), nil, (*call).createShare),
	op("Share_GetProperties", "GET", onShare, "", nil, nil, nil, (*call).getShare),
	op("Share_Delete", "DELETE", onShare, "", nil, nil, nil, (*call).deleteShare),
	op("Share_SetProperties", "PUT", onShare, "properties", nil, quota, map[string]string{"x-ms-share-quota": "10"}, (*call).setShare),
	op("Share_SetMetadata", "PUT", onShare, "metadata", nil, meta, map[string]string{"x-ms-meta-team": "sales"}, (*call).setShareMetadata),
	op("Share_GetStatistics", "GET", onShare, "stats", nil, nil, nil, (*call).statistics),
	op("Directory_Create", "PUT", onDirectory, "", nil, slices.Concat(times, meta, []string{"file-property-semantics"}), nil, (*call).createDirectory),
	op("Directory_GetProperties", "GET", onDirectory, "", nil, nil, nil, (*call).getProperties),
	op("Directory_Delete", "DELETE", onDirectory, "", nil, nil, nil, (*call).deleteEntry),
	op("Directory_SetProperties", "PUT", onDirectory, "properties", nil, times, nil, (*call).setProperties),
	op("Directory_SetMetadata", "PUT", onDirectory, "metadata", nil, meta, map[string]string{"x-ms-meta-team": "sales"}, (*call).setMetadata),
	op("Directory_ListFilesAndDirectoriesSegment", "GET", onDirectory, "list", listing, []string{"file-extended-info"}, nil, (*call).list),
	op("Directory_Rename", "PUT", onDirectory, "rename", nil, renaming, map[string]string{"x-ms-file-rename-source": ""}, (*call).rename),
	op("File_Create", "PUT", onFile, "", nil, slices.Concat(times, meta, leased, describing, []string{"type", "content-length", "file-property-semantics"}), map[string]string{"x-ms-type": "file", "x-ms-content-length": "1024"}, (*call).createFile),
	op("File_Download", "GET", onFile, "", nil, []string{"range", "range-get-content-md5", "lease-id"}, nil, (*call).download),
	op("File_GetProperties", "HEAD", onFile, "", nil, leased, nil, (*call).getProperties),
	op("File_Delete", "DELETE", onFile, "", nil, leased, nil, (*call).deleteEntry),
	op("File_SetHttpHeaders", "PUT", onFile, "properties", nil, slices.Concat(times, leased, describing, []string{"content-length"}), map[string]string{"x-ms-content-type": "text/plain"}, (*call).setProperties),
	op("File_SetMetadata", "PUT", onFile, "metadata", nil, slices.Concat(meta, leased), map[string]string{"x-ms-meta-team": "sales"}, (*call).setMetadata),
	op("File_UploadRange", "PUT", onFile, "range", nil, []string{"range", "write", "lease-id", "file-last-write-time"}, map[string]string{"x-ms-write": "update", "x-ms-range": "bytes=0-4"}, (*call).putRange),
	op("File_GetRangeList", "GET", onFile, "rangelist", []string{"marker", "maxresults"}, []string{"range", "lease-id"}, nil, (*call).listRanges),
	op("File_AcquireLease", "PUT", onFile, "lease", nil, []string{"lease-action", "lease-duration", "lease-id", "proposed-lease-id"}, map[string]string{"x-ms-lease-action": "acquire", "x-ms-lease-duration": "-1"}, (*call).lease),
	op("File_Rename", "PUT", onFile, "rename", nil, append(slices.Clone(renaming), "content-type"), map[string]string{"x-ms-file-rename-source": ""}, (*call).rename),
}

// startCopy has the same address as File_Create, and is only told from it by a
// header. The API reference has one operation for an address.
var startCopy = op("File_StartCopy", "PUT", onFile, "", nil, copying, nil, (*call).copyFile)

// Reference is the OpenAPI document of the operations of the account.
func Reference(base, account string) map[string]any {
	list := make([]dataplane.Operation, 0, len(operations))
	for _, o := range operations {
		if o.ID == "File_UploadRange" {
			o.Body, o.Media = "Hello", "application/octet-stream"
		}
		list = append(list, o.Operation)
	}
	return dataplane.Reference("Azure Files", APIVersion, base+"/"+account,
		"{directory} and {file} are paths with slashes. Create File (PUT) with the header x-ms-copy-source, the URL of a file, copies that file. The header x-ms-lease-action is acquire, change, release or break.", list)
}

// Operations are the names of the operations in the official specification.
func Operations() []string {
	names := []string{startCopy.ID, "File_ReleaseLease", "File_ChangeLease", "File_BreakLease"}
	for _, o := range operations {
		names = append(names, o.ID)
	}
	slices.Sort(names)
	return names
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	version := r.Header.Get("x-ms-version")
	out, err := h.serve(r, version)
	if err != nil {
		out = refusal(err)
	}
	header := w.Header()
	for name, values := range out.header {
		header[name] = values
	}
	if !slices.Contains(versions, version) {
		version = APIVersion
	}
	header.Set("x-ms-version", version)
	header.Set("x-ms-request-id", newID())
	if id := r.Header.Get("x-ms-client-request-id"); id != "" && len(id) <= 1024 {
		header.Set("x-ms-client-request-id", id)
	}
	w.WriteHeader(out.status)
	if r.Method == http.MethodHead {
		return
	}
	if out.content != nil {
		err = h.send(r.Context(), w, out.content)
	} else {
		_, err = w.Write(out.body)
	}
	if err != nil {
		panic(http.ErrAbortHandler) // only the missing end can show that the answer is not whole
	}
}

func (h *Handler) serve(r *http.Request, version string) (*response, error) {
	switch h.cfg.Refused(r) {
	case http.StatusUnauthorized:
		return nil, refuse("NoAuthenticationInformation")
	case http.StatusForbidden:
		return nil, refuse("AuthorizationFailure")
	}
	if !slices.Contains(versions, version) {
		return nil, because("InvalidHeaderValue", "The header x-ms-version must be a version from %s to %s.", versions[0], APIVersion)
	}
	account, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if account != h.cfg.Account {
		return nil, refuse("ResourceNotFound")
	}
	c := &call{Request: r, h: h, base: outside(r, path), version: version, now: ticks(h.cfg.Now())}
	o, err := c.route(path)
	if err != nil {
		return nil, err
	}
	c.body, err = dataplane.Body(r, maxRange)
	if errors.Is(err, dataplane.ErrTooLarge) {
		err = refuse("RequestBodyTooLarge")
	}
	if err != nil {
		return nil, err
	}
	if len(c.body) > 0 && o.ID != "File_UploadRange" && o.ID != "File_Create" {
		return nil, because("InvalidInput", "This operation has no request body.")
	}
	if c.tx, err = h.db.BeginTx(r.Context(), nil); err != nil {
		return nil, err
	}
	defer func() { _ = c.tx.Rollback() }()
	out, err := o.run(c)
	if err != nil {
		return nil, err
	}
	if err := c.tx.Commit(); err != nil {
		return nil, err
	}
	return c.finish(out)
}

// The parameters and values of official operations that do not exist here.
var unsupported = []string{"sharesnapshot", "prevsharesnapshot", "copyid"}

// route finds the operation of the request, and checks its address, query and
// headers.
func (c *call) route(path string) (*operation, error) {
	query, err := url.ParseQuery(c.URL.RawQuery)
	if err != nil {
		return nil, refuse("InvalidQueryParameterValue")
	}
	c.query = query
	restype, comp := query.Get("restype"), query.Get("comp")
	name, below, _ := strings.Cut(path, "/")
	c.share, c.directory = name, restype == "directory"
	on := onAccount
	switch {
	case name != "" && restype == "share" && below == "":
		on = onShare
	case name != "" && c.directory:
		on = onDirectory
	case below != "" && restype == "":
		on = onFile
	case name != "" || restype != "":
		return nil, because("NotImplemented", "The simulator does not serve this address and restype. A share has restype=share, a directory restype=directory, and a file none.")
	}
	method := c.Method
	if method == http.MethodHead && on != onFile {
		method = http.MethodGet
	}
	i := slices.IndexFunc(operations, func(o operation) bool { return o.on == on && o.comp == comp && o.Method == method })
	if i < 0 {
		if slices.ContainsFunc(operations, func(o operation) bool { return o.on == on && o.comp == comp }) {
			return nil, refuse("UnsupportedHttpVerb")
		}
		return nil, refuse("NotImplemented")
	}
	o := &operations[i]
	if o.ID == "File_Create" && c.Header.Get("x-ms-copy-source") != "" {
		o = &startCopy
	}
	for name, values := range query {
		switch {
		case slices.Contains(unsupported, name):
			return nil, because("NotImplemented", "The simulator has no snapshots and no pending copies.")
		case len(values) != 1 || name != "restype" && name != "comp" && name != "timeout" && !slices.Contains(o.Query, name):
			return nil, refuse("UnsupportedQueryParameter")
		}
	}
	if text, sent := query["timeout"]; sent {
		if _, err := number("InvalidQueryParameterValue", "timeout", text[0], 1, 1<<31); err != nil {
			return nil, err
		}
	}
	if err := c.checkHeaders(o); err != nil {
		return nil, err
	}
	if on != onAccount && (len(name) < 3 || len(name) > 63 || !shareForm.MatchString(name)) {
		return nil, refuse("InvalidResourceName")
	}
	dots, err := c.flag("x-ms-allow-trailing-dot")
	if err == nil {
		c.names, err = components(below, dots)
	}
	return o, err
}

var commonHeaders = []string{"version", "date", "client-request-id", "file-request-intent", "allow-trailing-dot"}

func (c *call) checkHeaders(o *operation) error {
	for header, values := range c.Header {
		header = strings.ToLower(header)
		if strings.HasPrefix(header, "if-") {
			return because("UnsupportedHeader", "Azure Files has no conditional requests; the header %.40q is not supported.", header)
		}
		name, special := strings.CutPrefix(header, "x-ms-")
		if !special {
			continue
		}
		if strings.HasPrefix(name, "meta-") {
			name = "meta-"
		} else if len(values) != 1 {
			return because("InvalidHeaderValue", "The header %.40q appears more than once.", header)
		}
		if !slices.Contains(commonHeaders, name) && !slices.Contains(o.headers, name) {
			return because("NotImplemented", "The simulator does not support the header %.60q in this operation.", header)
		}
	}
	return nil
}
