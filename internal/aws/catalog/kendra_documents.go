package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"unicode/utf8"
)

// Amazon Kendra documents added with BatchPutDocument. A document belongs to
// one index row of aws_catalog_resources and goes with it when the index is
// deleted. The text is stored as sent; Query and Retrieve read it back.
const kendraSchema = `
CREATE TABLE IF NOT EXISTS aws_kendra_documents(
 index_arn TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 id TEXT NOT NULL CHECK(length(CAST(id AS BLOB)) BETWEEN 1 AND 8192),
 title TEXT,
 content TEXT NOT NULL,
 bytes INTEGER NOT NULL CHECK(bytes >= 0),
 seq INTEGER NOT NULL,
 indexed_ms INTEGER NOT NULL,
 PRIMARY KEY(index_arn, id));
CREATE INDEX IF NOT EXISTS aws_kendra_documents_seq ON aws_kendra_documents(index_arn, seq);`

// kendraMaxDocuments and kendraMaxIndexBytes are simulator limits per index;
// AWS states only the extracted-text quota (3 GB Developer, 30 GB
// Enterprise), which a local store does not hold. Tests lower them.
var (
	kendraMaxDocuments  = 10000
	kendraMaxIndexBytes = 16 << 20
)

// kendraMaxQueryChars is the documented "Maximum number of characters per
// query text" quota.
const kendraMaxQueryChars = 1000

// kendraIndexARN names the index of the request's IndexId in its Region.
func (q *request) kendraIndexARN(id string) string {
	return "arn:aws:kendra:" + q.region + ":" + q.e.cfg.Account + ":index/" + id
}

// kendraIndex reads the ACTIVE index of the ARN, or the documented errors.
func kendraIndex(db querier, arn, id string) (row, error) {
	r, err := findARN(db, "kendra", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("No index with the ID %s exists in this Region.", id)}
	}
	if err != nil {
		return row{}, err
	}
	if status, _ := r.Document["Status"].(string); status != "ACTIVE" {
		return row{}, &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf("The index %s is %s; documents need an ACTIVE index.", id, status)}
	}
	return r, nil
}

// kendraOperation serves the bound document, query and statistics
// operations. Every one is authorized on the index ARN before anything is
// read, as the service authorization reference lists.
func kendraOperation(q *request) (map[string]any, error) {
	var out map[string]any
	var err error
	switch q.op.Name {
	case "DescribeIndex":
		// The generic read already projects the stored index.
		return q.kendraDescribeIndex()
	case "BatchPutDocument":
		out, err = q.kendraPut()
	case "BatchDeleteDocument":
		out, err = q.kendraDelete()
	case "BatchGetDocumentStatus":
		out, err = q.kendraStatus()
	default: // Query and Retrieve
		out, err = q.kendraSearch()
	}
	if err != nil {
		return nil, err
	}
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	projected, _ := enc.project(q.official.Output, out, 0)
	m, _ := projected.(map[string]any)
	return m, nil
}

// kendraDescribeIndex returns the stored index with the statistics of the
// documents it holds.
func (q *request) kendraDescribeIndex() (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	id, _ := q.input["Id"].(string)
	var count, bytes int64
	if err := q.e.store.db.QueryRowContext(q.ctx, "SELECT count(*), ifnull(sum(bytes),0) FROM aws_kendra_documents WHERE index_arn=?", q.kendraIndexARN(id)).Scan(&count, &bytes); err != nil {
		return nil, err
	}
	stats, _ := out["IndexStatistics"].(map[string]any)
	if stats == nil {
		stats = map[string]any{"FaqStatistics": map[string]any{"IndexedQuestionAnswersCount": 0}}
	}
	stats["TextDocumentStatistics"] = map[string]any{"IndexedTextDocumentsCount": count, "IndexedTextBytes": bytes}
	out["IndexStatistics"] = stats
	return out, nil
}

// kendraRefuse rejects members the simulator does not act on.
func kendraRefuse(input map[string]any, why string, members ...string) error {
	for _, m := range members {
		if _, ok := input[m]; ok {
			return invalid("%s is not supported: %s", m, why)
		}
	}
	return nil
}

// kendraText checks one stored text member: valid UTF-8 without control
// characters other than tab, line feed and carriage return.
func kendraText(member, text string) error {
	if !utf8.ValidString(text) {
		return invalid("%s must be UTF-8 text.", member)
	}
	for _, r := range text {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' || r == 0x7f {
			return invalid("%s must not contain control characters.", member)
		}
	}
	return nil
}

type kendraDocument struct {
	id, content string
	title       sql.NullString
}

func (q *request) kendraPut() (map[string]any, error) {
	indexID, _ := q.input["IndexId"].(string)
	if err := kendraRefuse(q.input, "the simulator reads no Amazon S3 objects and invokes no enrichment Lambda function.", "RoleArn", "CustomDocumentEnrichmentConfiguration"); err != nil {
		return nil, err
	}
	raw, _ := q.input["Documents"].([]any)
	docs := make([]kendraDocument, 0, len(raw))
	seen := map[string]bool{}
	for _, item := range raw {
		d, _ := item.(map[string]any)
		if err := kendraRefuse(d, "documents carry inline PLAIN_TEXT only, without attributes or access control.", "S3Path", "Attributes", "AccessControlList", "HierarchicalAccessControlList", "AccessControlConfigurationId"); err != nil {
			return nil, err
		}
		id, _ := d["Id"].(string)
		if err := kendraText("Document Id", id); err != nil {
			return nil, err
		}
		if seen[id] {
			return nil, invalid("The document ID %s appears twice in one batch.", id)
		}
		seen[id] = true
		if d["ContentType"] != "PLAIN_TEXT" {
			return nil, invalid("The document %s needs ContentType PLAIN_TEXT: the simulator extracts no text from other formats.", id)
		}
		blob, ok := d["Blob"].([]byte)
		if !ok {
			return nil, invalid("The document %s needs a Blob: the simulator ingests inline documents only.", id)
		}
		doc := kendraDocument{id: id, content: string(blob)}
		if err := kendraText("Blob", doc.content); err != nil {
			return nil, err
		}
		if len(kendraTerms(doc.content)) == 0 {
			return nil, invalid("The document %s holds no searchable words.", id)
		}
		if title, ok := d["Title"].(string); ok {
			if err := kendraText("Title", title); err != nil {
				return nil, err
			}
			doc.title = sql.NullString{String: title, Valid: true}
		}
		docs = append(docs, doc)
	}
	arn := q.kendraIndexARN(indexID)
	if err := q.authorizeAction("kendra:BatchPutDocument", arn); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := kendraIndex(tx, arn, indexID); err != nil {
			return err
		}
		var count, total int64
		if err := tx.QueryRow("SELECT count(*), ifnull(sum(bytes),0) FROM aws_kendra_documents WHERE index_arn=?", arn).Scan(&count, &total); err != nil {
			return err
		}
		for _, d := range docs {
			var old int64
			err := tx.QueryRow("SELECT bytes FROM aws_kendra_documents WHERE index_arn=? AND id=?", arn, d.id).Scan(&old)
			if errors.Is(err, sql.ErrNoRows) {
				count++
			} else if err != nil {
				return err
			} else {
				total -= old
			}
			total += int64(len(d.content))
		}
		if count > int64(kendraMaxDocuments) || total > int64(kendraMaxIndexBytes) {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("An index holds at most %d documents and %d bytes of text in the simulator.", kendraMaxDocuments, kendraMaxIndexBytes)}
		}
		for _, d := range docs {
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(`INSERT INTO aws_kendra_documents(index_arn,id,title,content,bytes,seq,indexed_ms) VALUES(?,?,?,?,?,?,?)
ON CONFLICT(index_arn,id) DO UPDATE SET title=excluded.title, content=excluded.content, bytes=excluded.bytes, seq=excluded.seq, indexed_ms=excluded.indexed_ms`,
				arn, d.id, d.title, d.content, len(d.content), seq, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"FailedDocuments": []any{}}, nil
}

func (q *request) kendraDelete() (map[string]any, error) {
	indexID, _ := q.input["IndexId"].(string)
	if err := kendraRefuse(q.input, "the simulator runs no data source sync jobs.", "DataSourceSyncJobMetricTarget"); err != nil {
		return nil, err
	}
	ids, _ := q.input["DocumentIdList"].([]any)
	arn := q.kendraIndexARN(indexID)
	if err := q.authorizeAction("kendra:BatchDeleteDocument", arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		if _, err := kendraIndex(tx, arn, indexID); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.Exec("DELETE FROM aws_kendra_documents WHERE index_arn=? AND id=?", arn, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"FailedDocuments": []any{}}, nil
}

func (q *request) kendraStatus() (map[string]any, error) {
	indexID, _ := q.input["IndexId"].(string)
	infos, _ := q.input["DocumentInfoList"].([]any)
	for _, item := range infos {
		info, _ := item.(map[string]any)
		if err := kendraRefuse(info, "stored documents carry no attributes.", "Attributes"); err != nil {
			return nil, err
		}
	}
	arn := q.kendraIndexARN(indexID)
	if err := q.authorizeAction("kendra:BatchGetDocumentStatus", arn); err != nil {
		return nil, err
	}
	db := mskReader{q.ctx, q.e.store.db}
	if _, err := kendraIndex(db, arn, indexID); err != nil {
		return nil, err
	}
	statuses := []any{}
	for _, item := range infos {
		id, _ := item.(map[string]any)["DocumentId"].(string)
		status := "INDEXED"
		var one int
		err := db.QueryRow("SELECT 1 FROM aws_kendra_documents WHERE index_arn=? AND id=?", arn, id).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			status = "NOT_FOUND"
		} else if err != nil {
			return nil, err
		}
		statuses = append(statuses, map[string]any{"DocumentId": id, "DocumentStatus": status})
	}
	return map[string]any{"DocumentStatusList": statuses, "Errors": []any{}}, nil
}

// kendraPassRole checks iam:PassRole on the role CreateIndex, UpdateIndex,
// CreateDataSource and UpdateDataSource name, the dependent action the
// service authorization reference lists for them. The iam:PassedToService
// condition key is not evaluated.
func (q *request) kendraPassRole() error {
	switch q.op.Name {
	case "CreateIndex", "UpdateIndex", "CreateDataSource", "UpdateDataSource":
		if role, ok := q.input["RoleArn"].(string); ok {
			return q.authorizeAction("iam:PassRole", role)
		}
	}
	return nil
}
