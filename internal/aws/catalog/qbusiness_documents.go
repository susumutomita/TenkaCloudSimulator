package catalog

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Amazon Q Business documents live in their own table, keyed by the ARN of
// the catalog index row, so deleting an index (or an application, which
// cascades to its indexes) deletes its documents in the same transaction.
const qbSchema = `CREATE TABLE IF NOT EXISTS aws_qbusiness_documents(
	index_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	document_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	title TEXT,
	content_type TEXT NOT NULL CHECK(content_type IN ('PLAIN_TEXT','MD','CSV','JSON')),
	body TEXT NOT NULL,
	bytes INTEGER NOT NULL CHECK(bytes >= 0),
	attributes TEXT NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('INDEXED','UPDATED')),
	created_ms INTEGER NOT NULL,
	updated_ms INTEGER NOT NULL,
	PRIMARY KEY(index_arn, document_id),
	UNIQUE(index_arn, seq));
CREATE TABLE IF NOT EXISTS aws_qbusiness_syncs(
	source_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	execution_id TEXT NOT NULL,
	started_ms INTEGER NOT NULL,
	ended_ms INTEGER NOT NULL,
	status TEXT NOT NULL CHECK(status IN ('SUCCEEDED','INCOMPLETE','FAILED')),
	message TEXT NOT NULL,
	metrics TEXT NOT NULL,
	PRIMARY KEY(source_arn, seq))`

// qbPrepare creates the tables. A document that a data source ingested names
// it and the S3 key, so deleting the data source deletes its documents; the
// table of an earlier release lacks both columns and gets NULL. The index
// keeps the deletion of any catalog resource from reading every document.
func qbPrepare(db *sql.DB) error {
	if _, err := db.Exec(qbSchema); err != nil {
		return err
	}
	for _, column := range [][2]string{{"source_arn", "TEXT REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE"}, {"source_key", "TEXT"}} {
		var present int
		if err := db.QueryRow("SELECT count(*) FROM pragma_table_info('aws_qbusiness_documents') WHERE name=?", column[0]).Scan(&present); err != nil {
			return err
		}
		if present == 0 {
			if _, err := db.Exec("ALTER TABLE aws_qbusiness_documents ADD COLUMN " + column[0] + " " + column[1]); err != nil {
				return err
			}
		}
	}
	_, err := db.Exec("CREATE INDEX IF NOT EXISTS aws_qbusiness_documents_source ON aws_qbusiness_documents(source_arn)")
	return err
}

const (
	// qbMaxDocuments and qbMaxText are simulator limits per index; the Amazon Q
	// Business quotas page states neither. A search reads the whole index.
	qbMaxDocuments = 1000
	qbMaxText      = 32 << 20
	// qbMaxRead bounds the S3 objects that one request reads, a simulator limit.
	qbMaxRead = 8 << 20
	// qbDefaultPage is the simulator's page size when maxResults is omitted;
	// the pinned model documents no default for ListDocuments or
	// SearchRelevantContent.
	qbDefaultListPage   = 100
	qbDefaultSearchPage = 10
)

// qbTextTypes are the content types whose blob is indexed as UTF-8 text as
// given. Every other official content type needs a document parser the
// simulator does not have and is refused.
var qbTextTypes = map[string]bool{"PLAIN_TEXT": true, "MD": true, "CSV": true, "JSON": true}

// qbValue is one stored document attribute value; exactly one member is set.
type qbValue struct {
	String *string   `json:"stringValue,omitempty"`
	List   *[]string `json:"stringListValue,omitempty"`
	Long   *int64    `json:"longValue,omitempty"`
	Date   *string   `json:"dateValue,omitempty"`
}

type qbAttribute struct {
	Name  string  `json:"name"`
	Value qbValue `json:"value"`
}

// wire returns the attribute in the official DocumentAttribute form.
func (a qbAttribute) wire() map[string]any {
	value := map[string]any{}
	switch {
	case a.Value.String != nil:
		value["stringValue"] = *a.Value.String
	case a.Value.List != nil:
		list := make([]any, len(*a.Value.List))
		for i, item := range *a.Value.List {
			list[i] = item
		}
		value["stringListValue"] = list
	case a.Value.Long != nil:
		value["longValue"] = *a.Value.Long
	case a.Value.Date != nil:
		value["dateValue"] = *a.Value.Date
	}
	return map[string]any{"name": a.Name, "value": value}
}

// qbIndexARN names an index the way the catalog stores it.
func (q *request) qbIndexARN(appID, indexID string) string {
	return "arn:aws:qbusiness:" + q.region + ":" + q.e.cfg.Account + ":application/" + appID + "/index/" + indexID
}

func (q *request) qbApplicationARN(appID string) string {
	return "arn:aws:qbusiness:" + q.region + ":" + q.e.cfg.Account + ":application/" + appID
}

// qbAuthorizeIndex authorizes the request on the application ARN and then
// on the index ARN: the service authorization reference requires both
// resource types for the document actions, so an explicit Deny on either
// refuses the request before anything is read.
func (q *request) qbAuthorizeIndex(appID, indexID string) (string, error) {
	if err := q.authorize(q.qbApplicationARN(appID)); err != nil {
		return "", err
	}
	indexARN := q.qbIndexARN(appID, indexID)
	return indexARN, q.authorize(indexARN)
}

// qbNotFound carries the members ResourceNotFoundException requires.
func qbNotFound(kind, id, message string) error {
	return &fault{kind: "notfound", message: message, fields: map[string]any{"resourceId": id, "resourceType": kind}}
}

// qbChild reads one index or retriever row of an application, or one data
// source row of an index, in this Region.
func (q *request) qbChild(db querier, kind, parent, id string) (row, error) {
	r, err := scanRow(db.QueryRow("SELECT "+columns+" FROM aws_catalog_resources WHERE service='qbusiness' AND region=? AND kind=? AND parent=? AND id=?", q.region, kind, parent, id))
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, qbNotFound(kind, id, fmt.Sprintf("The %s %s does not exist under %s in this Region.", kind, id, parent))
	}
	return r, err
}

// qbStatus reports the status of an application or index. Both are ACTIVE as
// soon as they are created because nothing is provisioned; rows stored by
// the earlier catalog release say CREATING for the same records and are
// reported ACTIVE.
func qbStatus(document map[string]any) {
	if document["status"] == "CREATING" {
		document["status"] = "ACTIVE"
	}
}

// qbPlainText refuses control characters other than tab, line feed and
// carriage return, so stored text never holds NUL and always reads back.
func qbPlainText(value, at string) error {
	if !utf8.ValidString(value) {
		return invalid("%s must be UTF-8 text.", at)
	}
	for _, r := range value {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0x7f {
			return invalid("%s must not contain control characters.", at)
		}
	}
	return nil
}

// qbParseAttributes validates and normalizes the attributes of one document.
func qbParseAttributes(raw any, at string) ([]qbAttribute, error) {
	list, _ := raw.([]any)
	out := make([]qbAttribute, 0, len(list))
	seen := map[string]bool{}
	for i, item := range list {
		attr, _ := item.(map[string]any)
		name, _ := attr["name"].(string)
		where := fmt.Sprintf("%s[%d]", at, i)
		if seen[name] {
			return nil, invalid("%s repeats the attribute name %s.", where, name)
		}
		seen[name] = true
		value, err := qbParseValue(attr["value"], where+".value")
		if err != nil {
			return nil, err
		}
		if kind, reserved := qbReservedTypes[name]; reserved && qbValueKind(value) != kind {
			return nil, invalid("%s: the reserved attribute %s takes a %s.", where, name, kind)
		}
		if name == "_source_uri" && (value.String == nil || !qbURL.MatchString(*value.String)) {
			return nil, invalid("%s: _source_uri must be a stringValue URL of the form http://, https://, ftp:// or file://, because it is returned as documentUri.", where)
		}
		out = append(out, qbAttribute{Name: name, Value: value})
	}
	return out, nil
}

// qbReservedTypes are the value members of the reserved document attributes,
// read from their descriptions on the Amazon Q Business "Document attributes"
// page: dates "in ISO 8601 format", a list of authors, a view count, and text
// for the rest (_language_code is stated as String).
var qbReservedTypes = map[string]string{
	"_authors": "stringListValue", "_category": "stringValue", "_created_at": "dateValue", "_data_source_id": "stringValue",
	"_data_source_type": "stringValue", "_document_body": "stringValue", "_document_id": "stringValue", "_document_title": "stringValue",
	"_file_type": "stringValue", "_language_code": "stringValue", "_last_updated_at": "dateValue", "_source_uri": "stringValue",
	"_version": "stringValue", "_view_count": "longValue",
}

func qbValueKind(v qbValue) string {
	switch {
	case v.String != nil:
		return "stringValue"
	case v.List != nil:
		return "stringListValue"
	case v.Long != nil:
		return "longValue"
	}
	return "dateValue"
}

// qbParseValue validates one decoded DocumentAttributeValue union; the
// decoder has already checked that exactly one member of the right type is set.
func qbParseValue(raw any, at string) (qbValue, error) {
	value, _ := raw.(map[string]any)
	var out qbValue
	if text, ok := value["stringValue"].(string); ok {
		out.String = &text
		return out, qbPlainText(text, at+".stringValue")
	}
	if items, ok := value["stringListValue"].([]any); ok {
		list := make([]string, len(items))
		for i, item := range items {
			list[i], _ = item.(string)
			if err := qbPlainText(list[i], fmt.Sprintf("%s.stringListValue[%d]", at, i)); err != nil {
				return out, err
			}
		}
		out.List = &list
		return out, nil
	}
	if n, ok := value["longValue"].(int64); ok {
		out.Long = &n
		return out, nil
	}
	t, _ := value["dateValue"].(time.Time)
	t = t.UTC().Truncate(time.Millisecond)
	if t.Year() < 1 || t.Year() > 9999 {
		return out, invalid("%s.dateValue must fall in the years 0001 to 9999 in UTC.", at)
	}
	text := t.Format(time.RFC3339Nano)
	out.Date = &text
	return out, nil
}

type qbDocument struct {
	ID, Title, ContentType, Body string
	Attributes                   []qbAttribute
	// Bucket and Key locate the S3 object that holds the body.
	Bucket, Key string
	// Restricted says that metadata names an access control list, which this
	// service cannot enforce.
	Restricted bool
}

// qbParseDocument validates one decoded Document of the official shape, except
// the content of an S3 object, which setBody takes when it was read.
func qbParseDocument(doc map[string]any, at string) (qbDocument, error) {
	var out qbDocument
	for _, member := range []string{"accessConfiguration", "documentEnrichmentConfiguration", "mediaExtractionConfiguration"} {
		if _, ok := doc[member]; ok {
			return out, invalid("%s.%s is not supported: anonymous applications ingest documents without access control lists, and no enrichment or media extraction runs.", at, member)
		}
	}
	out.ID, _ = doc["id"].(string)
	out.Title, _ = doc["title"].(string)
	out.ContentType, _ = doc["contentType"].(string)
	if !qbTextTypes[out.ContentType] {
		return out, invalid("%s.contentType must be PLAIN_TEXT, MD, CSV or JSON: the simulator has no parser for other document formats.", at)
	}
	if err := qbPlainText(out.Title, at+".title"); err != nil {
		return out, err
	}
	var err error
	if out.Attributes, err = qbParseAttributes(doc["attributes"], at+".attributes"); err != nil {
		return out, err
	}
	content, _ := doc["content"].(map[string]any)
	if content == nil {
		return out, invalid("%s.content is required by the simulator: a document without content has nothing to index.", at)
	}
	if object, ok := content["s3"].(map[string]any); ok {
		out.Bucket, _ = object["bucket"].(string)
		out.Key, _ = object["key"].(string)
		return out, nil
	}
	blob, _ := content["blob"].([]byte)
	return out, out.setBody(blob, at)
}

func (d *qbDocument) setBody(content []byte, at string) error {
	d.Body = strings.TrimPrefix(string(content), "\ufeff")
	return qbPlainText(d.Body, at+".content")
}

// qbBatchPutDocument indexes text documents synchronously: inline ones, and
// S3 objects that the request's role may read.
func qbBatchPutDocument(q *request) (map[string]any, error) {
	appID, _ := q.input["applicationId"].(string)
	indexID, _ := q.input["indexId"].(string)
	role, named := q.input["roleArn"].(string)
	if named && role == "" {
		return nil, invalid("roleArn must name a role.")
	}
	if _, ok := q.input["dataSourceSyncId"]; ok {
		return nil, invalid("dataSourceSyncId is not supported: only S3 data sources are served, and their sync jobs ingest by themselves.")
	}
	raw, _ := q.input["documents"].([]any)
	seen := map[string]bool{}
	docs := make([]qbDocument, len(raw))
	for i, item := range raw {
		at := fmt.Sprintf("documents[%d]", i)
		doc, _ := item.(map[string]any)
		var err error
		if docs[i], err = qbParseDocument(doc, at); err != nil {
			return nil, err
		}
		if seen[docs[i].ID] {
			return nil, invalid("%s repeats a document id of the batch.", at)
		}
		seen[docs[i].ID] = true
		if docs[i].Key != "" && role == "" {
			return nil, invalid("%s.content.s3 needs roleArn, the role that reads the object.", at)
		}
	}
	indexARN, err := q.qbAuthorizeIndex(appID, indexID)
	if err != nil {
		return nil, err
	}
	if role != "" {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.qbChild(tx, "index", appID, indexID); err != nil {
			return err
		}
		left := qbMaxRead
		for i := range docs {
			if docs[i].Key == "" {
				continue
			}
			at := fmt.Sprintf("documents[%d]", i)
			objects, err := q.qbObjects(tx, ComprehendS3Request{Role: role, Bucket: docs[i].Bucket, Key: docs[i].Key, Exact: true, MaxObjects: 1, MaxBytes: left})
			if err != nil {
				return err
			}
			if err := docs[i].setBody(objects[0].Data, at); err != nil {
				return err
			}
			left -= len(objects[0].Data)
			docs[i].Key = ""
		}
		return q.qbWrite(tx, indexARN, "", docs)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"failedDocuments": []any{}}, nil
}

// qbObjects reads S3 objects with a role. A refusal is a validation fault.
func (q *request) qbObjects(tx *sql.Tx, read ComprehendS3Request) ([]ComprehendS3Object, error) {
	if q.e.cfg.QBusinessS3 == nil {
		return nil, invalid("This simulator process serves no local S3 store to read.")
	}
	read.Region = q.region
	objects, err := q.e.cfg.QBusinessS3(q.ctx, tx, read)
	var refused *ComprehendS3Error
	if errors.As(err, &refused) {
		return nil, invalid("%s", refused.Message)
	}
	return objects, err
}

// qbWrite adds or replaces documents and then holds the index to its limits;
// the caller's transaction undoes a refused write. source is the ARN of the
// data source that the documents belong to, if any.
func (q *request) qbWrite(tx *sql.Tx, indexARN, source string, docs []qbDocument) error {
	now := q.now().UnixMilli()
	var next, count, size int64
	if err := tx.QueryRowContext(q.ctx, "SELECT COALESCE(MAX(seq),0)+1 FROM aws_qbusiness_documents WHERE index_arn=?", indexARN).Scan(&next); err != nil {
		return err
	}
	for i, doc := range docs {
		attributes, err := json.Marshal(doc.Attributes)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_qbusiness_documents(index_arn,document_id,seq,title,content_type,body,bytes,attributes,status,created_ms,updated_ms,source_arn,source_key)
			VALUES(?,?,?,NULLIF(?,''),?,?,?,?,'INDEXED',?,?,NULLIF(?,''),NULLIF(?,''))
			ON CONFLICT(index_arn,document_id) DO UPDATE SET title=excluded.title, content_type=excluded.content_type, body=excluded.body,
			bytes=excluded.bytes, attributes=excluded.attributes, status='UPDATED', updated_ms=excluded.updated_ms, source_arn=excluded.source_arn, source_key=excluded.source_key`,
			indexARN, doc.ID, next+int64(i), doc.Title, doc.ContentType, doc.Body, len(doc.Body), string(attributes), now, now, source, doc.Key); err != nil {
			return err
		}
	}
	if err := tx.QueryRowContext(q.ctx, "SELECT COUNT(*), COALESCE(SUM(bytes),0) FROM aws_qbusiness_documents WHERE index_arn=?", indexARN).Scan(&count, &size); err != nil {
		return err
	}
	if count > qbMaxDocuments || size > qbMaxText {
		return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("An index holds at most %d documents and %d MiB of text in the simulator.", qbMaxDocuments, qbMaxText>>20), fields: map[string]any{"resourceId": q.input["indexId"], "resourceType": "index"}}
	}
	return nil
}

// qbBatchDeleteDocument removes documents synchronously. A document that is
// not in the index is reported in failedDocuments with ResourceNotFound.
func qbBatchDeleteDocument(q *request) (map[string]any, error) {
	appID, _ := q.input["applicationId"].(string)
	indexID, _ := q.input["indexId"].(string)
	if _, ok := q.input["dataSourceSyncId"]; ok {
		return nil, invalid("dataSourceSyncId is not supported: only S3 data sources are served, and their sync jobs delete by themselves.")
	}
	indexARN, err := q.qbAuthorizeIndex(appID, indexID)
	if err != nil {
		return nil, err
	}
	failed := []any{}
	err = q.commit(func(tx *sql.Tx) error {
		failed = failed[:0]
		if _, err := q.qbChild(tx, "index", appID, indexID); err != nil {
			return err
		}
		raw, _ := q.input["documents"].([]any)
		for _, item := range raw {
			id, _ := item.(map[string]any)["documentId"].(string)
			result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_qbusiness_documents WHERE index_arn=? AND document_id=?", indexARN, id)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				failed = append(failed, map[string]any{"id": id, "error": map[string]any{"errorCode": "ResourceNotFound", "errorMessage": "The document is not in the index."}})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.qbProject(map[string]any{"failedDocuments": failed})
}

// qbListToken binds a ListDocuments page token to its index.
func qbListToken(indexARN string, seq int64) string {
	sum := sha256.Sum256([]byte("qbusiness-documents:" + indexARN))
	return strconv.FormatInt(seq, 10) + "." + hex.EncodeToString(sum[:8])
}

func qbPageSize(input map[string]any, fallback int64) int64 {
	if n, ok := input["maxResults"].(int64); ok {
		return n
	}
	return fallback
}

// qbListDocuments lists the documents of one index in the order they were
// first added.
func qbListDocuments(q *request) (map[string]any, error) {
	appID, _ := q.input["applicationId"].(string)
	indexID, _ := q.input["indexId"].(string)
	indexARN := q.qbIndexARN(appID, indexID)
	after := int64(0)
	if token, ok := q.input["nextToken"].(string); ok {
		prefix, _, _ := strings.Cut(token, ".")
		n, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil || n <= 0 || token != qbListToken(indexARN, n) {
			return nil, invalid("The nextToken does not belong to this document list.")
		}
		after = n
	}
	if _, err := q.qbAuthorizeIndex(appID, indexID); err != nil {
		return nil, err
	}
	limit := qbPageSize(q.input, qbDefaultListPage)
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.qbChild(tx, "index", appID, indexID); err != nil {
		return nil, err
	}
	out := map[string]any{"documentDetailList": []any{}}
	// Documents added with BatchPutDocument belong to no data source, so a
	// data source filter matches none of them.
	sources, err := json.Marshal(q.input["dataSourceIds"])
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, `SELECT document_id,status,created_ms,updated_ms,seq FROM aws_qbusiness_documents WHERE index_arn=?1 AND seq>?2
		AND (?4='null' OR source_arn IN (SELECT ?1||'/data-source/'||value FROM json_each(?4))) ORDER BY seq LIMIT ?3`, indexARN, after, limit+1, string(sources))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	details := []any{}
	var last int64
	for rows.Next() {
		var id, status string
		var created, updated, seq int64
		if err := rows.Scan(&id, &status, &created, &updated, &seq); err != nil {
			return nil, err
		}
		if int64(len(details)) == limit {
			out["nextToken"] = qbListToken(indexARN, last)
			break
		}
		details = append(details, map[string]any{"documentId": id, "status": status, "createdAt": time.UnixMilli(created).UTC(), "updatedAt": time.UnixMilli(updated).UTC()})
		last = seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["documentDetailList"] = details
	return q.qbProject(out)
}

// qbGetIndex reads the index as the catalog stores it and adds the text
// statistics of the documents it holds.
func qbGetIndex(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	appID, _ := q.input["applicationId"].(string)
	indexID, _ := q.input["indexId"].(string)
	var count, bytes int64
	if err := q.e.store.db.QueryRowContext(q.ctx, "SELECT COUNT(*), COALESCE(SUM(bytes),0) FROM aws_qbusiness_documents WHERE index_arn=?", q.qbIndexARN(appID, indexID)).Scan(&count, &bytes); err != nil {
		return nil, err
	}
	qbStatus(out)
	out["indexStatistics"] = map[string]any{"textDocumentStatistics": map[string]any{"indexedTextDocumentCount": count, "indexedTextBytes": bytes}}
	return out, nil
}

// qbGetApplication reads the application and reports its status as
// qbStatus does for list summaries.
func qbGetApplication(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	qbStatus(out)
	return out, nil
}

// qbProject passes a native output through the official output shape.
func (q *request) qbProject(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode Amazon Q Business output")
	}
	return out.(map[string]any), nil
}
