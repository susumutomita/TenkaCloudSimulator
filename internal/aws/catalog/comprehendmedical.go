package catalog

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Amazon Comprehend Medical (comprehendmedical): the asynchronous analysis job
// lifecycle of the five job types. The simulator has no clinical language
// model, so no job reads its input, analyzes a document or writes output: a
// started job is recorded as FAILED with a message that says so. The
// synchronous Detect* and Infer* operations are not bound and return
// UnknownOperationException with HTTP 501. docs/aws-comprehend-medical.md lists
// every rule, where it comes from and which rules could not be checked.
const medicalModel = "comprehendmedical"

const medicalSchema = `
CREATE TABLE IF NOT EXISTS aws_comprehendmedical_jobs(
 region TEXT NOT NULL,
 job_type TEXT NOT NULL CHECK(job_type IN ('EntitiesDetectionV2','PHIDetection','ICD10CMInference','RxNormInference','SNOMEDCTInference')),
 job_id TEXT NOT NULL CHECK(length(job_id)=32),
 seq INTEGER NOT NULL UNIQUE,
 name TEXT,
 status TEXT NOT NULL CHECK(status IN ('SUBMITTED','IN_PROGRESS','COMPLETED','PARTIAL_SUCCESS','FAILED','STOP_REQUESTED','STOPPED')),
 message TEXT NOT NULL,
 submit_ms INTEGER NOT NULL, end_ms INTEGER,
 input_bucket TEXT NOT NULL, input_key TEXT, output_bucket TEXT NOT NULL, output_key TEXT,
 role TEXT NOT NULL, kms_key TEXT, language TEXT NOT NULL,
 token TEXT, fingerprint TEXT NOT NULL,
 PRIMARY KEY(region, job_type, job_id),
 UNIQUE(region, job_type, token));
CREATE INDEX IF NOT EXISTS aws_comprehendmedical_jobs_list ON aws_comprehendmedical_jobs(region, job_type, seq);`

const (
	// Simulator choice, not an AWS quota: stored jobs per job type and Region.
	medicalMaxJobs = 1000
	// The documented default of MaxResults.
	medicalDefaultPage = 100
	// medicalFailure is the Message of every job: the reason it failed.
	medicalFailure = "The simulator has no Amazon Comprehend Medical analysis engine: no input was read from Amazon S3, no document was analyzed and no output or manifest was written."
)

// medicalRegions are the commercial Regions of the Amazon Comprehend Medical
// endpoints page (AWS General Reference, read 2026-12-10).
var medicalRegions = map[string]bool{"us-east-1": true, "us-east-2": true, "us-west-2": true, "ap-southeast-2": true,
	"ca-central-1": true, "eu-west-1": true, "eu-west-2": true}

// medicalJobTypes are the job types of the pinned model, in the order the console lists them.
var medicalJobTypes = []string{"EntitiesDetectionV2", "PHIDetection", "ICD10CMInference", "RxNormInference", "SNOMEDCTInference"}

// medicalBucket is the character rule of the model's S3Bucket pattern
// ^[0-9a-z\.\-_]*(?!\.)$. Go cannot compile the lookahead, so the shared
// validation drops the whole pattern; the lookahead is followed only by the
// end of the text and therefore excludes nothing, so the character class is
// the complete rule. The length 3 to 63 is checked by the shared validation.
var medicalBucket = regexp.MustCompile(`^[0-9a-z.\-_]*$`)

func medicalInvalid(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidRequestException", message: fmt.Sprintf(format, args...)}
}

func medicalNotFound(id string) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: "Job " + id + " was not found."}
}

// medicalOperations maps each bound operation to its verb and job type.
var medicalOperations = func() map[string][2]string {
	ops := map[string][2]string{}
	for _, jobType := range medicalJobTypes {
		ops["Start"+jobType+"Job"] = [2]string{"Start", jobType}
		ops["Describe"+jobType+"Job"] = [2]string{"Describe", jobType}
		ops["List"+jobType+"Jobs"] = [2]string{"List", jobType}
		ops["Stop"+jobType+"Job"] = [2]string{"Stop", jobType}
	}
	return ops
}()

// medicalCheck holds the input-only rules. It runs before authorization and reads no state.
func medicalCheck(input map[string]any) error {
	if filter, ok := input["Filter"].(map[string]any); ok && len(filter) > 1 {
		return &fault{kind: "validation", code: "ValidationException", message: "You can only set one filter at a time."}
	}
	for _, member := range []string{"InputDataConfig", "OutputDataConfig"} {
		config, ok := input[member].(map[string]any)
		if !ok {
			continue
		}
		if bucket, _ := config["S3Bucket"].(string); !medicalBucket.MatchString(bucket) {
			return medicalInvalid("%s.S3Bucket may contain only lowercase letters, digits, periods, hyphens and underscores.", member)
		}
		if key, _ := config["S3Key"].(string); strings.Contains(key, "//") {
			return medicalInvalid("%s.S3Key may not contain sequential forward slashes (//) for asynchronous jobs.", member)
		}
	}
	return nil
}

// comprehendMedical serves every bound operation.
func (q *request) comprehendMedical() (map[string]any, error) {
	parts := medicalOperations[q.op.Name]
	verb, jobType := parts[0], parts[1]
	switch verb {
	case "Start":
		return q.medicalStart(jobType)
	case "List":
		return q.medicalList(jobType)
	}
	id, _ := q.input["JobId"].(string)
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	job, err := q.medicalLoad(jobType, id)
	if err != nil {
		return nil, err
	}
	if verb == "Describe" {
		return q.medicalProject(map[string]any{"ComprehendMedicalAsyncJobProperties": job})
	}
	// Stop: only a job in progress can be stopped, and no job is ever in progress.
	return nil, medicalInvalid("Job %s is %v and cannot be stopped; only a job in progress can be stopped.", id, job["JobStatus"])
}

// medicalFingerprint identifies the parameters of a start request, so a reused
// ClientRequestToken can be told apart from a replay.
func medicalFingerprint(input map[string]any) string {
	copied := map[string]any{}
	for key, value := range input {
		if key != "ClientRequestToken" {
			copied[key] = value
		}
	}
	raw, _ := json.Marshal(copied)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// medicalJobID is 32 hexadecimal characters, the longest JobId the model allows.
func medicalJobID() string {
	raw := make([]byte, 16)
	_, _ = rand.Read(raw) // crypto/rand.Read never returns an error since Go 1.24.
	return hex.EncodeToString(raw)
}

func medicalOptional(config map[string]any, member string) sql.NullString {
	text, ok := config[member].(string)
	return sql.NullString{String: text, Valid: ok}
}

func (q *request) medicalStart(jobType string) (map[string]any, error) {
	role, _ := q.input["DataAccessRoleArn"].(string)
	// The service authorization reference lists no resource type for the
	// Start operations and iam:PassRole as their dependent action.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", role); err != nil {
		return nil, err
	}
	in, _ := q.input["InputDataConfig"].(map[string]any)
	out, _ := q.input["OutputDataConfig"].(map[string]any)
	fingerprint := medicalFingerprint(q.input)
	// A job started without ClientRequestToken stores no token (NULL), which
	// no token a client sends can equal, so only a supplied token is looked up.
	token, supplied := q.input["ClientRequestToken"].(string)
	id := medicalJobID()
	result := id
	err := q.commit(func(tx *sql.Tx) error {
		if supplied {
			var existing, stored string
			err := tx.QueryRow("SELECT job_id, fingerprint FROM aws_comprehendmedical_jobs WHERE region=? AND job_type=? AND token=?", q.region, jobType, token).Scan(&existing, &stored)
			if err == nil {
				if stored != fingerprint {
					return medicalInvalid("ClientRequestToken %s was already used to start job %s with other parameters.", token, existing)
				}
				result = existing
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM aws_comprehendmedical_jobs WHERE region=? AND job_type=?", q.region, jobType).Scan(&count); err != nil {
			return err
		}
		if count >= medicalMaxJobs {
			return &fault{kind: "limit", code: "TooManyRequestsException", message: fmt.Sprintf("The simulator keeps at most %d %s jobs per Region.", medicalMaxJobs, jobType)}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		now := q.now().UnixMilli()
		return exactlyOne(tx.Exec(`INSERT INTO aws_comprehendmedical_jobs(region,job_type,job_id,seq,name,status,message,submit_ms,end_ms,
			input_bucket,input_key,output_bucket,output_key,role,kms_key,language,token,fingerprint) VALUES(?,?,?,?,?,'FAILED',?,?,?,?,?,?,?,?,?,?,?,?)`,
			q.region, jobType, id, seq, medicalOptional(q.input, "JobName"), medicalFailure, now, now,
			in["S3Bucket"], medicalOptional(in, "S3Key"), out["S3Bucket"], medicalOptional(out, "S3Key"),
			role, medicalOptional(q.input, "KMSKey"), q.input["LanguageCode"], medicalOptional(q.input, "ClientRequestToken"), fingerprint))
	})
	if err != nil {
		return nil, err
	}
	return q.medicalProject(map[string]any{"JobId": result})
}

const medicalColumns = "job_id,name,status,message,submit_ms,end_ms,input_bucket,input_key,output_bucket,output_key,role,kms_key,language,seq"

type medicalScanner interface{ Scan(dest ...any) error }

// medicalScan reads one job into its ComprehendMedicalAsyncJobProperties.
func medicalScan(rows medicalScanner) (map[string]any, int64, error) {
	var id, status, message, inBucket, outBucket, role, language string
	var name, inKey, outKey, kms sql.NullString
	var submit int64
	var end sql.NullInt64
	var seq int64
	if err := rows.Scan(&id, &name, &status, &message, &submit, &end, &inBucket, &inKey, &outBucket, &outKey, &role, &kms, &language, &seq); err != nil {
		return nil, 0, err
	}
	input := map[string]any{"S3Bucket": inBucket}
	if inKey.Valid {
		input["S3Key"] = inKey.String
	}
	output := map[string]any{"S3Bucket": outBucket}
	if outKey.Valid {
		output["S3Key"] = outKey.String
	}
	job := map[string]any{"JobId": id, "JobStatus": status, "Message": message, "SubmitTime": medicalTime(submit),
		"InputDataConfig": input, "OutputDataConfig": output, "DataAccessRoleArn": role, "LanguageCode": language}
	if name.Valid {
		job["JobName"] = name.String
	}
	if end.Valid {
		job["EndTime"] = medicalTime(end.Int64)
	}
	if kms.Valid {
		job["KMSKey"] = kms.String
	}
	return job, seq, nil
}

func medicalTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }

func (q *request) medicalLoad(jobType, id string) (map[string]any, error) {
	job, _, err := medicalScan(q.e.store.db.QueryRowContext(q.ctx, "SELECT "+medicalColumns+" FROM aws_comprehendmedical_jobs WHERE region=? AND job_type=? AND job_id=?", q.region, jobType, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, medicalNotFound(id)
	}
	return job, err
}

// medicalProject serializes a value through the official output shape.
func (q *request) medicalProject(value map[string]any) (map[string]any, error) {
	raw, _ := json.Marshal(value)
	var normalized map[string]any
	_ = json.Unmarshal(raw, &normalized)
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, normalized, 0)
	if !ok {
		return nil, errors.New("invalid Amazon Comprehend Medical output")
	}
	return out.(map[string]any), nil
}

// medicalList lists one job type in submission order, oldest first, or newest
// first under the SubmitTimeAfter filter as the API reference states. The
// pagination token is bound to the operation, Region and filter.
func (q *request) medicalList(jobType string) (map[string]any, error) {
	filter, _ := q.input["Filter"].(map[string]any)
	where, args, order := "region=? AND job_type=?", []any{q.region, jobType}, "ASC"
	scope := ""
	if name, ok := filter["JobName"].(string); ok {
		where, args, scope = where+" AND name=?", append(args, name), "name\x00"+name
	}
	if status, ok := filter["JobStatus"].(string); ok {
		where, args, scope = where+" AND status=?", append(args, status), "status\x00"+status
	}
	if before, ok := filter["SubmitTimeBefore"].(time.Time); ok {
		ms := before.UnixMilli()
		where, args, scope = where+" AND submit_ms<?", append(args, ms), fmt.Sprintf("before\x00%d", ms)
	}
	if after, ok := filter["SubmitTimeAfter"].(time.Time); ok {
		ms := after.UnixMilli()
		where, args, scope, order = where+" AND submit_ms>?", append(args, ms), fmt.Sprintf("after\x00%d", ms), "DESC"
	}
	limit := medicalDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		limit = int(n)
	}
	// Authorization comes first: a denied caller is not told whether its
	// NextToken is valid.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	var position int64 = -1
	if token, ok := q.input["NextToken"].(string); ok {
		var valid bool
		if position, valid = pageAfter(token, q.op.Name, q.region, scope); !valid {
			return nil, medicalInvalid("The NextToken is not valid for this operation, Region and filter.")
		}
	}
	if position >= 0 {
		if order == "ASC" {
			where, args = where+" AND seq>?", append(args, position)
		} else {
			where, args = where+" AND seq<?", append(args, position)
		}
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+medicalColumns+" FROM aws_comprehendmedical_jobs WHERE "+where+" ORDER BY seq "+order+" LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []any{}
	var last int64
	token := ""
	for rows.Next() {
		job, seq, err := medicalScan(rows)
		if err != nil {
			return nil, err
		}
		if len(jobs) == limit {
			token = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		jobs = append(jobs, job)
		last = seq
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := map[string]any{"ComprehendMedicalAsyncJobPropertiesList": jobs}
	if token != "" {
		result["NextToken"] = token
	}
	return q.medicalProject(result)
}

func medicalOps() []Op {
	ops := []Op{}
	for _, jobType := range medicalJobTypes {
		for _, verb := range []string{"Start", "Describe", "List", "Stop"} {
			name := verb + jobType + "Job"
			if verb == "List" {
				name += "s"
			}
			ops = append(ops, Op{Name: name, Kind: Native, Handle: (*request).comprehendMedical, Check: medicalCheck})
		}
	}
	return ops
}

var comprehendMedical = &Service{
	Model: medicalModel, Title: "Amazon Comprehend Medical", IAMPrefix: "comprehendmedical", Issues: []int{167},
	Ops: medicalOps(),
	Bounds: []string{
		"The simulator has no clinical language model and fakes no extraction: DetectEntities, DetectEntitiesV2, DetectPHI, InferICD10CM, InferRxNorm and InferSNOMEDCT return UnknownOperationException with HTTP 501. No entity, PHI, ICD-10-CM, RxNorm or SNOMED CT concept is ever returned.",
		"The Start, Describe, List and Stop operations of the five asynchronous job types (EntitiesDetectionV2, PHIDetection, ICD10CMInference, RxNormInference and SNOMEDCTInference) are served. A started job is recorded in the request Region as FAILED, with EndTime equal to SubmitTime and a Message saying that no analysis engine exists: nothing is read from the input bucket, no role is assumed, nothing is written to the output bucket, and ManifestFilePath, ModelVersion and ExpirationTime are never reported. Whether the buckets exist, are in the Region or are reachable by DataAccessRoleArn is not checked, and neither is the role itself: a DataAccessRoleArn that names a role that does not exist or a role of another account starts a job. KMSKey is stored and returned but never used.",
		"Stop operations answer InvalidRequestException for an existing job because no job is ever in progress (the Comprehend Medical API reference does not state the error for a job that is not in progress), and ResourceNotFoundException (HTTP 400, as the API reference lists) for an unknown JobId. A JobId is found only under its own job type and Region.",
		"Start operations are authorized as comprehendmedical:<Operation> on \"*\" and then iam:PassRole on DataAccessRoleArn, as the service authorization reference lists; the iam:PassedToService condition key is not evaluated. Describe, List and Stop are authorized on \"*\". AccessDeniedException is HTTP 403 as the Common Errors page lists. LanguageCode must be en. S3Bucket must match the model's character class (lowercase letters, digits, periods, hyphens and underscores, 3 to 63 characters) and an S3Key containing // is refused with InvalidRequestException, as the guidelines page forbids sequential slashes in asynchronous job paths (the error code AWS returns is unverified). A ClientRequestToken reused with the same parameters returns the first JobId for as long as that job is stored; with other parameters it returns InvalidRequestException (a simulator choice).",
		"List operations return at most MaxResults jobs, 100 by default as documented, in submission order, oldest first, or newest first under SubmitTimeAfter as documented. A Filter with more than one member is refused with ValidationException (\"You can only set one filter at a time\"); JobName matches exactly. The NextToken is bound to the operation, Region and filter, and a foreign token is refused with InvalidRequestException (a simulator choice). Each Region keeps at most 1000 jobs per job type (a simulator limit, refused with TooManyRequestsException) and jobs are never deleted, because the official retention behind ExpirationTime is not documented. The documented limit of 10 active jobs per operation cannot be reached because no job is active.",
		"Requests signed for a Region without an Amazon Comprehend Medical endpoint (the endpoints page lists us-east-1, us-east-2, us-west-2, ap-southeast-2, ca-central-1, eu-west-1, eu-west-2 and AWS GovCloud (US-West)) are refused with HTTP 400.",
	},
}
