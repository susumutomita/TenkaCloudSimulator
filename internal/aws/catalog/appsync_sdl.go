package catalog

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"
)

// A bounded reader of the GraphQL schema definition language for AWS AppSync
// schemas. It checks the type-system grammar of the GraphQL specification and
// the rules listed in appSyncSchemaRules; it runs no query and applies no
// directive. The result names every type with its kind and, for object,
// interface and input types, its fields, which is what attaching a resolver
// to a field needs.

const sdlBOM = "\xef\xbb\xbf"

const (
	sdlMaxDepth  = 32     // nesting of list types and of constant values
	sdlMaxTokens = 100000 // lexical tokens in one document
)

// appSyncScalars are the default GraphQL scalars and the scalars the AWS
// AppSync Developer Guide page "Scalar types in GraphQL" defines.
var appSyncScalars = map[string]bool{
	"ID": true, "String": true, "Int": true, "Float": true, "Boolean": true,
	"AWSDate": true, "AWSTime": true, "AWSDateTime": true, "AWSTimestamp": true, "AWSEmail": true,
	"AWSJSON": true, "AWSPhone": true, "AWSURL": true, "AWSIPAddress": true,
}

var sdlDirectiveLocations = map[string]bool{
	"QUERY": true, "MUTATION": true, "SUBSCRIPTION": true, "FIELD": true, "FRAGMENT_DEFINITION": true, "FRAGMENT_SPREAD": true,
	"INLINE_FRAGMENT": true, "VARIABLE_DEFINITION": true, "SCHEMA": true, "SCALAR": true, "OBJECT": true, "FIELD_DEFINITION": true,
	"ARGUMENT_DEFINITION": true, "INTERFACE": true, "UNION": true, "ENUM": true, "ENUM_VALUE": true, "INPUT_OBJECT": true,
	"INPUT_FIELD_DEFINITION": true,
}

type sdlToken struct {
	kind byte // 'n' name, 'i' integer, 'f' float, 's' string, 'p' punctuator, 0 end
	text string
	line int
}

type sdlError struct {
	line int
	msg  string
}

func (e *sdlError) Error() string { return fmt.Sprintf("line %d: %s", e.line, e.msg) }

func sdlFail(line int, format string, args ...any) {
	panic(&sdlError{line: line, msg: fmt.Sprintf(format, args...)})
}

func sdlNameStart(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

func sdlDigit(c byte) bool { return c >= '0' && c <= '9' }

// sdlLex splits a document into tokens. Commas, white space, a byte-order
// mark and comments are ignored, as the specification says.
func sdlLex(src string) []sdlToken {
	var out []sdlToken
	line := 1
	for i := 0; i < len(src); {
		c := src[i]
		switch {
		case c == '\n':
			line++
			i++
		case c == '\r':
			line++
			i++
			if i < len(src) && src[i] == '\n' {
				i++
			}
		case c == ' ' || c == '\t' || c == ',':
			i++
		case strings.HasPrefix(src[i:], sdlBOM):
			i += 3
		case c == '#':
			for i < len(src) && src[i] != '\n' && src[i] != '\r' {
				if src[i] < 0x20 && src[i] != '\t' {
					sdlFail(line, "a control character is not allowed in a comment")
				}
				i++
			}
		case sdlNameStart(c):
			start := i
			for i < len(src) && (sdlNameStart(src[i]) || sdlDigit(src[i])) {
				i++
			}
			out = append(out, sdlToken{'n', src[start:i], line})
		case c == '-' || sdlDigit(c):
			kind, end := sdlNumber(src, i, line)
			out = append(out, sdlToken{kind, src[i:end], line})
			i = end
		case c == '"':
			end, lines := sdlString(src, i, line)
			out = append(out, sdlToken{'s', src[i:end], line})
			line += lines
			i = end
		case strings.HasPrefix(src[i:], "..."):
			out = append(out, sdlToken{'p', "...", line})
			i += 3
		case strings.IndexByte("!$&():=@[]{|}", c) >= 0:
			out = append(out, sdlToken{'p', string(c), line})
			i++
		default:
			r, _ := utf8.DecodeRuneInString(src[i:])
			sdlFail(line, "unexpected character %q", r)
		}
		if len(out) > sdlMaxTokens {
			sdlFail(line, "the document has more than %d tokens, the simulator's bound", sdlMaxTokens)
		}
	}
	return append(out, sdlToken{0, "end of document", line})
}

func sdlNumber(src string, i, line int) (byte, int) {
	kind := byte('i')
	if src[i] == '-' {
		i++
	}
	if i >= len(src) || !sdlDigit(src[i]) {
		sdlFail(line, "a number needs a digit")
	}
	if src[i] == '0' {
		i++
		if i < len(src) && sdlDigit(src[i]) {
			sdlFail(line, "a number must not have a leading zero")
		}
	}
	for i < len(src) && sdlDigit(src[i]) {
		i++
	}
	if i < len(src) && src[i] == '.' {
		kind = 'f'
		i++
		if i >= len(src) || !sdlDigit(src[i]) {
			sdlFail(line, "a fraction needs a digit")
		}
		for i < len(src) && sdlDigit(src[i]) {
			i++
		}
	}
	if i < len(src) && (src[i] == 'e' || src[i] == 'E') {
		kind = 'f'
		i++
		if i < len(src) && (src[i] == '+' || src[i] == '-') {
			i++
		}
		if i >= len(src) || !sdlDigit(src[i]) {
			sdlFail(line, "an exponent needs a digit")
		}
		for i < len(src) && sdlDigit(src[i]) {
			i++
		}
	}
	if i < len(src) && (sdlNameStart(src[i]) || src[i] == '.') {
		sdlFail(line, "a number must not be followed by a name or a dot")
	}
	return kind, i
}

// sdlString returns the end of the string token that starts at i and the
// number of line terminators inside it.
func sdlString(src string, i, line int) (int, int) {
	if strings.HasPrefix(src[i:], `"""`) {
		lines := 0
		for j := i + 3; j < len(src); j++ {
			switch {
			case strings.HasPrefix(src[j:], `\"""`):
				j += 3
			case strings.HasPrefix(src[j:], `"""`):
				return j + 3, lines
			case src[j] == '\n' || src[j] == '\r' && !strings.HasPrefix(src[j:], "\r\n"):
				lines++
			case src[j] < 0x20 && src[j] != '\t' && src[j] != '\r':
				sdlFail(line+lines, "a control character is not allowed in a block string")
			}
		}
		sdlFail(line, "the block string is not terminated")
	}
	for j := i + 1; j < len(src); j++ {
		switch c := src[j]; {
		case c == '"':
			return j + 1, 0
		case c < 0x20 && c != '\t':
			sdlFail(line, "a string must end on the line it starts on and hold no control character")
		case c == '\\':
			j++
			if j >= len(src) {
				break
			}
			if src[j] == 'u' {
				if j+4 >= len(src) || !sdlHex(src[j+1:j+5]) {
					sdlFail(line, `\u needs four hexadecimal digits`)
				}
				j += 4
			} else if strings.IndexByte(`"\/bfnrt`, src[j]) < 0 {
				sdlFail(line, "unknown string escape")
			}
		}
	}
	sdlFail(line, "the string is not terminated")
	return 0, 0
}

func sdlHex(text string) bool {
	for i := 0; i < len(text); i++ {
		c := text[i]
		if !sdlDigit(c) && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// sdlType is one defined type: its kind and the names of its fields.
type sdlType struct {
	kind       string // object, interface, union, enum, input
	line       int
	fields     map[string]bool
	implements []string
	members    []string
}

type sdlRef struct {
	name  string
	input bool // the position needs an input type
	line  int
}

type sdlSchema struct {
	types map[string]*sdlType
	roots map[string]string // query, mutation, subscription -> type name
}

type sdlParser struct {
	toks       []sdlToken
	pos        int
	schema     *sdlSchema
	refs       []sdlRef
	schemaLine int
	directives map[string]bool
}

func (p *sdlParser) peek() sdlToken { return p.toks[p.pos] }

func (p *sdlParser) next() sdlToken {
	t := p.toks[p.pos]
	if t.kind != 0 {
		p.pos++
	}
	return t
}

func (p *sdlParser) isPunct(text string) bool {
	t := p.peek()
	return t.kind == 'p' && t.text == text
}

func (p *sdlParser) skip(text string) bool {
	if p.isPunct(text) {
		p.pos++
		return true
	}
	return false
}

func (p *sdlParser) expect(text string) {
	if t := p.peek(); !p.skip(text) {
		sdlFail(t.line, "expected %q but found %q", text, t.text)
	}
}

func (p *sdlParser) name(what string) sdlToken {
	t := p.next()
	if t.kind != 'n' {
		sdlFail(t.line, "expected %s but found %q", what, t.text)
	}
	return t
}

func (p *sdlParser) declared(what string) sdlToken {
	t := p.name(what)
	if strings.HasPrefix(t.text, "__") {
		sdlFail(t.line, "the name %s is reserved: it starts with two underscores", t.text)
	}
	return t
}

func (p *sdlParser) description() {
	if p.peek().kind == 's' {
		p.pos++
	}
}

// value reads one constant value; a variable is not a constant.
func (p *sdlParser) value(depth int) {
	t := p.next()
	if depth > sdlMaxDepth {
		sdlFail(t.line, "values nest deeper than %d, the simulator's bound", sdlMaxDepth)
	}
	switch {
	case t.kind == 'i' || t.kind == 'f' || t.kind == 's' || t.kind == 'n':
	case t.kind == 'p' && t.text == "[":
		for !p.skip("]") {
			p.value(depth + 1)
		}
	case t.kind == 'p' && t.text == "{":
		seen := map[string]bool{}
		for !p.skip("}") {
			field := p.name("an object field name")
			if seen[field.text] {
				sdlFail(field.line, "the object value repeats the field %s", field.text)
			}
			seen[field.text] = true
			p.expect(":")
			p.value(depth + 1)
		}
	default:
		sdlFail(t.line, "expected a constant value but found %q", t.text)
	}
}

func (p *sdlParser) directiveUses() {
	for p.skip("@") {
		p.name("a directive name")
		if p.skip("(") {
			seen := map[string]bool{}
			for {
				arg := p.name("an argument name")
				if seen[arg.text] {
					sdlFail(arg.line, "the directive repeats the argument %s", arg.text)
				}
				seen[arg.text] = true
				p.expect(":")
				p.value(0)
				if p.skip(")") {
					break
				}
			}
		}
	}
}

// typeRef reads a type reference and records the named type it ends in.
func (p *sdlParser) typeRef(input bool, depth int) {
	t := p.peek()
	if depth > sdlMaxDepth {
		sdlFail(t.line, "list types nest deeper than %d, the simulator's bound", sdlMaxDepth)
	}
	if p.skip("[") {
		p.typeRef(input, depth+1)
		p.expect("]")
	} else {
		named := p.name("a type name")
		p.refs = append(p.refs, sdlRef{named.text, input, named.line})
	}
	p.skip("!")
}

func (p *sdlParser) inputValues(open, shut, owner string) map[string]bool {
	seen := map[string]bool{}
	if !p.skip(open) {
		return seen
	}
	for {
		p.description()
		field := p.declared("a name")
		if seen[field.text] {
			sdlFail(field.line, "%s repeats %s", owner, field.text)
		}
		seen[field.text] = true
		p.expect(":")
		p.typeRef(true, 0)
		if p.skip("=") {
			p.value(0)
		}
		p.directiveUses()
		if p.skip(shut) {
			return seen
		}
	}
}

func (p *sdlParser) fields(owner string) map[string]bool {
	seen := map[string]bool{}
	if !p.skip("{") {
		return seen
	}
	for {
		p.description()
		field := p.declared("a field name")
		if seen[field.text] {
			sdlFail(field.line, "type %s repeats the field %s", owner, field.text)
		}
		seen[field.text] = true
		p.inputValues("(", ")", "field "+owner+"."+field.text)
		p.expect(":")
		p.typeRef(false, 0)
		p.directiveUses()
		if p.skip("}") {
			return seen
		}
	}
}

func (p *sdlParser) define(name sdlToken, t *sdlType) {
	if appSyncScalars[name.text] {
		sdlFail(name.line, "%s is a built-in scalar and cannot be defined", name.text)
	}
	if p.schema.types[name.text] != nil {
		sdlFail(name.line, "type %s is defined more than once", name.text)
	}
	t.line = name.line
	p.schema.types[name.text] = t
}

func (p *sdlParser) definition() {
	p.description()
	keyword := p.next()
	if keyword.kind != 'n' {
		sdlFail(keyword.line, "expected a type system definition but found %q", keyword.text)
	}
	switch keyword.text {
	case "schema":
		if p.schemaLine != 0 {
			sdlFail(keyword.line, "the document has more than one schema definition")
		}
		p.schemaLine = keyword.line
		p.directiveUses()
		p.expect("{")
		for {
			operation := p.name("query, mutation or subscription")
			if operation.text != "query" && operation.text != "mutation" && operation.text != "subscription" {
				sdlFail(operation.line, "%s is not a root operation type", operation.text)
			}
			if p.schema.roots[operation.text] != "" {
				sdlFail(operation.line, "the schema definition repeats %s", operation.text)
			}
			p.expect(":")
			p.schema.roots[operation.text] = p.name("a type name").text
			if p.skip("}") {
				return
			}
		}
	case "scalar":
		name := p.declared("a scalar name")
		sdlFail(name.line, "scalar %s: AWS AppSync does not support user-defined scalars", name.text)
	case "type", "interface":
		name := p.declared("a type name")
		t := &sdlType{kind: "object"}
		if keyword.text == "interface" {
			t.kind = "interface"
		} else if strings.HasPrefix(name.text, "AWS") {
			sdlFail(name.line, "object type %s: AWS cannot be used as a prefix for custom object types", name.text)
		}
		if p.peek().kind == 'n' && p.peek().text == "implements" {
			p.pos++
			p.skip("&")
			for {
				t.implements = append(t.implements, p.name("an interface name").text)
				if !p.skip("&") {
					break
				}
			}
		}
		p.directiveUses()
		t.fields = p.fields(name.text)
		if len(t.fields) == 0 {
			sdlFail(name.line, "type %s must define one or more fields", name.text)
		}
		p.define(name, t)
	case "union":
		name := p.declared("a union name")
		t := &sdlType{kind: "union"}
		p.directiveUses()
		if !p.skip("=") {
			sdlFail(name.line, "union %s must include one or more member types", name.text)
		}
		p.skip("|")
		for {
			t.members = append(t.members, p.name("a member type name").text)
			if !p.skip("|") {
				break
			}
		}
		p.define(name, t)
	case "enum":
		name := p.declared("an enum name")
		p.directiveUses()
		p.expect("{")
		seen := map[string]bool{}
		for {
			p.description()
			value := p.declared("an enum value")
			if value.text == "true" || value.text == "false" || value.text == "null" {
				sdlFail(value.line, "%s cannot be an enum value", value.text)
			}
			if seen[value.text] {
				sdlFail(value.line, "enum %s repeats the value %s", name.text, value.text)
			}
			seen[value.text] = true
			p.directiveUses()
			if p.skip("}") {
				break
			}
		}
		p.define(name, &sdlType{kind: "enum"})
	case "input":
		name := p.declared("an input type name")
		p.directiveUses()
		t := &sdlType{kind: "input", fields: p.inputValues("{", "}", "input type "+name.text)}
		if len(t.fields) == 0 {
			sdlFail(name.line, "input type %s must define one or more fields", name.text)
		}
		p.define(name, t)
	case "directive":
		p.expect("@")
		name := p.declared("a directive name")
		if p.directives[name.text] {
			sdlFail(name.line, "directive @%s is defined more than once", name.text)
		}
		p.directives[name.text] = true
		p.inputValues("(", ")", "directive @"+name.text)
		if p.peek().kind == 'n' && p.peek().text == "repeatable" {
			p.pos++
		}
		if on := p.name(`"on"`); on.text != "on" {
			sdlFail(on.line, `expected "on" but found %q`, on.text)
		}
		p.skip("|")
		for {
			location := p.name("a directive location")
			if !sdlDirectiveLocations[location.text] {
				sdlFail(location.line, "%s is not a directive location", location.text)
			}
			if !p.skip("|") {
				return
			}
		}
	case "extend":
		sdlFail(keyword.line, "type system extensions are not applied by the simulator; put the members in the definition")
	default:
		sdlFail(keyword.line, "expected a type system definition but found %q", keyword.text)
	}
}

// check applies the rules that need the whole document.
func (p *sdlParser) check() {
	types := p.schema.types
	for _, ref := range p.refs {
		t := types[ref.name]
		switch {
		case appSyncScalars[ref.name]:
		case t == nil:
			sdlFail(ref.line, "type %s is not defined", ref.name)
		case ref.input && t.kind != "enum" && t.kind != "input":
			sdlFail(ref.line, "%s is not an input type: an argument or input field needs a scalar, an enum or an input type", ref.name)
		case !ref.input && t.kind == "input":
			sdlFail(ref.line, "input type %s cannot be the type of an output field", ref.name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(types)) {
		t := types[name]
		for _, implemented := range t.implements {
			if other := types[implemented]; other == nil || other.kind != "interface" {
				sdlFail(t.line, "type %s implements %s, which is not a defined interface", name, implemented)
			}
		}
		seen := map[string]bool{}
		for _, member := range t.members {
			if other := types[member]; other == nil || other.kind != "object" {
				sdlFail(t.line, "union %s includes %s, which is not a defined object type", name, member)
			}
			if seen[member] {
				sdlFail(t.line, "union %s repeats the member %s", name, member)
			}
			seen[member] = true
		}
	}
	if p.schemaLine == 0 {
		for operation, name := range map[string]string{"query": "Query", "mutation": "Mutation", "subscription": "Subscription"} {
			if types[name] != nil {
				p.schema.roots[operation] = name
			}
		}
	}
	line := max(p.schemaLine, 1)
	if p.schema.roots["query"] == "" {
		sdlFail(line, "the schema needs a query root operation type: define type Query or name one in a schema definition")
	}
	used := map[string]string{}
	for _, operation := range []string{"query", "mutation", "subscription"} {
		name := p.schema.roots[operation]
		if name == "" {
			continue
		}
		if t := types[name]; t == nil || t.kind != "object" {
			sdlFail(line, "the %s root operation type %s is not a defined object type", operation, name)
		}
		if used[name] != "" {
			sdlFail(line, "type %s cannot be both the %s and the %s root operation type", name, used[name], operation)
		}
		used[name] = operation
	}
}

// parseSDL reads and checks one schema document. A refusal names the line.
func parseSDL(src []byte) (schema *sdlSchema, err error) {
	if !utf8.Valid(src) {
		return nil, &sdlError{line: 1, msg: "the document is not valid UTF-8"}
	}
	defer func() {
		if r := recover(); r != nil {
			failure, ok := r.(*sdlError)
			if !ok {
				panic(r)
			}
			schema, err = nil, failure
		}
	}()
	p := &sdlParser{toks: sdlLex(string(src)), schema: &sdlSchema{types: map[string]*sdlType{}, roots: map[string]string{}}, directives: map[string]bool{}}
	if p.peek().kind == 0 {
		sdlFail(1, "the document holds no type system definition")
	}
	for p.peek().kind != 0 {
		p.definition()
	}
	p.check()
	return p.schema, nil
}

// hasField reports whether an object type of the schema defines the field.
func (s *sdlSchema) hasField(typeName, fieldName string) (typeFound, fieldFound bool) {
	t := s.types[typeName]
	if t == nil || t.kind != "object" {
		return false, false
	}
	return true, t.fields[fieldName]
}
