package catalog

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
)

// Before a request of a test is sent, it is sent with one part of its input
// changed, left out or added, once for each part and change of an operation. An
// operation may refuse such an input, but never fail. Nothing of it stays.
type inputChange struct {
	name  string
	input map[string]any
}

var inputChanges sync.Map // inputChange.name -> true

// changedInputs returns the changes of the input that haven't been sent yet.
func (w *walker) changedInputs(op *Op, raw map[string]any) []inputChange {
	official := w.b.model.Operations[op.Name].Input
	if official == "" || len(raw) == 0 {
		return nil
	}
	w.remember("", raw)
	var out []inputChange
	w.changes(Member{Shape: official}, "", w.b.spec.Model+" "+op.Name, raw, 0, func(name string, value any) {
		if _, sent := inputChanges.Load(name); !sent {
			out = append(out, inputChange{name, value.(map[string]any)})
		}
	})
	return out
}

// changes yields each changed value of the member with a name for the change.
func (w *walker) changes(member Member, name, path string, value any, depth int, yield func(string, any)) {
	shape := w.b.model.shape(member.Shape)
	if shape.Document {
		changedDocument(value, path, 0, yield)
		return
	}
	if (shape.Type == "list") != isA[[]any](value) || (shape.Type == "structure" || shape.Type == "map") != isA[map[string]any](value) {
		return // The test has sent another type.
	}
	switch v := value.(type) {
	case map[string]any:
		with := func(key string, item any) map[string]any {
			out := maps.Clone(v)
			out[key] = item
			return out
		}
		if shape.Type == "map" {
			yield(path+" empty", map[string]any{})
			yield(path+" more", with("other", "other"))
			for _, key := range slices.Sorted(maps.Keys(v))[:min(len(v), 1)] {
				w.changes(*shape.Value, "value", path+"{}", v[key], depth+1, func(p string, item any) { yield(p, with(key, item)) })
			}
			return
		}
		for _, inner := range shape.sortedMembers() {
			wire, below := shape.Members[inner].wire(inner), path+"."+inner
			if old, given := v[wire]; given {
				without := maps.Clone(v)
				delete(without, wire)
				yield(below+" absent", without)
				w.changes(shape.Members[inner], inner, below, old, depth+1, func(p string, item any) { yield(p, with(wire, item)) })
				continue
			}
			for w.variant = range 2 {
				if item, ok := w.value(shape.Members[inner], inner, depth+1, 0); ok {
					yield(fmt.Sprint(below, " added ", w.variant), with(wire, item))
				}
			}
			w.variant = 0
		}
	case []any:
		if len(v) == 0 {
			return
		}
		yield(path+" empty", []any{})
		yield(path+" twice", append(slices.Clone(v), v[0]))
		w.changes(*shape.Member, strings.TrimSuffix(name, "s"), path+"[]", v[0], depth+1, func(p string, item any) {
			yield(p, append([]any{item}, v[1:]...))
		})
	case json.Number:
		for _, other := range []string{"0", "-1", "1", "1.5", "100000", "10000000000000"} {
			yield(path+" "+other, json.Number(other))
		}
	case bool:
		yield(path+" inverse", !v)
	case string:
		if len(shape.Enum) > 0 {
			for _, other := range shape.Enum[:min(len(shape.Enum), 6)] {
				yield(path+" "+other, other)
			}
			return
		}
		for i, other := range []string{"", "other", v + "x", v + strings.Repeat("0", 300), "?", "{}", "{", "0"} {
			yield(fmt.Sprint(path, " text ", i), other)
		}
		if strings.HasPrefix(v, "arn:") {
			parts := strings.SplitN(v, ":", 6)
			for i, other := range []string{2: "other", 3: "eu-west-1", 4: "111111111111", 5: "other/other"} {
				if i < len(parts) && other != "" {
					yield(fmt.Sprint(path, " arn ", i), strings.Join(slices.Concat(parts[:i], []string{other}, parts[i+1:]), ":"))
				}
			}
		}
		if strings.HasPrefix(strings.TrimSpace(v), "{") {
			var document any
			if json.Unmarshal([]byte(v), &document) == nil {
				changedDocument(document, path+" document", 0, func(p string, item any) {
					text, _ := json.Marshal(item)
					yield(p, string(text))
				})
			}
		}
	}
}

func isA[T any](value any) bool { _, ok := value.(T); return ok }

// changedDocument yields the JSON document without each of its members and with
// another value for it.
func changedDocument(document any, path string, depth int, yield func(string, any)) {
	if depth > 6 {
		return
	}
	switch v := document.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			with := func(p string, item any) {
				out := maps.Clone(v)
				out[key] = item
				yield(p, out)
			}
			without := maps.Clone(v)
			delete(without, key)
			yield(path+"."+key+" absent", without)
			with(path+"."+key+" number", 1)
			with(path+"."+key+" text", "other")
			with(path+"."+key+" list", []any{})
			changedDocument(v[key], path+"."+key, depth+1, with)
		}
	case []any:
		if len(v) > 0 {
			changedDocument(v[0], path+"[]", depth+1, func(p string, item any) { yield(p, append([]any{item}, v[1:]...)) })
		}
	}
}

// sweepInputs sends the changes of an input that the operation accepts.
func (h *harness) sweepInputs(w *walker, req func() *http.Request, op *Op, region string, raw map[string]any) {
	h.t.Helper()
	if !h.quiet() {
		return
	}
	defer h.busy.Unlock()
	changes := (&walker{h: h, b: w.b, seen: w.seen}).changedInputs(op, raw)
	if len(changes) == 0 {
		return
	}
	send := func(input map[string]any) (*httptest.ResponseRecorder, bool) {
		recorder := httptest.NewRecorder()
		if h.faults.hold(true) != nil {
			return recorder, true // the test has closed the database
		}
		h.faults.faults.refused.Store(false)
		h.faults.faults.refuse.Store(true)
		func() {
			defer func() {
				if failure := recover(); failure != nil {
					recorder.Code = 500
					fmt.Fprintf(recorder.Body, "panic: %v\n%s", failure, debug.Stack())
				}
			}()
			h.engine.run(recorder, req(), w.b, op, region, input)
		}()
		h.faults.faults.refuse.Store(false)
		if err := h.faults.hold(false); err != nil {
			h.t.Fatal(err)
		}
		return recorder, h.faults.faults.refused.Load()
	}
	defer h.keepCalls()()
	if recorder, refused := send(raw); recorder.Code >= 300 && !refused {
		return
	}
	for _, change := range changes {
		if _, sent := inputChanges.LoadOrStore(change.name, true); sent {
			continue
		}
		if recorder, refused := send(change.input); recorder.Code >= 500 && recorder.Code != 501 && !refused {
			input, _ := json.Marshal(change.input)
			h.t.Errorf("%s: %d %.2000s\ninput %.600s", change.name, recorder.Code, recorder.Body, input)
		}
	}
}

// decoded returns the operation and the input tree of a request.
func (h *harness) decoded(req *http.Request, body []byte) (b *binding, op *Op, region string, raw map[string]any) {
	var labels map[string]string
	var unresolved *resolution
	var err error
	if b = h.engine.queryBinding(req); b != nil {
		form, _ := url.ParseQuery(string(body))
		op = b.ops[form.Get("Action")]
		form.Del("Action")
		form.Del("Version")
		if op != nil {
			raw, err = queryInput(b.model, b.model.Operations[op.Name], form)
		}
	} else if b, op, labels, unresolved = h.engine.resolve(req); unresolved != nil {
		return nil, nil, "", nil
	} else if b.model.Metadata.Protocol == "json" {
		raw, err = decodeJSONObject(body)
	} else {
		raw, err = restInput(b.model, b.model.Operations[op.Name], req, labels, body)
	}
	if region, regionErr := h.engine.region(req, b); err == nil && regionErr == nil && op != nil {
		return b, op, region, raw
	}
	return nil, nil, "", nil
}
