package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// AWS HealthImaging import jobs and image sets. A job reads DICOM P10
// objects from the local S3 store with its data access role, keeps the
// normalized metadata of the instances it can read, groups them into image
// sets and writes its result files back to S3, all in the request that starts
// it. Pixel data is never stored or decoded.

const (
	miModel = "medical-imaging"
	// miMaxFiles bounds the objects one import job reads (a simulator choice).
	miMaxFiles = 200
	// miMaxImageSets bounds the image sets of one data store (a simulator choice).
	miMaxImageSets = 1000
	// miActiveAfter is how long a new data store stays CREATING on the engine
	// clock (a simulator choice; AWS gives no duration).
	miActiveAfter = time.Second
)

// miRegions are the Regions of the HealthImaging endpoints page.
var miRegions = map[string]bool{"us-east-1": true, "us-west-2": true, "ap-southeast-2": true, "eu-west-1": true, "eu-west-2": true}

// MedicalImagingObject is one current S3 object an import job reads.
type MedicalImagingObject struct {
	Key  string
	Data []byte
}

// MedicalImagingObjects is the trusted local S3 and IAM bridge for the jobs of
// one service: HealthImaging imports, HealthLake imports and exports. Every
// function runs in the caller's transaction.
type MedicalImagingObjects struct {
	// Role resolves an existing local IAM role that trusts the service and
	// returns its identity policy evaluator, or ErrMedicalImagingRole.
	Role func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	// Bucket reports ErrMedicalImagingBucket for a bucket the store lacks or
	// that is in another Region.
	Bucket func(ctx context.Context, tx *sql.Tx, bucket, region string) error
	// List returns up to limit+1 current objects under prefix, ordered by key.
	List func(ctx context.Context, tx *sql.Tx, bucket, prefix string, limit int) ([]MedicalImagingObject, error)
	// Write stores a new current object, or ErrMedicalImagingStorage when the
	// store refuses it.
	Write func(ctx context.Context, tx *sql.Tx, bucket, key, contentType string, data []byte) error
}

var (
	ErrMedicalImagingRole    = errors.New("the data access role is not a local role that trusts the service")
	ErrMedicalImagingBucket  = errors.New("the bucket does not exist in the data store's Region")
	ErrMedicalImagingStorage = errors.New("the S3 store refused the job output")
)

const miSchema = `CREATE TABLE IF NOT EXISTS aws_mi_jobs(
 region TEXT NOT NULL, datastore TEXT NOT NULL, id TEXT NOT NULL, seq INTEGER NOT NULL, name TEXT NOT NULL,
 status TEXT NOT NULL CHECK(status IN ('COMPLETED','FAILED')), role TEXT NOT NULL, input TEXT NOT NULL, output TEXT NOT NULL,
 submitted TEXT NOT NULL, message TEXT, PRIMARY KEY(region, datastore, id));
CREATE TABLE IF NOT EXISTS aws_mi_versions(
 arn TEXT NOT NULL, version INTEGER NOT NULL CHECK(version > 0), metadata TEXT NOT NULL,
 workflow TEXT NOT NULL, created TEXT NOT NULL, updated TEXT NOT NULL, forced INTEGER NOT NULL DEFAULT 0, message TEXT,
 PRIMARY KEY(arn, version));`

func miInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "ValidationException", message: fmt.Sprintf(format, args...)}
}

func miConflict(format string, args ...any) error {
	return &fault{kind: "conflict", code: "ConflictException", message: fmt.Sprintf(format, args...)}
}

func miNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

func miNewID() string {
	b := make([]byte, 16)
	// crypto/rand.Read never returns an error; it aborts the process instead.
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (q *request) miDatastoreARN(id string) string {
	return fmt.Sprintf("arn:aws:medical-imaging:%s:%s:datastore/%s", q.region, q.e.cfg.Account, id)
}

func (q *request) miImageSetARN(datastore, id string) string {
	return q.miDatastoreARN(datastore) + "/imageset/" + id
}

// miDatastoreStatus evaluates the stored status on the engine clock: a data
// store reads CREATING for miActiveAfter and ACTIVE afterwards.
func miDatastoreStatus(doc map[string]any, now time.Time) {
	created, err := time.Parse(time.RFC3339Nano, dataText(doc["createdAt"]))
	if doc["datastoreStatus"] == "CREATING" && err == nil && !now.Before(created.Add(miActiveAfter)) {
		doc["datastoreStatus"] = "ACTIVE"
	}
}

// miDatastore authorizes the operation on the data store ARN and returns the
// stored data store. A missing one is ResourceNotFoundException after the
// authorization, so a denied caller learns nothing.
func (q *request) miDatastore(db querier, id string) (row, error) {
	arn := q.miDatastoreARN(id)
	if err := q.authorize(arn); err != nil {
		return row{}, err
	}
	r, err := findARN(db, miModel, arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, miNotFound("Data store %s does not exist.", id)
	}
	return r, err
}

func (q *request) miEncode(value map[string]any) (map[string]any, error) {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid HealthImaging output")
	}
	return out.(map[string]any), nil
}

// miPage returns one page of items and the token of the next page. A token
// names the offset and the request scope that issued it.
func miPage[T any](items []T, input map[string]any, scope string, defaultPage int) ([]T, string, error) {
	limit := defaultPage
	if n, ok := input["maxResults"].(int64); ok {
		limit = int(n)
	}
	offset := 0
	if token, ok := input["nextToken"].(string); ok {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		head, tail, cut := strings.Cut(string(raw), ":")
		if err != nil || !cut || tail != scope || fmt.Sprint(atoiOr(head, -1)) != head || atoiOr(head, -1) < 1 || atoiOr(head, -1) > len(items) {
			return nil, "", miInvalid("The pagination token is invalid.")
		}
		offset = atoiOr(head, -1)
	}
	end := min(offset+limit, len(items))
	next := ""
	if end < len(items) {
		next = base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprint(end) + ":" + scope))
	}
	return items[offset:end], next, nil
}

func atoiOr(s string, fallback int) int {
	n := 0
	if s == "" || len(s) > 9 {
		return fallback
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return fallback
		}
		n = n*10 + int(c-'0')
	}
	return n
}

// ---- import jobs ----

// miCheckStart refuses members the simulator would otherwise ignore.
func miCheckStart(input map[string]any) error {
	if owner, ok := input["inputOwnerAccountId"].(string); ok && owner != "000000000000" {
		return miInvalid("Cross-account import is not supported: the input bucket must belong to the simulator account.")
	}
	return nil
}

// miTagKeyRune is the class of the model's TagKey pattern
// (?!aws:)[a-zA-Z+-=._:/]+, where +-= is the range '+' to '='
// (+ , - . / 0-9 : ; < =). RE2 cannot compile the lookahead, so the generic
// validator drops the whole pattern; it is applied here.
func miTagKeyRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '+' && r <= '=' || r == '.' || r == '_' || r == ':' || r == '/'
}

// miCheckTags applies the TagKey pattern and refuses U+0000 in tag values.
// Removing a tag is not checked, so a key stored earlier stays removable.
func miCheckTags(input map[string]any) error {
	tags, _ := input["tags"].(map[string]any)
	for key, value := range tags {
		if strings.HasPrefix(key, "aws:") {
			return miInvalid("Tag keys must not start with aws:.")
		}
		for _, r := range key {
			if !miTagKeyRune(r) {
				return miInvalid("Tag key %q does not match the pattern [a-zA-Z+-=._:/]+.", key)
			}
		}
		if text, _ := value.(string); strings.ContainsRune(text, 0) {
			return miInvalid("Tag values must not contain U+0000.")
		}
	}
	return nil
}

// miS3 splits an s3:// URI of the model's pattern into bucket and prefix.
func miS3(uri string) (string, string) {
	bucket, prefix, _ := strings.Cut(strings.TrimPrefix(uri, "s3://"), "/")
	return bucket, prefix
}

type miOutcome struct {
	key    string
	result map[string]any
}

func miStart(q *request) (map[string]any, error) {
	datastore := q.input["datastoreId"].(string)
	role := q.input["dataAccessRoleArn"].(string)
	if err := q.authorize(q.miDatastoreARN(datastore)); err != nil {
		return nil, err
	}
	// The service authorization reference lists iam:PassRole as an authorized
	// action of StartDICOMImportJob.
	if err := q.authorizeAction("iam:PassRole", role); err != nil {
		return nil, err
	}
	token := q.input["clientToken"].(string)
	sum := fingerprint(q.input, "clientToken")
	var jobID, submitted string
	err := q.commit(func(tx *sql.Tx) error {
		var previous string
		err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
			miModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &jobID)
		switch {
		case err == nil && previous != sum:
			return miConflict("The client token was already used with different parameters.")
		case err == nil:
			return tx.QueryRow("SELECT submitted FROM aws_mi_jobs WHERE region=? AND datastore=? AND id=?", q.region, datastore, jobID).Scan(&submitted)
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		ds, err := findARN(tx, miModel, q.miDatastoreARN(datastore))
		if errors.Is(err, sql.ErrNoRows) {
			return miNotFound("Data store %s does not exist.", datastore)
		}
		if err != nil {
			return err
		}
		doc := ibClone(ds.Document)
		miDatastoreStatus(doc, q.now())
		if doc["datastoreStatus"] != "ACTIVE" {
			return miConflict("Data store %s is %s, not ACTIVE.", datastore, doc["datastoreStatus"])
		}
		jobID, submitted = miNewID(), q.now().Format(time.RFC3339Nano)
		status, message, err := q.miRun(tx, ds, jobID)
		if err != nil {
			return err
		}
		var seq int64
		if seq, err = nextSeq(tx); err != nil {
			return err
		}
		name, _ := q.input["jobName"].(string)
		if name == "" {
			name = jobID
		}
		if err := exactlyOne(tx.Exec("INSERT INTO aws_mi_jobs VALUES(?,?,?,?,?,?,?,?,?,?,?)", q.region, datastore, jobID, seq, name, status, role,
			q.input["inputS3Uri"], q.input["outputS3Uri"], submitted, nullText(message))); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
			return err
		}
		var rows int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&rows); err != nil {
			return err
		}
		if rows >= maxIdempotencyRows {
			return &fault{kind: "limit", code: "ServiceQuotaExceededException", message: "The simulator client-token budget is exhausted."}
		}
		return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", miModel, q.region, q.op.Name, token, sum, jobID, q.now().Unix()))
	})
	if err != nil {
		return nil, err
	}
	return q.miEncode(map[string]any{"datastoreId": datastore, "jobId": jobID, "jobStatus": "SUBMITTED", "submittedAt": submitted})
}

func nullText(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

// miRun performs the import in tx. A problem with the role, the buckets or
// the output answers FAILED with a message and leaves no image set and no
// output; a problem with one input file is reported in failure.ndjson.
func (q *request) miRun(tx *sql.Tx, ds row, jobID string) (string, string, error) {
	bridge := q.e.cfg.MedicalImagingS3
	if bridge == nil {
		return "FAILED", "The simulator has no local S3 store for import jobs.", nil
	}
	ctx := q.ctx
	allowed, err := bridge.Role(ctx, tx, q.input["dataAccessRoleArn"].(string))
	if errors.Is(err, ErrMedicalImagingRole) {
		return "FAILED", "The data access role is not a role of this account that trusts medical-imaging.amazonaws.com.", nil
	}
	if err != nil {
		return "", "", err
	}
	inBucket, inPrefix := miS3(q.input["inputS3Uri"].(string))
	outBucket, outPrefix := miS3(q.input["outputS3Uri"].(string))
	for _, bucket := range []string{inBucket, outBucket} {
		if err := bridge.Bucket(ctx, tx, bucket, q.region); errors.Is(err, ErrMedicalImagingBucket) {
			return "FAILED", fmt.Sprintf("Bucket %s does not exist in %s.", bucket, q.region), nil
		} else if err != nil {
			return "", "", err
		}
	}
	if !allowed("s3:ListBucket", "arn:aws:s3:::"+inBucket) {
		return "FAILED", "The data access role may not list bucket " + inBucket + ".", nil
	}
	objects, err := bridge.List(ctx, tx, inBucket, inPrefix, miMaxFiles)
	if err != nil {
		return "", "", err
	}
	if len(objects) > miMaxFiles {
		return "FAILED", fmt.Sprintf("The input holds more than %d objects, the simulator's limit for one import job.", miMaxFiles), nil
	}
	if !strings.HasSuffix(outPrefix, "/") && outPrefix != "" {
		outPrefix += "/"
	}
	jobPrefix := outPrefix + ds.ID + "-DicomImport-" + jobID + "/"
	if _, err := tx.Exec("SAVEPOINT mi_import"); err != nil {
		return "", "", err
	}
	status, message, err := q.miImport(tx, ds, jobID, allowed, inBucket, inPrefix, objects, outBucket, jobPrefix)
	if err != nil || status == "FAILED" {
		if _, rerr := tx.Exec("ROLLBACK TO mi_import"); rerr != nil {
			return "", "", rerr
		}
	}
	if _, rerr := tx.Exec("RELEASE mi_import"); rerr != nil {
		return "", "", rerr
	}
	return status, message, err
}

func (q *request) miImport(tx *sql.Tx, ds row, jobID string, allowed func(string, string) bool, inBucket, inPrefix string,
	objects []MedicalImagingObject, outBucket, jobPrefix string) (string, string, error) {
	var parsed []miParsed
	var failures []miOutcome
	for _, o := range objects {
		if strings.HasSuffix(o.Key, "/") {
			continue
		}
		if !allowed("s3:GetObject", "arn:aws:s3:::"+inBucket+"/"+o.Key) {
			return "FAILED", "The data access role may not read s3://" + inBucket + "/" + o.Key + ".", nil
		}
		data, err := miParse(o.Data)
		var fe *miFileError
		if errors.As(err, &fe) {
			failures = append(failures, miOutcome{o.Key, map[string]any{"exception": map[string]any{"exceptionType": "ValidationException", "message": fe.message}}})
			continue
		}
		parsed = append(parsed, miParsed{key: o.Key, data: data})
	}
	successes, summaries, err := q.miOrganize(tx, ds, parsed)
	if err != nil {
		return "", "", err
	}
	manifest := map[string]any{"jobSummary": map[string]any{
		"jobId": jobID, "datastoreId": ds.ID, "inputS3Uri": q.input["inputS3Uri"],
		"outputS3Uri":                    "s3://" + outBucket + "/" + jobPrefix,
		"successOutputS3Uri":             "s3://" + outBucket + "/" + jobPrefix + "SUCCESS/",
		"failureOutputS3Uri":             "s3://" + outBucket + "/" + jobPrefix + "FAILURE/",
		"numberOfScannedFiles":           len(parsed) + len(failures),
		"numberOfImportedFiles":          len(parsed),
		"numberOfFilesWithCustomerError": len(failures),
		"numberOfFilesWithServerError":   0,
		"numberOfGeneratedImageSets":     len(summaries),
		"imageSetsSummary":               summaries,
	}}
	body, _ := json.Marshal(manifest)
	files := []struct {
		key   string
		data  []byte
		media string
	}{{jobPrefix + "job-output-manifest.json", body, "application/json"}}
	if len(successes) > 0 {
		files = append(files, struct {
			key   string
			data  []byte
			media string
		}{jobPrefix + "SUCCESS/success.ndjson", miNDJSON(successes), "application/x-ndjson"})
	}
	if len(failures) > 0 {
		files = append(files, struct {
			key   string
			data  []byte
			media string
		}{jobPrefix + "FAILURE/failure.ndjson", miNDJSON(failures), "application/x-ndjson"})
	}
	for _, f := range files {
		if !allowed("s3:PutObject", "arn:aws:s3:::"+outBucket+"/"+f.key) {
			return "FAILED", "The data access role may not write s3://" + outBucket + "/" + f.key + ".", nil
		}
		err := q.e.cfg.MedicalImagingS3.Write(q.ctx, tx, outBucket, f.key, f.media, f.data)
		if errors.Is(err, ErrMedicalImagingStorage) {
			return "FAILED", "The S3 store refused the job output " + f.key + ".", nil
		}
		if err != nil {
			return "", "", err
		}
	}
	return "COMPLETED", "", nil
}

func miNDJSON(lines []miOutcome) []byte {
	var buf bytes.Buffer
	for _, l := range lines {
		record := map[string]any{"inputFile": l.key}
		for k, v := range l.result {
			record[k] = v
		}
		line, _ := json.Marshal(record)
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

type miParsed struct {
	key  string
	data miInstanceData
}

// miSame reports whether two instances agree on every kept patient, study
// and series element, which is what lets them share an image set.
func miSame(a, b miInstanceData) bool {
	for level := miPatient; level <= miSeries; level++ {
		x, _ := json.Marshal(a.Levels[level])
		y, _ := json.Marshal(b.Levels[level])
		if !bytes.Equal(x, y) {
			return false
		}
	}
	return true
}

// miOrganize groups the parsed instances into image sets. Instances of one
// study and series that agree on their patient, study and series elements
// share an image set. A group joins the primary image set of its series when
// they agree; a group that conflicts with it becomes a non-primary image set;
// a series without a primary image set gets a new primary one.
func (q *request) miOrganize(tx *sql.Tx, ds row, parsed []miParsed) ([]miOutcome, []map[string]any, error) {
	type group struct {
		first miInstanceData
		items []miParsed
	}
	var groups []*group
	for _, p := range parsed {
		var target *group
		for _, g := range groups {
			if g.first.text(miStudy, "StudyInstanceUID") == p.data.text(miStudy, "StudyInstanceUID") &&
				g.first.text(miSeries, "SeriesInstanceUID") == p.data.text(miSeries, "SeriesInstanceUID") && miSame(g.first, p.data) {
				target = g
				break
			}
		}
		if target == nil {
			target = &group{first: p.data}
			groups = append(groups, target)
		}
		target.items = append(target.items, p)
	}
	existing, err := list(tx, miModel, q.region, "imageSet", ds.ID)
	if err != nil {
		return nil, nil, err
	}
	var successes []miOutcome
	var summaries []map[string]any
	for _, g := range groups {
		study, series := g.first.text(miStudy, "StudyInstanceUID"), g.first.text(miSeries, "SeriesInstanceUID")
		var primary *row
		for i := range existing {
			d := existing[i].Document
			if d["isPrimary"] == true && d["studyInstanceUID"] == study && d["seriesInstanceUID"] == series {
				primary = &existing[i]
			}
		}
		var id string
		isPrimary := true
		if primary != nil {
			current, err := q.miMetadata(tx, *primary, 0)
			if err != nil {
				return nil, nil, err
			}
			if miAgrees(current, g.first) {
				meta := miAddInstances(current, g.items)
				if err := q.miNewVersion(tx, primary, meta, "IMPORTED", false); err != nil {
					return nil, nil, err
				}
				id = primary.ID
			} else {
				isPrimary = false
			}
		}
		if id == "" {
			created, err := q.miCreateImageSet(tx, ds, g.first, g.items, isPrimary)
			if err != nil {
				return nil, nil, err
			}
			id = created.ID
			existing = append(existing, created)
		}
		for _, item := range g.items {
			successes = append(successes, miOutcome{item.key, map[string]any{"importResponse": map[string]any{"imageSetId": id, "isPrimary": isPrimary}}})
		}
		summaries = append(summaries, map[string]any{"imageSetId": id, "numberOfMatchedSOPInstances": len(g.items)})
	}
	return successes, summaries, nil
}

// ---- normalized metadata ----

// miMetadataDoc builds the normalized metadata of a new image set.
func miMetadataDoc(datastore, imageSet string, first miInstanceData, items []miParsed) map[string]any {
	series := map[string]any{"DICOM": first.Levels[miSeries], "Instances": map[string]any{}}
	study := map[string]any{"DICOM": first.Levels[miStudy], "Series": map[string]any{first.text(miSeries, "SeriesInstanceUID"): series}}
	doc := map[string]any{"SchemaVersion": "1.1", "DatastoreID": datastore, "ImageSetID": imageSet,
		"Patient": map[string]any{"DICOM": first.Levels[miPatient]}, "Study": study}
	return miAddInstances(doc, items)
}

// miAddInstances returns doc with the instances added; an instance that is
// already present is replaced by the newer copy.
func miAddInstances(doc map[string]any, items []miParsed) map[string]any {
	out := miDeepCopy(doc)
	for _, item := range items {
		series := out["Study"].(map[string]any)["Series"].(map[string]any)[item.data.text(miSeries, "SeriesInstanceUID")].(map[string]any)
		series["Instances"].(map[string]any)[item.data.text(miInstance, "SOPInstanceUID")] = map[string]any{"DICOM": item.data.Levels[miInstance]}
	}
	return out
}

// miAgrees compares a stored image set's metadata with a new instance.
func miAgrees(doc map[string]any, instance miInstanceData) bool {
	// The image set holds the series: it was found by its series UID.
	series := miMap(miMap(miMap(doc["Study"])["Series"])[instance.text(miSeries, "SeriesInstanceUID")])
	stored := miInstanceData{Levels: [4]map[string]any{
		miMap(doc["Patient"].(map[string]any)["DICOM"]), miMap(doc["Study"].(map[string]any)["DICOM"]), miMap(series["DICOM"]), {}}}
	return miSame(stored, instance)
}

func miMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

func miDeepCopy(v map[string]any) map[string]any {
	raw, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return miNormalizeNumbers(out).(map[string]any)
}

// miNormalizeNumbers turns JSON numbers back into int64 where they are
// integral, so copies compare equal with freshly parsed instances.
func miNormalizeNumbers(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = miNormalizeNumbers(x)
		}
	case float64:
		if t == float64(int64(t)) {
			return int64(t)
		}
	}
	return v
}

// miSearchKeys are the stored members of an image set row that SearchImageSets
// filters, sorts and reports, derived from the current version's metadata.
func miSearchKeys(doc map[string]any) map[string]any {
	patient := miMap(miMap(doc["Patient"])["DICOM"])
	studyLevel := miMap(doc["Study"])
	study := miMap(studyLevel["DICOM"])
	keys := map[string]any{"patientID": patient["PatientID"], "patientName": patient["PatientName"], "patientBirthDate": patient["PatientBirthDate"],
		"patientSex": patient["PatientSex"], "studyInstanceUID": study["StudyInstanceUID"], "studyID": study["StudyID"],
		"studyDescription": study["StudyDescription"], "accessionNumber": study["AccessionNumber"], "studyDate": study["StudyDate"], "studyTime": study["StudyTime"]}
	series := miMap(studyLevel["Series"])
	uids := make([]string, 0, len(series))
	for uid := range series {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	if len(uids) > 0 {
		s := miMap(miMap(series[uids[0]])["DICOM"])
		keys["seriesInstanceUID"] = uids[0]
		keys["modality"] = s["Modality"]
		keys["bodyPart"] = s["BodyPartExamined"]
		keys["seriesNumber"] = s["SeriesNumber"]
	}
	return keys
}

// miCreateImageSet inserts a new image set row and its first version.
func (q *request) miCreateImageSet(tx *sql.Tx, ds row, first miInstanceData, items []miParsed, primary bool) (row, error) {
	id := miNewID()
	now := q.now().Format(time.RFC3339Nano)
	meta := miMetadataDoc(ds.ID, id, first, items)
	doc := map[string]any{"imageSetId": id, "datastoreId": ds.ID, "imageSetArn": q.miImageSetARN(ds.ID, id), "versionId": "1",
		"imageSetState": "ACTIVE", "imageSetWorkflowStatus": "IMPORTED", "createdAt": now, "updatedAt": now, "isPrimary": primary}
	for k, v := range miSearchKeys(meta) {
		doc[k] = v
	}
	r := row{Service: miModel, Region: q.region, Kind: "imageSet", Parent: ds.ID, ID: id, Name: id, ARN: q.miImageSetARN(ds.ID, id), Document: doc, Tags: map[string]string{}}
	res := q.b.spec.resource("imageSet")
	if err := insertNewResource(tx, res, &r, &ds); err != nil {
		var f *fault
		if errors.As(err, &f) && f.kind == "limit" {
			return row{}, &fault{kind: "limit", code: "ServiceQuotaExceededException", message: fmt.Sprintf("A data store holds at most %d image sets in the simulator.", miMaxImageSets)}
		}
		return row{}, err
	}
	raw, _ := json.Marshal(meta)
	if err := exactlyOne(tx.Exec("INSERT INTO aws_mi_versions VALUES(?,?,?,?,?,?,0,NULL)", r.ARN, 1, string(raw), "IMPORTED", now, now)); err != nil {
		return row{}, err
	}
	return r, nil
}

// miNewVersion stores meta as the next version of the image set and moves
// the row's current version and search keys to it.
func (q *request) miNewVersion(tx *sql.Tx, r *row, meta map[string]any, workflow string, forced bool) error {
	version := atoiOr(dataText(r.Document["versionId"]), 0) + 1
	now := q.now().Format(time.RFC3339Nano)
	raw, _ := json.Marshal(meta)
	if err := exactlyOne(tx.Exec("INSERT INTO aws_mi_versions VALUES(?,?,?,?,?,?,?,NULL)", r.ARN, version, string(raw), workflow, dataText(r.Document["createdAt"]), now, forced)); err != nil {
		return err
	}
	doc := ibClone(r.Document)
	for k, v := range miSearchKeys(meta) {
		doc[k] = v
	}
	doc["versionId"], doc["updatedAt"], doc["imageSetWorkflowStatus"] = fmt.Sprint(version), now, workflow
	r.Document = doc
	if err := updateRow(tx, *r); err != nil {
		return err
	}
	r.Generation++
	return nil
}

// miMetadata returns the metadata of a version, or of the current version
// when version is 0.
func (q *request) miMetadata(db querier, r row, version int) (map[string]any, error) {
	if version == 0 {
		version = atoiOr(dataText(r.Document["versionId"]), 0)
	}
	var raw string
	err := db.QueryRow("SELECT metadata FROM aws_mi_versions WHERE arn=? AND version=?", r.ARN, version).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, miNotFound("Image set %s has no version %d.", r.ID, version)
	}
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("stored metadata of %s version %d: %w", r.ID, version, err)
	}
	return miNormalizeNumbers(doc).(map[string]any), nil
}

// ---- reading jobs ----

func (q *request) miJob(db querier, datastore, id string) (map[string]any, error) {
	var name, status, role, input, output, submitted string
	var message sql.NullString
	err := db.QueryRow("SELECT name,status,role,input,output,submitted,message FROM aws_mi_jobs WHERE region=? AND datastore=? AND id=?", q.region, datastore, id).
		Scan(&name, &status, &role, &input, &output, &submitted, &message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, miNotFound("Import job %s does not exist in data store %s.", id, datastore)
	}
	if err != nil {
		return nil, err
	}
	job := map[string]any{"jobId": id, "jobName": name, "jobStatus": status, "datastoreId": datastore, "dataAccessRoleArn": role,
		"inputS3Uri": input, "outputS3Uri": output, "submittedAt": submitted, "endedAt": submitted}
	if message.Valid {
		job["message"] = message.String
	}
	return job, nil
}

func miGetJob(q *request) (map[string]any, error) {
	datastore := q.input["datastoreId"].(string)
	if _, err := q.miDatastore(q.e.store.db, datastore); err != nil {
		return nil, err
	}
	job, err := q.miJob(q.e.store.db, datastore, q.input["jobId"].(string))
	if err != nil {
		return nil, err
	}
	return q.miEncode(map[string]any{"jobProperties": job})
}

func miListJobs(q *request) (map[string]any, error) {
	datastore := q.input["datastoreId"].(string)
	if _, err := q.miDatastore(q.e.store.db, datastore); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.Query("SELECT id FROM aws_mi_jobs WHERE region=? AND datastore=? ORDER BY seq", q.region, datastore)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var jobs []any
	for _, id := range ids {
		job, err := q.miJob(q.e.store.db, datastore, id)
		if err != nil {
			return nil, err
		}
		if status, ok := q.input["jobStatus"].(string); ok && job["jobStatus"] != status {
			continue
		}
		jobs = append(jobs, job)
	}
	page, next, err := miPage(jobs, q.input, "jobs:"+datastore+":"+dataText(q.input["jobStatus"]), 50)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"jobSummaries": page}
	if next != "" {
		out["nextToken"] = next
	}
	if page == nil {
		out["jobSummaries"] = []any{}
	}
	return q.miEncode(out)
}
