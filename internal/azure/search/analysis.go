package search

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// token is one term of a text. start and end are bytes in the text; two terms
// at one position are alternatives.
type token struct {
	text       string
	start, end int
	position   int
	cjk        bool // Han, kana or Hangul, which the filter cjk_bigram pairs
}

// analyzer turns a text into terms.
type analyzer struct {
	split   func(*budget, string) []token
	filters []func(*budget, []token) []token
}

func (a *analyzer) tokens(b *budget, text string) []token {
	b.work(len(text))
	tokens := a.split(b, text)
	for _, filter := range a.filters {
		b.work(len(tokens))
		tokens = filter(b, tokens)
	}
	return tokens
}

// tokenFilters are the token filters that every index has. Azure has more. They
// are refused by their name: none is replaced by something similar.
var tokenFilters = map[string]func(*budget, []token) []token{
	"lowercase":    change(strings.ToLower),
	"uppercase":    change(strings.ToUpper),
	"cjk_width":    change(foldWidth),
	"reverse":      change(reverse),
	"cjk_bigram":   bigrams,
	"length":       length(0, 300),
	"stopwords":    without(englishStopwords, false),
	"nGram_v2":     grams(1, 2),
	"edgeNGram_v2": edges(1, 2, false),
}

var tokenizers = map[string]func(*budget, string) []token{
	"standard_v2": standard(255),
	"keyword_v2":  whole(256),
	"whitespace":  runs(func(r rune) bool { return !unicode.IsSpace(r) }),
	"letter":      runs(unicode.IsLetter),
	"lowercase":   lowerLetters,
	"nGram":       gramTokens(1, 2, false, nil),
	"edgeNGram":   gramTokens(1, 2, true, nil),
}

// analyzers are the analyzers that every index has. The analyzers for a
// language, such as ja.lucene, are not among them.
var analyzers = map[string]*analyzer{
	"standard.lucene": {split: standard(255), filters: []func(*budget, []token) []token{change(strings.ToLower)}},
	"keyword":         {split: whole(0)},
	"whitespace":      {split: tokenizers["whitespace"]},
	"simple":          {split: lowerLetters},
	"stop":            {split: lowerLetters, filters: []func(*budget, []token) []token{without(englishStopwords, false)}},
	"pattern": {split: runs(func(r rune) bool {
		return r == '_' || r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r))
	}), filters: []func(*budget, []token) []token{change(strings.ToLower)}},
}

// englishStopwords is the default list of Apache Lucene.
var englishStopwords = strings.Fields("a an and are as at be but by for if in into is it no not of on or such that the their then there these they this to was will with")

func change(f func(string) string) func(*budget, []token) []token {
	return func(b *budget, tokens []token) []token {
		for i := range tokens {
			b.work(len(tokens[i].text))
			tokens[i].text = f(tokens[i].text)
		}
		return tokens
	}
}

func reverse(s string) string {
	r := []rune(s)
	slices.Reverse(r)
	return string(r)
}

// keepOnly removes terms and leaves their positions empty.
func keepOnly(wanted func(string) bool) func(*budget, []token) []token {
	return func(b *budget, tokens []token) []token {
		return slices.DeleteFunc(tokens, func(t token) bool { b.work(len(t.text)); return !wanted(t.text) })
	}
}

func length(least, most int) func(*budget, []token) []token {
	return keepOnly(func(s string) bool { n := utf8.RuneCountInString(s); return n >= least && n <= most })
}

func without(words []string, anyCase bool) func(*budget, []token) []token {
	set := map[string]bool{}
	for _, word := range words {
		if anyCase {
			word = strings.ToLower(word)
		}
		set[word] = true
	}
	return keepOnly(func(s string) bool {
		if anyCase {
			s = strings.ToLower(s)
		}
		return !set[s]
	})
}

// whole makes one term of the text, or terms of at most most characters.
func whole(most int) func(*budget, string) []token {
	return func(b *budget, text string) []token {
		if text == "" {
			return nil
		}
		return cut(b, nil, text, 0, len(text), false, most)
	}
}

// cut appends the term text[start:end] in pieces of at most most characters.
func cut(b *budget, out []token, text string, start, end int, cjk bool, most int) []token {
	position := 0
	if len(out) > 0 {
		position = out[len(out)-1].position + 1
	}
	if most == 0 || end-start <= most {
		return append(out, token{text[start:end], start, end, position, cjk})
	}
	count, from := 0, start
	for i := range text[start:end] {
		if count == most {
			out = append(out, token{text[from : start+i], from, start + i, position, cjk})
			b.work(most)
			count, from, position = 0, start+i, position+1
		}
		count++
	}
	return append(out, token{text[from:end], from, end, position, cjk})
}

// runs makes a term of each longest run of the wanted characters.
func runs(wanted func(rune) bool) func(*budget, string) []token {
	return func(b *budget, text string) []token {
		var out []token
		start := -1
		for i, r := range text {
			switch in := wanted(r); {
			case in && start < 0:
				start = i
			case !in && start >= 0:
				out, start = cut(b, out, text, start, i, false, 255), -1
			}
		}
		if start >= 0 {
			out = cut(b, out, text, start, len(text), false, 255)
		}
		return out
	}
}

func lowerLetters(b *budget, text string) []token {
	return change(strings.ToLower)(b, runs(unicode.IsLetter)(b, text))
}

// edges makes the n-grams from one end of each term, all at its position.
func edges(least, most int, back bool) func(*budget, []token) []token {
	return func(b *budget, tokens []token) []token {
		var out []token
		for _, t := range tokens {
			at := bounds(t.text)
			for n := least; n <= most && n < len(at); n++ {
				piece := t
				if piece.text = t.text[:at[n]]; back {
					piece.text = t.text[at[len(at)-1-n]:]
				}
				b.terms(len(out))
				out = append(out, piece)
			}
		}
		return out
	}
}

func grams(least, most int) func(*budget, []token) []token {
	return func(b *budget, tokens []token) []token {
		var out []token
		for _, t := range tokens {
			at := bounds(t.text)
			for from := range at {
				for n := least; n <= most && from+n < len(at); n++ {
					piece := t
					piece.text = t.text[at[from]:at[from+n]]
					b.terms(len(out))
					out = append(out, piece)
				}
			}
		}
		return out
	}
}

// bounds are the bytes where the characters of s start, and its end.
func bounds(s string) []int {
	at := make([]int, 0, len(s)+1)
	for i := range s {
		at = append(at, i)
	}
	return append(at, len(s))
}

// gramTokens makes n-grams of the runs of the wanted characters. Each of them
// has a position of its own.
func gramTokens(least, most int, edge bool, wanted func(rune) bool) func(*budget, string) []token {
	if wanted == nil {
		wanted = func(rune) bool { return true }
	}
	return func(b *budget, text string) []token {
		var out []token
		add := func(start, end int) {
			at := bounds(text[start:end])
			b.work(end - start)
			for from := range at {
				for n := least; n <= most && from+n < len(at); n++ {
					b.terms(len(out))
					out = append(out, token{text: text[start+at[from] : start+at[from+n]], start: start + at[from], end: start + at[from+n], position: len(out)})
				}
				if edge {
					break
				}
			}
		}
		start := -1
		for i, r := range text {
			switch in := wanted(r); {
			case in && start < 0:
				start = i
			case !in && start >= 0:
				add(start, i)
				start = -1
			}
		}
		if start >= 0 {
			add(start, len(text))
		}
		return out
	}
}

// The classes of characters for the standard tokenizer. They follow the word
// boundaries of Unicode Standard Annex 29, with the choices of Apache Lucene:
// a Han or Hiragana character is a term of its own, and so is a run of a script
// that is written without spaces, such as Thai.
const (
	other = iota
	letter
	hangul
	digit
	katakana
	ideograph
	complexScript
	connector
	extend
	midLetter
	midNumber
	midBoth
)

var spaceless = []*unicode.RangeTable{unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar}

func classOf(r rune) int {
	switch r {
	case '\'', '.', '\u2018', '\u2019', '\u2024', '\ufe52', '\uff07', '\uff0e':
		return midBoth
	case ':', '\u00b7', '\u0387', '\u055f', '\u05f4', '\u2027', '\ufe13', '\ufe55', '\uff1a':
		return midLetter
	case ',', ';', '\u037e', '\u0589', '\u060c', '\u060d', '\u066c', '\u07f8', '\u2044', '\ufe10', '\ufe14', '\ufe50', '\ufe54', '\uff0c', '\uff1b':
		return midNumber
	case '\u30fc', '\uff70', '\u309b', '\u309c', '\u30a0', '\u3031', '\u3032', '\u3033', '\u3034', '\u3035':
		return katakana
	case '\uff9e', '\uff9f':
		return extend
	}
	switch {
	case r < utf8.RuneSelf && (unicode.IsLetter(r)):
		return letter
	case unicode.Is(unicode.Nd, r):
		return digit
	case unicode.Is(unicode.Pc, r):
		return connector
	case r < utf8.RuneSelf:
		return other
	case unicode.IsOneOf(spaceless, r):
		return complexScript
	case unicode.Is(unicode.M, r) || unicode.Is(unicode.Cf, r):
		return extend
	case unicode.Is(unicode.Katakana, r):
		return katakana
	case unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r):
		return ideograph
	case unicode.Is(unicode.Hangul, r):
		return hangul
	case unicode.IsLetter(r) || unicode.Is(unicode.Nl, r):
		return letter
	}
	return other
}

func standard(most int) func(*budget, string) []token {
	return func(b *budget, text string) []token {
		var out []token
		// read returns the class of the character at i and the end of it and of
		// the marks that belong to it.
		read := func(i int) (int, int) {
			if i >= len(text) {
				return other, i
			}
			r, size := utf8.DecodeRuneInString(text[i:])
			class := classOf(r)
			for i += size; i < len(text); i += size {
				if r, size = utf8.DecodeRuneInString(text[i:]); classOf(r) != extend {
					break
				}
			}
			return class, i
		}
		for start := 0; start < len(text); {
			class, end := read(start)
			b.work(end - start)
			term, cjk := class, false
			switch class {
			case letter, hangul, digit, katakana, connector, complexScript:
				cjk = class == katakana || class == hangul
				for last := class; ; {
					next, after := read(end)
					if beyond, further := read(after); last != connector && (next == midBoth || next == midLetter && last != digit || next == midNumber && last == digit) &&
						((last == digit) == (beyond == digit)) && (last == digit || alphabetic(last) && alphabetic(beyond)) {
						next, after = beyond, further
					} else if !joined(last, next) {
						break
					}
					if term == connector {
						term = next
					}
					cjk = cjk && next == class
					last, end = next, after
					b.work(1)
				}
			case ideograph:
				cjk = true
			}
			if term != other && term != connector && term < extend {
				out = cut(b, out, text, start, end, cjk, most)
			}
			start = end
		}
		return out
	}
}

func alphabetic(class int) bool { return class == letter || class == hangul }

func joined(last, next int) bool {
	word := func(class int) bool { return alphabetic(class) || class == digit }
	return word(last) && word(next) || last == next && (last == katakana || last == complexScript || last == connector) ||
		last == connector && (word(next) || next == katakana) || next == connector && (word(last) || last == katakana)
}

// bigrams makes pairs of the characters of adjacent Han, kana and Hangul terms.
// A character without a neighbour stays alone, and other terms are not changed.
func bigrams(b *budget, tokens []token) []token {
	var out []token
	position := 0
	emit := func(t token, text string, start, end int) {
		b.work(8)
		out = append(out, token{text, start, end, position, t.cjk})
		position++
	}
	for i := 0; i < len(tokens); {
		if !tokens[i].cjk {
			emit(tokens[i], tokens[i].text, tokens[i].start, tokens[i].end)
			i++
			continue
		}
		type char struct {
			text       string
			start, end int
		}
		var chars []char
		first := i
		for ; i < len(tokens) && tokens[i].cjk && (i == first || tokens[i].start == tokens[i-1].end); i++ {
			// A term that cjk_width made shorter has no place for each of its
			// characters: they all have the place of the term.
			t := tokens[i]
			at := bounds(t.text)
			for n := range len(at) - 1 {
				c := char{t.text[at[n]:at[n+1]], t.start, t.end}
				if len(t.text) == t.end-t.start {
					c.start, c.end = t.start+at[n], t.start+at[n+1]
				}
				chars = append(chars, c)
			}
		}
		if len(chars) == 1 {
			emit(tokens[first], chars[0].text, chars[0].start, chars[0].end)
		}
		for n := range max(len(chars)-1, 0) {
			emit(tokens[first], chars[n].text+chars[n+1].text, chars[n].start, chars[n+1].end)
		}
	}
	return out
}

// halfwidth are the characters U+FF65 to U+FF9F in their usual width.
var halfwidth = []rune("・ヲァィゥェォャュョッーアイウエオカキクケコサシスセソタチツテトナニヌネノハヒフヘホマミムメモヤユヨラリルレロワン゙゚")

// foldWidth writes full-width Latin characters and half-width Katakana in their
// usual width, as the token filter cjk_width does.
func foldWidth(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return r >= '\uff01' && r <= '\uff9f' }) {
		return s
	}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		last := rune(0)
		if len(out) > 0 {
			last = out[len(out)-1]
		}
		switch {
		case r >= '\uff01' && r <= '\uff5e':
			r -= 0xfee0
		case r == '\uff9e' && last == 'ウ':
			out, r = out[:len(out)-1], 'ヴ'
		case r == '\uff9e' && strings.ContainsRune("カキクケコサシスセソタチツテトハヒフヘホ", last), r == '\uff9f' && strings.ContainsRune("ハヒフヘホ", last):
			out, r = out[:len(out)-1], last+1+(r-'\uff9e')
		case r >= '\uff65' && r <= '\uff9f':
			r = halfwidth[r-'\uff65']
		}
		out = append(out, r)
	}
	return string(out)
}
