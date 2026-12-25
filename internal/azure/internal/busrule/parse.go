package busrule

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxExpression is the documented limit of a filter and of an action, and
// maxStatements that of the statements of an action.
const (
	maxExpression = 1024
	maxStatements = 32
)

type token struct {
	kind byte // i identifier, d delimited identifier, s string, n number, o operator, 0 end
	text string
}

var reserved = []string{"NOT", "AND", "OR", "IS", "NULL", "IN", "LIKE", "ESCAPE", "EXISTS", "TRUE", "FALSE", "SET", "REMOVE"}

// word reports whether the token is the reserved word.
func (t token) word(name string) bool { return t.kind == 'i' && strings.EqualFold(t.text, name) }

func (t token) String() string {
	if t.kind == 0 {
		return "the end"
	}
	return strconv.Quote(t.text)
}

// scan splits an expression. The caller has checked its length.
func scan(text string) ([]token, error) {
	var out []token
	for i := 0; i < len(text); {
		c, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case unicode.IsSpace(c):
			i += size
		case c == '\'' || c == '"' || c == '[':
			end := byte(c)
			if c == '[' {
				end = ']'
			}
			// A doubled closing character stands for itself.
			var value strings.Builder
			for i++; ; i++ {
				if i >= len(text) {
					return nil, fmt.Errorf("the expression has no closing %c", end)
				}
				if text[i] == end {
					if i++; i >= len(text) || text[i] != end {
						break
					}
				}
				value.WriteByte(text[i])
			}
			kind := byte('d')
			if c == '\'' {
				kind = 's'
			}
			out = append(out, token{kind, value.String()})
		case c >= '0' && c <= '9' || c == '.' && i+1 < len(text) && text[i+1] >= '0' && text[i+1] <= '9':
			start := i
			for i < len(text) && (text[i] >= '0' && text[i] <= '9' || text[i] == '.') {
				i++
			}
			if i < len(text) && (text[i] == 'e' || text[i] == 'E') {
				if i++; i < len(text) && (text[i] == '+' || text[i] == '-') {
					i++
				}
				for i < len(text) && text[i] >= '0' && text[i] <= '9' {
					i++
				}
			}
			out = append(out, token{'n', text[start:i]})
		case unicode.IsLetter(c):
			start := i
			for i < len(text) {
				c, size := utf8.DecodeRuneInString(text[i:])
				if c != '_' && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
					break
				}
				i += size
			}
			out = append(out, token{'i', text[start:i]})
		case c == '@':
			return nil, errors.New("parameters are not supported by the simulator; write the value into the expression")
		default:
			operator := text[i : i+size]
			if i+2 <= len(text) && slices.Contains([]string{"<>", "!=", ">=", "<="}, text[i:i+2]) {
				operator = text[i : i+2]
			}
			if len(operator) == 1 && !strings.Contains("=<>+-*/%(),.;", operator) || size > 1 {
				return nil, fmt.Errorf("the expression has an unexpected character %q", c)
			}
			out = append(out, token{'o', operator})
			i += len(operator)
		}
	}
	return out, nil
}

// node is a part of an expression. A predicate is true, false or unknown; an
// expression has a value.
type node struct {
	op        string // "value", "property", "sys", "user", "newid", "neg", "pos", an operator or a reserved word
	predicate bool
	value     any    // of "value"
	name      string // of "sys" and "user"
	negated   bool   // IS NOT, NOT IN, NOT LIKE
	args      []*node
}

type parser struct {
	tokens []token
	at     int
}

func newParser(text, what string) (*parser, error) {
	if utf8.RuneCountInString(text) > maxExpression || len(text) > 4*maxExpression {
		return nil, fmt.Errorf("the %s has more than %d characters", what, maxExpression)
	}
	if !utf8.ValidString(text) {
		return nil, fmt.Errorf("the %s is not valid UTF-8", what)
	}
	tokens, err := scan(text)
	return &parser{tokens: tokens}, err
}

func (p *parser) peek() token {
	if p.at < len(p.tokens) {
		return p.tokens[p.at]
	}
	return token{}
}

func (p *parser) take(operator string) bool {
	if t := p.peek(); t.kind == 'o' && t.text == operator {
		p.at++
		return true
	}
	return false
}

func (p *parser) takeWord(name string) bool {
	if p.peek().word(name) {
		p.at++
		return true
	}
	return false
}

func (p *parser) unexpected(want string) error {
	return fmt.Errorf("the expression has %s where %s is expected", p.peek(), want)
}

func (p *parser) expect(operator string) error {
	if !p.take(operator) {
		return p.unexpected(strconv.Quote(operator))
	}
	return nil
}

func parseFilter(text string) (*node, error) {
	p, err := newParser(text, "filter")
	if err != nil {
		return nil, err
	}
	n, err := p.or()
	if err == nil && p.at < len(p.tokens) {
		err = p.unexpected("the end")
	}
	return n, need(n, err, true)
}

// need checks that a part is a predicate, or that it is an expression.
func need(n *node, err error, predicate bool) error {
	switch {
	case err != nil:
		return err
	case predicate && !n.predicate:
		return errors.New("the expression has a value where a condition is expected")
	case !predicate && n.predicate:
		return errors.New("the expression has a condition where a value is expected")
	}
	return nil
}

func (p *parser) or() (*node, error)  { return p.logical("OR", p.and) }
func (p *parser) and() (*node, error) { return p.logical("AND", p.not) }

func (p *parser) logical(word string, next func() (*node, error)) (*node, error) {
	left, err := next()
	for err == nil && p.peek().word(word) {
		if err = need(left, nil, true); err != nil {
			break
		}
		p.at++
		var right *node
		right, err = next()
		err = need(right, err, true)
		left = &node{op: word, predicate: true, args: []*node{left, right}}
	}
	return left, err
}

func (p *parser) not() (*node, error) {
	if !p.takeWord("NOT") {
		return p.comparison()
	}
	n, err := p.not()
	return &node{op: "NOT", predicate: true, args: []*node{n}}, need(n, err, true)
}

func (p *parser) comparison() (*node, error) {
	left, err := p.sum()
	if err != nil {
		return nil, err
	}
	t := p.peek()
	if t.kind == 'o' && slices.Contains([]string{"=", "<>", "!=", ">", ">=", "<", "<="}, t.text) {
		p.at++
		if t.text == "<>" {
			t.text = "!="
		}
		if err := need(left, nil, false); err != nil {
			return nil, err
		}
		right, err := p.sum()
		return &node{op: t.text, predicate: true, args: []*node{left, right}}, need(right, err, false)
	}
	if p.takeWord("IS") {
		negated := p.takeWord("NOT")
		if !p.takeWord("NULL") {
			return nil, p.unexpected("NULL")
		}
		if left.op != "sys" && left.op != "user" && left.op != "property" {
			return nil, errors.New("IS NULL needs a property")
		}
		return &node{op: "NULL", predicate: true, negated: negated, args: []*node{left}}, nil
	}
	negated := p.takeWord("NOT")
	switch {
	case p.takeWord("IN"):
		n := &node{op: "IN", predicate: true, negated: negated, args: []*node{left}}
		if err := errors.Join(need(left, nil, false), p.expect("(")); err != nil {
			return nil, err
		}
		for {
			item, err := p.sum()
			if err := need(item, err, false); err != nil {
				return nil, err
			}
			n.args = append(n.args, item)
			if !p.take(",") {
				return n, p.expect(")")
			}
		}
	case p.takeWord("LIKE"):
		pattern, err := p.sum()
		if err := errors.Join(need(left, nil, false), need(pattern, err, false)); err != nil {
			return nil, err
		}
		n := &node{op: "LIKE", predicate: true, negated: negated, args: []*node{left, pattern}}
		if p.takeWord("ESCAPE") {
			escape, err := p.sum()
			if err := need(escape, err, false); err != nil {
				return nil, err
			}
			n.args = append(n.args, escape)
		}
		return n, nil
	case negated:
		return nil, p.unexpected("IN or LIKE")
	}
	return left, nil
}

func (p *parser) sum() (*node, error)     { return p.arithmetic("+-", p.product) }
func (p *parser) product() (*node, error) { return p.arithmetic("*/%", p.unary) }

func (p *parser) arithmetic(operators string, next func() (*node, error)) (*node, error) {
	left, err := next()
	for err == nil {
		t := p.peek()
		if t.kind != 'o' || !strings.Contains(operators, t.text) {
			break
		}
		if err = need(left, nil, false); err != nil {
			break
		}
		p.at++
		var right *node
		right, err = next()
		err = need(right, err, false)
		left = &node{op: t.text, args: []*node{left, right}}
	}
	return left, err
}

func (p *parser) unary() (*node, error) {
	for operator, name := range map[string]string{"-": "neg", "+": "pos"} {
		if p.take(operator) {
			// The smallest int64 has no positive counterpart to negate.
			if t := p.peek(); operator == "-" && t.kind == 'n' && t.text == "9223372036854775808" {
				p.at++
				return &node{op: "value", value: int64(-1 << 63)}, nil
			}
			n, err := p.unary()
			return &node{op: name, args: []*node{n}}, need(n, err, false)
		}
	}
	return p.primary()
}

func (p *parser) primary() (*node, error) {
	t := p.peek()
	switch {
	case p.take("("):
		n, err := p.or()
		if err == nil {
			err = p.expect(")")
		}
		return n, err
	case t.kind == 's':
		p.at++
		return &node{op: "value", value: t.text}, nil
	case t.kind == 'n':
		p.at++
		var value any
		var err error
		if strings.ContainsAny(t.text, ".eE") {
			value, err = strconv.ParseFloat(t.text, 64)
		} else {
			value, err = strconv.ParseInt(t.text, 10, 64)
		}
		if err != nil {
			return nil, fmt.Errorf("the expression has an invalid number %q", t.text)
		}
		return &node{op: "value", value: value}, nil
	case p.takeWord("TRUE"):
		return &node{op: "value", value: true}, nil
	case p.takeWord("FALSE"):
		return &node{op: "value", value: false}, nil
	case p.takeWord("NULL"):
		return &node{op: "value"}, nil
	case p.takeWord("EXISTS"):
		if err := p.expect("("); err != nil {
			return nil, err
		}
		property, err := p.property()
		if err == nil {
			err = p.expect(")")
		}
		return &node{op: "EXISTS", predicate: true, args: []*node{property}}, err
	}
	if t.kind == 'i' && p.at+1 < len(p.tokens) && p.tokens[p.at+1] == (token{'o', "("}) {
		p.at += 2
		switch strings.ToLower(t.text) {
		case "newid":
			return &node{op: "newid"}, p.expect(")")
		case "property", "p":
			name, err := p.sum()
			if err := need(name, err, false); err != nil {
				return nil, err
			}
			return &node{op: "property", args: []*node{name}}, p.expect(")")
		}
		return nil, fmt.Errorf("the function %q does not exist; the functions are newid() and property(name)", t.text)
	}
	return p.property()
}

// property reads [scope.]name.
func (p *parser) property() (*node, error) {
	first := p.peek()
	if err := p.identifier(); err != nil {
		return nil, err
	}
	if !p.take(".") {
		return &node{op: "user", name: first.text}, nil
	}
	name := p.peek()
	if err := p.identifier(); err != nil {
		return nil, err
	}
	scope := strings.ToLower(first.text)
	if first.kind != 'i' || scope != "sys" && scope != "user" {
		return nil, fmt.Errorf("the scope of a property is sys or user, not %q", first.text)
	}
	return &node{op: scope, name: name.text}, nil
}

func (p *parser) identifier() error {
	t := p.peek()
	if t.kind != 'i' && t.kind != 'd' || t.text == "" || t.kind == 'i' && slices.Contains(reserved, strings.ToUpper(t.text)) {
		return p.unexpected("a property")
	}
	p.at++
	return nil
}

// statement is SET property = value, or REMOVE property when value is nil.
type statement struct {
	property *node
	value    *node
}

func parseAction(text string) ([]statement, error) {
	p, err := newParser(text, "action")
	if err != nil {
		return nil, err
	}
	var out []statement
	for p.at < len(p.tokens) {
		if len(out) == maxStatements {
			return nil, fmt.Errorf("the action has more than %d statements", maxStatements)
		}
		set := p.takeWord("SET")
		if !set && !p.takeWord("REMOVE") {
			return nil, p.unexpected("SET or REMOVE")
		}
		s := statement{}
		if s.property, err = p.property(); err != nil {
			return nil, err
		}
		if set {
			if err := p.expect("="); err != nil {
				return nil, err
			}
			s.value, err = p.sum()
			if err := need(s.value, err, false); err != nil {
				return nil, err
			}
		}
		if s.property.op == "sys" && (!set || textName(s.property.name) == "") {
			return nil, fmt.Errorf("the action cannot change the system property %q; it can set %s", s.property.name, strings.Join(textNames, ", "))
		}
		if set && s.property.op == "user" {
			if err := PropertyName(s.property.name); err != nil {
				return nil, err
			}
		}
		out = append(out, s)
		if !p.take(";") {
			p.take(",")
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the action is empty")
	}
	return out, nil
}
