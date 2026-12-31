package iaas

import (
	"context"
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

// Other documented roots, including unimplemented product families, return
// 501 for unsupported operations.
var otherRoots = []string{"appliance", "archive", "auth", "cdrom", "commonserviceitem", "internet", "ipaddress", "ipv6addr", "ipv6net",
	"license", "privatehost", "product", "public", "subnet"}

// Serves tells whether a literal path belongs to a documented resource beside servers and disks.
func (h *ResourceHandler) Serves(path string) bool {
	tail, ok := strings.CutPrefix(path, h.base)
	name, _, _ := strings.Cut(tail, "/")
	_, known := kinds[name]
	return ok && (known || directories[name].one != "" || slices.Contains(otherRoots, name))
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
	if kind == "product" && len(path) > 1 {
		kind += "/" + path[1]
		path = path[1:]
	}
	if directories[kind].one == "" && (kinds[kind].one == "" || len(path) == 2 && path[1] == "tag" && kinds[kind].set["Tags"] != nil) {
		h.fail(w, 501, "simulator_unsupported", "This resource is not implemented here")
		return
	}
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
	answer, e := action(r.Context(), r.URL.RawQuery, body)
	if e != nil {
		h.requestError(w, e)
		return
	}
	respond(w, answer.status, answer.body)
}

type action func(ctx context.Context, query string, body map[string]any) (reply, error)

// inside runs f in one transaction and refuses a query, which only a search and an icon image read.
func (h *ResourceHandler) inside(f func(u unit, body map[string]any) (reply, error)) action {
	return func(ctx context.Context, query string, body map[string]any) (reply, error) {
		if query != "" {
			return reply{}, invalid("Query is unsupported for this operation")
		}
		return transact(ctx, h.store, func(u unit) (reply, error) { return f(u, body) })
	}
}
func (h *ResourceHandler) search(k kind, read func(unit) ([]any, error)) action {
	return func(ctx context.Context, query string, _ map[string]any) (reply, error) {
		page, e := find(ctx, h.store, k, query, read)
		return reply{200, page}, e
	}
}

// route answers the action, or the methods that the path allows, or neither for a path that does not exist here.
func (h *ResourceHandler) route(kind string, id int64, rest []string, method string) (action, string) {
	if d, ok := directories[kind]; ok {
		return h.directoryRead(d, id, rest, method)
	}
	k := kinds[kind]
	switch {
	case id == 0:
		return choose(method, map[string]action{
			"GET": h.search(k, func(u unit) ([]any, error) {
				all, e := u.resources(kind, "")
				if e != nil {
					return nil, e
				}
				return u.views(all)
			}),
			"POST": func(ctx context.Context, query string, body map[string]any) (reply, error) {
				r := resource{kind: kind}
				if kind == "note" {
					r.spec.Class = "shell"
				}
				if e := r.assign(body); e != nil { // before the transaction: it can decode an image
					return reply{}, e
				}
				answer, e := h.inside(func(u unit, _ map[string]any) (reply, error) {
					if e := u.create(&r); e != nil {
						return reply{}, e
					}
					return u.saved(r)
				})(ctx, query, nil)
				answer.status = 201
				return answer, e
			},
		})
	case len(rest) == 0:
		return choose(method, map[string]action{
			"GET": func(ctx context.Context, query string, _ map[string]any) (reply, error) {
				size := ""
				if query != "" && kind == "icon" {
					m, _, e := parseQuery(query)
					if e != nil {
						return reply{}, e
					}
					if size, _ = m["Size"].(string); iconSizes[size] == 0 || len(m) != 1 {
						return reply{}, invalid("Size must be small, medium or large")
					}
					query = ""
				}
				return h.inside(func(u unit, _ map[string]any) (reply, error) {
					r, e := u.resource(kind, id)
					if e != nil {
						return reply{}, e
					}
					if size != "" {
						return done("Image", r.spec.Images[size]), nil
					}
					view, e := u.view(r)
					return done(k.one, view), e
				})(ctx, query, nil)
			},
			"PUT": h.inside(func(u unit, body map[string]any) (reply, error) {
				r, e := u.resource(kind, id)
				if e == nil {
					e = r.assign(body)
				}
				if e == nil {
					e = u.update(r)
				}
				if e != nil {
					return reply{}, e
				}
				return u.saved(r)
			}),
			"DELETE": h.inside(func(u unit, _ map[string]any) (reply, error) { return success, u.remove(kind, id) }),
		})
	case kind == "switch" && len(rest) == 1 && rest[0] == "server":
		return choose(method, map[string]action{"GET": h.search(serverKind, func(u unit) ([]any, error) {
			if _, e := u.resource("switch", id); e != nil {
				return nil, e
			}
			return h.store.rows(u, id)
		})})
	case len(rest) == 2 && rest[0] == "to" && slices.Contains(k.to, rest[1]):
		return choose(method, map[string]action{"DELETE": h.inside(func(u unit, _ map[string]any) (reply, error) {
			return success, u.disconnect(kind, id, rest[1])
		})})
	case len(rest) == 3 && rest[0] == "to" && slices.Contains(k.to, rest[1]):
		target, e := decimalID(rest[2])
		if e != nil && rest[2] != "shared" || rest[2] == "shared" && rest[1] != "switch" {
			return nil, ""
		}
		return choose(method, map[string]action{"PUT": h.inside(func(u unit, _ map[string]any) (reply, error) {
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

// assign reads a request into a new resource, which has no ID yet, or into a stored one.
func (r *resource) assign(body map[string]any) error {
	k := kinds[r.kind]
	if e := neutralCount(body); e != nil {
		return e
	}
	for key, v := range body {
		switch {
		case key == k.one:
		case key == "OriginalExpressionHash" && r.kind == "packetfilter" && r.id != 0:
			if v != "" && v != nil && v != r.expressionHash() {
				return conflict("The rules changed after OriginalExpressionHash was read")
			}
		default:
			return unsupported("%s is not supported by this operation", key)
		}
	}
	fields, e := object(body[k.one])
	if e != nil {
		return invalid("%s must be an object", k.one)
	}
	return r.apply(fields, r.id == 0)
}

// saved answers the stored state of a resource that was just written.
func (u unit) saved(r resource) (reply, error) {
	stored, e := u.resource(r.kind, r.id)
	if e != nil {
		return reply{}, e
	}
	view, e := u.view(stored)
	return reply{200, map[string]any{kinds[r.kind].one: view, "Success": true, "is_ok": true}}, e
}
