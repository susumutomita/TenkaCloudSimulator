package catalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// HealthLake import and export jobs. A job runs inside the transaction that
// records it, with the permissions of its data access role: an import reads
// NDJSON objects of the local S3 store into the data store, an export writes
// the resources of the data store as NDJSON objects.

const (
	// healthLakeFiles bounds the objects one import reads (a simulator choice).
	healthLakeFiles = 100
	// healthLakeJobs bounds the jobs of each kind that a data store keeps (a
	// simulator choice; the API cannot delete a job).
	healthLakeJobs = 100
	// healthLakeChunk is the size at which an export starts a new object, so
	// that every object fits the local S3 store.
	healthLakeChunk = 4 << 20
	healthLakeMB    = 1 << 20
)

// healthLakeFailure ends a job as FAILED with this message. The official
// pattern of a job message allows letters, digits, spaces and _.:/=+-%@ only.
type healthLakeFailure string

func (f healthLakeFailure) Error() string { return string(f) }

// healthLakeRun is one job at work.
type healthLakeRun struct {
	q         *request
	tx        *sql.Tx
	job       *row
	datastore row
	bridge    *MedicalImagingObjects
	allowed   func(action, resource string) bool
	// key is the resolved KMS key; bucket and folder take the job's output.
	key, bucket, folder string
}

// healthLakeJobInput refuses what the job members cannot express here.
func healthLakeJobInput(input map[string]any) error {
	if _, sent := input["ValidationLevel"]; sent {
		return Failure("ValidationException", "ValidationLevel is not supported: the simulator applies the same bounded checks to every resource.")
	}
	if source, sent := input["InputDataConfig"].(map[string]any); sent && dataText(source["S3Uri"]) == "" {
		return Failure("ValidationException", "InputDataConfig needs an S3Uri.")
	}
	for _, member := range []string{"JobOutputDataConfig", "OutputDataConfig"} {
		if output, sent := input[member].(map[string]any); sent && lookupPath(output, "S3Configuration.S3Uri") == nil {
			return Failure("ValidationException", member+" needs an S3Configuration.")
		}
	}
	return nil
}

// healthLakeSubmitted keeps the jobs submitted within the requested time range.
func healthLakeSubmitted(input, document map[string]any) bool {
	submitted, err := time.Parse(time.RFC3339Nano, dataText(document["SubmitTime"]))
	before, bounded := input["SubmittedBefore"].(time.Time)
	after, started := input["SubmittedAfter"].(time.Time)
	return err == nil && (!bounded || submitted.Before(before)) && (!started || submitted.After(after))
}

// healthLakeJob is the Record hook of both Start operations. work returns the
// final status; a healthLakeFailure undoes everything the job wrote.
func healthLakeJob(output, suffix string, work func(*healthLakeRun) (string, error)) func(*request, *sql.Tx, *row) error {
	return func(q *request, tx *sql.Tx, job *row) error {
		datastore, err := healthLakeActive(tx, fmt.Sprintf("arn:aws:healthlake:%s:%s:datastore/fhir/%s", q.region, q.e.cfg.Account, job.Parent), q.now())
		var refusal *fhirFault
		if errors.As(err, &refusal) {
			return Failure("ValidationException", refusal.message)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec("SAVEPOINT healthlake_job"); err != nil {
			return err
		}
		run := &healthLakeRun{q: q, tx: tx, job: job, datastore: datastore, bridge: q.e.cfg.HealthLakeS3}
		status := "FAILED"
		if err = run.prepare(output, suffix); err == nil {
			status, err = work(run)
		}
		var failure healthLakeFailure
		if errors.As(err, &failure) {
			status, job.Document["Message"] = "FAILED", string(failure)
			_, err = tx.Exec("ROLLBACK TO healthlake_job")
		}
		if err != nil {
			return err
		}
		job.Document["JobStatus"], job.Document["EndTime"] = status, job.Document["SubmitTime"]
		_, err = tx.Exec("RELEASE healthlake_job")
		return err
	}
}

// prepare resolves the role, the key and the output bucket of the job.
func (j *healthLakeRun) prepare(output, suffix string) error {
	if j.bridge == nil || j.q.e.cfg.KMSKey == nil {
		return healthLakeFailure("The simulator has no local S3 and KMS stores for this job.")
	}
	var err error
	j.allowed, err = j.bridge.Role(j.q.ctx, j.tx, dataText(j.q.input["DataAccessRoleArn"]))
	if errors.Is(err, ErrMedicalImagingRole) {
		return healthLakeFailure("The data access role is not a role of this account that trusts healthlake.amazonaws.com without conditions.")
	}
	if err != nil {
		return err
	}
	target := lookupPath(j.q.input, output+".S3Configuration").(map[string]any)
	key, exists, enabled, err := j.q.e.cfg.KMSKey(j.q.ctx, j.tx, j.q.region, dataText(target["KmsKeyId"]))
	if err != nil {
		return err
	}
	if !exists || !enabled {
		return healthLakeFailure("KmsKeyId does not name an enabled KMS key of this Region by its key ID or key ARN.")
	}
	for _, action := range []string{"kms:DescribeKey", "kms:GenerateDataKey"} {
		if !j.allowed(action, key) {
			return healthLakeFailure("The data access role lacks " + action + " on the output key.")
		}
	}
	bucket, prefix := miS3(dataText(target["S3Uri"]))
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	j.key, j.bucket, j.folder = key, bucket, prefix+j.datastore.ID+suffix+j.job.ID+"/"
	return j.local(bucket)
}

// local requires a bucket of the job's Region.
func (j *healthLakeRun) local(bucket string) error {
	err := j.bridge.Bucket(j.q.ctx, j.tx, bucket, j.q.region)
	if errors.Is(err, ErrMedicalImagingBucket) {
		return healthLakeFailure("Bucket " + bucket + " does not exist in this Region.")
	}
	return err
}

func (j *healthLakeRun) uri(name string) string { return "s3://" + j.bucket + "/" + j.folder + name }

func (j *healthLakeRun) write(name, contentType string, data []byte) error {
	if !j.allowed("s3:PutObject", "arn:aws:s3:::"+j.bucket+"/"+j.folder+name) {
		return healthLakeFailure("The data access role lacks s3:PutObject in the output location.")
	}
	err := j.bridge.Write(j.q.ctx, j.tx, j.bucket, j.folder+name, contentType, data)
	if errors.Is(err, ErrMedicalImagingStorage) {
		return healthLakeFailure("The local S3 store refused the job output.")
	}
	return err
}

// healthLakeImport stores each NDJSON line under its own resource id, as an
// update does, and writes the result files and manifest.json.
func healthLakeImport(j *healthLakeRun) (string, error) {
	source := dataText(lookupPath(j.q.input, "InputDataConfig.S3Uri"))
	bucket, prefix := miS3(source)
	if err := j.local(bucket); err != nil {
		return "", err
	}
	if !j.allowed("s3:ListBucket", "arn:aws:s3:::"+bucket) {
		return "", healthLakeFailure("The data access role lacks s3:ListBucket on the input bucket.")
	}
	objects, err := j.bridge.List(j.q.ctx, j.tx, bucket, prefix, healthLakeFiles)
	if err != nil {
		return "", err
	}
	if len(objects) > healthLakeFiles {
		return "", healthLakeFailure(fmt.Sprintf("The input holds more than the %d objects one import reads in the simulator.", healthLakeFiles))
	}
	var files, imported, failed, scannedBytes, importedBytes int
	for _, object := range objects {
		if strings.HasSuffix(object.Key, "/") {
			continue
		}
		if !j.allowed("s3:GetObject", "arn:aws:s3:::"+bucket+"/"+object.Key) {
			return "", healthLakeFailure("The data access role lacks s3:GetObject on an input object.")
		}
		files++
		scannedBytes += len(object.Data)
		var results [2]bytes.Buffer // imported and refused lines
		number := 0
		for line := range bytes.Lines(object.Data) {
			number++
			if line = bytes.TrimSpace(line); len(line) == 0 {
				continue
			}
			if imported+failed == healthLakeResources {
				return "", healthLakeFailure(fmt.Sprintf("The input holds more than the %d resources one import reads in the simulator.", healthLakeResources))
			}
			status, answer, err := j.importLine(line)
			if err != nil {
				return "", err
			}
			result := &results[0]
			if status < 300 {
				imported++
				importedBytes += len(line)
			} else {
				failed++
				result = &results[1]
			}
			record, err := json.Marshal(map[string]any{"lineId": number, "UpdateResourceResponse": map[string]any{"jsonBlob": answer, "statusCode": status}})
			if err != nil {
				return "", err
			}
			result.Write(append(record, '\n'))
		}
		// The result file has the name of the input file.
		name := object.Key[strings.LastIndex(prefix, "/")+1:]
		for i, folder := range []string{"SUCCESS/", "FAILURE/"} {
			if results[i].Len() > 0 {
				if err := j.write(folder+name, "application/x-ndjson", results[i].Bytes()); err != nil {
					return "", err
				}
			}
		}
	}
	if files == 0 {
		return "", healthLakeFailure("The input location holds no object.")
	}
	manifest, err := json.Marshal(map[string]any{
		"inputDataConfig":  map[string]any{"s3Uri": source},
		"outputDataConfig": map[string]any{"s3Uri": j.uri(""), "encryptionKeyID": j.key},
		"successOutput":    map[string]any{"successOutputS3Uri": j.uri("SUCCESS/")}, "failureOutput": map[string]any{"failureOutputS3Uri": j.uri("FAILURE/")},
		"numberOfScannedFiles": files, "numberOfFilesImported": files,
		"sizeOfScannedFilesInMB": float64(scannedBytes) / healthLakeMB, "sizeOfDataImportedSuccessfullyInMB": float64(importedBytes) / healthLakeMB,
		"numberOfResourcesScanned": imported + failed, "numberOfResourcesImportedSuccessfully": imported,
		"numberOfResourcesWithCustomerError": failed, "numberOfResourcesWithServerError": 0})
	if err != nil {
		return "", err
	}
	if err := j.write("manifest.json", "application/json", manifest); err != nil {
		return "", err
	}
	j.job.Document["JobOutputDataConfig"] = map[string]any{"S3Configuration": map[string]any{"S3Uri": j.uri(""),
		"KmsKeyId": lookupPath(j.q.input, "JobOutputDataConfig.S3Configuration.KmsKeyId")}}
	j.job.Document["JobProgressReport"] = map[string]any{"TotalNumberOfScannedFiles": files, "TotalNumberOfImportedFiles": files,
		"TotalSizeOfScannedFilesInMB": float64(scannedBytes) / healthLakeMB, "TotalNumberOfResourcesScanned": imported + failed, "TotalNumberOfResourcesImported": imported,
		"TotalNumberOfResourcesWithCustomerError": failed, "TotalNumberOfFilesReadWithCustomerError": 0}
	if failed > 0 {
		return "COMPLETED_WITH_ERRORS", nil
	}
	return "COMPLETED", nil
}

// importLine stores one line and returns its status and the answer for the
// result file. A refused line fails alone; a full data store fails the job.
func (j *healthLakeRun) importLine(line []byte) (int, map[string]any, error) {
	kind, resource, err := fhirDecode(line)
	if err == nil && resource["id"] == nil {
		err = fhirInvalid("required", "The resource of an import line needs an id.")
	}
	var written, stored fhirStored
	id := dataText(resource["id"])
	if err == nil {
		if stored, err = fhirLoad(j.tx, j.datastore.ARN, kind, id); err == nil {
			written, err = fhirStore(j.tx, j.datastore.ARN, kind, id, stored, resource, j.q.now())
		}
	}
	var refusal *fhirFault
	switch {
	case errors.Is(err, errFHIRFull):
		return 0, nil, healthLakeFailure(fmt.Sprintf("The data store would hold more than the %d resource ids the simulator keeps.", healthLakeResources))
	case errors.As(err, &refusal):
		return refusal.status, refusal.outcome(), nil
	case err != nil:
		return 0, nil, err
	}
	status := http.StatusCreated
	if stored.body.Valid {
		status = http.StatusOK
	}
	return status, map[string]any{"resourceType": kind, "id": id, "meta": map[string]any{"versionId": fmt.Sprint(written.version)}}, nil
}

// healthLakeExport writes the current resources by type, one per line.
func healthLakeExport(j *healthLakeRun) (string, error) {
	for _, kind := range fhirServed() {
		rows, err := j.tx.QueryContext(j.q.ctx, "SELECT body FROM aws_healthlake_resources WHERE datastore=? AND type=? AND body IS NOT NULL ORDER BY id", j.datastore.ARN, kind)
		if err != nil {
			return "", err
		}
		files := [][]byte{nil}
		for rows.Next() {
			var body string
			if err := rows.Scan(&body); err != nil {
				rows.Close()
				return "", err
			}
			last := len(files) - 1
			if len(files[last])+len(body) >= healthLakeChunk {
				files, last = append(files, nil), last+1
			}
			files[last] = append(append(files[last], body...), '\n')
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return "", err
		}
		for i, data := range files {
			if len(data) == 0 {
				continue
			}
			if err := j.write(fmt.Sprintf("%s/%s-%d.ndjson", kind, kind, i), "application/x-ndjson", data); err != nil {
				return "", err
			}
		}
	}
	return "COMPLETED", nil
}
