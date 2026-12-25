package search

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/internal/dataplane"
)

// The bounds of a synonym map are those of Azure for its smallest services.
const (
	maxRules    = 5000
	maxSynonyms = 20 // in one rule
)

var synonymName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,126}[a-z0-9])?$`)

// synonymMap is a synonym map as clients write and read it.
type synonymMap struct {
	Context       any    `json:"@odata.context,omitempty"`
	ETag          string `json:"@odata.etag,omitempty"`
	Name          string `json:"name"`
	Format        string `json:"format"`
	Synonyms      string `json:"synonyms"`
	EncryptionKey any    `json:"encryptionKey,omitempty"`
}

// rule is a line of a synonym map. Without to, all words mean the same.
type rule struct{ from, to []string }

func readSynonyms(data []byte) (*synonymMap, error) {
	m := &synonymMap{}
	if dataplane.Object(data, m) != nil {
		return nil, bad("The synonym map must be one JSON object with name, format and synonyms.")
	}
	if err := refused("The synonym map", map[string]any{"encryptionKey": m.EncryptionKey}); err != nil {
		return nil, err
	}
	if m.Context, m.ETag, m.EncryptionKey = nil, "", nil; !synonymName.MatchString(m.Name) || m.Format != "solr" {
		return nil, bad("A synonym map has the format solr and a name with 1 to 128 lowercase letters, digits and dashes, and no dash at an end.")
	}
	_, err := m.rules()
	return m, err
}

// rules reads the format of Apache Solr: "a, b" or "a, b => c, d". A backslash
// takes the meaning from the next character, and "#" starts a comment.
func (m *synonymMap) rules() ([]rule, error) {
	out := []rule{} // not nil: a map without rules exists
	number := 0
	for line := range strings.SplitSeq(m.Synonyms, "\n") {
		number++
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		left, right, explicit := strings.Cut(line, "=>")
		r := rule{from: words(left)}
		if explicit {
			r.to = words(right)
		}
		most := maxSynonyms
		switch {
		case len(out) == maxRules:
			return nil, bad("A synonym map has at most %d rules.", maxRules)
		case strings.Contains(right, "=>") || slices.Contains(r.from, "") || slices.Contains(r.to, "") || !explicit && len(r.from) < 2 || !utf8.ValidString(line):
			return nil, bad("Line %d of the synonym map is no rule. It has the form \"a, b\" or \"a, b => c\".", number)
		case len(r.from) > most || len(r.to) > most:
			return nil, bad("Line %d of the synonym map has more than %d words or phrases on one side.", number, most)
		}
		out = append(out, r)
	}
	return out, nil
}

// words splits at the commas that no backslash escapes. More words than a rule
// can have are not split.
func words(text string) []string {
	var out []string
	var word strings.Builder
	for i := 0; i < len(text); i++ {
		switch {
		case text[i] == '\\' && i+1 < len(text):
			i++
		case text[i] == ',' && len(out) <= maxSynonyms:
			out = append(out, strings.TrimSpace(word.String()))
			word.Reset()
			continue
		}
		word.WriteByte(text[i])
	}
	return append(out, strings.TrimSpace(word.String()))
}

// thesaurus is a synonym map after the analyzer of a field was applied to it.
type thesaurus struct {
	from, to [][][]slot       // the words of each rule
	rules    map[string][]int // the rules that have a word on their left side
}

type thesaurusKey struct {
	name string
	with *analyzer
}

// expand looks a word or phrase of a query up in the synonym map of a field. It
// returns what stands beside it, or in its place.
func (q *query) expand(b *budget, f *field, text []slot) (others [][]slot, replaced bool) {
	if len(f.SynonymMaps) == 0 {
		return nil, false
	}
	id := thesaurusKey{f.SynonymMaps[0], f.search}
	t := q.thesauri[id]
	if t == nil {
		t = &thesaurus{rules: map[string][]int{}}
		for i, r := range q.synonyms[id.name] {
			t.from, t.to = append(t.from, analyzed(b, f, r.from)), append(t.to, analyzed(b, f, r.to))
			for _, words := range t.from[i] {
				b.keep(64)
				t.rules[key(b, words)] = append(t.rules[key(b, words)], i)
			}
		}
		if q.thesauri == nil {
			q.thesauri = map[thesaurusKey]*thesaurus{}
		}
		q.thesauri[id] = t
	}
	own := key(b, text)
	seen := map[string]bool{own: true}
	for _, i := range t.rules[own] {
		words := t.from[i]
		if q.synonyms[id.name][i].to != nil {
			if words = t.to[i]; !replaced {
				// The text itself stays only if the right side has it too.
				replaced = true
				delete(seen, own)
			}
		}
		for _, w := range words {
			if key := key(b, w); !seen[key] {
				seen[key] = true
				b.keep(64 * len(w))
				others = append(others, slices.Clone(w))
			}
		}
	}
	return others, replaced
}

func analyzed(b *budget, f *field, texts []string) [][]slot {
	var out [][]slot
	for _, text := range texts {
		if s := slots(f.search.tokens(b, text)); len(s) > 0 {
			b.keep(64*len(s) + len(text))
			out = append(out, s)
		}
	}
	return out
}

// key is equal for equal terms at equal places.
func key(b *budget, text []slot) string {
	var out strings.Builder
	for _, s := range text {
		out.WriteString(strconv.Itoa(s.offset))
		for _, term := range s.terms {
			out.WriteString(strconv.Quote(term))
		}
	}
	b.work(out.Len())
	return out.String()
}
