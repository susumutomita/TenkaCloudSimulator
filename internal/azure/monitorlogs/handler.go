// Package monitorlogs serves the two data planes of Azure Monitor Logs: the Logs
// Ingestion API, which takes records for a data collection rule, and the query
// API, which answers Kusto queries over the tables of a workspace. The rules, the
// workspaces and the tables are in the resource catalog. Only the configured
// local owner may call it. No Microsoft Entra token or role is checked.
package monitorlogs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/arm"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/kusto"
)

// The served versions of the two protocols.
const (
	IngestionVersion = "2023-01-01"
	QueryVersion     = "v1"
)

// Config names the owner and the catalog that holds the rules and the tables.
type Config struct {
	dataplane.Config
	Catalog *arm.Engine
}

// Handler serves both data planes.
type Handler struct {
	db  *sql.DB
	cfg Config
	// computing has a place for each request that computes at the same time.
	computing chan struct{}
}

// New creates the table. The tables of the resource catalog must exist.
func New(db *sql.DB, cfg Config) (*Handler, error) {
	var err error
	cfg.Config, err = cfg.Ready(db)
	if err == nil && cfg.Catalog == nil {
		err = errors.New("the tables of Azure Monitor Logs are in the resource catalog")
	}
	if err == nil {
		_, err = db.Exec(schema)
	}
	if err == nil {
		_, err = db.Exec(expire, kusto.TimeOf(cfg.Now()))
	}
	return &Handler{db, cfg, make(chan struct{}, maxComputing)}, err
}

// failure is an answer other than success.
type failure struct {
	status        int
	code, message string
	inner         map[string]any
}

func (f *failure) Error() string { return f.code + ": " + f.message }

func fail(status int, code, format string, args ...any) error {
	return &failure{status: status, code: code, message: fmt.Sprintf(format, args...)}
}

// failureOf turns an error into an answer. That of the storage keeps its text to
// itself, and is never "not found".
func failureOf(err error) *failure {
	var f *failure
	var q *kusto.Error
	switch {
	case errors.As(err, &f):
		return f
	case errors.As(err, &q):
		code := "SemanticError"
		if q.Syntax {
			code = "SyntaxError"
		}
		return &failure{status: 400, code: "BadArgumentError", message: "The request had some invalid properties",
			inner: map[string]any{"code": code, "message": q.Error(), "line": q.Line, "pos": q.Column}}
	case errors.Is(err, kusto.ErrWork), errors.Is(err, kusto.ErrMemory), errors.Is(err, kusto.ErrNested):
		return &failure{status: 400, code: "BadArgumentError", message: "The request had some invalid properties",
			inner: map[string]any{"code": "LimitExceeded", "message": err.Error()}}
	case errors.Is(err, dataplane.ErrTooLarge):
		return &failure{status: 413, code: "ContentLengthLimitExceeded", message: "The request body is too large."}
	case errors.Is(err, context.DeadlineExceeded):
		return &failure{status: 504, code: "GatewayTimeout", message: fmt.Sprintf("The request took longer than it may: %s in the simulator, or the shorter wait of the header Prefer.", maxTime)}
	}
	return &failure{status: 500, code: "InternalServerError", message: "Local storage operation failed."}
}

// request is one operation. The names are the parts of the path that stand for
// the names in braces.
type request struct {
	*operation
	*http.Request
	names []string
	query url.Values
	body  []byte
	now   time.Time
}

type operation struct {
	dataplane.Operation
	limit int64 // of the body
	run   func(*Handler, *request) ([]byte, error)
}

var (
	queryExample  = map[string]any{"query": "MyTable_CL | where TimeGenerated > ago(1h) | summarize count() by Message", "timespan": "P1D"}
	recordExample = []any{map[string]any{"TimeGenerated": "2026-01-01T00:00:00Z", "Message": "started"}}
)

// operations are the operations by their names in the official specifications.
var operations = []operation{
	{dataplane.Operation{ID: "Upload", Method: "POST", Path: "/dataCollectionRules/{ruleId}/streams/{stream}", Query: []string{"api-version"}, Body: recordExample}, maxUpload, (*Handler).upload},
	{dataplane.Operation{ID: "Query_Get", Method: "GET", Path: "/v1/workspaces/{workspaceId}/query", Query: []string{"query", "timespan"}}, 0, (*Handler).answer},
	{dataplane.Operation{ID: "Query_Execute", Method: "POST", Path: "/v1/workspaces/{workspaceId}/query", Body: queryExample}, maxQuery, (*Handler).answer},
	{dataplane.Operation{ID: "Metadata_Get", Method: "GET", Path: "/v1/workspaces/{workspaceId}/metadata"}, 0, (*Handler).metadata},
	{dataplane.Operation{ID: "Metadata_Post", Method: "POST", Path: "/v1/workspaces/{workspaceId}/metadata"}, 0, (*Handler).metadata},
	{dataplane.Operation{ID: "Query_Batch", Method: "POST", Path: "/v1/$batch"}, 0, nil},
}

// Reference is the OpenAPI document of the operations below base.
func Reference(base string) map[string]any {
	list := []dataplane.Operation{}
	for _, o := range operations {
		if o.run != nil {
			list = append(list, o.Operation)
		}
	}
	return dataplane.Reference("Azure Monitor Logs", IngestionVersion, base,
		"Create a Log Analytics workspace, a table and a data collection rule through Azure Resource Manager first. {ruleId} is properties.immutableId of the rule and needs api-version="+IngestionVersion+
			"; {workspaceId} is properties.customerId of the workspace. Use dummy records only.", list)
}

// Operations are the names of the served operations.
func Operations() []string {
	names := []string{}
	for _, o := range operations {
		if o.run != nil {
			names = append(names, o.ID)
		}
	}
	return names
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	out, err := h.serve(r)
	status := http.StatusOK
	switch {
	case err != nil:
		f := failureOf(err)
		body := map[string]any{"code": f.code, "message": f.message}
		if f.inner != nil {
			body["innererror"] = f.inner
		}
		header.Set("x-ms-error-code", f.code)
		status = f.status
		out, _ = json.Marshal(map[string]any{"error": body})
	case out == nil:
		status = http.StatusNoContent
	}
	if out != nil {
		header.Set("Content-Type", "application/json; charset=utf-8")
	}
	w.WriteHeader(status)
	_, _ = w.Write(out)
}

func (h *Handler) serve(r *http.Request) ([]byte, error) {
	switch h.cfg.Refused(r) {
	case http.StatusUnauthorized:
		return nil, fail(401, "AuthenticationFailed", "Sign in as the configured local Azure owner.")
	case http.StatusForbidden:
		return nil, fail(403, "InsufficientAccessError", "Only the configured local Azure owner may use Azure Monitor Logs.")
	}
	q, err := route(r)
	if err != nil {
		return nil, err
	}
	if q.body, err = dataplane.Body(r, q.limit); err != nil {
		return nil, err
	}
	if len(q.body) > 0 && !strings.Contains(r.Header.Get("Content-Type"), "json") {
		return nil, fail(415, "UnsupportedMediaType", "The request body must be JSON.")
	}
	q.now = h.cfg.Now()
	return q.run(h, q)
}

// route finds the operation of a request and checks its query.
func route(r *http.Request) (*request, error) {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	for i := range parts {
		part, err := url.PathUnescape(parts[i])
		if err != nil {
			return nil, fail(400, "BadArgumentError", "The path cannot be read.")
		}
		parts[i] = part
	}
	q, known := &request{Request: r}, false
	for i := range operations {
		o := &operations[i]
		if names, ok := match(strings.Split(o.Path, "/")[1:], parts); ok {
			if known = true; o.Method == r.Method {
				q.operation, q.names = o, names
				break
			}
		}
	}
	switch {
	case !known && parts[0] == QueryVersion && parts[len(parts)-1] == "query":
		return nil, fail(501, "NotImplemented", "The simulator has no queries for a resource. Use /v1/workspaces/{workspaceId}/query.")
	case !known:
		return nil, fail(404, "PathNotFoundError", "The requested path does not exist.")
	case q.operation == nil:
		return nil, fail(405, "MethodNotAllowed", "The method is not allowed here.")
	case q.run == nil:
		return nil, fail(501, "NotImplemented", "The simulator does not have the operation %s.", q.ID)
	}
	var err error
	if q.query, err = url.ParseQuery(r.URL.RawQuery); err != nil {
		return nil, fail(400, "BadArgumentError", "The query of the address cannot be read.")
	}
	for name, values := range q.query {
		if len(values) != 1 || !slices.Contains(q.Query, name) {
			return nil, fail(400, "BadArgumentError", "The operation %s does not have one of the query parameters, or it is given twice.", q.ID)
		}
	}
	if slices.Contains(q.Query, "api-version") && q.query.Get("api-version") != IngestionVersion {
		return nil, fail(400, "UnsupportedApiVersion", "The query parameter api-version must be %s.", IngestionVersion)
	}
	return q, nil
}

func match(pattern, parts []string) ([]string, bool) {
	if len(pattern) != len(parts) {
		return nil, false
	}
	var names []string
	for i, word := range pattern {
		if strings.HasPrefix(word, "{") {
			names = append(names, parts[i])
		} else if !strings.EqualFold(word, parts[i]) {
			return nil, false
		}
	}
	return names, true
}

// compute waits for a place to compute in and limits the time. The wait and the
// time together end before the server gives up on the response.
func (h *Handler) compute(ctx context.Context, limit time.Duration, run func(context.Context) error) error {
	wait := time.NewTimer(maxTime)
	defer wait.Stop()
	select {
	case h.computing <- struct{}{}:
		defer func() { <-h.computing }()
	case <-wait.C:
		return fail(429, "TooManyRequests", "The simulator computes for %d requests at a time. Try again later.", maxComputing)
	case <-ctx.Done():
		return ctx.Err()
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := run(ctx)
	if err != nil && ctx.Err() != nil {
		return ctx.Err() // and not what the storage says about it
	}
	return err
}

// transact runs a short part of a request in a transaction. No query is
// evaluated there, because the state file has one connection only.
func (h *Handler) transact(ctx context.Context, run func(*sql.Tx) error) error {
	tx, err := h.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit()
}
