package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"iter"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// qbURL is the official Url pattern of RelevantContent.documentUri.
var qbURL = regexp.MustCompile(`^(https?|ftp|file)://([^\s]*)$`)

// qbParagraph separates paragraphs: a line break, optional blanks, a line break.
var qbParagraph = regexp.MustCompile(`\n[ \t]*\n`)

const (
	// qbPassageRunes bounds one returned passage; RelevantContent.content is
	// a String of at most 2048 characters.
	qbPassageRunes = 1000
	qbBM25K1       = 1.2
	qbBM25B        = 0.75
)

type qbStored struct {
	ID, Title  string
	Body       string
	Attributes []qbAttribute
	Updated    int64
	Source     string // the ARN of its data source, if any
}

// uri is the _source_uri attribute, which ingestion holds to the Url pattern.
func (d *qbStored) uri() string {
	for _, a := range d.Attributes {
		if a.Name == "_source_uri" && a.Value.String != nil {
			return *a.Value.String
		}
	}
	return ""
}

type qbPassage struct {
	doc     *qbStored
	text    string
	terms   int
	matched []int       // positions of the query words it holds
	counts  map[int]int // how often it holds each of them
	score   float64
}

// qbTerms yields the lowercased words of text: the runs of letters and digits.
// Japanese and Chinese are written without spaces, so a run of their characters
// yields its overlapping pairs. There is no stemming and no stop word list.
func qbTerms(text string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for word := range strings.FieldsFuncSeq(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
			for word != "" {
				first, _ := utf8.DecodeRuneInString(word)
				unspaced := qbUnspaced(first)
				end := strings.IndexFunc(word, func(r rune) bool { return qbUnspaced(r) != unspaced })
				if end < 0 {
					end = len(word)
				}
				run := word[:end]
				word = word[end:]
				for unspaced && utf8.RuneCountInString(run) > 2 {
					_, one := utf8.DecodeRuneInString(run)
					_, two := utf8.DecodeRuneInString(run[one:])
					if !yield(run[:one+two]) {
						return
					}
					run = run[one:]
				}
				if !yield(run) {
					return
				}
			}
		}
	}
}

func qbUnspaced(r rune) bool {
	return r == 'ー' || unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana)
}

// qbPassages splits a document body at blank lines and splits a longer
// paragraph at whitespace so that no passage exceeds qbPassageRunes.
func qbPassages(body string) []string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	out := []string{}
	for _, paragraph := range qbParagraph.Split(body, -1) {
		words := strings.Fields(paragraph)
		current, size := []string{}, 0
		for _, word := range words {
			runes := len([]rune(word))
			for runes > qbPassageRunes {
				if len(current) > 0 {
					out = append(out, strings.Join(current, " "))
					current, size = nil, 0
				}
				cut := string([]rune(word)[:qbPassageRunes])
				out = append(out, cut)
				word = word[len(cut):]
				runes = len([]rune(word))
			}
			if size > 0 && size+1+runes > qbPassageRunes {
				out = append(out, strings.Join(current, " "))
				current, size = nil, 0
			}
			if size > 0 {
				size++
			}
			current = append(current, word)
			size += runes
		}
		if len(current) > 0 {
			out = append(out, strings.Join(current, " "))
		}
	}
	return out
}

// qbFilterNode validates one AttributeFilter node: exactly one operator, and
// the value types the official documentation lists for that operator.
func qbFilterNode(raw any, at string) error {
	node, _ := raw.(map[string]any)
	if len(node) != 1 {
		return invalid("%s must set exactly one filter operator.", at)
	}
	for op, value := range node {
		switch op {
		case "andAllFilters", "orAllFilters":
			list, _ := value.([]any)
			for i, item := range list {
				if err := qbFilterNode(item, fmt.Sprintf("%s.%s[%d]", at, op, i)); err != nil {
					return err
				}
			}
		case "notFilter":
			return qbFilterNode(value, at+".notFilter")
		default:
			attr, _ := value.(map[string]any)
			parsed, err := qbParseValue(attr["value"], at+"."+op+".value")
			if err != nil {
				return err
			}
			switch op {
			case "containsAll", "containsAny":
				if parsed.List == nil {
					return invalid("%s.%s supports only stringListValue.", at, op)
				}
			case "greaterThan", "greaterThanOrEquals", "lessThan", "lessThanOrEquals":
				if parsed.Long == nil && parsed.Date == nil {
					return invalid("%s.%s supports only longValue and dateValue.", at, op)
				}
			}
		}
	}
	return nil
}

// qbMatch evaluates a validated filter against one document's attributes.
func qbMatch(raw any, attributes []qbAttribute) bool {
	node, _ := raw.(map[string]any)
	if list, ok := node["andAllFilters"].([]any); ok {
		for _, item := range list {
			if !qbMatch(item, attributes) {
				return false
			}
		}
		return true
	}
	if list, ok := node["orAllFilters"].([]any); ok {
		for _, item := range list {
			if qbMatch(item, attributes) {
				return true
			}
		}
		return false
	}
	if inner, ok := node["notFilter"]; ok {
		return !qbMatch(inner, attributes)
	}
	for op, value := range node {
		attr, _ := value.(map[string]any)
		name, _ := attr["name"].(string)
		want, _ := qbParseValue(attr["value"], "")
		for _, have := range attributes {
			if have.Name == name {
				return qbCompare(op, have.Value, want)
			}
		}
	}
	return false
}

// qbCompare applies one comparison. Values of different types never match.
func qbCompare(op string, have, want qbValue) bool {
	switch op {
	case "equalsTo":
		switch {
		case want.String != nil:
			return have.String != nil && *have.String == *want.String
		case want.List != nil:
			return have.List != nil && slices.Equal(*have.List, *want.List)
		case want.Long != nil:
			return have.Long != nil && *have.Long == *want.Long
		default:
			return have.Date != nil && qbDate(*have.Date).Equal(qbDate(*want.Date))
		}
	case "containsAll", "containsAny":
		if have.List == nil {
			return false
		}
		for _, item := range *want.List {
			found := slices.Contains(*have.List, item)
			if op == "containsAll" && !found {
				return false
			}
			if op == "containsAny" && found {
				return true
			}
		}
		return op == "containsAll"
	}
	var cmp int
	switch {
	case want.Long != nil && have.Long != nil:
		cmp = compareInt(*have.Long, *want.Long)
	case want.Date != nil && have.Date != nil:
		cmp = qbDate(*have.Date).Compare(qbDate(*want.Date))
	default:
		return false
	}
	switch op {
	case "greaterThan":
		return cmp > 0
	case "greaterThanOrEquals":
		return cmp >= 0
	case "lessThan":
		return cmp < 0
	}
	return cmp <= 0
}

func compareInt(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func qbDate(text string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, text)
	return t
}

// qbSearchToken binds an offset to the request and to the exact document
// set it was computed from, so a page of a changed index is refused.
func qbSearchToken(fingerprint string, offset int) string {
	return strconv.Itoa(offset) + "." + fingerprint
}

// qbSearchRelevantContent pages the ranked passages of the retriever that the
// request names.
func qbSearchRelevantContent(q *request) (map[string]any, error) {
	appID, _ := q.input["applicationId"].(string)
	retrieverID, _ := lookupPath(q.input, "contentSource.retriever.retrieverId").(string)
	query, _ := q.input["queryText"].(string)
	filter := q.input["attributeFilter"]
	if filter != nil {
		if err := qbFilterNode(filter, "attributeFilter"); err != nil {
			return nil, err
		}
	}
	if err := q.authorize(q.qbApplicationARN(appID)); err != nil {
		return nil, err
	}
	corpus, err := q.qbRead(func(tx *sql.Tx) (row, error) { return q.qbChild(tx, "retriever", appID, retrieverID) })
	if err != nil {
		return nil, err
	}
	request, err := json.Marshal([]any{corpus.version, appID, retrieverID, corpus.indexID, query, stored(filter)})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(request)
	fingerprint := hex.EncodeToString(sum[:12])
	ranked := qbRank(corpus.docs, query, filter)

	start := 0
	if token, ok := q.input["nextToken"].(string); ok {
		prefix, _, _ := strings.Cut(token, ".")
		n, err := strconv.Atoi(prefix)
		if err != nil || n <= 0 || n >= len(ranked) || token != qbSearchToken(fingerprint, n) {
			return nil, invalid("The nextToken does not belong to this search, or the index changed since the previous page.")
		}
		start = n
	}
	end := min(start+int(qbPageSize(q.input, qbDefaultSearchPage)), len(ranked))
	content := []any{}
	for _, p := range ranked[start:end] {
		item := map[string]any{"content": p.text, "documentId": p.doc.ID, "scoreAttributes": map[string]any{"scoreConfidence": "NOT_AVAILABLE"}}
		if p.doc.Title != "" {
			item["documentTitle"] = p.doc.Title
		}
		if uri := p.doc.uri(); uri != "" {
			item["documentUri"] = uri
		}
		if len(p.doc.Attributes) > 0 {
			attributes := make([]any, len(p.doc.Attributes))
			for i, a := range p.doc.Attributes {
				attributes[i] = a.wire()
			}
			item["documentAttributes"] = attributes
		}
		content = append(content, item)
	}
	out := map[string]any{"relevantContent": content}
	if end < len(ranked) {
		out["nextToken"] = qbSearchToken(fingerprint, end)
	}
	return q.qbProject(out)
}

// qbCorpus is the document set of one index at one moment. version changes
// with every change of the set.
type qbCorpus struct {
	indexID, version string
	docs             []*qbStored
}

// qbRead reads the index that a native retriever names, in one snapshot with
// the choice of the retriever. A choice without an ARN reads nothing. The
// transaction, which holds the only connection of the store, ends here: ranking
// and text generation run without it.
func (q *request) qbRead(choose func(*sql.Tx) (row, error)) (qbCorpus, error) {
	var corpus qbCorpus
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return corpus, err
	}
	defer tx.Rollback()
	retriever, err := choose(tx)
	if err != nil || retriever.ARN == "" {
		return corpus, err
	}
	if retriever.Document["type"] != "NATIVE_INDEX" {
		return corpus, invalid("Only NATIVE_INDEX retrievers are searched by the simulator; no Amazon Kendra index is reachable.")
	}
	corpus.indexID, _ = lookupPath(retriever.Document, "configuration.nativeIndexConfiguration.indexId").(string)
	index, err := q.qbChild(tx, "index", retriever.Parent, corpus.indexID)
	if err != nil {
		return corpus, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT document_id,COALESCE(title,''),body,attributes,updated_ms,COALESCE(source_arn,'') FROM aws_qbusiness_documents WHERE index_arn=? ORDER BY seq", index.ARN)
	if err != nil {
		return corpus, err
	}
	defer rows.Close()
	version := sha256.New()
	for rows.Next() {
		d := &qbStored{}
		var attributes string
		if err := rows.Scan(&d.ID, &d.Title, &d.Body, &attributes, &d.Updated, &d.Source); err != nil {
			return corpus, err
		}
		if err := json.Unmarshal([]byte(attributes), &d.Attributes); err != nil {
			return corpus, err
		}
		fmt.Fprintf(version, "%d:%s:%d;", len(d.ID), d.ID, d.Updated)
		corpus.docs = append(corpus.docs, d)
	}
	corpus.version = hex.EncodeToString(version.Sum(nil))
	return corpus, rows.Err()
}

// qbRank ranks, with BM25 over their words, the passages that hold a query
// word in the documents that match filter.
func qbRank(docs []*qbStored, query string, filter any) []*qbPassage {
	wanted := map[string]int{}
	for term := range qbTerms(query) {
		if _, ok := wanted[term]; !ok {
			wanted[term] = len(wanted)
		}
	}
	holding, count, total := make([]int, len(wanted)), 0, 0
	ranked := []*qbPassage{}
	for _, d := range docs {
		if filter != nil && !qbMatch(filter, d.Attributes) {
			continue
		}
		for _, text := range qbPassages(d.Body) {
			p := &qbPassage{doc: d, text: text, counts: map[int]int{}}
			for term := range qbTerms(text) {
				p.terms++
				if at, ok := wanted[term]; ok {
					if p.counts[at] == 0 {
						p.matched = append(p.matched, at)
						holding[at]++
					}
					p.counts[at]++
				}
			}
			count++
			total += p.terms
			if len(p.matched) > 0 {
				ranked = append(ranked, p)
			}
		}
	}
	for _, p := range ranked {
		slices.Sort(p.matched) // equal counts give equal scores
		for _, at := range p.matched {
			tf, df := float64(p.counts[at]), float64(holding[at])
			idf := math.Log(1 + (float64(count)-df+0.5)/(df+0.5))
			p.score += idf * tf * (qbBM25K1 + 1) / (tf + qbBM25K1*(1-qbBM25B+qbBM25B*float64(p.terms)*float64(count)/float64(total)))
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
	return ranked
}
