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
	"unicode"
	"unicode/utf8"
)

// Amazon OpenSearch Service keeps the indexes of a domain and their documents
// in their own tables, keyed by the creation sequence of the domain row. A
// trigger removes them when the domain row goes, so a domain created again
// under the same name starts empty and an endpoint that names the earlier
// creation cannot reach it.
// aws_opensearch_terms holds the indexed terms of each document field (the
// whole value of a keyword field, the words of a text field), written with the
// document, so a search reads the terms and the page it returns and never
// decodes the other stored documents.
const openSearchSchema = `CREATE TABLE IF NOT EXISTS aws_opensearch_indexes(
	region TEXT NOT NULL, domain_seq INTEGER NOT NULL, name TEXT NOT NULL, mappings TEXT NOT NULL,
	PRIMARY KEY(region, domain_seq, name));
CREATE TABLE IF NOT EXISTS aws_opensearch_documents(
	region TEXT NOT NULL, domain_seq INTEGER NOT NULL, index_name TEXT NOT NULL, id TEXT NOT NULL,
	source TEXT NOT NULL, version INTEGER NOT NULL, doc INTEGER PRIMARY KEY,
	UNIQUE(region, domain_seq, index_name, id),
	FOREIGN KEY(region, domain_seq, index_name) REFERENCES aws_opensearch_indexes(region, domain_seq, name) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS aws_opensearch_terms(
	doc INTEGER NOT NULL REFERENCES aws_opensearch_documents(doc) ON DELETE CASCADE, field TEXT NOT NULL, token TEXT NOT NULL,
	PRIMARY KEY(doc, field, token)) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS aws_opensearch_domain_removed AFTER DELETE ON aws_catalog_resources
WHEN old.service='opensearch' AND old.kind='domain'
BEGIN
	DELETE FROM aws_opensearch_indexes WHERE region=old.region AND domain_seq=old.seq;
END;`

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
	openSearchPathPrefix     = "/_opensearch/"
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

// openSearchDomainSeq returns the creation sequence of the named domain.
func openSearchDomainSeq(db querier, region, name string) (int64, error) {
	var seq int64
	var document string
	err := db.QueryRow(`SELECT seq, document FROM aws_catalog_resources WHERE service='opensearch' AND region=? AND kind='domain' AND parent='' AND name=?`, region, name).Scan(&seq, &document)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, openSearchMissing("The domain %s does not exist.", name)
	}
	if err != nil {
		return 0, err
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(document), &stored); err != nil || stored == nil {
		return 0, errors.New("catalog resource document is corrupt; preserved for explicit repair")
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
			return out, invalid("IndexSchema settings are not supported by the simulator: no shard, replica or analysis setting has an effect.")
		default:
			return out, invalid("IndexSchema member %s is not supported by the simulator; only mappings is.", strconv.Quote(key))
		}
	}
	raw, present := schema["mappings"]
	if !present {
		return out, nil
	}
	mappings, ok := raw.(map[string]any)
	if !ok {
		return out, invalid("IndexSchema mappings must be an object.")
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
	if err := tx.QueryRowContext(ctx, `SELECT mappings FROM aws_opensearch_indexes WHERE region=? AND domain_seq=? AND name=?`, region, seq, index).Scan(&text); err != nil {
		return out, err
	}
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
	missing := openSearchMissing("The index %s does not exist in domain %s.", index, domain)
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		seq, err := openSearchDomainSeq(tx, q.region, domain)
		if err != nil {
			return err
		}
		stored, err := openSearchLoadMapping(q.ctx, tx, q.region, seq, index)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		switch q.op.Name {
		case "CreateIndex":
			if exists {
				return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: "The index " + index + " already exists in domain " + domain + "."}
			}
			var count int
			if err := tx.QueryRowContext(q.ctx, `SELECT count(*) FROM aws_opensearch_indexes WHERE region=? AND domain_seq=?`, q.region, seq).Scan(&count); err != nil {
				return err
			}
			if count >= openSearchMaxIndexes {
				return invalid("A domain holds at most %d indexes in the simulator.", openSearchMaxIndexes)
			}
			out = map[string]any{"Status": "CREATED"}
		case "UpdateIndex":
			if !exists {
				return missing
			}
			for name, kind := range mapping.Fields {
				if previous, mapped := stored.Fields[name]; mapped && previous != kind {
					return invalid("Field %s is mapped as %s; the type of a mapped field cannot be changed.", name, previous)
				}
				stored.Fields[name] = kind
			}
			stored.Strict = stored.Strict || mapping.Strict
			mapping = stored
			out = map[string]any{"Status": "UPDATED"}
		case "DeleteIndex":
			if !exists {
				return missing
			}
			out = map[string]any{"Status": "DELETED"}
			_, err := tx.ExecContext(q.ctx, `DELETE FROM aws_opensearch_indexes WHERE region=? AND domain_seq=? AND name=?`, q.region, seq, index)
			return err
		default:
			if !exists {
				return missing
			}
			out = map[string]any{"IndexSchema": stored.schema()}
			return nil
		}
		if len(mapping.Fields) > openSearchMaxFields {
			return invalid("An index maps at most %d fields in the simulator.", openSearchMaxFields)
		}
		encoded, _ := json.Marshal(mapping) // a map of strings always encodes
		_, err = tx.ExecContext(q.ctx, `INSERT INTO aws_opensearch_indexes(region,domain_seq,name,mappings) VALUES(?,?,?,?)
			ON CONFLICT(region,domain_seq,name) DO UPDATE SET mappings=excluded.mappings`, q.region, seq, index, string(encoded))
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// openSearchDomains wraps CreateDomain and DescribeDomain: the generic code
// owns the domain row, this adds the endpoint of the local document store.
func openSearchDomains(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	status, _ := out["DomainStatus"].(map[string]any)
	name, _ := status["DomainName"].(string)
	base, ok := openSearchListener(q.ctx)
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
// The client Host header never selects it.
func openSearchListener(ctx context.Context) (string, bool) {
	base, err := cloudSearchEndpoint(ctx)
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
