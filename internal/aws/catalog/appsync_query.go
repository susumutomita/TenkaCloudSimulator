package catalog

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/mail"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A bounded reader of GraphQL executable documents. It uses the lexer and the
// value, directive and type reference parsers of appsync_sdl.go, checks the
// selected operation against the schema and turns it into a tree of fields to
// resolve (gqlNode). Everything that can be refused is refused here, before a
// function runs; appsync_execute.go only follows the tree.

const (
	gqlMaxTokens = 15000 // the documented quota of one GraphQL query
	gqlMaxDepth  = 75    // nested selection sets: the highest queryDepthLimit
	gqlMaxNodes  = 10000 // fields and object types, after expanding fragments
	// The input values of one operation, with the defaults of the schema filled
	// in: 16 for each value, plus the text of a literal.
	gqlMaxInput = 2 << 20
)

// gqlError is a query that the schema or the specification refuses.
type gqlError struct {
	pos int // byte offset in the document
	msg string
}

func (e *gqlError) Error() string { return e.msg }

func gqlFail(pos int, format string, args ...any) {
	panic(&gqlError{pos, fmt.Sprintf(format, args...)})
}

// gqlSelection is a field, or a fragment when field is false: a named one, or
// an inline one that has its own selections and perhaps a type condition.
type gqlSelection struct {
	field      bool
	key        string // the alias or the name of a field
	name       string // the field, or the fragment that is spread
	on         string
	args       []sdlArgument
	directives []sdlDirective
	selections []*gqlSelection
	pos        int
	// Set by check: the coerced arguments, and whether @skip or @include
	// leaves the selection out.
	values  map[string]any
	skipped bool
}

type gqlVariable struct {
	name string
	typ  *sdlTypeRef
	def  *sdlValue
	pos  int
	used bool
}

type gqlOperation struct {
	kind, name string
	variables  []*gqlVariable
	selections []*gqlSelection
	pos        int
}

type gqlFragment struct {
	on         string
	selections []*gqlSelection
	pos        int
	state      byte // 0 unseen, 1 being checked, 2 checked
}

type gqlDocument struct {
	operations []*gqlOperation
	fragments  map[string]*gqlFragment
}

// parseQuery reads one executable document.
func parseQuery(src string) (document *gqlDocument, err error) {
	defer sdlRecover(&err)
	p := &sdlParser{toks: sdlLex(src)}
	if len(p.toks)-1 > gqlMaxTokens {
		gqlFail(0, "Maximum char length exceeded.")
	}
	d := &gqlDocument{fragments: map[string]*gqlFragment{}}
	for p.peek().kind != 0 {
		if t := p.peek(); t.kind == 'n' && t.text == "fragment" {
			p.pos++
			name := p.name("a fragment name")
			if on := p.name(`"on"`); name.text == "on" || on.text != "on" {
				gqlFail(name.pos, "A fragment needs a name and a type condition.")
			}
			if d.fragments[name.text] != nil {
				gqlFail(name.pos, "Fragment %s is defined more than once.", name.text)
			}
			f := &gqlFragment{on: p.name("a type name").text, pos: name.pos}
			p.noDirectives("a fragment definition")
			f.selections = p.selectionSet(1)
			d.fragments[name.text] = f
			continue
		}
		op := p.operation()
		for _, other := range d.operations {
			if op.name == "" || other.name == "" {
				gqlFail(op.pos, "An operation without a name must be the only operation of the document.")
			}
			if op.name == other.name {
				gqlFail(op.pos, "Operation %s is defined more than once.", op.name)
			}
		}
		d.operations = append(d.operations, op)
	}
	return d, nil
}

func (p *sdlParser) operation() *gqlOperation {
	op := &gqlOperation{kind: "query", pos: p.peek().pos}
	if !p.isPunct("{") {
		keyword := p.name("an operation or a fragment")
		op.kind = keyword.text
		if op.kind != "query" && op.kind != "mutation" && op.kind != "subscription" {
			gqlFail(keyword.pos, "%s does not start an operation or a fragment.", keyword.text)
		}
		if p.peek().kind == 'n' {
			op.name = p.next().text
		}
		if p.skip("(") {
			for !p.skip(")") {
				p.expect("$")
				name := p.name("a variable name")
				if slices.ContainsFunc(op.variables, func(v *gqlVariable) bool { return v.name == name.text }) {
					gqlFail(name.pos, "Variable $%s is declared more than once.", name.text)
				}
				p.expect(":")
				v := &gqlVariable{name: name.text, typ: p.typeRef(true, 0), pos: name.pos}
				if p.skip("=") {
					def := p.value(0)
					v.def = &def
				}
				p.noDirectives("a variable")
				op.variables = append(op.variables, v)
			}
		}
		p.noDirectives("an operation")
	}
	op.selections = p.selectionSet(1)
	return op
}

func (p *sdlParser) noDirectives(where string) {
	if uses := p.directiveUses(); len(uses) > 0 {
		gqlFail(uses[0].pos, "Directive @%s cannot be used on %s.", uses[0].name, where)
	}
}

func (p *sdlParser) selectionSet(depth int) []*gqlSelection {
	if depth > gqlMaxDepth {
		gqlFail(p.peek().pos, "Selection sets nest deeper than %d, the simulator's bound.", gqlMaxDepth)
	}
	p.expect("{")
	p.variables = true
	var out []*gqlSelection
	for {
		s := &gqlSelection{pos: p.peek().pos}
		if p.skip("...") {
			if t := p.peek(); t.kind == 'n' && t.text != "on" {
				s.name = p.next().text
			} else if t.kind == 'n' {
				p.pos++
				s.on = p.name("a type name").text
			}
		} else {
			s.field, s.name = true, p.name("a field name").text
			s.key = s.name
			if p.skip(":") {
				s.name = p.name("a field name").text
			}
			s.args = p.arguments("field " + s.name)
		}
		s.directives = p.directiveUses()
		if !s.field && s.name == "" || s.field && p.isPunct("{") {
			s.selections = p.selectionSet(depth + 1)
			p.variables = true
		}
		out = append(out, s)
		if p.skip("}") {
			p.variables = false
			return out
		}
	}
}

// gqlPrint writes a selection set the way the resolver context reference shows
// info.selectionSetGraphQL: fragments stay fragments.
func gqlPrint(b *strings.Builder, selections []*gqlSelection, indent string) {
	b.WriteString("{\n")
	for _, s := range selections {
		b.WriteString(indent + "  ")
		switch {
		case !s.field && s.name != "":
			b.WriteString("... " + s.name)
		case !s.field && s.on != "":
			b.WriteString("... on " + s.on)
		case !s.field:
			b.WriteString("...")
		case s.key != s.name:
			b.WriteString(s.key + ": " + s.name)
		default:
			b.WriteString(s.name)
		}
		if len(s.args) > 0 {
			b.WriteString("(" + sdlArguments(s.args) + ")")
		}
		for _, d := range s.directives {
			b.WriteString(" @" + d.name + "(" + sdlArguments(d.args) + ")")
		}
		if s.selections != nil {
			b.WriteString(" ")
			gqlPrint(b, s.selections, indent+"  ")
		}
		b.WriteString("\n")
	}
	b.WriteString(indent + "}")
}

// gqlNode is one field of one object type that the operation resolves. A
// __typename field has no typ.
type gqlNode struct {
	key, name, parent string
	typ               *sdlTypeRef
	args              map[string]any
	depth, pos        int
	selections        []*gqlSelection // of every field merged into this node
	// children are the fields to resolve on each object type that the value
	// can have; nil for a scalar or an enum.
	children map[string][]*gqlNode
	values   map[string]bool // of an enum
	resolver *appSyncTarget  // nil reads the member of the parent object
	denied   bool
}

// gqlPlan checks one operation and builds its nodes.
type gqlPlan struct {
	schema      *sdlSchema
	fragments   map[string]*gqlFragment
	variables   map[string]*gqlVariable
	values      map[string]any // coerced; a missing key is an absent variable
	mode        string         // the authorization mode of the request
	defaultMode string
	introspects bool
	// target returns what resolves a field, nil without a resolver. It panics
	// with *appSyncRefusal when the simulator cannot run the resolver.
	target func(typeName, fieldName string) *appSyncTarget
	runs   bool // the operation can reach a resolver
	nodes  int
	inputs int                 // spent of gqlMaxInput
	member map[string][]string // cache of possible
}

// build selects the operation and returns its root fields.
func (c *gqlPlan) build(document *gqlDocument, name string, supplied map[string]any) (nodes []*gqlNode, err error) {
	defer sdlRecover(&err)
	var op *gqlOperation
	for _, candidate := range document.operations {
		if candidate.name == name || name == "" && len(document.operations) == 1 {
			op = candidate
		}
	}
	if op == nil {
		gqlFail(0, "The document has no operation to run: it needs exactly one operation, or the one that operationName names.")
	}
	if op.kind == "subscription" {
		panic(appSyncUnserved("The simulator serves no subscriptions: it has no real-time endpoint."))
	}
	root := c.schema.roots[op.kind]
	if root == "" {
		gqlFail(op.pos, "The schema has no %s root operation type.", op.kind)
	}
	c.fragments, c.variables, c.values, c.member = document.fragments, map[string]*gqlVariable{}, map[string]any{}, map[string][]string{}
	for _, v := range op.variables {
		c.variables[v.name] = v
		if t := c.schema.types[v.typ.base()]; !appSyncScalars[v.typ.base()] && (t == nil || t.kind != "enum" && t.kind != "input") {
			gqlFail(v.pos, "Variable $%s needs an input type of the schema, not %s.", v.name, v.typ)
		}
		given, present := supplied[v.name]
		if value, ok := c.input(&sdlField{typ: v.typ, def: v.def}, given, present, &gqlSite{pos: v.pos, what: "Variable $" + v.name, json: true}); ok {
			c.values[v.name] = value
		}
	}
	c.check(root, op.selections)
	for _, v := range op.variables {
		if !v.used {
			gqlFail(v.pos, "Variable $%s is never used.", v.name)
		}
	}
	return c.resolve(root, op.selections, 1), nil
}

// possible lists the object types that a value of a composite type can have.
func (c *gqlPlan) possible(name string) []string {
	if known, ok := c.member[name]; ok {
		return known
	}
	var out []string
	if t := c.schema.types[name]; t != nil {
		switch t.kind {
		case "object":
			out = []string{name}
		case "union":
			out = t.members
		case "interface":
			for _, candidate := range slices.Sorted(maps.Keys(c.schema.types)) {
				if other := c.schema.types[candidate]; other.kind == "object" && slices.Contains(other.implements, name) {
					out = append(out, candidate)
				}
			}
		}
	}
	c.member[name] = out
	return out
}

func (c *gqlPlan) composite(name string) bool {
	t := c.schema.types[name]
	return t != nil && (t.kind == "object" || t.kind == "interface" || t.kind == "union")
}

// condition is the type a fragment selects from, inside the type around it.
func (c *gqlPlan) condition(s *gqlSelection, around string) string {
	switch {
	case s.field:
	case s.name != "":
		return c.fragments[s.name].on
	case s.on != "":
		return s.on
	}
	return around
}

// check applies the rules of the specification to one selection set. It visits
// every selection of the operation once, also one that a directive leaves out.
func (c *gqlPlan) check(typeName string, selections []*gqlSelection) {
	t := c.schema.types[typeName]
	for _, s := range selections {
		c.directives(s)
		if !s.field {
			f := c.fragments[s.name]
			if s.name != "" && f == nil {
				gqlFail(s.pos, "Fragment %s is not defined.", s.name)
			}
			on := c.condition(s, typeName)
			if !c.composite(on) {
				gqlFail(s.pos, "A fragment cannot select from %s: it is not an object, interface or union type of the schema.", on)
			}
			if !slices.ContainsFunc(c.possible(on), func(name string) bool { return slices.Contains(c.possible(typeName), name) }) {
				gqlFail(s.pos, "A fragment on %s can never apply inside %s.", on, typeName)
			}
			switch {
			case f == nil:
				c.check(on, s.selections)
			case f.state == 1:
				gqlFail(s.pos, "Fragment %s contains itself.", s.name)
			case f.state == 0:
				f.state = 1
				c.check(on, f.selections)
				f.state = 2
			}
			continue
		}
		if s.name == "__typename" {
			if len(s.args) > 0 || s.selections != nil {
				gqlFail(s.pos, "Field __typename has no arguments and no selection set.")
			}
			continue
		}
		if (s.name == "__schema" || s.name == "__type") && typeName == c.schema.roots["query"] {
			if !c.introspects {
				gqlFail(s.pos, "Introspection is disabled for this API: field %s cannot be queried.", s.name)
			}
			panic(appSyncUnserved("The simulator does not answer introspection queries (%s); use GetIntrospectionSchema.", s.name))
		}
		field := t.fields[s.name]
		if field == nil {
			gqlFail(s.pos, "Field %s is not defined on type %s.", s.name, typeName)
		}
		s.values = c.arguments(field.args, s.args, "Field "+typeName+"."+s.name, s.pos)
		named := field.typ.base()
		if c.composite(named) != (s.selections != nil) {
			gqlFail(s.pos, "Field %s.%s has the type %s: only a field with an object, interface or union type has a selection set, and it needs one.", typeName, s.name, field.typ)
		}
		if s.selections != nil {
			c.check(named, s.selections)
		}
	}
}

// directives applies @skip and @include, the only directives of a query.
func (c *gqlPlan) directives(s *gqlSelection) {
	condition := map[string]*sdlField{"if": {typ: &sdlTypeRef{name: "Boolean", nonNull: true}}}
	seen := map[string]bool{}
	for _, d := range s.directives {
		if d.name != "skip" && d.name != "include" || seen[d.name] {
			gqlFail(d.pos, "Directive @%s cannot be used here: a selection takes @skip and @include once each.", d.name)
		}
		seen[d.name] = true
		if c.arguments(condition, d.args, "Directive @"+d.name, d.pos)["if"] == (d.name == "skip") {
			s.skipped = true
		}
	}
}

type gqlMerged struct {
	key    string
	fields []*gqlSelection
}

// collect lists the fields that apply to one type, merged by response key in
// the order of the specification's CollectFields. Unless strict is set, fields
// that cannot be merged are no refusal.
func (c *gqlPlan) collect(typeName string, selections []*gqlSelection, strict bool) []*gqlMerged {
	var out []*gqlMerged
	keys, spread := map[string]*gqlMerged{}, map[string]bool{}
	var walk func([]*gqlSelection)
	walk = func(selections []*gqlSelection) {
		for _, s := range selections {
			switch on := c.condition(s, typeName); {
			case s.skipped || s.name != "" && spread[s.name] && !s.field:
			case s.field && keys[s.key] == nil:
				keys[s.key] = &gqlMerged{s.key, []*gqlSelection{s}}
				out = append(out, keys[s.key])
			case s.field:
				merged := keys[s.key]
				if first := merged.fields[0]; strict && (first.name != s.name || !gqlSameArguments(first.args, s.args)) {
					gqlFail(s.pos, "The fields named %s in the response differ in their field or arguments; use different aliases.", s.key)
				}
				merged.fields = append(merged.fields, s)
			case on != typeName && !slices.Contains(c.possible(on), typeName):
			case s.name != "":
				spread[s.name] = true
				walk(c.fragments[s.name].selections)
			default:
				walk(s.selections)
			}
		}
	}
	walk(selections)
	return out
}

// inner joins the selection sets of the merged fields.
func (m *gqlMerged) inner() []*gqlSelection {
	var out []*gqlSelection
	for _, s := range m.fields {
		out = append(out, s.selections...)
	}
	return out
}

func gqlSameArguments(a, b []sdlArgument) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(x sdlArgument) bool {
		return !slices.ContainsFunc(b, func(y sdlArgument) bool { return x.name == y.name && x.value.String() == y.value.String() })
	})
}

// resolve builds the nodes of one selection set on one object type.
func (c *gqlPlan) resolve(typeName string, selections []*gqlSelection, depth int) []*gqlNode {
	t := c.schema.types[typeName]
	nodes := []*gqlNode{}
	fields := c.collect(typeName, selections, true)
	if c.nodes += 1 + len(fields); c.nodes > gqlMaxNodes {
		gqlFail(selections[0].pos, "The operation expands to more than %d fields and object types, the simulator's bound.", gqlMaxNodes)
	}
	for _, merged := range fields {
		first := merged.fields[0]
		if depth > gqlMaxDepth {
			gqlFail(first.pos, "Selection sets nest deeper than %d, the simulator's bound.", gqlMaxDepth)
		}
		n := &gqlNode{key: merged.key, name: first.name, parent: typeName, args: first.values, depth: depth, pos: first.pos}
		nodes = append(nodes, n)
		if n.name == "__typename" {
			continue
		}
		field := t.fields[n.name]
		if field == nil {
			gqlFail(n.pos, "Type %s does not define the field %s of an interface it implements.", typeName, n.name)
		}
		n.typ = field.typ
		if n.denied = !c.permitted(t, field); n.denied {
			continue
		}
		n.resolver = c.target(typeName, n.name)
		c.runs = c.runs || n.resolver != nil
		n.selections = merged.inner()
		named := n.typ.base()
		if c.composite(named) {
			n.children = map[string][]*gqlNode{}
			for _, name := range c.possible(named) {
				n.children[name] = c.resolve(name, n.selections, depth+1)
			}
		} else if enum := c.schema.types[named]; enum != nil {
			n.values = enum.values
		}
	}
	return nodes
}

// paths is info.selectionSetList: the response keys below a node, for the
// fields that belong to the type of the field itself. It takes the bytes of the
// JSON from left and stops when that is negative: resolve bounds neither the
// length of a path nor the fields of an interface that its types do not have.
func (c *gqlPlan) paths(typeName string, selections []*gqlSelection, prefix string, out []string, left *int) []string {
	for _, merged := range c.collect(typeName, selections, false) {
		if *left -= len(prefix) + len(merged.key) + len(`"",`); *left < 0 {
			return out
		}
		out = append(out, prefix+merged.key)
		field := c.schema.types[typeName].fields[merged.fields[0].name]
		if inner := merged.inner(); field != nil && inner != nil {
			out = c.paths(field.typ.base(), inner, prefix+merged.key+"/", out, left)
		}
	}
	return out
}

// appSyncDirectiveModes maps the documented authorization directives to the
// authorization mode that each of them admits.
var appSyncDirectiveModes = map[string]string{"aws_api_key": "API_KEY", "aws_iam": "AWS_IAM", "aws_oidc": "OPENID_CONNECT",
	"aws_cognito_user_pools": "AMAZON_COGNITO_USER_POOLS", "aws_auth": "AMAZON_COGNITO_USER_POOLS", "aws_lambda": "AWS_LAMBDA"}

// permitted applies the authorization directives: those of the field, else
// those of its type, else the default authorization mode of the API alone.
func (c *gqlPlan) permitted(t *sdlType, field *sdlField) bool {
	for _, directives := range [][]sdlDirective{field.directives, t.directives} {
		declared := false
		for _, d := range directives {
			mode := appSyncDirectiveModes[d.name]
			if mode != "" && mode == c.mode {
				return true
			}
			declared = declared || mode != ""
		}
		if declared {
			return false
		}
	}
	return c.mode == c.defaultMode
}

// gqlSite is where an input value stands, for refusals. A value of the JSON
// variables writes an enum value as a string; a literal does not.
type gqlSite struct {
	pos    int
	what   string
	json   bool
	within *gqlSite // the value around it
	depth  int
}

func (s *gqlSite) String() string {
	if s.within == nil {
		return s.what
	}
	return s.within.String() + ", " + s.what
}

type gqlEnumName string
type gqlVariableName string

// spend counts input values before they take memory.
func (c *gqlPlan) spend(pos, size int) {
	if c.inputs += size; c.inputs > gqlMaxInput {
		gqlFail(pos, "The input values, with the defaults of the schema, take more than 2 MiB, the simulator's bound.")
	}
}

// literal is the value of a literal before coercion.
func (c *gqlPlan) literal(v sdlValue, pos int) any {
	c.spend(pos, len(v.text))
	switch v.kind {
	case 'i', 'f':
		return json.Number(v.text)
	case 's':
		return gqlText(v.text)
	case '$':
		return gqlVariableName(v.text)
	case '[':
		items := make([]any, len(v.items))
		for i, item := range v.items {
			items[i] = c.literal(item, pos)
		}
		return items
	case '{':
		object := map[string]any{}
		for _, field := range v.fields {
			object[field.name] = c.literal(field.value, pos)
		}
		return object
	}
	switch v.text {
	case "true", "false":
		return v.text == "true"
	case "null":
		return nil
	}
	return gqlEnumName(v.text)
}

// gqlText is the value of a string token.
func gqlText(token string) string {
	if !strings.HasPrefix(token, `"""`) {
		// The escapes of GraphQL are those of JSON, which refuses a raw tab.
		var text string
		_ = json.Unmarshal([]byte(strings.ReplaceAll(token, "\t", `\t`)), &text)
		return text
	}
	text := strings.ReplaceAll(token[3:len(token)-3], `\"""`, `"""`)
	lines := strings.Split(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text), "\n")
	blank := func(line string) bool { return strings.Trim(line, " \t") == "" }
	indent := math.MaxInt
	for _, line := range lines[1:] {
		if !blank(line) {
			indent = min(indent, len(line)-len(strings.TrimLeft(line, " \t")))
		}
	}
	for i := range lines[1:] {
		lines[i+1] = lines[i+1][min(indent, len(lines[i+1])):]
	}
	for len(lines) > 0 && blank(lines[0]) {
		lines = lines[1:]
	}
	for len(lines) > 0 && blank(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

// arguments coerces the arguments of a field or directive.
func (c *gqlPlan) arguments(defined map[string]*sdlField, given []sdlArgument, owner string, pos int) map[string]any {
	object := map[string]any{}
	for _, arg := range given {
		if defined[arg.name] == nil {
			gqlFail(arg.pos, "%s has no argument %s.", owner, arg.name)
		}
		object[arg.name] = c.literal(arg.value, arg.pos)
	}
	return c.members(defined, object, &gqlSite{pos: pos, what: owner, depth: -1}) // An argument has the depth 0.
}

// members coerces the arguments of a field or the fields of an input object.
func (c *gqlPlan) members(defined map[string]*sdlField, object map[string]any, site *gqlSite) map[string]any {
	c.spend(site.pos, len(defined))
	out := map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(defined)) {
		value, present := object[name]
		if value, ok := c.input(defined[name], value, present, &gqlSite{site.pos, name, site.json, site, site.depth + 1}); ok {
			out[name] = value
		}
	}
	return out
}

// input coerces one variable, argument or input field, or takes its default.
func (c *gqlPlan) input(field *sdlField, value any, present bool, site *gqlSite) (any, bool) {
	if name, ok := value.(gqlVariableName); ok {
		c.usable(string(name), field.typ, field.def != nil, site)
		_, present = c.values[string(name)]
	}
	if present {
		return c.coerce(field.typ, value, site), true
	}
	if field.def != nil {
		literal := *site
		literal.json = false
		return c.coerce(field.typ, c.literal(*field.def, site.pos), &literal), true
	}
	if field.typ.nonNull {
		gqlFail(site.pos, "%s: a value of type %s is required.", site, field.typ)
	}
	return nil, false
}

// usable applies the specification's rule that a variable's type must fit the
// position; a default on either side makes up for a missing "!".
func (c *gqlPlan) usable(name string, position *sdlTypeRef, hasDefault bool, site *gqlSite) {
	v := c.variables[name]
	if v == nil {
		gqlFail(site.pos, "%s: variable $%s is not declared.", site, name)
	}
	v.used = true
	want := position
	if want.nonNull && !v.typ.nonNull && (hasDefault || v.def != nil && v.def.text != "null") {
		want = &sdlTypeRef{name: want.name, of: want.of}
	}
	var fits func(have, want *sdlTypeRef) bool
	fits = func(have, want *sdlTypeRef) bool {
		if want.nonNull && !have.nonNull || (have.of == nil) != (want.of == nil) {
			return false
		}
		return have.of == nil && have.name == want.name || have.of != nil && fits(have.of, want.of)
	}
	if !fits(v.typ, want) {
		gqlFail(site.pos, "%s: variable $%s has the type %s, not %s.", site, name, v.typ, position)
	}
}

// coerce turns an input value into the value resolvers receive.
func (c *gqlPlan) coerce(typ *sdlTypeRef, value any, site *gqlSite) any {
	c.spend(site.pos, 16)
	if site.depth > sdlMaxDepth {
		gqlFail(site.pos, "Input values, with the defaults of the schema, nest deeper than %d, the simulator's bound.", sdlMaxDepth)
	}
	name, variable := value.(gqlVariableName)
	if variable {
		value = c.values[string(name)] // Already coerced; an absent one is null.
	}
	if value == nil && typ.nonNull {
		gqlFail(site.pos, "%s: null is not a value of type %s.", site, typ)
	}
	if value == nil || variable {
		return value
	}
	if typ.of != nil {
		items, ok := value.([]any)
		if !ok {
			items = []any{value}
		}
		out, inner := make([]any, len(items)), *site
		inner.depth++
		for i, item := range items {
			if name, ok := item.(gqlVariableName); ok {
				c.usable(string(name), typ.of, false, site)
			}
			out[i] = c.coerce(typ.of, item, &inner)
		}
		return out
	}
	if appSyncScalars[typ.name] {
		if out, ok := gqlInputScalar(typ.name, value); ok {
			return out
		}
	} else if t := c.schema.types[typ.name]; t.kind == "enum" {
		text, ok := value.(string)
		if literal, isName := value.(gqlEnumName); isName {
			text, ok = string(literal), true
		} else if !site.json {
			ok = false
		}
		if ok && t.values[text] {
			return text
		}
	} else if object, ok := value.(map[string]any); ok {
		for _, key := range slices.Sorted(maps.Keys(object)) {
			if t.fields[key] == nil {
				gqlFail(site.pos, "%s: input type %s has no field %s.", site, typ.name, key)
			}
		}
		return c.members(t.fields, object, site)
	}
	gqlFail(site.pos, "%s: the value is not a valid %s.", site, typ.name)
	return nil
}

func gqlInteger(value any, bits int) (any, bool) {
	number, _ := value.(json.Number)
	n, err := strconv.ParseInt(number.String(), 10, bits)
	return n, err == nil
}

// gqlInputScalar reads a scalar of the specification or one of those that
// "Scalar types in GraphQL" of the AWS AppSync Developer Guide defines.
func gqlInputScalar(name string, value any) (any, bool) {
	text, isText := value.(string)
	switch name {
	case "Int":
		return gqlInteger(value, 32)
	case "AWSTimestamp":
		return gqlInteger(value, 64)
	case "Float":
		number, ok := value.(json.Number)
		_, err := number.Float64()
		return number, ok && err == nil
	case "Boolean":
		flag, ok := value.(bool)
		return flag, ok
	case "ID":
		if n, ok := gqlInteger(value, 64); ok {
			return fmt.Sprint(n), true
		}
		return text, isText
	case "String":
		return text, isText
	case "AWSJSON":
		return gqlJSON(text)
	}
	return text, isText && gqlFormatted(name, text)
}

func gqlJSON(text string) (any, bool) {
	var value any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	return value, json.Valid([]byte(text)) && decoder.Decode(&value) == nil
}

var (
	gqlTemporal = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2})?(T?)(?:(\d{2}:\d{2}:\d{2})(?:\.\d*)?)?(?:Z|[+-]\d{2}:\d{2}(?::\d{2})?)?$`)
	gqlPhone    = regexp.MustCompile(`^(?:\+[0-9](?:[ -]?[0-9]){6,14}|(?:1[ -]?)?[0-9]{3}[ -]?[0-9]{3}[ -]?[0-9]{4})$`)
)

// gqlFormatted checks the text form of the other AWS scalars.
func gqlFormatted(name, text string) bool {
	switch name {
	case "AWSDate", "AWSTime", "AWSDateTime":
		parts := gqlTemporal.FindStringSubmatch(text)
		if parts == nil || (parts[1] != "") != (name != "AWSTime") || (parts[3] != "") != (name != "AWSDate") || (parts[2] != "") != (name == "AWSDateTime") {
			return false
		}
		_, dateErr := time.Parse(time.DateOnly, parts[1])
		_, timeErr := time.Parse(time.TimeOnly, parts[3])
		return (parts[1] == "" || dateErr == nil) && (parts[3] == "" || timeErr == nil)
	case "AWSEmail":
		address, err := mail.ParseAddress(text)
		return err == nil && address.Address == text
	case "AWSURL":
		u, err := url.Parse(text)
		return err == nil && u.Scheme != "" && (u.Host != "" || u.Opaque != "") && !strings.Contains(u.Path, "//")
	case "AWSPhone":
		return gqlPhone.MatchString(text)
	case "AWSIPAddress":
		address, err := netip.ParseAddr(text)
		_, prefixErr := netip.ParsePrefix(text)
		return err == nil && address.Zone() == "" || prefixErr == nil
	}
	return false
}
