package catalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var cloudSearchDomainName = regexp.MustCompile(`^[a-z][a-z0-9-]{2,27}$`)

// cloudSearchEndpointRequest is one request addressed to a domain endpoint
// returned by DescribeDomains: /_cloudsearch/{region}/{domain}/{creation}/
// {doc|search}/2013-01-01/{documents/batch|search}.
type cloudSearchEndpointRequest struct {
	region, domain string
	seq            int64
	purpose        string // "document" or "search"
}

func cloudSearchWriteError(w http.ResponseWriter, status int, exception, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-ErrorType", exception)
	w.WriteHeader(status)
	body := map[string]any{"message": message}
	if exception == "DocumentServiceException" {
		body["status"] = "error"
	}
	_ = json.NewEncoder(w).Encode(body)
}

func (e *Engine) serveCloudSearchDomain(w http.ResponseWriter, r *http.Request) bool {
	b := e.byQuery["cloudsearch"]
	if b == nil || !strings.HasPrefix(r.URL.Path, cloudSearchPathPrefix) || restService(r) != "cloudsearch" || r.Header.Get("X-Amz-Target") != "" {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, cloudSearchPathPrefix), "/")
	seq, _ := strconv.ParseInt(partAt(parts, 2), 10, 64)
	target := cloudSearchEndpointRequest{region: partAt(parts, 0), domain: partAt(parts, 1), seq: seq}
	tail := strings.Join(parts[min(len(parts), 4):], "/")
	method, exception := "", "SearchException"
	// botocore turns the official GET of Search into a POST whose form body
	// carries the same parameters, so the search endpoint takes both.
	switch {
	case partAt(parts, 3) == "doc" && tail == cloudSearchAPIVersion+"/documents/batch":
		target.purpose, method, exception = "document", http.MethodPost, "DocumentServiceException"
	case partAt(parts, 3) == "search" && tail == cloudSearchAPIVersion+"/search":
		target.purpose, method = "search", http.MethodGet
	}
	if target.purpose == "" || seq < 1 || strconv.FormatInt(seq, 10) != parts[2] || !cloudSearchDomainName.MatchString(target.domain) {
		cloudSearchWriteError(w, http.StatusNotFound, exception, "Unknown CloudSearch endpoint.")
		return true
	}
	if r.Method != method && !(target.purpose == "search" && r.Method == http.MethodPost) {
		cloudSearchWriteError(w, http.StatusMethodNotAllowed, exception, "Use "+method+" on this CloudSearch endpoint.")
		return true
	}
	region, err := e.region(r, b)
	if err != nil {
		cloudSearchWriteError(w, http.StatusForbidden, "AccessDeniedException", "Use unsigned requests or dummy TCSIM credentials in a supported Region.")
		return true
	}
	if region != target.region {
		cloudSearchWriteError(w, http.StatusBadRequest, exception, "This endpoint belongs to another Region.")
		return true
	}
	principal := r.Header.Get("X-Simulator-Principal")
	if principal == "" {
		principal = e.cfg.DefaultPrincipal
	}
	decision, err := e.cfg.Authorize(r.Context(), principal, "cloudsearch:"+target.purpose, cloudSearchDomainARN(region, e.cfg.Account, target.domain))
	if err != nil {
		cloudSearchWriteError(w, http.StatusInternalServerError, "InternalFailure", "The local CloudSearch authorization failed.")
		return true
	}
	w.Header().Set("X-Simulator-IAM-Decision", decision)
	if decision != "allowed" {
		cloudSearchWriteError(w, http.StatusForbidden, "AccessDeniedException", "IAM evaluation: "+decision)
		return true
	}
	if target.purpose == "document" {
		err = e.cloudSearchUpload(w, r, target)
	} else {
		err = e.cloudSearchSearch(w, r, target)
	}
	if err != nil {
		status, message := http.StatusInternalServerError, "The local CloudSearch operation could not be completed."
		var f *cloudSearchError
		if errors.As(err, &f) {
			status, message = f.status, f.message
		}
		if status == http.StatusInternalServerError {
			exception = "InternalFailure"
		}
		cloudSearchWriteError(w, status, exception, message)
	}
	return true
}

func partAt(parts []string, i int) string {
	if i < len(parts) {
		return parts[i]
	}
	return ""
}

// cloudSearchError is a refusal of the data plane with its HTTP status.
type cloudSearchError struct {
	status  int
	message string
}

func (e *cloudSearchError) Error() string { return e.message }

func cloudSearchRefusal(status int, format string, args ...any) error {
	return &cloudSearchError{status: status, message: fmt.Sprintf(format, args...)}
}

// cloudSearchDeployed loads the deployed text fields of the domain created
// with the sequence in the endpoint. A recreated domain, a domain whose index
// was never deployed and a deleted domain are all the same unknown endpoint.
func cloudSearchDeployed(db querier, target cloudSearchEndpointRequest) (map[string]map[string]any, error) {
	var missing *fault
	seq, err := cloudSearchSeq(db, target.region, target.domain)
	if err != nil && !errors.As(err, &missing) {
		return nil, err
	}
	if err != nil || seq != target.seq {
		return nil, cloudSearchRefusal(http.StatusNotFound, "The CloudSearch domain endpoint does not exist.")
	}
	var indexed int64
	if err := db.QueryRow(`SELECT indexed_ms FROM aws_cloudsearch_indexed WHERE region=? AND domain_seq=?`, target.region, seq).Scan(&indexed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, cloudSearchRefusal(http.StatusNotFound, "The CloudSearch domain endpoint does not exist.")
		}
		return nil, err
	}
	fields, err := cloudSearchLoadFields(db, target.region, seq)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]any{}
	for _, f := range fields {
		if f.deployed.Valid {
			out[f.name] = f.deployedJSON
		}
	}
	return out, nil
}

type cloudSearchOp struct {
	add    bool
	id     string
	fields map[string]string
}

func (e *Engine) cloudSearchUpload(w http.ResponseWriter, r *http.Request, target cloudSearchEndpointRequest) error {
	if r.URL.RawQuery != "" {
		values, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil || len(values) != 1 || len(values["format"]) != 1 || values["format"][0] != "sdk" {
			return cloudSearchRefusal(http.StatusBadRequest, "UploadDocuments accepts only the format=sdk query parameter.")
		}
	}
	if len(r.Header.Values("Content-Type")) != 1 || strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]) != "application/json" {
		return cloudSearchRefusal(http.StatusBadRequest, "Only application/json document batches are supported.")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, cloudSearchMaxBatchBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return cloudSearchRefusal(http.StatusRequestEntityTooLarge, "A document batch holds at most %d bytes in the simulator.", cloudSearchMaxBatchBytes)
		}
		return cloudSearchRefusal(http.StatusBadRequest, "The document batch could not be read.")
	}
	ops, err := parseCloudSearchBatch(raw)
	if err != nil {
		return err
	}
	tx, err := e.store.db.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	deployed, err := cloudSearchDeployed(tx, target)
	if err != nil {
		return err
	}
	adds, deletes := 0, 0
	for _, op := range ops {
		if !op.add {
			deletes++
			if _, err := tx.ExecContext(r.Context(), `DELETE FROM aws_cloudsearch_documents WHERE region=? AND domain_seq=? AND id=?`, target.region, target.seq, op.id); err != nil {
				return err
			}
			continue
		}
		adds++
		for name := range op.fields {
			if deployed[name] == nil {
				return cloudSearchRefusal(http.StatusBadRequest, "Document %s names field %s, which is not a deployed index field; run IndexDocuments after defining it.", op.id, name)
			}
		}
		encoded, err := json.Marshal(op.fields)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO aws_cloudsearch_documents(region,domain_seq,id,fields) VALUES(?,?,?,?)
			ON CONFLICT(region,domain_seq,id) DO UPDATE SET fields=excluded.fields`, target.region, target.seq, op.id, string(encoded)); err != nil {
			return err
		}
	}
	var count int
	if err := tx.QueryRowContext(r.Context(), `SELECT count(*) FROM aws_cloudsearch_documents WHERE region=? AND domain_seq=?`, target.region, target.seq).Scan(&count); err != nil {
		return err
	}
	if count > cloudSearchMaxDocuments {
		return cloudSearchRefusal(http.StatusBadRequest, "A domain holds at most %d documents in the simulator.", cloudSearchMaxDocuments)
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]any{"status": "success", "adds": adds, "deletes": deletes})
}

// parseCloudSearchBatch reads a JSON document batch strictly: one array of
// add and delete objects, no repeated members, no members the simulator would
// ignore, and string field values only.
func parseCloudSearchBatch(raw []byte) ([]cloudSearchOp, error) {
	bad := func(format string, args ...any) error {
		return cloudSearchRefusal(http.StatusBadRequest, format, args...)
	}
	if !utf8.Valid(raw) {
		return nil, bad("The document batch is not valid UTF-8.")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	expect := func(delim json.Delim) error {
		token, err := d.Token()
		if err != nil || token != delim {
			return bad("The document batch must be one JSON array of add and delete objects.")
		}
		return nil
	}
	text := func() (string, error) {
		token, err := d.Token()
		value, ok := token.(string)
		if err != nil || !ok || strings.ContainsRune(value, 0) {
			return "", bad("Document batch members must be strings without NUL characters.")
		}
		return value, nil
	}
	if err := expect('['); err != nil {
		return nil, err
	}
	var ops []cloudSearchOp
	for d.More() {
		if len(ops) == cloudSearchMaxBatchOps {
			return nil, bad("A document batch holds at most %d operations in the simulator.", cloudSearchMaxBatchOps)
		}
		if err := expect('{'); err != nil {
			return nil, err
		}
		var op cloudSearchOp
		seen := map[string]bool{}
		kind := ""
		for d.More() {
			key, err := text()
			if err != nil {
				return nil, err
			}
			if seen[key] {
				return nil, bad("Document member %s is repeated.", key)
			}
			seen[key] = true
			switch key {
			case "type":
				kind, err = text()
			case "id":
				op.id, err = text()
			case "fields":
				op.fields = map[string]string{}
				if err = expect('{'); err != nil {
					return nil, err
				}
				for d.More() {
					name, nameErr := text()
					if nameErr != nil {
						return nil, nameErr
					}
					if _, dup := op.fields[name]; dup {
						return nil, bad("Document field %s is repeated.", name)
					}
					value, valueErr := text()
					if valueErr != nil {
						return nil, bad("Field %s must be a string; arrays, numbers and other types are not supported.", name)
					}
					if len(value) > cloudSearchMaxFieldBytes {
						return nil, bad("A field value holds at most %d UTF-8 bytes in the simulator.", cloudSearchMaxFieldBytes)
					}
					op.fields[name] = value
				}
				err = expect('}')
			default:
				return nil, bad("Document member %s is not supported; use type, id and fields.", key)
			}
			if err != nil {
				return nil, err
			}
		}
		if err := expect('}'); err != nil {
			return nil, err
		}
		if !cloudSearchDocID.MatchString(op.id) {
			return nil, bad("A document id is 1 to 128 characters from letters, digits and _ / # : = ; ? @ & -.")
		}
		switch kind {
		case "add":
			op.add = true
			if n := len(op.fields); n < 1 || n > cloudSearchMaxFields {
				return nil, bad("Document %s must carry 1 to %d fields.", op.id, cloudSearchMaxFields)
			}
			for name := range op.fields {
				if !cloudSearchFieldName.MatchString(name) {
					return nil, bad("Field name %s is not a valid index field name.", name)
				}
			}
		case "delete":
			if seen["fields"] {
				return nil, bad("A delete operation carries no fields.")
			}
		default:
			return nil, bad("Document type must be add or delete.")
		}
		ops = append(ops, op)
	}
	if err := expect(']'); err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, bad("The document batch has content after the array.")
	}
	if len(ops) == 0 {
		return nil, bad("A document batch holds at least one operation.")
	}
	return ops, nil
}

func cloudSearchWords(value string) []string {
	return strings.FieldsFunc(strings.ToLower(value), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

func (e *Engine) cloudSearchSearch(w http.ResponseWriter, r *http.Request, target cloudSearchEndpointRequest) error {
	encoded := r.URL.RawQuery
	if r.Method == http.MethodPost {
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
		if err != nil || r.URL.RawQuery != "" || media != "application/x-www-form-urlencoded" {
			return cloudSearchRefusal(http.StatusBadRequest, "A POST search carries its parameters only in a form-encoded body of at most 16 KiB.")
		}
		encoded = string(raw)
	}
	values, err := url.ParseQuery(encoded)
	if err != nil {
		return cloudSearchRefusal(http.StatusBadRequest, "The search parameters are not valid.")
	}
	single := func(name string) (string, bool, error) {
		list := values[name]
		if len(list) > 1 {
			return "", false, cloudSearchRefusal(http.StatusBadRequest, "Query parameter %s is repeated.", name)
		}
		if len(list) == 0 {
			return "", false, nil
		}
		return list[0], true, nil
	}
	known := map[string]bool{"q": true, "q.parser": true, "size": true, "start": true, "return": true, "format": true, "pretty": true}
	for name := range values {
		if !known[name] {
			return cloudSearchRefusal(http.StatusBadRequest, "Search parameter %s is not supported; the simulator serves the simple parser with q, size, start and return.", name)
		}
	}
	for name, want := range map[string]string{"format": "sdk", "pretty": "true"} {
		if got, present, err := single(name); err != nil || present && got != want {
			return cloudSearchRefusal(http.StatusBadRequest, "Query parameter %s must be %s when sent.", name, want)
		}
	}
	query, present, err := single("q")
	if err != nil {
		return err
	}
	if !present || !cloudSearchQueryWord.MatchString(query) {
		return cloudSearchRefusal(http.StatusBadRequest, "q must be one alphanumeric word; phrases, operators, prefixes and wildcards are not supported.")
	}
	if parser, ok, err := single("q.parser"); err != nil || ok && parser != "simple" {
		return cloudSearchRefusal(http.StatusBadRequest, "Only the simple query parser is supported.")
	}
	number := func(name string, fallback, max int64) (int64, error) {
		text, ok, err := single(name)
		if err != nil || !ok {
			return fallback, err
		}
		n, parseErr := strconv.ParseInt(text, 10, 64)
		if parseErr != nil || strconv.FormatInt(n, 10) != text || n < 0 || n > max {
			return 0, cloudSearchRefusal(http.StatusBadRequest, "%s must be an integer from 0 to %d.", name, max)
		}
		return n, nil
	}
	size, err := number("size", cloudSearchDefaultPage, cloudSearchMaxPage)
	if err != nil {
		return err
	}
	start, err := number("start", 0, cloudSearchMaxDocuments)
	if err != nil {
		return err
	}
	selector, _, err := single("return")
	if err != nil {
		return err
	}

	tx, err := e.store.db.BeginTx(r.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	deployed, err := cloudSearchDeployed(tx, target)
	if err != nil {
		return err
	}
	var returned []string
	switch selector {
	case "", "_all_fields":
		for name, field := range deployed {
			if cloudSearchReturnable(field) {
				returned = append(returned, name)
			}
		}
	case "_no_fields":
	default:
		seen := map[string]bool{}
		for _, name := range strings.Split(selector, ",") {
			field, ok := deployed[name]
			if !ok || !cloudSearchReturnable(field) || seen[name] {
				return cloudSearchRefusal(http.StatusBadRequest, "return names %q, which is not a distinct returnable deployed index field.", name)
			}
			seen[name] = true
			returned = append(returned, name)
		}
	}
	sort.Strings(returned)
	rows, err := tx.QueryContext(r.Context(), `SELECT id,fields FROM aws_cloudsearch_documents WHERE region=? AND domain_seq=? ORDER BY id`, target.region, target.seq)
	if err != nil {
		return err
	}
	defer rows.Close()
	word := strings.ToLower(query)
	type match struct {
		id     string
		fields map[string]string
	}
	var matches []match
	for rows.Next() {
		var id, encoded string
		if err := rows.Scan(&id, &encoded); err != nil {
			return err
		}
		fields := map[string]string{}
		if err := json.Unmarshal([]byte(encoded), &fields); err != nil {
			return errors.New("invalid stored CloudSearch document")
		}
	search:
		for name, value := range fields {
			if deployed[name] == nil {
				continue
			}
			for _, token := range cloudSearchWords(value) {
				if token == word {
					matches = append(matches, match{id, fields})
					break search
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	hits := []any{}
	for i := start; i < int64(len(matches)) && int64(len(hits)) < size; i++ {
		fields := map[string]any{}
		for _, name := range returned {
			if value, ok := matches[i].fields[name]; ok {
				fields[name] = []string{value}
			}
		}
		hit := map[string]any{"id": matches[i].id}
		if len(returned) > 0 {
			hit["fields"] = fields
		}
		hits = append(hits, hit)
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]any{"hits": map[string]any{"found": len(matches), "start": start, "hit": hits}})
}
