package dlp

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// token is a run of letters or of digits. As documented for dictionaries, every
// other character is whitespace, and a match must not begin or end inside a run.
type token struct {
	from, to int
	digits   bool
	gap      bool // whitespace comes before it
	text     string
}

// Kinds of characters. Those outside the Basic Multilingual Plane are whitespace.
func isDigit(c rune) bool { return c <= 0xffff && unicode.IsDigit(c) }

func isLetter(c rune) bool {
	return c <= 0xffff && (unicode.IsLetter(c) || c >= 0x80 && unicode.In(c, unicode.Nl, unicode.Other_Alphabetic))
}

func tokens(s string) []token {
	found, gap := []token{}, false
	for at := 0; at < len(s); {
		c, size := utf8.DecodeRuneInString(s[at:])
		same := isLetter
		if isDigit(c) {
			same = isDigit
		} else if !isLetter(c) {
			at, gap = at+size, true
			continue
		}
		t := token{from: at, gap: gap, digits: isDigit(c)}
		for at < len(s) && same(c) {
			at += size
			c, size = utf8.DecodeRuneInString(s[at:])
		}
		t.to, gap = at, false
		t.text = strings.ToLower(s[t.from:at])
		found = append(found, t)
	}
	return found
}

// words are the phrases of a dictionary, as a tree of their tokens.
type words struct {
	next map[step]int
	ends []bool // of a node, that a phrase ends there
}

type step struct {
	at   int
	gap  bool
	text string
}

func (w *words) add(phrase string) bool {
	parts, characters, at := tokens(phrase), 0, 0
	for i, part := range parts {
		characters += utf8.RuneCountInString(part.text)
		to := step{at, part.gap && i > 0, part.text}
		next, known := w.next[to]
		if !known {
			next = len(w.ends)
			w.next[to], w.ends = next, append(w.ends, false)
		}
		at = next
	}
	w.ends[at] = characters >= 2
	return characters >= 2 && len(parts) <= maxPhraseParts
}

// each calls found with the first and the last token of the longest phrase at
// every place, from left to right, until it returns false.
func (w *words) each(all []token, spend *work, found func(first, last int) bool) error {
	for i := 0; i < len(all); i++ {
		at, last := 0, -1
		for j := i; j < len(all); j++ {
			if !spend.spend(10 + int64(len(all[j].text))/8) {
				return spend.err
			}
			next, known := w.next[step{at, all[j].gap && j > i, all[j].text}]
			if !known {
				break
			}
			if at = next; w.ends[at] {
				last = j
			}
		}
		if last < 0 {
			continue
		}
		if !found(i, last) {
			return nil
		}
		i = last
	}
	return nil
}
