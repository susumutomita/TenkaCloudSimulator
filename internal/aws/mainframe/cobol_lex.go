package mainframe

import (
	"encoding/hex"
	"fmt"
	"strings"
)

type tokenKind byte

const (
	wordToken tokenKind = iota
	numberToken
	textToken
	symbolToken
	pictureToken
	endToken
)

type token struct {
	kind tokenKind
	text string // upper case for words
	at   string // member and line
}

func (t token) String() string {
	if t.kind == endToken {
		return "the end of the program"
	}
	return t.text
}

// lex reads fixed-format COBOL: columns 1-6 and 73-80 are not program text, and
// column 7 marks comments. COPY takes a member of the same library.
func (l *Library) lex(m *meter, member, source string, depth int) []token {
	if len(source) > MaxSource {
		refuse(member, "The source is larger than %d bytes.", MaxSource)
	}
	if l.bytes -= len(source); l.bytes < 0 {
		refuse(member, "The programs of the version and the COPY members that they copy are larger than %d bytes.", MaxLibrary)
	}
	if depth > 5 {
		refuse(member, "COPY members are nested more than 5 deep.")
	}
	member = strings.ToValidUTF8(member[:min(len(member), 40)], "") // it is part of the position of every line
	var tokens []token
	picture := false
	for number, line := range strings.Split(source, "\n") {
		m.moved(len(line))
		if line = strings.TrimRight(line, " \r"); line == "" {
			continue
		}
		if strings.Contains(line, "\t") {
			refuse(fmt.Sprintf("%s line %d", member, number+1), "The line has a tab. The simulator reads fixed format, where the column counts.")
		}
		if len(line) < 7 || strings.IndexByte("*/Dd", line[6]) >= 0 {
			continue
		}
		at := fmt.Sprintf("%s line %d", member, number+1)
		if len(line) > 72 {
			line = line[:72]
		}
		switch line[6] {
		case ' ':
		case '-':
			refuse(at, "The simulator does not support continuation lines of COBOL (- in column 7).")
		default:
			refuse(at, "Column 7 holds %q. The simulator reads fixed format: program text is in columns 8 to 72.", line[6])
		}
		text := line[7:]
		for i := 0; i < len(text); {
			c := text[i]
			rest := text[i:]
			switch {
			case c == ' ':
				i++
			case picture:
				word, _, _ := strings.Cut(rest, " ")
				i += len(word)
				if strings.EqualFold(word, "IS") {
					continue
				}
				ends := strings.HasSuffix(word, ".")
				tokens = append(tokens, token{pictureToken, strings.ToUpper(strings.TrimSuffix(word, ".")), at})
				if ends {
					tokens = append(tokens, token{symbolToken, ".", at})
				}
				picture = false
			case strings.HasPrefix(rest, "*>"):
				i = len(text)
			case c == '\'' || c == '"':
				value, used := quoted(at, rest)
				tokens = append(tokens, token{textToken, value, at})
				i += used
			case (c == 'X' || c == 'x') && len(rest) > 1 && (rest[1] == '\'' || rest[1] == '"'):
				digits, used := quoted(at, rest[1:])
				value, err := hex.DecodeString(digits)
				if err != nil || len(value) == 0 {
					refuse(at, "%s is not a hexadecimal literal.", rest[:used+1])
				}
				tokens = append(tokens, token{textToken, string(value), at})
				i += used + 1
			case isDigit(c) || c == '.' && len(rest) > 1 && isDigit(rest[1]):
				n := 0
				for n < len(rest) && (isDigit(rest[n]) || rest[n] == '.' && n+1 < len(rest) && isDigit(rest[n+1])) {
					n++
				}
				if n < len(rest) && (isLetter(rest[n]) || rest[n] == '-' && n+1 < len(rest) && (isLetter(rest[n+1]) || isDigit(rest[n+1]))) {
					for n < len(rest) && (isLetter(rest[n]) || isDigit(rest[n]) || rest[n] == '-') {
						n++
					}
					tokens = append(tokens, token{wordToken, strings.ToUpper(rest[:n]), at})
				} else {
					if _, ok := constant(rest[:n]); !ok {
						refuse(at, "%s is not a number of 1 to 18 digits.", rest[:n])
					}
					tokens = append(tokens, token{numberToken, rest[:n], at})
				}
				i += n
			case isLetter(c):
				n := 0
				for n < len(rest) && (isLetter(rest[n]) || isDigit(rest[n]) || rest[n] == '-' || rest[n] == '_') {
					n++
				}
				word := strings.ToUpper(rest[:n])
				tokens = append(tokens, token{wordToken, word, at})
				picture = word == "PIC" || word == "PICTURE"
				i += n
			case c == ',' || c == ';':
				i++
			default:
				n := 1
				for _, long := range []string{"**", ">=", "<=", "<>"} {
					if strings.HasPrefix(rest, long) {
						n = 2
					}
				}
				if !strings.Contains(".()=<>+-*/:", rest[:1]) {
					refuse(at, "The character %q is not COBOL.", rest[:1])
				}
				tokens = append(tokens, token{symbolToken, rest[:n], at})
				i += n
			}
		}
		if len(tokens) > l.words {
			refuse(member, "The programs of the version and the COPY members that they copy have more than %d words.", MaxWords)
		}
		if picture {
			refuse(at, "PIC must have its picture on the same line.")
		}
	}
	l.words -= len(tokens)
	m.hold(len(tokens) * wordMemory)
	return l.copyMembers(m, tokens, depth)
}

func (l *Library) copyMembers(m *meter, tokens []token, depth int) []token {
	var out []token
	for i := 0; i < len(tokens); i++ {
		if tokens[i].kind != wordToken || tokens[i].text != "COPY" {
			out = append(out, tokens[i])
			continue
		}
		if i+2 >= len(tokens) || tokens[i+2].text != "." || tokens[i+1].kind != wordToken && tokens[i+1].kind != textToken {
			refuse(tokens[i].at, "The simulator supports COPY member. without other phrases.")
		}
		name := strings.ToUpper(tokens[i+1].text)
		source, ok := l.copies[name]
		if !ok {
			refuse(tokens[i].at, "The program library has no COPY member %s.", name)
		}
		out = append(out, l.lex(m, name, source, depth+1)...)
		i += 2
	}
	return out
}

// quoted reads a literal and reports how many bytes of text it takes.
func quoted(at, text string) (string, int) {
	var value strings.Builder
	for i := 1; i < len(text); i++ {
		if text[i] != text[0] {
			value.WriteByte(text[i])
		} else if i+1 < len(text) && text[i+1] == text[0] {
			value.WriteByte(text[0])
			i++
		} else {
			return value.String(), i + 1
		}
	}
	refuse(at, "The literal has no closing quote on its line.")
	return "", 0
}

func isDigit(c byte) bool  { return c >= '0' && c <= '9' }
func isLetter(c byte) bool { return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' }
