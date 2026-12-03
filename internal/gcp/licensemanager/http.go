package licensemanager

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const Prefix = "/licensemanager/v1/"

// A lock serializes resource admission and receipt publication in each handler. SQLite uniqueness independently enforces the product quota.
type Handler struct {
	*Engine
	mu sync.Mutex
}
type route struct{ scope, collection, id, verb string }

func (e *Engine) route(r *http.Request) (route, error) {
	var rt route
	if !strings.HasPrefix(r.URL.EscapedPath(), Prefix) {
		return rt, missing()
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), Prefix), "/")
	if len(parts) < 5 || len(parts) > 6 || parts[0] != "projects" || parts[2] != "locations" {
		return rt, missing()
	}
	if parts[1] != e.cfg.Project && parts[1] != e.cfg.Number {
		return rt, denied()
	}
	if !slices.Contains(Regions, parts[3]) {
		return rt, invalid("Choose a supported License Manager region.")
	}
	rt.scope = "projects/" + e.cfg.Project + "/locations/" + parts[3]
	rt.collection = parts[4]
	if rt.collection != "configurations" && rt.collection != "operations" {
		return rt, unavailable()
	}
	if len(parts) == 6 {
		rt.id = parts[5]
		if strings.Contains(rt.id, ":") {
			return rt, unavailable()
		}
		if !idPattern.MatchString(rt.id) {
			return rt, invalid("Invalid resource ID.")
		}
	}
	switch {
	case rt.id == "" && r.Method == http.MethodGet:
		rt.verb = "list"
	case rt.id != "" && r.Method == http.MethodGet:
		rt.verb = "get"
	case rt.id != "" && r.Method == http.MethodDelete:
		rt.verb = "delete"
	case rt.collection == "configurations" && rt.id == "" && r.Method == http.MethodPost:
		rt.verb = "create"
	case rt.collection == "configurations" && rt.id != "" && r.Method == http.MethodPatch:
		rt.verb = "update"
	default:
		return rt, unavailable()
	}
	return rt, nil
}
func params(r *http.Request, rt route) (url.Values, error) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, invalid("Malformed query parameters.")
	}
	for k, v := range q {
		if len(v) != 1 {
			return nil, invalid("Do not repeat query parameters.")
		}
		switch k {
		case "$alt", "alt":
			if v[0] != "json" && v[0] != "json;enum-encoding=int" {
				return nil, invalid("Only JSON is supported.")
			}
		case "configurationId":
			if rt.verb != "create" {
				return nil, invalid("Unexpected configurationId.")
			}
		case "updateMask":
			if rt.verb != "update" {
				return nil, invalid("Unexpected updateMask.")
			}
		case "requestId":
			if rt.collection != "configurations" || !slices.Contains([]string{"create", "update", "delete"}, rt.verb) || v[0] == "" {
				return nil, invalid("Invalid requestId parameter.")
			}
		case "pageSize", "pageToken":
			if rt.verb != "list" {
				return nil, invalid("Pagination is supported only on lists.")
			}
		case "filter", "orderBy":
			if rt.verb != "list" || v[0] != "" {
				return nil, unavailable()
			}
		default:
			return nil, invalid("Unknown query parameter.")
		}
	}
	return q, nil
}
func write(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}
func fail(w http.ResponseWriter, err error) {
	var f *fault
	if !errors.As(err, &f) {
		f = &fault{500, "INTERNAL", "The local operation could not be completed."}
	}
	write(w, f.code, map[string]any{"error": map[string]any{"code": f.code, "status": f.status, "message": f.message}})
}
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	actor, ok := h.cfg.Subject(r.Context())
	if !ok || actor != h.cfg.Owner {
		fail(w, denied())
		return
	}
	rt, err := h.route(r)
	if err != nil {
		fail(w, err)
		return
	}
	if !h.enabled {
		fail(w, &fault{403, "PERMISSION_DENIED", "License Manager is not enabled for this local project."})
		return
	}
	q, err := params(r, rt)
	if err != nil {
		fail(w, err)
		return
	}
	var v input
	if rt.verb == "create" || rt.verb == "update" {
		if rt.verb == "create" {
			rt.id = q.Get("configurationId")
			if !idPattern.MatchString(rt.id) {
				fail(w, invalid("Supply a valid configurationId."))
				return
			}
		}
		kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || kind != "application/json" {
			fail(w, invalid("Use application/json."))
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
		if err != nil {
			fail(w, invalid("Configuration body is over limit or unreadable."))
			return
		}
		v, err = parse(raw)
		// Both forms identify the same authenticated project. Store canonical ID names.
		for _, name := range []*string{v.Name, v.Product} {
			if name != nil {
				prefix := "projects/" + h.cfg.Number + "/"
				if strings.HasPrefix(*name, prefix) {
					*name = "projects/" + h.cfg.Project + "/" + strings.TrimPrefix(*name, prefix)
				}
			}
		}
		if err != nil {
			fail(w, err)
			return
		}
	} else if r.ContentLength != 0 {
		// Chunked empty requests are legal, but read operations cannot discard nonempty bodies.
		var one [1]byte
		if n, err := r.Body.Read(one[:]); n != 0 || err != io.EOF {
			fail(w, invalid("This request has no body."))
			return
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	tx, err := h.db.BeginTx(r.Context(), nil)
	if err != nil {
		fail(w, err)
		return
	}
	defer tx.Rollback()
	var out any
	var admitted opRow
	switch {
	case rt.verb == "list":
		out, err = h.list(tx, rt, q)
	case rt.collection == "configurations" && rt.verb == "get":
		out, err = h.read(tx, full(rt.scope, rt.id))
	case rt.collection == "operations":
		name := rt.scope + "/operations/" + rt.id
		var op opRow
		op, err = readOp(tx, name)
		if err == nil {
			var hidden int
			err = tx.QueryRow("SELECT count(*) FROM gcp_lm_hidden_operations WHERE name=?", name).Scan(&hidden)
			if err == nil && hidden != 0 {
				err = missing()
			}
		}
		if err == nil {
			out, err = h.operation(tx, op, rt.verb)
		}
	default:
		admitted, err = h.mutate(tx, rt.scope, rt.id, rt.verb, q.Get("updateMask"), q.Get("requestId"), v)
		out = admitted.wire()
	}
	// database/sql may receive the request cancellation after the final
	// configuration, operation or idempotency receipt was staged.
	if err == nil {
		err = r.Context().Err()
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		fail(w, err)
		return
	}
	if q.Get("$alt") == "json;enum-encoding=int" || q.Get("alt") == "json;enum-encoding=int" {
		encoded, marshalErr := json.Marshal(out)
		var value map[string]any
		if marshalErr != nil || json.Unmarshal(encoded, &value) != nil {
			fail(w, errors.New("encode numeric proto enums"))
			return
		}
		numericEnums(value)
		out = value
	}
	write(w, http.StatusOK, out)
	if admitted.name != "" && admitted.ended == "" {
		// The resource and its immutable result are already durable. Publish that result in a second
		// transaction after accepting the request. Reopen and operations.get recover an interrupted publication.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Second)
		defer cancel()
		_, _ = h.db.ExecContext(ctx, "UPDATE gcp_lm_operations SET ended=? WHERE name=? AND ended=''", stamp(h.cfg.Now()), admitted.name)
	}
}

func (h *Handler) operation(tx *sql.Tx, op opRow, verb string) (map[string]any, error) {
	now := h.cfg.Now()
	var receipts []retryReceipt
	if verb == "delete" {
		var err error
		receipts, err = retainedRequests(tx, op.name, now.Unix())
		if err != nil {
			return nil, err
		}
	}
	if op.ended == "" {
		op.ended = max(op.created, stamp(now))
		if _, err := tx.Exec("UPDATE gcp_lm_operations SET ended=? WHERE name=?", op.ended, op.name); err != nil {
			return nil, err
		}
		if err := op.verify(tx, false); err != nil {
			return nil, err
		}
	}
	if verb == "delete" {
		return map[string]any{}, forgetOperation(tx, op, now.Unix(), receipts)
	}
	return op.wire(), nil
}

// Transform only documented message envelopes. User labels are arbitrary strings.
func numericEnums(message map[string]any) {
	if message["licenseType"] == perUser && message["state"] == "STATE_ACTIVE" {
		message["licenseType"] = 1
		message["state"] = 1
	}
	if response, ok := message["response"].(map[string]any); ok {
		numericEnums(response)
	}
	for _, key := range []string{"operations", "configurations"} {
		if items, ok := message[key].([]any); ok {
			for _, item := range items {
				if v, ok := item.(map[string]any); ok {
					numericEnums(v)
				}
			}
		}
	}
}

func (e *Engine) pageToken(scope, collection, last string) string {
	raw := []byte(scope + "\n" + collection + "\n" + last)
	m := hmac.New(sha256.New, e.key)
	m.Write(raw)
	return base64.RawURLEncoding.EncodeToString(append(raw, m.Sum(nil)...))
}
func (e *Engine) start(scope, collection, token string) (string, error) {
	if token == "" {
		return "", nil
	}
	if len(token) > 1024 {
		return "", invalid("Invalid page token.")
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) <= sha256.Size {
		return "", invalid("Invalid page token.")
	}
	body := raw[:len(raw)-sha256.Size]
	m := hmac.New(sha256.New, e.key)
	m.Write(body)
	p := strings.Split(string(body), "\n")
	if !hmac.Equal(raw[len(body):], m.Sum(nil)) || len(p) != 3 || p[0] != scope || p[1] != collection {
		return "", invalid("Page token belongs to a different list.")
	}
	return p[2], nil
}
func (e *Engine) list(tx *sql.Tx, rt route, q url.Values) (map[string]any, error) {
	limit := 50
	if v := q.Get("pageSize"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, invalid("Invalid pageSize.")
		}
		if n > 0 {
			limit = min(n, 100)
		}
	}
	after, err := e.start(rt.scope, rt.collection, q.Get("pageToken"))
	if err != nil {
		return nil, err
	}
	table := "gcp_lm_configurations"
	if rt.collection == "operations" {
		table = "gcp_lm_operations"
	}
	visible := ""
	if rt.collection == "operations" {
		visible = " AND name NOT IN (SELECT name FROM gcp_lm_hidden_operations)"
	}
	rows, err := tx.Query("SELECT name FROM "+table+" WHERE scope=? AND name>?"+visible+" ORDER BY name LIMIT ?", rt.scope, after, limit+1)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := map[string]any{}
	items := []any{}
	if len(names) > limit {
		out["nextPageToken"] = e.pageToken(rt.scope, rt.collection, names[limit-1])
		names = names[:limit]
	}
	for _, n := range names {
		if rt.collection == "configurations" {
			r, err := e.read(tx, n)
			if err != nil {
				return nil, err
			}
			items = append(items, r)
		} else {
			o, err := readOp(tx, n)
			if err != nil {
				return nil, err
			}
			items = append(items, o.wire())
		}
	}
	out[rt.collection] = items
	return out, nil
}
