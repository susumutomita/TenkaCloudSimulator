package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
)

// gqlMaxOutput bounds the bytes of one response. The quota of the evaluated
// response of one resolver is the same 5 MB.
const gqlMaxOutput = 5 << 20

// gqlObject is a JSON object that keeps the order of the query's fields.
type gqlObject []gqlEntry

type gqlEntry struct {
	key   string
	value any
}

// gqlEncode writes JSON. The event of a function has a limit, which stops it at
// once: a large variable can stand in many places.
func gqlEncode(value any, limit int) ([]byte, error) {
	var out []byte
	var write func(any) error
	write = func(value any) error {
		switch v := value.(type) {
		case map[string]any:
			object := make(gqlObject, 0, len(v))
			for _, key := range slices.Sorted(maps.Keys(v)) {
				object = append(object, gqlEntry{key, v[key]})
			}
			return write(object)
		case gqlObject:
			out = append(out, '{')
			for i, entry := range v {
				if i > 0 {
					out = append(out, ',')
				}
				key, _ := json.Marshal(entry.key)
				out = append(append(out, key...), ':')
				if err := write(entry.value); err != nil {
					return err
				}
			}
			out = append(out, '}')
		case []any:
			out = append(out, '[')
			for i, item := range v {
				if i > 0 {
					out = append(out, ',')
				}
				if err := write(item); err != nil {
					return err
				}
			}
			out = append(out, ']')
		default:
			raw, err := json.Marshal(v)
			if err != nil {
				return err
			}
			out = append(out, raw...)
		}
		if len(out) > limit {
			return &AppSyncFailure{"RequestTooLargeException", "The resolver context exceeds the local 256 KiB Lambda event limit."}
		}
		return nil
	}
	err := write(value)
	return out, err
}

// gqlRun executes the nodes of one plan, one field after the other.
type gqlRun struct {
	ctx   context.Context // ends with the request execution time
	lines []int           // of the document, for error locations
	// call runs a resolver; source is the parent object, nil for a root field.
	call                      func(ctx context.Context, n *gqlNode, source any) (any, error)
	depthLimit, resolverLimit int
	resolvers, size           int
	errors                    []any
}

// gqlLines lists the offsets at which the lines of a document start.
func gqlLines(source string) []int {
	lines := []int{0}
	for i := range len(source) {
		if source[i] == '\n' {
			lines = append(lines, i+1)
		}
	}
	return lines
}

// gqlLocation is the member locations of an error.
func gqlLocation(lines []int, pos int) []any {
	line, _ := slices.BinarySearch(lines, pos+1)
	return []any{map[string]any{"line": line, "column": pos + 1 - lines[line-1], "sourceName": nil}}
}

// gqlSize is the length of a value in JSON.
func gqlSize(value any) int {
	raw, _ := gqlEncode(value, math.MaxInt)
	return len(raw)
}

func (x *gqlRun) spend(bytes int) {
	if x.size += bytes; x.size > gqlMaxOutput {
		panic(&appSyncRefusal{400, "BadRequestException", "The response is larger than 5 MiB, the simulator's bound. The resolvers that ran keep their effects."})
	}
}

// record keeps one error. The path of each one repeats the keys above it.
func (x *gqlRun) record(path []any, rest ...gqlEntry) {
	entry := append(gqlObject{{"path", slices.Clone(path)}}, rest...)
	x.spend(gqlSize(entry) + len("null,"))
	x.errors = append(x.errors, entry)
}

// misfit records a value that does not fit the schema, in the form that the
// troubleshooting page of the AWS AppSync Developer Guide shows.
func (x *gqlRun) misfit(path []any, format string, args ...any) {
	x.record(path, gqlEntry{"locations", nil}, gqlEntry{"message", fmt.Sprintf(format, args...)})
}

// fail records a field that was not resolved, in the form that the resolver
// mapping template reference for AWS Lambda shows.
func (x *gqlRun) fail(n *gqlNode, path []any, errorType, format string, args ...any) {
	x.record(path, gqlEntry{"data", nil}, gqlEntry{"errorType", errorType}, gqlEntry{"errorInfo", nil},
		gqlEntry{"locations", gqlLocation(x.lines, n.pos)}, gqlEntry{"message", fmt.Sprintf(format, args...)})
}

// object completes one object. It reports false when a non-null field has no
// value, which makes the object itself null.
func (x *gqlRun) object(nodes []*gqlNode, source any, path []any) (any, bool) {
	out := make(gqlObject, 0, len(nodes))
	for _, n := range nodes {
		value, ok := x.field(n, source, append(path[:len(path):len(path)], n.key))
		if !ok {
			return nil, false
		}
		x.spend(len(n.key) + 4)
		out = append(out, gqlEntry{n.key, value})
	}
	return out, true
}

func (x *gqlRun) field(n *gqlNode, source any, path []any) (any, bool) {
	if n.typ == nil {
		x.spend(gqlSize(n.parent))
		return n.parent, true
	}
	before := len(x.errors)
	value := x.value(n, source, path)
	if len(x.errors) > before {
		return nil, !n.typ.nonNull
	}
	return x.complete(n, n.typ, value, path)
}

// value resolves a field; an error that it records leaves the field null.
func (x *gqlRun) value(n *gqlNode, source any, path []any) any {
	switch {
	case x.ctx.Err() != nil:
		x.fail(n, path, "ExecutionTimeout", "The request passed the execution time of 30 seconds.")
	case n.denied:
		x.fail(n, path, "Unauthorized", "Not Authorized to access %s on type %s", n.name, n.parent)
	case x.depthLimit > 0 && n.depth > x.depthLimit:
		x.fail(n, path, "QueryDepthLimitReached", "The query depth limit of the API is %d.", x.depthLimit)
	case n.resolver == nil:
		object, _ := source.(map[string]any)
		return object[n.name]
	case x.resolvers >= x.resolverLimit:
		x.fail(n, path, "ResolverExecutionLimitReached", "The request runs at most %d resolvers.", x.resolverLimit)
	default:
		x.resolvers++
		value, err := x.call(x.ctx, n, source)
		var failure *AppSyncFailure
		switch {
		case x.ctx.Err() != nil:
			return x.value(n, source, path) // Records the timeout.
		case errors.As(err, &failure):
			x.fail(n, path, failure.Type, "%s", failure.Message)
		case err != nil:
			x.fail(n, path, "InternalFailure", "The simulator could not run the resolver.")
		}
		return value
	}
	return nil
}

// complete fits a resolved value to the type of its field. A value that does
// not fit is null with an error; a null that the type forbids is reported
// once and passed to the parent.
func (x *gqlRun) complete(n *gqlNode, typ *sdlTypeRef, value any, path []any) (any, bool) {
	before := len(x.errors)
	out := x.fit(n, typ, value, path)
	if out != nil || !typ.nonNull {
		return out, true
	}
	if len(x.errors) == before {
		x.misfit(path, "Cannot return null for non-nullable type: '%s' within parent '%s' (%s)", typ.base(), n.parent, gqlPath(path))
	}
	return nil, false
}

func gqlPath(path []any) string {
	var b strings.Builder
	for _, part := range path {
		fmt.Fprintf(&b, "/%v", part)
	}
	return b.String()
}

func gqlKind(value any) string {
	switch value.(type) {
	case map[string]any:
		return "OBJECT"
	case []any:
		return "LIST"
	}
	return "SCALAR"
}

func (x *gqlRun) fit(n *gqlNode, typ *sdlTypeRef, value any, path []any) any {
	x.spend(4)
	mismatch := func(expected string) any {
		x.misfit(path, "Can't resolve value (%s) : type mismatch error, expected type %s, got %s", gqlPath(path), expected, gqlKind(value))
		return nil
	}
	if value == nil {
		return nil
	}
	if typ.of != nil {
		items, ok := value.([]any)
		if !ok {
			return mismatch("LIST")
		}
		out := make([]any, len(items))
		for i, item := range items {
			if out[i], ok = x.complete(n, typ.of, item, append(path[:len(path):len(path)], i)); !ok {
				return nil
			}
		}
		return out
	}
	if n.children != nil {
		object, ok := value.(map[string]any)
		if !ok {
			return mismatch("OBJECT")
		}
		nodes, exact := n.children[typ.name]
		if !exact {
			name, _ := object["__typename"].(string)
			if nodes, ok = n.children[name]; !ok {
				x.misfit(path, "The value (%s) needs a __typename that names an object type of %s.", gqlPath(path), typ.name)
				return nil
			}
		}
		out, _ := x.object(nodes, object, path)
		return out
	}
	text, isText := value.(string)
	if values := n.values; values != nil {
		if isText && values[text] {
			x.spend(gqlSize(text))
			return text
		}
	} else if out, ok := gqlOutputScalar(typ.name, value); ok {
		x.spend(gqlSize(out))
		return out
	}
	x.misfit(path, "Can't serialize value (%s) : it is not a valid %s.", gqlPath(path), typ.name)
	return nil
}

// gqlOutputScalar writes a value a resolver returned. It is more lenient than
// an input: numbers can be text, and text can be a number or a Boolean.
func gqlOutputScalar(name string, value any) (any, bool) {
	number, isNumber := value.(json.Number)
	flag, isFlag := value.(bool)
	text, isText := value.(string)
	switch {
	case name == "AWSJSON" && !(isText && json.Valid([]byte(text))):
		raw, err := json.Marshal(value)
		return string(raw), err == nil
	case name == "AWSJSON":
		return text, true
	case (name == "String" || name == "ID") && isNumber:
		return number.String(), true
	case (name == "String" || name == "ID") && isFlag:
		return fmt.Sprint(flag), true
	case (name == "Int" || name == "Float" || name == "AWSTimestamp") && isText:
		parsed, ok := gqlJSON(text)
		if _, isNumber = parsed.(json.Number); !ok || !isNumber {
			return nil, false
		}
		value = parsed
	}
	return gqlInputScalar(name, value, true)
}
