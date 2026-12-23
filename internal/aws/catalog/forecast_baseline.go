package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Amazon Forecast predictors and forecasts, computed by one baseline that this
// simulator defines. It is not an Amazon Forecast algorithm, and its ARN says
// so: CreatePredictor accepts no other AlgorithmArn.
//
// Training sums the imported target values per item and forecast period, sets
// periods without a value to 0 (the documented default aggregation and
// filling) and keeps the series. A forecast step takes the item's own values
// at the same position of the season (forecastPeriods.season) as its sample;
// an item with less than two seasons uses all its values. A quantile is the
// smallest sample value that at least that share of the sample does not
// exceed, and mean is the sample's average.
//
// Both operations finish inside the request, so a stored predictor or forecast
// is always ACTIVE and what cannot be computed is refused.
const forecastAlgorithm = "arn:aws:forecast:::algorithm/TenkaCloudSimulator-Seasonal-Empirical-Baseline"

// aws_forecast_objects keeps the imported objects a target dataset consists of
// in import order; aws_forecast_values keeps one forecastSeries per item of a
// predictor or a forecast. They are stored just before their owner's row, so
// that reference is checked at the commit.
const forecastBaselineSchema = `CREATE TABLE IF NOT EXISTS aws_forecast_objects(
 id INTEGER PRIMARY KEY, dataset TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE,
 job TEXT NOT NULL, format TEXT NOT NULL, data BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS aws_forecast_objects_dataset ON aws_forecast_objects(dataset, id);
CREATE TABLE IF NOT EXISTS aws_forecast_values(
 owner TEXT NOT NULL REFERENCES aws_catalog_resources(arn) ON DELETE CASCADE DEFERRABLE INITIALLY DEFERRED,
 item TEXT NOT NULL, data BLOB NOT NULL, PRIMARY KEY(owner, item))`

const (
	forecastTargetType     = "TARGET_TIME_SERIES"
	forecastHorizonLimit   = 500     // CreatePredictor: lesser of 500 steps or 1/3 of the dataset length
	forecastTypeLimit      = 5       // CreatePredictor: up to five forecast types
	forecastDatasetBytes   = 8 << 20 // simulator bound on the imported bytes of one target dataset
	forecastStoredBytes    = 64 << 20
	forecastValueLimit     = 100_000 // simulator bound on the values of one predictor or forecast
	forecastLargestValue   = 1e300   // keeps every sum of forecastValueLimit values finite
	forecastQueryTimestamp = "2006-01-02T15:04:05"
)

// forecastTargets names the item and target attributes of each domain's
// target time series (the domain pages of the developer guide).
var forecastTargets = map[string][2]string{
	"RETAIL": {"item_id", "demand"}, "CUSTOM": {"item_id", "target_value"}, "INVENTORY_PLANNING": {"item_id", "demand"},
	"EC2_CAPACITY": {"instance_type", "number_of_instances"}, "WORK_FORCE": {"workforce_type", "workforce_demand"},
	"WEB_TRAFFIC": {"item_id", "value"}, "METRICS": {"metric_name", "metric_value"},
}

// forecastPeriods numbers the periods of a forecast frequency. They start at
// the documented default time boundaries: the top of the minute or hour,
// midnight, Monday, the first of the month and January 1.
type forecastPeriods struct {
	seconds, offset, months int64
	// season is the number of periods after which the baseline expects the
	// series to repeat: a day of minutes or hours, a week of days, a year of
	// weeks or months. Years have no season.
	season int
}

// forecastPeriodsOf reports false for a count that would leave a remainder in
// the next larger unit, whose periods the documentation does not place.
func forecastPeriodsOf(frequency string) (forecastPeriods, bool) {
	unit, count := forecastUnit(frequency)
	n := int64(count)
	switch {
	case unit == "min" && 60%count == 0:
		return forecastPeriods{seconds: 60 * n, season: 1440 / count}, true
	case unit == "H" && 24%count == 0:
		return forecastPeriods{seconds: 3600 * n, season: 24 / count}, true
	case unit == "D" && count == 1:
		return forecastPeriods{seconds: 86400, season: 7}, true
	case unit == "W" && count == 1:
		return forecastPeriods{seconds: 7 * 86400, offset: 4 * 86400, season: 52}, true // 1970-01-05 is a Monday
	case unit == "M" && 12%count == 0:
		return forecastPeriods{months: n, season: 12 / count}, true
	case unit == "Y":
		return forecastPeriods{months: 12, season: 1}, true
	}
	return forecastPeriods{}, false
}

func forecastUnit(frequency string) (string, int) {
	match := forecastFrequency.FindStringSubmatch(frequency)
	if match == nil {
		return "", 1
	}
	count, _ := strconv.Atoi(match[1])
	return match[2], max(count, 1)
}

// forecastSeconds is the nominal length of a frequency, to compare two.
func forecastSeconds(frequency string) int {
	unit, count := forecastUnit(frequency)
	return count * map[string]int{"min": 60, "H": 3600, "D": 86400, "W": 604800, "M": 2629746, "Y": 31556952}[unit]
}

func (p forecastPeriods) index(at time.Time) int64 {
	if p.months > 0 {
		return (int64(at.Year())*12 + int64(at.Month()) - 1) / p.months
	}
	seconds := at.Unix() - p.offset
	index := seconds / p.seconds
	if seconds%p.seconds < 0 {
		index--
	}
	return index
}

func (p forecastPeriods) start(index int64) time.Time {
	if p.months > 0 {
		return time.Date(0, time.Month(index*p.months+1), 1, 0, 0, 0, 0, time.UTC)
	}
	return time.Unix(index*p.seconds+p.offset, 0).UTC()
}

// forecastSeries holds consecutive values of one item from the period Start:
// "observed" in a predictor, one list per forecast type in a forecast.
type forecastSeries struct {
	Frequency string               `json:"frequency"`
	Start     int64                `json:"start"`
	Values    map[string][]float64 `json:"values"`
}

// forecastItem is the key of an item, spelled like the QueryForecast filter.
func forecastItem(attribute, value string) string { return attribute + "=" + value }

// forecastOnly refuses every member the baseline gives no meaning to.
func forecastOnly(value any, path string, members ...string) error {
	object, _ := value.(map[string]any)
	for _, name := range slices.Sorted(maps.Keys(object)) {
		if !slices.Contains(members, name) {
			return forecastInputFault("%s%s is not supported by the simulator's baseline.", path, name)
		}
	}
	return nil
}

// forecastQuantile names a forecast type as QueryForecast does (p10, mean) and
// returns the percentage of a quantile.
func forecastQuantile(kind string) (string, int) {
	if kind == "mean" {
		return kind, 0
	}
	digits := strings.TrimPrefix(strings.TrimPrefix(kind, "0"), ".")
	if len(digits) == 1 {
		digits += "0"
	}
	percent, _ := strconv.Atoi(digits)
	return "p" + strconv.Itoa(percent), percent
}

func forecastCheckTypes(value any) error {
	kinds := anyList(value)
	if len(kinds) > forecastTypeLimit {
		return forecastInputFault("At most %d forecast types can be specified.", forecastTypeLimit)
	}
	seen := map[string]bool{}
	for _, item := range kinds {
		kind, _ := item.(string)
		name, percent := forecastQuantile(kind)
		if name != "mean" && percent == 0 || seen[name] {
			return forecastInputFault("Forecast types are mean and distinct quantiles from 0.01 to 0.99; %s is zero or repeated.", kind)
		}
		seen[name] = true
	}
	return nil
}

func forecastPredictorInput(input map[string]any) error {
	for _, member := range []string{"PerformAutoML", "PerformHPO"} {
		if input[member] == true {
			return forecastInputFault("%s is not supported: the simulator has one baseline and nothing to choose or tune.", member)
		}
	}
	if input["AlgorithmArn"] != forecastAlgorithm {
		return forecastInputFault("AlgorithmArn must be %s, the simulator's own baseline; the simulator has none of the Amazon Forecast algorithms.", forecastAlgorithm)
	}
	if err := errors.Join(
		forecastOnly(input, "", "PredictorName", "AlgorithmArn", "ForecastHorizon", "ForecastTypes", "PerformAutoML", "PerformHPO", "InputDataConfig", "FeaturizationConfig", "Tags"),
		forecastOnly(input["InputDataConfig"], "InputDataConfig.", "DatasetGroupArn"),
		forecastOnly(input["FeaturizationConfig"], "FeaturizationConfig.", "ForecastFrequency"),
	); err != nil {
		return err
	}
	if horizon, _ := Number(input["ForecastHorizon"]); horizon < 1 || horizon > forecastHorizonLimit {
		return forecastInputFault("ForecastHorizon must be 1 to %d.", forecastHorizonLimit)
	}
	frequency, _ := lookupPath(input, "FeaturizationConfig.ForecastFrequency").(string)
	if _, ok := forecastPeriodsOf(frequency); !ok {
		return forecastInputFault("ForecastFrequency %s is not supported by the simulator's baseline: use D, W, Y, or a count of min, H or M that divides an hour, a day or a year.", frequency)
	}
	if err := forecastCheckTypes(input["ForecastTypes"]); err != nil {
		return err
	}
	return ml2ReservedTagKeys(input, "Tags", "Key", "InvalidInputException")
}

func forecastForecastInput(input map[string]any) error {
	if err := forecastOnly(input, "", "ForecastName", "PredictorArn", "ForecastTypes", "Tags"); err != nil {
		return err
	}
	if err := forecastCheckTypes(input["ForecastTypes"]); err != nil {
		return err
	}
	return ml2ReservedTagKeys(input, "Tags", "Key", "InvalidInputException")
}

// forecastSource authorizes a create on the resource it is made from, which
// is the resource type the service authorization reference lists.
func forecastSource(path string) func(*request, string) string {
	return func(q *request, _ string) string {
		arn, _ := lookupPath(q.input, path).(string)
		return arn
	}
}

func forecastSameRegion(region, _ string, _ map[string]any, target row) error {
	if target.Region != region {
		return forecastNotFound("The resource %s does not exist in this Region.", target.ARN)
	}
	return nil
}

// forecastKeepObject keeps an imported object as the dataset's data.
func forecastKeepObject(tx *sql.Tx, dataset, job any, format, mode string, data []byte) error {
	if mode != "INCREMENTAL" {
		if _, err := tx.Exec("DELETE FROM aws_forecast_objects WHERE dataset=?", dataset); err != nil {
			return err
		}
	}
	if _, err := tx.Exec("INSERT INTO aws_forecast_objects(dataset, job, format, data) VALUES(?,?,?,?)", dataset, job, format, data); err != nil {
		return err
	}
	return forecastWithinBudget(tx)
}

func forecastWithinBudget(tx *sql.Tx) error {
	var total int64
	if err := tx.QueryRow(`SELECT (SELECT COALESCE(sum(length(data)),0) FROM aws_forecast_objects)
	 + (SELECT COALESCE(sum(length(data)),0) FROM aws_forecast_values)`).Scan(&total); err != nil {
		return err
	}
	if total > forecastStoredBytes {
		return forecastLimit("The simulator keeps at most 64 MiB of imported data, predictors and forecasts; delete some first.")
	}
	return nil
}

func forecastLimit(message string) error {
	return &fault{kind: "limit", code: "LimitExceededException", message: message}
}

func forecastStore(tx *sql.Tx, owner string, items map[string]forecastSeries) error {
	insert, err := tx.Prepare("INSERT INTO aws_forecast_values(owner, item, data) VALUES(?,?,?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for item, series := range items {
		data, err := json.Marshal(series)
		if err != nil {
			return err
		}
		// An existing value means the owner's name is taken: a conflict.
		if err := exactlyOne(insert.Exec(owner, item, data)); err != nil {
			return err
		}
	}
	return forecastWithinBudget(tx)
}

type forecastRecord struct {
	item  string
	at    time.Time
	value float64
}

// forecastRecords reads a target dataset's kept objects in import order. A
// record replaces the earlier one with the same item, dimensions and
// timestamp, as documented for incremental imports. A missing value counts as
// 0, the documented default filling.
func forecastRecords(tx *sql.Tx, dataset row) ([]forecastRecord, []any, error) {
	domain, _ := dataset.Document["Domain"].(string)
	target := forecastTargets[domain]
	item, at, value := -1, -1, -1
	for i, entry := range anyList(lookupPath(dataset.Document, "Schema.Attributes")) {
		attribute, _ := entry.(map[string]any)
		name, _ := attribute["AttributeName"].(string)
		kind, _ := attribute["AttributeType"].(string)
		switch {
		case name == target[0] && kind == "string" && item < 0:
			item = i
		case name == "timestamp" && kind == "timestamp" && at < 0:
			at = i
		case name == target[1] && (kind == "float" || kind == "integer") && value < 0:
			value = i
		case kind == "string": // a dimension: its records are summed into the item
		default:
			return nil, nil, forecastInputFault("Attribute %s (%s) of the target dataset is neither its item, timestamp or target field nor a string dimension.", name, kind)
		}
	}
	if item < 0 || at < 0 || value < 0 {
		return nil, nil, forecastInputFault("The target dataset of the %s domain needs the attributes %s (string), timestamp (timestamp) and %s (float or integer).", domain, target[0], target[1])
	}
	var imported, kept int64
	if err := tx.QueryRow("SELECT COALESCE((SELECT bytes FROM aws_forecast_data WHERE dataset=?),0)", dataset.ARN).Scan(&imported); err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query("SELECT job, format, data FROM aws_forecast_objects WHERE dataset=? ORDER BY id", dataset.ARN)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var records []forecastRecord
	jobs, known := []any{}, map[string]int{}
	for rows.Next() {
		var job, format string
		var data []byte
		if err := rows.Scan(&job, &format, &data); err != nil {
			return nil, nil, err
		}
		kept += int64(len(data))
		jobs = append(jobs, job)
		if _, _, failure := forecastParse(data, dataset, format, func(fields []string) {
			record := forecastRecord{item: forecastItem(target[0], fields[item])}
			record.at, _ = time.Parse(forecastLayout(format), fields[at])
			if number, err := strconv.ParseFloat(fields[value], 64); err == nil && !math.IsNaN(number) {
				record.value = number
			}
			// No field holds a control character, so NUL separates them.
			identity := slices.Clone(fields)
			identity[at], identity[value] = strconv.FormatInt(record.at.Unix(), 10), ""
			key := strings.Join(identity, "\x00")
			if i, ok := known[key]; ok {
				records[i] = record
				return
			}
			known[key] = len(records)
			records = append(records, record)
		}); failure != "" {
			return nil, nil, fmt.Errorf("an imported Forecast object no longer matches its dataset: %s", failure)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if imported == 0 {
		return nil, nil, forecastInputFault("The dataset %s has no imported data.", dataset.ARN)
	}
	if kept != imported {
		return nil, nil, forecastInputFault("The dataset %s holds data imported by an earlier simulator release, which did not keep the values. Import it again with ImportMode FULL.", dataset.ARN)
	}
	return records, jobs, nil
}

// forecastTrain trains the baseline for a new predictor.
func forecastTrain(_ *request, tx *sql.Tx, r *row) error {
	groupARN, _ := lookupPath(r.Document, "InputDataConfig.DatasetGroupArn").(string)
	frequency, _ := lookupPath(r.Document, "FeaturizationConfig.ForecastFrequency").(string)
	horizon, _ := Number(r.Document["ForecastHorizon"])
	periods, _ := forecastPeriodsOf(frequency)
	group, err := findARN(tx, "forecast", groupARN)
	if err != nil {
		return err
	}
	members := anyList(group.Document["DatasetArns"])
	if len(members) != 1 {
		return forecastInputFault("The dataset group must hold exactly one dataset, its target time series: the simulator's baseline uses no related time series and no item metadata.")
	}
	datasetARN, _ := members[0].(string)
	dataset, err := findARN(tx, "forecast", datasetARN)
	if errors.Is(err, sql.ErrNoRows) {
		return forecastNotFound("The dataset %s of the dataset group does not exist.", datasetARN)
	}
	if err != nil {
		return err
	}
	if dataset.Document["DatasetType"] != forecastTargetType {
		return forecastInputFault("The dataset group holds no TARGET_TIME_SERIES dataset.")
	}
	if recorded, _ := dataset.Document["DataFrequency"].(string); recorded != "" && forecastSeconds(recorded) > forecastSeconds(frequency) {
		return forecastInputFault("ForecastFrequency %s is finer than the target dataset's DataFrequency %s.", frequency, recorded)
	}
	records, jobs, err := forecastRecords(tx, dataset)
	if err != nil {
		return err
	}
	sums := map[string]map[int64]float64{}
	first, last := int64(math.MaxInt64), int64(math.MinInt64)
	for _, record := range records {
		index := periods.index(record.at)
		if sums[record.item] == nil {
			sums[record.item] = map[int64]float64{}
		}
		sums[record.item][index] += record.value
		first, last = min(first, index), max(last, index)
	}
	if length := last - first + 1; int64(horizon)*3 > length {
		return forecastInputFault("ForecastHorizon %d exceeds one third of the target dataset's %d periods.", int64(horizon), length)
	}
	total := int64(0)
	items := make(map[string]forecastSeries, len(sums))
	for item, values := range sums {
		start := slices.Min(slices.Collect(maps.Keys(values)))
		if total += last - start + 1; total > forecastValueLimit {
			return forecastLimit("The simulator trains a predictor on at most 100000 periods, counted over all items from each item's first record to the dataset's last.")
		}
		observed := make([]float64, last-start+1)
		for index, sum := range values {
			if math.Abs(sum) > forecastLargestValue {
				return forecastInputFault("The target values of a period sum to more than 1e300, the simulator's bound.")
			}
			observed[index-start] = sum
		}
		items[item] = forecastSeries{frequency, start, map[string][]float64{"observed": observed}}
	}
	r.Document["DatasetGroupArn"], r.Document["DatasetImportJobArns"] = groupARN, jobs
	return forecastStore(tx, r.ARN, items)
}

// forecastGenerate computes a new forecast for every item of its predictor.
func forecastGenerate(_ *request, tx *sql.Tx, r *row) error {
	predictorARN, _ := r.Document["PredictorArn"].(string)
	predictor, err := findARN(tx, "forecast", predictorARN)
	if err != nil {
		return err
	}
	if r.Document["ForecastTypes"] == nil {
		r.Document["ForecastTypes"] = predictor.Document["ForecastTypes"]
	}
	r.Document["DatasetGroupArn"] = predictor.Document["DatasetGroupArn"]
	steps, _ := Number(predictor.Document["ForecastHorizon"])
	horizon, kinds := int(steps), anyList(r.Document["ForecastTypes"])
	var count int
	if err := tx.QueryRow("SELECT count(*) FROM aws_forecast_values WHERE owner=?", predictorARN).Scan(&count); err != nil {
		return err
	}
	if count*horizon*len(kinds) > forecastValueLimit {
		return forecastLimit("The simulator computes at most 100000 values per forecast: items times ForecastHorizon times forecast types.")
	}
	rows, err := tx.Query("SELECT item, data FROM aws_forecast_values WHERE owner=?", predictorARN)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make(map[string]forecastSeries, count)
	for rows.Next() {
		var item string
		var data []byte
		var trained forecastSeries
		if err := rows.Scan(&item, &data); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &trained); err != nil {
			return err
		}
		periods, _ := forecastPeriodsOf(trained.Frequency)
		observed := trained.Values["observed"]
		items[item] = forecastSeries{trained.Frequency, trained.Start + int64(len(observed)), forecastBaseline(observed, periods.season, horizon, kinds)}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return forecastStore(tx, r.ARN, items)
}

func forecastBaseline(observed []float64, season, horizon int, kinds []any) map[string][]float64 {
	if len(observed) < 2*season {
		season = 1
	}
	out := map[string][]float64{}
	for step := range horizon {
		var sample []float64
		// Steps one season apart share their sample.
		for i := (len(observed) + step) % season; step < season && i < len(observed); i += season {
			sample = append(sample, observed[i])
		}
		slices.Sort(sample)
		for _, item := range kinds {
			kind, _ := item.(string)
			name, percent := forecastQuantile(kind)
			switch {
			case step >= season:
				out[name] = append(out[name], out[name][step-season])
			case name == "mean":
				sum := 0.0
				for _, value := range sample {
					sum += value
				}
				out[name] = append(out[name], sum/float64(len(sample)))
			default:
				out[name] = append(out[name], sample[(len(sample)*percent+99)/100-1])
			}
		}
	}
	return out
}

func forecastQueryInput(input map[string]any) error {
	if _, ok := input["NextToken"]; ok {
		return &fault{kind: "validation", code: "InvalidNextTokenException", message: "The NextToken is not valid: the simulator returns a forecast in one response."}
	}
	filters, _ := input["Filters"].(map[string]any)
	known := false
	for _, target := range forecastTargets {
		_, named := filters[target[0]]
		known = known || named
	}
	if len(filters) != 1 || !known {
		return forecastInputFault("Filters must hold one entry, the item attribute of the target dataset such as item_id: the simulator's baseline has no forecast dimensions.")
	}
	start, _ := input["StartDate"].(string)
	end, _ := input["EndDate"].(string)
	for _, member := range []string{"StartDate", "EndDate"} {
		if text, ok := input[member].(string); ok {
			if _, err := time.Parse(forecastQueryTimestamp, text); err != nil || len(text) != len(forecastQueryTimestamp) {
				return forecastInputFault("%s must have the format yyyy-MM-dd'T'HH:mm:ss.", member)
			}
		}
	}
	if end != "" && start > end {
		return forecastInputFault("StartDate must not be after EndDate.")
	}
	return nil
}

func forecastQueryForecast(q *request) (map[string]any, error) {
	arn, _ := q.input["ForecastArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := findARN(q.e.store.db, "forecast", arn)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != "forecast" || r.Region != q.region) {
		return nil, forecastNotFound("The forecast %s does not exist.", arn)
	}
	if err != nil {
		return nil, err
	}
	item := ""
	for name, value := range q.input["Filters"].(map[string]any) {
		text, _ := value.(string)
		item = forecastItem(name, text)
	}
	var data []byte
	err = q.e.store.db.QueryRowContext(q.ctx, "SELECT data FROM aws_forecast_values WHERE owner=? AND item=?", arn, item).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, forecastNotFound("The forecast has no item with %s.", item)
	}
	if err != nil {
		return nil, err
	}
	var series forecastSeries
	if err := json.Unmarshal(data, &series); err != nil {
		return nil, err
	}
	periods, _ := forecastPeriodsOf(series.Frequency)
	start, _ := q.input["StartDate"].(string)
	end, _ := q.input["EndDate"].(string)
	predictions := map[string]any{}
	for name, values := range series.Values {
		points := []any{}
		for i, value := range values {
			// This format orders text like time.
			at := periods.start(series.Start + int64(i)).Format(forecastQueryTimestamp)
			if at >= start && (end == "" || at <= end) {
				points = append(points, map[string]any{"Timestamp": at, "Value": value})
			}
		}
		predictions[name] = points
	}
	return q.forecastProject(q.official.Output, map[string]any{"Forecast": map[string]any{"Predictions": predictions}})
}

// forecastQuery serves QueryForecast over the forecasts of the forecast
// control plane. It owns no resources of its own.
var forecastQuery = &Service{
	Model: "forecastquery", Title: "Amazon Forecast Query Service", IAMPrefix: "forecast", Issues: []int{169},
	Ops: []Op{
		{Name: "QueryForecast", Kind: Read, Lookup: "ForecastArn", Check: forecastQueryInput, Handle: forecastQueryForecast},
	},
	Bounds: []string{
		"QueryForecast returns the values that CreateForecast computed with the simulator's own baseline " + forecastAlgorithm + " (see Amazon Forecast); they are not the output of an Amazon Forecast algorithm. Predictions holds one list per forecast type of the forecast, named p1 to p99 or mean, with the start of each forecast period as Timestamp (yyyy-MM-ddTHH:mm:ss, in the time zone of the imported data).",
		"Filters must hold exactly one entry, an item attribute (item_id, instance_type, workforce_type or metric_name, as the target dataset's domain defines it) and its value (InvalidInputException otherwise); an item the forecast does not hold answers ResourceNotFoundException, a simulator choice. StartDate and EndDate (yyyy-MM-dd'T'HH:mm:ss) keep the periods that start in the range, both ends included. The whole range is returned in one response, so any NextToken answers InvalidNextTokenException. The documented 30 days after which a forecast can no longer be queried are not applied. IAM: forecast:QueryForecast on the forecast ARN, before the forecast is read.",
	},
}
