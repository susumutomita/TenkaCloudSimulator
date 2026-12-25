package search

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"
)

// A value of a document is nil, a string, an int64, a float64, a bool, an
// instant, a point, a []any, or a map[string]any that has the members that were
// written. The type of its field says which.

// instant is a time in milliseconds since 1970, the precision of Azure.
type instant int64

// point is a place on the earth, in degrees.
type point struct{ lon, lat float64 }

const instantForm = "2006-01-02T15:04:05.999Z"

// The bounds of a document. maxTerm, maxObjects and maxKey are those of Azure.
const (
	maxTerm       = 32766
	maxObjects    = 3000 // in the complex collections of one document
	maxKey        = 1024
	maxDocument   = 1 << 20
	maxDocTokens  = 100000
	documentBytes = 256 // is counted for a document besides its content
	valueBytes    = 32  // and for each value, also an empty one
)

var keyForm = regexp.MustCompile(`^[A-Za-z0-9=-][A-Za-z0-9_=-]*$`)

// reader reads documents of an index. It takes nothing that the index does not
// have, and counts while it reads.
type reader struct {
	d *json.Decoder
	// count is asked for the bytes that each value takes in memory.
	count func(bytes int)
}

func newReader(b *budget, data []byte, count func(int)) *reader {
	b.work(len(data))
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	return &reader{d, count}
}

var errJSON = bad("The request body is not a JSON object of the documented form.")

func (r *reader) token() (json.Token, error) {
	t, err := r.d.Token()
	if err != nil {
		return nil, errJSON
	}
	return t, nil
}

func (r *reader) delimiter(want json.Delim) error {
	t, err := r.token()
	if err == nil && t != want {
		err = errJSON
	}
	return err
}

// members reads an object whose opening brace was read. Every name must be new.
func (r *reader) members(read func(name string) error) error {
	seen := map[string]bool{}
	for r.d.More() {
		t, err := r.token()
		if err != nil {
			return err
		}
		name, _ := t.(string)
		if seen[name] {
			return bad("A member of an object is given twice.")
		}
		seen[name] = true
		if err := read(name); err != nil {
			return err
		}
	}
	return r.delimiter('}')
}

// complex reads the members of a complex value, or of a document.
func (r *reader) complex(f *field) (map[string]any, error) {
	out := map[string]any{}
	return out, r.members(func(name string) (err error) {
		inner := f.inner[name]
		if inner == nil {
			return bad("The index has no field %.128q%s.", name, map[bool]string{true: " in " + f.path}[f.path != ""])
		}
		out[name], err = r.value(inner, inner.collection)
		return err
	})
}

func (r *reader) value(f *field, list bool) (any, error) {
	r.count(64)
	wrong := func() error { return bad("The field %s does not have a value of the type %s.", f.path, f.Type) }
	if f.kind == "GeographyPoint" && !list {
		v, ok := r.point()
		if !ok {
			return nil, wrong()
		}
		return v, nil
	}
	t, err := r.token()
	if err != nil {
		return nil, err
	}
	if list {
		out := []any{}
		if t != json.Delim('[') {
			return nil, wrong()
		}
		for r.d.More() {
			v, err := r.value(f, false)
			if err == nil && v == nil {
				err = wrong()
			}
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, r.delimiter(']')
	}
	if t == nil {
		return nil, nil
	}
	if f.kind == "ComplexType" {
		if t != json.Delim('{') {
			return nil, wrong()
		}
		return r.complex(f)
	}
	if v, ok := parse(f.kind, t); ok {
		return v, nil
	}
	return nil, wrong()
}

// parse reads the JSON form of a simple value.
func parse(kind string, t any) (any, bool) {
	switch s := t.(type) {
	case string:
		switch kind {
		case "String":
			return s, true
		case "Double":
			v, ok := map[string]float64{"NaN": math.NaN(), "INF": math.Inf(1), "-INF": math.Inf(-1)}[s]
			return v, ok
		case "DateTimeOffset":
			if len(s) > 64 {
				return nil, false
			}
			v, err := time.Parse(time.RFC3339Nano, s)
			return instant(v.UnixMilli()), err == nil && v.UTC().Year() >= 1 && v.UTC().Year() <= 9999
		}
	case bool:
		return s, kind == "Boolean"
	case json.Number:
		if len(s) > 400 {
			return nil, false
		}
		switch kind {
		case "Double":
			v, err := s.Float64()
			return v, err == nil
		case "Int32", "Int64":
			bits, _ := strconv.Atoi(kind[3:])
			v, err := strconv.ParseInt(s.String(), 10, bits)
			return v, err == nil
		}
	}
	return nil, false
}

// point reads a point of GeoJSON, or null.
func (r *reader) point() (any, bool) {
	var g *struct {
		Type        string          `json:"type"`
		Coordinates json.RawMessage `json:"coordinates"`
		CRS         json.RawMessage `json:"crs"`
	}
	if err := r.d.Decode(&g); err != nil || g == nil {
		return nil, err == nil
	}
	var at []float64
	var system struct {
		Properties struct {
			Name string `json:"name"`
		} `json:"properties"`
	}
	if len(g.Coordinates) > 200 || len(g.CRS) > 200 || g.Type != "Point" || json.Unmarshal(g.Coordinates, &at) != nil || len(at) != 2 ||
		g.CRS != nil && (json.Unmarshal(g.CRS, &system) != nil || system.Properties.Name != "EPSG:4326") {
		return nil, false
	}
	p := point{at[0], at[1]}
	return p, p.valid()
}

func (p point) valid() bool { return math.Abs(p.lon) <= 180 && math.Abs(p.lat) <= 90 }

// action is one entry of an indexing batch.
type action struct {
	kind, key string
	document  map[string]any
}

// batch reads the body of an indexing request.
func (x *index) batch(b *budget, data []byte) ([]*action, error) {
	r := newReader(b, data, b.keep)
	var out []*action
	err := r.delimiter('{')
	if !utf8.Valid(data) {
		err = errJSON
	}
	if err != nil {
		return nil, err
	}
	if err := r.members(func(name string) error {
		if name != "value" {
			return bad("An indexing request has the member value only.")
		}
		if err := r.delimiter('['); err != nil {
			return err
		}
		for r.d.More() {
			if len(out) == maxBatch {
				return bad("An indexing request has at most %d documents.", maxBatch)
			}
			a, err := x.action(b, r)
			if err != nil {
				return bad("actions[%d]: %s", len(out), failureOf(err).message)
			}
			out = append(out, a)
		}
		return r.delimiter(']')
	}); err != nil {
		return nil, err
	}
	if _, err := r.d.Token(); !errors.Is(err, io.EOF) {
		return nil, errJSON
	}
	if len(out) == 0 {
		return nil, bad("An indexing request needs at least one document.")
	}
	return out, nil
}

func (x *index) action(b *budget, r *reader) (*action, error) {
	var text json.RawMessage
	if r.d.Decode(&text) != nil {
		return nil, errJSON
	}
	// The action can be the last member, but says how to read the others.
	kind, err := newReader(b, text, nil).kind()
	if err != nil {
		return nil, err
	}
	a := &action{kind: kind, document: map[string]any{}}
	r = newReader(b, text, r.count)
	if err := r.delimiter('{'); err != nil {
		return nil, err
	}
	err = r.members(func(name string) (err error) {
		f := x.root.inner[name]
		// As in Azure, a deletion ignores all members besides the key.
		if name == "@search.action" || kind == "delete" && f != x.key {
			r.count(64)
			return r.skip()
		}
		if f == nil {
			return bad("The index has no field %.128q.", name)
		}
		a.document[name], err = r.value(f, f.collection)
		return err
	})
	if err != nil {
		return nil, err
	}
	a.key, _ = a.document[x.key.Name].(string)
	if len(a.key) > maxKey || !keyForm.MatchString(a.key) {
		return nil, bad("A document needs its key: 1 to %d letters, digits, dashes, underscores and equal signs, and no underscore at the start.", maxKey)
	}
	return a, nil
}

func (r *reader) skip() error {
	var text json.RawMessage
	if r.d.Decode(&text) != nil {
		return errJSON
	}
	return nil
}

// kind reads what an action is, and nothing else of it.
func (r *reader) kind() (string, error) {
	kind := "upload"
	if err := r.delimiter('{'); err != nil {
		return "", err
	}
	for r.d.More() {
		name, err := r.token()
		if err == nil && name != "@search.action" {
			err = r.skip()
		} else if err == nil {
			var t json.Token
			t, err = r.token()
			if kind, _ = t.(string); err == nil && !slices.Contains([]string{"upload", "merge", "mergeOrUpload", "delete"}, kind) {
				err = bad("@search.action must be upload, merge, mergeOrUpload or delete.")
			}
		}
		if err != nil {
			return "", err
		}
	}
	return kind, nil
}

// decode reads a stored document.
func (x *index) decode(b *budget, body string) map[string]any {
	r := newReader(b, []byte(body), b.work)
	if err := r.delimiter('{'); err != nil {
		panic(spent{errStored})
	}
	out, err := r.complex(x.root)
	if err != nil {
		panic(spent{errStored})
	}
	return out
}

var errStored = errors.New("a stored document does not fit its index")

// merge puts the members of change into a copy of old. A complex value is
// merged by its members, and every other value is replaced, also a list.
func merge(f *field, old, change map[string]any) map[string]any {
	out := make(map[string]any, len(old)+len(change))
	copyTo(out, old)
	for name, v := range change {
		inner := f.inner[name]
		before, had := out[name].(map[string]any)
		now, given := v.(map[string]any)
		if had && given && !inner.collection {
			v = merge(inner, before, now)
		}
		out[name] = v
	}
	return out
}

// weigh returns the stored form of a document, the bytes and the terms that
// are counted for it, or why it cannot be stored.
func (x *index) weigh(b *budget, document map[string]any) (body string, size, terms int, err error) {
	// A document that makes too many terms is no reason to stop the whole batch.
	defer func() {
		if r := recover(); r == any(spent{errTerms}) {
			err = errTerms
		} else if r != nil {
			panic(r)
		}
	}()
	tooLarge := bad("A document has at most %d bytes, with %d bytes for each value.", maxDocument, valueBytes)
	values, objects, texts := 0, 0, 0
	var visit func(f *field, v any) error
	visit = func(f *field, v any) error {
		b.work(1)
		if values++; v == nil {
			return nil
		}
		switch v := v.(type) {
		case []any:
			for _, item := range v {
				if err := visit(f, item); err != nil {
					return err
				}
			}
		case map[string]any:
			if f.collection {
				if objects++; objects > maxObjects {
					return bad("A document has at most %d objects in its collections.", maxObjects)
				}
			}
			for name, item := range v {
				if err := visit(f.inner[name], item); err != nil {
					return err
				}
			}
		case string:
			// This comes first: the terms of a text take many times its memory.
			if texts += len(v); texts > maxDocument {
				return tooLarge
			}
			long := len(v) > maxTerm && (*f.Filterable || *f.Sortable || *f.Facetable)
			if *f.Searchable && !long {
				tokens := f.index.tokens(b, v)
				terms += len(tokens)
				for _, t := range tokens {
					long = long || len(t.text) > maxTerm
				}
			}
			if long {
				return bad("The field %s contains a term that is too large to process. The max length for UTF-8 encoded terms is %d bytes.", f.path, maxTerm)
			}
			if terms > maxDocTokens {
				return bad("A document has at most %d terms in its searchable fields.", maxDocTokens)
			}
		}
		return nil
	}
	if err := visit(x.root, document); err != nil {
		return "", 0, 0, err
	}
	out := &bytes.Buffer{}
	write(b, out, x.root, document, nil, false)
	if size = out.Len() + documentBytes + values*valueBytes; size > maxDocument {
		return "", 0, 0, tooLarge
	}
	return out.String(), size, terms, nil
}

// write writes a value as JSON and counts it. shown says which fields are
// written; nil means all. With blanks, every field is there: null or an empty
// list for one that the document does not have.
func write(b *budget, out *bytes.Buffer, f *field, v any, shown map[*field]bool, blanks bool) {
	switch v := v.(type) {
	case nil:
		out.WriteString(map[bool]string{true: "[]", false: "null"}[f.collection])
	case []any:
		out.WriteByte('[')
		for i, item := range v {
			if b.keep(1); i > 0 {
				out.WriteByte(',')
			}
			write(b, out, f, item, shown, blanks)
		}
		out.WriteByte(']')
	case map[string]any:
		out.WriteByte('{')
		writeMembers(b, out, f, v, shown, blanks, true)
		out.WriteByte('}')
	default:
		data, _ := json.Marshal(plain(v))
		b.keep(len(data))
		out.Write(data)
	}
}

func writeMembers(b *budget, out *bytes.Buffer, f *field, v map[string]any, shown map[*field]bool, blanks, first bool) {
	for _, inner := range f.Fields {
		item, given := v[inner.Name]
		if shown != nil && !shown[inner] || !blanks && (!given || item == nil) {
			continue
		}
		if !first {
			out.WriteByte(',')
		}
		first = false
		b.keep(len(inner.Name) + 8)
		out.WriteString(`"` + inner.Name + `":`)
		write(b, out, inner, item, shown, blanks)
	}
}

// plain is a simple value in a form that encoding/json writes correctly.
func plain(v any) any {
	switch v := v.(type) {
	case float64:
		switch {
		case math.IsNaN(v):
			return "NaN"
		case math.IsInf(v, 0):
			return map[bool]string{true: "INF", false: "-INF"}[v > 0]
		}
	case instant:
		return time.UnixMilli(int64(v)).UTC().Format(instantForm)
	case point:
		return map[string]any{"type": "Point", "coordinates": []float64{v.lon, v.lat}}
	}
	return v
}
