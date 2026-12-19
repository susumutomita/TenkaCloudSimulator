package catalog

import (
	"bytes"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// HealthOmics reference genomes: StartReferenceImportJob reads FASTA files
// from the simulator's own S3 store with a role that trusts the service,
// checks them and stores each as a reference of a reference store, with the
// FASTA index (.fai) it computes. References and import jobs are rows of
// aws_catalog_resources, so the generic tag operations reach references; the
// file bytes live in aws_omics_reference_content beside them. Jobs finish
// inside the request that starts them; nothing runs in the background.

const omicsModel = "omics"

const omicsSchema = `
CREATE TABLE IF NOT EXISTS aws_omics_reference_content(
 arn TEXT PRIMARY KEY,
 region TEXT NOT NULL,
 source BLOB NOT NULL,
 fai BLOB NOT NULL);
`

const (
	omicsReferenceKind = "reference"
	omicsJobKind       = "referenceImportJob"
	omicsStoreKind     = "referenceStore"
	// Documented quotas: "Service quotas and endpoints for AWS HealthOmics".
	omicsReferencesPerStore = 50
	omicsReferenceStores    = 1 // "You can have a single reference store in each AWS account and Region."
	omicsSequenceStores     = 20
	// The part size the user guide's GetReferenceMetadata example shows.
	omicsPartSize = 104857600
	// Simulator bounds, stated in the service Bounds.
	omicsMaxReferenceBytes = 8 << 20
	omicsMaxSequences      = 10000
	omicsStatusMessage     = 127
	omicsDefaultPage       = 100
)

// OmicsObjectRequest asks the trusted bridge for one S3 object, read with the
// permissions of the import role.
type OmicsObjectRequest struct {
	Region, RoleARN, Bucket, Key string
	MaxBytes                     int
}

// OmicsProblem is an expected refusal of the bridge (a role that does not
// trust the service, a missing object, a denied s3:GetObject). Any other
// bridge error is an infrastructure failure.
type OmicsProblem struct{ Message string }

func (p *OmicsProblem) Error() string { return p.Message }

// The FASTA file extensions the user guide lists for reference stores.
var omicsFASTAExtensions = map[string]bool{".fasta": true, ".fa": true, ".fas": true, ".fsa": true, ".faa": true, ".fna": true,
	".ffn": true, ".frn": true, ".mpfa": true, ".seq": true, ".txt": true}

var (
	omicsS3URI    = regexp.MustCompile(`^s3://([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])/(.+)$`)
	omicsRoleARN  = regexp.MustCompile(`^arn:aws:iam::([0-9]{12}):role/(?:[\x21-\x7e]*/)?([A-Za-z0-9+=,.@_-]{1,64})$`)
	omicsSequence = regexp.MustCompile(`^[A-Za-z*-]+$`)
)

func omicsTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z07:00") }

func omicsInvalid(format string, args ...any) error {
	return Failure("ValidationException", fmt.Sprintf(format, args...))
}

func omicsMissing(what, id string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf("The %s %s does not exist.", what, id)}
}

// omicsMessage fits a job status message to the modeled 1 to 127 characters.
func omicsMessage(text string) string {
	if len(text) > omicsStatusMessage {
		text = text[:omicsStatusMessage-3] + "..."
	}
	return text
}

// ---- FASTA ----

// omicsFASTA checks one plain FASTA file and returns its .fai index. Every
// sequence has a unique name and at least one base, and every line of a
// sequence but the last has the same length: the rule samtools faidx states
// for an indexable file.
func omicsFASTA(data []byte) ([]byte, error) {
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		return nil, errors.New("Compressed (bgzip or gzip) FASTA is not supported by the simulator.")
	}
	if len(data) == 0 {
		return nil, errors.New("The FASTA file is empty.")
	}
	if bytes.IndexByte(data, '\r') >= 0 {
		return nil, errors.New("The FASTA file has CR bytes; only LF line endings are supported.")
	}
	var index bytes.Buffer
	names := map[string]bool{}
	type entry struct {
		name                     string
		length, offset           int
		lineBases, lineWidth     int
		lastShort, sawLine, open bool
	}
	var current *entry
	flush := func() error {
		if current == nil {
			return nil
		}
		if current.length == 0 {
			return fmt.Errorf("The sequence %s has no bases.", current.name)
		}
		fmt.Fprintf(&index, "%s\t%d\t%d\t%d\t%d\n", current.name, current.length, current.offset, current.lineBases, current.lineWidth)
		return nil
	}
	offset := 0
	for offset < len(data) {
		end := bytes.IndexByte(data[offset:], '\n')
		next := len(data)
		line := data[offset:]
		if end >= 0 {
			line, next = data[offset:offset+end], offset+end+1
		}
		switch {
		case len(line) > 0 && line[0] == '>':
			if err := flush(); err != nil {
				return nil, err
			}
			fields := strings.Fields(string(line[1:]))
			if len(fields) == 0 {
				return nil, errors.New("A FASTA header has no sequence name.")
			}
			if names[fields[0]] {
				return nil, fmt.Errorf("The sequence name %s is repeated.", fields[0])
			}
			if len(names) == omicsMaxSequences {
				return nil, fmt.Errorf("The FASTA file has more than %d sequences.", omicsMaxSequences)
			}
			names[fields[0]] = true
			current = &entry{name: fields[0], offset: next}
		case len(line) == 0:
			if next < len(data) {
				return nil, errors.New("The FASTA file has an empty line.")
			}
		default:
			if current == nil {
				return nil, errors.New("The FASTA file must start with a > header line.")
			}
			if !omicsSequence.Match(line) {
				return nil, fmt.Errorf("The sequence %s has characters that are not sequence letters.", current.name)
			}
			if current.lastShort || current.sawLine && len(line) > current.lineBases {
				return nil, fmt.Errorf("The sequence %s has lines of different lengths.", current.name)
			}
			if !current.sawLine {
				current.lineBases, current.lineWidth, current.sawLine = len(line), len(line)+1, true
			} else if len(line) < current.lineBases {
				current.lastShort = true
			}
			current.length += len(line)
		}
		offset = next
	}
	if current == nil {
		return nil, errors.New("The FASTA file has no sequence.")
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return index.Bytes(), nil
}

// ---- Rows ----

func (q *request) omicsStoreARN(id string) string {
	return "arn:aws:omics:" + q.region + ":" + q.e.cfg.Account + ":referenceStore/" + id
}

// omicsStore authorizes the operation on the reference store the member
// names and returns its ARN; the store is read in the caller's transaction.
func (q *request) omicsStore(member string) (string, string, error) {
	id := dataText(q.input[member])
	arn := q.omicsStoreARN(id)
	return id, arn, q.authorize(arn)
}

// omicsStoreRow reads the reference store of this Region.
func (q *request) omicsStoreRow(read querier, id string) (row, error) {
	store, err := findBy(read, omicsModel, q.region, omicsStoreKind, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, omicsMissing("reference store", id)
	}
	return store, err
}

// omicsReference authorizes the operation on the reference the input names
// and returns its ARN.
func (q *request) omicsReference() (string, string, error) {
	id := dataText(q.input["id"])
	arn := q.omicsStoreARN(dataText(q.input["referenceStoreId"])) + "/reference/" + id
	return id, arn, q.authorize(arn)
}

// omicsReferenceRow reads one reference of this Region.
func (q *request) omicsReferenceRow(read querier, id, arn string) (row, error) {
	r, err := findARN(read, omicsModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != omicsReferenceKind || r.Region != q.region) {
		return row{}, omicsMissing("reference", id)
	}
	return r, err
}

// ---- StartReferenceImportJob ----

type omicsSource struct {
	file, name, description, bucket, key string
	tags                                 map[string]string
	given                                map[string]any
}

func omicsSources(input map[string]any) ([]omicsSource, error) {
	var out []omicsSource
	for _, raw := range omicsList(input["sources"]) {
		item, _ := raw.(map[string]any)
		file := dataText(item["sourceFile"])
		match := omicsS3URI.FindStringSubmatch(file)
		if match == nil || len(match[2]) > 1024 {
			return nil, omicsInvalid("sourceFile must be an S3 URI such as s3://bucket/key.")
		}
		s := omicsSource{file: file, name: dataText(item["name"]), description: dataText(item["description"]), bucket: match[1], key: match[2], tags: map[string]string{}, given: item}
		if tags, ok := item["tags"].(map[string]any); ok {
			for k, v := range tags {
				s.tags[k] = dataText(v)
			}
			if err := omicsCheckTags(s.tags); err != nil {
				return nil, err
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func omicsControl(r rune) bool { return r < 0x20 || r == 0x7f }

func omicsList(value any) []any {
	items, _ := value.([]any)
	return items
}

// omicsCheckTags refuses control characters in tag keys and values; the
// model bounds only their lengths.
func omicsCheckTags(tags map[string]string) error {
	for k, v := range tags {
		if strings.ContainsFunc(k, omicsControl) || strings.ContainsFunc(v, omicsControl) {
			return omicsInvalid("Tags can't contain control characters.")
		}
	}
	return nil
}

// omicsTagCheck guards the tag operations: import jobs have no ARN in AWS,
// so the row a job is stored as is never a tagging target.
func omicsTagCheck(input map[string]any) error {
	if strings.Contains(dataText(input["resourceArn"]), "/importJob/") {
		return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "The resource " + dataText(input["resourceArn"]) + " does not exist."}
	}
	tags := map[string]string{}
	if given, ok := input["tags"].(map[string]any); ok {
		for k, v := range given {
			tags[k] = dataText(v)
		}
	}
	return omicsCheckTags(tags)
}

// omicsRole parses the import role, which must be a role of this account.
func (q *request) omicsRole() (string, error) {
	role := dataText(q.input["roleArn"])
	match := omicsRoleARN.FindStringSubmatch(role)
	if match == nil || match[1] != q.e.cfg.Account {
		return "", omicsInvalid("roleArn must be an IAM role ARN of account %s.", q.e.cfg.Account)
	}
	return role, nil
}

func omicsStartImport(q *request) (map[string]any, error) {
	sources, err := omicsSources(q.input)
	if err != nil {
		return nil, err
	}
	role, err := q.omicsRole()
	if err != nil {
		return nil, err
	}
	storeID, storeARN, err := q.omicsStore("referenceStoreId")
	if err != nil {
		return nil, err
	}
	// The policy snapshot reads the store's only connection: take it before
	// the transaction. iam:PassRole and, for tagged sources, omics:TagResource
	// are the dependent actions the service authorization reference lists.
	if q.e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("reference import requires a policy snapshot")
	}
	decide, err := q.e.cfg.AuthorizeSnapshot(q.ctx, q.principal)
	if err != nil {
		return nil, err
	}
	if err := q.checkDecision(decide("iam:PassRole", role)); err != nil {
		return nil, err
	}
	for _, s := range sources {
		if len(s.tags) > 0 {
			if err := q.checkDecision(decide("omics:TagResource", storeARN)); err != nil {
				return nil, err
			}
			break
		}
	}
	if q.e.cfg.OmicsObject == nil {
		return nil, omicsInvalid("This simulator has no local S3 store attached.")
	}
	token := dataText(q.input["clientToken"])
	request := fingerprint(q.input, "clientToken")
	var out map[string]any
	err = q.commit(func(tx *sql.Tx) error {
		store, err := q.omicsStoreRow(tx, storeID)
		if err != nil {
			return err
		}
		if token != "" {
			jobs, err := list(tx, omicsModel, q.region, omicsJobKind, store.ID)
			if err != nil {
				return err
			}
			cutoff := q.now().Add(-time.Duration(idempotencyLifetime) * time.Second)
			for _, job := range jobs {
				created, _ := time.Parse(time.RFC3339Nano, dataText(job.Document["creationTime"]))
				if job.Document["clientToken"] != token || !created.After(cutoff) {
					continue
				}
				if job.Document["requestFingerprint"] != request {
					return omicsInvalid("The client token was already used with different parameters.")
				}
				out = omicsJobSummary(job.Document)
				return nil
			}
		}
		count, err := countKind(tx, omicsModel, q.region, omicsReferenceKind, store.ID)
		if err != nil {
			return err
		}
		if count >= omicsReferencesPerStore {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A reference store holds at most %d references.", omicsReferencesPerStore)}
		}
		jobID, err := q.omicsFreshID(tx, omicsJobKind)
		if err != nil {
			return err
		}
		now := omicsTime(q.now())
		items := make([]any, 0, len(sources))
		finished := 0
		for _, s := range sources {
			item := map[string]any{"sourceFile": s.file, "name": s.name}
			if s.description != "" {
				item["description"] = s.description
			}
			if len(s.tags) > 0 {
				item["tags"] = s.given["tags"]
			}
			refID, message, err := q.omicsImportOne(tx, store, jobID, role, s, count, now)
			if err != nil {
				return err
			}
			if message != "" {
				item["status"], item["statusMessage"] = "FAILED", omicsMessage(message)
			} else {
				item["status"], item["referenceId"] = "FINISHED", refID
				finished++
				count++
			}
			items = append(items, item)
		}
		status := "COMPLETED"
		switch {
		case finished == 0:
			status = "FAILED"
		case finished < len(sources):
			status = "COMPLETED_WITH_FAILURES"
		}
		document := map[string]any{"id": jobID, "referenceStoreId": store.ID, "roleArn": role, "status": status,
			"creationTime": now, "completionTime": now, "sources": items}
		if token != "" {
			document["clientToken"], document["requestFingerprint"] = token, request
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		arn := store.ARN + "/importJob/" + jobID
		if err := insertRow(tx, row{Service: omicsModel, Region: q.region, Kind: omicsJobKind, Parent: store.ID, ID: jobID, ARN: arn, Document: document, Tags: map[string]string{}, Seq: seq}); err != nil {
			return err
		}
		out = omicsJobSummary(document)
		return nil
	})
	return out, err
}

func omicsJobSummary(document map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"id", "referenceStoreId", "roleArn", "status", "creationTime", "completionTime"} {
		if v, ok := document[k]; ok {
			out[k] = v
		}
	}
	return out
}

// omicsFreshID draws a numeric identifier no row of the kind holds.
func (q *request) omicsFreshID(tx *sql.Tx, kind string) (string, error) {
	for range 8 {
		id := omicsNumericID(kind, "")
		_, err := findBy(tx, omicsModel, q.region, kind, "", id, "id")
		if errors.Is(err, sql.ErrNoRows) {
			return id, nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("no free HealthOmics identifier")
}

// omicsImportOne reads and stores one source. A refusal of the file is
// returned as a message and stores nothing; other errors fail the request.
func (q *request) omicsImportOne(tx *sql.Tx, store row, jobID, role string, s omicsSource, count int, now string) (string, string, error) {
	if !omicsFASTAExtensions[strings.ToLower(path.Ext(strings.TrimSuffix(s.key, ".gz")))] {
		return "", "The source file does not have a FASTA extension the user guide lists.", nil
	}
	if strings.HasSuffix(s.key, ".gz") {
		return "", "Compressed (bgzip or gzip) FASTA is not supported by the simulator.", nil
	}
	if count >= omicsReferencesPerStore {
		return "", fmt.Sprintf("The reference store already holds %d references.", omicsReferencesPerStore), nil
	}
	data, err := q.e.cfg.OmicsObject(q.ctx, tx, OmicsObjectRequest{Region: q.region, RoleARN: role, Bucket: s.bucket, Key: s.key, MaxBytes: omicsMaxReferenceBytes})
	var problem *OmicsProblem
	if errors.As(err, &problem) {
		return "", problem.Message, nil
	}
	if err != nil {
		return "", "", err
	}
	fai, err := omicsFASTA(data)
	if err != nil {
		return "", err.Error(), nil
	}
	id, err := q.omicsFreshID(tx, omicsReferenceKind)
	if err != nil {
		return "", "", err
	}
	sum := md5.Sum(data)
	arn := store.ARN + "/reference/" + id
	document := map[string]any{"id": id, "arn": arn, "referenceStoreId": store.ID, "md5": hex.EncodeToString(sum[:]), "status": "ACTIVE",
		"name": s.name, "creationTime": now, "updateTime": now, "creationType": "IMPORT", "creationJobId": jobID,
		"files": map[string]any{"source": omicsFileInfo(len(data)), "index": omicsFileInfo(len(fai))}}
	if s.description != "" {
		document["description"] = s.description
	}
	seq, err := nextSeq(tx)
	if err != nil {
		return "", "", err
	}
	if err := insertRow(tx, row{Service: omicsModel, Region: q.region, Kind: omicsReferenceKind, Parent: store.ID, ID: id, Name: s.name, ARN: arn, Document: document, Tags: s.tags, Seq: seq}); err != nil {
		return "", "", err
	}
	if _, err := tx.ExecContext(q.ctx, "INSERT INTO aws_omics_reference_content(arn,region,source,fai) VALUES(?,?,?,?)", arn, q.region, data, fai); err != nil {
		return "", "", err
	}
	return id, "", nil
}

func omicsFileInfo(size int) map[string]any {
	return map[string]any{"totalParts": int64((size + omicsPartSize - 1) / omicsPartSize), "partSize": int64(omicsPartSize), "contentLength": int64(size)}
}

// ---- Jobs ----

func omicsGetImportJob(q *request) (map[string]any, error) {
	storeID, _, err := q.omicsStore("referenceStoreId")
	if err != nil {
		return nil, err
	}
	if _, err := q.omicsStoreRow(q.readStore(), storeID); err != nil {
		return nil, err
	}
	id := dataText(q.input["id"])
	job, err := findBy(q.readStore(), omicsModel, q.region, omicsJobKind, storeID, id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return nil, omicsMissing("import job", id)
	}
	if err != nil {
		return nil, err
	}
	out := omicsJobSummary(job.Document)
	out["sources"] = job.Document["sources"]
	return out, nil
}

// omicsPage pages rows already ordered by Seq with the catalog token form.
func (q *request) omicsPage(rows []row, scope, member string, item func(row) map[string]any) (map[string]any, error) {
	limit := omicsDefaultPage
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = int(n)
	}
	var after int64
	if token := dataText(q.input["nextToken"]); token != "" {
		var valid bool
		if after, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, omicsInvalid("The nextToken is not valid for this request.")
		}
	}
	items := []any{}
	out := map[string]any{}
	for _, r := range rows {
		if r.Seq <= after {
			continue
		}
		if len(items) == limit {
			out["nextToken"] = pageToken(q.op.Name, q.region, scope, after)
			break
		}
		items = append(items, item(r))
		after = r.Seq
	}
	out[member] = items
	return out, nil
}

func omicsFilter(input map[string]any, allowed ...string) (map[string]any, error) {
	filter, _ := input["filter"].(map[string]any)
	for k := range filter {
		if k == "createdAfter" || k == "createdBefore" {
			return nil, omicsInvalid("Filtering by creation time is not supported by the simulator.")
		}
	}
	out := map[string]any{}
	for _, k := range allowed {
		if v, ok := filter[k]; ok {
			out[k] = v
		}
	}
	return out, nil
}

func omicsListImportJobs(q *request) (map[string]any, error) {
	filter, err := omicsFilter(q.input, "status")
	if err != nil {
		return nil, err
	}
	storeID, _, err := q.omicsStore("referenceStoreId")
	if err != nil {
		return nil, err
	}
	if _, err := q.omicsStoreRow(q.readStore(), storeID); err != nil {
		return nil, err
	}
	jobs, err := list(q.readStore(), omicsModel, q.region, omicsJobKind, storeID)
	if err != nil {
		return nil, err
	}
	var kept []row
	for _, job := range jobs {
		if status, ok := filter["status"]; !ok || job.Document["status"] == status {
			kept = append(kept, job)
		}
	}
	return q.omicsPage(kept, storeID+"\x00"+dataText(filter["status"]), "importJobs", func(r row) map[string]any { return omicsJobSummary(r.Document) })
}

// ---- References ----

func omicsReferenceSummary(document map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"id", "arn", "referenceStoreId", "md5", "status", "name", "description", "creationTime", "updateTime"} {
		if v, ok := document[k]; ok {
			out[k] = v
		}
	}
	return out
}

func omicsGetReferenceMetadata(q *request) (map[string]any, error) {
	id, arn, err := q.omicsReference()
	if err != nil {
		return nil, err
	}
	r, err := q.omicsReferenceRow(q.readStore(), id, arn)
	if err != nil {
		return nil, err
	}
	out := omicsReferenceSummary(r.Document)
	for _, k := range []string{"files", "creationType", "creationJobId"} {
		out[k] = r.Document[k]
	}
	return out, nil
}

func omicsListReferences(q *request) (map[string]any, error) {
	filter, err := omicsFilter(q.input, "name", "md5")
	if err != nil {
		return nil, err
	}
	storeID, _, err := q.omicsStore("referenceStoreId")
	if err != nil {
		return nil, err
	}
	if _, err := q.omicsStoreRow(q.readStore(), storeID); err != nil {
		return nil, err
	}
	refs, err := list(q.readStore(), omicsModel, q.region, omicsReferenceKind, storeID)
	if err != nil {
		return nil, err
	}
	var kept []row
	for _, r := range refs {
		if name, ok := filter["name"]; ok && r.Document["name"] != name {
			continue
		}
		if sum, ok := filter["md5"]; ok && r.Document["md5"] != sum {
			continue
		}
		kept = append(kept, r)
	}
	return q.omicsPage(kept, storeID+"\x00"+dataText(filter["name"])+"\x00"+dataText(filter["md5"]), "references", func(r row) map[string]any { return omicsReferenceSummary(r.Document) })
}

func omicsGetReference(q *request) (map[string]any, error) {
	id, arn, err := q.omicsReference()
	if err != nil {
		return nil, err
	}
	column := "source"
	if q.input["file"] == "INDEX" {
		column = "fai"
	}
	// One query reads the reference row and its bytes, so a concurrent delete
	// answers NotFound.
	var data []byte
	err = q.readStore().QueryRow("SELECT c."+column+" FROM aws_omics_reference_content c JOIN aws_catalog_resources r ON r.arn=c.arn WHERE c.arn=? AND c.region=? AND r.service=? AND r.kind=?",
		arn, q.region, omicsModel, omicsReferenceKind).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, omicsMissing("reference", id)
	}
	if err != nil {
		return nil, err
	}
	part, _ := q.input["partNumber"].(int64)
	total := int64((len(data) + omicsPartSize - 1) / omicsPartSize)
	if part > total {
		return nil, Failure("RangeNotSatisfiableException", fmt.Sprintf("The file has %d part(s).", total))
	}
	start := (part - 1) * omicsPartSize
	data = data[start:min(int64(len(data)), start+omicsPartSize)]
	if text := dataText(q.input["range"]); text != "" {
		from, to, ok := omicsRange(text, len(data))
		if !ok {
			return nil, Failure("RangeNotSatisfiableException", "The range "+text+" cannot be served from this part.")
		}
		data = data[from:to]
	}
	return map[string]any{"payload": data}, nil
}

// omicsRange parses one byte range against a part of size bytes: a-b, a- or
// -n. The model's Range pattern allows only digits and punctuation, so the
// HTTP "bytes=" unit never reaches the handler.
func omicsRange(text string, size int) (int, int, bool) {
	if strings.Contains(text, ",") {
		return 0, 0, false
	}
	first, last, ok := strings.Cut(text, "-")
	if !ok {
		return 0, 0, false
	}
	if first == "" {
		n, err := strconv.Atoi(last)
		if err != nil || n <= 0 || size == 0 {
			return 0, 0, false
		}
		return max(0, size-n), size, true
	}
	from, err := strconv.Atoi(first)
	if err != nil || from < 0 || from >= size {
		return 0, 0, false
	}
	to := size - 1
	if last != "" {
		if to, err = strconv.Atoi(last); err != nil || to < from {
			return 0, 0, false
		}
		to = min(to, size-1)
	}
	return from, to + 1, true
}

func omicsDeleteReference(q *request) (map[string]any, error) {
	id, arn, err := q.omicsReference()
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.omicsReferenceRow(tx, id, arn)
		if err != nil {
			return err
		}
		if err := deleteRow(tx, r); err != nil {
			return err
		}
		_, err = tx.ExecContext(q.ctx, "DELETE FROM aws_omics_reference_content WHERE arn=?", arn)
		return err
	})
	return map[string]any{}, err
}

// omicsDeleteStore deletes an empty reference store with its import jobs. The
// user guide states that a reference store can be deleted only when it holds
// no references.
func omicsDeleteStore(q *request) (map[string]any, error) {
	storeID, _, err := q.omicsStore("id")
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		store, err := q.omicsStoreRow(tx, storeID)
		if err != nil {
			return err
		}
		refs, err := countKind(tx, omicsModel, q.region, omicsReferenceKind, store.ID)
		if err != nil {
			return err
		}
		if refs > 0 {
			return &fault{kind: "conflict", code: "ConflictException", message: "A reference store can be deleted only when it holds no references."}
		}
		jobs, err := list(tx, omicsModel, q.region, omicsJobKind, store.ID)
		if err != nil {
			return err
		}
		for _, job := range jobs {
			if err := deleteRow(tx, job); err != nil {
				return err
			}
		}
		return deleteRow(tx, store)
	})
	return map[string]any{}, err
}
