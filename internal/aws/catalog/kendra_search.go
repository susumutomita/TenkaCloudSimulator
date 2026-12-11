package catalog

import (
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Query and Retrieve rank stored documents with a lexical BM25 score over
// lower-cased letter and digit runs. This is the simulator's ranking, not
// the semantic ranking of Amazon Kendra.
const (
	kendraMaxTerms    = 30  // "Amazon Kendra truncates queries at 30 token words"
	kendraMaxResults  = 100 // "Each query returns the 100 most relevant results"
	kendraPageSize    = 10  // "The default page size is 10"
	kendraExcerpt     = 100 // Query excerpts of up to 100 token words
	kendraPassage     = 200 // Retrieve passages of up to 200 token words
	kendraMaxTextRune = 2048
)

type kendraWord struct {
	term       string
	start, end int // byte offsets in the source text
}

// kendraWords splits text into letter and digit runs.
func kendraWords(text string) []kendraWord {
	var words []kendraWord
	start := -1
	for i, r := range text {
		word := unicode.IsLetter(r) || unicode.IsDigit(r)
		if word && start < 0 {
			start = i
		}
		if !word && start >= 0 {
			words = append(words, kendraWord{strings.ToLower(text[start:i]), start, i})
			start = -1
		}
	}
	if start >= 0 {
		words = append(words, kendraWord{strings.ToLower(text[start:]), start, len(text)})
	}
	return words
}

func kendraTerms(text string) []string {
	words := kendraWords(text)
	terms := make([]string, len(words))
	for i, w := range words {
		terms[i] = w.term
	}
	return terms
}

// kendraUnit is one ranked document (Query) or passage (Retrieve).
type kendraUnit struct {
	doc        kendraDocument
	seq, part  int
	words      []kendraWord
	text       string // the source text the word offsets refer to
	score      float64
	firstMatch int
}

// kendraRank scores units against the query terms with BM25 (k1 1.2, b 0.75)
// and returns the matching units, best first, at most kendraMaxResults.
func kendraRank(units []kendraUnit, query []string) []kendraUnit {
	if len(units) == 0 || len(query) == 0 {
		return nil
	}
	freq := map[string]int{}
	total := 0
	for _, u := range units {
		total += len(u.words)
		present := map[string]bool{}
		for _, w := range u.words {
			present[w.term] = true
		}
		for t := range present {
			freq[t]++
		}
	}
	avg := float64(total) / float64(len(units))
	unique := map[string]bool{}
	var terms []string
	for _, t := range query {
		if !unique[t] {
			unique[t] = true
			terms = append(terms, t)
		}
	}
	var matched []kendraUnit
	for _, u := range units {
		counts := map[string]int{}
		u.firstMatch = -1
		for i, w := range u.words {
			if unique[w.term] {
				counts[w.term]++
				if u.firstMatch < 0 {
					u.firstMatch = i
				}
			}
		}
		if u.firstMatch < 0 {
			continue
		}
		for _, t := range terms {
			tf := float64(counts[t])
			if tf == 0 {
				continue
			}
			n := float64(freq[t])
			idf := math.Log(1 + (float64(len(units))-n+0.5)/(n+0.5))
			u.score += idf * tf * 2.2 / (tf + 1.2*(0.25+0.75*float64(len(u.words))/avg))
		}
		matched = append(matched, u)
	}
	sort.SliceStable(matched, func(i, j int) bool {
		if matched[i].score != matched[j].score {
			return matched[i].score > matched[j].score
		}
		if matched[i].seq != matched[j].seq {
			return matched[i].seq < matched[j].seq
		}
		return matched[i].part < matched[j].part
	})
	if len(matched) > kendraMaxResults {
		matched = matched[:kendraMaxResults]
	}
	return matched
}

// kendraHighlighted returns words[from:to] of text (from < len(words)) as at
// most 2048 characters, with the query terms highlighted by character offsets.
func kendraHighlighted(text string, words []kendraWord, from, to int, query map[string]bool) map[string]any {
	to = min(to, len(words))
	base := words[from].start
	end := words[to-1].end
	for utf8.RuneCountInString(text[base:end]) > kendraMaxTextRune && to-1 > from {
		to--
		end = words[to-1].end
	}
	excerpt := text[base:end]
	if utf8.RuneCountInString(excerpt) > kendraMaxTextRune {
		cut := 0
		for i := range excerpt {
			if cut == kendraMaxTextRune {
				excerpt = excerpt[:i]
				break
			}
			cut++
		}
		end = base + len(excerpt)
	}
	highlights := []any{}
	for _, w := range words[from:to] {
		if query[w.term] && w.end <= end {
			highlights = append(highlights, map[string]any{
				"BeginOffset": utf8.RuneCountInString(text[base:w.start]),
				"EndOffset":   utf8.RuneCountInString(text[base:w.end]),
				"Type":        "STANDARD",
			})
		}
	}
	return map[string]any{"Text": excerpt, "Highlights": highlights}
}

func kendraPage(input map[string]any) (number, size int, err error) {
	number, size = 1, kendraPageSize
	if n, ok := input["PageNumber"].(int64); ok {
		if n < 1 {
			return 0, 0, invalid("PageNumber must be at least 1.")
		}
		number = int(min(n, kendraMaxResults+1))
	}
	if n, ok := input["PageSize"].(int64); ok {
		if n < 1 {
			return 0, 0, invalid("PageSize must be at least 1.")
		}
		size = int(min(n, kendraMaxResults))
	}
	return number, size, nil
}

func (q *request) kendraSearch() (map[string]any, error) {
	retrieve := q.op.Name == "Retrieve"
	indexID, _ := q.input["IndexId"].(string)
	members := []string{"AttributeFilter", "RequestedDocumentAttributes", "DocumentRelevanceOverrideConfigurations", "UserContext"}
	if !retrieve {
		members = append(members, "Facets", "SortingConfiguration", "SortingConfigurations", "VisitorId", "SpellCorrectionConfiguration", "CollapseConfiguration")
	}
	if err := kendraRefuse(q.input, "stored documents carry no attributes or access control, and the simulator keeps no relevance tuning, spell checking or query analytics.", members...); err != nil {
		return nil, err
	}
	if q.input["QueryResultTypeFilter"] == "ANSWER" {
		return nil, invalid("QueryResultTypeFilter ANSWER is not supported: the simulator extracts no suggested answers.")
	}
	text, _ := q.input["QueryText"].(string)
	if strings.TrimSpace(text) == "" {
		return nil, invalid("QueryText is required: the simulator searches by text only.")
	}
	if utf8.RuneCountInString(text) > kendraMaxQueryChars {
		return nil, invalid("QueryText holds at most %d characters.", kendraMaxQueryChars)
	}
	if err := kendraText("QueryText", text); err != nil {
		return nil, err
	}
	number, size, err := kendraPage(q.input)
	if err != nil {
		return nil, err
	}
	arn := q.kendraIndexARN(indexID)
	if err := q.authorizeAction("kendra:"+q.op.Name, arn); err != nil {
		return nil, err
	}
	queryID, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	terms := kendraTerms(text)
	if len(terms) > kendraMaxTerms {
		terms = terms[:kendraMaxTerms]
	}
	wanted := map[string]bool{}
	for _, t := range terms {
		wanted[t] = true
	}
	var units []kendraUnit
	db := mskReader{q.ctx, q.e.store.db}
	if _, err := kendraIndex(db, arn, indexID); err != nil {
		return nil, err
	}
	if q.input["QueryResultTypeFilter"] != "QUESTION_ANSWER" {
		units, err = kendraUnits(db, arn, retrieve)
		if err != nil {
			return nil, err
		}
	}
	ranked := kendraRank(units, terms)
	items := []any{}
	for i := (number - 1) * size; i < len(ranked) && i < number*size; i++ {
		u := ranked[i]
		id := queryID + "-" + strconv.Itoa(i+1)
		if retrieve {
			item := map[string]any{"Id": id, "DocumentId": u.doc.id, "Content": u.text[u.words[0].start:u.words[len(u.words)-1].end],
				"ScoreAttributes": map[string]any{"ScoreConfidence": "NOT_AVAILABLE"}}
			if u.doc.title.Valid {
				item["DocumentTitle"] = u.doc.title.String
			}
			items = append(items, item)
			continue
		}
		from := max(u.firstMatch-kendraExcerpt/10, 0)
		item := map[string]any{"Id": id, "Type": "DOCUMENT", "Format": "TEXT", "DocumentId": u.doc.id,
			"DocumentExcerpt": kendraHighlighted(u.text, u.words, from, from+kendraExcerpt, wanted),
			"ScoreAttributes": map[string]any{"ScoreConfidence": "NOT_AVAILABLE"}}
		if u.doc.title.Valid {
			if title := kendraWords(u.doc.title.String); len(title) > 0 {
				item["DocumentTitle"] = kendraHighlighted(u.doc.title.String, title, 0, len(title), wanted)
			}
		}
		items = append(items, item)
	}
	out := map[string]any{"QueryId": queryID, "ResultItems": items}
	if !retrieve {
		out["TotalNumberOfResults"] = len(ranked)
	}
	return out, nil
}

// kendraUnits reads the index's documents in ingestion order; Retrieve
// splits each into passages of up to kendraPassage words.
func kendraUnits(db querier, arn string, passages bool) ([]kendraUnit, error) {
	rows, err := db.Query("SELECT id,title,content,seq FROM aws_kendra_documents WHERE index_arn=? ORDER BY seq", arn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var units []kendraUnit
	for rows.Next() {
		var d kendraDocument
		var seq int
		if err := rows.Scan(&d.id, &d.title, &d.content, &seq); err != nil {
			return nil, err
		}
		words := kendraWords(d.content)
		if !passages {
			units = append(units, kendraUnit{doc: d, seq: seq, words: words, text: d.content})
			continue
		}
		for part := 0; part*kendraPassage < len(words); part++ {
			chunk := words[part*kendraPassage : min((part+1)*kendraPassage, len(words))]
			units = append(units, kendraUnit{doc: d, seq: seq, part: part, words: chunk, text: d.content})
		}
	}
	return units, rows.Err()
}
