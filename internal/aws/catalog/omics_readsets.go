package catalog

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"regexp"
	"slices"
	"time"
)

// HealthOmics read sets: StartReadSetImportJob reads gzip FASTQ files from the
// simulator's own S3 store with a role that trusts the service, reads every
// record to count reads and bases and to compute the ETag, and stores the
// files as they were uploaded. StartReadSetExportJob writes them back. A job
// finishes inside the request that starts it: files are read and checked
// without an open transaction, and one transaction stores the job with
// everything it made, so a request that is cut off leaves nothing half done.

const (
	omicsSequenceKind = "sequenceStore"
	omicsReadSetKind  = "readSet"
	omicsImportKind   = "readSetImportJob"
	omicsExportKind   = "readSetExportJob"
	// Simulator bounds, stated in the service Bounds.
	omicsReadSets      = 1000
	omicsReadSetJobs   = 1000
	omicsFileBytes     = 8 << 20   // one source file as uploaded
	omicsJobBytes      = 32 << 20  // the files of one job as uploaded, whether they pass or not
	omicsExpandedBytes = 128 << 20 // what the files of one import job expand to
	omicsContentBytes  = 128 << 20 // the files of every read set
	omicsLineBytes     = 1 << 20
	// How many import and export jobs hold files in memory at once. AWS allows
	// 5 of each; here both share it, which bounds the memory they use.
	omicsJobsAtOnce = 5
)

// The hash of each eTagAlgorithmFamily of a sequence store.
var omicsHashes = map[string]func() hash.Hash{"MD5up": md5.New, "SHA256up": sha256.New, "SHA512up": sha512.New}

// The files of a read set: the source member of the import request, the file
// member of GetReadSet and the name an export gives the file, which is the
// one the user guide shows for an imported FASTQ file.
var omicsReadFiles = [2]struct{ source, file, name string }{
	{"source1", "SOURCE1", "import_source1.fastq.gz"}, {"source2", "SOURCE2", "import_source2.fastq.gz"},
}

// omicsReads is one FASTQ file: its bytes as uploaded and what reading it found.
type omicsReads struct {
	data         []byte
	digest       string
	reads, bases int64
}

// omicsBudget is what is left of the two bounds of an import job. Every file
// that is read counts, so a job of files that fail costs no more than another.
type omicsBudget struct {
	uploaded int
	expanded int64
}

// omicsContext reads until its context ends. gzip asks it for the compressed
// bytes piece by piece, also between empty members, which expand to nothing.
type omicsContext struct {
	ctx context.Context
	r   io.Reader
}

func (c omicsContext) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// omicsFASTQ reads one gzip FASTQ file to its end. budget is how many bytes
// the file may still expand to, and becomes what is left of it. The digest is
// taken over the uncompressed file, as the ETag documentation describes. When
// ctx ends the error says nothing about the file.
func omicsFASTQ(ctx context.Context, data []byte, sum hash.Hash, budget *int64) (omicsReads, error) {
	out := omicsReads{data: data}
	unzipped, err := gzip.NewReader(omicsContext{ctx, bytes.NewReader(data)})
	if err != nil {
		return out, errors.New("The source file is not gzip; a sequence store accepts FASTQ only as gzip.")
	}
	limited := &io.LimitedReader{R: unzipped, N: *budget + 1}
	defer func() { *budget = max(limited.N-1, 0) }()
	lines := bufio.NewReaderSize(limited, omicsLineBytes)
	bases := 0
	for n := 0; ; n++ {
		line, err := lines.ReadSlice('\n')
		record := int64(n/4 + 1)
		switch {
		case limited.N == 0:
			return out, fmt.Errorf("The files of the job expand to more than %d bytes.", omicsExpandedBytes)
		case errors.Is(err, bufio.ErrBufferFull):
			return out, fmt.Errorf("Read %d has a line longer than %d bytes.", record, omicsLineBytes)
		case err != nil && err != io.EOF:
			return out, errors.New("The gzip data of the source file is damaged.")
		case err == io.EOF && len(line) == 0:
			if n == 0 || n%4 != 0 {
				return out, errors.New("The FASTQ file is empty or ends inside a read.")
			}
			out.digest = hex.EncodeToString(sum.Sum(nil))
			return out, nil
		}
		sum.Write(line)
		line = bytes.TrimSuffix(line, []byte("\n"))
		if bytes.HasSuffix(line, []byte("\r")) {
			return out, errors.New("The FASTQ file has CR LF line endings; only LF is supported.")
		}
		switch n % 4 {
		case 0:
			if len(line) < 2 || line[0] != '@' {
				return out, fmt.Errorf("Read %d does not start with @ and a name.", record)
			}
		case 1:
			if slices.ContainsFunc(line, func(c byte) bool { return c != '.' && (c|0x20 < 'a' || c|0x20 > 'z') }) {
				return out, fmt.Errorf("Read %d has characters that are not sequence letters.", record)
			}
			bases = len(line)
		case 2:
			if !bytes.HasPrefix(line, []byte("+")) {
				return out, fmt.Errorf("Read %d has no + line after its sequence.", record)
			}
		case 3:
			if len(line) != bases || slices.ContainsFunc(line, func(c byte) bool { return c < '!' || c > '~' }) {
				return out, fmt.Errorf("Read %d does not have one quality character for each base.", record)
			}
			out.reads++
			out.bases += int64(bases)
		}
	}
}

// ---- Jobs ----

// omicsFinish stores the outcome of a job in the transaction that stores the
// job: it completes the job's document and returns how many of its items
// finished.
type omicsFinish func(tx *sql.Tx, store row, job *row) (int, error)

// omicsReadSetJob runs one import or export job of a sequence store. work does
// everything that reads or checks files, without an open transaction. The files
// stay in memory until the job is stored, so only a few jobs run at once.
func (q *request) omicsReadSetJob(kind string, work func(store row, role string) (omicsFinish, error)) (map[string]any, error) {
	role, err := q.omicsRole()
	if err != nil {
		return nil, err
	}
	storeID, err := q.omicsSequence()
	if err != nil {
		return nil, err
	}
	for _, given := range refItems(q.input, "sources[].tags") {
		if tags, _ := given.(map[string]any); len(tags) > 0 {
			if err := q.authorizeAction("omics:TagResource", q.omicsSequenceARN(storeID)); err != nil {
				return nil, err
			}
			break
		}
	}
	store, err := q.omicsSequenceRow(q.readStore(), storeID)
	if err != nil {
		return nil, err
	}
	if job, err := q.omicsReplay(q.readStore(), kind, store.ID); err != nil {
		return nil, err
	} else if job != nil {
		return q.output(*job, &store), nil
	}
	select {
	case q.e.omicsJobs <- struct{}{}:
		defer func() { <-q.e.omicsJobs }()
	default:
		return nil, &fault{kind: "limit", message: fmt.Sprintf("At most %d read set import and export jobs run at once.", omicsJobsAtOnce)}
	}
	finish, err := work(store, role)
	if err != nil {
		return nil, err
	}
	var job row
	err = q.commit(func(tx *sql.Tx) error {
		store, err := q.omicsSequenceRow(tx, storeID)
		if err != nil {
			return err
		}
		if replayed, err := q.omicsReplay(tx, kind, store.ID); err != nil {
			return err
		} else if replayed != nil {
			job = *replayed
			return nil
		}
		now := omicsTime(q.now())
		if job, err = q.omicsNewRow(tx, kind, store, map[string]any{"roleArn": role, "creationTime": now, "completionTime": now}); err != nil {
			return err
		}
		finished, err := finish(tx, store, &job)
		if err != nil {
			return err
		}
		job.Document["status"] = omicsJobStatus(finished, len(omicsList(q.input["sources"])))
		q.omicsRemember(job.Document)
		if err := q.omicsInsert(tx, store, &job); err != nil {
			return err
		}
		return withinBudget(tx)
	})
	if err != nil {
		return nil, err
	}
	return q.output(job, &store), nil
}

// omicsNewRow is a new child of a sequence store with a free identifier.
func (q *request) omicsNewRow(tx *sql.Tx, kind string, store row, document map[string]any) (row, error) {
	id, err := q.omicsFreshID(tx, kind, store.ID)
	if err != nil {
		return row{}, err
	}
	document["id"], document["sequenceStoreId"] = id, store.ID
	return row{Service: omicsModel, Region: q.region, Kind: kind, Parent: store.ID, ID: id, Name: id,
		ARN: q.formatARN(q.b.spec.resource(kind), id, id, &store), Document: document, Tags: map[string]string{}}, nil
}

// omicsInsert stores a new child within the limit of its kind; the caller
// checks the metadata budget once after its last row.
func (q *request) omicsInsert(tx *sql.Tx, store row, r *row) error {
	if err := admitNewResource(tx, q.b.spec.resource(r.Kind), r, &store); err != nil {
		return err
	}
	return insertUnchecked(tx, *r)
}

func (q *request) omicsSequenceARN(id string) string {
	return q.formatARN(q.b.spec.resource(omicsSequenceKind), id, id, nil)
}

// omicsSequence authorizes the operation on the sequence store it names.
func (q *request) omicsSequence() (string, error) {
	id := dataText(q.input["sequenceStoreId"])
	return id, q.authorize(q.omicsSequenceARN(id))
}

func (q *request) omicsSequenceRow(db querier, id string) (row, error) {
	store, err := findBy(db, omicsModel, q.region, omicsSequenceKind, "", id, "id")
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, omicsMissing("sequence store", id)
	}
	return store, err
}

// omicsSequenceState reports a store that an earlier release left CREATING as
// ACTIVE: it takes read sets now.
func omicsSequenceState(document map[string]any, _ time.Time) {
	if document["status"] == "CREATING" {
		document["status"] = "ACTIVE"
	}
}

// omicsSequenceEmpty refuses deleting a store that holds read sets, as the
// user guide states; its job records leave with it.
func omicsSequenceEmpty(db querier, store row) error {
	var held int
	if err := db.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service=? AND region=? AND kind=? AND parent=?", omicsModel, store.Region, omicsReadSetKind, store.ID).Scan(&held); err != nil {
		return err
	}
	if held > 0 {
		return omicsConflict("A sequence store can be deleted only when it holds no read sets.")
	}
	return nil
}

// omicsSelected reports whether the filter of a read set or job list selects a
// stored document. An empty referenceArn selects read sets without one.
func omicsSelected(input, document map[string]any) bool {
	filter, _ := input["filter"].(map[string]any)
	created, _ := time.Parse(time.RFC3339Nano, dataText(document["creationTime"]))
	for member, want := range filter {
		var selected bool
		switch member {
		case "createdAfter":
			selected = created.After(want.(time.Time))
		case "createdBefore":
			selected = created.Before(want.(time.Time))
		case "generatedFrom":
			selected = lookupPath(document, "sequenceInformation.generatedFrom") == want
		default:
			selected = dataText(document[member]) == want
		}
		if !selected {
			return false
		}
	}
	return true
}

// ---- StartReadSetImportJob ----

type omicsReadSource struct {
	given   map[string]any
	tags    map[string]string
	files   [][2]string // bucket and key
	reads   []omicsReads
	failure string
}

func omicsReadSources(input map[string]any) ([]*omicsReadSource, error) {
	var out []*omicsReadSource
	for _, raw := range omicsList(input["sources"]) {
		given, _ := raw.(map[string]any)
		if given["sourceFileType"] != "FASTQ" {
			return nil, omicsInvalid("sourceFileType %s is not supported by the simulator: it reads only FASTQ.", given["sourceFileType"])
		}
		tags, err := omicsSourceTags(given)
		if err != nil {
			return nil, err
		}
		s := &omicsReadSource{given: given, tags: tags}
		uris, _ := given["sourceFiles"].(map[string]any)
		for _, file := range omicsReadFiles {
			if uri, ok := uris[file.source]; ok {
				bucket, key, err := omicsSourceFile(file.source, dataText(uri))
				if err != nil {
					return nil, err
				}
				s.files = append(s.files, [2]string{bucket, key})
			}
		}
		out = append(out, s)
	}
	return out, nil
}

func omicsImportReadSets(q *request) (map[string]any, error) {
	sources, err := omicsReadSources(q.input)
	if err != nil {
		return nil, err
	}
	if q.e.cfg.OmicsObject == nil {
		return nil, omicsInvalid("This simulator has no local S3 store attached.")
	}
	return q.omicsReadSetJob(omicsImportKind, func(store row, role string) (omicsFinish, error) {
		family := dataText(store.Document["eTagAlgorithmFamily"])
		if omicsHashes[family] == nil {
			family = "MD5up" // the default of a store that records none
		}
		left := omicsBudget{uploaded: omicsJobBytes, expanded: omicsExpandedBytes}
		for _, s := range sources {
			for _, file := range s.files {
				reads, failure, err := q.omicsReadFile(OmicsObjectRequest{Region: q.region, RoleARN: role, Bucket: file[0], Key: file[1], MaxBytes: omicsFileBytes}, omicsHashes[family](), &left)
				if err != nil {
					return nil, err
				}
				if failure != "" {
					s.failure, s.reads = failure, nil
					break
				}
				s.reads = append(s.reads, reads)
			}
		}
		return func(tx *sql.Tx, store row, job *row) (int, error) {
			return q.omicsStoreReadSets(tx, store, job, sources, family)
		}, nil
	})
}

// omicsReadFile reads one source file in its own short transaction and checks
// it after that transaction ended. A refusal of the file is a message. Once the
// job has read its limit, no further file is read.
func (q *request) omicsReadFile(object OmicsObjectRequest, sum hash.Hash, left *omicsBudget) (omicsReads, string, error) {
	over := fmt.Sprintf("The files of the job are larger than %d bytes together, failed ones included.", omicsJobBytes)
	if left.uploaded <= 0 {
		return omicsReads{}, over, nil
	}
	var data []byte
	err := q.commit(func(tx *sql.Tx) error {
		var err error
		data, err = q.e.cfg.OmicsObject(q.ctx, tx, object)
		return err
	})
	var problem *OmicsProblem
	if errors.As(err, &problem) {
		return omicsReads{}, problem.Message, nil
	}
	if err != nil {
		return omicsReads{}, "", err
	}
	if left.uploaded -= len(data); left.uploaded < 0 {
		return omicsReads{}, over, nil
	}
	reads, err := omicsFASTQ(q.ctx, data, sum, &left.expanded)
	if ended := q.ctx.Err(); ended != nil {
		return omicsReads{}, "", ended
	}
	if err != nil {
		return omicsReads{}, err.Error(), nil
	}
	return reads, "", nil
}

// omicsStoreReadSets stores every source that was read as an ACTIVE read set.
func (q *request) omicsStoreReadSets(tx *sql.Tx, store row, job *row, sources []*omicsReadSource, family string) (int, error) {
	items := make([]any, 0, len(sources))
	finished := 0
	for _, s := range sources {
		item := maps.Clone(s.given)
		items = append(items, item)
		if arn := dataText(s.given["referenceArn"]); s.failure == "" && arn != "" {
			if _, err := q.omicsReferenceRow(tx, arn, arn); err != nil {
				var missing *fault
				if !errors.As(err, &missing) {
					return 0, err
				}
				s.failure = "The reference that referenceArn names does not exist in this Region."
			}
		}
		if s.failure != "" {
			item["status"], item["statusMessage"] = "FAILED", omicsMessage(s.failure)
			continue
		}
		id, err := q.omicsStoreReadSet(tx, store, job, s, family)
		if err != nil {
			return 0, err
		}
		item["status"], item["readSetId"] = "FINISHED", id
		finished++
	}
	job.Document["sources"] = items
	var held int64
	if err := tx.QueryRowContext(q.ctx, "SELECT coalesce(sum(length(data)),0) FROM aws_omics_read_set_content").Scan(&held); err != nil {
		return 0, err
	}
	if held > omicsContentBytes {
		return 0, &fault{kind: "limit", message: fmt.Sprintf("The simulator stores at most %d bytes of read set files.", omicsContentBytes)}
	}
	return finished, nil
}

func (q *request) omicsStoreReadSet(tx *sql.Tx, store row, job *row, s *omicsReadSource, family string) (string, error) {
	etag, files := map[string]any{"algorithm": "FASTQ_" + family}, map[string]any{}
	var reads, bases int64
	for i, file := range s.reads {
		etag[omicsReadFiles[i].source], files[omicsReadFiles[i].source] = file.digest, omicsFileInfo(len(file.data))
		reads, bases = reads+file.reads, bases+file.bases
	}
	sequence := map[string]any{"totalReadCount": reads, "totalBaseCount": bases, "alignment": "UNALIGNED"}
	if from, ok := s.given["generatedFrom"]; ok {
		sequence["generatedFrom"] = from
	}
	document := map[string]any{"status": "ACTIVE", "fileType": "FASTQ", "creationTime": job.Document["creationTime"], "creationType": "IMPORT",
		"creationJobId": job.ID, "sequenceInformation": sequence, "etag": etag, "files": files}
	for _, member := range []string{"subjectId", "sampleId", "name", "description", "referenceArn"} {
		if value, ok := s.given[member]; ok {
			document[member] = value
		}
	}
	r, err := q.omicsNewRow(tx, omicsReadSetKind, store, document)
	if err != nil {
		return "", err
	}
	document["arn"], r.Tags = r.ARN, s.tags
	if err := q.omicsInsert(tx, store, &r); err != nil {
		return "", err
	}
	for i, file := range s.reads {
		if err := exactlyOne(tx.ExecContext(q.ctx, "INSERT INTO aws_omics_read_set_content(arn,file,data) VALUES(?,?,?)", r.ARN, omicsReadFiles[i].file, file.data)); err != nil {
			return "", err
		}
	}
	return r.ID, nil
}

// ---- Read sets ----

func omicsGetReadSet(q *request) (map[string]any, error) {
	id, file := dataText(q.input["id"]), "SOURCE1"
	if given := dataText(q.input["file"]); given != "" {
		file = given
	}
	arn := q.omicsSequenceARN(dataText(q.input["sequenceStoreId"])) + "/readSet/" + id
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	data, err := q.omicsReadSetFile(arn, file)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, omicsMissing(file+" file of read set", id)
	}
	if err != nil {
		return nil, err
	}
	if data, err = q.omicsPart(data); err != nil {
		return nil, err
	}
	return map[string]any{"payload": data}, nil
}

func (q *request) omicsReadSetFile(arn, file string) ([]byte, error) {
	var data []byte
	err := q.readStore().QueryRow("SELECT data FROM aws_omics_read_set_content WHERE arn=? AND file=?", arn, file).Scan(&data)
	return data, err
}

func omicsDeleteReadSets(q *request) (map[string]any, error) {
	storeID, err := q.omicsSequence()
	if err != nil {
		return nil, err
	}
	problems := []any{}
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.omicsSequenceRow(tx, storeID); err != nil {
			return err
		}
		ids := omicsList(q.input["ids"])
		for i, id := range ids {
			if slices.Contains(ids[:i], id) {
				continue
			}
			r, err := findBy(tx, omicsModel, q.region, omicsReadSetKind, storeID, dataText(id), "id")
			if errors.Is(err, sql.ErrNoRows) {
				problems = append(problems, map[string]any{"id": id, "code": "ResourceNotFoundException", "message": "The read set does not exist in this sequence store."})
				continue
			}
			if err != nil {
				return err
			}
			if err := deleteRow(tx, r); err != nil {
				return err
			}
			if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_omics_read_set_content WHERE arn=?", r.ARN); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || len(problems) == 0 {
		return map[string]any{}, err
	}
	return map[string]any{"errors": problems}, nil
}

// ---- StartReadSetExportJob ----

// omicsDestination is the documented destination: a bucket, or a prefix in it
// that ends with a slash.
var omicsDestination = regexp.MustCompile(`^s3://([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])(?:/(.+/)?)?$`)

func omicsExportReadSets(q *request) (map[string]any, error) {
	destination := dataText(q.input["destination"])
	match := omicsDestination.FindStringSubmatch(destination)
	if match == nil || len(match[2]) > 1024 {
		return nil, omicsInvalid("destination must be s3://bucket or a prefix in it that ends with a slash.")
	}
	if q.e.cfg.OmicsExport == nil {
		return nil, omicsInvalid("This simulator has no local S3 store attached.")
	}
	return q.omicsReadSetJob(omicsExportKind, func(store row, role string) (omicsFinish, error) {
		// Each read set is written from what is read here, whatever happens to
		// it until the job is stored.
		contents := make([][][]byte, len(omicsList(q.input["sources"])))
		ids := refValues(q.input, "sources[].readSetId")
		total := 0
		for i, id := range ids {
			for _, file := range omicsReadFiles {
				data, err := q.omicsReadSetFile(store.ARN+"/readSet/"+id, file.file)
				if errors.Is(err, sql.ErrNoRows) {
					break
				}
				if err != nil {
					return nil, err
				}
				if total += len(data); total > omicsJobBytes {
					return nil, omicsInvalid("An export job writes at most %d bytes in the simulator.", omicsJobBytes)
				}
				contents[i] = append(contents[i], data)
			}
		}
		return func(tx *sql.Tx, _ row, job *row) (int, error) {
			items := make([]any, 0, len(ids))
			finished := 0
			for i, id := range ids {
				item := map[string]any{"id": id, "status": "FINISHED"}
				refusal := "The read set does not exist in this sequence store."
				for n, data := range contents[i] {
					var err error
					key := match[2] + id + "/" + omicsReadFiles[n].name
					if refusal, err = q.omicsExportFile(tx, OmicsObjectRequest{Region: q.region, RoleARN: role, Bucket: match[1], Key: key}, data); err != nil {
						return 0, err
					}
					if refusal != "" {
						break
					}
				}
				if refusal == "" {
					finished++
				} else {
					item["status"], item["statusMessage"] = "FAILED", omicsMessage(refusal)
				}
				items = append(items, item)
			}
			job.Document["destination"], job.Document["readSets"] = destination, items
			return finished, nil
		}, nil
	})
}

// omicsExportFile writes one file through the savepoint of the shared object
// store, so a refused write leaves nothing behind.
func (q *request) omicsExportFile(tx *sql.Tx, object OmicsObjectRequest, data []byte) (string, error) {
	return B2BIObjects{Write: func(ctx context.Context, tx *sql.Tx, _, _, _ string, data []byte) error {
		return q.e.cfg.OmicsExport(ctx, tx, object, data)
	}}.store(q.ctx, tx, object.Region, object.Bucket, object.Key, data)
}
