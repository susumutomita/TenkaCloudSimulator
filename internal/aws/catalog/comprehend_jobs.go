package catalog

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Asynchronous document classification jobs. The job runs inside
// StartDocumentClassificationJob: it reads the input objects with the data
// access role, classifies every document with the stored model and writes
// one output.tar.gz object, so the job is COMPLETED or FAILED when the call
// returns.

// comprehendOutputEntry is the archive member holding the predictions. The
// Developer Guide does not name it; the name is the simulator's choice.
const comprehendOutputEntry = "predictions.jsonl"

func (q *request) comprehendJobARN(id string) string {
	return "arn:aws:comprehend:" + q.region + ":" + q.e.cfg.Account + ":document-classification-job/" + id
}

// comprehendJobVisible hides jobs submitted longer ago than the retention.
func (q *request) comprehendJobVisible(r row) (bool, error) {
	submitted, err := comprehendSubmitted(r)
	if err != nil {
		return false, err
	}
	return !submitted.Before(q.now().Add(-comprehendJobRetention)), nil
}

// comprehendDocuments splits the input objects into documents. A data
// problem is returned as the failure message of the job.
func comprehendDocuments(objects []ComprehendS3Object, perLine bool) ([]comprehendDocument, string) {
	var documents []comprehendDocument
	for _, object := range objects {
		if !utf8.Valid(object.Data) {
			return nil, fmt.Sprintf("The input file %s is not valid UTF-8.", object.Key)
		}
		file := path.Base(object.Key)
		if !perLine {
			documents = append(documents, comprehendDocument{file: file, line: -1, text: string(object.Data)})
		} else {
			lines := strings.Split(strings.TrimSuffix(string(object.Data), "\n"), "\n")
			for i, text := range lines {
				documents = append(documents, comprehendDocument{file: file, line: i, text: strings.TrimSuffix(text, "\r")})
			}
		}
		if len(documents) > comprehendMaxJobDocs {
			return nil, fmt.Sprintf("The input holds more than %d documents, the simulator's limit for one job.", comprehendMaxJobDocs)
		}
	}
	return documents, ""
}

type comprehendDocument struct {
	file string
	line int
	text string
}

// comprehendArchive classifies the documents and packs the JSON lines into
// output.tar.gz. Its modification time is the job's submit time.
func comprehendArchive(model *comprehendModelData, documents []comprehendDocument, at time.Time) ([]byte, error) {
	var lines bytes.Buffer
	for _, document := range documents {
		entry := map[string]any{"File": document.file, "Classes": model.classify(document.text)}
		if document.line >= 0 {
			entry["Line"] = strconv.Itoa(document.line)
		}
		data, err := json.Marshal(entry)
		if err != nil {
			return nil, err
		}
		lines.Write(data)
		lines.WriteByte('\n')
	}
	return tarGzip(comprehendOutputEntry, lines.Bytes(), at)
}

// tarGzip packs one file into a .tar.gz archive.
func tarGzip(name string, data []byte, at time.Time) ([]byte, error) {
	var out bytes.Buffer
	zipped := gzip.NewWriter(&out)
	archive := tar.NewWriter(zipped)
	if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: at, Format: tar.FormatPAX}); err != nil {
		return nil, err
	}
	if _, err := archive.Write(data); err != nil {
		return nil, err
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	if err := zipped.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// comprehendOutputKey is <prefix>/<account>-CLN-<job id>/output/output.tar.gz.
func (q *request) comprehendOutputKey(prefix, id string) string {
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return prefix + q.e.cfg.Account + "-CLN-" + id + "/output/output.tar.gz"
}

func comprehendStartJob(q *request) (map[string]any, error) {
	if err := comprehendRefuse(q.input, "", map[string]string{
		"FlywheelArn":    "flywheels hold no active model; name the classifier with DocumentClassifierArn.",
		"VolumeKmsKeyId": "no storage volume is encrypted.",
		"VpcConfig":      "the job runs in the simulator process, not in a VPC.",
	}); err != nil {
		return nil, err
	}
	output, _ := q.input["OutputDataConfig"].(map[string]any)
	if err := comprehendRefuse(output, "OutputDataConfig.", map[string]string{"KmsKeyId": "the output is not encrypted."}); err != nil {
		return nil, err
	}
	classifierARN := dataText(q.input["DocumentClassifierArn"])
	if classifierARN == "" {
		return nil, comprehendInvalid("DocumentClassifierArn is required.")
	}
	input, _ := q.input["InputDataConfig"].(map[string]any)
	inURI, outURI := dataText(input["S3Uri"]), dataText(output["S3Uri"])
	if _, _, err := comprehendS3URI("InputDataConfig.S3Uri", inURI); err != nil {
		return nil, err
	}
	outBucket, outPrefix, err := comprehendS3URI("OutputDataConfig.S3Uri", outURI)
	if err != nil {
		return nil, err
	}
	role := dataText(q.input["DataAccessRoleArn"])
	if err := comprehendText("DataAccessRoleArn", role); err != nil {
		return nil, err
	}
	tags, err := q.comprehendTags()
	if err != nil {
		return nil, err
	}
	if err := q.comprehendBound(); err != nil {
		return nil, err
	}
	id, err := newID("hex:32", "")
	if err != nil {
		return nil, err
	}
	jobARN := q.comprehendJobARN(id)
	if err := q.comprehendPassRole(role); err != nil {
		return nil, err
	}
	if err := q.authorize(jobARN); err != nil {
		return nil, err
	}
	if err := q.authorize(classifierARN); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("comprehend:TagResource", jobARN); err != nil {
			return nil, err
		}
	}
	token := dataText(q.input["ClientRequestToken"])
	request := fingerprint(q.input, "ClientRequestToken")
	// admit answers a replayed token and refuses a full Region or a
	// classifier that is missing or not TRAINED. It runs before the input is
	// read and again in the transaction that stores the job, where the
	// classifier must still be the row the model was loaded from.
	admit := func(tx *sql.Tx, purge bool) (map[string]any, row, error) {
		replayed, err := q.comprehendIdempotent(tx, token, request)
		if err != nil {
			return nil, row{}, err
		}
		if replayed != "" {
			// A token lives 24 hours and a job 90 days, so the job exists.
			r, err := findARN(tx, comprehendModel, replayed)
			return r.Document, row{}, err
		}
		if purge {
			if err := q.comprehendPurgeJobs(tx); err != nil {
				return nil, row{}, err
			}
		}
		live, err := q.comprehendLiveJobs(tx)
		if err != nil {
			return nil, row{}, err
		}
		if live >= comprehendMaxJobs {
			return nil, row{}, comprehendInvalid("The simulator keeps at most %d document classification jobs per Region; jobs are kept for 90 days.", comprehendMaxJobs)
		}
		classifier, err := q.comprehendClassifier(tx, classifierARN)
		if err != nil {
			return nil, row{}, err
		}
		if status := dataText(classifier.Document["Status"]); status != "TRAINED" {
			return nil, row{}, comprehendFault("ResourceUnavailableException", "The document classifier %s is %s, not TRAINED.", classifierARN, status)
		}
		return nil, classifier, nil
	}
	// The model and the input are read in a read-only snapshot; documents
	// are classified after it ends, so a job never holds the store.
	var job map[string]any
	var loaded row
	var model *comprehendModelData
	var objects []ComprehendS3Object
	message := ""
	err = q.comprehendSnapshot(func(tx *sql.Tx) error {
		var err error
		if job, loaded, err = admit(tx, false); err != nil || job != nil {
			return err
		}
		if model, err = comprehendLoadModel(q.ctx, tx, loaded); err != nil {
			return err
		}
		objects, err = q.comprehendRead(tx, role, inURI)
		var failed *ComprehendS3Error
		if errors.As(err, &failed) {
			message, err = failed.Message, nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	submitted := q.now()
	var archive []byte
	key := q.comprehendOutputKey(outPrefix, id)
	if job == nil && message == "" {
		var documents []comprehendDocument
		if documents, message = comprehendDocuments(objects, dataText(input["InputFormat"]) == "ONE_DOC_PER_LINE"); message == "" {
			if archive, err = comprehendArchive(model, documents, submitted); err != nil {
				return nil, err
			}
		}
	}
	if job == nil {
		err = q.commit(func(tx *sql.Tx) error {
			replayed, classifier, err := admit(tx, true)
			if err != nil || replayed != nil {
				job = replayed
				return err
			}
			if classifier.Seq != loaded.Seq {
				return comprehendFault("ResourceNotFoundException", "The document classifier %s was replaced while the job started.", classifierARN)
			}
			now := submitted.Format(time.RFC3339Nano)
			storedInput := map[string]any{}
			for key, value := range input {
				storedInput[key] = stored(value)
			}
			storedOutput := map[string]any{"S3Uri": outURI}
			job = map[string]any{"JobId": id, "JobArn": jobARN, "SubmitTime": now, "EndTime": now, "DocumentClassifierArn": classifierARN,
				"InputDataConfig": storedInput, "OutputDataConfig": storedOutput, "DataAccessRoleArn": role}
			if name, ok := q.input["JobName"].(string); ok {
				job["JobName"] = name
			}
			if message == "" {
				if message, err = q.comprehendWrite(tx, role, outBucket, key, archive); err != nil {
					return err
				}
			}
			if message != "" {
				job["JobStatus"], job["Message"] = "FAILED", message
			} else {
				job["JobStatus"] = "COMPLETED"
				storedOutput["S3Uri"] = "s3://" + outBucket + "/" + key
			}
			seq, err := nextSeq(tx)
			if err != nil {
				return err
			}
			r := row{Service: comprehendModel, Region: q.region, Kind: comprehendJobKind, ID: id, Name: dataText(job["JobName"]), ARN: jobARN, Document: job, Tags: tags, Seq: seq}
			if err := insertRow(tx, r); err != nil {
				return err
			}
			return q.comprehendRemember(tx, token, request, jobARN)
		})
		if err != nil {
			return nil, err
		}
	}
	return q.comprehendProject(map[string]any{"JobId": job["JobId"], "JobArn": job["JobArn"], "JobStatus": job["JobStatus"], "DocumentClassifierArn": job["DocumentClassifierArn"]})
}

// comprehendWrite stores the output object with the data access role.
func (q *request) comprehendWrite(tx *sql.Tx, role, bucket, key string, archive []byte) (string, error) {
	return storeRoleObject(q.ctx, tx, q.e.cfg.ComprehendS3, ComprehendS3Request{Region: q.region, Role: role, Bucket: bucket, Key: key, Data: archive})
}

// storeRoleObject writes the objects of one job with a role. A refusal the job
// reports is returned as its message, and every write is undone with a savepoint
// so a failed job leaves no object behind.
func storeRoleObject(ctx context.Context, tx *sql.Tx, s3 func(context.Context, *sql.Tx, ComprehendS3Request) ([]ComprehendS3Object, error), writes ...ComprehendS3Request) (string, error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT role_object_write"); err != nil {
		return "", err
	}
	var err error
	for i := 0; i < len(writes) && err == nil; i++ {
		writes[i].Write = true
		_, err = s3(ctx, tx, writes[i])
	}
	var failed *ComprehendS3Error
	if errors.As(err, &failed) {
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO role_object_write"); err != nil {
			return "", err
		}
		_, err = tx.ExecContext(ctx, "RELEASE role_object_write")
		return failed.Message, err
	} else if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, "RELEASE role_object_write")
	return "", err
}

// comprehendLiveJobs counts the jobs of this Region the retention still shows.
func (q *request) comprehendLiveJobs(tx *sql.Tx) (int, error) {
	rows, err := list(tx, comprehendModel, q.region, comprehendJobKind, "")
	if err != nil {
		return 0, err
	}
	live := 0
	for _, r := range rows {
		visible, err := q.comprehendJobVisible(r)
		if err != nil {
			return 0, err
		}
		if visible {
			live++
		}
	}
	return live, nil
}

// comprehendPurgeJobs removes the jobs of this Region that the retention
// already hides from every read.
func (q *request) comprehendPurgeJobs(tx *sql.Tx) error {
	rows, err := list(tx, comprehendModel, q.region, comprehendJobKind, "")
	if err != nil {
		return err
	}
	for _, r := range rows {
		visible, err := q.comprehendJobVisible(r)
		if err != nil {
			return err
		}
		if !visible {
			if err := deleteRow(tx, r); err != nil {
				return err
			}
		}
	}
	return nil
}

func comprehendDescribeJob(q *request) (map[string]any, error) {
	id := dataText(q.input["JobId"])
	arn := q.comprehendJobARN(id)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := findARN(q.readStore(), comprehendModel, arn)
	visible := false
	if err == nil && r.Kind == comprehendJobKind && r.Region == q.region {
		if visible, err = q.comprehendJobVisible(r); err != nil {
			return nil, err
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if !visible {
		return nil, comprehendFault("JobNotFoundException", "The document classification job %s was not found.", id)
	}
	properties, err := comprehendTimes(r.Document)
	if err != nil {
		return nil, err
	}
	return q.comprehendProject(map[string]any{"DocumentClassificationJobProperties": properties})
}

func comprehendListJobs(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filter, err := comprehendListFilter(q.input, map[string]string{"JobName": "JobName", "JobStatus": "JobStatus"})
	if err != nil {
		return nil, err
	}
	items, next, err := q.comprehendListRows(comprehendJobKind, filter, q.comprehendJobVisible, func(r row) (map[string]any, error) { return comprehendTimes(r.Document) })
	if err != nil {
		return nil, err
	}
	out := map[string]any{"DocumentClassificationJobPropertiesList": items}
	if next != "" {
		out["NextToken"] = next
	}
	return q.comprehendProject(out)
}
