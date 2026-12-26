package pubsub

import (
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// maxFilter is the documented length of a filter. It bounds the depth and the
// work of everything below.
const maxFilter = 256

// predicate decides by the attributes of a message.
type predicate func(map[string]string) bool

// parseFilter reads an expression of the filter language of subscriptions:
// https://docs.cloud.google.com/pubsub/docs/subscription-message-filter
func parseFilter(text string) (predicate, error) {
	if len(text) > maxFilter {
		return nil, rest.Invalid("Subscription.filter is longer than %d bytes.", maxFilter)
	}
	if text == "" {
		return func(map[string]string) bool { return true }, nil
	}
	p := &filterParser{text: text}
	match := p.expression()
	if p.space(); p.failed == "" && p.at < len(text) {
		p.fail("unexpected text")
	}
	if p.failed != "" {
		return nil, rest.Invalid("Subscription.filter is not valid: %s at byte %d.", p.failed, p.at)
	}
	return match, nil
}

type filterParser struct {
	text   string
	at     int
	failed string // the first failure, at which the position stays
}

func (p *filterParser) fail(reason string) {
	if p.failed == "" {
		p.failed = reason
	}
}

func (p *filterParser) space() {
	for p.failed == "" && p.at < len(p.text) && strings.IndexByte(" \t\r\n", p.text[p.at]) >= 0 {
		p.at++
	}
}

// take skips a symbol after spaces, if it is next.
func (p *filterParser) take(symbol string) bool {
	p.space()
	if p.failed != "" || !strings.HasPrefix(p.text[p.at:], symbol) {
		return false
	}
	p.at += len(symbol)
	return true
}

// word skips an operator, which no letter of a name follows.
func (p *filterParser) word(name string) bool {
	from := p.at
	if p.take(name) && (p.at == len(p.text) || !nameByte(p.text[p.at])) {
		return true
	}
	if p.failed == "" {
		p.at = from
	}
	return false
}

func nameByte(c byte) bool {
	return c == '-' || c == '_' || '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

// expression reads terms that are joined by one operator. AND and OR together
// need parentheses.
func (p *filterParser) expression() predicate {
	terms := []predicate{p.term()}
	operator := ""
	for p.failed == "" {
		next := ""
		if p.word("AND") {
			next = "AND"
		} else if p.word("OR") {
			next = "OR"
		} else {
			break
		}
		if operator != "" && next != operator {
			p.fail("AND and OR need parentheses when they are combined")
			break
		}
		operator = next
		terms = append(terms, p.term())
	}
	if len(terms) == 1 {
		return terms[0]
	}
	either := operator == "OR"
	return func(attributes map[string]string) bool {
		for _, term := range terms {
			if term(attributes) == either {
				return either
			}
		}
		return !either
	}
}

func (p *filterParser) term() predicate {
	switch {
	case p.failed != "":
	case p.word("NOT") || p.take("-"):
		if term := p.term(); p.failed == "" {
			return func(attributes map[string]string) bool { return !term(attributes) }
		}
	case p.take("("):
		inside := p.expression()
		if !p.take(")") {
			p.fail("a closing parenthesis is missing")
		}
		return inside
	case p.word("hasPrefix"):
		if !p.take("(") || !p.word("attributes") || !p.take(".") {
			p.fail("hasPrefix takes attributes.KEY and a text")
			return nil
		}
		key := p.key()
		if !p.take(",") {
			p.fail("hasPrefix takes attributes.KEY and a text")
		}
		prefix := p.literal()
		if !p.take(")") {
			p.fail("a closing parenthesis is missing")
		}
		return func(attributes map[string]string) bool {
			value, has := attributes[key]
			return has && strings.HasPrefix(value, prefix)
		}
	case p.word("attributes"):
		if p.take(":") {
			key := p.key()
			return func(attributes map[string]string) bool { _, has := attributes[key]; return has }
		}
		if !p.take(".") {
			p.fail("attributes needs :KEY or .KEY")
			return nil
		}
		key := p.key()
		equal := p.take("=")
		if !equal && !p.take("!=") {
			p.fail("a key needs = or !=")
		}
		want := p.literal()
		return func(attributes map[string]string) bool {
			value, has := attributes[key]
			return (has && value == want) == equal
		}
	default:
		p.fail("a comparison of attributes is expected")
	}
	return nil
}

// key reads a name of letters, digits, hyphens and underscores, or a literal.
func (p *filterParser) key() string {
	p.space()
	if p.failed != "" || p.at < len(p.text) && p.text[p.at] == '"' {
		return p.literal()
	}
	from := p.at
	for p.at < len(p.text) && nameByte(p.text[p.at]) {
		p.at++
	}
	if p.at == from {
		p.fail("a key is expected")
	}
	return p.text[from:p.at]
}

// literal reads a text in double quotes. Its escapes are those of a Go string,
// which has all that the language documents.
func (p *filterParser) literal() string {
	p.space()
	if p.failed != "" {
		return ""
	}
	quoted, err := strconv.QuotedPrefix(p.text[p.at:])
	if err != nil || quoted[0] != '"' {
		p.fail("a text in double quotes is expected")
		return ""
	}
	text, err := strconv.Unquote(quoted)
	if err != nil || !utf8.ValidString(text) {
		p.fail("the text is not valid UTF-8")
		return ""
	}
	p.at += len(quoted)
	return text
}
