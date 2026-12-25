// Package filter reads the filters of Cloud Logging and Cloud Monitoring:
// comparisons that are joined with AND, OR, NOT and parentheses. OR binds more
// than AND, and AND can be left out. What a comparison is belongs to its service.
package filter

import (
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Local bounds of a filter and of its regular expressions.
const (
	maxTerms   = 500
	maxDepth   = 50
	maxProgram = 1000 // instructions of a compiled expression
)

// Node is a part of a filter.
type Node[T any] struct {
	Op    string // AND, OR or NOT, or "" for a comparison
	Parts []*Node[T]
	Term  T
}

// All is the filter that selects everything, and None the one that selects nothing.
func All[T any]() *Node[T]  { return &Node[T]{Op: "AND"} }
func None[T any]() *Node[T] { return &Node[T]{Op: "OR"} }

func Term[T any](term T) *Node[T] { return &Node[T]{Term: term} }

// Selects works out the filter from its comparisons.
func (n *Node[T]) Selects(matches func(T) bool) bool {
	switch n.Op {
	case "AND":
		return !slices.ContainsFunc(n.Parts, func(part *Node[T]) bool { return !part.Selects(matches) })
	case "OR":
		return slices.ContainsFunc(n.Parts, func(part *Node[T]) bool { return part.Selects(matches) })
	case "NOT":
		return !n.Parts[0].Selects(matches)
	}
	return matches(n.Term)
}

// Parser reads a filter in one pass.
type Parser[T any] struct {
	// Plain is for Cloud Monitoring, whose filters have neither comments nor NOT.
	Plain bool

	text             string
	at, terms, depth int
}

// Parse returns the tree of a filter of at most this many bytes. term reads a
// comparison. An empty filter selects everything.
func (p *Parser[T]) Parse(text string, most int, term func() (*Node[T], error)) (*Node[T], error) {
	if len(text) > most {
		return nil, rest.Invalid("A filter can have at most %d characters.", most)
	}
	if p.text = text; p.end() {
		return All[T](), nil
	}
	n, err := p.all(term)
	if err == nil && p.at < len(p.text) {
		err = p.Wrong("There is a parenthesis too many")
	}
	return n, err
}

// Wrong tells that the filter cannot be read at the place that the parser has
// reached.
func (p *Parser[T]) Wrong(reason string) error {
	return rest.Invalid("The filter cannot be read. %s at character %d.", reason, p.at+1)
}

// Next reports whether a text comes next.
func (p *Parser[T]) Next(text string) bool { return strings.HasPrefix(p.text[p.at:], text) }

// end skips white space and comments and reports whether the filter ends.
func (p *Parser[T]) end() bool {
	for p.at < len(p.text) {
		switch {
		case p.Next("--") && !p.Plain:
			if line := strings.IndexByte(p.text[p.at:], '\n'); line >= 0 {
				p.at += line
			} else {
				p.at = len(p.text)
			}
		case strings.IndexByte(" \t\r\n", p.text[p.at]) >= 0:
			p.at++
		default:
			return false
		}
	}
	return true
}

// special are the characters that end a word.
const special = " \t\r\n\"()=<>:,~!"

// Word reads the characters up to a special one.
func (p *Parser[T]) Word() string {
	from := p.at
	for p.at < len(p.text) && strings.IndexByte(special, p.text[p.at]) < 0 {
		p.at++
	}
	return p.text[from:p.at]
}

// Take skips a text, and white space around it, if it comes next. A word is
// only taken as a whole.
func (p *Parser[T]) Take(next string) bool {
	p.end()
	after := p.at + len(next)
	if !p.Next(next) || next[0] >= 'A' && after < len(p.text) && strings.IndexByte(special, p.text[after]) < 0 {
		return false
	}
	p.at = after
	p.end()
	return true
}

// Operator takes the operator that comes next, "" if there is none. Longer
// ones come first in known.
func (p *Parser[T]) Operator(known []string) string {
	for _, op := range known {
		if p.Take(op) {
			return op
		}
	}
	return ""
}

func (p *Parser[T]) all(term func() (*Node[T], error)) (*Node[T], error) {
	n := All[T]()
	for {
		part, err := p.any(term)
		if err != nil {
			return nil, err
		}
		n.Parts = append(n.Parts, part)
		if !p.Take("AND") && (p.end() || p.Next(")")) {
			return n.simple(), nil
		}
	}
}

func (p *Parser[T]) any(term func() (*Node[T], error)) (*Node[T], error) {
	n := None[T]()
	for {
		part, err := p.one(term)
		if err != nil {
			return nil, err
		}
		if n.Parts = append(n.Parts, part); !p.Take("OR") {
			return n.simple(), nil
		}
	}
}

func (n *Node[T]) simple() *Node[T] {
	if len(n.Parts) == 1 {
		return n.Parts[0]
	}
	return n
}

// Minus reports whether a hyphen comes next that does not begin a number.
func (p *Parser[T]) Minus() bool {
	next := p.text[p.at:]
	return len(next) > 1 && next[0] == '-' && (next[1] < '0' || next[1] > '9')
}

// Value reads the right side of a comparison: a value that term reads, or an
// expression of values in parentheses.
func (p *Parser[T]) Value(term func() (*Node[T], error)) (*Node[T], error) {
	p.terms-- // one counts each value
	return p.one(term)
}

// one reads a comparison, with a NOT before it, or an expression in parentheses.
func (p *Parser[T]) one(term func() (*Node[T], error)) (*Node[T], error) {
	if p.depth++; p.depth > maxDepth {
		return nil, rest.Invalid("A filter can be at most %d levels deep in the simulator.", maxDepth)
	}
	defer func() { p.depth-- }()
	p.end()
	switch minus := !p.Plain && p.Minus(); {
	case minus || !p.Plain && p.Take("NOT"):
		if minus {
			p.at++
		}
		part, err := p.one(term)
		return &Node[T]{Op: "NOT", Parts: []*Node[T]{part}}, err
	case p.Take("("):
		n, err := p.all(term)
		if err == nil && !p.Take(")") {
			err = p.Wrong("A closing parenthesis is missing")
		}
		return n, err
	}
	if p.terms++; p.terms > maxTerms {
		return nil, rest.Invalid("A filter can have at most %d values in the simulator.", maxTerms)
	}
	return term()
}

// Quoted reads a text in double quotes. In a regular expression only the
// escapes of the quotation mark and the backslash are undone; the others belong
// to it.
func (p *Parser[T]) Quoted(expression bool) (string, error) {
	out := strings.Builder{}
	for p.at++; p.at < len(p.text); p.at++ {
		c := p.text[p.at]
		if c == '"' {
			p.at++
			return out.String(), nil
		}
		if c != '\\' {
			out.WriteByte(c)
			continue
		}
		if p.at++; p.at == len(p.text) {
			break
		}
		if c = p.text[p.at]; c == '"' || c == '\\' {
			out.WriteByte(c)
		} else if at := strings.IndexByte("nrtabfv", c); at >= 0 && !expression {
			out.WriteByte("\n\r\t\a\b\f\v"[at])
		} else {
			out.WriteByte('\\')
			out.WriteByte(c)
		}
	}
	return "", p.Wrong("A closing quotation mark is missing")
}

// Expression compiles a regular expression and tells the size of its program,
// which bounds the time that each character takes.
func Expression(given string) (*regexp.Regexp, int, error) {
	tree, err := syntax.Parse(given, syntax.Perl)
	if err != nil {
		return nil, 0, rest.Invalid("The filter has a regular expression that is not in the RE2 syntax.")
	}
	program, err := syntax.Compile(tree.Simplify())
	if err != nil || len(program.Inst) > maxProgram {
		return nil, 0, rest.Invalid("The filter has a regular expression that is too large for the simulator.")
	}
	pattern, err := regexp.Compile(given)
	return pattern, len(program.Inst), err
}
