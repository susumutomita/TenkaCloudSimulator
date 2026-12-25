package iaas

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
)

type ServerHandler struct {
	store *ServerStore
	gate
}

// NewServerHandler borrows the shared DB and creates a separate metadata namespace.
func NewServerHandler(db *sql.DB, c Config, extract ActorExtractor) (*ServerHandler, error) {
	if db == nil || extract == nil || !validConfig(c) {
		return nil, ErrInvalid
	}
	if !validZone(c.Zone) {
		return nil, ErrInvalid
	}
	store, e := NewServerStore(db, c)
	if e != nil {
		return nil, e
	}
	return &ServerHandler{store: store, gate: gate{noun: "server", config: c, extract: extract}}, nil
}
func (h *ServerHandler) requestError(w http.ResponseWriter, e error) {
	if errors.Is(e, errUnsupported) {
		h.fail(w, 400, "bad_request", "Unsupported local server metadata option")
		return
	}
	h.gate.requestError(w, e)
}
func (h *ServerHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.admit(w, r) {
		return
	}
	base := "/cloud/zone/" + h.config.Zone + "/api/cloud/1.1/server"
	collection := r.URL.Path == base
	var id int64
	if !collection {
		if !strings.HasPrefix(r.URL.Path, base+"/") {
			h.fail(w, 404, "not_found", "Local route or zone not found")
			return
		}
		tail := strings.TrimPrefix(r.URL.Path, base+"/")
		if tail == "tag" {
			h.fail(w, 501, "simulator_unsupported", "The list of server tags is not implemented")
			return
		}
		if head, suffix, nested := strings.Cut(tail, "/"); nested && suffix != "" {
			if id, e := decimalID(head); e == nil && suffix == "interface" && r.Method == "GET" {
				h.interfaces(w, r, id)
				return
			} else if e == nil {
				h.fail(w, 400, "bad_request", "Server suboperations are not implemented")
				return
			}
		}
		var e error
		id, e = decimalID(tail)
		if e != nil {
			h.fail(w, 400, "bad_request", "A canonical positive server ID is required")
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
		if r.Method == "DELETE" {
			h.remove(w, r, id, b)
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
		h.answer(w, 200, nil, r, func(u unit) (Server, error) { return h.store.get(u, id) })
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

// answer runs one operation and shows the server in the state that the same transaction left.
func (h *ServerHandler) answer(w http.ResponseWriter, status int, success any, r *http.Request, f func(unit) (Server, error)) {
	view, e := transact(r.Context(), h.store, func(u unit) (serverRow, error) {
		s, e := f(u)
		if e != nil {
			return serverRow{}, e
		}
		return u.serverView(s)
	})
	if e != nil {
		h.requestError(w, e)
		return
	}
	body := map[string]any{"Server": view, "is_ok": true}
	if success != nil {
		body["Success"] = success
	}
	respond(w, status, body)
}
func (h *ServerHandler) update(w http.ResponseWriter, r *http.Request, id int64, m map[string]any) {
	f, l, e := serverFields(m, false)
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
	h.answer(w, 200, true, r, func(u unit) (Server, error) { return h.store.update(u, id, ServerPatch{name, desc}, l) })
}
func (h *ServerHandler) list(w http.ResponseWriter, r *http.Request) {
	h.search(w, r, serverKind, func(u unit) ([]any, error) { return h.store.rows(u, 0) })
}
func (h *ServerHandler) interfaces(w http.ResponseWriter, r *http.Request, id int64) {
	h.search(w, r, kinds["interface"], func(u unit) ([]any, error) {
		if _, e := h.store.get(u, id); e != nil {
			return nil, e
		}
		held, e := u.resources("interface", " AND r.server=?", id)
		if e != nil {
			return nil, e
		}
		return u.views(held)
	})
}
func (h *ServerHandler) search(w http.ResponseWriter, r *http.Request, k kind, read func(unit) ([]any, error)) {
	page, e := find(r.Context(), h.store, k, r.URL.RawQuery, read)
	if e != nil {
		h.requestError(w, e)
		return
	}
	response(w, page)
}

// remove deletes a server and the disks in WithDisk, which must be connected to it.
func (h *ServerHandler) remove(w http.ResponseWriter, r *http.Request, id int64, body []byte) {
	var disks []int64
	if len(body) != 0 {
		m, e := parseObject(body)
		if e == nil {
			e = keys(m, "WithDisk")
		}
		list, isList := m["WithDisk"].([]any)
		if one, present := m["WithDisk"]; present && !isList {
			list = []any{one}
		}
		for _, v := range list {
			if e == nil {
				var disk int64
				disk, e = numericID(v)
				disks = append(disks, disk)
			}
		}
		slices.Sort(disks)
		disks = slices.Compact(disks)
		if e != nil {
			h.requestError(w, e)
			return
		}
	}
	_, e := transact(r.Context(), h.store, func(u unit) (any, error) {
		if _, e := h.store.get(u, id); e != nil {
			return nil, e
		}
		connected, e := u.disksOf(id)
		if e != nil {
			return nil, e
		}
		for _, disk := range disks {
			if !slices.Contains(connected, disk) {
				return nil, conflict("Disk %d is not connected to this server", disk)
			}
		}
		if e := h.store.remove(u, id); e != nil {
			return nil, e
		}
		for _, disk := range disks {
			if e := u.unlabel(onDisk, disk); e != nil {
				return nil, e
			}
			if e := ack(u.exec(nil, nil, "DELETE FROM sakura_disks WHERE id=?", disk)); e != nil {
				return nil, e
			}
		}
		return nil, nil
	})
	if e != nil {
		h.requestError(w, e)
		return
	}
	response(w, success.body)
}

// Neutral SDK defaults do not attach an Icon, private host, NIC, or Disk.
func neutralPrivateHost(v any) bool {
	if neutralObject(v) {
		return true
	}
	m, ok := v.(map[string]any)
	if !ok {
		return false
	}
	for k, x := range m {
		switch k {
		case "ID":
			n, ok := x.(json.Number)
			if !ok || string(n) != "0" {
				return false
			}
		case "Description":
			if x != "" {
				return false
			}
		case "Tags":
			if !neutralArray(x) {
				return false
			}
		default:
			return false
		}
	}
	return true
}
func serverFields(m map[string]any, create bool) (f map[string]any, l labels, e error) {
	if e = neutralCount(m); e == nil {
		e = keys(m, "Server")
	}
	if e != nil {
		return nil, l, e
	}
	if f, e = object(m["Server"]); e != nil {
		return nil, l, e
	}
	allowed := []string{"Name", "Description", "Tags", "Icon", "PrivateHost", "InterfaceDriver", "WaitDiskMigration"}
	if create {
		allowed = append(allowed, "ServerPlan", "ConnectedSwitches", "InterfaceNum")
	}
	if e = keys(f, allowed...); e != nil {
		return nil, l, e
	}
	if v, ok := f["PrivateHost"]; ok && !neutralPrivateHost(v) {
		return nil, l, errUnsupported
	}
	if v, ok := f["InterfaceDriver"]; ok && v != "virtio" {
		return nil, l, errUnsupported
	}
	if v, ok := f["WaitDiskMigration"]; ok && v != false {
		return nil, l, errUnsupported
	}
	l, e = parseLabels(f)
	return f, l, e
}

// parseInterfaces answers one entry for each interface of a new server: nil without a
// connection, 0 for the shared segment, or the ID of a switch.
func parseInterfaces(f map[string]any) ([]*int64, error) {
	list, isList := f["ConnectedSwitches"].([]any)
	if v, ok := f["InterfaceNum"]; ok {
		n, e := integer(v)
		if e != nil || n > maxServerInterfaces || len(list) > 0 {
			return nil, invalid("InterfaceNum must be 0 to %d and replaces ConnectedSwitches", maxServerInterfaces)
		}
		return make([]*int64, n), nil
	}
	if f["ConnectedSwitches"] != nil && !isList || len(list) > maxServerInterfaces {
		return nil, invalid("ConnectedSwitches must be an array of at most %d entries", maxServerInterfaces)
	}
	out := make([]*int64, len(list))
	for i, v := range list {
		if v == nil {
			continue
		}
		m, e := object(v)
		if e != nil {
			return nil, e
		}
		out[i] = new(int64)
		if len(m) == 1 && m["Scope"] == "shared" && i == 0 {
			continue
		}
		if *out[i], e = numericID(m["ID"]); e != nil || len(m) != 1 {
			return nil, invalid("An entry of ConnectedSwitches is null, a switch ID or, for the first one, the shared Scope")
		}
	}
	return out, nil
}
func (h *ServerHandler) create(w http.ResponseWriter, r *http.Request, m map[string]any) {
	f, l, e := serverFields(m, true)
	if e != nil {
		h.requestError(w, e)
		return
	}
	interfaces, e := parseInterfaces(f)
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
	plan, e := object(f["ServerPlan"])
	if e != nil {
		h.requestError(w, e)
		return
	}
	if e = keys(plan, "CPU", "MemoryMB", "Commitment", "ConfidentialVM", "GPU", "CPUModel"); e != nil {
		h.requestError(w, e)
		return
	}
	cpu, e := integer(plan["CPU"])
	if e != nil {
		h.requestError(w, e)
		return
	}
	memory, e := integer(plan["MemoryMB"])
	if e != nil {
		h.requestError(w, e)
		return
	}
	if cpu != 2 || memory != 4096 {
		h.requestError(w, errUnsupported)
		return
	}
	if v, ok := plan["Commitment"]; ok && v != "standard" {
		h.requestError(w, errUnsupported)
		return
	}
	if v, ok := plan["ConfidentialVM"]; ok && v != false {
		h.requestError(w, errUnsupported)
		return
	}
	// The documented defaults, which the example of the reference sends, choose nothing.
	if v, ok := plan["GPU"]; ok && v != json.Number("0") {
		h.requestError(w, errUnsupported)
		return
	}
	if v, ok := plan["CPUModel"]; ok && v != "uncategorized" {
		h.requestError(w, errUnsupported)
		return
	}
	in := CreateServerInput{Name: *name, CPU: 2, MemoryMB: 4096}
	if desc != nil {
		in.Description = *desc
	}
	h.answer(w, 201, "Created", r, func(u unit) (Server, error) {
		s, e := h.store.create(u, in)
		if e != nil {
			return s, e
		}
		if _, e = u.label(onServer, s.ID, l); e != nil {
			return s, e
		}
		for _, target := range interfaces {
			nic := resource{kind: "interface", server: link{ID: s.ID}}
			if e = u.create(&nic); e == nil && target != nil {
				e = u.connect("interface", nic.id, "switch", *target, invalid("Switch %d does not exist", *target))
			}
			if e != nil {
				return s, e
			}
		}
		return s, nil
	})
}
