package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// Amazon OpenSearch Service keeps the indexes of a domain and their documents
// in their own tables. An index row is named by the creation sequence of its
// domain row, and a trigger removes the index rows when the domain row goes,
// so a domain created again under the same name starts empty and an endpoint
// that names the earlier creation cannot reach it.
//
// A collection of Amazon OpenSearch Serverless keeps its indexes in the same
// tables. domain_seq is then the creation sequence of the collection row: one
// counter numbers the rows of every service and never repeats a value, so no
// collection and no domain can have the same number and see each other's
// indexes.
//
// Every index gets a key ix that is never used again (AUTOINCREMENT).
// The source of a document is its last column, so reading the length or
// version of every matching document never walks the overflow pages of the
// sources.
// Documents and their indexed terms (the whole value of a keyword field, the
// words of a text field) are keyed by ix, so a search reads the terms and only
// the page it returns. Removing an index row records its ix in
// aws_opensearch_reclaim; its documents and terms are then unreachable and are
// deleted in short steps by openSearchReclaimLoop, so deleting a large index
// never holds the single store connection for long.
const openSearchSchema = `CREATE TABLE IF NOT EXISTS aws_opensearch_indexes(
	ix INTEGER PRIMARY KEY AUTOINCREMENT, region TEXT NOT NULL, domain_seq INTEGER NOT NULL, name TEXT NOT NULL, mappings TEXT NOT NULL,
	UNIQUE(region, domain_seq, name));
CREATE TABLE IF NOT EXISTS aws_opensearch_documents(
	doc INTEGER PRIMARY KEY, ix INTEGER NOT NULL, id TEXT NOT NULL, version INTEGER NOT NULL, bytes INTEGER NOT NULL, source TEXT NOT NULL,
	UNIQUE(ix, id));
CREATE TABLE IF NOT EXISTS aws_opensearch_terms(
	ix INTEGER NOT NULL, field TEXT NOT NULL, token TEXT NOT NULL, doc INTEGER NOT NULL,
	PRIMARY KEY(ix, field, token, doc)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS aws_opensearch_reclaim(ix INTEGER PRIMARY KEY);
CREATE TRIGGER IF NOT EXISTS aws_opensearch_index_removed AFTER DELETE ON aws_opensearch_indexes
BEGIN
	INSERT OR IGNORE INTO aws_opensearch_reclaim(ix) VALUES(old.ix);
END;
CREATE TRIGGER IF NOT EXISTS aws_opensearch_domain_removed AFTER DELETE ON aws_catalog_resources
WHEN old.service='opensearch' AND old.kind='domain'
BEGIN
	DELETE FROM aws_opensearch_indexes WHERE region=old.region AND domain_seq=old.seq;
END;
CREATE TRIGGER IF NOT EXISTS aws_opensearch_collection_removed AFTER DELETE ON aws_catalog_resources
WHEN old.service='opensearchserverless' AND old.kind='collection'
BEGIN
	DELETE FROM aws_opensearch_indexes WHERE region=old.region AND domain_seq=old.seq;
END;`

// One reclamation step deletes at most this many term rows or documents in
// its own short transaction.
const (
	openSearchReclaimTerms     = 1024
	openSearchReclaimDocuments = 32
)

// openSearchReclaimer runs at most one reclamation loop per database.
type openSearchReclaimer struct {
	mu      sync.Mutex
	idle    *sync.Cond
	running bool
	again   bool
}

var openSearchReclaimers sync.Map // *sql.DB -> *openSearchReclaimer

func openSearchReclaimerOf(db *sql.DB) *openSearchReclaimer {
	fresh := &openSearchReclaimer{}
	fresh.idle = sync.NewCond(&fresh.mu)
	r, _ := openSearchReclaimers.LoadOrStore(db, fresh)
	return r.(*openSearchReclaimer)
}

// openSearchKick starts the reclamation loop of db, or makes a running loop
// look again before it stops.
func openSearchKick(db *sql.DB) {
	r := openSearchReclaimerOf(db)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		r.again = true
		return
	}
	r.running = true
	go openSearchReclaimLoop(db, r)
}

// openSearchResume restarts the reclamation left over by a stopped process.
// It only reads at start-up; the deletions run afterwards in their own steps.
func openSearchResume(db *sql.DB) error {
	var pending bool
	if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM aws_opensearch_reclaim)`).Scan(&pending); err != nil {
		return err
	}
	if pending {
		openSearchKick(db)
	}
	return nil
}

func openSearchReclaimLoop(db *sql.DB, r *openSearchReclaimer) {
	for {
		more, err := openSearchReclaimStep(context.Background(), db)
		if err == nil && more {
			continue
		}
		r.mu.Lock()
		if err == nil && r.again {
			r.again = false
			r.mu.Unlock()
			continue
		}
		// A failed step stops the loop; the next deletion or start-up resumes it.
		r.running, r.again = false, false
		r.idle.Broadcast()
		r.mu.Unlock()
		return
	}
}

// openSearchReclaimWait blocks until no reclamation loop of db runs.
func openSearchReclaimWait(db *sql.DB) {
	r := openSearchReclaimerOf(db)
	r.mu.Lock()
	for r.running {
		r.idle.Wait()
	}
	r.mu.Unlock()
}

// openSearchReclaimStep deletes one bounded batch of the rows of a removed
// index and reports whether anything was left to do.
func openSearchReclaimStep(ctx context.Context, db *sql.DB) (bool, error) {
	var ix int64
	err := db.QueryRowContext(ctx, `SELECT ix FROM aws_opensearch_reclaim LIMIT 1`).Scan(&ix)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, statement := range []string{
		`DELETE FROM aws_opensearch_terms WHERE (ix, field, token, doc) IN (SELECT ix, field, token, doc FROM aws_opensearch_terms WHERE ix=? LIMIT ` + strconv.Itoa(openSearchReclaimTerms) + `)`,
		`DELETE FROM aws_opensearch_documents WHERE doc IN (SELECT doc FROM aws_opensearch_documents WHERE ix=? LIMIT ` + strconv.Itoa(openSearchReclaimDocuments) + `)`,
		`DELETE FROM aws_opensearch_reclaim WHERE ix=?`,
	} {
		result, err := db.ExecContext(ctx, statement, ix)
		if err != nil {
			return false, err
		}
		if n, err := result.RowsAffected(); err != nil || n > 0 {
			return err == nil, err
		}
	}
	return true, nil
}

// These limits are the simulator's own choices, stated in the service bounds.
// The 512 byte document id and the 10,000 hit result window are OpenSearch's.
const (
	openSearchMaxIndexes     = 16
	openSearchMaxFields      = 16
	openSearchMaxDocuments   = 1024
	openSearchMaxSourceBytes = 64 << 10
	openSearchMaxIDBytes     = 512
	openSearchResultWindow   = 10000
	openSearchDefaultSize    = 10
	// openSearchMaxClauses is the default indices.query.bool.max_clause_count
	// of OpenSearch. openSearchMaxQueryTerms bounds the terms one search looks
	// up and openSearchMaxDocumentTerms the distinct terms one document
	// stores; both are the simulator's own, so that the cost of a search and of
	// a write, and the space of an index, stay bounded.
	openSearchMaxClauses       = 1024
	openSearchMaxQueryTerms    = 16
	openSearchMaxDocumentTerms = 1024
	// openSearchMaxPageBytes bounds the stored sources one search returns, so
	// one response never reads more than this from the store (a simulator
	// limit; OpenSearch has none).
	openSearchMaxPageBytes = 1 << 20
	openSearchPathPrefix   = "/_opensearch/"
)

// openSearchVersions are the OpenSearch engine versions the developer guide
// page "What is Amazon OpenSearch Service?" lists as supported.
var openSearchVersions = map[string]bool{}

func init() {
	for _, v := range []string{"3.9", "3.7", "3.5", "3.3", "3.1", "2.19", "2.17", "2.15", "2.13", "2.11", "2.9", "2.7", "2.5", "2.3", "1.3", "1.2", "1.1", "1.0"} {
		openSearchVersions["OpenSearch_"+v] = true
	}
}

var (
	openSearchDomainName = regexp.MustCompile(`^[a-z][a-z0-9-]{2,27}$`)
	openSearchFieldName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
)

func openSearchDomainARN(region, account, name string) string {
	return "arn:aws:es:" + region + ":" + account + ":domain/" + name
}

func openSearchMissing(format string, args ...any) error {
	f := invalid(format, args...)
	f.kind, f.code = "notfound", "ResourceNotFoundException"
	return f
}

// openSearchIndexName restores the official IndexName pattern
// ^(?!\.\.?$)[^_ ,:"+/*\\|?#><A-Z-][^ ,:"+/*\\|?#><A-Z]*$, which RE2 cannot
// compile, and refuses control characters, which that pattern lets through.
func openSearchIndexName(name string) bool {
	if name == "" || len(name) > 255 || name == "." || name == ".." || !utf8.ValidString(name) {
		return false
	}
	for i, r := range name {
		if unicode.IsControl(r) || strings.ContainsRune(` ,:"+/*\|?#><`, r) || r >= 'A' && r <= 'Z' {
			return false
		}
		if i == 0 && (r == '_' || r == '-') {
			return false
		}
	}
	return true
}

// openSearchServable reports whether a stored domain document names an engine
// version the simulator serves indexes and an endpoint for. A domain stored by
// an earlier release may carry any version the official pattern allows.
func openSearchServable(document map[string]any) bool {
	version, present := document["EngineVersion"]
	if !present {
		return true
	}
	text, _ := version.(string)
	return openSearchVersions[text]
}

// openSearchDomainRecord returns the creation sequence and the stored document
// of the named domain.
func openSearchDomainRecord(db querier, region, name string) (int64, map[string]any, error) {
	var seq int64
	var document string
	err := db.QueryRow(`SELECT seq, document FROM aws_catalog_resources WHERE service='opensearch' AND region=? AND kind='domain' AND parent='' AND name=?`, region, name).Scan(&seq, &document)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, openSearchMissing("The domain %s does not exist.", name)
	}
	if err != nil {
		return 0, nil, err
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(document), &stored); err != nil || stored == nil {
		return 0, nil, errors.New("catalog resource document is corrupt; preserved for explicit repair")
	}
	return seq, stored, nil
}

// openSearchDomainSeq returns the creation sequence of the named domain, whose
// engine version the simulator must serve.
func openSearchDomainSeq(db querier, region, name string) (int64, error) {
	seq, stored, err := openSearchDomainRecord(db, region, name)
	if err != nil {
		return 0, err
	}
	if !openSearchServable(stored) {
		return 0, invalid("The domain %s was stored with an engine version the simulator does not serve; indexes and the endpoint are not available for it.", name)
	}
	return seq, nil
}

// openSearchMapping is the stored mapping of an index: field name to text or
// keyword, and whether the request named dynamic strict.
type openSearchMapping struct {
	Fields map[string]string `json:"fields"`
	Strict bool              `json:"strict,omitempty"`
	// ix is the key of the index row; it is not part of the stored mapping.
	ix int64
}

func (m openSearchMapping) schema() map[string]any {
	properties := map[string]any{}
	for name, kind := range m.Fields {
		properties[name] = map[string]any{"type": kind}
	}
	mappings := map[string]any{"properties": properties}
	if m.Strict {
		mappings["dynamic"] = "strict"
	}
	return map[string]any{"mappings": mappings}
}

// openSearchParseSchema validates an IndexSchema document against the bounded
// mapping the simulator serves. Everything it would ignore is refused.
func openSearchParseSchema(schema map[string]any, update bool) (openSearchMapping, error) {
	out := openSearchMapping{Fields: map[string]string{}}
	for key := range schema {
		switch {
		case key == "mappings":
		case key == "settings" && update:
			return out, invalid("Index settings cannot be updated; delete and recreate the index.")
		case key == "settings":
			return out, invalid("Index settings are not supported by the simulator: no shard, replica or analysis setting has an effect.")
		default:
			return out, invalid("Index member %s is not supported by the simulator; only mappings is.", strconv.Quote(key))
		}
	}
	raw, present := schema["mappings"]
	if !present {
		return out, nil
	}
	mappings, ok := raw.(map[string]any)
	if !ok {
		return out, invalid("mappings must be an object.")
	}
	for key, value := range mappings {
		switch key {
		case "properties":
		case "dynamic":
			if value != "strict" {
				return out, invalid("mappings.dynamic is accepted only as \"strict\": dynamic mapping is not implemented and every index refuses unmapped fields.")
			}
			out.Strict = true
		default:
			return out, invalid("mappings member %s is not supported by the simulator; only properties and dynamic are.", strconv.Quote(key))
		}
	}
	raw, present = mappings["properties"]
	if !present {
		return out, nil
	}
	properties, ok := raw.(map[string]any)
	if !ok {
		return out, invalid("mappings.properties must be an object.")
	}
	for name, raw := range properties {
		if !openSearchFieldName.MatchString(name) {
			return out, invalid("Field name %s is not supported: the simulator serves top-level fields named by 1 to 64 letters, digits, _ and -, beginning with a letter or digit.", strconv.Quote(name))
		}
		field, ok := raw.(map[string]any)
		if !ok {
			return out, invalid("Field %s must be an object with a type.", name)
		}
		for key := range field {
			switch key {
			case "type":
			case "semantic_enrichment":
				return out, invalid("Field %s asks for semantic_enrichment, which needs a machine learning model the simulator does not have.", name)
			default:
				return out, invalid("Field %s parameter %s is not supported by the simulator; only type is.", name, strconv.Quote(key))
			}
		}
		kind, _ := field["type"].(string)
		if kind != "text" && kind != "keyword" {
			return out, invalid("Field %s must have type text or keyword; other field types are not supported by the simulator.", name)
		}
		out.Fields[name] = kind
	}
	return out, nil
}

// openSearchLoadMapping reads the mapping of one index. sql.ErrNoRows means
// the index does not exist.
func openSearchLoadMapping(ctx context.Context, tx *sql.Tx, region string, seq int64, index string) (openSearchMapping, error) {
	var text string
	var out openSearchMapping
	var ix int64
	if err := tx.QueryRowContext(ctx, `SELECT ix, mappings FROM aws_opensearch_indexes WHERE region=? AND domain_seq=? AND name=?`, region, seq, index).Scan(&ix, &text); err != nil {
		return out, err
	}
	out.ix = ix // json.Unmarshal leaves the unexported key alone
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.Fields == nil {
		return out, errors.New("invalid stored OpenSearch index mapping")
	}
	for name, kind := range out.Fields {
		if !openSearchFieldName.MatchString(name) || kind != "text" && kind != "keyword" {
			return out, errors.New("invalid stored OpenSearch index mapping")
		}
	}
	return out, nil
}

var errOpenSearchIndexExists = errors.New("the index already exists")

// openSearchStoreIndex creates an index of the domain or collection seq in
// tx, or adds fields to a stored one. sql.ErrNoRows means the index to change
// does not exist, errOpenSearchIndexExists that the new one does.
func openSearchStoreIndex(ctx context.Context, tx *sql.Tx, region string, seq int64, index string, mapping openSearchMapping, update bool) error {
	stored, err := openSearchLoadMapping(ctx, tx, region, seq, index)
	switch {
	case err != nil && (update || !errors.Is(err, sql.ErrNoRows)):
		return err
	case err == nil && !update:
		return errOpenSearchIndexExists
	case update:
		for name, kind := range mapping.Fields {
			if previous, mapped := stored.Fields[name]; mapped && previous != kind {
				return invalid("Field %s is mapped as %s; the type of a mapped field cannot be changed.", name, previous)
			}
			stored.Fields[name] = kind
		}
		stored.Strict = stored.Strict || mapping.Strict
		mapping = stored
	default:
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM aws_opensearch_indexes WHERE region=? AND domain_seq=?`, region, seq).Scan(&count); err != nil {
			return err
		}
		if count >= openSearchMaxIndexes {
			return invalid("A domain or collection holds at most %d indexes in the simulator.", openSearchMaxIndexes)
		}
	}
	if len(mapping.Fields) > openSearchMaxFields {
		return invalid("An index maps at most %d fields in the simulator.", openSearchMaxFields)
	}
	encoded, _ := json.Marshal(mapping) // a map of strings always encodes
	_, err = tx.ExecContext(ctx, `INSERT INTO aws_opensearch_indexes(region,domain_seq,name,mappings) VALUES(?,?,?,?)
		ON CONFLICT(region,domain_seq,name) DO UPDATE SET mappings=excluded.mappings`, region, seq, index, string(encoded))
	return err
}

// openSearchDropIndex deletes an index row in tx; its documents and terms are
// reclaimed after openSearchKick. sql.ErrNoRows means it does not exist.
func openSearchDropIndex(ctx context.Context, tx *sql.Tx, region string, seq int64, index string) error {
	var ix int64
	return tx.QueryRowContext(ctx, `DELETE FROM aws_opensearch_indexes WHERE region=? AND domain_seq=? AND name=? RETURNING ix`, region, seq, index).Scan(&ix)
}

// openSearchIndexes serves CreateIndex, GetIndex, UpdateIndex and DeleteIndex.
// Each is authorized on the domain ARN before anything is read.
func openSearchIndexes(q *request) (map[string]any, error) {
	domain, _ := q.input["DomainName"].(string)
	index, _ := q.input["IndexName"].(string)
	if !openSearchIndexName(index) {
		return nil, invalid("IndexName must be 1 to 255 bytes of UTF-8, lowercase, not . or .., not begin with _ or -, and contain no space, control character or any of , : \" + / * \\ | ? # > <.")
	}
	var mapping openSearchMapping
	if q.op.Name == "CreateIndex" || q.op.Name == "UpdateIndex" {
		schema, _ := q.input["IndexSchema"].(map[string]any)
		var err error
		if mapping, err = openSearchParseSchema(schema, q.op.Name == "UpdateIndex"); err != nil {
			return nil, err
		}
	}
	if err := q.authorize(openSearchDomainARN(q.region, q.e.cfg.Account, domain)); err != nil {
		return nil, err
	}
	out := map[string]any{"Status": map[string]string{"CreateIndex": "CREATED", "UpdateIndex": "UPDATED", "DeleteIndex": "DELETED"}[q.op.Name]}
	err := q.commit(func(tx *sql.Tx) error {
		seq, err := openSearchDomainSeq(tx, q.region, domain)
		if err != nil {
			return err
		}
		switch q.op.Name {
		case "CreateIndex", "UpdateIndex":
			err = openSearchStoreIndex(q.ctx, tx, q.region, seq, index, mapping, q.op.Name == "UpdateIndex")
		case "DeleteIndex":
			err = openSearchDropIndex(q.ctx, tx, q.region, seq, index)
		default:
			mapping, err = openSearchLoadMapping(q.ctx, tx, q.region, seq, index)
			out = map[string]any{"IndexSchema": mapping.schema()}
		}
		if errors.Is(err, sql.ErrNoRows) {
			return openSearchMissing("The index %s does not exist in domain %s.", index, domain)
		}
		if errors.Is(err, errOpenSearchIndexExists) {
			return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: "The index " + index + " already exists in domain " + domain + "."}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if q.op.Name == "DeleteIndex" {
		openSearchKick(q.e.store.db)
	}
	return out, nil
}

// openSearchDeleteDomain wraps DeleteDomain: the domain trigger removes the
// index rows in the same transaction, and their documents and terms are
// reclaimed in steps afterwards.
func openSearchDeleteDomain(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	openSearchKick(q.e.store.db)
	return out, nil
}

// openSearchDomains wraps CreateDomain and DescribeDomain: the generic code
// owns the domain row, this adds the endpoint of the local document store.
func openSearchDomains(q *request) (map[string]any, error) {
	if err := q.openSearchCheckPolicy(); err != nil {
		return nil, err
	}
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	status, _ := out["DomainStatus"].(map[string]any)
	name, _ := status["DomainName"].(string)
	base, ok := openSearchListener(q.ctx, q.tls)
	if !ok {
		return out, nil
	}
	seq, err := openSearchDomainSeq(q.e.store.db, q.region, name)
	if err != nil {
		// A domain deleted meanwhile, or stored with a version that is not
		// served, has no endpoint to report.
		var f *fault
		if errors.As(err, &f) {
			return out, nil
		}
		return nil, err
	}
	status["Endpoint"] = base + openSearchPathPrefix + q.region + "/" + name + "/" + strconv.FormatInt(seq, 10)
	return out, nil
}

// openSearchListener is the address of the accepted numeric loopback socket.
// The client Host header never selects it; the accepted connection sets the scheme.
func openSearchListener(ctx context.Context, secure bool) (string, bool) {
	base, err := cloudSearchEndpoint(ctx, secure)
	return base, err == nil
}

// openSearchEngineVersion refuses engine versions AWS does not list.
func openSearchEngineVersion(input map[string]any) error {
	if version, ok := input["EngineVersion"].(string); ok && !openSearchVersions[version] {
		if strings.HasPrefix(version, "Elasticsearch_") {
			return Failure("ValidationException", "Legacy Elasticsearch engine versions are not supported by the simulator.")
		}
		names := make([]string, 0, len(openSearchVersions))
		for name := range openSearchVersions {
			names = append(names, name)
		}
		sort.Strings(names)
		return Failure("ValidationException", "EngineVersion "+version+" is not a supported OpenSearch version; AWS lists "+strings.Join(names, ", ")+".")
	}
	return nil
}
