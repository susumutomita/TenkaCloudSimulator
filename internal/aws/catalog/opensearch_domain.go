package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// openSearchRefusal is a refusal of the domain endpoint. kind is the
// OpenSearch error type; an empty kind is a refusal of the simulator or of
// AWS in front of the engine and is written as {"Message": ...}.
type openSearchRefusal struct {
	status       int
	kind, reason string
	body         map[string]any
}

func (e *openSearchRefusal) Error() string { return e.reason }

func openSearchRefuse(status int, kind, format string, args ...any) error {
	return &openSearchRefusal{status: status, kind: kind, reason: fmt.Sprintf(format, args...)}
}

func openSearchWrite(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func openSearchWriteRefusal(w http.ResponseWriter, f *openSearchRefusal) {
	switch {
	case f.body != nil:
		openSearchWrite(w, f.status, f.body)
	case f.kind == "":
		openSearchWrite(w, f.status, map[string]any{"Message": f.reason})
	default:
		cause := map[string]any{"type": f.kind, "reason": f.reason}
		openSearchWrite(w, f.status, map[string]any{"error": map[string]any{"root_cause": []any{cause}, "type": f.kind, "reason": f.reason}, "status": f.status})
	}
}

// openSearchTarget is one request addressed to the endpoint DescribeDomain
// returns: /_opensearch/{region}/{domain}/{creation}/{OpenSearch path}. For
// the endpoint of an OpenSearch Serverless collection, domain is its ID.
type openSearchTarget struct {
	region, domain string
	collection     bool
	seq            int64
	path           []string
}

func (t openSearchTarget) missing() error {
	if t.collection {
		return openSearchRefuse(http.StatusNotFound, "", "The OpenSearch Serverless collection endpoint does not exist.")
	}
	return openSearchRefuse(http.StatusNotFound, "", "The OpenSearch domain endpoint does not exist.")
}

// sequence returns the creation sequence of the domain or collection as it is
// stored now.
func (t openSearchTarget) sequence(db querier) (int64, error) {
	if t.collection {
		r, err := aossFind(db, t.region, t.domain)
		return r.Seq, err
	}
	return openSearchDomainSeq(db, t.region, t.domain)
}

var openSearchActions = map[string]string{
	http.MethodGet: "ESHttpGet", http.MethodPut: "ESHttpPut", http.MethodPost: "ESHttpPost",
	http.MethodDelete: "ESHttpDelete", http.MethodHead: "ESHttpHead", http.MethodPatch: "ESHttpPatch",
}

func (e *Engine) openSearchBinding() *binding {
	for _, b := range e.bySigning["es"] {
		if b.spec.Model == "opensearch" {
			return b
		}
	}
	return nil
}

func (e *Engine) serveOpenSearchDomain(w http.ResponseWriter, r *http.Request) bool {
	b := e.openSearchBinding()
	if b == nil || !strings.HasPrefix(r.URL.Path, openSearchPathPrefix) || restService(r) != "es" {
		return false
	}
	err := e.openSearchServe(w, r, b)
	if err == nil {
		return true
	}
	var f *openSearchRefusal
	if !errors.As(err, &f) {
		f = &openSearchRefusal{status: http.StatusInternalServerError, reason: "The local OpenSearch operation could not be completed."}
	}
	openSearchWriteRefusal(w, f)
	return true
}

// openSearchPath returns the decoded segments of the request path after prefix.
func openSearchPath(r *http.Request, prefix string) ([]string, error) {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), prefix), "/")
	for i, part := range parts {
		text, err := url.PathUnescape(part)
		if err != nil || !utf8.ValidString(text) || strings.ContainsFunc(text, unicode.IsControl) {
			return nil, openSearchRefuse(http.StatusBadRequest, "", "The request path is not valid.")
		}
		parts[i] = text
	}
	return parts, nil
}

func (e *Engine) openSearchServe(w http.ResponseWriter, r *http.Request, b *binding) error {
	missing := openSearchTarget{}.missing()
	parts, err := openSearchPath(r, openSearchPathPrefix)
	if err != nil {
		return err
	}
	if len(parts) < 3 {
		return missing
	}
	target := openSearchTarget{region: parts[0], domain: parts[1], path: parts[3:]}
	if seq, err := strconv.ParseInt(parts[2], 10, 64); err == nil && seq > 0 && strconv.FormatInt(seq, 10) == parts[2] {
		target.seq = seq
	}
	if target.seq == 0 || !openSearchDomainName.MatchString(target.domain) {
		return missing
	}
	if len(strings.Join(target.path, "/")) > openSearchMaxPathBytes {
		return openSearchRefuse(http.StatusBadRequest, "", "The OpenSearch path is longer than %d bytes, which no request the simulator serves needs.", openSearchMaxPathBytes)
	}
	action := openSearchActions[r.Method]
	if action == "" {
		return openSearchRefuse(http.StatusMethodNotAllowed, "", "Method %s is not an OpenSearch HTTP method.", r.Method)
	}
	region, err := e.region(r, b)
	if err != nil {
		return openSearchRefuse(http.StatusForbidden, "", "Use unsigned requests or dummy TCSIM credentials in a supported Region.")
	}
	if region != target.region {
		return missing
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	decision, source, err := e.openSearchDecide(r, target, principal, "es:"+action)
	if err != nil {
		return err
	}
	w.Header().Set("X-Simulator-IAM-Decision", decision)
	if decision != "allowed" {
		return openSearchRefuse(http.StatusForbidden, "", "%s evaluation: %s", source, decision)
	}
	document := len(target.path) == 3 && target.path[1] == "_doc" && target.path[2] != ""
	search := len(target.path) == 2 && target.path[1] == "_search"
	switch {
	case document && (r.Method == http.MethodPut || r.Method == http.MethodPost):
		return e.openSearchIndex(w, r, target)
	case document && r.Method == http.MethodGet:
		return e.openSearchGet(w, r, target)
	case document && r.Method == http.MethodDelete:
		return e.openSearchDelete(w, r, target)
	case search && (r.Method == http.MethodGet || r.Method == http.MethodPost):
		return e.openSearchSearch(w, r, target)
	}
	return openSearchRefuse(http.StatusNotImplemented, "", "The simulator serves PUT, POST, GET and DELETE of /{index}/_doc/{id} and GET and POST of /{index}/_search on a domain endpoint; %s /%s is not implemented.", r.Method, strings.Join(target.path, "/"))
}

// openSearchParameters refuses query string parameters the request would
// ignore. A write is searchable at once, so every refresh value is honored.
func openSearchParameters(r *http.Request, target openSearchTarget, refresh bool) error {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return openSearchRefuse(http.StatusBadRequest, "illegal_argument_exception", "The query string is not valid.")
	}
	for name, list := range values {
		if refresh && name == "refresh" && len(list) == 1 && (list[0] == "" || list[0] == "true" || list[0] == "false" || list[0] == "wait_for") {
			continue
		}
		return openSearchRefuse(http.StatusBadRequest, "illegal_argument_exception", "request [/%s] contains unrecognized parameter: [%s]", strings.Join(target.path, "/"), name)
	}
	return nil
}

func openSearchBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, openSearchMaxSourceBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, openSearchRefuse(http.StatusRequestEntityTooLarge, "", "Request size exceeded %d bytes", openSearchMaxSourceBytes)
		}
		return nil, openSearchRefuse(http.StatusBadRequest, "", "The request body could not be read.")
	}
	return raw, nil
}

// openSearchObject decodes one JSON object strictly: valid UTF-8, no repeated
// member and nothing after the object. Numbers keep their text.
func openSearchObject(raw []byte) (map[string]any, bool) {
	if !utf8.Valid(raw) || !uniqueGroupJSON(raw) {
		return nil, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var object map[string]any
	if err := decoder.Decode(&object); err != nil || object == nil {
		return nil, false
	}
	return object, true
}

// openSearchOwned checks inside tx that the domain or collection of the
// endpoint still exists and that the request names a possible index.
func openSearchOwned(tx *sql.Tx, target openSearchTarget) error {
	seq, err := target.sequence(tx)
	if err != nil || seq != target.seq {
		var f *fault
		if err == nil || errors.As(err, &f) {
			return target.missing()
		}
		return err
	}
	if !openSearchIndexName(target.path[0]) {
		return openSearchRefuse(http.StatusBadRequest, "invalid_index_name_exception", "Invalid index name [%s]", target.path[0])
	}
	return nil
}

// openSearchIndexOf opens the index of the request inside tx.
func openSearchIndexOf(r *http.Request, tx *sql.Tx, target openSearchTarget) (openSearchMapping, error) {
	if err := openSearchOwned(tx, target); err != nil {
		return openSearchMapping{}, err
	}
	index := target.path[0]
	mapping, err := openSearchLoadMapping(r.Context(), tx, target.region, target.seq, index)
	if errors.Is(err, sql.ErrNoRows) {
		return mapping, openSearchRefuse(http.StatusNotFound, "index_not_found_exception", "no such index [%s]", index)
	}
	return mapping, err
}

// openSearchValues returns the string values of one document member: a JSON
// string or an array of JSON strings.
func openSearchValues(value any) ([]string, bool) {
	if text, ok := value.(string); ok {
		return []string{text}, true
	}
	list, ok := value.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		text, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, text)
	}
	return out, true
}

func (e *Engine) openSearchIndex(w http.ResponseWriter, r *http.Request, target openSearchTarget) error {
	if err := openSearchParameters(r, target, true); err != nil {
		return err
	}
	index, id := target.path[0], target.path[2]
	if len(id) > openSearchMaxIDBytes {
		return openSearchRefuse(http.StatusBadRequest, "action_request_validation_exception", "Validation Failed: 1: id is too long, must be no longer than %d bytes but was: %d;", openSearchMaxIDBytes, len(id))
	}
	raw, err := openSearchBody(w, r)
	if err != nil {
		return err
	}
	raw = bytes.TrimSpace(raw)
	source, ok := openSearchObject(raw)
	if !ok {
		return openSearchRefuse(http.StatusBadRequest, "mapper_parsing_exception", "failed to parse")
	}
	tx, err := e.store.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	mapping, err := openSearchIndexOf(r, tx, target)
	if err != nil {
		return err
	}
	for name, value := range source {
		kind, mapped := mapping.Fields[name]
		if !mapped {
			return openSearchRefuse(http.StatusBadRequest, "strict_dynamic_mapping_exception", "mapping set to strict, dynamic introduction of [%s] within [_doc] is not allowed", name)
		}
		if _, ok := openSearchValues(value); !ok {
			return openSearchRefuse(http.StatusBadRequest, "mapper_parsing_exception", "failed to parse field [%s] of type [%s] in document with id '%s'. The simulator accepts a string or an array of strings.", name, kind, id)
		}
	}
	terms, total := openSearchFieldTerms(mapping, source)
	if total > openSearchMaxDocumentTerms {
		return openSearchRefuse(http.StatusBadRequest, "illegal_argument_exception", "A document holds at most %d distinct terms in the simulator (each distinct word of a text field and each distinct value of a keyword field counts); this one holds %d.", openSearchMaxDocumentTerms, total)
	}
	var doc, version int64
	var previous string
	err = tx.QueryRowContext(r.Context(), `SELECT doc, source, version FROM aws_opensearch_documents WHERE ix=? AND id=?`, mapping.ix, id).Scan(&doc, &previous, &version)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		version = 1
		if err := tx.QueryRowContext(r.Context(), `INSERT INTO aws_opensearch_documents(ix,id,source,version,bytes) VALUES(?,?,?,1,?) RETURNING doc`, mapping.ix, id, string(raw), len(raw)).Scan(&doc); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		stored, err := openSearchStoredTerms(mapping, previous)
		if err != nil {
			return err
		}
		if err := openSearchTermsChange(r.Context(), tx, openSearchDeleteTerms, mapping, doc, stored); err != nil {
			return err
		}
		version++
		if _, err := tx.ExecContext(r.Context(), `UPDATE aws_opensearch_documents SET source=?, version=?, bytes=? WHERE doc=?`, string(raw), version, len(raw), doc); err != nil {
			return err
		}
	}
	if err := openSearchTermsChange(r.Context(), tx, `INSERT OR IGNORE INTO aws_opensearch_terms(ix,field,doc,token) SELECT ?, ?, ?, CAST(unhex(value) AS TEXT) FROM json_each(?)`, mapping, doc, terms); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(r.Context(), `SELECT count(*) FROM aws_opensearch_documents WHERE ix=?`, mapping.ix).Scan(&count); err != nil {
		return err
	}
	if count > openSearchMaxDocuments {
		return openSearchRefuse(http.StatusBadRequest, "illegal_argument_exception", "An index holds at most %d documents in the simulator.", openSearchMaxDocuments)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	status, result := http.StatusCreated, "created"
	if version > 1 {
		status, result = http.StatusOK, "updated"
	}
	openSearchWrite(w, status, map[string]any{"_index": index, "_id": id, "_version": version, "result": result})
	return nil
}

func (e *Engine) openSearchGet(w http.ResponseWriter, r *http.Request, target openSearchTarget) error {
	if err := openSearchParameters(r, target, false); err != nil {
		return err
	}
	index, id := target.path[0], target.path[2]
	tx, err := e.store.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	mapping, err := openSearchIndexOf(r, tx, target)
	if err != nil {
		return err
	}
	var source string
	var version int64
	err = tx.QueryRowContext(r.Context(), `SELECT source, version FROM aws_opensearch_documents WHERE ix=? AND id=?`, mapping.ix, id).Scan(&source, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return &openSearchRefusal{status: http.StatusNotFound, body: map[string]any{"_index": index, "_id": id, "found": false}}
	}
	if err != nil {
		return err
	}
	if !json.Valid([]byte(source)) {
		return errors.New("invalid stored OpenSearch document")
	}
	// Release the single store connection before the response is written.
	// The read is complete, so a failed rollback of this read-only
	// transaction changes nothing the response says, as with the deferred one.
	_ = tx.Rollback()
	openSearchWrite(w, http.StatusOK, map[string]any{"_index": index, "_id": id, "_version": version, "found": true, "_source": json.RawMessage(source)})
	return nil
}

func (e *Engine) openSearchDelete(w http.ResponseWriter, r *http.Request, target openSearchTarget) error {
	if err := openSearchParameters(r, target, true); err != nil {
		return err
	}
	index, id := target.path[0], target.path[2]
	tx, err := e.store.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	mapping, err := openSearchIndexOf(r, tx, target)
	if err != nil {
		return err
	}
	var doc, version int64
	var previous string
	err = tx.QueryRowContext(r.Context(), `SELECT doc, source, version FROM aws_opensearch_documents WHERE ix=? AND id=?`, mapping.ix, id).Scan(&doc, &previous, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return &openSearchRefusal{status: http.StatusNotFound, body: map[string]any{"_index": index, "_id": id, "result": "not_found"}}
	}
	if err != nil {
		return err
	}
	stored, err := openSearchStoredTerms(mapping, previous)
	if err != nil {
		return err
	}
	if err := openSearchTermsChange(r.Context(), tx, openSearchDeleteTerms, mapping, doc, stored); err != nil {
		return err
	}
	if _, err := tx.ExecContext(r.Context(), `DELETE FROM aws_opensearch_documents WHERE doc=?`, doc); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	openSearchWrite(w, http.StatusOK, map[string]any{"_index": index, "_id": id, "_version": version + 1, "result": "deleted"})
	return nil
}

// openSearchTokens splits text the way the simulator analyzes a text field:
// lowercased runs of Unicode letters and digits.
func openSearchTokens(value string) []string {
	return strings.FieldsFunc(strings.ToLower(value), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// openSearchClause is one leaf query: match_all, or a term or match on a field.
type openSearchClause struct {
	kind, field, text string
}

// openSearchTerms returns the indexed terms of one field value: the whole
// value of a keyword field, the words of a text field.
func openSearchTerms(kind, value string) []string {
	if kind == "text" {
		return openSearchTokens(value)
	}
	return []string{value}
}

// openSearchFieldTerms returns the distinct terms of each field of a
// document source as hexadecimal text, so a NUL inside a keyword value
// survives the JSON array the statements read, and their total.
func openSearchFieldTerms(mapping openSearchMapping, object map[string]any) (map[string][]string, int) {
	out := map[string][]string{}
	total := 0
	for field, value := range object {
		values, _ := openSearchValues(value)
		seen := map[string]bool{}
		for _, v := range values {
			for _, term := range openSearchTerms(mapping.Fields[field], v) {
				if !seen[term] {
					seen[term] = true
					out[field] = append(out[field], hex.EncodeToString([]byte(term)))
					total++
				}
			}
		}
	}
	return out, total
}

// openSearchTermsChange runs statement once per field of a document with
// (ix, field, doc, JSON array of hexadecimal terms); the statement turns the
// terms back with CAST(unhex(value) AS TEXT).
func openSearchTermsChange(ctx context.Context, tx *sql.Tx, statement string, mapping openSearchMapping, doc int64, terms map[string][]string) error {
	for field, list := range terms {
		encoded, _ := json.Marshal(list)
		if _, err := tx.ExecContext(ctx, statement, mapping.ix, field, doc, string(encoded)); err != nil {
			return err
		}
	}
	return nil
}

const openSearchDeleteTerms = `DELETE FROM aws_opensearch_terms WHERE ix=? AND field=? AND doc=? AND token IN (SELECT CAST(unhex(value) AS TEXT) FROM json_each(?))`

// openSearchStoredTerms returns the terms of a stored document source.
func openSearchStoredTerms(mapping openSearchMapping, source string) (map[string][]string, error) {
	object, ok := openSearchObject([]byte(source))
	if !ok {
		return nil, errors.New("invalid stored OpenSearch document")
	}
	terms, _ := openSearchFieldTerms(mapping, object)
	return terms, nil
}

// wanted returns the terms a clause looks up: none for match_all, the
// distinct words of a match on a text field, else the text as given.
func (c openSearchClause) wanted(mapping openSearchMapping) []string {
	if c.kind == "match_all" {
		return nil
	}
	if c.kind != "match" || mapping.Fields[c.field] != "text" {
		return []string{c.text}
	}
	seen := map[string]bool{}
	var out []string
	for _, word := range openSearchTokens(c.text) {
		if !seen[word] {
			seen[word] = true
			out = append(out, word)
		}
	}
	return out
}

// sql returns the condition a document must meet for the clause and its
// arguments. The subquery does not depend on the document, so it is computed
// once from the term rows of the wanted terms: its cost is bounded by the
// number of wanted terms times the documents of the index, and a search names
// at most openSearchMaxQueryTerms terms. A match on a text field whose query
// has no word matches nothing.
func (c openSearchClause) sql(mapping openSearchMapping) (string, []any) {
	if c.kind == "match_all" {
		return "", nil
	}
	wanted := c.wanted(mapping)
	if len(wanted) == 0 {
		return " AND 0", nil
	}
	args := []any{mapping.ix, c.field}
	for _, term := range wanted {
		args = append(args, term)
	}
	return " AND d.doc IN (SELECT t.doc FROM aws_opensearch_terms t WHERE t.ix=? AND t.field=? AND t.token IN (?" + strings.Repeat(",?", len(wanted)-1) + "))", args
}

func openSearchBadQuery(format string, args ...any) error {
	return openSearchRefuse(http.StatusBadRequest, "parsing_exception", format, args...)
}

// openSearchSingle returns the only member of a JSON object.
func openSearchSingle(value any) (string, any, bool) {
	if object, ok := value.(map[string]any); ok && len(object) == 1 {
		for name, inner := range object {
			return name, inner, true
		}
	}
	return "", nil, false
}

func openSearchLeaf(value any) (openSearchClause, error) {
	kind, body, ok := openSearchSingle(value)
	if !ok {
		return openSearchClause{}, openSearchBadQuery("A query clause must be an object with exactly one query type.")
	}
	switch kind {
	case "match_all":
		if object, ok := body.(map[string]any); !ok || len(object) != 0 {
			return openSearchClause{}, openSearchBadQuery("match_all takes no parameters in the simulator.")
		}
		return openSearchClause{kind: kind}, nil
	case "term", "match":
		parameter := map[string]string{"term": "value", "match": "query"}[kind]
		field, operand, ok := openSearchSingle(body)
		if !ok {
			return openSearchClause{}, openSearchBadQuery("[%s] query names exactly one field.", kind)
		}
		if name, inner, long := openSearchSingle(operand); long && name == parameter {
			operand = inner
		}
		text, ok := operand.(string)
		if !ok {
			return openSearchClause{}, openSearchBadQuery("[%s] query on [%s] takes a string, or an object with only [%s] set to a string, in the simulator.", kind, field, parameter)
		}
		return openSearchClause{kind: kind, field: field, text: text}, nil
	}
	return openSearchClause{}, openSearchBadQuery("Query type [%s] is not supported by the simulator inside a filter; use term, match or match_all.", kind)
}

// openSearchQuery reads a search body into filter clauses and the constant
// score OpenSearch gives every hit of such a query.
func openSearchQuery(body map[string]any) ([]openSearchClause, json.Number, error) {
	raw, present := body["query"]
	if !present {
		return nil, "1.0", nil
	}
	kind, inner, ok := openSearchSingle(raw)
	if !ok {
		return nil, "", openSearchBadQuery("query must be an object with exactly one query type.")
	}
	object, _ := inner.(map[string]any)
	switch kind {
	case "match_all":
		clause, err := openSearchLeaf(raw)
		return []openSearchClause{clause}, "1.0", err
	case "constant_score":
		filter, present := object["filter"]
		if !present || len(object) != 1 {
			return nil, "", openSearchBadQuery("constant_score takes exactly a filter in the simulator.")
		}
		clause, err := openSearchLeaf(filter)
		return []openSearchClause{clause}, "1.0", err
	case "bool":
		filter, present := object["filter"]
		if !present || len(object) != 1 {
			return nil, "", openSearchBadQuery("bool takes exactly a filter in the simulator; must, should and must_not are not supported.")
		}
		list, many := filter.([]any)
		if !many {
			list = []any{filter}
		}
		if len(list) > openSearchMaxClauses {
			return nil, "", openSearchRefuse(http.StatusBadRequest, "illegal_argument_exception", "bool.filter holds at most %d clauses (the default indices.query.bool.max_clause_count of OpenSearch); this one holds %d.", openSearchMaxClauses, len(list))
		}
		var clauses []openSearchClause
		for _, item := range list {
			clause, err := openSearchLeaf(item)
			if err != nil {
				return nil, "", err
			}
			clauses = append(clauses, clause)
		}
		return clauses, "0.0", nil
	case "term", "match":
		return nil, "", openSearchBadQuery("Relevance scores are not computed by the simulator: put the [%s] query inside bool.filter or constant_score.filter.", kind)
	}
	return nil, "", openSearchBadQuery("Query type [%s] is not supported by the simulator; use match_all, bool with a filter or constant_score.", kind)
}

// openSearchWindow reads from or size: a JSON integer that is not negative.
func openSearchWindow(body map[string]any, name string, fallback int64) (int64, error) {
	raw, present := body[name]
	if !present {
		return fallback, nil
	}
	number, _ := raw.(json.Number)
	n, err := strconv.ParseInt(number.String(), 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != number.String() {
		return 0, openSearchBadQuery("[%s] must be a non-negative integer.", name)
	}
	return n, nil
}

func (e *Engine) openSearchSearch(w http.ResponseWriter, r *http.Request, target openSearchTarget) error {
	if err := openSearchParameters(r, target, false); err != nil {
		return err
	}
	raw, err := openSearchBody(w, r)
	if err != nil {
		return err
	}
	body := map[string]any{}
	if len(bytes.TrimSpace(raw)) != 0 {
		var ok bool
		if body, ok = openSearchObject(raw); !ok {
			return openSearchBadQuery("The search body must be one JSON object without repeated members.")
		}
	}
	for name := range body {
		if name != "query" && name != "from" && name != "size" {
			return openSearchBadQuery("Search member [%s] is not supported by the simulator; use query, from and size.", name)
		}
	}
	clauses, score, err := openSearchQuery(body)
	if err != nil {
		return err
	}
	from, err := openSearchWindow(body, "from", 0)
	if err != nil {
		return err
	}
	size, err := openSearchWindow(body, "size", openSearchDefaultSize)
	if err != nil {
		return err
	}
	if from > openSearchResultWindow || size > openSearchResultWindow || from+size > openSearchResultWindow {
		return openSearchRefuse(http.StatusBadRequest, "illegal_argument_exception", "Result window is too large, from + size must be less than or equal to: [%d] but was [%d].", openSearchResultWindow, from+size)
	}
	index := target.path[0]
	tx, err := e.store.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	mapping, err := openSearchIndexOf(r, tx, target)
	if err != nil {
		return err
	}
	// The total is counted from the stored terms and only the requested page
	// of sources is read, so the cost of a search follows its page, not the
	// stored data.
	terms := 0
	for _, clause := range clauses {
		terms += len(clause.wanted(mapping))
	}
	if terms > openSearchMaxQueryTerms {
		return openSearchRefuse(http.StatusBadRequest, "illegal_argument_exception", "A search names at most %d terms in the simulator (each distinct word of a match on a text field and each other term or match clause counts); this one names %d.", openSearchMaxQueryTerms, terms)
	}
	where := ` FROM aws_opensearch_documents d WHERE d.ix=?`
	args := []any{mapping.ix}
	for _, clause := range clauses {
		condition, more := clause.sql(mapping)
		where += condition
		args = append(args, more...)
	}
	// One query evaluates the filters once and returns the keys of every
	// matching document (at most openSearchMaxDocuments) in _id order with
	// the length of its source; only the sources of the requested page are
	// read afterwards, and at most openSearchMaxPageBytes of them.
	rows, err := tx.QueryContext(r.Context(), `SELECT d.doc, d.bytes`+where+` ORDER BY d.id`, args...)
	if err != nil {
		return err
	}
	var matched, lengths []int64
	for rows.Next() {
		var doc, length int64
		if err := rows.Scan(&doc, &length); err != nil {
			rows.Close()
			return err
		}
		matched, lengths = append(matched, doc), append(lengths, length)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	total := int64(len(matched))
	hits := []any{}
	var page int64
	for i := from; i < total && i < from+size; i++ {
		page += lengths[i]
	}
	if page > openSearchMaxPageBytes {
		return openSearchRefuse(http.StatusBadRequest, "illegal_argument_exception", "The requested page holds %d bytes of _source; a search returns at most %d bytes of _source in the simulator. Ask for a smaller size and page with from.", page, openSearchMaxPageBytes)
	}
	for i := from; i < total && i < from+size; i++ {
		var id, text string
		if err := tx.QueryRowContext(r.Context(), `SELECT id, source FROM aws_opensearch_documents WHERE doc=?`, matched[i]).Scan(&id, &text); err != nil {
			return err
		}
		if !json.Valid([]byte(text)) || !strings.HasPrefix(text, "{") {
			return errors.New("invalid stored OpenSearch document")
		}
		hits = append(hits, map[string]any{"_index": index, "_id": id, "_score": score, "_source": json.RawMessage(text)})
	}
	var maxScore any
	if len(hits) > 0 {
		maxScore = score
	}
	// Release the single store connection before the page is encoded and
	// written to a client that may read it slowly. The read is complete, so a
	// failed rollback of this read-only transaction changes nothing the
	// response says, as with the deferred one.
	_ = tx.Rollback()
	openSearchWrite(w, http.StatusOK, map[string]any{"timed_out": false, "hits": map[string]any{
		"total": map[string]any{"value": total, "relation": "eq"}, "max_score": maxScore, "hits": hits}})
	return nil
}
