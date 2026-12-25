package kusto

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Error is a query that is refused, with the place of the reason. The message
// names parts of the query, but never a value of a row.
type Error struct {
	Syntax       bool // or the names and types are wrong
	Line, Column int  // from 1; the column counts characters
	Message      string
	at           int
}

func (e *Error) Error() string {
	return fmt.Sprintf("line %d, column %d: %s", e.Line, e.Column, e.Message)
}

func malformed(at int, format string, args ...any) error {
	return &Error{Syntax: true, at: at, Message: fmt.Sprintf(format, args...)}
}

func refuse(at int, format string, args ...any) error {
	return &Error{at: at, Message: fmt.Sprintf(format, args...)}
}

// problem is an error of a function, which does not know its place.
type problem string

func (p problem) Error() string { return string(p) }

// locate sets the line and the column of the place in the text.
func (e *Error) locate(text string) {
	before := text[:min(e.at, len(text))]
	e.Line = 1 + strings.Count(before, "\n")
	e.Column = 1 + utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:])
}

type tokenKind uint8

const (
	endToken tokenKind = iota
	nameToken
	markToken // an operator or a bracket
	valueToken
)

type token struct {
	kind    tokenKind
	text    string // of a name or a mark
	value   any    // of a literal, with its type
	typ     Type
	at, end int
}

// raw are the types whose literals are written as type(text) with a text that
// is not an expression.
var raw = map[string]Type{"bool": Bool, "boolean": Bool, "datetime": Datetime, "date": Datetime, "guid": GUID, "uuid": GUID, "uniqueid": GUID,
	"int": Int, "long": Long, "real": Real, "double": Real, "timespan": Timespan, "time": Timespan}

// marks are the operators of more than one character. The longest stand first.
var marks = []string{"==", "!=", "=~", "!~", "<=", ">=", "<>", "..", "=>"}

func letter(c byte) bool   { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' }
func digit(c byte) bool    { return c >= '0' && c <= '9' }
func wordByte(c byte) bool { return letter(c) || digit(c) }

// scan splits a query into tokens. The last one is the end of the text.
func scan(text string) ([]token, error) {
	var out []token
	var joined strings.Builder
	for i := 0; ; {
		for i < len(text) {
			if c := text[i]; c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				i++
			} else if strings.HasPrefix(text[i:], "//") {
				if n := strings.IndexByte(text[i:], '\n'); n >= 0 {
					i += n
				} else {
					i = len(text)
				}
			} else {
				break
			}
		}
		if i == len(text) {
			return append(out, token{at: i, end: i}), nil
		}
		t, err := next(text, i)
		if err != nil {
			return nil, err
		}
		i = t.end
		// Strings that stand side by side are one string.
		if t.typ == String {
			n := len(out) - 1
			together := n >= 0 && out[n].typ == String
			if !together {
				joined = strings.Builder{}
			}
			joined.WriteString(t.value.(string))
			if together {
				out[n].value, out[n].end = joined.String(), t.end
				continue
			}
		}
		out = append(out, t)
	}
}

func next(text string, at int) (token, error) {
	rest := text[at:]
	c := rest[0]
	switch {
	case c == '"' || c == '\'' || c == '@' || strings.HasPrefix(rest, "```") || (c == 'h' || c == 'H') && len(rest) > 1 && (rest[1] == '"' || rest[1] == '\'' || rest[1] == '@'):
		return textToken(text, at)
	case digit(c):
		return numberToken(text, at)
	case letter(c) || c == '$' && len(rest) > 1 && letter(rest[1]):
		n := 1
		for n < len(rest) && wordByte(rest[n]) {
			n++
		}
		name := rest[:n]
		if typ, ok := raw[name]; ok {
			if inner := strings.TrimLeft(rest[n:], " \t\r\n"); strings.HasPrefix(inner, "(") {
				return rawToken(text, at, len(text)-len(inner)+1, typ)
			}
		}
		if n < len(rest) && rest[n] == '~' && name == "in" {
			n++
		}
		return token{kind: nameToken, text: rest[:n], at: at, end: at + n}, nil
	case c == '!' && len(rest) > 1 && letter(rest[1]):
		t, err := next(text, at+1)
		t.at, t.kind, t.text = at, markToken, "!"+t.text
		if err == nil && t.value != nil {
			err = malformed(at, "'!' does not belong here")
		}
		return t, err
	}
	for _, mark := range marks {
		if strings.HasPrefix(rest, mark) {
			return token{kind: markToken, text: mark, at: at, end: at + len(mark)}, nil
		}
	}
	if strings.IndexByte("|()[]{},;:.=<>+-*/%", c) >= 0 {
		return token{kind: markToken, text: rest[:1], at: at, end: at + 1}, nil
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return token{}, malformed(at, "%q does not belong here", r)
}

// numberToken reads a number, or a time such as 1.5h.
func numberToken(text string, at int) (token, error) {
	rest := text[at:]
	n, typ := 0, Long
	if strings.HasPrefix(rest, "0x") || strings.HasPrefix(rest, "0X") {
		for n = 2; n < len(rest) && wordByte(rest[n]); n++ {
		}
		value, err := strconv.ParseInt(rest[2:n], 16, 64)
		if err != nil {
			return token{}, malformed(at, "%.40q is no hexadecimal number of 64 bits", rest[:n])
		}
		return token{kind: valueToken, typ: Long, value: value, at: at, end: at + n}, nil
	}
	digits := func() {
		for n < len(rest) && digit(rest[n]) {
			n++
		}
	}
	digits()
	// "1..5" are two numbers.
	if n+1 < len(rest) && rest[n] == '.' && digit(rest[n+1]) {
		typ = Real
		n++
		digits()
	}
	if m := n + 1; m < len(rest) && (rest[n] == 'e' || rest[n] == 'E') {
		if m+1 < len(rest) && (rest[m] == '-' || rest[m] == '+') {
			m++
		}
		if digit(rest[m]) {
			typ, n = Real, m
			digits()
		}
	}
	number, m := rest[:n], n
	for m < len(rest) && wordByte(rest[m]) {
		m++
	}
	t := token{kind: valueToken, typ: typ, at: at, end: at + m}
	var err error
	switch {
	case m > n:
		span, ok := spanOf(number, rest[n:m])
		if t.typ, t.value = Timespan, span; !ok {
			err = malformed(at, "%.40q is no number and no timespan", rest[:m])
		}
	case typ == Real:
		t.value, err = strconv.ParseFloat(number, 64)
	default:
		t.value, err = strconv.ParseInt(number, 10, 64)
	}
	if err != nil {
		return token{}, malformed(at, "%.40q is no value of the type %s", rest[:m], t.typ)
	}
	return t, nil
}

// rawToken reads a literal such as datetime(2030-01-02 03:04), from the text
// after the bracket on.
func rawToken(text string, at, from int, typ Type) (token, error) {
	n := strings.IndexByte(text[from:], ')')
	if n < 0 || n > 100 {
		return token{}, malformed(at, "the literal of the type %s has no end", typ)
	}
	t := token{kind: valueToken, typ: typ, at: at, end: from + n + 1}
	inner := strings.TrimSpace(text[from : from+n])
	if m := len(inner) - 1; m > 0 && (inner[0] == '"' || inner[0] == '\'') && inner[m] == inner[0] {
		inner = inner[1:m]
	}
	switch {
	case inner == "null":
		return t, nil
	case inner == "" && typ == Datetime:
		t.kind, t.text = nameToken, "datetime()"
		return t, nil
	case typ == Real && strings.EqualFold(strings.TrimLeft(inner, "+-"), "inf"), typ == Real && strings.EqualFold(inner, "nan"):
		t.value, _ = strconv.ParseFloat(inner, 64)
		return t, nil
	}
	if t.value = cast(inner, typ); t.value == nil {
		return token{}, malformed(at, "%.40q is no value of the type %s", inner, typ)
	}
	return t, nil
}

var escapes = map[byte]string{'\\': `\`, '"': `"`, '\'': `'`, 'n': "\n", 'r': "\r", 't': "\t", 'a': "\a", 'b': "\b", 'f': "\f", 'v': "\v", '0': "\x00"}

// textToken reads one string literal.
func textToken(text string, at int) (token, error) {
	i := at
	if text[i] == 'h' || text[i] == 'H' {
		i++
	}
	done := func(value string, end int) (token, error) {
		if !utf8.ValidString(value) {
			return token{}, malformed(at, "the string is no valid UTF-8")
		}
		return token{kind: valueToken, typ: String, value: value, at: at, end: end}, nil
	}
	if strings.HasPrefix(text[i:], "```") {
		if n := strings.Index(text[i+3:], "```"); n >= 0 {
			return done(text[i+3:i+3+n], i+6+n)
		}
		return token{}, malformed(at, "the string has no end")
	}
	verbatim := text[i] == '@'
	if verbatim {
		i++
	}
	if i == len(text) || text[i] != '"' && text[i] != '\'' {
		return token{}, malformed(at, "'@' must stand before a string")
	}
	quote := text[i]
	var out strings.Builder
	for i++; i < len(text) && text[i] != '\n'; i++ {
		c := text[i]
		switch {
		case c == quote && verbatim && i+1 < len(text) && text[i+1] == quote:
			out.WriteByte(quote)
			i++
		case c == quote:
			return done(out.String(), i+1)
		case c == '\\' && !verbatim && i+1 < len(text):
			i++
			if plain, ok := escapes[text[i]]; ok {
				out.WriteString(plain)
				continue
			}
			size := map[byte]int{'x': 2, 'u': 4, 'U': 8}[text[i]]
			code, err := strconv.ParseUint(text[min(i+1, len(text)):min(i+1+size, len(text))], 16, 32)
			if size == 0 || err != nil || code > utf8.MaxRune {
				return token{}, malformed(i-1, "the escape %q is not known; write the backslash twice, or @ before the string", text[i-1:i+1])
			}
			out.WriteRune(rune(code))
			i += size
		default:
			out.WriteByte(c)
		}
	}
	return token{}, malformed(at, "the string has no end")
}
