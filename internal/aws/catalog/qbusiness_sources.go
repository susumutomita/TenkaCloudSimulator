package catalog

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// qbMaxSyncs is how many sync jobs a data source remembers, a simulator limit.
	qbMaxSyncs = 100
	qbMetadata = ".metadata.json"
	// qbObjectID is the only field that the S3 connector maps to an index field.
	qbObjectID = "s3_document_id"
)

// qbTextFiles are the documented file name extensions of the text types.
var qbTextFiles = map[string]string{".txt": "PLAIN_TEXT", ".md": "MD", ".csv": "CSV", ".json": "JSON"}

// qbAttributeName is the official pattern of DocumentAttributeKey.
var qbAttributeName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]{0,199}$`)

// qbS3Source is the documented S3 configuration template, without the members
// that qbS3Settings refuses as unknown.
type qbS3Source struct {
	Type                    string  `json:"type"`
	SyncMode                string  `json:"syncMode"`
	Version                 *string `json:"version"`
	ConnectionConfiguration struct {
		RepositoryEndpointMetadata struct{ BucketName string } `json:"repositoryEndpointMetadata"`
	} `json:"connectionConfiguration"`
	RepositoryConfigurations struct {
		Document struct {
			FieldMappings []struct {
				IndexFieldName      string `json:"indexFieldName"`
				IndexFieldType      string `json:"indexFieldType"`
				DataSourceFieldName string `json:"dataSourceFieldName"`
			} `json:"fieldMappings"`
		} `json:"document"`
	} `json:"repositoryConfigurations"`
	AdditionalProperties struct {
		InclusionPatterns           []string `json:"inclusionPatterns"`
		ExclusionPatterns           []string `json:"exclusionPatterns"`
		InclusionPrefixes           []string `json:"inclusionPrefixes"`
		ExclusionPrefixes           []string `json:"exclusionPrefixes"`
		AclConfigurationFilePath    string   `json:"aclConfigurationFilePath"`
		MetadataFilesPrefix         string   `json:"metadataFilesPrefix"`
		MaxFileSizeInMegaBytes      string   `json:"maxFileSizeInMegaBytes"`
		EnableDeletionProtection    any      `json:"enableDeletionProtection"`
		DeletionProtectionThreshold string   `json:"deletionProtectionThreshold"`
	} `json:"additionalProperties"`

	metadata             string // the prefix of metadata keys, empty or ending in "/"
	maxBytes, maxDeleted int
}

const qbNotTemplate = "configuration does not follow the Amazon S3 template of Amazon Q Business: "

// qbKnown refuses a member of given that template, which was read from it, does
// not have. encoding/json alone also reads a name in another case.
func qbKnown(given, template any) error {
	switch given := given.(type) {
	case map[string]any:
		members, _ := template.(map[string]any)
		for name, value := range given {
			member, ok := members[name]
			if !ok {
				return invalid(qbNotTemplate+"unknown member %q.", name)
			}
			if err := qbKnown(value, member); err != nil {
				return err
			}
		}
	case []any:
		items, _ := template.([]any)
		for i, value := range given[:min(len(given), len(items))] {
			if err := qbKnown(value, items[i]); err != nil {
				return err
			}
		}
	}
	return nil
}

// qbS3Settings reads a stored or supplied configuration. Every setting that a
// sync job would not honor is refused here, before it is stored.
func qbS3Settings(configuration any) (qbS3Source, error) {
	var s qbS3Source
	raw, err := json.Marshal(configuration)
	if err != nil {
		return s, err
	}
	var mistyped *json.UnmarshalTypeError
	if err := json.Unmarshal(raw, &s); errors.As(err, &mistyped) {
		return s, invalid(qbNotTemplate+"%s cannot be a JSON %s.", cmp.Or(mistyped.Field, "it"), mistyped.Value)
	} else if err != nil {
		return s, err
	}
	var read any
	if raw, err = json.Marshal(s); err == nil {
		err = json.Unmarshal(raw, &read)
	}
	if err == nil {
		err = qbKnown(configuration, read)
	}
	if err != nil {
		return s, err
	}
	more := &s.AdditionalProperties
	bucket := s.ConnectionConfiguration.RepositoryEndpointMetadata.BucketName
	switch {
	case s.Type != "S3":
		return s, invalid("configuration.type must be S3: no other connector is served.")
	case s.Version != nil && *s.Version != "1.0.0" && *s.Version != "2.0.0": // the page states both
		return s, invalid("configuration.version must be 1.0.0 or 2.0.0.")
	case s.SyncMode != "FULL_CRAWL" && s.SyncMode != "FORCED_FULL_CRAWL":
		return s, invalid("configuration.syncMode must be FULL_CRAWL or FORCED_FULL_CRAWL.")
	case !comprehendBucket.MatchString(bucket):
		return s, invalid("configuration.connectionConfiguration.repositoryEndpointMetadata.BucketName must name a bucket.")
	case s.RepositoryConfigurations.Document.FieldMappings == nil:
		return s, invalid("configuration.repositoryConfigurations.document.fieldMappings is required.")
	case len(more.InclusionPatterns)+len(more.ExclusionPatterns) > 0:
		return s, invalid("inclusionPatterns and exclusionPatterns are not supported: AWS documents them both as regular expressions and as glob patterns. Use inclusionPrefixes and exclusionPrefixes.")
	case more.AclConfigurationFilePath != "":
		return s, invalid("aclConfigurationFilePath is not supported: anonymous applications ingest documents without access control lists.")
	}
	mapped := map[string]bool{}
	for _, field := range s.RepositoryConfigurations.Document.FieldMappings {
		if mapped[field.IndexFieldName] || field.DataSourceFieldName != qbObjectID || field.IndexFieldType != "STRING" || !qbAttributeName.MatchString(field.IndexFieldName) || qbReservedTypes[field.IndexFieldName] != "" {
			return s, invalid("A field mapping must map %s, the only field of the S3 connector, to a custom STRING index field that no other mapping names.", qbObjectID)
		}
		mapped[field.IndexFieldName] = true
	}
	for _, prefix := range slices.Concat(more.InclusionPrefixes, more.ExclusionPrefixes, []string{more.MetadataFilesPrefix}) {
		if strings.HasPrefix(prefix, "/") {
			return s, invalid("A prefix is compared with the start of the S3 key: write it without a leading slash.")
		}
	}
	if more.MetadataFilesPrefix != "" {
		s.metadata = strings.TrimSuffix(more.MetadataFilesPrefix, "/") + "/"
	}
	number := func(text, fallback, name string, low, high int) (int, error) {
		if text == "" {
			text = fallback
		}
		n, err := strconv.Atoi(text)
		if err != nil || n < low || n > high {
			return 0, invalid("%s must be a whole number from %d to %d.", name, low, high)
		}
		return n, nil
	}
	megabytes, err := number(more.MaxFileSizeInMegaBytes, "50", "maxFileSizeInMegaBytes", 1, 50)
	if err != nil {
		return s, err
	}
	s.maxBytes = megabytes << 20
	if s.maxDeleted, err = number(more.DeletionProtectionThreshold, "15", "deletionProtectionThreshold", 0, 100); err != nil {
		return s, err
	}
	switch more.EnableDeletionProtection {
	case true, "true":
	case false, "false", nil:
		s.maxDeleted = 100 // documented as no protection
	default:
		return s, invalid("enableDeletionProtection must be true or false.")
	}
	return s, nil
}

// describes returns the key of the document that a metadata file belongs to.
func (s *qbS3Source) describes(key string) (string, bool) {
	name, isMetadata := strings.CutSuffix(key, qbMetadata)
	name, inPlace := strings.CutPrefix(name, s.metadata)
	return name, isMetadata && inPlace
}

// selects reports whether a sync job reads an object: a document that the
// prefixes and the size limit let in, or the metadata file of such a key. The
// size limit does not skip a metadata file, which can restrict its document.
func (s *qbS3Source) selects(key string, size int) bool {
	begins := func(prefix string) bool { return strings.HasPrefix(key, prefix) }
	if name, ok := s.describes(key); ok {
		key, size = name, 0
	} else if strings.HasSuffix(key, qbMetadata) || s.metadata != "" && begins(s.metadata) {
		return false
	}
	more := &s.AdditionalProperties
	return size <= s.maxBytes && (len(more.InclusionPrefixes) == 0 || slices.ContainsFunc(more.InclusionPrefixes, begins)) && !slices.ContainsFunc(more.ExclusionPrefixes, begins)
}

// qbDataSource checks the members of CreateDataSource and UpdateDataSource
// that the official shape leaves open.
func qbDataSource(input map[string]any) error {
	if role, ok := input["roleArn"]; ok && role == "" {
		return Failure("ValidationException", "roleArn must name the role that reads the bucket.")
	}
	for _, member := range []string{"vpcConfiguration", "documentEnrichmentConfiguration", "mediaExtractionConfiguration"} {
		if _, ok := input[member]; ok {
			return Failure("ValidationException", member+" is not supported: a sync job reads the local S3 store and indexes text as given.")
		}
	}
	if schedule, _ := input["syncSchedule"].(string); schedule != "" {
		return Failure("ValidationException", "syncSchedule is not supported: a sync job runs only when StartDataSourceSyncJob is called.")
	}
	if configuration, ok := input["configuration"]; ok {
		_, err := qbS3Settings(configuration)
		return err
	}
	return nil
}

func qbCreateDataSource(input map[string]any) error {
	if _, ok := input["roleArn"]; !ok {
		return Failure("ValidationException", "roleArn is required: an S3 data source reads the bucket with this role.")
	}
	return qbDataSource(input)
}

// qbKeepApplication stores the grandparent, which GetDataSource returns.
func qbKeepApplication(q *request, _ *sql.Tx, r *row) error {
	r.Document["applicationId"] = q.input["applicationId"]
	return nil
}

// qbDeleteBelow deletes the data sources of an application's indexes; the
// catalog's own cascade removes only direct children.
func qbDeleteBelow(q *request, tx *sql.Tx, r *row) error {
	_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_catalog_resources WHERE service='qbusiness' AND kind='dataSource' AND substr(arn,1,length(?1))=?1", r.ARN+"/")
	return err
}

// qbSource authorizes a sync job operation on the three resource types that
// the service authorization reference lists.
func (q *request) qbSource() (indexARN, sourceARN string, err error) {
	appID, _ := q.input["applicationId"].(string)
	indexID, _ := q.input["indexId"].(string)
	sourceID, _ := q.input["dataSourceId"].(string)
	if indexARN, err = q.qbAuthorizeIndex(appID, indexID); err != nil {
		return "", "", err
	}
	sourceARN = indexARN + "/data-source/" + sourceID
	return indexARN, sourceARN, q.authorize(sourceARN)
}

func (q *request) qbSourceRow(tx *sql.Tx) (row, error) {
	appID, _ := q.input["applicationId"].(string)
	indexID, _ := q.input["indexId"].(string)
	sourceID, _ := q.input["dataSourceId"].(string)
	if _, err := q.qbChild(tx, "index", appID, indexID); err != nil {
		return row{}, err
	}
	return q.qbChild(tx, "dataSource", indexID, sourceID)
}

// qbStartSync runs a whole sync job in the request. The documents and the job
// are written in one transaction; a job that cannot finish changes no document
// and is recorded as FAILED with the reason.
func qbStartSync(q *request) (map[string]any, error) {
	indexARN, _, err := q.qbSource()
	if err != nil {
		return nil, err
	}
	id := newID("uuid", "")
	started := q.now().UnixMilli()
	record := func(tx *sql.Tx, source row, status, message string, metrics map[string]string) error {
		counts, err := json.Marshal(metrics)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_qbusiness_syncs SELECT ?1,COALESCE(MAX(seq),0)+1,?2,?3,?4,?5,?6,?7 FROM aws_qbusiness_syncs WHERE source_arn=?1",
			source.ARN, id, started, max(started, q.now().UnixMilli()), status, message, string(counts)); err != nil {
			return err
		}
		_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_qbusiness_syncs WHERE source_arn=?1 AND seq<=(SELECT MAX(seq) FROM aws_qbusiness_syncs WHERE source_arn=?1)-?2", source.ARN, qbMaxSyncs)
		return err
	}
	var refused *fault
	err = q.commit(func(tx *sql.Tx) error {
		source, err := q.qbSourceRow(tx)
		if err != nil {
			return err
		}
		metrics, problems, err := q.qbCrawl(tx, source, indexARN)
		if err != nil {
			errors.As(err, &refused)
			return err
		}
		status := "SUCCEEDED"
		if len(problems) > 0 {
			status = "INCOMPLETE"
		}
		return record(tx, source, status, strings.Join(problems[:min(5, len(problems))], "\n"), metrics)
	})
	if refused != nil {
		err = q.commit(func(tx *sql.Tx) error {
			source, err := q.qbSourceRow(tx)
			if err != nil {
				return err
			}
			return record(tx, source, "FAILED", refused.message, map[string]string{})
		})
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"executionId": id}, nil
}

// qbCrawl makes the documents of a data source what its bucket holds now. It
// returns the job metrics and why each failed document was left out.
func (q *request) qbCrawl(tx *sql.Tx, source row, indexARN string) (map[string]string, []string, error) {
	settings, err := qbS3Settings(source.Document["configuration"])
	if err != nil {
		return nil, nil, err
	}
	role, _ := source.Document["roleArn"].(string)
	bucket := settings.ConnectionConfiguration.RepositoryEndpointMetadata.BucketName
	appID, _ := q.input["applicationId"].(string)
	needs := [][2]string{}
	for _, action := range []string{"qbusiness:BatchPutDocument", "qbusiness:BatchDeleteDocument"} {
		needs = append(needs, [2]string{action, q.qbApplicationARN(appID)}, [2]string{action, indexARN})
	}
	objects, err := q.qbObjects(tx, ComprehendS3Request{Role: role, Bucket: bucket, Select: settings.selects, MaxObjects: 2 * qbMaxDocuments, MaxBytes: qbMaxRead, Needs: needs})
	if err != nil {
		return nil, nil, err
	}
	metadata := map[string][]byte{}
	for _, object := range objects {
		if key, ok := settings.describes(object.Key); ok {
			metadata[key] = object.Data
		}
	}
	stored, err := q.qbIngested(tx, indexARN)
	if err != nil {
		return nil, nil, err
	}
	crawled := map[string]string{} // the document of each key, empty when it failed
	taken, restricted := map[string]bool{}, map[string]bool{}
	problems, changed := []string{}, []qbDocument{}
	added, modified, deleted, withdrawn := 0, 0, []string{}, []string{}
	for _, object := range objects {
		if _, ok := settings.describes(object.Key); ok {
			continue
		}
		doc, err := q.qbObjectDocument(&settings, bucket, object, metadata[object.Key])
		if err == nil && taken[doc.ID] {
			err = invalid("%s: another object of the bucket has the same document id.", object.Key)
		}
		var refused *fault
		if errors.As(err, &refused) {
			crawled[object.Key] = ""
			problems = append(problems, refused.message)
			if doc.Restricted {
				for id, previous := range stored {
					restricted[id] = restricted[id] || previous.doc.Key == object.Key || id == doc.ID
				}
			}
			continue
		} else if err != nil {
			return nil, nil, err
		}
		crawled[object.Key], taken[doc.ID] = doc.ID, true
		previous, exists := stored[doc.ID]
		same, err := previous.same(source.ARN, doc)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case !exists:
			added++
		case same && settings.SyncMode == "FULL_CRAWL":
			continue
		default:
			modified++
		}
		changed = append(changed, doc)
	}
	for id, previous := range stored {
		// A document whose object moved to another key is replaced, not deleted.
		if previous.source != source.ARN || taken[id] {
			continue
		}
		// An object that failed keeps the document that it gave before, unless it
		// failed for an access control list: answers must not use that document.
		if now, present := crawled[previous.doc.Key]; restricted[id] {
			withdrawn = append(withdrawn, id)
		} else if !present || now != "" && now != id {
			deleted = append(deleted, id)
		}
	}
	// The documented deletion safeguard skips the delete phase as a whole.
	if len(deleted) > 0 && 100*len(deleted) > settings.maxDeleted*(len(crawled)+len(deleted)) {
		deleted = nil
	}
	deleted = append(deleted, withdrawn...)
	for _, id := range deleted {
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_qbusiness_documents WHERE index_arn=? AND document_id=?", indexARN, id); err != nil {
			return nil, nil, err
		}
	}
	metrics := map[string]string{"documentsScanned": strconv.Itoa(len(crawled)), "documentsAdded": strconv.Itoa(added), "documentsModified": strconv.Itoa(modified),
		"documentsDeleted": strconv.Itoa(len(deleted)), "documentsFailed": strconv.Itoa(len(problems))}
	return metrics, problems, q.qbWrite(tx, indexARN, source.ARN, changed)
}

// qbIngest is a stored document as a sync job compares it.
type qbIngest struct {
	source, attributes string
	doc                qbDocument
}

func (i qbIngest) same(source string, doc qbDocument) (bool, error) {
	attributes, err := json.Marshal(doc.Attributes)
	return i.source == source && i.doc.Key == doc.Key && i.doc.Title == doc.Title && i.doc.ContentType == doc.ContentType && i.doc.Body == doc.Body && i.attributes == string(attributes), err
}

func (q *request) qbIngested(tx *sql.Tx, indexARN string) (map[string]qbIngest, error) {
	rows, err := tx.QueryContext(q.ctx, "SELECT document_id,COALESCE(title,''),content_type,body,attributes,COALESCE(source_arn,''),COALESCE(source_key,'') FROM aws_qbusiness_documents WHERE index_arn=?", indexARN)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]qbIngest{}
	for rows.Next() {
		var i qbIngest
		if err := rows.Scan(&i.doc.ID, &i.doc.Title, &i.doc.ContentType, &i.doc.Body, &i.attributes, &i.source, &i.doc.Key); err != nil {
			return nil, err
		}
		out[i.doc.ID] = i
	}
	return out, rows.Err()
}

// qbObjectDocument builds the official Document of one S3 object and its
// metadata file, and holds it to the rules of BatchPutDocument.
func (q *request) qbObjectDocument(settings *qbS3Source, bucket string, object ComprehendS3Object, metadata []byte) (qbDocument, error) {
	var file struct {
		DocumentID         string `json:"DocumentId"`
		Title, ContentType string
		Attributes         map[string]any
	}
	if metadata != nil {
		// Unmarshal refuses text after the object, and the decoder keeps numbers.
		var members map[string]any
		decoder := json.NewDecoder(bytes.NewReader(metadata))
		decoder.UseNumber()
		err := json.Unmarshal(metadata, &members)
		for name := range members {
			if strings.EqualFold(name, "AccessControlList") {
				id, _ := members["DocumentId"].(string)
				return qbDocument{ID: id, Restricted: true}, invalid("%s: anonymous applications ingest documents without access control lists.", object.Key)
			}
		}
		if err != nil || members == nil || decoder.Decode(&file) != nil {
			// A file that is not valid JSON may hold an access control list.
			return qbDocument{Restricted: err != nil}, invalid("%s: the metadata file does not follow the documented structure.", object.Key)
		}
		for name, value := range members {
			if value == nil || value == "" || !slices.Contains([]string{"DocumentId", "Title", "ContentType", "Attributes"}, name) {
				return qbDocument{}, invalid("%s: the metadata file has an empty or unknown member %q.", object.Key, name)
			}
		}
	}
	id := file.DocumentID
	if id == "" {
		id = "s3://" + bucket + "/" + object.Key
	}
	kind := file.ContentType
	if kind == "" {
		if kind = qbTextFiles[strings.ToLower(path.Ext(object.Key))]; kind == "" {
			return qbDocument{}, invalid("%s: the simulator indexes only .txt, .md, .csv and .json files.", object.Key)
		}
	}
	attributes := []any{}
	for _, name := range slices.Sorted(maps.Keys(file.Attributes)) {
		value, member := file.Attributes[name], "stringValue"
		list, isList := value.([]any)
		if value == nil || value == "" || isList && len(list) == 0 {
			return qbDocument{}, invalid("%s: the metadata attribute %q has no value.", object.Key, name)
		}
		if _, isNumber := value.(json.Number); isNumber {
			member = "longValue"
		} else if isList {
			member = "stringListValue"
		}
		if qbReservedTypes[name] == "dateValue" {
			member = "dateValue"
		}
		attributes = append(attributes, map[string]any{"name": name, "value": map[string]any{member: value}})
	}
	for _, field := range settings.RepositoryConfigurations.Document.FieldMappings {
		attributes = append(attributes, map[string]any{"name": field.IndexFieldName, "value": map[string]any{"stringValue": id}})
	}
	wire := map[string]any{"id": id, "contentType": kind, "content": map[string]any{"blob": base64.StdEncoding.EncodeToString(object.Data)}}
	if file.Title != "" {
		wire["title"] = file.Title
	}
	if len(attributes) > 0 {
		wire["attributes"] = attributes
	}
	decoded, err := (&decoder{model: q.b.model}).decode("Document", wire, object.Key, 0)
	if err != nil {
		return qbDocument{}, err
	}
	doc, err := qbParseDocument(decoded.(map[string]any), object.Key)
	doc.Key = object.Key
	return doc, err
}

// qbListSyncs lists the jobs of a data source, the newest first.
func qbListSyncs(q *request) (map[string]any, error) {
	_, sourceARN, err := q.qbSource()
	if err != nil {
		return nil, err
	}
	before := int64(1) << 62
	if token, ok := q.input["nextToken"].(string); ok {
		prefix, _, _ := strings.Cut(token, ".")
		if before, err = strconv.ParseInt(prefix, 10, 64); err != nil || token != qbListToken(sourceARN, before) {
			return nil, invalid("The nextToken does not belong to this list of sync jobs.")
		}
	}
	from, to := int64(0), int64(1)<<62
	if t, ok := q.input["startTime"].(time.Time); ok {
		from = t.UnixMilli()
	}
	if t, ok := q.input["endTime"].(time.Time); ok {
		to = t.UnixMilli()
	}
	status, _ := q.input["statusFilter"].(string)
	limit := qbPageSize(q.input, 10)
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := q.qbSourceRow(tx); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(q.ctx, `SELECT seq,execution_id,started_ms,ended_ms,status,message,metrics FROM aws_qbusiness_syncs
		WHERE source_arn=? AND seq<? AND started_ms>=? AND ended_ms<=? AND ?5 IN ('',status) ORDER BY seq DESC LIMIT ?`, sourceARN, before, from, to, status, limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	history := []any{}
	out := map[string]any{}
	var last int64
	for rows.Next() {
		var seq, started, ended int64
		var id, state, message, counts string
		if err := rows.Scan(&seq, &id, &started, &ended, &state, &message, &counts); err != nil {
			return nil, err
		}
		if int64(len(history)) == limit {
			out["nextToken"] = qbListToken(sourceARN, last)
			break
		}
		metrics := map[string]any{}
		if err := json.Unmarshal([]byte(counts), &metrics); err != nil {
			return nil, err
		}
		job := map[string]any{"executionId": id, "status": state, "startTime": time.UnixMilli(started).UTC(), "endTime": time.UnixMilli(ended).UTC(), "metrics": metrics}
		if message != "" {
			if text := []rune(message); len(text) > 2048 {
				message = string(text[:2048])
			}
			job["error"] = map[string]any{"errorCode": "InvalidRequest", "errorMessage": message}
		}
		history, last = append(history, job), seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out["history"] = history
	return q.qbProject(out)
}
