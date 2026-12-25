package search

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"
)

// suggestRequest is the body of a request for suggestions or for completed
// terms. orderby and select are for suggestions only, and autocompleteMode for
// completed terms only.
type suggestRequest struct {
	Search           string   `json:"search"`
	Suggester        string   `json:"suggesterName"`
	Mode             string   `json:"autocompleteMode"`
	Filter           string   `json:"filter"`
	Fuzzy            *bool    `json:"fuzzy"`
	HighlightPostTag *string  `json:"highlightPostTag"`
	HighlightPreTag  *string  `json:"highlightPreTag"`
	MinimumCoverage  *float64 `json:"minimumCoverage"`
	OrderBy          string   `json:"orderby"`
	SearchFields     string   `json:"searchFields"`
	Select           string   `json:"select"`
	Top              *int     `json:"top"`
}

func (r *suggestRequest) check() error {
	if n := utf8.RuneCountInString(r.Search); n < 1 || n > 100 || !utf8.ValidString(r.Search) {
		return bad("search must have 1 to 100 characters.")
	}
	if r.Top == nil {
		r.Top = new(int)
		*r.Top = 5
	}
	if *r.Top < 1 || *r.Top > 100 {
		return bad("$top must be between 1 and 100.")
	}
	return checkShared(r.MinimumCoverage, r.HighlightPreTag, r.HighlightPostTag)
}

// typed is what a user typed: whole words, and the start of the last one.
type typed struct {
	fields []*field
	words  []func(*budget, string) bool
	tokens []token
	test   func(*env) bool
}

// typed reads the parts that both kinds of requests have.
func (q *query) typed(b *budget, r *suggestRequest) (*typed, error) {
	at := slices.IndexFunc(q.x.Suggesters, func(s *suggester) bool { return s.Name == r.Suggester })
	if at < 0 {
		return nil, bad("The index has no suggester with the name in suggesterName.")
	}
	sources, paths := q.x.Suggesters[at].Fields, []string(nil)
	paths, err := list("searchFields", r.SearchFields)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		paths = sources
	}
	t := &typed{}
	for _, path := range paths {
		if !slices.Contains(sources, path) {
			return nil, bad("searchFields: %.128q is no source field of the suggester.", path)
		}
		t.fields = append(t.fields, q.x.paths[path])
	}
	if t.test, err = q.filter(b, r.Filter); err != nil {
		return nil, err
	}
	// Every source field has the default analyzer.
	t.tokens = t.fields[0].index.tokens(b, r.Search)
	for i, word := range t.tokens {
		start := i == len(t.tokens)-1
		switch {
		case r.Fuzzy != nil && *r.Fuzzy && utf8.RuneCountInString(word.text) > 2:
			t.words = append(t.words, fuzzy(word.text, 1, start))
		case start:
			t.words = append(t.words, func(b *budget, term string) bool { b.work(8); return strings.HasPrefix(term, word.text) })
		default:
			t.words = append(t.words, func(b *budget, term string) bool { b.work(8); return term == word.text })
		}
	}
	return t, nil
}

// each visits the documents that pass the filter.
func (t *typed) each(b *budget, x *index, documents []string, visit func(at int, e *env)) {
	if len(t.words) == 0 {
		return
	}
	for i, body := range documents {
		if e := (&env{b: b, document: x.decode(b, body)}); t.test == nil || t.test(e) {
			visit(i, e)
		}
	}
}

// suggest returns the documents with a source field that has all the words, as
// the items of a JSON list.
func (q *query) suggest(b *budget, r *suggestRequest, documents []string) ([]byte, error) {
	t, err := q.typed(b, r)
	if err != nil {
		return nil, err
	}
	keys, err := q.orders(b, r.OrderBy)
	if err != nil {
		return nil, err
	}
	shown := map[*field]bool{q.x.key: true}
	if strings.TrimSpace(r.Select) != "" {
		if shown, err = q.selection(r.Select); err != nil {
			return nil, err
		}
	}
	var matches []found
	texts := map[int]string{}
	t.each(b, q.x, documents, func(at int, e *env) {
		text, ok := "", false
		for _, f := range t.fields {
			f.strings(q.x, e.document, func(value string) {
				if !ok {
					text, ok = t.mark(b, f, value, r)
				}
			})
		}
		if !ok {
			return
		}
		m := found{at: at, score: 1}
		e.score = 1
		for _, key := range keys {
			m.keys = append(m.keys, key.value(e))
		}
		b.keep(128 + 32*len(keys) + len(text))
		matches, texts[at] = append(matches, m), text
	})
	sortFound(b, matches, keys)
	out := &bytes.Buffer{}
	for i, m := range matches[:min(*r.Top, len(matches))] {
		if i > 0 {
			out.WriteByte(',')
		}
		from := out.Len()
		text, _ := json.Marshal(texts[m.at])
		out.WriteString(`{"@search.text":`)
		out.Write(text)
		writeMembers(b, out, q.x.root, q.x.decode(b, documents[m.at]), shown, true, false)
		out.WriteByte('}')
		b.keep(out.Len() - from)
	}
	return out.Bytes(), nil
}

// mark says whether a text has all the words, and returns it with the tags
// around them. Of the last word, only what was typed is in the tags.
func (t *typed) mark(b *budget, f *field, text string, r *suggestRequest) (string, bool) {
	tokens := f.index.tokens(b, text)
	ends := map[int]int{} // of the marked parts, by their start
	for i, word := range t.words {
		some := false
		for _, have := range tokens {
			if !word(b, have.text) {
				continue
			}
			some = true
			end := have.end
			if i == len(t.words)-1 {
				if at := bounds(text[have.start:have.end]); utf8.RuneCountInString(t.tokens[i].text) < len(at) {
					end = have.start + at[utf8.RuneCountInString(t.tokens[i].text)]
				}
			}
			ends[have.start] = max(ends[have.start], end)
		}
		if !some {
			return "", false
		}
	}
	if r.HighlightPreTag == nil {
		return text, true
	}
	var out strings.Builder
	at := 0
	for _, have := range tokens {
		if end := ends[have.start]; end > 0 {
			b.work(len(*r.HighlightPreTag) + len(*r.HighlightPostTag) + end - at)
			out.WriteString(text[at:have.start] + *r.HighlightPreTag + text[have.start:end] + *r.HighlightPostTag)
			at = end
		}
	}
	return out.String() + text[at:], true
}

// complete returns the terms that begin with the last word, those of the most
// documents first.
func (q *query) complete(b *budget, r *suggestRequest, documents []string) ([]map[string]any, error) {
	if !slices.Contains([]string{"", "oneTerm", "twoTerms", "oneTermWithContext"}, r.Mode) {
		return nil, bad("autocompleteMode must be oneTerm, twoTerms or oneTermWithContext.")
	}
	t, err := q.typed(b, r)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	last := len(t.words) - 1
	context := r.Mode == "oneTermWithContext" && last > 0
	t.each(b, q.x, documents, func(_ int, e *env) {
		seen := map[string]bool{}
		for _, f := range t.fields {
			f.strings(q.x, e.document, func(text string) {
				tokens := f.index.tokens(b, text)
				for i, have := range tokens {
					if !t.words[last](b, have.text) {
						continue
					}
					term := have.text
					switch {
					case r.Mode == "twoTerms" && i+1 == len(tokens), context && (i == 0 || !t.words[last-1](b, tokens[i-1].text)):
						continue
					case r.Mode == "twoTerms":
						term += " " + tokens[i+1].text
					case context:
						term = tokens[i-1].text + " " + term
					}
					b.work(len(term))
					seen[term] = true
				}
			})
		}
		for term := range seen {
			if counts[term]++; counts[term] == 1 {
				b.keep(64 + len(term))
			}
		}
	})
	terms := make([]string, 0, len(counts))
	for term := range counts {
		terms = append(terms, term)
	}
	slices.SortFunc(terms, func(l, r string) int {
		b.work(min(len(l), len(r)))
		return cmp.Or(cmp.Compare(counts[r], counts[l]), cmp.Compare(l, r))
	})
	out := []map[string]any{}
	for _, term := range terms[:min(*r.Top, len(terms))] {
		// The text before the completed words stays as it was typed.
		first := last
		if context {
			first--
		}
		whole := term
		if r.HighlightPreTag != nil {
			whole = *r.HighlightPreTag + term + *r.HighlightPostTag
		}
		out = append(out, map[string]any{"text": term, "queryPlusText": r.Search[:t.tokens[first].start] + whole})
	}
	return out, nil
}
