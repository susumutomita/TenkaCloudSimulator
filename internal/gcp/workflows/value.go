package workflows

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// value is what a variable holds: nil, bool, int64, float64, string, []byte,
// *list or *object. A list or an object never changes after newList or
// newObject made it, so an assignment copies nothing and a change makes a new
// one. Its size is known when it is made, which keeps every later check cheap.
type value any

type list struct {
	items       []value
	size, depth int
}

type object struct {
	members     map[string]value
	size, depth int
}

const (
	maxData   = 512 << 10 // of all variables, and of any one value
	maxString = 256 << 10
	maxDepth  = 100 // of lists and maps in one another, as in protobuf JSON
	word      = 8   // the size of a number, and of a list or a map without its elements
)

func sizeOf(v value) int {
	switch v := v.(type) {
	case string:
		return word + len(v)
	case []byte:
		return word + len(v)
	case *list:
		return v.size
	case *object:
		return v.size
	}
	return word
}

func depthOf(v value) int {
	switch v := v.(type) {
	case *list:
		return v.depth
	case *object:
		return v.depth
	}
	return 0
}

// fits refuses a value that no variable can hold.
func fits(size, depth int) error {
	if size > maxData {
		return memoryError("The value is larger than the memory limit of %d bytes", maxData)
	}
	if depth > maxDepth {
		return valueError("The simulator holds at most %d lists and maps in one another", maxDepth)
	}
	return nil
}

func newList(items []value) (*list, error) {
	l := &list{items: items, size: word}
	for _, item := range items {
		l.size += sizeOf(item)
		l.depth = max(l.depth, depthOf(item))
	}
	l.depth++
	return l, fits(l.size, l.depth)
}

func newObject(members map[string]value) (*object, error) {
	o := &object{members: members, size: word}
	for name, member := range members {
		o.size += word + len(name) + sizeOf(member)
		o.depth = max(o.depth, depthOf(member))
	}
	o.depth++
	return o, fits(o.size, o.depth)
}

func newString(s string) (value, error) {
	if len(s) > maxString {
		return nil, memoryError("The string is larger than the limit of %d bytes", maxString)
	}
	return s, nil
}

func (o *object) keys() []string { return slices.Sorted(maps.Keys(o.members)) }

func typeOf(v value) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case int64:
		return "integer"
	case float64:
		return "double"
	case string:
		return "string"
	case []byte:
		return "bytes"
	case *list:
		return "list"
	}
	return "map"
}

// plain is v as encoding/json writes it. JSON has no bytes.
func plain(v value) (any, error) {
	switch v := v.(type) {
	case []byte:
		return nil, valueError("Bytes cannot be encoded as JSON. Encode them with base64.encode or decode them with text.decode")
	case float64:
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return nil, valueError("The double is not a finite number")
		}
		return v, nil
	case *list:
		items := make([]any, len(v.items))
		for i, item := range v.items {
			var err error
			if items[i], err = plain(item); err != nil {
				return nil, err
			}
		}
		return items, nil
	case *object:
		members := make(map[string]any, len(v.members))
		for name, member := range v.members {
			var err error
			if members[name], err = plain(member); err != nil {
				return nil, err
			}
		}
		return members, nil
	}
	return v, nil
}

func encodeJSON(v value, prefix, indent string) (string, error) {
	tree, err := plain(v)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.SetIndent(prefix, indent)
	if err := e.Encode(tree); err != nil {
		return "", valueError("The value cannot be encoded as JSON")
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// decodeJSON reads one JSON value. The caller limits the length of text.
func decodeJSON(text []byte) (value, error) {
	if !utf8.Valid(text) {
		return nil, valueError("The JSON text is not valid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(text))
	d.UseNumber()
	var tree any
	if err := d.Decode(&tree); err != nil {
		return nil, valueError("The text is not valid JSON")
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, valueError("The text is not one JSON value")
	}
	return fromJSON(tree, 0)
}

func fromJSON(tree any, depth int) (value, error) {
	if depth > maxDepth {
		return nil, fits(0, depth)
	}
	switch tree := tree.(type) {
	case json.Number:
		if n, err := strconv.ParseInt(tree.String(), 10, 64); err == nil {
			return n, nil
		}
		f, err := strconv.ParseFloat(tree.String(), 64)
		if err != nil {
			return nil, valueError("The JSON text has a number that a double cannot hold")
		}
		return f, nil
	case string:
		return newString(tree)
	case []any:
		items := make([]value, len(tree))
		for i, item := range tree {
			var err error
			if items[i], err = fromJSON(item, depth+1); err != nil {
				return nil, err
			}
		}
		return newList(items)
	case map[string]any:
		members := make(map[string]value, len(tree))
		for name, member := range tree {
			var err error
			if members[name], err = fromJSON(member, depth+1); err != nil {
				return nil, err
			}
		}
		return newObject(members)
	}
	return tree, nil
}

// frame is one element of a stack trace.
type frame struct {
	routine, step string
	at            place
}

// place is where a value stands in the source.
type place struct{ line, column, length int }

// raised is an error of a workflow, which it can catch. payload is what a
// workflow raised, or a map with a message and tags.
type raised struct {
	payload value
	text    string // the first line of the context
	at      place
	trace   []frame
	framed  bool   // the routine that it is in has its frame in trace
	final   bool   // the execution fails: no try catches this
	short   string // the payload as the history has it
}

func (r *raised) Error() string { return r.text }

// context is the stack trace as a text.
func (r *raised) context() string {
	text := r.text
	for _, f := range r.trace {
		text += fmt.Sprintf("\nin step %q, routine %q, line: %d", f.step, f.routine, f.at.line)
	}
	return text
}

func raiseTagged(tags []string, format string, args ...any) *raised {
	text := fmt.Sprintf(format, args...)
	names := make([]value, len(tags))
	for i, tag := range tags {
		names[i] = tag
	}
	tagged, _ := newList(names)
	payload, _ := newObject(map[string]value{"message": text, "tags": tagged})
	return &raised{payload: payload, text: text}
}

func typeError(format string, args ...any) error {
	return raiseTagged([]string{"TypeError"}, format, args...)
}

func valueError(format string, args ...any) error {
	return raiseTagged([]string{"ValueError"}, format, args...)
}

func keyError(format string, args ...any) error {
	return raiseTagged([]string{"KeyError", "LookupError"}, "KeyError: "+format, args...)
}

func indexError(format string, args ...any) error {
	return raiseTagged([]string{"IndexError", "LookupError"}, "IndexError: "+format, args...)
}

func memoryError(format string, args ...any) error {
	return raiseTagged([]string{"MemoryLimitExceededError", "ResourceLimitError"}, format, args...)
}

// limitError ends the execution: a workflow that caught it could go on.
func limitError(tag, format string, args ...any) error {
	r := raiseTagged([]string{tag}, format, args...)
	r.final = true
	return r
}
