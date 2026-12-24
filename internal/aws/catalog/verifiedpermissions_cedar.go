package catalog

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// A bounded evaluator for the Cedar policy language, written for the
// Verified Permissions simulator. It parses and evaluates exactly the subset
// documented in docs/aws-verifiedpermissions.md. Everything outside the subset
// is a parse error, so a policy that this file cannot evaluate faithfully is
// refused when it is created and never stored.
//
// Values: bool, int64, string, cedarUID, cedarSet and cedarRecord.

const (
	cedarMaxDepth  = 32    // nesting of expressions and of request values
	cedarMaxTokens = 10001 // a statement is at most 10000 characters
	cedarMaxSet    = 1000  // elements of one list in plain JSON
)

type cedarUID struct{ typ, id string }

func (u cedarUID) String() string { return u.typ + "::" + strconv.Quote(u.id) }

type cedarSet []any
type cedarRecord map[string]any

type cedarEntity struct {
	attrs   cedarRecord
	parents []cedarUID
}

type cedarEntities map[cedarUID]*cedarEntity

type cedarError struct{ msg string }

func (e *cedarError) Error() string { return e.msg }

func cedarFail(format string, args ...any) *cedarError {
	return &cedarError{msg: fmt.Sprintf(format, args...)}
}

// ---- lexer ----

type cedarPart struct {
	lit  string
	wild bool
}

type cedarToken struct {
	kind byte // i identifier, n integer, s string, p punctuation, e end
	text string
	pat  []cedarPart
	star bool // the string contains the escape \* (valid only in a like pattern)
}

var cedarPunct = []string{"::", "==", "!=", "<=", ">=", "&&", "||", "(", ")", "{", "}", "[", "]", ",", ";", ".", ":", "<", ">", "!", "+", "-", "*"}

func cedarLex(src string) ([]cedarToken, error) {
	var out []cedarToken
	for i := 0; i < len(src); {
		if len(out) > cedarMaxTokens {
			return nil, cedarFail("the policy has too many tokens")
		}
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '/' && i+1 < len(src) && src[i+1] == '/':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			j := i
			for j < len(src) && (src[j] == '_' || src[j] >= 'a' && src[j] <= 'z' || src[j] >= 'A' && src[j] <= 'Z' || src[j] >= '0' && src[j] <= '9') {
				j++
			}
			out = append(out, cedarToken{kind: 'i', text: src[i:j]})
			i = j
		case c >= '0' && c <= '9':
			j := i
			for j < len(src) && src[j] >= '0' && src[j] <= '9' {
				j++
			}
			out = append(out, cedarToken{kind: 'n', text: src[i:j]})
			i = j
		case c == '"':
			token, next, err := cedarString(src, i+1)
			if err != nil {
				return nil, err
			}
			out = append(out, token)
			i = next
		case c == '@':
			return nil, cedarFail("annotations are outside the supported Cedar subset")
		case c == '?':
			return nil, cedarFail("template slots are outside the supported Cedar subset")
		default:
			matched := false
			for _, p := range cedarPunct {
				if strings.HasPrefix(src[i:], p) {
					out = append(out, cedarToken{kind: 'p', text: p})
					i += len(p)
					matched = true
					break
				}
			}
			if !matched {
				return nil, cedarFail("unexpected character %q", string(rune(c)))
			}
		}
	}
	return append(out, cedarToken{kind: 'e'}), nil
}

// cedarString reads a string literal body that starts after the opening quote.
func cedarString(src string, i int) (cedarToken, int, error) {
	var plain strings.Builder
	var parts []cedarPart
	var lit strings.Builder
	star := false
	for i < len(src) {
		c := src[i]
		switch {
		case c == '"':
			if lit.Len() > 0 || len(parts) == 0 {
				parts = append(parts, cedarPart{lit: lit.String()})
			}
			return cedarToken{kind: 's', text: plain.String(), pat: parts, star: star}, i + 1, nil
		case c == '\n' || c == '\r':
			return cedarToken{}, 0, cedarFail("a string literal must not contain a line break")
		case c == '*':
			plain.WriteByte('*')
			if lit.Len() > 0 {
				parts = append(parts, cedarPart{lit: lit.String()})
				lit.Reset()
			}
			parts = append(parts, cedarPart{wild: true})
			i++
		case c == '\\':
			if i+1 >= len(src) {
				return cedarToken{}, 0, cedarFail("unterminated escape in a string literal")
			}
			e := src[i+1]
			i += 2
			var r rune
			switch e {
			case 'n':
				r = '\n'
			case 'r':
				r = '\r'
			case 't':
				r = '\t'
			case '\\':
				r = '\\'
			case '0':
				r = 0
			case '"':
				r = '"'
			case '\'':
				r = '\''
			case '*':
				star = true
				r = '*'
			case 'u':
				if i >= len(src) || src[i] != '{' {
					return cedarToken{}, 0, cedarFail("a unicode escape must be written \\u{hex}")
				}
				end := strings.IndexByte(src[i:], '}')
				if end < 0 || end < 2 || end > 7 {
					return cedarToken{}, 0, cedarFail("a unicode escape needs 1 to 6 hexadecimal digits")
				}
				n, err := strconv.ParseUint(src[i+1:i+end], 16, 32)
				if err != nil || n > utf8.MaxRune || n >= 0xD800 && n <= 0xDFFF {
					return cedarToken{}, 0, cedarFail("invalid unicode escape")
				}
				r = rune(n)
				i += end + 1
			default:
				return cedarToken{}, 0, cedarFail("unsupported escape \\%c in a string literal", e)
			}
			plain.WriteRune(r)
			lit.WriteRune(r)
		default:
			_, size := utf8.DecodeRuneInString(src[i:])
			plain.WriteString(src[i : i+size])
			lit.WriteString(src[i : i+size])
			i += size
		}
	}
	return cedarToken{}, 0, cedarFail("unterminated string literal")
}

// ---- syntax tree ----

type cedarExpr struct {
	op   string // lit var uid set rec not neg bin has is like attr call if
	val  any
	name string
	args []*cedarExpr
	keys []string
	pat  []cedarPart
}

type cedarScope struct {
	op  string // "" == in is isin inset
	uid cedarUID
	set []cedarUID
	typ string
}

type cedarCondition struct {
	unless bool
	expr   *cedarExpr
}

type cedarPolicy struct {
	effect                      string // Permit or Forbid
	principal, action, resource cedarScope
	conditions                  []cedarCondition
}

// cedarKeywords are the words Cedar reserves in attribute names and record keys.
var cedarKeywords = map[string]bool{"true": true, "false": true, "if": true, "then": true, "else": true, "in": true, "is": true, "like": true, "has": true}

var cedarReserved = map[string]bool{"true": true, "false": true, "if": true, "then": true, "else": true, "in": true, "is": true, "like": true, "has": true,
	"principal": true, "action": true, "resource": true, "context": true, "permit": true, "forbid": true, "when": true, "unless": true}

type cedarParser struct {
	toks  []cedarToken
	i     int
	depth int
}

func (p *cedarParser) peek() cedarToken { return p.toks[p.i] }
func (p *cedarParser) next() cedarToken {
	t := p.toks[p.i]
	if t.kind != 'e' {
		p.i++
	}
	return t
}
func (p *cedarParser) is(punct string) bool {
	t := p.peek()
	return t.kind == 'p' && t.text == punct
}
func (p *cedarParser) word(w string) bool {
	t := p.peek()
	return t.kind == 'i' && t.text == w
}
func (p *cedarParser) eat(punct string) bool {
	if p.is(punct) {
		p.i++
		return true
	}
	return false
}
func (p *cedarParser) eatWord(w string) bool {
	if p.word(w) {
		p.i++
		return true
	}
	return false
}
func (p *cedarParser) expect(punct string) error {
	if !p.eat(punct) {
		return cedarFail("expected %q but found %s", punct, p.describe())
	}
	return nil
}
func (p *cedarParser) describe() string {
	t := p.peek()
	switch t.kind {
	case 'e':
		return "the end of the policy"
	case 's':
		return "a string"
	}
	return strconv.Quote(t.text)
}

// cedarParsePolicy parses exactly one static policy.
func cedarParsePolicy(src string) (*cedarPolicy, error) {
	toks, err := cedarLex(src)
	if err != nil {
		return nil, err
	}
	p := &cedarParser{toks: toks}
	policy, err := p.policy()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != 'e' {
		return nil, cedarFail("a statement must contain exactly one policy")
	}
	return policy, nil
}

// cedarParsePolicies parses a set of one or more static policies.
func cedarParsePolicies(src string) ([]*cedarPolicy, error) {
	toks, err := cedarLex(src)
	if err != nil {
		return nil, err
	}
	p := &cedarParser{toks: toks}
	var policies []*cedarPolicy
	for len(policies) == 0 || p.peek().kind != 'e' {
		policy, err := p.policy()
		if err != nil {
			return nil, err
		}
		policies = append(policies, policy)
	}
	return policies, nil
}

func (p *cedarParser) policy() (*cedarPolicy, error) {
	var err error
	policy := &cedarPolicy{}
	switch {
	case p.eatWord("permit"):
		policy.effect = "Permit"
	case p.eatWord("forbid"):
		policy.effect = "Forbid"
	default:
		return nil, cedarFail("a policy must start with permit or forbid, found %s", p.describe())
	}
	if err := p.expect("("); err != nil {
		return nil, err
	}
	if policy.principal, err = p.scope("principal"); err != nil {
		return nil, err
	}
	if err := p.expect(","); err != nil {
		return nil, err
	}
	if policy.action, err = p.actionScope(); err != nil {
		return nil, err
	}
	if err := p.expect(","); err != nil {
		return nil, err
	}
	if policy.resource, err = p.scope("resource"); err != nil {
		return nil, err
	}
	if err := p.expect(")"); err != nil {
		return nil, err
	}
	for p.word("when") || p.word("unless") {
		unless := p.next().text == "unless"
		if err := p.expect("{"); err != nil {
			return nil, err
		}
		expr, err := p.expr()
		if err != nil {
			return nil, err
		}
		if err := p.expect("}"); err != nil {
			return nil, err
		}
		policy.conditions = append(policy.conditions, cedarCondition{unless: unless, expr: expr})
	}
	return policy, p.expect(";")
}

func (p *cedarParser) path() (string, error) {
	t := p.next()
	if t.kind != 'i' || cedarReserved[t.text] {
		return "", cedarFail("expected a name but found %s", p.describeToken(t))
	}
	name := t.text
	for p.is("::") && p.toks[p.i+1].kind == 'i' {
		p.i++
		part := p.next()
		if cedarReserved[part.text] {
			return "", cedarFail("%q is a reserved word", part.text)
		}
		name += "::" + part.text
	}
	return name, nil
}

func (p *cedarParser) describeToken(t cedarToken) string {
	if t.kind == 'e' {
		return "the end of the policy"
	}
	return strconv.Quote(t.text)
}

// entity reads Type::"id".
func (p *cedarParser) entity() (cedarUID, error) {
	typ, err := p.path()
	if err != nil {
		return cedarUID{}, err
	}
	if err := p.expect("::"); err != nil {
		return cedarUID{}, err
	}
	t := p.next()
	if t.kind != 's' || t.star {
		return cedarUID{}, cedarFail("expected an entity identifier string after %s::", typ)
	}
	return cedarUID{typ: typ, id: t.text}, nil
}

func (p *cedarParser) scope(variable string) (cedarScope, error) {
	if !p.eatWord(variable) {
		return cedarScope{}, cedarFail("expected %s but found %s", variable, p.describe())
	}
	switch {
	case p.eat("=="):
		uid, err := p.entity()
		return cedarScope{op: "==", uid: uid}, err
	case p.eatWord("in"):
		uid, err := p.entity()
		return cedarScope{op: "in", uid: uid}, err
	case p.eatWord("is"):
		typ, err := p.path()
		if err != nil {
			return cedarScope{}, err
		}
		if p.eatWord("in") {
			uid, err := p.entity()
			return cedarScope{op: "isin", typ: typ, uid: uid}, err
		}
		return cedarScope{op: "is", typ: typ}, nil
	}
	return cedarScope{}, nil
}

func (p *cedarParser) actionScope() (cedarScope, error) {
	if !p.eatWord("action") {
		return cedarScope{}, cedarFail("expected action but found %s", p.describe())
	}
	check := func(uid cedarUID) error {
		if uid.typ != "Action" && !strings.HasSuffix(uid.typ, "::Action") {
			return cedarFail("%s is not an action entity", uid)
		}
		return nil
	}
	switch {
	case p.eat("=="):
		uid, err := p.entity()
		if err == nil {
			err = check(uid)
		}
		return cedarScope{op: "==", uid: uid}, err
	case p.eatWord("in"):
		if p.eat("[") {
			var set []cedarUID
			for {
				uid, err := p.entity()
				if err != nil {
					return cedarScope{}, err
				}
				if err := check(uid); err != nil {
					return cedarScope{}, err
				}
				set = append(set, uid)
				if p.eat(",") {
					continue
				}
				return cedarScope{op: "inset", set: set}, p.expect("]")
			}
		}
		uid, err := p.entity()
		if err == nil {
			err = check(uid)
		}
		return cedarScope{op: "in", uid: uid}, err
	}
	return cedarScope{}, nil
}

func (p *cedarParser) enter() error {
	p.depth++
	if p.depth > cedarMaxDepth {
		return cedarFail("the expression is nested more than %d levels deep", cedarMaxDepth)
	}
	return nil
}

func (p *cedarParser) expr() (*cedarExpr, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	if p.eatWord("if") {
		c, err := p.expr()
		if err != nil {
			return nil, err
		}
		if !p.eatWord("then") {
			return nil, cedarFail("expected then but found %s", p.describe())
		}
		t, err := p.expr()
		if err != nil {
			return nil, err
		}
		if !p.eatWord("else") {
			return nil, cedarFail("expected else but found %s", p.describe())
		}
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		return &cedarExpr{op: "if", args: []*cedarExpr{c, t, e}}, nil
	}
	return p.or()
}

func (p *cedarParser) or() (*cedarExpr, error) {
	left, err := p.and()
	for err == nil && p.eat("||") {
		var right *cedarExpr
		if right, err = p.and(); err == nil {
			left = &cedarExpr{op: "bin", name: "||", args: []*cedarExpr{left, right}}
		}
	}
	return left, err
}

func (p *cedarParser) and() (*cedarExpr, error) {
	left, err := p.relation()
	for err == nil && p.eat("&&") {
		var right *cedarExpr
		if right, err = p.relation(); err == nil {
			left = &cedarExpr{op: "bin", name: "&&", args: []*cedarExpr{left, right}}
		}
	}
	return left, err
}

// relation allows at most one relational operator, as Cedar's grammar does.
func (p *cedarParser) relation() (*cedarExpr, error) {
	left, err := p.add()
	if err != nil {
		return nil, err
	}
	for _, op := range []string{"==", "!=", "<=", ">=", "<", ">"} {
		if p.eat(op) {
			right, err := p.add()
			if err != nil {
				return nil, err
			}
			return &cedarExpr{op: "bin", name: op, args: []*cedarExpr{left, right}}, nil
		}
	}
	switch {
	case p.eatWord("in"):
		right, err := p.add()
		if err != nil {
			return nil, err
		}
		return &cedarExpr{op: "bin", name: "in", args: []*cedarExpr{left, right}}, nil
	case p.eatWord("has"):
		t := p.next()
		if t.kind != 'i' && t.kind != 's' || t.kind == 's' && t.star || t.kind == 'i' && cedarKeywords[t.text] {
			return nil, cedarFail("has needs an attribute name, found %s", p.describeToken(t))
		}
		return &cedarExpr{op: "has", name: t.text, args: []*cedarExpr{left}}, nil
	case p.eatWord("like"):
		t := p.next()
		if t.kind != 's' {
			return nil, cedarFail("like needs a pattern string, found %s", p.describeToken(t))
		}
		return &cedarExpr{op: "like", pat: t.pat, args: []*cedarExpr{left}}, nil
	case p.eatWord("is"):
		typ, err := p.path()
		if err != nil {
			return nil, err
		}
		node := &cedarExpr{op: "is", name: typ, args: []*cedarExpr{left}}
		if p.eatWord("in") {
			right, err := p.add()
			if err != nil {
				return nil, err
			}
			node.args = append(node.args, right)
		}
		return node, nil
	}
	return left, nil
}

func (p *cedarParser) add() (*cedarExpr, error) {
	left, err := p.mul()
	for err == nil && (p.is("+") || p.is("-")) {
		op := p.next().text
		var right *cedarExpr
		if right, err = p.mul(); err == nil {
			left = &cedarExpr{op: "bin", name: op, args: []*cedarExpr{left, right}}
		}
	}
	return left, err
}

func (p *cedarParser) mul() (*cedarExpr, error) {
	left, err := p.unary()
	for err == nil && p.eat("*") {
		var right *cedarExpr
		if right, err = p.unary(); err == nil {
			left = &cedarExpr{op: "bin", name: "*", args: []*cedarExpr{left, right}}
		}
	}
	return left, err
}

func (p *cedarParser) unary() (*cedarExpr, error) {
	if err := p.enter(); err != nil {
		return nil, err
	}
	defer func() { p.depth-- }()
	switch {
	case p.eat("!"):
		inner, err := p.unary()
		return &cedarExpr{op: "not", args: []*cedarExpr{inner}}, err
	case p.is("-"):
		p.i++
		if t := p.peek(); t.kind == 'n' {
			// Fold the sign into the literal so that -9223372036854775808 is accepted.
			p.i++
			n, err := strconv.ParseInt("-"+t.text, 10, 64)
			if err != nil {
				return nil, cedarFail("integer literal -%s is out of range", t.text)
			}
			return p.members(&cedarExpr{op: "lit", val: n})
		}
		inner, err := p.unary()
		return &cedarExpr{op: "neg", args: []*cedarExpr{inner}}, err
	}
	primary, err := p.primary()
	if err != nil {
		return nil, err
	}
	return p.members(primary)
}

func (p *cedarParser) members(node *cedarExpr) (*cedarExpr, error) {
	for {
		switch {
		case p.eat("."):
			t := p.next()
			if t.kind != 'i' || cedarKeywords[t.text] {
				return nil, cedarFail("expected an attribute or method name after ., found %s", p.describeToken(t))
			}
			if !p.eat("(") {
				node = &cedarExpr{op: "attr", name: t.text, args: []*cedarExpr{node}}
				continue
			}
			switch t.text {
			case "contains", "containsAll", "containsAny":
			default:
				return nil, cedarFail("method %s is outside the supported Cedar subset", t.text)
			}
			arg, err := p.expr()
			if err != nil {
				return nil, err
			}
			if err := p.expect(")"); err != nil {
				return nil, err
			}
			node = &cedarExpr{op: "call", name: t.text, args: []*cedarExpr{node, arg}}
		case p.eat("["):
			t := p.next()
			if t.kind != 's' || t.star {
				return nil, cedarFail("expected an attribute name string in [], found %s", p.describeToken(t))
			}
			if err := p.expect("]"); err != nil {
				return nil, err
			}
			node = &cedarExpr{op: "attr", name: t.text, args: []*cedarExpr{node}}
		default:
			return node, nil
		}
	}
}

func (p *cedarParser) primary() (*cedarExpr, error) {
	t := p.peek()
	switch t.kind {
	case 'n':
		p.i++
		n, err := strconv.ParseInt(t.text, 10, 64)
		if err != nil {
			return nil, cedarFail("integer literal %s is out of range", t.text)
		}
		return &cedarExpr{op: "lit", val: n}, nil
	case 's':
		p.i++
		if t.star {
			return nil, cedarFail("the escape \\* is valid only in a like pattern")
		}
		return &cedarExpr{op: "lit", val: t.text}, nil
	case 'i':
		switch t.text {
		case "true", "false":
			p.i++
			return &cedarExpr{op: "lit", val: t.text == "true"}, nil
		case "principal", "action", "resource", "context":
			p.i++
			return &cedarExpr{op: "var", name: t.text}, nil
		case "if":
			return nil, cedarFail("if must be parenthesized when it is an operand")
		}
		if cedarReserved[t.text] {
			return nil, cedarFail("unexpected keyword %q", t.text)
		}
		typ, err := p.path()
		if err != nil {
			return nil, err
		}
		if p.is("(") {
			return nil, cedarFail("extension function %s is outside the supported Cedar subset", typ)
		}
		if err := p.expect("::"); err != nil {
			return nil, err
		}
		id := p.next()
		if id.kind != 's' || id.star {
			return nil, cedarFail("expected an entity identifier string after %s::", typ)
		}
		return &cedarExpr{op: "uid", val: cedarUID{typ: typ, id: id.text}}, nil
	case 'p':
		switch t.text {
		case "(":
			p.i++
			inner, err := p.expr()
			if err != nil {
				return nil, err
			}
			return inner, p.expect(")")
		case "[":
			p.i++
			node := &cedarExpr{op: "set"}
			for !p.is("]") {
				item, err := p.expr()
				if err != nil {
					return nil, err
				}
				node.args = append(node.args, item)
				if !p.eat(",") {
					break
				}
			}
			return node, p.expect("]")
		case "{":
			p.i++
			node := &cedarExpr{op: "rec"}
			seen := map[string]bool{}
			for !p.is("}") {
				k := p.next()
				if k.kind != 'i' && k.kind != 's' || k.star || k.kind == 'i' && cedarKeywords[k.text] {
					return nil, cedarFail("expected a record key, found %s", p.describeToken(k))
				}
				if seen[k.text] {
					return nil, cedarFail("duplicate record key %q", k.text)
				}
				seen[k.text] = true
				if err := p.expect(":"); err != nil {
					return nil, err
				}
				value, err := p.expr()
				if err != nil {
					return nil, err
				}
				node.keys = append(node.keys, k.text)
				node.args = append(node.args, value)
				if !p.eat(",") {
					break
				}
			}
			return node, p.expect("}")
		}
	}
	return nil, cedarFail("unexpected %s", p.describe())
}

// ---- plain JSON values ----

// cedarFromJSON converts a JSON value that was decoded with UseNumber: an array
// is a set, an object a record, and a number a 64-bit integer.
func cedarFromJSON(value any, depth int) (any, error) {
	if depth > cedarMaxDepth {
		return nil, cedarFail("a value is nested more than %d levels deep", cedarMaxDepth)
	}
	switch v := value.(type) {
	case bool, string:
		return v, nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return nil, cedarFail("a number must be a 64-bit integer")
		}
		return n, nil
	case []any:
		if len(v) > cedarMaxSet {
			return nil, cedarFail("a list has more than %d elements", cedarMaxSet)
		}
		out := cedarSet{}
		for _, item := range v {
			element, err := cedarFromJSON(item, depth+1)
			if err != nil {
				return nil, err
			}
			if !cedarContains(out, element) {
				out = append(out, element)
			}
		}
		return out, nil
	case map[string]any:
		out := cedarRecord{}
		for key, item := range v {
			member, err := cedarFromJSON(item, depth+1)
			if err != nil {
				return nil, err
			}
			out[key] = member
		}
		return out, nil
	}
	return nil, cedarFail("null is not a Cedar value")
}

// ---- evaluation ----

type cedarEnv struct {
	principal, action, resource cedarUID
	context                     cedarRecord
	entities                    cedarEntities
}

func cedarTypeName(v any) string {
	switch v.(type) {
	case bool:
		return "bool"
	case int64:
		return "long"
	case string:
		return "string"
	case cedarUID:
		return "entity"
	case cedarSet:
		return "set"
	case cedarRecord:
		return "record"
	}
	return "unknown"
}

func cedarEqual(a, b any) bool {
	switch x := a.(type) {
	case cedarSet:
		y, ok := b.(cedarSet)
		if !ok {
			return false
		}
		return cedarSubset(x, y) && cedarSubset(y, x)
	case cedarRecord:
		y, ok := b.(cedarRecord)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !cedarEqual(v, w) {
				return false
			}
		}
		return true
	}
	return a == b
}

func cedarContains(set cedarSet, v any) bool {
	for _, item := range set {
		if cedarEqual(item, v) {
			return true
		}
	}
	return false
}

func cedarSubset(a, b cedarSet) bool {
	for _, item := range a {
		if !cedarContains(b, item) {
			return false
		}
	}
	return true
}

// in reports whether uid equals target or target is a transitive parent of uid.
func (env *cedarEnv) in(uid, target cedarUID) bool {
	if uid == target {
		return true
	}
	seen := map[cedarUID]bool{uid: true}
	queue := []cedarUID{uid}
	for len(queue) > 0 {
		entity := env.entities[queue[0]]
		queue = queue[1:]
		if entity == nil {
			continue
		}
		for _, parent := range entity.parents {
			if parent == target {
				return true
			}
			if !seen[parent] {
				seen[parent] = true
				queue = append(queue, parent)
			}
		}
	}
	return false
}

func (env *cedarEnv) scopeMatches(s cedarScope, uid cedarUID) bool {
	switch s.op {
	case "":
		return true
	case "==":
		return uid == s.uid
	case "in":
		return env.in(uid, s.uid)
	case "is":
		return uid.typ == s.typ
	case "isin":
		return uid.typ == s.typ && env.in(uid, s.uid)
	case "inset":
		for _, target := range s.set {
			if env.in(uid, target) {
				return true
			}
		}
	}
	return false
}

// satisfied evaluates one policy. A condition error makes the policy
// unsatisfied and is reported to the caller. Conditions are evaluated in
// order and a false condition stops the evaluation, as in Cedar's translation
// of a policy into one short-circuiting conjunction.
func (env *cedarEnv) satisfied(p *cedarPolicy) (bool, error) {
	if !env.scopeMatches(p.principal, env.principal) || !env.scopeMatches(p.action, env.action) || !env.scopeMatches(p.resource, env.resource) {
		return false, nil
	}
	for _, c := range p.conditions {
		v, err := env.eval(c.expr)
		if err != nil {
			return false, err
		}
		b, ok := v.(bool)
		if !ok {
			return false, cedarFail("type error: expected bool, got %s", cedarTypeName(v))
		}
		if b == c.unless {
			return false, nil
		}
	}
	return true, nil
}

func (env *cedarEnv) eval(x *cedarExpr) (any, error) {
	switch x.op {
	case "lit":
		return x.val, nil
	case "uid":
		return x.val.(cedarUID), nil
	case "var":
		switch x.name {
		case "principal":
			return env.principal, nil
		case "action":
			return env.action, nil
		case "resource":
			return env.resource, nil
		}
		return env.context, nil
	case "set":
		out := cedarSet{}
		for _, a := range x.args {
			v, err := env.eval(a)
			if err != nil {
				return nil, err
			}
			if !cedarContains(out, v) {
				out = append(out, v)
			}
		}
		return out, nil
	case "rec":
		out := cedarRecord{}
		for i, a := range x.args {
			v, err := env.eval(a)
			if err != nil {
				return nil, err
			}
			out[x.keys[i]] = v
		}
		return out, nil
	case "if":
		c, err := env.eval(x.args[0])
		if err != nil {
			return nil, err
		}
		b, ok := c.(bool)
		if !ok {
			return nil, cedarFail("type error: expected bool, got %s", cedarTypeName(c))
		}
		if b {
			return env.eval(x.args[1])
		}
		return env.eval(x.args[2])
	case "not", "neg":
		v, err := env.eval(x.args[0])
		if err != nil {
			return nil, err
		}
		if x.op == "not" {
			b, ok := v.(bool)
			if !ok {
				return nil, cedarFail("type error: expected bool, got %s", cedarTypeName(v))
			}
			return !b, nil
		}
		n, ok := v.(int64)
		if !ok {
			return nil, cedarFail("type error: expected long, got %s", cedarTypeName(v))
		}
		if n == math.MinInt64 {
			return nil, cedarFail("integer overflow while negating %d", n)
		}
		return -n, nil
	case "attr":
		return env.attribute(x)
	case "has":
		return env.has(x)
	case "is":
		return env.isType(x)
	case "like":
		v, err := env.eval(x.args[0])
		if err != nil {
			return nil, err
		}
		s, ok := v.(string)
		if !ok {
			return nil, cedarFail("type error: expected string, got %s", cedarTypeName(v))
		}
		return cedarLike(s, x.pat), nil
	case "call":
		return env.call(x)
	}
	return env.binary(x)
}

func (env *cedarEnv) attribute(x *cedarExpr) (any, error) {
	v, err := env.eval(x.args[0])
	if err != nil {
		return nil, err
	}
	switch base := v.(type) {
	case cedarRecord:
		if item, ok := base[x.name]; ok {
			return item, nil
		}
		return nil, cedarFail("the record does not have the attribute `%s`", x.name)
	case cedarUID:
		entity := env.entities[base]
		if entity == nil {
			return nil, cedarFail("entity `%s` does not exist", base)
		}
		if item, ok := entity.attrs[x.name]; ok {
			return item, nil
		}
		return nil, cedarFail("`%s` does not have the attribute `%s`", base, x.name)
	}
	return nil, cedarFail("type error: expected an entity or record, got %s", cedarTypeName(v))
}

func (env *cedarEnv) has(x *cedarExpr) (any, error) {
	v, err := env.eval(x.args[0])
	if err != nil {
		return nil, err
	}
	switch base := v.(type) {
	case cedarRecord:
		_, ok := base[x.name]
		return ok, nil
	case cedarUID:
		entity := env.entities[base]
		if entity == nil {
			return false, nil
		}
		_, ok := entity.attrs[x.name]
		return ok, nil
	}
	return nil, cedarFail("type error: expected an entity or record, got %s", cedarTypeName(v))
}

func (env *cedarEnv) isType(x *cedarExpr) (any, error) {
	v, err := env.eval(x.args[0])
	if err != nil {
		return nil, err
	}
	uid, ok := v.(cedarUID)
	if !ok {
		return nil, cedarFail("type error: expected an entity, got %s", cedarTypeName(v))
	}
	if uid.typ != x.name {
		return false, nil
	}
	if len(x.args) == 1 {
		return true, nil
	}
	target, err := env.eval(x.args[1])
	if err != nil {
		return nil, err
	}
	t, ok := target.(cedarUID)
	if !ok {
		return nil, cedarFail("type error: expected an entity, got %s", cedarTypeName(target))
	}
	return env.in(uid, t), nil
}

func (env *cedarEnv) call(x *cedarExpr) (any, error) {
	v, err := env.eval(x.args[0])
	if err != nil {
		return nil, err
	}
	set, ok := v.(cedarSet)
	if !ok {
		return nil, cedarFail("type error: %s expects a set, got %s", x.name, cedarTypeName(v))
	}
	arg, err := env.eval(x.args[1])
	if err != nil {
		return nil, err
	}
	if x.name == "contains" {
		return cedarContains(set, arg), nil
	}
	other, ok := arg.(cedarSet)
	if !ok {
		return nil, cedarFail("type error: %s expects a set argument, got %s", x.name, cedarTypeName(arg))
	}
	if x.name == "containsAll" {
		return cedarSubset(other, set), nil
	}
	for _, item := range other {
		if cedarContains(set, item) {
			return true, nil
		}
	}
	return false, nil
}

func (env *cedarEnv) binary(x *cedarExpr) (any, error) {
	left, err := env.eval(x.args[0])
	if err != nil {
		return nil, err
	}
	if x.name == "&&" || x.name == "||" {
		b, ok := left.(bool)
		if !ok {
			return nil, cedarFail("type error: expected bool, got %s", cedarTypeName(left))
		}
		if b == (x.name == "||") {
			return b, nil
		}
		right, err := env.eval(x.args[1])
		if err != nil {
			return nil, err
		}
		r, ok := right.(bool)
		if !ok {
			return nil, cedarFail("type error: expected bool, got %s", cedarTypeName(right))
		}
		return r, nil
	}
	right, err := env.eval(x.args[1])
	if err != nil {
		return nil, err
	}
	switch x.name {
	case "==":
		return cedarEqual(left, right), nil
	case "!=":
		return !cedarEqual(left, right), nil
	case "in":
		uid, ok := left.(cedarUID)
		if !ok {
			return nil, cedarFail("type error: expected an entity, got %s", cedarTypeName(left))
		}
		switch target := right.(type) {
		case cedarUID:
			return env.in(uid, target), nil
		case cedarSet:
			// Cedar converts every element to an entity before it tests membership.
			targets := make([]cedarUID, 0, len(target))
			for _, item := range target {
				t, ok := item.(cedarUID)
				if !ok {
					return nil, cedarFail("type error: expected a set of entities, got an element of type %s", cedarTypeName(item))
				}
				targets = append(targets, t)
			}
			for _, t := range targets {
				if env.in(uid, t) {
					return true, nil
				}
			}
			return false, nil
		}
		return nil, cedarFail("type error: expected an entity or set of entities, got %s", cedarTypeName(right))
	}
	a, aok := left.(int64)
	b, bok := right.(int64)
	if !aok || !bok {
		bad := left
		if aok {
			bad = right
		}
		return nil, cedarFail("type error: expected long, got %s", cedarTypeName(bad))
	}
	switch x.name {
	case "<":
		return a < b, nil
	case "<=":
		return a <= b, nil
	case ">":
		return a > b, nil
	case ">=":
		return a >= b, nil
	case "+":
		c := a + b
		if (a > 0 && b > 0 && c < 0) || (a < 0 && b < 0 && c >= 0) {
			return nil, cedarFail("integer overflow while adding %d and %d", a, b)
		}
		return c, nil
	case "-":
		c := a - b
		if (b > 0 && c > a) || (b < 0 && c < a) {
			return nil, cedarFail("integer overflow while subtracting %d from %d", b, a)
		}
		return c, nil
	}
	c := a * b
	if a != 0 && (c/a != b || a == -1 && b == math.MinInt64) {
		return nil, cedarFail("integer overflow while multiplying %d and %d", a, b)
	}
	return c, nil
}

// cedarLike matches s against a pattern in which each wild part matches any
// run of characters, including none.
func cedarLike(s string, pattern []cedarPart) bool {
	text := []rune(s)
	var pat []rune // -1 marks a wildcard
	for _, part := range pattern {
		if part.wild {
			pat = append(pat, -1)
			continue
		}
		pat = append(pat, []rune(part.lit)...)
	}
	t, p, star, mark := 0, 0, -1, 0
	for t < len(text) {
		switch {
		case p < len(pat) && pat[p] == -1:
			star, mark = p, t
			p++
		case p < len(pat) && pat[p] == text[t]:
			t++
			p++
		case star >= 0:
			mark++
			t, p = mark, star+1
		default:
			return false
		}
	}
	for p < len(pat) && pat[p] == -1 {
		p++
	}
	return p == len(pat)
}

// ---- decision ----

type cedarNamedPolicy struct {
	id     string
	policy *cedarPolicy
}

type cedarDecision struct {
	allow       bool
	determining []string
	errors      []string
}

// cedarDecide applies Cedar's authorization algorithm: any satisfied forbid
// denies, otherwise a satisfied permit allows, otherwise the request is
// denied by default. The determining policies are the satisfied policies of
// the winning effect and are empty for a default denial.
func cedarDecide(env *cedarEnv, policies []cedarNamedPolicy) cedarDecision {
	var permits, forbids []string
	var out cedarDecision
	for _, named := range policies {
		ok, err := env.satisfied(named.policy)
		switch {
		case err != nil:
			out.errors = append(out.errors, fmt.Sprintf("while evaluating policy `%s`: %s", named.id, err.Error()))
		case ok && named.policy.effect == "Forbid":
			forbids = append(forbids, named.id)
		case ok:
			permits = append(permits, named.id)
		}
	}
	switch {
	case len(forbids) > 0:
		out.determining = forbids
	case len(permits) > 0:
		out.allow, out.determining = true, permits
	}
	return out
}
