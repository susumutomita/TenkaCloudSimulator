// Package expression parses and evaluates the function expressions shared by
// Azure Resource Manager templates, Azure Policy rules and Logic Apps workflow
// definitions. Callers supply the functions that read their own state. The
// text is untrusted, so every parse is bounded by length, nesting and node
// count, and every evaluation spends from one Budget.
package expression

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	// MaxLength is the official template limit of one expression.
	MaxLength  = 24576
	maxNesting = 64
	maxNodes   = 4096
)

// Error is a fault of the expression text or its values. Any other error of an
// evaluation comes from the caller's functions, such as a storage failure.
type Error struct{ Message string }

func (e *Error) Error() string { return e.Message }

// Errorf builds an Error.
func Errorf(format string, args ...any) error { return &Error{fmt.Sprintf(format, args...)} }

// Dialect selects the differences between the languages.
type Dialect int

const (
	// Template is the language inside "[...]" of templates and policies.
	Template Dialect = iota
	// Workflow is the language after "@" in workflow definitions. It adds
	// true, false, null and decimal literals and the "?" operator.
	Workflow
)

// Node is one parsed expression: a literal or a call, followed by accesses.
type Node struct {
	// Name is the lower-case function name, or "" for a literal.
	Name    string
	Literal any
	Args    []*Node
	Path    []Access
}

// Access reads a member or element of the value before it. A safe access
// yields null when the value is null or lacks the member.
type Access struct {
	Key  *Node
	Safe bool
}

// Visit calls f for the node and everything below it.
func (n *Node) Visit(f func(*Node)) {
	f(n)
	for _, arg := range n.Args {
		arg.Visit(f)
	}
	for _, access := range n.Path {
		access.Key.Visit(f)
	}
}

// Shown is the node as an error may repeat it: a literal of the expression
// text, or a placeholder for a computed value, which can be a secret. Errors
// name computed values only by their kind.
func (n *Node) Shown() string {
	if n.Name == "" && len(n.Path) == 0 {
		switch n.Literal.(type) {
		case string, int64:
			return excerpt(fmt.Sprint(n.Literal))
		}
	}
	return "(computed)"
}

type parser struct {
	text    string
	at      int
	nodes   int
	dialect Dialect
}

// Parse reads one whole expression, without its surrounding brackets or "@".
func Parse(text string, dialect Dialect) (*Node, error) {
	if len(text) > MaxLength {
		return nil, Errorf("The expression exceeds %d characters.", MaxLength)
	}
	p := &parser{text: text, dialect: dialect}
	node, err := p.expression(0)
	if err != nil {
		return nil, err
	}
	if p.space(); p.at < len(p.text) {
		return nil, p.unexpected()
	}
	return node, nil
}

func (p *parser) unexpected() error {
	if p.at >= len(p.text) {
		return Errorf("The expression '%s' ends unexpectedly.", excerpt(p.text))
	}
	return Errorf("The expression '%s' is not valid: unexpected character '%c' at position %d.", excerpt(p.text), p.text[p.at], p.at)
}

func excerpt(text string) string {
	if len(text) > 200 {
		return strings.ToValidUTF8(text[:200], "") + "..."
	}
	return text
}

func (p *parser) space() {
	for p.at < len(p.text) && strings.IndexByte(" \t\r\n", p.text[p.at]) >= 0 {
		p.at++
	}
}

func (p *parser) take(c byte) bool {
	if p.space(); p.at < len(p.text) && p.text[p.at] == c {
		p.at++
		return true
	}
	return false
}

func (p *parser) node(n *Node) (*Node, error) {
	if p.nodes++; p.nodes > maxNodes {
		return nil, Errorf("The expression has more than %d parts.", maxNodes)
	}
	return n, nil
}

func (p *parser) expression(depth int) (*Node, error) {
	if depth > maxNesting {
		return nil, Errorf("The expression nests deeper than %d levels.", maxNesting)
	}
	p.space()
	if p.at >= len(p.text) {
		return nil, p.unexpected()
	}
	var n *Node
	var err error
	switch c := p.text[p.at]; {
	case c == '\'':
		n, err = p.quoted()
	case c == '-' || c == '+' || c >= '0' && c <= '9':
		n, err = p.number()
	case letter(c):
		n, err = p.call(depth)
	default:
		return nil, p.unexpected()
	}
	if err != nil {
		return nil, err
	}
	return n, p.accesses(n, depth)
}

func letter(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func word(c byte) bool { return letter(c) || c >= '0' && c <= '9' }

// quoted reads a string in single quotes, where ” stands for one quote.
func (p *parser) quoted() (*Node, error) {
	var b strings.Builder
	for p.at++; p.at < len(p.text); p.at++ {
		if p.text[p.at] != '\'' {
			b.WriteByte(p.text[p.at])
			continue
		}
		if p.at+1 < len(p.text) && p.text[p.at+1] == '\'' {
			b.WriteByte('\'')
			p.at++
			continue
		}
		p.at++
		return p.node(&Node{Literal: b.String()})
	}
	return nil, Errorf("The expression '%s' has an unterminated string.", excerpt(p.text))
}

func (p *parser) number() (*Node, error) {
	start := p.at
	p.at++
	allowed := "0123456789"
	if p.dialect == Workflow {
		allowed += ".eE"
	}
	for p.at < len(p.text) && strings.IndexByte(allowed, p.text[p.at]) >= 0 {
		p.at++
	}
	text := p.text[start:p.at]
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return p.node(&Node{Literal: n})
	}
	if p.dialect == Workflow {
		if f, err := strconv.ParseFloat(text, 64); err == nil {
			return p.node(&Node{Literal: f})
		}
	}
	return nil, Errorf("The expression '%s' has an invalid number '%s'.", excerpt(p.text), excerpt(text))
}

func (p *parser) call(depth int) (*Node, error) {
	start := p.at
	for p.at < len(p.text) && (word(p.text[p.at]) || p.text[p.at] == '.') {
		p.at++
	}
	name := p.text[start:p.at]
	n, err := p.node(&Node{Name: strings.ToLower(name)})
	if err != nil {
		return nil, err
	}
	if !p.take('(') {
		if p.dialect == Workflow {
			switch n.Name {
			case "true", "false":
				return &Node{Literal: n.Name == "true"}, nil
			case "null":
				return &Node{}, nil
			}
		}
		return nil, Errorf("The expression '%s' is not valid: '%s' is not followed by its parameters.", excerpt(p.text), excerpt(name))
	}
	if p.take(')') {
		return n, nil
	}
	for {
		arg, err := p.expression(depth + 1)
		if err != nil {
			return nil, err
		}
		n.Args = append(n.Args, arg)
		if p.take(')') {
			return n, nil
		}
		if !p.take(',') {
			return nil, p.unexpected()
		}
	}
}

func (p *parser) accesses(n *Node, depth int) error {
	for {
		safe := p.dialect == Workflow && p.take('?')
		switch {
		case p.take('.'):
			start := p.at
			for p.at < len(p.text) && (word(p.text[p.at]) || p.text[p.at] == '$') {
				p.at++
			}
			if start == p.at {
				return p.unexpected()
			}
			key, err := p.node(&Node{Literal: p.text[start:p.at]})
			if err != nil {
				return err
			}
			n.Path = append(n.Path, Access{key, safe})
		case p.take('['):
			key, err := p.expression(depth + 1)
			if err != nil {
				return err
			}
			if !p.take(']') {
				return p.unexpected()
			}
			n.Path = append(n.Path, Access{key, safe})
		case safe:
			return p.unexpected()
		default:
			return nil
		}
	}
}
