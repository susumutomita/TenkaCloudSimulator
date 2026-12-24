package iaas

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"net/http"
	"slices"
	"strings"
)

// ResourceHandler serves the resources beside servers and disks: configuration records
// only. No packet, router or guest exists behind a switch, an interface or a filter.
type ResourceHandler struct {
	store *ServerStore
	base  string
	gate
}

// NewResourceHandler shares the namespace binding, the owner and the marker of the servers.
func NewResourceHandler(servers *ServerHandler) *ResourceHandler {
	return &ResourceHandler{store: servers.store, base: "/cloud/zone/" + servers.config.Zone + "/api/cloud/1.1/",
		gate: gate{noun: "resource", config: servers.config, extract: servers.extract}}
}

// Serves tells whether a literal path belongs to one of the kinds of this handler.
func (h *ResourceHandler) Serves(path string) bool {
	tail, ok := strings.CutPrefix(path, h.base)
	name, _, _ := strings.Cut(tail, "/")
	_, known := kinds[name]
	return ok && known
}

type reply struct {
	status int
	body   map[string]any
}

func done(name string, view any) reply {
	return reply{200, map[string]any{name: view, "is_ok": true}}
}

var success = reply{200, map[string]any{"Success": true, "is_ok": true}}

func (h *ResourceHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.admit(w, r) {
		return
	}
	path := strings.Split(strings.TrimPrefix(r.URL.Path, h.base), "/")
	kind := path[0]
	var id int64
	if len(path) > 1 {
		var e error
		if id, e = decimalID(path[1]); e != nil {
			h.fail(w, 400, "bad_request", "A canonical positive resource ID is required")
			return
		}
	}
	action, allow := h.route(kind, id, path[min(2, len(path)):], r.Method)
	if action == nil {
		if allow == "" {
			h.fail(w, 501, "simulator_unsupported", "This operation is not implemented: no traffic, console or monitoring data exists here")
			return
		}
		w.Header().Set("Allow", allow)
		h.fail(w, 405, "method_not_allowed", "Method is unsupported for this route")
		return
	}
	var body map[string]any
	if len(path) <= 2 && (r.Method == "POST" || r.Method == "PUT") {
		var ok bool
		if body, ok = h.jsonBody(w, r); !ok {
			return
		}
	} else if b, e := readBody(r); e != nil {
		h.requestError(w, e)
		return
	} else if s := strings.TrimSpace(string(b)); s != "" && s != "{}" {
		h.fail(w, 400, "bad_request", "This operation requires an empty body")
		return
	}
	answer, e := transact(r.Context(), h.store, func(u unit) (reply, error) { return action(u, r.URL.RawQuery, body) })
	if e != nil {
		h.requestError(w, e)
		return
	}
	respond(w, answer.status, answer.body)
}

type action func(u unit, query string, body map[string]any) (reply, error)

// plainAction refuses a query, which only a search and an icon image read.
func plainAction(f func(u unit, body map[string]any) (reply, error)) action {
	return func(u unit, query string, body map[string]any) (reply, error) {
		if query != "" {
			return reply{}, invalid("Query is unsupported for this operation")
		}
		return f(u, body)
	}
}

// route answers the action, or the methods that the path allows, or neither for a path that does not exist here.
func (h *ResourceHandler) route(kind string, id int64, rest []string, method string) (action, string) {
	k := kinds[kind]
	switch {
	case id == 0:
		return choose(method, map[string]action{
			"GET": func(u unit, query string, _ map[string]any) (reply, error) {
				all, e := u.resources(kind, "")
				if e != nil {
					return reply{}, e
				}
				return u.search(kind, all, query)
			},
			"POST": plainAction(func(u unit, body map[string]any) (reply, error) {
				r := resource{kind: kind, spec: spec{}}
				if kind == "note" {
					r.spec.Class = "shell"
				}
				answer, e := u.save(&r, body)
				answer.status = 201
				return answer, e
			}),
		})
	case len(rest) == 0:
		return choose(method, map[string]action{
			"GET": func(u unit, query string, _ map[string]any) (reply, error) {
				r, e := u.resource(kind, id)
				if e != nil {
					return reply{}, e
				}
				if query != "" && kind == "icon" {
					return iconImage(r, query)
				}
				if query != "" {
					return reply{}, invalid("Query is unsupported for this operation")
				}
				view, e := u.view(r)
				return done(k.one, view), e
			},
			"PUT": plainAction(func(u unit, body map[string]any) (reply, error) {
				r, e := u.resource(kind, id)
				if e != nil {
					return reply{}, e
				}
				return u.save(&r, body)
			}),
			"DELETE": plainAction(func(u unit, _ map[string]any) (reply, error) { return success, u.remove(kind, id) }),
		})
	case kind == "switch" && len(rest) == 1 && rest[0] == "server":
		return choose(method, map[string]action{"GET": func(u unit, query string, _ map[string]any) (reply, error) {
			if _, e := u.resource("switch", id); e != nil {
				return reply{}, e
			}
			answer, e := h.store.search(u, query, id)
			return reply{200, answer}, e
		}})
	case len(rest) == 2 && rest[0] == "to" && slices.Contains(k.to, rest[1]):
		return choose(method, map[string]action{"DELETE": plainAction(func(u unit, _ map[string]any) (reply, error) {
			return success, u.disconnect(kind, id, rest[1])
		})})
	case len(rest) == 3 && rest[0] == "to" && slices.Contains(k.to, rest[1]):
		target, e := decimalID(rest[2])
		if e != nil && rest[2] != "shared" || rest[2] == "shared" && rest[1] != "switch" {
			return nil, ""
		}
		return choose(method, map[string]action{"PUT": plainAction(func(u unit, _ map[string]any) (reply, error) {
			return success, u.connect(kind, id, rest[1], target, missing("%s %d not found", kinds[rest[1]].one, target))
		})})
	}
	return nil, ""
}
func choose(method string, actions map[string]action) (action, string) {
	var allow []string
	for _, m := range []string{"GET", "POST", "PUT", "DELETE"} {
		if actions[m] != nil {
			allow = append(allow, m)
		}
	}
	return actions[method], strings.Join(allow, ", ")
}

// save creates r when it has no ID yet and otherwise replaces it, then answers the stored state.
func (u unit) save(r *resource, body map[string]any) (reply, error) {
	k := kinds[r.kind]
	for key, v := range body {
		n, _ := integer(v)
		switch {
		case key == k.one:
		case key == "Count" && n == 0: // the reference sends this neutral member
		case key == "OriginalExpressionHash" && r.kind == "packetfilter" && r.id != 0:
			if v != "" && v != nil && v != r.expressionHash() {
				return reply{}, conflict("The rules changed after OriginalExpressionHash was read")
			}
		default:
			return reply{}, unsupported("%s is not supported by this operation", key)
		}
	}
	fields, e := object(body[k.one])
	if e != nil {
		return reply{}, invalid("%s must be an object", k.one)
	}
	if e = r.apply(fields, r.id == 0); e != nil {
		return reply{}, e
	}
	if r.id == 0 {
		e = u.create(r)
	} else {
		e = u.update(*r)
	}
	if e != nil {
		return reply{}, e
	}
	stored, e := u.resource(r.kind, r.id)
	if e != nil {
		return reply{}, e
	}
	view, e := u.view(stored)
	return reply{200, map[string]any{k.one: view, "Success": true, "is_ok": true}}, e
}

// search answers one page of rows of a kind.
func (u unit) search(kind string, all []resource, query string) (reply, error) {
	s, e := parseSearch(query, kinds[kind].limit)
	if e != nil {
		return reply{}, e
	}
	columns, e := u.view(resource{kind: kind})
	if e != nil {
		return reply{}, e
	}
	rows, e := u.views(all)
	if e != nil {
		return reply{}, e
	}
	answer, e := s.run(kinds[kind].many, columns, rows, func(offset int64, row map[string]any) { row["Index"] = offset })
	return reply{200, answer}, e
}

// iconImage scales the stored image to one of the three documented sizes.
func iconImage(r resource, query string) (reply, error) {
	m, e := parseQuery(query)
	if e != nil {
		return reply{}, e
	}
	name, _ := m["Size"].(string)
	side := map[string]int{"small": 16, "medium": 32, "large": 64}[name]
	if side == 0 || len(m) != 1 {
		return reply{}, invalid("Size must be small, medium or large")
	}
	from, _, e := image.Decode(bytes.NewReader(r.spec.Image))
	if e != nil {
		return reply{}, invalid("The stored image is damaged")
	}
	to, b := image.NewNRGBA(image.Rect(0, 0, side, side)), from.Bounds()
	for y := range side {
		for x := range side {
			to.Set(x, y, from.At(b.Min.X+x*b.Dx()/side, b.Min.Y+y*b.Dy()/side))
		}
	}
	var out bytes.Buffer
	if e = png.Encode(&out, to); e != nil {
		return reply{}, e
	}
	return done("Image", base64.StdEncoding.EncodeToString(out.Bytes())), nil
}
