package iaas

import (
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"
)

// gate is the admission that every IaaS handler shares: the trusted owner first,
// the fixed marker second, and literal paths last. It holds no credential of its own.
type gate struct {
	noun    string // what the messages call the resource: disk, server or resource
	config  Config
	extract ActorExtractor
	serial  atomic.Uint64
}

// refusal is an answer that the caller can act on. Any other error stays an opaque 500.
type refusal struct {
	status    int
	code, msg string
}

func (r refusal) Error() string { return r.msg }

func invalid(format string, a ...any) error {
	return refusal{400, "bad_request", fmt.Sprintf(format, a...)}
}
func missing(format string, a ...any) error {
	return refusal{404, "not_found", fmt.Sprintf(format, a...)}
}
func conflict(format string, a ...any) error {
	return refusal{409, "conflict", fmt.Sprintf(format, a...)}
}
func overQuota(format string, a ...any) error {
	return refusal{406, "simulator_quota", fmt.Sprintf(format, a...)}
}
func unsupported(format string, a ...any) error {
	return refusal{501, "simulator_unsupported", fmt.Sprintf(format, a...)}
}

func validZone(zone string) bool {
	for _, r := range zone {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

func (g *gate) fail(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"is_ok": false, "is_fatal": true, "serial": fmt.Sprintf("local-%016x", g.serial.Add(1)), "status": fmt.Sprintf("%d %s", status, http.StatusText(status)), "error_code": code, "error_msg": msg})
}

func (g *gate) requestError(w http.ResponseWriter, e error) {
	switch {
	case errors.Is(e, errBodyLimit):
		g.fail(w, 413, "simulator_request_limit", "Request exceeds the local bound")
	case errors.Is(e, errUnsupported):
		g.fail(w, 501, "simulator_unsupported", "Requested option is not implemented")
	case errors.Is(e, ErrInvalid):
		g.fail(w, 400, "bad_request", "Invalid or ambiguous JSON request")
	default:
		g.storeError(w, e)
	}
}
func (g *gate) storeError(w http.ResponseWriter, e error) {
	var r refusal
	switch {
	case errors.As(e, &r):
		g.fail(w, r.status, r.code, r.msg)
	case errors.Is(e, ErrInvalid):
		g.fail(w, 400, "bad_request", "Invalid local "+g.noun+" configuration")
	case errors.Is(e, ErrNotFound):
		g.fail(w, 404, "not_found", strings.ToUpper(g.noun[:1])+g.noun[1:]+" not found")
	case errors.Is(e, ErrConflict):
		g.fail(w, 409, "conflict", strings.ToUpper(g.noun[:1])+g.noun[1:]+" generation mismatch")
	case errors.Is(e, ErrQuota):
		g.fail(w, 406, "simulator_quota", "Local "+g.noun+" metadata limit reached")
	default:
		g.fail(w, 500, "simulator_internal", "Local "+g.noun+" state unavailable")
	}
}

// admit answers false after it wrote the refusal.
func (g *gate) admit(w http.ResponseWriter, r *http.Request) bool {
	a, ok := g.extract(r.Context())
	if !ok || a.Subject != g.config.Owner || a.Environment != g.config.Environment || a.Project != g.config.Project || a.Zone != g.config.Zone {
		g.fail(w, 403, "forbidden", "Local "+g.noun+" owner authority required")
		return false
	}
	if !dummyBasic(r) {
		g.fail(w, 401, "unauthorized", "The fixed local dummy Basic marker is required")
		return false
	}
	if r.Context().Err() != nil {
		g.storeError(w, r.Context().Err())
		return false
	}
	// The registry preserves the literal provider tail. No cleaning or redirection.
	if r.URL.EscapedPath() != r.URL.Path {
		g.fail(w, 400, "bad_request", "Encoded path syntax is unsupported")
		return false
	}
	return true
}

// jsonBody reads one UTF-8 JSON object; it answers false after it wrote the refusal.
func (g *gate) jsonBody(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	types := headerValues(r, "Content-Type")
	if len(types) != 1 {
		g.fail(w, 415, "unsupported_media_type", "application/json is required")
		return nil, false
	}
	media, params, e := mime.ParseMediaType(types[0])
	for key := range params {
		if key != "charset" {
			g.fail(w, 415, "unsupported_media_type", "Only UTF-8 charset is supported")
			return nil, false
		}
	}
	if e != nil || media != "application/json" || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) || len(params) > 1 {
		g.fail(w, 415, "unsupported_media_type", "application/json with UTF-8 is required")
		return nil, false
	}
	b, e := readBody(r)
	if e == nil {
		var v map[string]any
		if v, e = parseObject(b); e == nil {
			return v, true
		}
	}
	g.requestError(w, e)
	return nil, false
}
