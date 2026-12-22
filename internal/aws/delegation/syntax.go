package delegation

import (
	"bytes"
	"regexp"
	"slices"
	"unicode"
	"unicode/utf8"
)

// A document may consist of these tokens alone. The pinned library also takes
// block comments and longer chains of "!" or "-". The Cedar grammar has
// neither, so other tools would refuse such a file or read other statements.
var token = regexp.MustCompile(`^(?:[ \t\r\n]+|//[^\n]*|"(?:[^"\\\n]|\\.)*"|[A-Za-z_][A-Za-z0-9_]*|[0-9]+|::|[!=<>]=|&&|\|\||[@.,;:(){}\[\]+*<>!-])`)

// "!" or "-" may stand at most this many times in front of an operand.
const maxChain = 4

// An operand follows these words, so a "-" after one of them negates. After
// any other word it subtracts.
var connectives = []string{"if", "then", "else", "in"}

// refused returns the offset of the first character that a document may not
// contain, or -1.
func refused(document []byte) int {
	if at := refusedCharacter(document); at >= 0 {
		return at
	}
	var chain byte // the operator that the current chain repeats
	length := 0
	operand := false // whether the previous token can end an operand
	for at := 0; at < len(document); {
		text := token.Find(document[at:])
		if len(text) == 0 {
			return at
		}
		first := text[0]
		switch {
		case first == ' ' || first == '\t' || first == '\r' || first == '\n' || bytes.HasPrefix(text, []byte("//")):
		case len(text) == 1 && (first == '!' || first == '-' && !operand):
			if length == maxChain || length > 0 && chain != first {
				return at
			}
			chain, length = first, length+1
		default:
			length = 0
			operand = endsOperand(text)
		}
		at += len(text)
	}
	return -1
}

func endsOperand(text []byte) bool {
	switch first := text[0]; {
	case first == '"', first == ')', first == ']', first == '}', first >= '0' && first <= '9':
		return true
	case first == '_', unicode.IsLetter(rune(first)):
		return !slices.Contains(connectives, string(text))
	}
	return false
}

// refusedCharacter permits tabs, line feeds and carriage returns directly in
// front of a line feed. A carriage return alone ends a line comment for other
// Cedar tools but not for the pinned library, which would skip what follows.
func refusedCharacter(document []byte) int {
	for at := 0; at < len(document); {
		character, size := utf8.DecodeRune(document[at:])
		switch {
		case character == utf8.RuneError && size == 1:
			return at
		case character == '\r' && bytes.HasPrefix(document[at+1:], []byte("\n")):
		case unicode.IsControl(character) && character != '\t' && character != '\n':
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
