package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// DetectPHI and the PHI detection job. Both answer with the rules of
// comprehendmedical_phi.go. The job runs inside StartPHIDetectionJob, as the
// jobs of Amazon Comprehend do: it reads the input with the data access role,
// analyzes it while no transaction is open and stores its output objects
// together with the job. Text and entities are kept nowhere else.

const (
	// The API reference says "fewer than 20,000 bytes" and gives a maximum
	// length of 20000, so 20000 bytes are accepted.
	medicalTextBytes = 20000
	// Developer Guide, "Guidelines and quotas": individual file size, 70 KB.
	medicalFileBytes = 70000
	// Simulator limits of one job. The guide allows 5,000,000 files and 1 GB.
	medicalJobFiles  = 50
	medicalJobInput  = 512 << 10
	medicalJobOutput = 8 << 20

	medicalNoStore = "This simulator has no local S3 store bound for Amazon Comprehend Medical."
	medicalNoKMS   = "The simulator does not encrypt the output of a job. Start the job without KMSKey: nothing was read, analyzed or written."
)

// medicalTextFault gives a Text over the limit the exception that the operation
// models. The shared validation has refused it with a general one.
func medicalTextFault(raw map[string]any, refused error) error {
	if text, ok := raw["Text"].(string); ok && len(text) > medicalTextBytes {
		return medicalTextTooLong()
	}
	return refused
}

func medicalTextTooLong() error {
	return Failure("TextSizeLimitExceededException", fmt.Sprintf("Text holds more than %d bytes.", medicalTextBytes))
}

// medicalTextCheck holds the rules of Text that its shape does not express.
// Bytes that are not UTF-8 arrive as U+FFFD, which would change the offsets.
func medicalTextCheck(input map[string]any) error {
	text, _ := input["Text"].(string)
	if len(text) > medicalTextBytes {
		return medicalTextTooLong()
	}
	if strings.ContainsRune(text, utf8.RuneError) {
		return Failure("InvalidEncodingException", "Text holds U+FFFD, which stands for bytes that are not UTF-8.")
	}
	return nil
}

func (q *request) medicalDetectPHI() (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	text, _ := q.input["Text"].(string)
	return q.medicalProject(map[string]any{"Entities": medicalPHI(text), "ModelVersion": medicalPHIVersion})
}

// medicalRun is what a started job did before it is stored.
type medicalRun struct {
	status, message string
	end             time.Time
	// directory is the key prefix of the output, model the ModelVersion; both
	// are NULL for a job that has none.
	directory, model sql.NullString
	outputs          []ComprehendS3Request
}

func medicalFailed(message string, end time.Time) medicalRun {
	return medicalRun{status: "FAILED", message: message, end: end}
}

// medicalRunPHI runs a PHI detection job. admit answers a replayed token and
// refuses a full Region; the caller repeats it when it stores the job. The
// first result is the JobId of a replayed job.
func (q *request) medicalRunPHI(id string, submitted time.Time, admit func(*sql.Tx) (string, error)) (string, medicalRun, error) {
	in, _ := q.input["InputDataConfig"].(map[string]any)
	if _, ok := q.input["KMSKey"]; ok {
		return "", medicalFailed(medicalNoKMS, submitted), nil
	}
	if q.e.cfg.ComprehendMedicalS3 == nil {
		return "", medicalFailed(medicalNoStore, submitted), nil
	}
	var existing string
	var objects []ComprehendS3Object
	err := q.comprehendSnapshot(func(tx *sql.Tx) (err error) {
		if existing, err = admit(tx); err != nil || existing != "" {
			return err
		}
		objects, err = q.e.cfg.ComprehendMedicalS3(q.ctx, tx, ComprehendS3Request{Region: q.region, Role: dataText(q.input["DataAccessRoleArn"]),
			Bucket: dataText(in["S3Bucket"]), Key: dataText(in["S3Key"]), MaxObjects: medicalJobFiles, MaxBytes: medicalJobInput})
		return err
	})
	var refused *ComprehendS3Error
	if errors.As(err, &refused) {
		return "", medicalFailed(refused.Message, q.now()), nil
	}
	if err != nil || existing != "" {
		return existing, medicalRun{}, err
	}
	run, err := q.medicalAnalyze(id, submitted, objects)
	return "", run, err
}

// The manifest files as the guide page "Text analysis batch APIs" shows them.
type medicalManifestFile struct {
	Input        string `json:"Input"`
	Output       string `json:"Output,omitempty"`
	InputSize    int    `json:"InputSize,omitempty"`
	ErrorCode    string `json:"ErrorCode,omitempty"`
	ErrorMessage string `json:"ErrorMessage,omitempty"`
}

// medicalRefuseFile says why a file of a job is not analyzed. The error codes
// are those of DetectPHI: the guide lists none for the unprocessed manifest.
func medicalRefuseFile(data []byte) (code, message string) {
	switch {
	case len(data) == 0:
		return "InvalidRequestException", "The file is empty."
	case len(data) > medicalFileBytes:
		return "TextSizeLimitExceededException", fmt.Sprintf("The file holds more than %d bytes. Split it into smaller files.", medicalFileBytes)
	case !utf8.Valid(data):
		return "InvalidEncodingException", "The file is not valid UTF-8. Save it as UTF-8 text."
	}
	return "", ""
}

// medicalAnalyze builds the output of a PHI detection job: one .out file for
// every analyzed input file and the three manifests, all in one directory
// named after the job.
func (q *request) medicalAnalyze(id string, submitted time.Time, objects []ComprehendS3Object) (medicalRun, error) {
	in, _ := q.input["InputDataConfig"].(map[string]any)
	out, _ := q.input["OutputDataConfig"].(map[string]any)
	inKey, prefix := dataText(in["S3Key"]), dataText(out["S3Key"])
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	name := q.e.cfg.Account + "-PHIDetection-" + id
	directory := prefix + name + "/"
	var outputs []ComprehendS3Request
	size := 0
	write := func(key string, content any) error {
		data, err := json.Marshal(content)
		size += len(data)
		outputs = append(outputs, ComprehendS3Request{Region: q.region, Role: dataText(q.input["DataAccessRoleArn"]), Bucket: dataText(out["S3Bucket"]), Key: key, Data: data, ContentType: "application/json"})
		return err
	}
	done, left := []medicalManifestFile{}, []medicalManifestFile{}
	characters := 0
	for _, object := range objects {
		if err := q.ctx.Err(); err != nil {
			return medicalRun{}, err
		}
		if code, message := medicalRefuseFile(object.Data); code != "" {
			left = append(left, medicalManifestFile{Input: object.Key, ErrorCode: code, ErrorMessage: message})
			continue
		}
		// The path below the last slash of S3Key keeps two files of one name apart.
		key := directory + object.Key[strings.LastIndex(inKey, "/")+1:] + ".out"
		if err := write(key, map[string]any{"Entities": medicalPHI(string(object.Data)), "UnmappedAttributes": []any{}, "ModelVersion": medicalPHIVersion}); err != nil {
			return medicalRun{}, err
		}
		if size > medicalJobOutput {
			return medicalFailed(fmt.Sprintf("The entities of the input take more than %d bytes, the simulator's limit for the output of one job. Nothing was written.", medicalJobOutput), q.now()), nil
		}
		characters += utf8.RuneCount(object.Data)
		done = append(done, medicalManifestFile{Input: object.Key, Output: key, InputSize: len(object.Data)})
	}
	run := medicalRun{status: "COMPLETED", end: q.now(), directory: sql.NullString{String: directory, Valid: true}}
	if len(done) > 0 {
		run.model = sql.NullString{String: medicalPHIVersion, Valid: true}
		run.message = fmt.Sprintf("%d of %d files were analyzed with the simulator's own rules for written forms of protected health information, not with a model of Amazon Comprehend Medical.", len(done), len(objects))
	}
	if len(left) > 0 {
		run.status = "PARTIAL_SUCCESS"
		if len(done) == 0 {
			run.status, run.message = "FAILED", "No file could be analyzed."
		}
		run.message += " The unprocessed manifest gives the reason for each file that was not."
	}
	failure := "The status of the job is completed"
	if run.status != "COMPLETED" {
		failure = run.message
	}
	manifests := directory + "Manifest_" + name + "/"
	succeeded, unprocessed := manifests+"success/manifest.json", manifests+"failed/manifest.json"
	err := errors.Join(
		write(succeeded, map[string]any{"Files": done}),
		write(unprocessed, map[string]any{"Files": left}),
		write(directory+medicalManifest, map[string]any{"Summary": map[string]any{"Status": run.status, "JobType": "PHIDetection",
			"InputDataConfiguration":  map[string]any{"Bucket": in["S3Bucket"], "Path": inKey},
			"OutputDataConfiguration": map[string]any{"Bucket": out["S3Bucket"], "Path": directory},
			"InputFileCount":          len(objects), "TotalMeteredCharacters": characters, "UnprocessedFilesCount": len(left), "SuccessFilesCount": len(done),
			"TotalDurationSeconds": run.end.Sub(submitted).Seconds(), "SuccessfulFilesListLocation": succeeded, "UnprocessedFilesListLocation": unprocessed,
			"FailedJobErrorMessage": failure}}),
	)
	run.outputs = outputs
	return run, err
}

// medicalManifest is the name of the summary manifest. The guide names only the
// folders of the other two; all three file names are the simulator's choice.
const medicalManifest = "manifest.json"
