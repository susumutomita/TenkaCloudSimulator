package iaas

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Actor is a trusted host mapping, never a value extracted from HTTP headers.
// Subject is the exercise identity; host operator status grants no disk access.
type Actor struct{ Subject, Environment, Project, Zone string }
type ActorExtractor func(context.Context) (Actor, bool)

type DiskHandler struct {
	store *DiskStore
	gate
}

// NewDiskHandler constructs a metadata-only leaf. It neither registers a provider
// nor authenticates host tokens. The enclosing host must establish trusted actors.
func NewDiskHandler(store *DiskStore, c Config, extract ActorExtractor) (*DiskHandler, error) {
	if store == nil || extract == nil || !validConfig(c) {
		return nil, ErrInvalid
	}
	if store.config != c {
		return nil, ErrScope
	}
	if !validZone(c.Zone) {
		return nil, ErrInvalid
	}
	return &DiskHandler{store: store, gate: gate{noun: "disk", config: c, extract: extract}}, nil
}
func response(w http.ResponseWriter, value any) { respond(w, 200, value) }
func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func headerValues(r *http.Request, key string) []string {
	var v []string
	for k, values := range r.Header {
		if strings.EqualFold(k, key) {
			v = append(v, values...)
		}
	}
	return v
}
func dummyBasic(r *http.Request) bool {
	v := headerValues(r, "Authorization")
	if len(v) != 1 {
		return false
	}
	parts := strings.Split(v[0], " ")
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Basic") {
		return false
	}
	b, e := base64.StdEncoding.Strict().DecodeString(parts[1])
	return e == nil && base64.StdEncoding.EncodeToString(b) == parts[1] && string(b) == "TCSIMSAKURA:dummy-local-only"
}
func (h *DiskHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.admit(w, r) {
		return
	}
	base := "/cloud/zone/" + h.config.Zone + "/api/cloud/1.1/disk"
	collection := r.URL.Path == base
	var id int64
	if !collection {
		if !strings.HasPrefix(r.URL.Path, base+"/") {
			h.fail(w, 404, "not_found", "Local route or zone not found")
			return
		}
		tail := strings.TrimPrefix(r.URL.Path, base+"/")
		if tail == "tag" {
			h.fail(w, 501, "simulator_unsupported", "The list of disk tags is not implemented")
			return
		}
		if head, suffix, nested := strings.Cut(tail, "/"); nested && suffix != "" {
			if id, e := decimalID(head); e == nil && h.connection(w, r, id, suffix) {
				return
			} else if e == nil {
				h.fail(w, 501, "simulator_unsupported", "Disk suboperations are not implemented")
				return
			}
		}
		var e error
		id, e = decimalID(tail)
		if e != nil {
			h.fail(w, 400, "bad_request", "A canonical positive disk ID is required")
			return
		}
	}
	allowed := "GET, POST"
	if !collection {
		allowed = "GET, PUT, DELETE"
	}
	if (collection && r.Method != "GET" && r.Method != "POST") || (!collection && r.Method != "GET" && r.Method != "PUT" && r.Method != "DELETE") {
		w.Header().Set("Allow", allowed)
		h.fail(w, 405, "method_not_allowed", "Method is unsupported for this route")
		return
	}
	if !collection || r.Method != "GET" {
		if r.URL.RawQuery != "" {
			h.fail(w, 400, "bad_request", "Query is unsupported for this operation")
			return
		}
	}
	if r.Method == "GET" || r.Method == "DELETE" {
		b, e := readBody(r)
		if e != nil {
			h.requestError(w, e)
			return
		}
		if len(b) != 0 {
			h.fail(w, 400, "bad_request", "This operation requires an empty body")
			return
		}
		if collection {
			h.list(w, r)
			return
		}
		if r.Method == "DELETE" {
			if e = h.store.Delete(r.Context(), id); e != nil {
				h.storeError(w, e)
				return
			}
			response(w, success.body)
			return
		}
		h.answer(w, 200, nil, r, func(u unit) (Disk, error) { return h.store.get(u, id) })
		return
	}
	v, ok := h.jsonBody(w, r)
	if !ok {
		return
	}
	if collection {
		h.create(w, r, v)
	} else {
		h.update(w, r, id, v)
	}
}

var errBodyLimit = errors.New("request exceeds local limit")
var errUnsupported = errors.New("unsupported field")

func readBody(r *http.Request) ([]byte, error) {
	if e := r.Context().Err(); e != nil {
		return nil, e
	}
	if r.Body == nil {
		return nil, nil
	}
	b, e := io.ReadAll(io.LimitReader(r.Body, 65537))
	if e != nil {
		return nil, e
	}
	if len(b) > 65536 {
		return nil, errBodyLimit
	}
	if e = r.Context().Err(); e != nil {
		return nil, e
	}
	return b, nil
}
func decimalID(s string) (int64, error) {
	if len(s) == 0 || s[0] == '0' {
		return 0, ErrInvalid
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, ErrInvalid
		}
	}
	v, e := strconv.ParseInt(s, 10, 64)
	if e != nil || v <= 0 {
		return 0, ErrInvalid
	}
	return v, nil
}
func numericID(v any) (int64, error) {
	switch n := v.(type) {
	case string:
		return decimalID(n)
	case json.Number:
		return decimalID(string(n))
	default:
		return 0, ErrInvalid
	}
}
func integer(v any) (int64, error) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, ErrInvalid
	}
	s := string(n)
	if s == "0" {
		return 0, nil
	}
	return decimalID(s)
}
func object(v any) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, ErrInvalid
	}
	return m, nil
}
func keys(m map[string]any, allowed ...string) error {
	for k := range m {
		found := false
		for _, a := range allowed {
			if k == a {
				found = true
				break
			}
			if strings.EqualFold(k, a) {
				return ErrInvalid
			}
		}
		if !found {
			return errUnsupported
		}
	}
	return nil
}

// neutralCount drops the "Count": 0 that the examples of the reference send beside a resource.
func neutralCount(m map[string]any) error {
	v, sent := m["Count"]
	n, e := integer(v)
	switch {
	case !sent:
		return nil
	case e != nil:
		return e
	case n != 0:
		return errUnsupported
	}
	delete(m, "Count")
	return nil
}
func neutralArray(v any) bool {
	if v == nil {
		return true
	}
	a, ok := v.([]any)
	return ok && len(a) == 0
}
func neutralObject(v any) bool {
	if v == nil {
		return true
	}
	m, ok := v.(map[string]any)
	return ok && len(m) == 0
}

// neutralIcon accepts the existing absent representation and the pinned
// community SDK's no-icon default. It does not attach or persist an Icon.
func neutralIcon(v any) bool {
	if neutralObject(v) {
		return true
	}
	m, ok := v.(map[string]any)
	if !ok || len(m) > 2 {
		return false
	}
	id, ok := m["ID"].(json.Number)
	if !ok || string(id) != "0" {
		return false
	}
	for key := range m {
		if key != "ID" && key != "Tags" {
			return false
		}
	}
	if tags, exists := m["Tags"]; exists {
		values, valid := tags.([]any)
		if !valid || len(values) != 0 {
			return false
		}
	}
	return true
}

func diskFields(m map[string]any, create bool) (d map[string]any, l labels, e error) {
	allowed := []string{"Disk"}
	if create {
		allowed = append(allowed, "DistantFrom", "KMSKey")
	}
	if e = neutralCount(m); e == nil {
		e = keys(m, allowed...)
	}
	if e != nil {
		return nil, l, e
	}
	if v, ok := m["DistantFrom"]; ok && !neutralArray(v) {
		return nil, l, errUnsupported
	}
	if v, ok := m["KMSKey"]; ok && !neutralObject(v) {
		return nil, l, errUnsupported
	}
	if d, e = object(m["Disk"]); e != nil {
		return nil, l, e
	}
	allowed = []string{"Name", "Description", "Connection", "Tags", "Icon"}
	if create {
		allowed = append(allowed, "Plan", "SizeMB", "Server")
	}
	if e = keys(d, allowed...); e != nil {
		return nil, l, e
	}
	if v, ok := d["Connection"]; ok {
		str, valid := v.(string)
		if !valid {
			return nil, l, ErrInvalid
		}
		if str != "virtio" {
			return nil, l, errUnsupported
		}
	}
	l, e = parseLabels(d)
	return d, l, e
}
func stringField(m map[string]any, key string, required bool) (*string, error) {
	v, ok := m[key]
	if !ok {
		if required {
			return nil, ErrInvalid
		}
		return nil, nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, ErrInvalid
	}
	return &s, nil
}
func (h *DiskHandler) create(w http.ResponseWriter, r *http.Request, m map[string]any) {
	f, l, e := diskFields(m, true)
	if e != nil {
		h.requestError(w, e)
		return
	}
	server, e := reference("Server", f["Server"])
	if e != nil {
		h.requestError(w, e)
		return
	}
	name, e := stringField(f, "Name", true)
	if e != nil {
		h.requestError(w, e)
		return
	}
	desc, e := stringField(f, "Description", false)
	if e != nil {
		h.requestError(w, e)
		return
	}
	plan, e := object(f["Plan"])
	if e == nil {
		e = keys(plan, "ID")
	}
	if e != nil {
		h.requestError(w, e)
		return
	}
	pid, e := numericID(plan["ID"])
	if e != nil {
		h.requestError(w, e)
		return
	}
	size, e := integer(f["SizeMB"])
	if e != nil {
		h.requestError(w, e)
		return
	}
	if pid != 4 || size != 20480 {
		h.requestError(w, errUnsupported)
		return
	}
	in := CreateDiskInput{Name: *name, SizeMB: 20480, PlanID: 4, Connection: "virtio"}
	if desc != nil {
		in.Description = *desc
	}
	h.answer(w, 201, "Created", r, func(u unit) (Disk, error) {
		d, e := h.store.create(u, in)
		if e == nil {
			_, e = u.label(onDisk, d.ID, l)
		}
		if e == nil && server != 0 {
			e = u.attach(d.ID, server)
		}
		return d, e
	})
}

// answer runs one operation and shows the disk in the state that the same transaction left.
func (h *DiskHandler) answer(w http.ResponseWriter, status int, success any, r *http.Request, f func(unit) (Disk, error)) {
	view, e := transact(r.Context(), h.store, func(u unit) (diskRow, error) {
		d, e := f(u)
		if e != nil {
			return diskRow{}, e
		}
		return u.diskView(d)
	})
	if e != nil {
		h.storeError(w, e)
		return
	}
	body := map[string]any{"Disk": view, "is_ok": true}
	if success != nil {
		body["Success"] = success
	}
	respond(w, status, body)
}

// connection serves /to/server; it answers false for every other suboperation.
func (h *DiskHandler) connection(w http.ResponseWriter, r *http.Request, id int64, suffix string) bool {
	tail, ok := strings.CutPrefix(suffix, "to/server")
	server, e := decimalID(strings.TrimPrefix(tail, "/"))
	attach := r.Method == "PUT" && e == nil && tail[0] == '/'
	if !ok || !attach && (r.Method != "DELETE" || tail != "") {
		return false
	}
	b, e := readBody(r)
	if e == nil && (len(b) != 0 || r.URL.RawQuery != "") {
		e = ErrInvalid
	}
	if e != nil {
		h.requestError(w, e)
		return true
	}
	_, e = transact(r.Context(), h.store, func(u unit) (any, error) {
		if _, e := h.store.get(u, id); e != nil {
			return nil, e
		}
		if attach {
			return nil, u.attach(id, server)
		}
		return nil, u.detach(id)
	})
	if e != nil {
		h.storeError(w, e)
		return true
	}
	response(w, success.body)
	return true
}
func (h *DiskHandler) update(w http.ResponseWriter, r *http.Request, id int64, m map[string]any) {
	f, l, e := diskFields(m, false)
	if e != nil {
		h.requestError(w, e)
		return
	}
	name, e := stringField(f, "Name", false)
	if e != nil {
		h.requestError(w, e)
		return
	}
	desc, e := stringField(f, "Description", false)
	if e != nil {
		h.requestError(w, e)
		return
	}
	h.answer(w, 200, true, r, func(u unit) (Disk, error) { return h.store.update(u, id, DiskPatch{name, desc}, l) })
}
func (h *DiskHandler) list(w http.ResponseWriter, r *http.Request) {
	page, e := find(r.Context(), h.store, diskKind, r.URL.RawQuery, func(u unit) ([]any, error) {
		all, e := h.store.list(u, 0, 100)
		if e != nil {
			return nil, e
		}
		rows := make([]any, len(all.Disks))
		for i, d := range all.Disks {
			if rows[i], e = u.diskView(d); e != nil {
				return nil, e
			}
		}
		return rows, nil
	})
	if e != nil {
		h.requestError(w, e)
		return
	}
	response(w, page)
}

func parseObject(b []byte) (map[string]any, error) {
	v, e := ParseJSON(b)
	if e != nil {
		return nil, e
	}
	return object(v)
}

// ParseJSON preserves number spelling and rejects duplicate keys recursively.
// A preliminary lexical guard rejects the unpaired surrogates encoding/json replaces.
func ParseJSON(b []byte) (any, error) {
	if !utf8.Valid(b) || !pairedSurrogates(b) {
		return nil, ErrInvalid
	}
	d := json.NewDecoder(strings.NewReader(string(b)))
	d.UseNumber()
	v, e := jsonValue(d, 0)
	if e != nil {
		return nil, ErrInvalid
	}
	if _, e = d.Token(); e != io.EOF {
		return nil, ErrInvalid
	}
	return v, nil
}
func jsonValue(d *json.Decoder, depth int) (any, error) {
	if depth > 16 {
		return nil, ErrInvalid
	}
	t, e := d.Token()
	if e != nil {
		return nil, e
	}
	delimiter, ok := t.(json.Delim)
	if !ok {
		return t, nil
	}
	switch delimiter {
	case '{':
		m := map[string]any{}
		for d.More() {
			k, e := d.Token()
			if e != nil {
				return nil, e
			}
			key, ok := k.(string)
			if !ok {
				return nil, ErrInvalid
			}
			if _, exists := m[key]; exists {
				return nil, ErrInvalid
			}
			v, e := jsonValue(d, depth+1)
			if e != nil {
				return nil, e
			}
			m[key] = v
		}
		end, e := d.Token()
		if e != nil || end != json.Delim('}') {
			return nil, ErrInvalid
		}
		return m, nil
	case '[':
		a := []any{}
		for d.More() {
			v, e := jsonValue(d, depth+1)
			if e != nil {
				return nil, e
			}
			a = append(a, v)
		}
		end, e := d.Token()
		if e != nil || end != json.Delim(']') {
			return nil, ErrInvalid
		}
		return a, nil
	default:
		return nil, ErrInvalid
	}
}
func pairedSurrogates(b []byte) bool {
	quoted := false
	for i := 0; i < len(b); i++ {
		if b[i] == '"' {
			quoted = !quoted
			continue
		}
		if !quoted || b[i] != '\\' {
			continue
		}
		i++
		if i >= len(b) {
			return false
		}
		if b[i] != 'u' {
			continue
		}
		if i+4 >= len(b) {
			return false
		}
		v, e := strconv.ParseUint(string(b[i+1:i+5]), 16, 16)
		if e != nil {
			return false
		}
		i += 4
		if v >= 0xDC00 && v <= 0xDFFF {
			return false
		}
		if v >= 0xD800 && v <= 0xDBFF {
			if i+6 >= len(b) || b[i+1] != '\\' || b[i+2] != 'u' {
				return false
			}
			low, e := strconv.ParseUint(string(b[i+3:i+7]), 16, 16)
			if e != nil || low < 0xDC00 || low > 0xDFFF {
				return false
			}
			i += 6
		}
	}
	return true
}
