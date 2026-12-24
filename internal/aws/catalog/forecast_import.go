package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Amazon Forecast dataset import jobs read one CSV object from the local S3
// store through a role Forecast can assume, check every row against the
// dataset schema and record the job's field statistics and the dataset's
// imported size. Jobs are catalog rows (kind datasetImportJob under their
// dataset), so the generic tag operations reach them; the kind is not a
// specification resource, so the generic console lists jobs only through
// the Forecast panel, which calls ListDatasetImportJobs.
const forecastImportSchema = `CREATE TABLE IF NOT EXISTS aws_forecast_data(
 dataset TEXT PRIMARY KEY REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 bytes INTEGER NOT NULL CHECK(bytes >= 0), rows INTEGER NOT NULL CHECK(rows >= 0))`

const (
	forecastImportJobLimit = 1000    // quota page: maximum number of dataset import jobs
	forecastGroupMaxSets   = 3       // quota page: datasets in a dataset group, 1 for each type
	forecastObjectBytes    = 1 << 20 // simulator bound on one imported object
	forecastListDefault    = 100     // simulator page size when MaxResults is omitted
)

// ErrForecastRoleUnusable is returned by ForecastObjects.Role for a role that
// does not exist in the account or does not trust forecast.amazonaws.com.
var ErrForecastRoleUnusable = errors.New("forecast role unusable")

// ForecastObjects is the trusted local IAM and S3 bridge of dataset imports.
type ForecastObjects struct {
	// Role resolves a local IAM role that trusts forecast.amazonaws.com and
	// returns its identity policy evaluator.
	Role func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	// Read returns the current object of an existing bucket, or found false.
	Read func(ctx context.Context, tx *sql.Tx, bucket, key string, maxBytes int) (data []byte, found bool, err error)
}

var (
	forecastS3Path   = regexp.MustCompile(`^s3://([a-z0-9][a-z0-9.-]{1,61}[a-z0-9])/(.+)$`)
	forecastRoleARN  = regexp.MustCompile(`^arn:aws:iam::([0-9]{12}):role/[\w+=,.@/-]{1,512}$`)
	forecastTimeFull = "2006-01-02 15:04:05"
	forecastTimeDate = "2006-01-02"
)

func forecastInputFault(format string, args ...any) error {
	return &fault{kind: "validation", code: "InvalidInputException", message: fmt.Sprintf(format, args...)}
}

func forecastNotFound(format string, args ...any) error {
	return &fault{kind: "notfound", code: "ResourceNotFoundException", message: fmt.Sprintf(format, args...)}
}

// relaxForecastPatterns lets the members the published Arn pattern cannot
// hold through. The shared Arn shape requires the forecast service in every
// ARN, so no IAM role ARN could match it, and ListDatasetImportJobs filters
// take a status value under the same shape. Role ARNs get their own IAM role
// pattern and filter values only the length limit; the handler checks the
// value against its key. Frequency follows the CreateDataset API reference
// text (an integer followed by Y, M, W, D, H or min, the integer optional for
// the units the model lists bare) instead of its pattern, which admits only
// Y, M, W, D, H and five minute values.
func relaxForecastPatterns(model *Model) {
	if arn := model.Shapes["Arn"]; arn != nil {
		role := *arn
		role.Pattern = `^arn:([a-z\d-]+):iam::[0-9]{12}:role/.+$`
		model.Shapes["ForecastIAMRoleArn"] = &role
		value := *arn
		value.Pattern = ""
		model.Shapes["ForecastFilterValue"] = &value
	}
	for shapeName, member := range map[string]string{"S3Config": "RoleArn", "EncryptionConfig": "RoleArn"} {
		if shape := model.Shapes[shapeName]; shape != nil {
			if m, ok := shape.Members[member]; ok && m.Shape == "Arn" {
				m.Shape = "ForecastIAMRoleArn"
				shape.Members[member] = m
			}
		}
	}
	if shape := model.Shapes["Filter"]; shape != nil {
		if m, ok := shape.Members["Value"]; ok && m.Shape == "Arn" {
			m.Shape = "ForecastFilterValue"
			shape.Members["Value"] = m
		}
	}
	if shape := model.Shapes["Frequency"]; shape != nil && shape.Pattern == `^Y|M|W|D|H|30min|15min|10min|5min|1min$` {
		shape.Pattern = `^([1-9][0-9]?)?(Y|M|W|D|H)$|^[1-9][0-9]?min$`
	}
}

// forecastDatasetRow resolves a dataset of this Region by its ARN only.
func (q *request) forecastDatasetRow(db querier, arn string) (row, error) {
	r, err := findARN(db, "forecast", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != "dataset" || r.Region != q.region) {
		return row{}, forecastNotFound("The dataset %s does not exist.", arn)
	}
	return r, err
}

// forecastGroupDatasets checks the DatasetArns of a dataset group: each names
// a dataset of the group's Region whose Domain equals the group's, and the
// group holds at most one dataset of each type.
func forecastGroupDatasets(db querier, region, domain string, document map[string]any) error {
	arns, _ := document["DatasetArns"].([]any)
	if len(arns) > forecastGroupMaxSets {
		return forecastInputFault("A dataset group holds at most 3 datasets, one of each dataset type.")
	}
	types := map[string]bool{}
	for _, item := range arns {
		arn, _ := item.(string)
		dataset, err := findARN(db, "forecast", arn)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (dataset.Kind != "dataset" || dataset.Region != region) {
			return forecastNotFound("The dataset %s does not exist.", arn)
		}
		if err != nil {
			return err
		}
		if dataset.Document["Domain"] != domain {
			return forecastInputFault("The dataset %s has domain %v, but the dataset group has domain %s.", arn, dataset.Document["Domain"], domain)
		}
		kind, _ := dataset.Document["DatasetType"].(string)
		if types[kind] {
			return forecastInputFault("A dataset group holds at most one dataset of each type; %s appears twice.", kind)
		}
		types[kind] = true
	}
	return nil
}

func forecastCheckGroupCreate(db querier, r row) error {
	domain, _ := r.Document["Domain"].(string)
	return forecastGroupDatasets(db, r.Region, domain, r.Document)
}

// forecastUpdateDatasetGroup replaces the datasets of a group. The service
// authorization reference lists the dataset and the dataset group resources,
// so the action is checked on the group and on every named dataset.
func forecastUpdateDatasetGroup(q *request) (map[string]any, error) {
	groupARN, _ := q.input["DatasetGroupArn"].(string)
	arns, _ := q.input["DatasetArns"].([]any)
	if err := q.authorize(groupARN); err != nil {
		return nil, err
	}
	for _, item := range arns {
		if err := q.authorize(item.(string)); err != nil {
			return nil, err
		}
	}
	err := q.commit(func(tx *sql.Tx) error {
		group, err := findARN(tx, "forecast", groupARN)
		if errors.Is(err, sql.ErrNoRows) || err == nil && (group.Kind != "datasetGroup" || group.Region != q.region) {
			return forecastNotFound("The dataset group %s does not exist.", groupARN)
		}
		if err != nil {
			return err
		}
		domain, _ := group.Document["Domain"].(string)
		if err := forecastGroupDatasets(tx, q.region, domain, map[string]any{"DatasetArns": arns}); err != nil {
			return err
		}
		document := make(map[string]any, len(group.Document)+1)
		for k, v := range group.Document {
			document[k] = v
		}
		document["DatasetArns"] = arns
		document["LastModificationTime"] = q.now().Format(time.RFC3339Nano)
		group.Document = document
		return updateRow(tx, group)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

// forecastImportInput checks what the simulator does not implement before
// anything is authorized or read.
func forecastImportInput(input map[string]any) error {
	source, _ := input["DataSource"].(map[string]any)
	s3, _ := source["S3Config"].(map[string]any)
	if _, ok := s3["KMSKeyArn"]; ok {
		return forecastInputFault("KMSKeyArn is not supported: the simulator imports unencrypted objects only.")
	}
	path, _ := s3["Path"].(string)
	if match := forecastS3Path.FindStringSubmatch(path); match == nil || strings.HasSuffix(match[2], "/") {
		return forecastInputFault("Path must name one object as s3://bucket/key; importing a bucket or a folder is not supported by the simulator.")
	}
	role, _ := s3["RoleArn"].(string)
	if match := forecastRoleARN.FindStringSubmatch(role); match == nil {
		return forecastInputFault("RoleArn must be the ARN of an IAM role in your account.")
	}
	for _, member := range []string{"TimeZone", "GeolocationFormat"} {
		if _, ok := input[member]; ok {
			return forecastInputFault("%s is not supported by the simulator: timestamps are imported as written.", member)
		}
	}
	if input["UseGeolocationForTimeZone"] == true {
		return forecastInputFault("UseGeolocationForTimeZone is not supported by the simulator.")
	}
	if format, ok := input["Format"].(string); ok && format != "CSV" {
		return forecastInputFault("Format %s is not supported by the simulator; only CSV is imported.", format)
	}
	if format, ok := input["TimestampFormat"].(string); ok && format != "yyyy-MM-dd" && format != "yyyy-MM-dd HH:mm:ss" {
		return forecastInputFault("TimestampFormat must be yyyy-MM-dd or yyyy-MM-dd HH:mm:ss.")
	}
	return ml2ReservedTagKeys(input, "Tags", "Key", "InvalidInputException")
}

type forecastStats struct {
	count, nulls, nans int64
	distinct           map[string]bool
	numeric            bool
	values             int64
	min, max           forecastNumber
	sum, squares       big.Float
}

// forecastNumber keeps a value exactly, with its text in the statistics.
type forecastNumber struct {
	value *big.Float
	text  string
}

// forecastExactBits holds the sum and the sum of squares of a whole object
// without rounding. A squared float64 is a multiple of 2^-2148 below 2^2048.
// An object has fewer than 2^20 values. Eight more bits keep a quotient or a
// square root on its side of the midpoint between two float64 values: a
// deviation that is not a midpoint is more than 2^-3215 away from it.
const forecastExactBits = 2148 + 2048 + 40 + 8

func (s *forecastStats) output() map[string]any {
	out := map[string]any{"Count": s.count, "CountDistinct": int64(len(s.distinct)), "CountNull": s.nulls, "CountNan": s.nans}
	if s.numeric && s.values > 0 {
		out["Min"], out["Max"] = s.min.text, s.max.text
		out["Avg"], out["Stddev"] = s.averages()
	}
	return out
}

// averages returns the mean and the population standard deviation, each as the
// float64 nearest to the exact result. Neither row order nor the processor
// changes them.
func (s *forecastStats) averages() (float64, float64) {
	exact := func() *big.Float { return new(big.Float).SetPrec(forecastExactBits) }
	n := big.NewFloat(float64(s.values))
	// n² times the variance is n times the sum of squares minus the squared sum.
	spread := exact().Sub(exact().Mul(n, &s.squares), exact().Mul(&s.sum, &s.sum))
	mean, _ := exact().Quo(&s.sum, n).Float64()
	deviation, _ := exact().Quo(exact().Sqrt(spread), n).Float64()
	return mean, deviation
}

// forecastParse checks every row of a CSV object against the dataset schema
// and returns field statistics, the row count, or a reason for CREATE_FAILED.
// each, when given, receives the fields of every row that passed the checks; it
// must not keep the slice.
func forecastParse(data []byte, dataset row, timestampFormat string, each func(fields []string)) (map[string]any, int64, string) {
	schema, _ := dataset.Document["Schema"].(map[string]any)
	attributes, _ := schema["Attributes"].([]any)
	if len(attributes) == 0 {
		return nil, 0, "The dataset has no schema attributes."
	}
	names := make([]string, len(attributes))
	types := make([]string, len(attributes))
	stats := make([]*forecastStats, len(attributes))
	for i, item := range attributes {
		attribute, _ := item.(map[string]any)
		names[i], _ = attribute["AttributeName"].(string)
		types[i], _ = attribute["AttributeType"].(string)
		if types[i] == "geolocation" {
			return nil, 0, "Attribute " + names[i] + " is a geolocation, which the simulator does not import."
		}
		stats[i] = &forecastStats{distinct: map[string]bool{}, numeric: types[i] == "integer" || types[i] == "float"}
	}
	layout := forecastLayout(timestampFormat)
	reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	reader.FieldsPerRecord = -1
	reader.ReuseRecord = true
	var rows int64
	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, 0, fmt.Sprintf("The object is not valid CSV: %v.", err)
		}
		line, _ := reader.FieldPos(0)
		if len(record) != len(attributes) {
			return nil, 0, fmt.Sprintf("Line %d has %d fields; the dataset schema has %d attributes in this order: %s.", line, len(record), len(attributes), strings.Join(names, ", "))
		}
		rows++
		for i, value := range record {
			if strings.IndexFunc(value, unicode.IsControl) >= 0 {
				return nil, 0, fmt.Sprintf("Line %d, attribute %s holds a control character.", line, names[i])
			}
			s := stats[i]
			if value == "" {
				if !s.numeric {
					return nil, 0, fmt.Sprintf("Line %d, attribute %s is empty; only integer and float attributes may be missing.", line, names[i])
				}
				s.nulls++
				continue
			}
			s.count++
			s.distinct[value] = true
			switch types[i] {
			case "integer":
				n, err := strconv.ParseInt(value, 10, 64)
				if err != nil {
					return nil, 0, fmt.Sprintf("Line %d, attribute %s: %q is not an integer.", line, names[i], value)
				}
				s.add(new(big.Float).SetInt64(n), strconv.FormatInt(n, 10))
			case "float":
				f, err := strconv.ParseFloat(value, 64)
				if err != nil || math.IsInf(f, 0) {
					return nil, 0, fmt.Sprintf("Line %d, attribute %s: %q is not a finite float.", line, names[i], value)
				}
				if math.IsNaN(f) {
					s.nans++
					continue
				}
				if f == 0 {
					f = 0 // Drop the sign: -0 and 0 are the same minimum or maximum.
				}
				s.add(big.NewFloat(f), strconv.FormatFloat(f, 'g', -1, 64))
			case "timestamp":
				if _, err := time.Parse(layout, value); err != nil {
					return nil, 0, fmt.Sprintf("Line %d, attribute %s: %q does not have the timestamp format %s.", line, names[i], value, map[string]string{forecastTimeDate: "yyyy-MM-dd", forecastTimeFull: "yyyy-MM-dd HH:mm:ss"}[layout])
				}
			}
		}
		if each != nil {
			each(record)
		}
	}
	if rows == 0 {
		return nil, 0, "The object holds no rows."
	}
	out := map[string]any{}
	for i, name := range names {
		out[name] = stats[i].output()
	}
	return out, rows, ""
}

func forecastLayout(timestampFormat string) string {
	if timestampFormat == "yyyy-MM-dd" {
		return forecastTimeDate
	}
	return forecastTimeFull
}

func (s *forecastStats) add(value *big.Float, text string) {
	number := forecastNumber{value, text}
	if s.values == 0 || value.Cmp(s.min.value) < 0 {
		s.min = number
	}
	if s.values == 0 || value.Cmp(s.max.value) > 0 {
		s.max = number
	}
	s.values++
	s.sum.SetPrec(forecastExactBits).Add(&s.sum, value)
	square := new(big.Float).SetPrec(forecastExactBits).Mul(value, value)
	s.squares.SetPrec(forecastExactBits).Add(&s.squares, square)
}

func forecastCreateDatasetImportJob(q *request) (map[string]any, error) {
	if err := forecastImportInput(q.input); err != nil {
		return nil, err
	}
	datasetARN, _ := q.input["DatasetArn"].(string)
	name, _ := q.input["DatasetImportJobName"].(string)
	datasetName, ok := strings.CutPrefix(datasetARN, "arn:aws:forecast:"+q.region+":"+q.e.cfg.Account+":dataset/")
	if !ok || datasetName == "" || strings.Contains(datasetName, "/") {
		if err := q.authorize("arn:aws:forecast:" + q.region + ":" + q.e.cfg.Account + ":dataset-import-job/*"); err != nil {
			return nil, err
		}
		return nil, forecastNotFound("The dataset %s does not exist.", datasetARN)
	}
	jobARN := "arn:aws:forecast:" + q.region + ":" + q.e.cfg.Account + ":dataset-import-job/" + datasetName + "/" + name
	source := q.input["DataSource"].(map[string]any)["S3Config"].(map[string]any)
	roleARN := source["RoleArn"].(string)
	tags := map[string]string{}
	for _, item := range anyList(q.input["Tags"]) {
		pair, _ := item.(map[string]any)
		key, _ := pair["Key"].(string)
		value, _ := pair["Value"].(string)
		tags[key] = value
	}
	if len(tags) > maxTagsPerResource {
		return nil, &fault{kind: "limit", code: "LimitExceededException", message: "A resource holds at most 50 tags."}
	}
	if err := q.authorize(jobARN); err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", roleARN); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("forecast:TagResource", jobARN); err != nil {
			return nil, err
		}
	}
	if q.e.cfg.ForecastS3 == nil {
		return nil, forecastInputFault("This provider has no local S3 store for dataset imports.")
	}
	if match := forecastRoleARN.FindStringSubmatch(roleARN); match[1] != q.e.cfg.Account {
		return nil, forecastInputFault("Passing a role across accounts is not allowed.")
	}
	path := forecastS3Path.FindStringSubmatch(source["Path"].(string))
	bucket, key := path[1], path[2]
	timestampFormat, _ := q.input["TimestampFormat"].(string)
	mode, _ := q.input["ImportMode"].(string)
	if mode == "" {
		mode = "FULL"
	}
	now := q.now().Format(time.RFC3339Nano)
	err := q.commit(func(tx *sql.Tx) error {
		dataset, err := q.forecastDatasetRow(tx, datasetARN)
		if err != nil {
			return err
		}
		if frequency, _ := dataset.Document["DataFrequency"].(string); timestampFormat == "yyyy-MM-dd" && frequency != "" && !strings.ContainsAny(frequency[len(frequency)-1:], "YMWD") {
			return forecastInputFault("TimestampFormat yyyy-MM-dd is supported only for the Y, M, W and D data frequencies.")
		}
		if taken, err := nameTaken(tx, "forecast", q.region, "datasetImportJob", dataset.ID, name); err != nil {
			return err
		} else if taken {
			return &fault{kind: "conflict", code: "ResourceAlreadyExistsException", message: "A dataset import job named " + name + " already exists for this dataset."}
		}
		var jobs int
		if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='forecast' AND region=? AND kind='datasetImportJob'", q.region).Scan(&jobs); err != nil {
			return err
		}
		if jobs >= forecastImportJobLimit {
			return &fault{kind: "limit", code: "LimitExceededException", message: fmt.Sprintf("A Region holds at most %d dataset import jobs.", forecastImportJobLimit)}
		}
		document := map[string]any{"DatasetImportJobName": name, "DatasetImportJobArn": jobARN, "DatasetArn": datasetARN,
			"DataSource": q.input["DataSource"], "Format": "CSV", "ImportMode": mode, "CreationTime": now, "LastModificationTime": now}
		if timestampFormat != "" {
			document["TimestampFormat"] = timestampFormat
		}
		failure, err := q.forecastRunImport(tx, dataset, document, roleARN, bucket, key, timestampFormat, mode)
		if err != nil {
			return err
		}
		if failure != "" {
			document["Status"], document["Message"] = "CREATE_FAILED", failure
		} else {
			document["Status"] = "ACTIVE"
		}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		return insertRow(tx, row{Service: "forecast", Region: q.region, Kind: "datasetImportJob", Parent: dataset.ID, ID: name, Name: name,
			ARN: jobARN, Document: stored(document).(map[string]any), Tags: tags, Seq: seq})
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"DatasetImportJobArn": jobARN}, nil
}

// forecastRunImport does the work of one import inside the create
// transaction. A failure the data or the role causes is returned as the
// job's Message and changes nothing of the dataset; a storage error fails
// the request.
func (q *request) forecastRunImport(tx *sql.Tx, dataset row, document map[string]any, roleARN, bucket, key, timestampFormat, mode string) (string, error) {
	allowed, err := q.e.cfg.ForecastS3.Role(q.ctx, tx, roleARN)
	if errors.Is(err, ErrForecastRoleUnusable) {
		return "Amazon Forecast cannot assume the role " + roleARN + ": it does not exist or does not trust forecast.amazonaws.com.", nil
	}
	if err != nil {
		return "", err
	}
	if !allowed("s3:GetObject", "arn:aws:s3:::"+bucket+"/"+key) {
		return "The role " + roleARN + " is not allowed s3:GetObject on s3://" + bucket + "/" + key + ".", nil
	}
	data, found, err := q.e.cfg.ForecastS3.Read(q.ctx, tx, bucket, key, forecastObjectBytes)
	if err != nil {
		return "", err
	}
	if !found {
		return "The object s3://" + bucket + "/" + key + " does not exist or is larger than the simulator's 1 MiB import bound.", nil
	}
	statistics, rows, failure := forecastParse(data, dataset, timestampFormat, nil)
	if failure != "" {
		return failure, nil
	}
	var stored int64
	if mode == "INCREMENTAL" {
		if err := tx.QueryRow("SELECT COALESCE((SELECT bytes FROM aws_forecast_data WHERE dataset=?),0)", dataset.ARN).Scan(&stored); err != nil {
			return "", err
		}
	}
	size := stored + int64(len(data))
	if dataset.Document["DatasetType"] == forecastTargetType {
		if size > forecastDatasetBytes {
			return "The dataset would hold more than the simulator's bound of 8 MiB of imported target data.", nil
		}
		if err := forecastKeepObject(tx, dataset.ARN, document["DatasetImportJobArn"], timestampFormat, mode, data); err != nil {
			return "", err
		}
	}
	if _, err := tx.Exec(`INSERT INTO aws_forecast_data(dataset, bytes, rows) VALUES(?,?,?)
 ON CONFLICT(dataset) DO UPDATE SET bytes=excluded.bytes, rows=CASE WHEN ? THEN aws_forecast_data.rows+excluded.rows ELSE excluded.rows END`,
		dataset.ARN, size, rows, mode == "INCREMENTAL"); err != nil {
		return "", err
	}
	document["FieldStatistics"] = statistics
	document["DataSize"] = float64(size) / 1e9
	return "", nil
}

// forecastDatasetInUse refuses deleting a dataset that still has import jobs,
// in the delete transaction.
func forecastDatasetInUse(tx querier, dataset row) error {
	var jobs int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_resources WHERE service='forecast' AND region=? AND kind='datasetImportJob' AND parent=?", dataset.Region, dataset.ID).Scan(&jobs); err != nil {
		return err
	}
	if jobs > 0 {
		return &fault{kind: "dependents", code: "ResourceInUseException", message: "The dataset has dataset import jobs; delete them first."}
	}
	return nil
}

// forecastJobRow resolves an import job of this Region by its ARN only.
func (q *request) forecastJobRow(db querier, arn string) (row, error) {
	r, err := findARN(db, "forecast", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != "datasetImportJob" || r.Region != q.region) {
		return row{}, forecastNotFound("The dataset import job %s does not exist.", arn)
	}
	return r, err
}

func (q *request) forecastProject(shape string, document map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	value, ok := enc.project(shape, document, 0)
	if !ok {
		return nil, fmt.Errorf("forecast %s is not representable", shape)
	}
	return value.(map[string]any), nil
}

func forecastDescribeDatasetImportJob(q *request) (map[string]any, error) {
	arn, _ := q.input["DatasetImportJobArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	job, err := q.forecastJobRow(q.e.store.db, arn)
	if err != nil {
		return nil, err
	}
	return q.forecastProject(q.official.Output, job.Document)
}

func forecastDeleteDatasetImportJob(q *request) (map[string]any, error) {
	arn, _ := q.input["DatasetImportJobArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	err := q.commit(func(tx *sql.Tx) error {
		job, err := q.forecastJobRow(tx, arn)
		if err != nil {
			return err
		}
		return deleteRow(tx, job)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{}, nil
}

var forecastStatuses = []string{"ACTIVE", "CREATE_PENDING", "CREATE_IN_PROGRESS", "CREATE_FAILED", "DELETE_PENDING", "DELETE_IN_PROGRESS",
	"DELETE_FAILED", "CREATE_STOPPING", "CREATE_STOPPED"}

// forecastList lists the rows of one kind of a Region in creation order.
// Filters take the documented keys with IS or IS_NOT.
func forecastList(kind, member string, keys ...string) func(*request) (map[string]any, error) {
	return func(q *request) (map[string]any, error) {
		filters := anyList(q.input["Filters"])
		for _, item := range filters {
			filter, _ := item.(map[string]any)
			key, _ := filter["Key"].(string)
			value, _ := filter["Value"].(string)
			if !slices.Contains(keys, key) {
				return nil, forecastInputFault("Filter keys are %s.", strings.Join(keys, ", "))
			}
			if key == "Status" && !slices.Contains(forecastStatuses, value) {
				return nil, forecastInputFault("The Status filter value %q is not a status of this resource.", value)
			}
		}
		if err := q.authorize("*"); err != nil {
			return nil, err
		}
		limit := forecastListDefault
		if n, ok := q.input["MaxResults"].(int64); ok {
			limit = int(n)
		}
		after, scope := int64(0), fingerprint(map[string]any{"Filters": filters})
		if token, ok := q.input["NextToken"].(string); ok {
			if after, ok = pageAfter(token, q.op.Name, q.region, scope); !ok {
				return nil, &fault{kind: "validation", code: "InvalidNextTokenException", message: "The NextToken is not valid."}
			}
		}
		rows, err := q.e.store.db.Query("SELECT "+columns+" FROM aws_catalog_resources WHERE service='forecast' AND region=? AND kind=? AND seq>? ORDER BY seq", q.region, kind, after)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		listed := []any{}
		out := map[string]any{}
		var last int64
		for rows.Next() {
			r, err := scanRow(rows)
			if err != nil {
				return nil, err
			}
			if !forecastFiltersMatch(filters, r.Document) {
				continue
			}
			if len(listed) == limit {
				out["NextToken"] = pageToken(q.op.Name, q.region, scope, last)
				break
			}
			listed = append(listed, r.Document)
			last = r.Seq
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		out[member] = listed
		return q.forecastProject(q.official.Output, out)
	}
}

func forecastFiltersMatch(filters []any, document map[string]any) bool {
	for _, item := range filters {
		filter, _ := item.(map[string]any)
		key, _ := filter["Key"].(string)
		equal := document[key] == filter["Value"]
		if equal != (filter["Condition"] == "IS") {
			return false
		}
	}
	return true
}
