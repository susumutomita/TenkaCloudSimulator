package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Amazon Personalize: bulk import of interactions from local S3, solutions
// that use the Popularity-Count recipe, solution versions trained from the
// imported interactions, campaigns, and GetRecommendations (personalize-runtime).
//
// Popularity-Count is the one recipe the simulator runs because its official
// definition is a transparent, deterministic count: "The most popular items
// are the items with the most interactions data from unique users. The recipe
// returns the same popular items for all users." A solution version counts,
// per item, the distinct users of the dataset group's Interactions dataset
// (optionally only one event type) and keeps the ranked list. Nothing else is
// learned and no score is reported, as the documentation states for this recipe.

const personalizeModel = "personalize"

// personalizeRecipe is the only recipe ARN a solution accepts.
const personalizeRecipe = "arn:aws:personalize:::recipe/aws-popularity-count"

// Documented quotas (Amazon Personalize service quotas page).
const (
	personalizeMinInteractions    = 1000 // records after event-type filtering
	personalizeMinActiveUsers     = 25   // users with at least two interactions
	personalizeMinActivePercent   = 1    // percent of all users with at least two interactions
	personalizeSolutionsPerGroup  = 10   // active solutions per dataset group
	personalizeCampaignsPerGroup  = 5    // active campaigns per dataset group
	personalizeMaxResults         = 500  // GetRecommendations numResults without metadata
	personalizeDefaultResults     = 25   // GetRecommendations numResults default
	personalizeMaxIDLength        = 256  // ItemID and UserID of the runtime model
	personalizeLatestVersion      = "$LATEST"
	personalizeInteractionsType   = "interactions"
	personalizeMaxEventTypeLength = 256
)

// Simulator limits: the local store keeps bounded data. None is an AWS quota.
const (
	personalizeMaxObjectBytes   = 8 << 20 // one CSV object per import job
	personalizeMaxRows          = 100000  // interactions per dataset
	personalizeMaxImportJobs    = 1000    // import jobs per Region
	personalizeMaxVersions      = 100     // solution versions per solution
	personalizeMaxVersionsTotal = 1000    // solution versions per Region
	personalizeMaxTimestamp     = 253402300799
)

const personalizeSchemaSQL = `
CREATE TABLE IF NOT EXISTS aws_personalize_interactions(
	dataset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	seq INTEGER NOT NULL, user_id TEXT NOT NULL, item_id TEXT NOT NULL,
	event_type TEXT, ts INTEGER NOT NULL,
	PRIMARY KEY(dataset, seq));
CREATE TABLE IF NOT EXISTS aws_personalize_rankings(
	version TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
	rank INTEGER NOT NULL CHECK(rank BETWEEN 1 AND 500), item_id TEXT NOT NULL,
	users INTEGER NOT NULL CHECK(users > 0),
	PRIMARY KEY(version, rank));
`

// PersonalizeObjectRequest is one S3 read made for a dataset import job with
// the job's IAM service role.
type PersonalizeObjectRequest struct {
	Region, Role, Bucket, Key string
	Max                       int
}

// PersonalizeObjectError is a refusal the import job reports as CREATE
// FAILED (missing role, bucket or object, denied access). Any other error is
// an internal fault that fails the request and records nothing.
type PersonalizeObjectError struct{ Message string }

func (e *PersonalizeObjectError) Error() string { return e.Message }

var (
	// personalizeName is the official Name pattern; the decoder applies it to
	// every Name member, and personalizeSolutionOf to the name in a version ARN.
	personalizeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9\-_]*$`)
)

func personalizeRefuse(format string, args ...any) error {
	return Failure("InvalidInputException", fmt.Sprintf(format, args...))
}

func personalizeMissing(kind, arn string) error {
	return &fault{kind: "notfound", message: fmt.Sprintf("The %s %s does not exist.", kind, arn)}
}

func personalizeInUse(format string, args ...any) error {
	return &fault{kind: "dependents", code: "ResourceInUseException", message: fmt.Sprintf(format, args...)}
}

func personalizeLimit(format string, args ...any) error {
	return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf(format, args...)}
}

// personalizeText refuses control characters in a stored text member.
func personalizeText(member, value string) error {
	for _, r := range value {
		if unicode.IsControl(r) {
			return personalizeRefuse("%s must not contain control characters.", member)
		}
	}
	return nil
}

// personalizeRow reads a row of this service by ARN, of the expected kind and
// in this Region; anything else is not found.
func (q *request) personalizeRow(db querier, kind, arn string) (row, error) {
	r, err := findARN(db, personalizeModel, arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != kind || r.Region != q.region) {
		return row{}, personalizeMissing(kind, arn)
	}
	return r, err
}

func (q *request) personalizeARN(kind, name string) string {
	return q.formatARN(q.b.spec.resource(kind), name, name, nil)
}

// personalizeSolutionOf returns the solution ARN of a solution version ARN of
// this Region, or false when the ARN has another form.
func (q *request) personalizeSolutionOf(versionARN string) (string, string, bool) {
	prefix := q.personalizeARN("solution", "")
	rest, found := strings.CutPrefix(versionARN, prefix)
	solution, id, ok := strings.Cut(rest, "/")
	if !found || !ok || !personalizeName.MatchString(solution) || len(solution) > 63 {
		return "", "", false
	}
	return q.personalizeARN("solution", solution), id, true
}

// personalizeTags authorizes TagResource on a new resource when the request
// carries tags, as the service authorization reference lists for each create.
func (q *request) personalizeTags(arn string) (map[string]string, error) {
	tags := map[string]string{}
	if value, ok := q.input["tags"]; ok {
		tags = q.tagsFrom(q.b.model.shape(q.official.Input).Members["tags"].Shape, value)
	}
	if len(tags) > maxTagsPerResource {
		return nil, &fault{kind: "tags", message: fmt.Sprintf("At most %d tags are supported per resource.", maxTagsPerResource)}
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("personalize:TagResource", arn); err != nil {
			return nil, err
		}
	}
	return tags, nil
}

// personalizeInsert stores a new row with the kind's Region limit and name
// uniqueness, and answers the official create output.
func (q *request) personalizeInsert(tx *sql.Tx, kind string, r *row) error {
	r.Service, r.Region, r.Kind = personalizeModel, q.region, kind
	return insertNewResource(tx, q.b.spec.resource(kind), r, nil)
}

// personalizeDependents authorizes the dependent IAM actions and resources the
// service authorization reference lists for the generic create operations.
func (q *request) personalizeDependents() error {
	switch q.op.Name {
	case "CreateDatasetGroup":
		if role := dataText(q.input["roleArn"]); role != "" {
			return q.authorizeAction("iam:PassRole", role)
		}
	case "CreateDataset", "CreateFilter":
		return q.authorize(dataText(q.input["datasetGroupArn"]))
	}
	return nil
}

// ---- Dataset import jobs ----

// personalizeImportCheck validates a CreateDatasetImportJob request.
func personalizeImportCheck(input map[string]any) error {
	source, _ := input["dataSource"].(map[string]any)
	if _, _, err := personalizeS3(dataText(source["dataLocation"])); err != nil {
		return err
	}
	if metrics, ok := input["publishAttributionMetricsToS3"].(bool); ok && metrics {
		return personalizeRefuse("publishAttributionMetricsToS3 needs a metric attribution, which the simulator does not support.")
	}
	return nil
}

// personalizeS3 splits an s3://bucket/key location of one object.
func personalizeS3(location string) (string, string, error) {
	rest, ok := strings.CutPrefix(location, "s3://")
	bucket, key, _ := strings.Cut(rest, "/")
	switch {
	case !ok:
		return "", "", personalizeRefuse("dataLocation must be an s3://bucket/key location of a CSV object in the simulator's S3.")
	case bucket == "" || key == "" || strings.HasSuffix(key, "/"):
		return "", "", personalizeRefuse("dataLocation must name one CSV object; importing every file of a folder is not supported by the simulator.")
	}
	if err := personalizeText("dataLocation", location); err != nil {
		return "", "", err
	}
	return bucket, key, nil
}

// personalizeField is one field of an Avro record schema: its primitive type
// and whether null is allowed.
type personalizeField struct {
	kind     string
	nullable bool
}

// personalizeSchemaFields reads the fields of a stored Avro record schema.
// A field whose type is not a primitive, or a union of null and one
// primitive, cannot be imported by the simulator.
func personalizeSchemaFields(text string) (map[string]personalizeField, error) {
	var avro struct {
		Fields []struct {
			Name string          `json:"name"`
			Type json.RawMessage `json:"type"`
		} `json:"fields"`
	}
	if err := json.Unmarshal([]byte(text), &avro); err != nil {
		return nil, errors.New("The dataset schema is not a valid Avro record.")
	}
	primitive := map[string]bool{"string": true, "int": true, "long": true, "float": true, "double": true, "boolean": true}
	fields := map[string]personalizeField{}
	for _, f := range avro.Fields {
		var single string
		var union []string
		field := personalizeField{}
		switch {
		case json.Unmarshal(f.Type, &single) == nil:
			field.kind = single
		case json.Unmarshal(f.Type, &union) == nil && len(union) == 2 && slices.Contains(union, "null"):
			field.nullable = true
			field.kind = union[0]
			if field.kind == "null" {
				field.kind = union[1]
			}
		}
		if !primitive[field.kind] {
			return nil, fmt.Errorf("The schema field %s has a type the simulator cannot import; use a primitive type or a union of null and one primitive.", f.Name)
		}
		fields[f.Name] = field
	}
	for name, kind := range map[string]string{"USER_ID": "string", "ITEM_ID": "string", "TIMESTAMP": "long"} {
		if field, ok := fields[name]; !ok || field.kind != kind || field.nullable {
			return nil, fmt.Errorf("An Interactions schema needs the field %s of type %s.", name, kind)
		}
	}
	if field, ok := fields["EVENT_TYPE"]; ok && field.kind != "string" {
		return nil, errors.New("The EVENT_TYPE field must be of type string.")
	}
	return fields, nil
}

// personalizeEvent is one imported interaction the simulator keeps.
type personalizeEvent struct {
	user, item, eventType string
	hasType               bool
	ts                    int64
}

// personalizeParse reads an interactions CSV against the schema fields. The
// first row is the header of unique schema field names; every field that is
// not nullable must be a column. Values must have the field's type. Only
// USER_ID, ITEM_ID, EVENT_TYPE and TIMESTAMP are kept: Popularity-Count uses
// nothing else.
func personalizeParse(data []byte, fields map[string]personalizeField, limit int) ([]personalizeEvent, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(data) {
		return nil, errors.New("The CSV file is not valid UTF-8.")
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("The CSV file contains a NUL character.")
	}
	firstLine, _, _ := bytes.Cut(data, []byte("\n"))
	if bytes.IndexByte(firstLine, '"') >= 0 {
		return nil, errors.New("The CSV header must not enclose column names in quotation marks.")
	}
	reader := csv.NewReader(bytes.NewReader(data))
	reader.ReuseRecord = false
	header, err := reader.Read()
	if err != nil {
		return nil, errors.New("The CSV file has no header row.")
	}
	columns := map[string]int{}
	for i, name := range header {
		if _, ok := fields[name]; !ok {
			return nil, fmt.Errorf("The CSV column %q is not a field of the dataset schema.", name)
		}
		if _, seen := columns[name]; seen {
			return nil, fmt.Errorf("The CSV header repeats the column %q.", name)
		}
		columns[name] = i
	}
	for name, field := range fields {
		if _, ok := columns[name]; !ok && !field.nullable {
			return nil, fmt.Errorf("The CSV file has no column for the required schema field %s.", name)
		}
	}
	var events []personalizeEvent
	for line := 2; ; line++ {
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("The CSV file is malformed near line %d.", line)
		}
		if len(events) >= limit {
			return nil, fmt.Errorf("The dataset would hold more than %d interactions, the simulator's limit.", personalizeMaxRows)
		}
		for name, i := range columns {
			if err := personalizeValue(fields[name], name, record[i]); err != nil {
				return nil, fmt.Errorf("Line %d: %s", line, err.Error())
			}
		}
		event := personalizeEvent{user: record[columns["USER_ID"]], item: record[columns["ITEM_ID"]]}
		event.ts, _ = strconv.ParseInt(record[columns["TIMESTAMP"]], 10, 64)
		if i, ok := columns["EVENT_TYPE"]; ok && record[i] != "" {
			event.eventType, event.hasType = record[i], true
		}
		events = append(events, event)
	}
	return events, nil
}

// personalizeValue checks one CSV value against its schema field.
func personalizeValue(field personalizeField, name, value string) error {
	if value == "" {
		if field.nullable || field.kind == "string" && name != "USER_ID" && name != "ITEM_ID" {
			return nil
		}
		return fmt.Errorf("%s is empty.", name)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s contains a control character.", name)
		}
	}
	switch field.kind {
	case "string":
		if (name == "USER_ID" || name == "ITEM_ID") && utf8.RuneCountInString(value) > personalizeMaxIDLength {
			return fmt.Errorf("%s is longer than %d characters.", name, personalizeMaxIDLength)
		}
	case "int", "long":
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || field.kind == "int" && (n < math.MinInt32 || n > math.MaxInt32) {
			return fmt.Errorf("%s is not an %s.", name, field.kind)
		}
		if name == "TIMESTAMP" && (n < 0 || n > personalizeMaxTimestamp) {
			return fmt.Errorf("TIMESTAMP must be Unix epoch seconds between 0 and %d.", personalizeMaxTimestamp)
		}
	case "float", "double":
		n, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return fmt.Errorf("%s is not a finite number.", name)
		}
	case "boolean":
		if !slices.Contains([]string{"True", "False", "true", "false", "1", "0"}, value) {
			return fmt.Errorf("%s is not a boolean (True, False, 1 or 0).", name)
		}
	}
	return nil
}

// personalizeImported reports whether a bulk import into the dataset succeeded.
func personalizeImported(db querier, region, dataset string) (bool, error) {
	jobs, err := list(db, personalizeModel, region, "datasetImportJob", "")
	if err != nil {
		return false, err
	}
	for _, job := range jobs {
		if dataText(job.Document["datasetArn"]) == dataset && dataText(job.Document["status"]) == "ACTIVE" {
			return true, nil
		}
	}
	return false, nil
}

// personalizeCreateImportJob runs CreateDatasetImportJob synchronously: the
// job is stored ACTIVE with the dataset's interactions replaced (FULL) or
// extended (INCREMENTAL), or CREATE FAILED with the reason and no data change.
func personalizeCreateImportJob(q *request) (map[string]any, error) {
	name, dataset, role := dataText(q.input["jobName"]), dataText(q.input["datasetArn"]), dataText(q.input["roleArn"])
	source, _ := q.input["dataSource"].(map[string]any)
	location := dataText(source["dataLocation"])
	bucket, key, err := personalizeS3(location)
	if err != nil {
		return nil, err
	}
	mode := dataText(q.input["importMode"])
	if mode == "" {
		mode = "FULL"
	}
	arn := q.personalizeARN("datasetImportJob", name)
	if err := q.authorize(dataset); err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if role != "" {
		if err := q.authorizeAction("iam:PassRole", role); err != nil {
			return nil, err
		}
	}
	tags, err := q.personalizeTags(arn)
	if err != nil {
		return nil, err
	}
	var job row
	err = q.commit(func(tx *sql.Tx) error {
		target, err := q.personalizeRow(tx, "dataset", dataset)
		if err != nil {
			return err
		}
		if strings.ToLower(dataText(target.Document["datasetType"])) != personalizeInteractionsType {
			return personalizeRefuse("The simulator imports only into Interactions datasets; %s is a %s dataset.", dataset, dataText(target.Document["datasetType"]))
		}
		if mode == "INCREMENTAL" {
			imported, err := personalizeImported(tx, q.region, dataset)
			if err != nil {
				return err
			}
			if !imported {
				return personalizeRefuse("The dataset has no bulk records yet; the first import must use the FULL import mode.")
			}
		}
		now := q.now().Format(time.RFC3339Nano)
		document := map[string]any{"jobName": name, "datasetImportJobArn": arn, "datasetArn": dataset,
			"dataSource": map[string]any{"dataLocation": location}, "importMode": mode,
			"creationDateTime": now, "lastUpdatedDateTime": now}
		if role != "" {
			document["roleArn"] = role
		}
		if _, ok := q.input["publishAttributionMetricsToS3"]; ok {
			document["publishAttributionMetricsToS3"] = false
		}
		reason, err := q.personalizeLoad(tx, target, role, bucket, key, mode)
		if err != nil {
			return err
		}
		document["status"] = "ACTIVE"
		if reason != "" {
			document["status"], document["failureReason"] = "CREATE FAILED", reason
		}
		job = row{ID: name, Name: name, ARN: arn, Document: document, Tags: tags}
		return q.personalizeInsert(tx, "datasetImportJob", &job)
	})
	if err != nil {
		return nil, err
	}
	return q.output(job, nil), nil
}

// personalizeLoad reads and stores the interactions of one import job inside
// its transaction. A data problem is returned as the job's failure reason and
// changes nothing; a storage error fails the request.
func (q *request) personalizeLoad(tx *sql.Tx, dataset row, role, bucket, key, mode string) (string, error) {
	// DeleteSchema is refused while a dataset uses the schema.
	schema, err := q.personalizeRow(tx, "schema", dataText(dataset.Document["schemaArn"]))
	if err != nil {
		return "", err
	}
	fields, err := personalizeSchemaFields(dataText(schema.Document["schema"]))
	if err != nil {
		return err.Error(), nil
	}
	if role == "" {
		return "The simulator reads S3 only with the job's IAM service role; set roleArn.", nil
	}
	if q.e.cfg.PersonalizeObject == nil {
		return "The simulator has no local S3 bridge for Amazon Personalize.", nil
	}
	data, err := q.e.cfg.PersonalizeObject(q.ctx, tx, PersonalizeObjectRequest{Region: q.region, Role: role, Bucket: bucket, Key: key, Max: personalizeMaxObjectBytes})
	var refused *PersonalizeObjectError
	if errors.As(err, &refused) {
		return refused.Message, nil
	}
	if err != nil {
		return "", err
	}
	var kept int
	if mode == "INCREMENTAL" {
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM aws_personalize_interactions WHERE dataset=?", dataset.ARN).Scan(&kept); err != nil {
			return "", err
		}
	}
	events, err := personalizeParse(data, fields, personalizeMaxRows-kept)
	if err != nil {
		return err.Error(), nil
	}
	if mode == "FULL" {
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_personalize_interactions WHERE dataset=?", dataset.ARN); err != nil {
			return "", err
		}
	}
	var next int64
	if err := tx.QueryRowContext(q.ctx, "SELECT coalesce(max(seq),0) FROM aws_personalize_interactions WHERE dataset=?", dataset.ARN).Scan(&next); err != nil {
		return "", err
	}
	insert, err := tx.PrepareContext(q.ctx, "INSERT INTO aws_personalize_interactions(dataset,seq,user_id,item_id,event_type,ts) VALUES(?,?,?,?,?,?)")
	if err != nil {
		return "", err
	}
	defer insert.Close()
	for _, event := range events {
		next++
		var kind any
		if event.hasType {
			kind = event.eventType
		}
		if _, err := insert.ExecContext(q.ctx, dataset.ARN, next, event.user, event.item, kind, event.ts); err != nil {
			return "", err
		}
	}
	return "", nil
}

// ---- Solutions ----

// personalizeSolutionCheck accepts only what the simulator trains: the
// Popularity-Count recipe, manual training, no AutoML, HPO or configuration.
func personalizeSolutionCheck(input map[string]any) error {
	if automl, _ := input["performAutoML"].(bool); automl {
		return personalizeRefuse("performAutoML is not supported by the simulator; set recipeArn to %s.", personalizeRecipe)
	}
	if recipe := dataText(input["recipeArn"]); recipe != personalizeRecipe {
		return personalizeRefuse("The simulator trains only the Popularity-Count recipe (%s); recipe %q is not supported.", personalizeRecipe, recipe)
	}
	if hpo, _ := input["performHPO"].(bool); hpo {
		return personalizeRefuse("performHPO is not supported: Popularity-Count has no exposed hyperparameters.")
	}
	if auto, ok := input["performAutoTraining"].(bool); !ok || auto {
		return personalizeRefuse("Automatic training is not supported by the simulator; set performAutoTraining to false and call CreateSolutionVersion.")
	}
	if incremental, _ := input["performIncrementalUpdate"].(bool); incremental {
		return personalizeRefuse("performIncrementalUpdate is supported only for the semantic-similarity recipe.")
	}
	if config, ok := input["solutionConfig"].(map[string]any); ok && len(config) > 0 {
		return personalizeRefuse("solutionConfig is not supported by the simulator: Popularity-Count is trained without configuration.")
	}
	if eventType := dataText(input["eventType"]); eventType != "" {
		if err := personalizeText("eventType", eventType); err != nil {
			return err
		}
	}
	return nil
}

// personalizeCreateSolution stores an ACTIVE solution of a dataset group.
func personalizeCreateSolution(q *request) (map[string]any, error) {
	name, group := dataText(q.input["name"]), dataText(q.input["datasetGroupArn"])
	arn := q.personalizeARN("solution", name)
	if err := q.authorize(group); err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	tags, err := q.personalizeTags(arn)
	if err != nil {
		return nil, err
	}
	var solution row
	err = q.commit(func(tx *sql.Tx) error {
		if _, err := q.personalizeRow(tx, "datasetGroup", group); err != nil {
			return err
		}
		solutions, err := list(tx, personalizeModel, q.region, "solution", "")
		if err != nil {
			return err
		}
		n := 0
		for _, s := range solutions {
			if dataText(s.Document["datasetGroupArn"]) == group {
				n++
			}
		}
		if n >= personalizeSolutionsPerGroup {
			return personalizeLimit("A dataset group holds at most %d active solutions.", personalizeSolutionsPerGroup)
		}
		now := q.now().Format(time.RFC3339Nano)
		document := map[string]any{"name": name, "solutionArn": arn, "datasetGroupArn": group, "recipeArn": personalizeRecipe,
			"performHPO": false, "performAutoML": false, "performAutoTraining": false, "status": "ACTIVE",
			"creationDateTime": now, "lastUpdatedDateTime": now}
		if _, ok := q.input["performIncrementalUpdate"]; ok {
			document["performIncrementalUpdate"] = false
		}
		if eventType := dataText(q.input["eventType"]); eventType != "" {
			document["eventType"] = eventType
		}
		if config, ok := q.input["solutionConfig"]; ok {
			document["solutionConfig"] = stored(config)
		}
		solution = row{ID: name, Name: name, ARN: arn, Document: document, Tags: tags}
		return q.personalizeInsert(tx, "solution", &solution)
	})
	if err != nil {
		return nil, err
	}
	return q.output(solution, nil), nil
}

// personalizeDeleteSolution deletes a solution and its versions. As the
// documentation requires, every campaign of the solution must be deleted first.
func personalizeDeleteSolution(q *request) (map[string]any, error) {
	arn := dataText(q.input["solutionArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		solution, err := q.personalizeRow(tx, "solution", arn)
		if err != nil {
			return err
		}
		campaigns, err := list(tx, personalizeModel, q.region, "campaign", "")
		if err != nil {
			return err
		}
		for _, c := range campaigns {
			if dataText(c.Document["solutionArn"]) == arn {
				return personalizeInUse("The campaign %s uses a version of the solution; delete it first.", c.ARN)
			}
		}
		versions, err := list(tx, personalizeModel, q.region, "solutionVersion", "")
		if err != nil {
			return err
		}
		for _, v := range versions {
			if dataText(v.Document["solutionArn"]) == arn {
				if err := deleteRow(tx, v); err != nil {
					return err
				}
			}
		}
		return deleteRow(tx, solution)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// ---- Solution versions ----

func personalizeVersionCheck(input map[string]any) error {
	switch dataText(input["trainingMode"]) {
	case "UPDATE":
		return personalizeRefuse("trainingMode UPDATE applies only to the User-Personalization recipe.")
	case "AUTOTRAIN":
		return personalizeRefuse("trainingMode AUTOTRAIN is used only by automatic training, which the simulator does not run.")
	}
	return nil
}

// personalizeTrain computes the Popularity-Count ranking of a dataset group
// in the version's transaction. It returns the failure reason when the data
// does not meet the documented training minimums.
func (q *request) personalizeTrain(tx *sql.Tx, group, eventType, version string) (string, error) {
	datasets, err := list(tx, personalizeModel, q.region, "dataset", "")
	if err != nil {
		return "", err
	}
	var interactions []string
	for _, d := range datasets {
		if dataText(d.Document["datasetGroupArn"]) == group && strings.ToLower(dataText(d.Document["datasetType"])) == personalizeInteractionsType {
			interactions = append(interactions, d.ARN)
		}
	}
	switch {
	case len(interactions) == 0:
		return "The dataset group has no Interactions dataset.", nil
	case len(interactions) > 1:
		return "The dataset group has more than one Interactions dataset.", nil
	}
	filter, args := "dataset=?", []any{interactions[0]}
	if eventType != "" {
		filter, args = "dataset=? AND event_type=?", append(args, eventType)
	}
	var records, users, active int64
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*), count(DISTINCT user_id) FROM aws_personalize_interactions WHERE "+filter, args...).Scan(&records, &users); err != nil {
		return "", err
	}
	if err := tx.QueryRowContext(q.ctx, "SELECT count(*) FROM (SELECT user_id FROM aws_personalize_interactions WHERE "+filter+" GROUP BY user_id HAVING count(*) >= 2)", args...).Scan(&active); err != nil {
		return "", err
	}
	switch {
	case records < personalizeMinInteractions:
		return fmt.Sprintf("Training needs at least %d interactions; the dataset has %d after event type filtering.", personalizeMinInteractions, records), nil
	case active < personalizeMinActiveUsers:
		return fmt.Sprintf("Training needs at least %d users with at least 2 interactions each; the dataset has %d.", personalizeMinActiveUsers, active), nil
	case active*100 < users*personalizeMinActivePercent:
		return fmt.Sprintf("Training needs at least %d percent of users to have at least 2 interactions.", personalizeMinActivePercent), nil
	}
	if _, err := tx.ExecContext(q.ctx, `INSERT INTO aws_personalize_rankings(version, rank, item_id, users)
		SELECT ?, row_number() OVER (ORDER BY users DESC, item_id), item_id, users FROM
		(SELECT item_id, count(DISTINCT user_id) AS users FROM aws_personalize_interactions WHERE `+filter+` GROUP BY item_id
		 ORDER BY users DESC, item_id LIMIT ?)`, append(append([]any{version}, args...), personalizeMaxResults)...); err != nil {
		return "", err
	}
	return "", nil
}

// personalizeCreateVersion trains a solution version synchronously: it is
// stored ACTIVE with its ranking, or CREATE FAILED with the reason.
func personalizeCreateVersion(q *request) (map[string]any, error) {
	solutionARN := dataText(q.input["solutionArn"])
	mode := dataText(q.input["trainingMode"])
	if mode == "" {
		mode = "FULL"
	}
	id, err := newID("hex:8", "")
	if err != nil {
		return nil, err
	}
	arn := solutionARN + "/" + id
	if err := q.authorize(solutionARN); err != nil {
		return nil, err
	}
	tags, err := q.personalizeTags(arn)
	if err != nil {
		return nil, err
	}
	var version row
	err = q.commit(func(tx *sql.Tx) error {
		solution, err := q.personalizeRow(tx, "solution", solutionARN)
		if err != nil {
			return err
		}
		versions, err := list(tx, personalizeModel, q.region, "solutionVersion", "")
		if err != nil {
			return err
		}
		n := 0
		for _, v := range versions {
			if dataText(v.Document["solutionArn"]) == solutionARN {
				n++
			}
		}
		if n >= personalizeMaxVersions {
			return personalizeLimit("The simulator keeps at most %d versions per solution.", personalizeMaxVersions)
		}
		group, eventType := dataText(solution.Document["datasetGroupArn"]), dataText(solution.Document["eventType"])
		now := q.now().Format(time.RFC3339Nano)
		document := map[string]any{"solutionVersionArn": arn, "solutionArn": solutionARN, "recipeArn": personalizeRecipe,
			"datasetGroupArn": group, "performHPO": false, "performAutoML": false, "trainingMode": mode, "trainingType": "MANUAL",
			"creationDateTime": now, "lastUpdatedDateTime": now}
		if name := dataText(q.input["name"]); name != "" {
			document["name"] = name
		}
		if eventType != "" {
			document["eventType"] = eventType
		}
		version = row{ID: id, Name: id, ARN: arn, Document: document, Tags: tags}
		// The row exists before its ranking rows reference it.
		document["status"] = "CREATE PENDING"
		if err := q.personalizeInsert(tx, "solutionVersion", &version); err != nil {
			return err
		}
		reason, err := q.personalizeTrain(tx, group, eventType, arn)
		if err != nil {
			return err
		}
		document["status"] = "ACTIVE"
		if reason != "" {
			document["status"], document["failureReason"] = "CREATE FAILED", reason
		}
		version.Generation = 1
		if err := updateRow(tx, version); err != nil {
			return err
		}
		version.Generation = 2
		summary := map[string]any{"solutionVersionArn": arn, "status": document["status"], "trainingMode": mode, "trainingType": "MANUAL",
			"creationDateTime": now, "lastUpdatedDateTime": now}
		if reason != "" {
			summary["failureReason"] = reason
		}
		solution.Document["latestSolutionVersion"] = summary
		return updateRow(tx, solution)
	})
	if err != nil {
		return nil, err
	}
	return q.output(version, nil), nil
}

// ---- Campaigns ----

// personalizeCampaignConfig refuses the campaign settings the simulator
// cannot honor for a Popularity-Count solution version.
func personalizeCampaignConfig(input map[string]any) error {
	config, _ := input["campaignConfig"].(map[string]any)
	if sync, _ := config["syncWithLatestSolutionVersion"].(bool); sync || strings.HasSuffix(dataText(input["solutionVersionArn"]), "/"+personalizeLatestVersion) {
		return personalizeRefuse("Automatic campaign updates (SolutionArn/$LATEST and syncWithLatestSolutionVersion) are not supported by the simulator; name a solution version.")
	}
	if metadata, _ := config["enableMetadataWithRecommendations"].(bool); metadata {
		return personalizeRefuse("Metadata in recommendations needs an Items dataset, which the simulator does not import.")
	}
	if _, ok := config["itemExplorationConfig"]; ok {
		return personalizeRefuse("itemExplorationConfig applies only to the User-Personalization recipe.")
	}
	if _, ok := config["rankingInfluence"]; ok {
		return personalizeRefuse("rankingInfluence is not supported by the simulator.")
	}
	return nil
}

// personalizeDeployable resolves an ACTIVE solution version of this Region.
func (q *request) personalizeDeployable(tx *sql.Tx, arn string) (row, error) {
	version, err := q.personalizeRow(tx, "solutionVersion", arn)
	if err != nil {
		return row{}, err
	}
	if status := dataText(version.Document["status"]); status != "ACTIVE" {
		return row{}, personalizeRefuse("The solution version %s is %s; only an ACTIVE solution version can be deployed.", arn, status)
	}
	return version, nil
}

// personalizeGroupCampaigns counts the campaigns of a dataset group, leaving
// out one campaign ARN.
func personalizeGroupCampaigns(db querier, region, group, except string) (int, error) {
	campaigns, err := list(db, personalizeModel, region, "campaign", "")
	if err != nil {
		return 0, err
	}
	n := 0
	for _, c := range campaigns {
		if c.ARN != except && dataText(c.Document["datasetGroupArn"]) == group {
			n++
		}
	}
	return n, nil
}

// personalizeCreateCampaign deploys an ACTIVE solution version. The campaign
// is ACTIVE at once. It keeps the solution and dataset group it belongs to
// beside the official members, for ListCampaigns and the per-group quota.
func personalizeCreateCampaign(q *request) (map[string]any, error) {
	name, versionARN := dataText(q.input["name"]), dataText(q.input["solutionVersionArn"])
	arn := q.personalizeARN("campaign", name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	solutionARN, _, ok := q.personalizeSolutionOf(versionARN)
	if !ok {
		return nil, personalizeMissing("solutionVersion", versionARN)
	}
	if err := q.authorize(solutionARN); err != nil {
		return nil, err
	}
	tags, err := q.personalizeTags(arn)
	if err != nil {
		return nil, err
	}
	var campaign row
	err = q.commit(func(tx *sql.Tx) error {
		version, err := q.personalizeDeployable(tx, versionARN)
		if err != nil {
			return err
		}
		group := dataText(version.Document["datasetGroupArn"])
		n, err := personalizeGroupCampaigns(tx, q.region, group, "")
		if err != nil {
			return err
		}
		if n >= personalizeCampaignsPerGroup {
			return personalizeLimit("A dataset group holds at most %d active campaigns.", personalizeCampaignsPerGroup)
		}
		now := q.now().Format(time.RFC3339Nano)
		document := map[string]any{"name": name, "campaignArn": arn, "solutionVersionArn": versionARN,
			"minProvisionedTPS": int64(1), "status": "ACTIVE", "creationDateTime": now, "lastUpdatedDateTime": now,
			"solutionArn": solutionARN, "datasetGroupArn": group}
		if tps, ok := q.input["minProvisionedTPS"]; ok {
			document["minProvisionedTPS"] = tps
		}
		if config, ok := q.input["campaignConfig"]; ok {
			document["campaignConfig"] = stored(config)
		}
		campaign = row{ID: name, Name: name, ARN: arn, Document: document, Tags: tags}
		return q.personalizeInsert(tx, "campaign", &campaign)
	})
	if err != nil {
		return nil, err
	}
	return q.output(campaign, nil), nil
}

// personalizeUpdateCampaign deploys another solution version or changes the
// throughput or configuration. The update is ACTIVE at once and is reported
// in latestCampaignUpdate.
func personalizeUpdateCampaign(q *request) (map[string]any, error) {
	arn := dataText(q.input["campaignArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var campaign row
	err := q.commit(func(tx *sql.Tx) error {
		var err error
		campaign, err = q.personalizeRow(tx, "campaign", arn)
		if err != nil {
			return err
		}
		document := campaign.Document
		if versionARN, ok := q.input["solutionVersionArn"].(string); ok {
			version, err := q.personalizeDeployable(tx, versionARN)
			if err != nil {
				return err
			}
			group := dataText(version.Document["datasetGroupArn"])
			if group != dataText(document["datasetGroupArn"]) {
				n, err := personalizeGroupCampaigns(tx, q.region, group, arn)
				if err != nil {
					return err
				}
				if n >= personalizeCampaignsPerGroup {
					return personalizeLimit("A dataset group holds at most %d active campaigns.", personalizeCampaignsPerGroup)
				}
			}
			document["solutionVersionArn"], document["solutionArn"], document["datasetGroupArn"] = versionARN, version.Document["solutionArn"], group
		}
		if tps, ok := q.input["minProvisionedTPS"]; ok {
			document["minProvisionedTPS"] = tps
		}
		if config, ok := q.input["campaignConfig"]; ok {
			document["campaignConfig"] = stored(config)
		}
		now := q.now().Format(time.RFC3339Nano)
		update := map[string]any{"solutionVersionArn": document["solutionVersionArn"], "minProvisionedTPS": document["minProvisionedTPS"],
			"status": "ACTIVE", "creationDateTime": now, "lastUpdatedDateTime": now}
		if config, ok := document["campaignConfig"]; ok {
			update["campaignConfig"] = config
		}
		document["latestCampaignUpdate"] = update
		document["lastUpdatedDateTime"] = now
		return updateRow(tx, campaign)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"campaignArn": arn}, nil
}

// ---- personalize-runtime ----

// personalizeRecommendCheck refuses GetRecommendations members the simulator
// cannot apply, before anything is read.
func personalizeRecommendCheck(input map[string]any) error {
	if _, ok := input["recommenderArn"]; ok {
		return personalizeRefuse("Recommenders are not supported by the simulator; use a campaignArn.")
	}
	if dataText(input["campaignArn"]) == "" {
		return personalizeRefuse("campaignArn is required.")
	}
	for _, member := range []string{"filterArn", "filterValues", "promotions", "metadataColumns", "context"} {
		if _, ok := input[member]; ok {
			return personalizeRefuse("%s is not supported by the simulator: Popularity-Count recommendations are returned unfiltered.", member)
		}
	}
	if dataText(input["userId"]) == "" {
		return personalizeRefuse("userId is required for a campaign of the USER_PERSONALIZATION recipe type.")
	}
	if n, ok := input["numResults"].(int64); ok && n > personalizeMaxResults {
		return personalizeRefuse("numResults must be at most %d.", personalizeMaxResults)
	}
	return nil
}

// personalizeRecommend returns the ranked items of the solution version the
// campaign deploys. Popularity-Count returns the same items for every user,
// so userId selects nothing; the documentation shows no score for it.
func personalizeRecommend(q *request) (map[string]any, error) {
	arn := dataText(q.input["campaignArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	limit := int64(personalizeDefaultResults)
	if n, ok := q.input["numResults"].(int64); ok {
		limit = n
	}
	items := []any{}
	err := personalizeRead(q.ctx, q.e.store.db, func(tx *sql.Tx) error {
		campaign, err := q.personalizeRow(tx, "campaign", arn)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(q.ctx, "SELECT item_id FROM aws_personalize_rankings WHERE version=? ORDER BY rank LIMIT ?", dataText(campaign.Document["solutionVersionArn"]), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item string
			if err := rows.Scan(&item); err != nil {
				return err
			}
			items = append(items, map[string]any{"itemId": item})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(q.official.Output, map[string]any{"itemList": items, "recommendationId": "RID-" + id}, 0)
	if !ok {
		return nil, errors.New("invalid personalize recommendation output")
	}
	return value.(map[string]any), nil
}

// personalizeRead runs a consistent read of a campaign and its ranking.
func personalizeRead(ctx context.Context, db *sql.DB, read func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return read(tx)
}

const personalizeRuntimeModel = "personalize-runtime"

// personalizeRuntime serves GetRecommendations for campaigns of the
// personalize control plane. It owns no resources of its own.
var personalizeRuntime = &Service{
	Model: personalizeRuntimeModel, Title: "Amazon Personalize Runtime", IAMPrefix: "personalize", Issues: []int{179},
	Ops: []Op{
		{Name: "GetRecommendations", Kind: Native, Check: personalizeRecommendCheck, Handle: personalizeRecommend},
	},
	Bounds: []string{
		"GetRecommendations returns the ranked items of the Popularity-Count solution version that the campaign deploys (see Amazon Personalize): the same items, in the same order, for every userId, at most numResults (default 25, at most 500), and no score, as the documentation states for Popularity-Count. recommendationId is RID- followed by a generated UUID and is not stored. userId is required (USER_PERSONALIZATION recipe type); itemId is accepted and not used, as documented for that recipe type. recommenderArn, filterArn, filterValues, promotions, metadataColumns and context are refused with InvalidInputException (HTTP 400) and nothing is read. A campaign that does not exist in the Region is ResourceNotFoundException (HTTP 404). IAM: personalize:GetRecommendations on the campaign ARN, before the campaign is read.",
		"GetPersonalizedRanking and GetActionRecommendations return UnknownOperationException with HTTP 501: the simulator has no PERSONALIZED_RANKING or PERSONALIZED_ACTIONS solution. personalize-events (PutEvents, PutItems, PutUsers) is a separate client and is not served.",
	},
}
