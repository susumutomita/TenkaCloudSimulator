package delegation

import (
	"bytes"
	"regexp"
	"slices"
	"unicode"
	"unicode/utf8"
)

// A policy may contain what this grammar describes and nothing else. The
// pinned library and other Cedar tools read some texts differently, such as
// escapes in a pattern or signs in a number, and no list of those can be
// complete. The grammar refuses much valid Cedar for that reason. Every
// condition it accepts has a value for every request.
//
//	policy    = { statement }
//	statement = ( "permit" | "forbid" ) "(" scope "," action "," scope ")"
//	            { ( "when" | "unless" ) "{" condition "}" } ";"
//	scope     = ( "principal" | "resource" ) [ ( "==" | "in" ) entity | "is" type [ "in" entity ] ]
//	action    = "action" [ "==" entity | "in" ( entity | list ) ]
//	condition = test { ( "&&" | "||" ) test }
//	test      = [ "!" ] ( "(" condition ")" | list "." "contains" "(" operand ")" )
//	          | operand ( ( "==" | "!=" ) operand | "in" ( operand | list ) | "is" type [ "in" ( operand | list ) ] )
//	operand   = "principal" | "action" | "resource" | entity
//	list      = "[" entity { "," entity } "]"
//	entity    = type "::" string
//	string    = '"' { any visible character but '"' and "\" } '"'
//
// A type is one identifier that Cedar does not reserve. Line comments, spaces,
// tabs and line ends may stand between two tokens.
type syntax struct {
	document []byte
	at       int    // where the current token starts
	token    string // "" at the end and in front of a text that is no token
	depth    int
	tests    int // in the current statement, without parentheses
}

var reserved = []string{"__cedar", "else", "false", "has", "if", "in", "is", "like", "then", "true"}

var word = regexp.MustCompile(`^[A-Za-z_]`)
var between = regexp.MustCompile(`^(?:[ \t\r\n]|//[^\n]*)*`)
var token = regexp.MustCompile(`^(?:"[^"\\\t\n]*"|[A-Za-z_][A-Za-z0-9_]*|::|[=!]=|&&|\|\||[(){}\[\],;.!])`)

// Other tools parse and evaluate a condition with recursion. The reference
// implementation runs out of stack at about 400 joined tests, so both bounds
// stay far below that. A list can hold any number of names.
const maxDepth, maxTests = 16, 100

// refused returns the offset of a text that a document may not contain, or
// -1. It looks for characters in the whole document before it reads tokens.
func refused(document []byte) int {
	if at := refusedCharacter(document); at >= 0 {
		return at
	}
	s := &syntax{document: document}
	s.advance()
	for s.at < len(document) {
		if !s.statement() {
			return s.at
		}
	}
	return -1
}

func (s *syntax) advance() {
	s.at += len(s.token)
	s.at += len(between.Find(s.document[s.at:]))
	s.token = string(token.Find(s.document[s.at:]))
}

// take moves on if the current token is one of the texts.
func (s *syntax) take(texts ...string) bool {
	for _, text := range texts {
		if s.token == text {
			s.advance()
			return true
		}
	}
	return false
}

func (s *syntax) statement() bool {
	s.tests = 0
	if !s.take("permit", "forbid") || !s.take("(") || !s.scope("principal") || !s.take(",") || !s.action() || !s.take(",") || !s.scope("resource") || !s.take(")") {
		return false
	}
	for s.take("when", "unless") {
		if !s.take("{") || !s.condition() || !s.take("}") {
			return false
		}
	}
	return s.take(";")
}

func (s *syntax) scope(variable string) bool {
	switch {
	case !s.take(variable):
		return false
	case s.take("==", "in"):
		return s.entity()
	case s.take("is"):
		return s.kind() && (!s.take("in") || s.entity())
	}
	return true
}

func (s *syntax) action() bool {
	switch {
	case !s.take("action"):
		return false
	case s.take("=="):
		return s.entity()
	case s.take("in"):
		return s.members(s.entity)
	}
	return true
}

func (s *syntax) condition() bool {
	for s.test() {
		if !s.take("&&", "||") {
			return true
		}
	}
	return false
}

func (s *syntax) test() bool {
	negated := s.take("!")
	if s.token == "(" && s.depth < maxDepth {
		s.advance()
		s.depth++
		complete := s.condition() && s.take(")")
		s.depth--
		return complete
	}
	s.tests++
	switch {
	case s.tests > maxTests:
		return false
	case s.token == "[":
		return s.list() && s.take(".") && s.take("contains") && s.take("(") && s.operand() && s.take(")")
	case negated || !s.operand():
		return false
	case s.take("==", "!="):
		return s.operand()
	case s.take("in"):
		return s.members(s.operand)
	case s.take("is"):
		return s.kind() && (!s.take("in") || s.members(s.operand))
	}
	return false
}

func (s *syntax) members(single func() bool) bool {
	if s.token == "[" {
		return s.list()
	}
	return single()
}

func (s *syntax) list() bool {
	if !s.take("[") || !s.entity() {
		return false
	}
	for s.take(",") {
		if !s.entity() {
			return false
		}
	}
	return s.take("]")
}

func (s *syntax) operand() bool {
	return s.take("principal", "action", "resource") || s.entity()
}

func (s *syntax) entity() bool {
	if !s.kind() || !s.take("::") || s.token == "" || s.token[0] != '"' {
		return false
	}
	s.advance()
	return true
}

func (s *syntax) kind() bool {
	if !word.MatchString(s.token) || slices.Contains(reserved, s.token) {
		return false
	}
	s.advance()
	return true
}

// refusedCharacter permits visible characters, spaces, tabs and the line ends
// LF and CRLF, in comments too. A statement behind any other line break looks
// like a line of its own but still belongs to the comment in front of it. A
// character that hides or reorders text can mislead a reader in the same way.
func refusedCharacter(document []byte) int {
	for at := 0; at < len(document); {
		character, size := utf8.DecodeRune(document[at:])
		switch {
		case character == utf8.RuneError && size == 1:
			return at
		case character == '\r' && bytes.HasPrefix(document[at+1:], []byte("\n")):
		case !unicode.IsGraphic(character) && character != '\t' && character != '\n':
			return at
		}
		at += size
	}
	return -1
}

// place counts lines and characters from one, as the library does.
func place(document []byte, at int) (line, column int) {
	before := document[:at]
	return bytes.Count(before, []byte("\n")) + 1, utf8.RuneCount(before[bytes.LastIndexByte(before, '\n')+1:]) + 1
}
