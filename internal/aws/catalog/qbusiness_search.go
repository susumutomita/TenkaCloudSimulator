package catalog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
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
}

type qbPassage struct {
	doc    *qbStored
	order  int
	text   string
	terms  []string
	counts map[string]int
	score  float64
}

// qbTerms lowercases text and splits it at every rune that is not a letter
// or a digit. There is no stemming and no stop word list.
func qbTerms(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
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

// qbSearchRelevantContent ranks the passages of the documents in the index a
// native retriever names, with BM25 over their words.
func qbSearchRelevantContent(q *request) (map[string]any, error) {
	appID, _ := q.input["applicationId"].(string)
	retrieverID, _ := lookupPath(q.input, "contentSource.retriever.retrieverId").(string)
	query, _ := q.input["queryText"].(string)
	filter, filtered := q.input["attributeFilter"]
	if filtered {
		if err := qbFilterNode(filter, "attributeFilter"); err != nil {
			return nil, err
		}
	}
	if err := q.authorize(q.qbApplicationARN(appID)); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	retriever, err := q.qbChild(tx, "retriever", appID, retrieverID)
	if err != nil {
		return nil, err
	}
	if retriever.Document["type"] != "NATIVE_INDEX" {
		return nil, invalid("Only NATIVE_INDEX retrievers are searched by the simulator; no Amazon Kendra index is reachable.")
	}
	indexID, _ := lookupPath(retriever.Document, "configuration.nativeIndexConfiguration.indexId").(string)
	if _, err := q.qbChild(tx, "index", appID, indexID); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, "SELECT document_id,COALESCE(title,''),body,attributes,updated_ms FROM aws_qbusiness_documents WHERE index_arn=? ORDER BY seq", q.qbIndexARN(appID, indexID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	docs := []*qbStored{}
	version := sha256.New()
	for rows.Next() {
		d := &qbStored{}
		var attributes string
		if err := rows.Scan(&d.ID, &d.Title, &d.Body, &attributes, &d.Updated); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(attributes), &d.Attributes); err != nil {
			return nil, err
		}
		fmt.Fprintf(version, "%d:%s:%d;", len(d.ID), d.ID, d.Updated)
		docs = append(docs, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	request, err := json.Marshal([]any{appID, retrieverID, indexID, query, stored(filter), filtered})
	if err != nil {
		return nil, err
	}
	version.Write(request)
	fingerprint := hex.EncodeToString(version.Sum(nil)[:12])

	passages := []*qbPassage{}
	total := 0
	for _, d := range docs {
		if filtered && !qbMatch(filter, d.Attributes) {
			continue
		}
		for i, text := range qbPassages(d.Body) {
			p := &qbPassage{doc: d, order: i, text: text, terms: qbTerms(text)}
			total += len(p.terms)
			passages = append(passages, p)
		}
	}
	queryTerms := []string{}
	for _, term := range qbTerms(query) {
		if !slices.Contains(queryTerms, term) {
			queryTerms = append(queryTerms, term)
		}
	}
	ranked := []*qbPassage{}
	if len(passages) > 0 {
		average := float64(total) / float64(len(passages))
		frequency := map[string]int{}
		for _, p := range passages {
			p.counts = map[string]int{}
			for _, term := range p.terms {
				p.counts[term]++
			}
			for _, term := range queryTerms {
				if p.counts[term] > 0 {
					frequency[term]++
				}
			}
		}
		for _, p := range passages {
			for _, term := range queryTerms {
				tf := float64(p.counts[term])
				if tf == 0 {
					continue
				}
				df := float64(frequency[term])
				idf := math.Log(1 + (float64(len(passages))-df+0.5)/(df+0.5))
				p.score += idf * tf * (qbBM25K1 + 1) / (tf + qbBM25K1*(1-qbBM25B+qbBM25B*float64(len(p.terms))/average))
			}
			if p.score > 0 {
				ranked = append(ranked, p)
			}
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })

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
		if len(p.doc.Attributes) > 0 {
			attributes := make([]any, len(p.doc.Attributes))
			for i, a := range p.doc.Attributes {
				attributes[i] = a.wire()
				if a.Name == "_source_uri" && a.Value.String != nil {
					item["documentUri"] = *a.Value.String
				}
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
