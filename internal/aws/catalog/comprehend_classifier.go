package catalog

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Amazon Comprehend custom document classifiers. A classifier is trained
// inside CreateDocumentClassifier from the COMPREHEND_CSV training data the
// request's data access role can read in the local S3 store. The trained
// model is a multinomial naive Bayes model over lower-cased word tokens,
// computed from those documents: it is the simulator's own algorithm, not
// the Amazon Comprehend model, and its scores are not comparable to it.

const (
	comprehendModel          = "comprehend"
	comprehendClassifierKind = "documentClassifier"
	comprehendJobKind        = "documentClassificationJob"

	// Documented in the Comprehend Developer Guide, "Guidelines and quotas".
	comprehendMinPerClass   = 50
	comprehendMinClasses    = 2
	comprehendMaxClasses    = 1000
	comprehendMaxLabelRunes = 5000
	comprehendDefaultPage   = 100 // ListDocumentClassifiers and ListDocumentClassificationJobs: "The default is 100."
	comprehendMaxPage       = 500 // MaxResultsInteger in the pinned model

	// Simulator limits, not Comprehend quotas.
	comprehendMaxObjects     = 100
	comprehendMaxInputBytes  = 1 << 20
	comprehendMaxJobDocs     = 10000
	comprehendMaxClassifiers = 100
	comprehendMaxJobs        = 1000
	comprehendJobRetention   = 90 * 24 * time.Hour
	comprehendTopClasses     = 3
)

// comprehendSchema keeps the trained model of each classifier beside its
// catalog row. The trigger removes the model in the transaction that
// deletes the classifier row.
const comprehendSchema = `CREATE TABLE IF NOT EXISTS comprehend_classifier_models(
 arn TEXT NOT NULL, seq INTEGER NOT NULL, model TEXT NOT NULL, PRIMARY KEY(arn, seq));
CREATE TRIGGER IF NOT EXISTS comprehend_classifier_models_cleanup AFTER DELETE ON aws_catalog_resources
 WHEN OLD.service='comprehend' AND OLD.kind='documentClassifier'
 BEGIN DELETE FROM comprehend_classifier_models WHERE arn=OLD.arn AND seq=OLD.seq; END;`

// ComprehendS3Request is one S3 access made by Comprehend or Comprehend Medical
// with the request's data access role, or by Amazon SageMaker AI with an
// execution role. A read (Write false) returns every object of Bucket whose key
// starts with Key, in key order, or with Exact only the object Key; a write
// stores Data at Key, as a gzip archive unless ContentType says otherwise.
type ComprehendS3Request struct {
	Region, Role, Bucket, Key string
	Write, Exact              bool
	Data                      []byte
	ContentType               string
	MaxObjects, MaxBytes      int
	// Select, when set, limits a read to the keys it accepts; such a read may
	// find nothing. Only accepted objects need s3:GetObject.
	Select func(key string, size int) bool
	// Needs are other grants, as action and resource, that the role must hold.
	Needs [][2]string
}

// ComprehendS3Object is one object read for training or analysis.
type ComprehendS3Object struct {
	Key  string
	Data []byte
}

// ComprehendS3Error is an access or data failure that Comprehend reports as
// an IN_ERROR classifier or a FAILED job. Any other error is internal.
type ComprehendS3Error struct{ Message string }

func (e *ComprehendS3Error) Error() string { return e.Message }

// comprehendLanguages are the plain-text custom classification languages
// listed in the Developer Guide, "Languages supported in Amazon Comprehend".
var comprehendLanguages = map[string]bool{"de": true, "en": true, "es": true, "fr": true, "it": true, "pt": true}

var comprehendBucket = regexp.MustCompile(`^[a-z0-9][.\-a-z0-9]{1,61}[a-z0-9]$`)

func comprehendFault(code, format string, args ...any) *fault {
	kind := "validation"
	switch code {
	case "ResourceNotFoundException", "JobNotFoundException":
		kind = "notfound"
	case "ResourceInUseException":
		kind = "conflict"
	case "ResourceLimitExceededException":
		kind = "limit"
	case "TooManyTagsException":
		kind = "tags"
	}
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

func comprehendInvalid(format string, args ...any) *fault {
	return comprehendFault("InvalidRequestException", format, args...)
}

// comprehendS3URI splits s3://bucket/key. The key may be empty or a prefix.
func comprehendS3URI(member, uri string) (bucket, key string, err error) {
	rest, ok := strings.CutPrefix(uri, "s3://")
	bucket, key, _ = strings.Cut(rest, "/")
	if !ok || !comprehendBucket.MatchString(bucket) || !utf8.ValidString(key) || strings.IndexFunc(key, unicode.IsControl) >= 0 {
		return "", "", comprehendInvalid("%s must be s3://bucket/key with a valid bucket name and no control characters.", member)
	}
	return bucket, key, nil
}

func comprehendText(member, value string) error {
	if !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return comprehendInvalid("%s must not contain control characters.", member)
	}
	return nil
}

// comprehendRefuse refuses members the simulator would otherwise ignore.
func comprehendRefuse(node map[string]any, scope string, reasons map[string]string) error {
	names := make([]string, 0, len(reasons))
	for name := range reasons {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := node[name]; ok {
			return comprehendInvalid("%s%s is not supported by the simulator: %s", scope, name, reasons[name])
		}
	}
	return nil
}

// comprehendTags validates the request tags. Keys and values must not hold
// control characters; at most 50 tags fit a resource.
func (q *request) comprehendTags() (map[string]string, error) {
	if err := comprehendReservedTags(q.input); err != nil {
		return nil, err
	}
	tags := map[string]string{}
	value, ok := q.input["Tags"]
	if !ok {
		return tags, nil
	}
	tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["Tags"].Shape, value)
	for key, val := range tags {
		if err := comprehendText("Tags", key+val); err != nil {
			return nil, err
		}
	}
	if len(tags) > maxTagsPerResource {
		return nil, comprehendFault("TooManyTagsException", "At most %d tags can be associated with a resource.", maxTagsPerResource)
	}
	return tags, nil
}

// comprehendReservedTags refuses tag keys with the aws: prefix, which the
// Comprehend guide "Tagging your resources" reserves for AWS use.
func comprehendReservedTags(input map[string]any) error {
	return ml2ReservedTagKeys(input, "Tags", "Key", "InvalidRequestException")
}

func (q *request) comprehendProject(value map[string]any) (map[string]any, error) {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid Amazon Comprehend output")
	}
	return out.(map[string]any), nil
}

// comprehendTimes copies a stored document and turns its stored RFC 3339
// timestamps into time values, which the protocol writes as epoch seconds.
func comprehendTimes(document map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(document))
	for key, value := range document {
		out[key] = value
	}
	for _, member := range []string{"SubmitTime", "EndTime", "TrainingStartTime", "TrainingEndTime"} {
		text, ok := out[member].(string)
		if !ok {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return nil, errors.New("invalid stored Amazon Comprehend time")
		}
		out[member] = at
	}
	return out, nil
}

// comprehendSubmitted returns the stored SubmitTime of a row.
func comprehendSubmitted(r row) (time.Time, error) {
	text, _ := r.Document["SubmitTime"].(string)
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return time.Time{}, errors.New("invalid stored Amazon Comprehend time")
	}
	return at, nil
}

func (q *request) comprehendPassRole(role string) error {
	return q.authorizeAction("iam:PassRole", role)
}

// comprehendIdempotent answers a replayed ClientRequestToken with the ARN of
// the resource it created. A token reused with other parameters, or whose
// resource no longer exists, is InvalidRequestException.
func (q *request) comprehendIdempotent(tx *sql.Tx, token, fingerprint string) (string, error) {
	if token == "" {
		return "", nil
	}
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",
		comprehendModel, q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if previous != fingerprint {
		return "", comprehendInvalid("The ClientRequestToken was already used with different parameters.")
	}
	return arn, nil
}

func (q *request) comprehendRemember(tx *sql.Tx, token, fingerprint, arn string) error {
	if token == "" {
		return nil
	}
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var held int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&held); err != nil {
		return err
	}
	if held >= maxIdempotencyRows {
		return comprehendInvalid("The simulator client-token budget is exhausted.")
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", comprehendModel, q.region, q.op.Name, token, fingerprint, arn, q.now().Unix()))
}

// comprehendRead reads the objects under one S3 URI with the data access role.
func (q *request) comprehendRead(tx *sql.Tx, role, uri string) ([]ComprehendS3Object, error) {
	bucket, key, err := comprehendS3URI("S3Uri", uri)
	if err != nil {
		return nil, err
	}
	return q.e.cfg.ComprehendS3(q.ctx, tx, ComprehendS3Request{Region: q.region, Role: role, Bucket: bucket, Key: key, MaxObjects: comprehendMaxObjects, MaxBytes: comprehendMaxInputBytes})
}

// comprehendSnapshot runs reads in a transaction that writes nothing and is
// rolled back, so the work that follows does not hold the store.
func (q *request) comprehendSnapshot(read func(*sql.Tx) error) error {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

func (q *request) comprehendBound() error {
	if q.e.cfg.ComprehendS3 == nil {
		return comprehendInvalid("This simulator has no local S3 store bound for Amazon Comprehend.")
	}
	return nil
}

// comprehendModelData is the stored naive Bayes model: labels in sorted
// order, the documents and tokens counted per label, and per token only its
// non-zero counts as [label index, count] pairs in label order. The pairs
// number at most the training tokens, so the model grows with the training
// bytes, not with vocabulary times labels.
type comprehendModelData struct {
	Labels     []string              `json:"labels"`
	Documents  []int64               `json:"documents"`
	Tokens     []int64               `json:"tokens"`
	Vocabulary map[string][][2]int64 `json:"vocabulary"`
}

func comprehendTokens(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

// comprehendTrain builds the model from COMPREHEND_CSV objects: two columns
// (label, document), no header, UTF-8. A data problem is returned as the
// failure message of the classifier.
func comprehendTrain(objects []ComprehendS3Object) (*comprehendModelData, int64, string) {
	type counts struct {
		documents, tokens int64
		vocabulary        map[string]int64
	}
	labels := map[string]*counts{}
	var documents int64
	for _, object := range objects {
		if !utf8.Valid(object.Data) {
			return nil, 0, fmt.Sprintf("The training file %s is not valid UTF-8.", object.Key)
		}
		if strings.HasPrefix(string(object.Data), "\uFEFF") {
			return nil, 0, fmt.Sprintf("The training file %s starts with a byte order mark.", object.Key)
		}
		reader := csv.NewReader(strings.NewReader(string(object.Data)))
		reader.FieldsPerRecord = 2
		for {
			record, err := reader.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, 0, fmt.Sprintf("The training file %s is not a two-column CSV file: %v", object.Key, err)
			}
			label := record[0]
			if label == "" {
				return nil, 0, fmt.Sprintf("The training file %s has a row without a label.", object.Key)
			}
			if utf8.RuneCountInString(label) > comprehendMaxLabelRunes {
				return nil, 0, fmt.Sprintf("A label in %s is longer than %d characters.", object.Key, comprehendMaxLabelRunes)
			}
			c := labels[label]
			if c == nil {
				c = &counts{vocabulary: map[string]int64{}}
				labels[label] = c
			}
			c.documents++
			documents++
			for _, token := range comprehendTokens(record[1]) {
				c.tokens++
				c.vocabulary[token]++
			}
		}
	}
	if len(labels) < comprehendMinClasses || len(labels) > comprehendMaxClasses {
		return nil, 0, fmt.Sprintf("The training data has %d labels; a multi-class classifier needs %d to %d.", len(labels), comprehendMinClasses, comprehendMaxClasses)
	}
	model := &comprehendModelData{Vocabulary: map[string][][2]int64{}}
	for label := range labels {
		model.Labels = append(model.Labels, label)
	}
	sort.Strings(model.Labels)
	for i, label := range model.Labels {
		c := labels[label]
		if c.documents < comprehendMinPerClass {
			return nil, 0, fmt.Sprintf("The label %q has %d training documents; each label needs at least %d.", label, c.documents, comprehendMinPerClass)
		}
		model.Documents = append(model.Documents, c.documents)
		model.Tokens = append(model.Tokens, c.tokens)
		for token, n := range c.vocabulary {
			model.Vocabulary[token] = append(model.Vocabulary[token], [2]int64{int64(i), n})
		}
	}
	return model, documents, ""
}

// valid checks a stored model before it is used: one count per label, and
// pairs naming each label at most once, in label order, with positive counts.
func (m *comprehendModelData) valid() bool {
	if len(m.Labels) < comprehendMinClasses || len(m.Documents) != len(m.Labels) || len(m.Tokens) != len(m.Labels) {
		return false
	}
	for i := range m.Labels {
		if m.Documents[i] < 1 || m.Tokens[i] < 0 {
			return false
		}
	}
	for _, pairs := range m.Vocabulary {
		previous := int64(-1)
		for _, pair := range pairs {
			if pair[0] <= previous || pair[0] >= int64(len(m.Labels)) || pair[1] < 1 {
				return false
			}
			previous = pair[0]
		}
	}
	return true
}

type comprehendScore struct {
	Name  string  `json:"Name"`
	Score float64 `json:"Score"`
}

// classify returns the posterior probability of the top labels for one
// document, highest first; equal scores are ordered by label. With add-one
// smoothing every known token contributes log(1/(tokens+V)) to each label
// and log(count+1) only to the labels that saw it, so the work per document
// is the labels plus the stored pairs of its tokens.
func (m *comprehendModelData) classify(text string) []comprehendScore {
	var total int64
	for _, n := range m.Documents {
		total += n
	}
	vocabulary := float64(len(m.Vocabulary))
	logs := make([]float64, len(m.Labels))
	known := 0.0
	for _, token := range comprehendTokens(text) {
		pairs, ok := m.Vocabulary[token]
		if !ok {
			continue
		}
		known++
		for _, pair := range pairs {
			logs[pair[0]] += math.Log(float64(pair[1]) + 1)
		}
	}
	highest := math.Inf(-1)
	for i := range m.Labels {
		logs[i] += math.Log(float64(m.Documents[i])/float64(total)) - known*math.Log(float64(m.Tokens[i])+vocabulary)
		highest = math.Max(highest, logs[i])
	}
	var sum float64
	top := make([]int, 0, comprehendTopClasses+1)
	for i := range m.Labels {
		logs[i] = math.Exp(logs[i] - highest)
		sum += logs[i]
		// Labels are sorted, so a lower index wins a tie.
		at := len(top)
		for at > 0 && logs[i] > logs[top[at-1]] {
			at--
		}
		if at < comprehendTopClasses {
			top = append(top[:at], append([]int{i}, top[at:]...)...)
			if len(top) > comprehendTopClasses {
				top = top[:comprehendTopClasses]
			}
		}
	}
	scores := make([]comprehendScore, len(top))
	for n, i := range top {
		scores[n] = comprehendScore{Name: m.Labels[i], Score: logs[i] / sum}
	}
	return scores
}

func (q *request) comprehendClassifierARN(name, version string) string {
	arn := "arn:aws:comprehend:" + q.region + ":" + q.e.cfg.Account + ":document-classifier/" + name
	if version != "" {
		arn += "/version/" + version
	}
	return arn
}

// comprehendClassifier loads a classifier of this Region by its exact ARN.
func (q *request) comprehendClassifier(reader querier, arn string) (row, error) {
	r, err := findARN(reader, comprehendModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != comprehendClassifierKind || r.Region != q.region) {
		return row{}, comprehendFault("ResourceNotFoundException", "The document classifier %s was not found.", arn)
	}
	return r, err
}

func comprehendCreateClassifier(q *request) (map[string]any, error) {
	name, version := dataText(q.input["DocumentClassifierName"]), dataText(q.input["VersionName"])
	role := dataText(q.input["DataAccessRoleArn"])
	language := dataText(q.input["LanguageCode"])
	config, _ := q.input["InputDataConfig"].(map[string]any)
	if err := comprehendRefuse(q.input, "", map[string]string{
		"OutputDataConfig": "no confusion matrix or other output file is written.",
		"VolumeKmsKeyId":   "no storage volume is encrypted.",
		"ModelKmsKeyId":    "the model is not encrypted.",
		"VpcConfig":        "training runs in the simulator process, not in a VPC.",
		"ModelPolicy":      "model sharing across accounts is not simulated.",
	}); err != nil {
		return nil, err
	}
	if err := comprehendRefuse(config, "InputDataConfig.", map[string]string{
		"AugmentedManifests": "only COMPREHEND_CSV training data is read.",
		"TestS3Uri":          "the classifier is not evaluated, so no test data is read.",
		"Documents":          "native document models are not trained.",
	}); err != nil {
		return nil, err
	}
	if mode := dataText(q.input["Mode"]); mode == "MULTI_LABEL" {
		return nil, comprehendInvalid("Mode MULTI_LABEL is not supported by the simulator; only MULTI_CLASS classifiers are trained.")
	}
	if format := dataText(config["DataFormat"]); format != "" && format != "COMPREHEND_CSV" {
		return nil, comprehendInvalid("InputDataConfig.DataFormat %s is not supported by the simulator; only COMPREHEND_CSV is read.", format)
	}
	if kind := dataText(config["DocumentType"]); kind != "" && kind != "PLAIN_TEXT_DOCUMENT" {
		return nil, comprehendInvalid("InputDataConfig.DocumentType %s is not supported by the simulator; only plain-text models are trained.", kind)
	}
	uri := dataText(config["S3Uri"])
	if uri == "" {
		return nil, comprehendInvalid("InputDataConfig.S3Uri is required for COMPREHEND_CSV training data.")
	}
	if _, _, err := comprehendS3URI("InputDataConfig.S3Uri", uri); err != nil {
		return nil, err
	}
	if err := comprehendText("DataAccessRoleArn", role); err != nil {
		return nil, err
	}
	if !comprehendLanguages[language] {
		return nil, comprehendFault("UnsupportedLanguageException", "Custom classification supports the languages de, en, es, fr, it and pt; %s is not supported.", language)
	}
	tags, err := q.comprehendTags()
	if err != nil {
		return nil, err
	}
	if err := q.comprehendBound(); err != nil {
		return nil, err
	}
	arn := q.comprehendClassifierARN(name, version)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if err := q.comprehendPassRole(role); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("comprehend:TagResource", arn); err != nil {
			return nil, err
		}
	}
	token := dataText(q.input["ClientRequestToken"])
	request := fingerprint(q.input, "ClientRequestToken")
	// admit answers a replayed token and refuses a name in use or a full
	// Region. It runs before the training data is read and again in the
	// transaction that stores the classifier.
	admit := func(tx *sql.Tx) (bool, error) {
		replayed, err := q.comprehendIdempotent(tx, token, request)
		if err != nil {
			return false, err
		}
		if replayed != "" {
			// The fingerprint covers the name and version, so the replayed
			// ARN is this request's ARN.
			if _, err := q.comprehendClassifier(tx, replayed); err != nil {
				return false, missingAs(err, comprehendInvalid("The document classifier created with this ClientRequestToken no longer exists."))
			}
			return true, nil
		}
		if _, err := findARN(tx, comprehendModel, arn); err == nil {
			return false, comprehendFault("ResourceInUseException", "A document classifier with this name and version already exists.")
		} else if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		held, err := countKind(tx, comprehendModel, q.region, comprehendClassifierKind, "")
		if err != nil {
			return false, err
		}
		if held >= comprehendMaxClassifiers {
			return false, comprehendFault("ResourceLimitExceededException", "The simulator keeps at most %d document classifiers per Region.", comprehendMaxClassifiers)
		}
		return false, nil
	}
	// The training data is read in a read-only snapshot and the model is
	// computed after it ends, so training never holds the store.
	var objects []ComprehendS3Object
	message, replayed := "", false
	err = q.comprehendSnapshot(func(tx *sql.Tx) error {
		var err error
		if replayed, err = admit(tx); err != nil || replayed {
			return err
		}
		objects, err = q.comprehendRead(tx, role, uri)
		var failed *ComprehendS3Error
		if errors.As(err, &failed) {
			message, err = failed.Message, nil
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if replayed {
		return q.comprehendProject(map[string]any{"DocumentClassifierArn": arn})
	}
	var model *comprehendModelData
	var trained int64
	var modelData []byte
	if message == "" {
		if model, trained, message = comprehendTrain(objects); model != nil {
			if modelData, err = json.Marshal(model); err != nil {
				return nil, err
			}
		}
	}
	err = q.commit(func(tx *sql.Tx) error {
		replayed, err := admit(tx)
		if err != nil || replayed {
			return err
		}
		now := q.now().Format(time.RFC3339Nano)
		inputConfig := map[string]any{"S3Uri": uri, "DataFormat": "COMPREHEND_CSV"}
		for _, member := range []string{"LabelDelimiter", "DocumentType", "DocumentReaderConfig"} {
			if value, ok := config[member]; ok {
				inputConfig[member] = stored(value)
			}
		}
		document := map[string]any{"DocumentClassifierArn": arn, "LanguageCode": language, "SubmitTime": now, "EndTime": now,
			"InputDataConfig": inputConfig, "DataAccessRoleArn": role, "Mode": "MULTI_CLASS"}
		if version != "" {
			document["VersionName"] = version
		}
		if message != "" {
			document["Status"], document["Message"] = "IN_ERROR", message
		} else {
			document["Status"] = "TRAINED"
			document["TrainingStartTime"], document["TrainingEndTime"] = now, now
			document["ClassifierMetadata"] = map[string]any{"NumberOfLabels": int64(len(model.Labels)), "NumberOfTrainedDocuments": trained}
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		r := row{Service: comprehendModel, Region: q.region, Kind: comprehendClassifierKind, ID: arn, Name: name, ARN: arn, Document: document, Tags: tags, Seq: seq}
		if err := insertRow(tx, r); err != nil {
			return err
		}
		if modelData != nil {
			if err := exactlyOne(tx.Exec("INSERT INTO comprehend_classifier_models(arn, seq, model) VALUES(?,?,?)", arn, seq, string(modelData))); err != nil {
				return err
			}
		}
		return q.comprehendRemember(tx, token, request, arn)
	})
	if err != nil {
		return nil, err
	}
	return q.comprehendProject(map[string]any{"DocumentClassifierArn": arn})
}

func comprehendDescribeClassifier(q *request) (map[string]any, error) {
	arn := dataText(q.input["DocumentClassifierArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := q.comprehendClassifier(q.readStore(), arn)
	if err != nil {
		return nil, err
	}
	properties, err := comprehendTimes(r.Document)
	if err != nil {
		return nil, err
	}
	return q.comprehendProject(map[string]any{"DocumentClassifierProperties": properties})
}

func comprehendDeleteClassifier(q *request) (map[string]any, error) {
	arn := dataText(q.input["DocumentClassifierArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.comprehendClassifier(tx, arn)
		if err != nil {
			return err
		}
		return deleteRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// comprehendFilter validates a list filter. The API reference allows one
// filter at a time; SubmitTimeAfter lists newest first.
type comprehendFilter struct {
	member   string
	text     string
	at       time.Time
	newest   bool
	matching func(row) (bool, error)
}

func comprehendListFilter(input map[string]any, members map[string]string) (*comprehendFilter, error) {
	node, _ := input["Filter"].(map[string]any)
	if len(node) > 1 {
		return nil, comprehendFault("InvalidFilterException", "Specify one filter at a time.")
	}
	f := &comprehendFilter{matching: func(row) (bool, error) { return true, nil }}
	for member, value := range node {
		f.member = member
		switch v := value.(type) {
		case time.Time:
			f.at = v.UTC().Truncate(time.Millisecond)
			f.newest = member == "SubmitTimeAfter"
			after := f.newest
			f.matching = func(r row) (bool, error) {
				submitted, err := comprehendSubmitted(r)
				if err != nil {
					return false, err
				}
				if after {
					return submitted.After(f.at), nil
				}
				return submitted.Before(f.at), nil
			}
		case string:
			f.text = v
			field := members[member]
			f.matching = func(r row) (bool, error) {
				if field == "" {
					return r.Name == v, nil
				}
				return dataText(r.Document[field]) == v, nil
			}
		}
	}
	return f, nil
}

// comprehendPage reads MaxResults and the continuation sequence of a list.
func (q *request) comprehendPage(scope string) (int, int64, error) {
	limit := comprehendDefaultPage
	if n, ok := q.input["MaxResults"].(int64); ok {
		if n < 1 || n > comprehendMaxPage {
			return 0, 0, comprehendInvalid("MaxResults must be between 1 and %d.", comprehendMaxPage)
		}
		limit = int(n)
	}
	var after int64
	if token, ok := q.input["NextToken"].(string); ok {
		seq, valid := pageAfter(token, q.op.Name, q.region, scope)
		if !valid {
			return 0, 0, comprehendInvalid("The NextToken is not valid for this request.")
		}
		after = seq
	}
	return limit, after, nil
}

// comprehendListRows pages the rows of one kind that the filter keeps,
// oldest first, or newest first for SubmitTimeAfter.
func (q *request) comprehendListRows(kind string, filter *comprehendFilter, visible func(row) (bool, error), convert func(row) (map[string]any, error)) ([]any, string, error) {
	scope := kind + "\x00" + filter.member + "\x00" + filter.text + "\x00" + filter.at.Format(time.RFC3339Nano)
	limit, after, err := q.comprehendPage(scope)
	if err != nil {
		return nil, "", err
	}
	rows, err := list(q.readStore(), comprehendModel, q.region, kind, "")
	if err != nil {
		return nil, "", err
	}
	if filter.newest {
		reversed := make([]row, len(rows))
		for i, r := range rows {
			reversed[len(rows)-1-i] = r
		}
		rows = reversed
	}
	items, next, last := []any{}, "", int64(0)
	for _, r := range rows {
		if after > 0 && (!filter.newest && r.Seq <= after || filter.newest && r.Seq >= after) {
			continue
		}
		keep, err := visible(r)
		if err == nil && keep {
			keep, err = filter.matching(r)
		}
		if err != nil {
			return nil, "", err
		}
		if !keep {
			continue
		}
		if len(items) == limit {
			next = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		item, err := convert(r)
		if err != nil {
			return nil, "", err
		}
		items, last = append(items, item), r.Seq
	}
	return items, next, nil
}

func comprehendListClassifiers(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filter, err := comprehendListFilter(q.input, map[string]string{"Status": "Status"})
	if err != nil {
		return nil, err
	}
	always := func(row) (bool, error) { return true, nil }
	items, next, err := q.comprehendListRows(comprehendClassifierKind, filter, always, func(r row) (map[string]any, error) { return comprehendTimes(r.Document) })
	if err != nil {
		return nil, err
	}
	out := map[string]any{"DocumentClassifierPropertiesList": items}
	if next != "" {
		out["NextToken"] = next
	}
	return q.comprehendProject(out)
}

// comprehendListSummaries groups the classifiers of the Region by name, in
// the order the first version of each name was created.
func comprehendListSummaries(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	limit, after, err := q.comprehendPage("summaries")
	if err != nil {
		return nil, err
	}
	rows, err := list(q.readStore(), comprehendModel, q.region, comprehendClassifierKind, "")
	if err != nil {
		return nil, err
	}
	type group struct {
		first  int64
		count  int64
		latest row
	}
	groups := map[string]*group{}
	var order []string
	for _, r := range rows {
		g := groups[r.Name]
		if g == nil {
			g = &group{first: r.Seq}
			groups[r.Name] = g
			order = append(order, r.Name)
		}
		g.count++
		g.latest = r
	}
	items, next := []any{}, ""
	var last int64
	for _, name := range order {
		g := groups[name]
		if g.first <= after {
			continue
		}
		if len(items) == limit {
			next = pageToken(q.op.Name, q.region, "summaries", last)
			break
		}
		latest, err := comprehendTimes(g.latest.Document)
		if err != nil {
			return nil, err
		}
		item := map[string]any{"DocumentClassifierName": name, "NumberOfVersions": g.count, "LatestVersionCreatedAt": latest["SubmitTime"], "LatestVersionStatus": latest["Status"]}
		if version, ok := latest["VersionName"]; ok {
			item["LatestVersionName"] = version
		}
		items, last = append(items, item), g.first
	}
	out := map[string]any{"DocumentClassifierSummariesList": items}
	if next != "" {
		out["NextToken"] = next
	}
	return q.comprehendProject(out)
}

// comprehendLoadModel reads the model trained for one classifier row.
func comprehendLoadModel(ctx context.Context, tx *sql.Tx, r row) (*comprehendModelData, error) {
	var text string
	if err := tx.QueryRowContext(ctx, "SELECT model FROM comprehend_classifier_models WHERE arn=? AND seq=?", r.ARN, r.Seq).Scan(&text); err != nil {
		return nil, fmt.Errorf("the model of classifier %s cannot be read: %w", r.ARN, err)
	}
	model := &comprehendModelData{}
	if err := json.Unmarshal([]byte(text), model); err != nil || !model.valid() {
		return nil, fmt.Errorf("the stored model of classifier %s is invalid", r.ARN)
	}
	return model, nil
}
