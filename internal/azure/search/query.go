package search

import (
	"cmp"
	"math"
	"regexp"
	regex "regexp/syntax"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The bounds of a search text are those that Azure documents.
const (
	maxSearchText = 100000 // characters
	maxTerms      = 3000
	maxPattern    = 1000 // characters of a prefix, wildcard or regular expression
	maxStates     = 10000
	maxExpression = 1 << 20
	itemGap       = 100 // positions between two items of a collection
)

// query is what one request asks of an index.
type query struct {
	x        *index
	synonyms map[string][]rule
	weights  map[string]float64
	fullText bool // the filter can have full-text functions
	thesauri map[thesaurusKey]*thesaurus
	leaves   []*leaf
	terms    int
}

// node is a part of a parsed search text: a leaf, every document, or a group.
type node struct {
	leaf              *leaf
	every             bool
	must, should, not []*node
	boost             float64
}

// leaf is a word, a phrase or a pattern. id is its place in the query.
type leaf struct {
	id     int
	fields []*fieldLeaf
	// pattern is set for a prefix, wildcard, regular expression or fuzzy term.
	// Its matches all have the score 1, as in Azure.
	pattern func(*budget, string) bool
}

// fieldLeaf is a leaf for one field, after the analyzer of the field: the
// alternatives are the text itself and its synonyms.
type fieldLeaf struct {
	leaf         *leaf
	field        *field
	weight       float64
	alternatives []*terms
}

// terms are the terms of a text. In a phrase they are next to each other, or
// nearly, by slop. Otherwise one of them is enough, or all are needed.
type terms struct {
	slots  []slot
	phrase bool
	slop   int
	all    bool
}

// slot is a place in a text. Terms at the same place are alternatives.
type slot struct {
	offset int
	terms  []string
	docs   int // the documents that have one of the terms in the field
}

// newLeaf adds a leaf for a word or a phrase, or returns nil if no field has a
// term for it.
func (q *query) newLeaf(b *budget, text string, fields []*field, phrase bool, slop int, all bool) (*node, error) {
	l := &leaf{id: len(q.leaves)}
	most := 1
	for _, f := range fields {
		first := slots(f.search.tokens(b, text))
		if len(first) == 0 {
			continue
		}
		if len(f.SynonymMaps) > 0 && q.synonyms[f.SynonymMaps[0]] == nil {
			return nil, missing("synonym map", f.SynonymMaps[0])
		}
		fl := &fieldLeaf{leaf: l, field: f, weight: q.weight(f)}
		others, replaced := q.expand(b, f, first)
		if !replaced {
			others = append([][]slot{first}, others...)
		}
		for _, words := range others {
			most = max(most, len(words))
			b.keep(128 * len(words))
			b.slots(words)
			// A synonym of several words is a phrase.
			fl.alternatives = append(fl.alternatives, &terms{slots: words, phrase: phrase || &words[0] != &first[0], slop: slop, all: all})
		}
		l.fields = append(l.fields, fl)
	}
	if len(l.fields) == 0 {
		return nil, nil
	}
	return q.addLeaf(l, most)
}

func (q *query) addLeaf(l *leaf, terms int) (*node, error) {
	if q.terms += terms; q.terms > maxTerms {
		return nil, bad("The search text has too many clauses. The maximum is %d.", maxTerms)
	}
	q.leaves = append(q.leaves, l)
	return &node{leaf: l, boost: 1}, nil
}

func (q *query) newPattern(b *budget, fields []*field, pattern func(*budget, string) bool) (*node, error) {
	b.keep(64 * len(fields))
	l := &leaf{id: len(q.leaves), pattern: pattern}
	for _, f := range fields {
		l.fields = append(l.fields, &fieldLeaf{leaf: l, field: f, weight: 1})
	}
	return q.addLeaf(l, 1)
}

func (q *query) weight(f *field) float64 {
	if w, ok := q.weights[f.path]; ok {
		return w
	}
	return 1
}

func slots(tokens []token) []slot {
	var out []slot
	for i, t := range tokens {
		if i > 0 && t.position == tokens[i-1].position {
			last := &out[len(out)-1]
			last.terms = append(last.terms, t.text)
			continue
		}
		out = append(out, slot{offset: t.position - tokens[0].position, terms: []string{t.text}})
	}
	return out
}

// fieldList reads a list of searchable fields. An empty one means all.
func (q *query) fieldList(what, text string) ([]*field, error) {
	paths, err := list(what, text)
	if err != nil || len(paths) == 0 {
		return q.x.searchable, err
	}
	var out []*field
	for _, path := range paths {
		f := q.x.paths[path]
		if f == nil || f.Searchable == nil || !*f.Searchable {
			return nil, bad("%s: the index has no searchable field %.128q.", what, path)
		}
		out = append(out, f)
	}
	return out, nil
}

// list reads names that commas separate, each of them once.
func list(what, text string) ([]string, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	if strings.Count(text, ",") >= maxFields {
		return nil, bad("%s has at most %d names.", what, maxFields)
	}
	var out []string
	seen := map[string]bool{}
	for name := range strings.SplitSeq(text, ",") {
		if name = strings.TrimSpace(name); !seen[name] {
			out = append(out, name)
		}
		seen[name] = true
	}
	return out, nil
}

// syntax reads a search text.
type syntax struct {
	*query
	b     *budget
	text  string
	at    int
	depth int
	all   bool // searchMode=all
}

// search parses a search text, in the simple or the full Lucene syntax, that
// is for the listed fields.
func (q *query) search(b *budget, text, fields string, full, all bool) (*node, error) {
	if utf8.RuneCountInString(text) > maxSearchText || !utf8.ValidString(text) {
		return nil, bad("The search text has at most %d characters.", maxSearchText)
	}
	scope, err := q.fieldList("searchFields", fields)
	if err != nil {
		return nil, err
	}
	if trimmed := strings.TrimSpace(text); trimmed == "" || trimmed == "*" {
		return &node{every: true, boost: 1}, nil
	}
	s := &syntax{query: q, b: b, text: text, all: all}
	parse := s.simple
	if full {
		parse = s.full
	}
	n, err := parse(scope)
	if err == nil && n == nil {
		n = &node{boost: 1} // no term is left: it matches nothing
	}
	return n, err
}

func (s *syntax) wrong(format string, args ...any) error {
	return bad("Failed to parse the search text at position %d: "+format, append([]any{s.at}, args...)...)
}

// nested parses a group whose opening parenthesis was read.
func (s *syntax) nested(parse func([]*field) (*node, error), fields []*field) (*node, error) {
	if s.depth++; s.depth > maxDepth {
		return nil, s.wrong("parentheses are nested too deep.")
	}
	n, err := parse(fields)
	s.depth--
	return n, err
}

func (s *syntax) peek() byte {
	if s.at < len(s.text) {
		return s.text[s.at]
	}
	return 0
}

func space(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// until reads up to the character end, which a backslash can escape, and
// returns the text with or without its escapes. It reads nothing if there is
// no end.
func (s *syntax) until(end byte, unescape bool) (string, bool) {
	var out strings.Builder
	for i := s.at; i < len(s.text); i++ {
		s.b.work(1)
		c := s.text[i]
		if c == end {
			s.at = i + 1
			return out.String(), true
		}
		if c == '\\' && i+1 < len(s.text) {
			if i++; !unescape && s.text[i] != end {
				out.WriteByte(c)
			}
			c = s.text[i]
		}
		out.WriteByte(c)
	}
	return "", false
}

// simple parses the simple syntax. It takes every text: an operator that has
// nothing to work on is ignored. "+" and "|" have the same precedence and are
// applied from left to right, as in the SimpleQueryParser of Apache Lucene.
func (s *syntax) simple(fields []*field) (*node, error) {
	var top *node
	operator, last, negated, unclosed := byte(0), byte(0), false, false
	for s.at < len(s.text) {
		s.b.work(1)
		c := s.peek()
		s.at++
		var n *node
		var err error
		switch {
		case c == ')' && s.depth > 0:
			return top, nil
		case c == '-':
			negated = !negated
			continue
		case space(c) || c == ')':
		case c == '+' || c == '|':
			if operator == 0 && top != nil {
				operator = c
			}
		case c == '(':
			n, err = s.nested(s.simple, fields)
		case c == '"' && !unclosed:
			phrase, closed := s.until('"', true)
			// Without an end, this quotation mark and all after it are ignored.
			if unclosed = !closed; closed {
				n, err = s.newLeaf(s.b, phrase, fields, true, 0, s.all)
			}
		case c == '"':
		default:
			s.at--
			n, err = s.word(fields)
		}
		if err != nil {
			return nil, err
		}
		if n != nil {
			if negated {
				n = &node{not: []*node{n}, should: []*node{{every: true, boost: 1}}, boost: 1}
			}
			if operator == 0 {
				operator = map[bool]byte{true: '+', false: '|'}[s.all]
			}
			switch {
			case top == nil:
				top = n
			case operator == last && operator == '+':
				top.must = append(top.must, n)
			case operator == last:
				top.should = append(top.should, n)
			case operator == '+':
				top, last = &node{must: []*node{top, n}, boost: 1}, operator
			default:
				top, last = &node{should: []*node{top, n}, boost: 1}, operator
			}
			operator = 0
		}
		negated = false
	}
	return top, nil
}

// word parses a word of the simple syntax, which can be a prefix.
func (s *syntax) word(fields []*field) (*node, error) {
	var word strings.Builder
	prefix := false
	for ; s.at < len(s.text); s.at++ {
		s.b.work(1)
		c := s.text[s.at]
		if space(c) || strings.IndexByte("\"+|()", c) >= 0 {
			break
		}
		if prefix = c == '*'; c == '\\' && s.at+1 < len(s.text) {
			s.at++
			c = s.text[s.at]
		}
		word.WriteByte(c)
	}
	text := word.String()
	switch {
	case text == "*" && prefix:
		return &node{every: true, boost: 1}, nil
	case prefix:
		return s.wildcard(fields, text, func(at int) bool { return at == len(text)-1 })
	}
	return s.newLeaf(s.b, text, fields, false, 0, s.all)
}

// wildcard adds a pattern with "*" and "?", which are wildcards where special
// says so. The text is compared with the terms of the index as it is.
func (s *syntax) wildcard(fields []*field, text string, special func(at int) bool) (*node, error) {
	if utf8.RuneCountInString(text) > maxPattern {
		return nil, s.wrong("a term with a wildcard has at most %d characters.", maxPattern)
	}
	// The runes -1 and -2 stand for "*" and "?".
	var pattern []rune
	first := len(text)
	for i, r := range text {
		if (r == '*' || r == '?') && special(i) {
			first = min(first, i)
			r = map[rune]rune{'*': -1, '?': -2}[r]
		}
		pattern = append(pattern, r)
	}
	if first == len(text)-1 && text[first] == '*' {
		text = text[:first]
		return s.newPattern(s.b, fields, func(b *budget, term string) bool { b.work(len(text)); return strings.HasPrefix(term, text) })
	}
	return s.newPattern(s.b, fields, func(b *budget, term string) bool { return like(b, []rune(term), pattern) })
}

func like(b *budget, term, pattern []rune) bool {
	b.work(len(term))
	at, p, star, resume := 0, 0, -1, 0
	for at < len(term) {
		b.work(1)
		switch {
		case p < len(pattern) && (pattern[p] == -2 || pattern[p] == term[at]):
			at, p = at+1, p+1
		case p < len(pattern) && pattern[p] == -1:
			star, resume = p, at
			p++
		case star >= 0:
			resume++
			at, p = resume, star+1
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == -1 {
		p++
	}
	return p == len(pattern)
}

var (
	fieldPrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(/[A-Za-z][A-Za-z0-9_]*)*:`)
	boostForm   = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,9})?`)
	tildeForm   = regexp.MustCompile(`^[0-9]{0,9}(\.[0-9]+)?`)
	// luceneOnly finds what means something else in a regular expression of
	// Apache Lucene than in one of Go.
	luceneOnly = regexp.MustCompile(`^(?:[^\\~&@#<>"^$\[]|\\[^A-Za-z0-9]|\[\^?(?:[^\\\[\]&]|\\[^A-Za-z0-9])+\])*$`)
)

// full parses the full Lucene syntax: a group up to its end. AND, OR and NOT
// work as in the classic query parser of Apache Lucene, where they mark the
// clauses on both sides as needed or not.
func (s *syntax) full(fields []*field) (*node, error) {
	type clause struct {
		n     *node
		occur byte // '+', '-' or 0
	}
	var clauses []clause
	read := 0
	for ; ; read++ {
		for space(s.peek()) {
			s.at++
		}
		and := s.operator("AND", "&&")
		if !and && s.operator("OR", "||") {
			if s.all && len(clauses) > 0 && clauses[len(clauses)-1].occur == '+' {
				clauses[len(clauses)-1].occur = 0
			}
			if read == 0 {
				return nil, s.wrong("OR needs a term before it.")
			}
			n, occur, err := s.clause(fields)
			if err != nil {
				return nil, err
			}
			if n != nil {
				clauses = append(clauses, clause{n, occur})
			}
			continue
		}
		if and {
			if read == 0 {
				return nil, s.wrong("AND needs a term before it.")
			}
			if len(clauses) > 0 && clauses[len(clauses)-1].occur == 0 {
				clauses[len(clauses)-1].occur = '+'
			}
		} else if s.at >= len(s.text) || s.peek() == ')' {
			break
		}
		n, occur, err := s.clause(fields)
		if err != nil {
			return nil, err
		}
		if occur == 0 && (and || s.all) {
			occur = '+'
		}
		if n != nil {
			clauses = append(clauses, clause{n, occur})
		}
	}
	if s.peek() == ')' && s.depth == 0 {
		return nil, s.wrong("a parenthesis is closed that was not opened.")
	}
	if len(clauses) == 0 {
		if read == 0 {
			return nil, s.wrong("a term is missing.")
		}
		return nil, nil
	}
	if len(clauses) == 1 && clauses[0].occur != '-' {
		return clauses[0].n, nil
	}
	out, positive := &node{boost: 1}, false
	for _, c := range clauses {
		switch c.occur {
		case '-':
			out.not = append(out.not, c.n)
		case '+':
			out.must = append(out.must, c.n)
		default:
			out.should = append(out.should, c.n)
		}
		positive = positive || c.occur != '-' && !c.n.every
	}
	if len(out.not) > 0 && !positive {
		return nil, s.wrong("a negation needs a term beside it that a document must have.")
	}
	return out, nil
}

// operator reads a word that is an operator.
func (s *syntax) operator(word, sign string) bool {
	rest := s.text[s.at:]
	if strings.HasPrefix(rest, sign) {
		s.at += len(sign)
		return true
	}
	if after, ok := strings.CutPrefix(rest, word); ok && (after == "" || space(after[0]) || strings.IndexByte("(\"", after[0]) >= 0) {
		s.at += len(word)
		return true
	}
	return false
}

// clause parses one clause with its sign, field and boost.
func (s *syntax) clause(fields []*field) (*node, byte, error) {
	occur := byte(0)
	for space(s.peek()) {
		s.at++
	}
	if c := s.peek(); s.operator("NOT", "!") {
		occur = '-'
	} else if c == '+' || c == '-' {
		occur = c
		s.at++
	}
	for space(s.peek()) {
		s.at++
	}
	if name := fieldPrefix.FindString(s.text[s.at:min(len(s.text), s.at+2048)]); name != "" {
		f := s.x.paths[strings.TrimSuffix(name, ":")]
		if f == nil || f.Searchable == nil || !*f.Searchable {
			return nil, 0, s.wrong("the index has no searchable field %.128q.", strings.TrimSuffix(name, ":"))
		}
		fields = []*field{f}
		s.at += len(name)
	}
	n, err := s.term(fields)
	if err == nil && s.peek() == '^' {
		s.at++
		number := boostForm.FindString(s.text[s.at:min(len(s.text), s.at+20)])
		boost, _ := strconv.ParseFloat(number, 64)
		if boost <= 0 {
			return nil, 0, s.wrong("a boost is a positive number.")
		}
		if s.at += len(number); n != nil {
			n.boost = min(n.boost*boost, 1e300)
		}
	}
	if c := s.peek(); err == nil && c != 0 && c != ')' && !space(c) {
		err = s.wrong("there is no space after a term. The characters + - & | ! ( ) { } [ ] ^ \" ~ * ? : \\ / need a backslash before them.")
	}
	return n, occur, err
}

func (s *syntax) term(fields []*field) (*node, error) {
	s.b.work(8)
	c := s.peek()
	switch {
	case c == '(':
		s.at++
		n, err := s.nested(s.full, fields)
		if err == nil && s.peek() != ')' {
			err = s.wrong("a parenthesis is not closed.")
		}
		if err != nil {
			return nil, err
		}
		s.at++
		return n, nil
	case c == '"':
		s.at++
		phrase, closed := s.until('"', true)
		if !closed {
			return nil, s.wrong("a quotation mark is not closed.")
		}
		slop, given, err := s.tilde()
		if err != nil {
			return nil, err
		}
		if slop > 1000 || given && slop < 0 {
			return nil, s.wrong("the number after a phrase is a whole number up to 1000.")
		}
		return s.newLeaf(s.b, phrase, fields, true, max(slop, 0), s.all)
	case c == '/':
		s.at++
		pattern, closed := s.until('/', false)
		if !closed {
			return nil, s.wrong("a regular expression is not closed.")
		}
		return s.regular(fields, pattern)
	case c == '[' || c == '{':
		return nil, s.wrong("ranges are not a part of the syntax. Use a filter.")
	}
	var word strings.Builder
	escaped := map[int]bool{}
	wild := false
	for ; s.at < len(s.text); s.at++ {
		s.b.work(1)
		c := s.text[s.at]
		if space(c) || strings.IndexByte("!(){}[]^\"~:/", c) >= 0 || word.Len() == 0 && (c == '+' || c == '-') {
			break
		}
		if c == '\\' {
			if s.at++; s.at == len(s.text) {
				return nil, s.wrong("a backslash is the last character.")
			}
			c = s.text[s.at]
			if escaped[word.Len()] = c == '*' || c == '?'; !escaped[word.Len()] {
				delete(escaped, word.Len())
			}
		} else if c == '*' || c == '?' {
			if word.Len() == 0 && (c == '?' || s.at+1 < len(s.text) && !space(s.text[s.at+1]) && s.text[s.at+1] != ')') {
				return nil, s.wrong("a wildcard cannot be the first character of a term. Use a regular expression.")
			}
			wild = true
		}
		word.WriteByte(c)
	}
	text := word.String()
	switch {
	case text == "":
		return nil, s.wrong("a term is missing.")
	case wild && text == "*":
		return &node{every: true, boost: 1}, nil
	case wild:
		return s.wildcard(fields, text, func(at int) bool { return !escaped[at] })
	}
	distance, given, err := s.tilde()
	if err != nil || !given {
		if err != nil {
			return nil, err
		}
		return s.newLeaf(s.b, text, fields, false, 0, s.all)
	}
	if distance < 0 {
		distance = 2
	}
	if distance > 2 || utf8.RuneCountInString(text) > maxPattern {
		return nil, s.wrong("the distance of a fuzzy term is 0, 1 or 2, and the term has at most %d characters.", maxPattern)
	}
	// As in Azure, lower case is all that is done to a fuzzy term. The other
	// patterns are compared as they are.
	return s.newPattern(s.b, fields, fuzzy(strings.ToLower(text), distance, false))
}

// tilde reads "~" and a number, which is -1 if it is not there.
func (s *syntax) tilde() (number int, given bool, err error) {
	if s.peek() != '~' {
		return 0, false, nil
	}
	s.at++
	text := tildeForm.FindString(s.text[s.at:min(len(s.text), s.at+20)])
	if s.at += len(text); text == "" {
		return -1, true, nil
	}
	if number, err = strconv.Atoi(text); err != nil {
		return 0, true, s.wrong("the number after ~ is a whole number.")
	}
	return number, true, nil
}

// regular adds a regular expression, which has to match a whole term.
func (s *syntax) regular(fields []*field, pattern string) (*node, error) {
	if utf8.RuneCountInString(pattern) > maxPattern {
		return nil, s.wrong("a regular expression has at most %d characters.", maxPattern)
	}
	s.b.work(16 * len(pattern))
	if pattern == "" || !luceneOnly.MatchString(pattern) || strings.Contains(pattern, "(?") {
		return nil, s.wrong("the regular expression is empty, or uses one of ~ & @ # < > \" ^ $ or a class such as \\d, which the simulator does not have.")
	}
	tree, err := regex.Parse(pattern, regex.Perl)
	size := 0
	if err == nil {
		size = states(tree)
	}
	if err != nil || size > maxStates {
		return nil, s.wrong("the regular expression cannot be read, or repeats too much.")
	}
	s.b.keep(128 * size)
	r, err := regexp.Compile(`^(?s:` + pattern + `)$`)
	if err != nil {
		return nil, s.wrong("the regular expression cannot be read.")
	}
	return s.newPattern(s.b, fields, func(b *budget, term string) bool {
		b.work((len(term) + 1) * size)
		return r.MatchString(term)
	})
}

// states is about the size of a regular expression after its repetitions are
// written out. That is what it takes in memory, and for each character.
func states(r *regex.Regexp) int {
	n := 1 + len(r.Rune)
	for _, part := range r.Sub {
		n += states(part)
	}
	if r.Op == regex.OpRepeat {
		n *= max(r.Min, r.Max, 1)
	}
	return n
}

// fuzzy matches the terms that at most distance changes make equal to the
// word: a character that is added, left out or replaced, or two that are
// swapped. With prefix, the word is compared with the start of the term.
func fuzzy(word string, distance int, prefix bool) func(*budget, string) bool {
	want := []rune(word)
	return func(b *budget, term string) bool {
		have := []rune(term)
		b.work(len(term))
		if prefix {
			have = have[:min(len(have), len(want)+distance)]
		}
		if len(want) > len(have)+distance || !prefix && len(have) > len(want)+distance {
			return false
		}
		older, old, now := make([]int, len(want)+1), make([]int, len(want)+1), make([]int, len(want)+1)
		for i := range old {
			old[i] = i
		}
		best := old[len(want)]
		for i, r := range have {
			b.work(8 * len(want))
			now[0] = i + 1
			least := now[0]
			for j, w := range want {
				cost := 1
				if r == w {
					cost = 0
				}
				n := min(old[j]+cost, old[j+1]+1, now[j]+1)
				if i > 0 && j > 0 && r == want[j-1] && have[i-1] == w {
					n = min(n, older[j-1]+1)
				}
				now[j+1] = n
				least = min(least, n)
			}
			older, old, now = old, now, older
			if best = min(best, old[len(want)]); least > distance {
				break
			}
		}
		if prefix {
			return best <= distance
		}
		return old[len(want)] <= distance
	}
}

// hit says that a document has an alternative of a leaf, or for a word only
// one slot of it, in a field.
type hit struct {
	leaf   *fieldLeaf
	terms  *terms
	slot   *slot // nil for a phrase
	count  float64
	length int
}

var noTerms = &terms{} // of a pattern

// hits are the hits of one document, those of a leaf in a field together.
// scores is made from them, with one entry for each leaf: -1 is no match.
type hits struct {
	list   []hit
	scores []float64
}

// texts are the statistics of a field that BM25 needs.
type texts struct{ docs, length int }

// score sets the scores of the leaves by BM25: the formula of Okapi, with the
// logarithm of Apache Lucene that is never negative.
func (q *query) score(b *budget, list []hit, fields map[*field]*texts, h *hits) {
	h.list, h.scores = list, h.scores[:0]
	for range q.leaves {
		h.scores = append(h.scores, -1)
	}
	b.work(len(q.leaves) + 16*len(list))
	for i := 0; i < len(list); {
		first, best, sum := list[i], 0.0, 0.0
		field := fields[first.leaf.field]
		average := float64(field.length) / float64(field.docs)
		for of := first.terms; i < len(list) && list[i].leaf == first.leaf; i++ {
			if list[i].terms != of {
				of, sum = list[i].terms, 0
			}
			weight := 0.0
			for _, s := range of.slots {
				if list[i].slot == nil || list[i].slot.offset == s.offset {
					n := float64(s.docs)
					weight += math.Log(1 + (float64(field.docs)-n+0.5)/(n+0.5))
				}
			}
			b.work(len(of.slots))
			count := list[i].count
			sum += weight * count * (q.x.k1 + 1) / (count + q.x.k1*(1-q.x.b+q.x.b*float64(list[i].length)/average))
			best = max(best, sum)
		}
		id := first.leaf.leaf.id
		if first.leaf.leaf.pattern != nil {
			h.scores[id] = 1
			continue
		}
		h.scores[id] = max(h.scores[id], 0) + best*first.leaf.weight
	}
}

// match says whether a document matches, and with which score.
func (n *node) match(b *budget, h *hits) (bool, float64) {
	b.work(4)
	if n.every {
		return true, n.boost
	}
	if n.leaf != nil {
		score := h.scores[n.leaf.id]
		return score >= 0, min(max(score, 0)*n.boost, 1e300)
	}
	sum, some := 0.0, len(n.must) > 0
	for _, part := range n.not {
		if matched, _ := part.match(b, h); matched {
			return false, 0
		}
	}
	for _, part := range n.must {
		matched, score := part.match(b, h)
		if !matched {
			return false, 0
		}
		sum += score
	}
	for _, part := range n.should {
		if matched, score := part.match(b, h); matched {
			some, sum = true, sum+score
		}
	}
	return some, min(sum*n.boost, 1e300) // nested boosts cannot make it infinite
}

// strings visits the texts of a field in a document.
func (f *field) strings(x *index, document map[string]any, visit func(string)) {
	var walk func(at *field, v any, path string)
	walk = func(at *field, v any, path string) {
		switch v := v.(type) {
		case []any:
			for _, item := range v {
				walk(at, item, path)
			}
		case map[string]any:
			name, rest, _ := strings.Cut(path, "/")
			walk(at.inner[name], v[name], rest)
		case string:
			visit(v)
		}
	}
	walk(x.root, document, f.path)
}

// scanner finds the leaves of a query in the fields of one document after the
// other.
type scanner struct {
	*query
	b      *budget
	fields []*fieldScan
}

type fieldScan struct {
	field     *field
	leaves    []*fieldLeaf
	patterns  []*fieldLeaf     // are among the leaves
	positions map[string][]int // of each term that a leaf needs
	texts
}

func (q *query) scanner(b *budget) *scanner {
	s := &scanner{query: q, b: b}
	byField := map[*field]*fieldScan{}
	for _, l := range q.leaves {
		for _, fl := range l.fields {
			f := byField[fl.field]
			if f == nil {
				f = &fieldScan{field: fl.field, positions: map[string][]int{}}
				byField[fl.field] = f
				s.fields = append(s.fields, f)
			}
			if f.leaves = append(f.leaves, fl); l.pattern != nil {
				f.patterns = append(f.patterns, fl)
			}
			for _, t := range fl.alternatives {
				for _, slot := range t.slots {
					for _, term := range slot.terms {
						f.positions[term] = nil
					}
				}
			}
		}
	}
	return s
}

// scan returns the hits of a document and counts its terms.
func (s *scanner) scan(document map[string]any) []hit {
	var out []hit
	for _, f := range s.fields {
		s.b.work(len(f.positions))
		for term, at := range f.positions {
			f.positions[term] = at[:0]
		}
		found := map[*leaf]bool{}
		base, length := 0, 0
		f.field.strings(s.x, document, func(text string) {
			last := -1
			for _, t := range f.field.index.tokens(s.b, text) {
				if t.position != last {
					length++
				}
				last = t.position
				if at, wanted := f.positions[t.text]; wanted {
					f.positions[t.text] = append(at, base+t.position)
				}
				for _, l := range f.patterns {
					if s.b.work(4); !found[l.leaf] && l.leaf.pattern(s.b, t.text) {
						found[l.leaf] = true
					}
				}
			}
			base += last + 1 + itemGap
		})
		if length == 0 {
			continue
		}
		f.docs++
		f.length += length
		for _, l := range f.leaves {
			if found[l.leaf] {
				out = append(out, hit{leaf: l, terms: noTerms, count: 1, length: length})
			}
			for _, t := range l.alternatives {
				from := len(out)
				for i := range t.slots {
					if places := f.places(s.b, &t.slots[i]); len(places) > 0 {
						t.slots[i].docs++
						out = append(out, hit{l, t, &t.slots[i], float64(len(places)), length})
					}
				}
				if (t.phrase || t.all) && len(out)-from < len(t.slots) {
					out = out[:from]
				} else if t.phrase && len(t.slots) > 1 {
					count := 0.0
					f.phrase(s.b, t, func(distance int, _ []int) { count += 1 / float64(1+distance) })
					if out = out[:from]; count > 0 {
						out = append(out, hit{l, t, nil, count, length})
					}
				}
			}
		}
	}
	s.b.keep(64 * len(out))
	return slices.Clone(out)
}

// places are the positions of the terms of a slot, in order.
func (f *fieldScan) places(b *budget, s *slot) []int {
	if len(s.terms) == 1 {
		b.work(1)
		return f.positions[s.terms[0]]
	}
	var out []int
	for _, term := range s.terms {
		b.work(8 * len(f.positions[term]))
		out = append(out, f.positions[term]...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// phrase visits the places where all slots are, not more than slop out of
// their order. It is told how far, and the position for each slot.
func (f *fieldScan) phrase(b *budget, t *terms, visit func(distance int, at []int)) {
	all := make([][]int, len(t.slots))
	for i := range t.slots {
		if all[i] = f.places(b, &t.slots[i]); len(all[i]) == 0 {
			return
		}
	}
	at := make([]int, len(all))
	for {
		b.work(2 * len(all))
		first, least, most := 0, math.MaxInt, math.MinInt
		for i, places := range all {
			at[i] = places[0]
			start := places[0] - t.slots[i].offset
			if most = max(most, start); start < least {
				first, least = i, start
			}
		}
		if most-least <= t.slop && (t.slop == 0 || distinct(b, at)) {
			visit(most-least, at)
		}
		if all[first] = all[first][1:]; len(all[first]) == 0 {
			return
		}
	}
}

// distinct says that no position is there for two words of a phrase.
func distinct(b *budget, at []int) bool {
	b.work(8 * len(at))
	sorted := slices.Clone(at)
	slices.SortFunc(sorted, cmp.Compare[int])
	return len(slices.Compact(sorted)) == len(at)
}
