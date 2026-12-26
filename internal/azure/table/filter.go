package table

import (
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"strings"
)

// maxComparisons is the limit of Azure. The others keep the work for one
// filter small: a query compares every entity of its table.
const (
	maxComparisons = 15
	maxFilterBytes = 32 << 10
	maxFilterDepth = 32
)

// filter is a condition of $filter. Without one, everything matches.
type filter struct {
	op          string // and, or, not, or a comparison
	left, right *filter
	name        string
	constant    value
}

// matches asks get for the properties. A comparison with a property that does
// not exist or that has another type is false.
func (f *filter) matches(get func(string) (value, bool)) bool {
	if f == nil {
		return true
	}
	switch f.op {
	case "and":
		return f.left.matches(get) && f.right.matches(get)
	case "or":
		return f.left.matches(get) || f.right.matches(get)
	case "not":
		return !f.left.matches(get)
	}
	v, found := get(f.name)
	if !found {
		return false
	}
	order, ok := v.compare(f.constant)
	return ok && comparisons[f.op](order)
}

var comparisons = map[string]func(order int) bool{
	"eq": func(n int) bool { return n == 0 },
	"ne": func(n int) bool { return n != 0 },
	"lt": func(n int) bool { return n < 0 },
	"le": func(n int) bool { return n <= 0 },
	"gt": func(n int) bool { return n > 0 },
	"ge": func(n int) bool { return n >= 0 },
}

// mirrored are the comparisons with their sides exchanged.
var mirrored = map[string]string{"eq": "eq", "ne": "ne", "lt": "gt", "le": "ge", "gt": "lt", "ge": "le"}

// word is a bracket, a constant in quotes with the name of its type, or
// anything else up to the next space or bracket.
var word = regexp.MustCompile(`(?s)^(?:[()]|[A-Za-z]*'(?:[^']|'')*'|[^\s()']+)`)

type parser struct {
	rest        string
	next        string // the word that is read next, or "" at the end
	comparisons int
	depth       int
}

var errFilter = because("InvalidInput", "$filter is not a condition that the service supports.")

func parseFilter(text string) (*filter, error) {
	if len(text) > maxFilterBytes {
		return nil, because("InvalidInput", "$filter is too long.")
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	p := &parser{rest: text}
	if err := p.advance(); err != nil {
		return nil, err
	}
	f, err := p.either()
	if err == nil && p.next != "" {
		err = errFilter
	}
	return f, err
}

func (p *parser) advance() error {
	p.rest = strings.TrimLeft(p.rest, " \t\r\n")
	if p.next = word.FindString(p.rest); p.next == "" && p.rest != "" {
		return errFilter
	}
	p.rest = p.rest[len(p.next):]
	return nil
}

func (p *parser) either() (*filter, error) { return p.chain("or", p.both) }
func (p *parser) both() (*filter, error)   { return p.chain("and", p.negated) }

// chain reads conditions that the operator joins. The limit of the comparisons
// also limits its length.
func (p *parser) chain(op string, part func() (*filter, error)) (*filter, error) {
	left, err := part()
	for err == nil && p.next == op {
		if err = p.advance(); err != nil {
			break
		}
		var right *filter
		right, err = part()
		left = &filter{op: op, left: left, right: right}
	}
	return left, err
}

func (p *parser) negated() (*filter, error) {
	if p.next != "not" && p.next != "(" {
		return p.comparison()
	}
	if p.depth++; p.depth > maxFilterDepth {
		return nil, errFilter
	}
	defer func() { p.depth-- }()
	negation := p.next == "not"
	if err := p.advance(); err != nil {
		return nil, err
	}
	if negation {
		inner, err := p.negated()
		return &filter{op: "not", left: inner}, err
	}
	inner, err := p.either()
	if err == nil && p.next != ")" {
		err = errFilter
	}
	if err != nil {
		return nil, err
	}
	return inner, p.advance()
}

// comparison reads a property and a constant in either order. A property
// alone is a Boolean that must be true.
func (p *parser) comparison() (*filter, error) {
	if p.comparisons++; p.comparisons > maxComparisons {
		return nil, because("InvalidInput", "$filter has more than 15 comparisons.")
	}
	name, constant, err := p.operand()
	if err != nil {
		return nil, err
	}
	if comparisons[p.next] == nil {
		if constant != nil {
			return nil, errFilter
		}
		return &filter{op: "eq", name: name, constant: value{edmBoolean, "true"}}, nil
	}
	op := p.next
	if err := p.advance(); err != nil {
		return nil, err
	}
	second, other, err := p.operand()
	if err != nil {
		return nil, err
	}
	if constant != nil {
		op, name, second, constant, other = mirrored[op], second, name, other, constant
	}
	if constant != nil || other == nil {
		return nil, errFilter // two constants or two properties
	}
	return &filter{op: op, name: name, constant: *other}, nil
}

// operand reads the name of a property or a constant.
func (p *parser) operand() (string, *value, error) {
	text := p.next
	if err := p.advance(); err != nil {
		return "", nil, err
	}
	kind := ""
	prefix, quoted, isQuoted := strings.Cut(text, "'")
	switch {
	case isQuoted:
		text = strings.ReplaceAll(strings.TrimSuffix(quoted, "'"), "''", "'")
		switch prefix {
		case "":
			kind = edmString
		case "datetime":
			kind = edmDateTime
		case "guid":
			kind = edmGuid
		case "X", "binary":
			data, err := hex.DecodeString(text)
			if err != nil {
				return "", nil, errFilter
			}
			kind, text = edmBinary, base64.StdEncoding.EncodeToString(data)
		default:
			return "", nil, errFilter
		}
	case text == "true" || text == "false":
		kind = edmBoolean
	case integer.MatchString(text):
		kind = edmInt32
	case integer.MatchString(strings.TrimSuffix(text, "L")):
		kind, text = edmInt64, strings.TrimSuffix(text, "L")
	case number.MatchString(text):
		kind = edmDouble
	default:
		return text, nil, checkName(text)
	}
	v, err := newValue(kind, text)
	return "", &v, err
}
