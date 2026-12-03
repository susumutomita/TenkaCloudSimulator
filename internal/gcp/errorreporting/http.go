package errorreporting

import (
	"bytes"
	"context"
	"database/sql"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const reportsPrefix = "/clouderrorreporting/"
const logsPath = "/logging/v2/entries:list"

func Owns(r *http.Request) bool {
	path := r.URL.EscapedPath()
	return path == logsPath || path == "/clouderrorreporting" || strings.HasPrefix(path, reportsPrefix)
}
func (e *Engine) route(r *http.Request) (string, string, error) {
	path := r.URL.EscapedPath()
	if path == logsPath && r.Method == http.MethodPost {
		return "logs", "", nil
	}
	p := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if len(p) < 5 || p[0] != "clouderrorreporting" || p[1] != "v1beta1" || p[2] != "projects" {
		return "", "", unsupported("Use the supported project-global Error Reporting v1beta1 routes.")
	}
	if p[3] != e.cfg.Project {
		return "", "", forbidden()
	}
	if len(p) == 6 && p[4] == "groups" {
		if !groupID.MatchString(p[5]) {
			return "", "", invalid("Invalid group identifier.")
		}
		if r.Method == "GET" {
			return "get", p[5], nil
		}
		if r.Method == "PUT" {
			return "update", p[5], nil
		}
	}
	if len(p) == 5 {
		switch r.Method + " " + p[4] {
		case "POST events:report":
			return "report", "", nil
		case "GET events":
			return "events", "", nil
		case "GET groupStats":
			return "stats", "", nil
		case "DELETE events":
			return "clear", "", nil
		}
	}
	return "", "", unsupported("This Error Reporting method or location is outside the local project-global subset.")
}
func query(kind string, r *http.Request) (url.Values, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for name, v := range values {
		if len(v) != 1 && !(name == "groupId" && kind == "stats") {
			return nil, invalid("Repeated query parameter.")
		}
		switch name {
		case "alt":
			if v[0] != "json" {
				return nil, invalid("Only JSON is supported.")
			}
		case "prettyPrint":
			if v[0] != "true" && v[0] != "false" {
				return nil, invalid("Invalid prettyPrint.")
			}
		case "pageSize", "pageToken", "groupId", "timeRange.period", "serviceFilter.service", "serviceFilter.version", "order":
			if kind != "events" && kind != "stats" {
				return nil, invalid("List parameter on another operation.")
			}
		default:
			return nil, unsupported("Unsupported Error Reporting query option.")
		}
	}
	return values, nil
}
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	result, err := e.serve(w, r)
	write(w, result, err)
}
func (e *Engine) serve(w http.ResponseWriter, r *http.Request) (any, error) {
	ctx := r.Context()
	actor, ok := e.cfg.Subject(ctx)
	if !ok || actor != e.cfg.Owner {
		return nil, forbidden()
	}
	kind, id, err := e.route(r)
	if err != nil {
		return nil, err
	}
	values, err := query(kind, r)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWire))
	if err != nil {
		return nil, invalid("Request is too large or cannot be read.")
	}
	if kind == "report" || kind == "update" || kind == "logs" {
		mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "application/json" {
			return nil, invalid("Use application/json for the request body.")
		}
	} else if len(bytes.TrimSpace(raw)) != 0 {
		return nil, invalid("This method requires an empty request body.")
	}
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = e.authorize(ctx, tx); err != nil {
		return nil, err
	}
	now := e.cfg.Now().UTC()
	if err = e.prune(ctx, tx, now); err != nil {
		return nil, err
	}
	reply, err := e.execute(ctx, tx, kind, id, raw, values, now)
	if err != nil {
		return nil, err
	}
	// Check the original request again after verifying the last SQLite row.
	// The transaction's derived context can receive cancellation later.
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return reply, nil
}
func (e *Engine) execute(ctx context.Context, tx *sql.Tx, kind, id string, raw []byte, values url.Values, now time.Time) (any, error) {
	switch kind {
	case "report":
		ev, err := decodeEvent(raw, now)
		if err != nil {
			return nil, err
		}
		return struct{}{}, e.report(ctx, tx, ev, now)
	case "clear":
		return struct{}{}, e.clear(ctx, tx)
	case "get":
		return e.get(ctx, tx, id)
	case "update":
		g, err := updatedGroup(raw, e.cfg.Project, id)
		if err != nil {
			return nil, err
		}
		return e.update(ctx, tx, g)
	}
	var q listQuery
	var token string
	var err error
	if kind == "logs" {
		q, token, err = e.logOptions(raw)
	} else {
		q, token, err = parseList(kind, values)
	}
	if err != nil {
		return nil, err
	}
	var rev int64
	if err = tx.QueryRowContext(ctx, "SELECT revision FROM gcp_error_projects WHERE project=?", e.cfg.Project).Scan(&rev); err != nil {
		return nil, err
	}
	return e.list(ctx, tx, q, token, rev, now)
}
