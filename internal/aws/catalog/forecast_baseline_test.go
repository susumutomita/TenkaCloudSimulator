package catalog

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// The baseline's values below are worked out by hand from three weeks of data.
func TestForecastBaselineComputesFromTheImportedSeries(t *testing.T) {
	h, fake := newForecastHarness(t)
	engine, err := New(h.db, h.engine.cfg, []*Service{forecast, forecastQuery})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = engine
	attribute := func(name, kind string) any {
		return map[string]any{"AttributeName": name, "AttributeType": kind}
	}
	created := h.fc("CreateDataset", map[string]any{"DatasetName": "sales", "Domain": "RETAIL", "DatasetType": "TARGET_TIME_SERIES", "DataFrequency": "D",
		"Schema": map[string]any{"Attributes": []any{attribute("timestamp", "timestamp"), attribute("item_id", "string"), attribute("store", "string"), attribute("demand", "float")}}})
	expect(t, created, 200, "")
	dataset := str(created.body["DatasetArn"])
	created = h.fc("CreateDatasetGroup", map[string]any{"DatasetGroupName": "retail", "Domain": "RETAIL", "DatasetArns": []any{dataset}})
	expect(t, created, 200, "")
	group := str(created.body["DatasetGroupArn"])
	predictor := func(name, algorithm string, horizon int) map[string]any {
		return map[string]any{"PredictorName": name, "AlgorithmArn": algorithm, "ForecastHorizon": horizon, "ForecastTypes": []any{"0.10", "0.5", "mean"},
			"InputDataConfig": map[string]any{"DatasetGroupArn": group}, "FeaturizationConfig": map[string]any{"ForecastFrequency": "D"}}
	}
	expect(t, h.fc("CreatePredictor", predictor("empty", forecastAlgorithm, 7)), 400, "InvalidInputException")

	// Item a sells 10 per weekday index plus the week number in store x and 1
	// in store y; item b sells once, on the last day.
	var csv strings.Builder
	monday := time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	for day := range 21 {
		at := monday.AddDate(0, 0, day).Format("2006-01-02")
		fmt.Fprintf(&csv, "%s,a,x,%d\n%s,a,y,1\n", at, day%7*10+day/7, at)
	}
	csv.WriteString("2026-01-25,b,x,5\n")
	fake.objects["data/sales.csv"] = []byte(csv.String())
	fake.objects["data/correction.csv"] = []byte("2026-01-05,a,x,100\n")
	for _, job := range [][2]string{{"sales", "FULL"}, {"correction", "INCREMENTAL"}} {
		expect(t, h.fc("CreateDatasetImportJob", fcImport(job[0], dataset, "s3://data/"+job[0]+".csv", map[string]any{"TimestampFormat": "yyyy-MM-dd", "ImportMode": job[1]})), 200, "")
	}

	// Refused and denied requests store nothing.
	for _, refused := range []map[string]any{predictor("p", "arn:aws:forecast:::algorithm/ETS", 7), predictor("p", forecastAlgorithm, 8)} {
		expect(t, h.fc("CreatePredictor", refused), 400, "InvalidInputException")
	}
	h.policy.deny["forecast:CreatePredictor "+group] = true
	expect(t, h.fc("CreatePredictor", predictor("p", forecastAlgorithm, 7)), 403, "AccessDeniedException")
	delete(h.policy.deny, "forecast:CreatePredictor "+group)
	if n := h.fcRows("SELECT (SELECT count(*) FROM aws_forecast_values) + count(*) FROM aws_catalog_resources WHERE kind='predictor'"); n != 0 {
		t.Fatalf("%d rows after refused requests", n)
	}

	created = h.fc("CreatePredictor", predictor("p", forecastAlgorithm, 7))
	expect(t, created, 200, "")
	predictorARN := str(created.body["PredictorArn"])
	expect(t, h.fc("CreatePredictor", predictor("p", forecastAlgorithm, 7)), 400, "ResourceAlreadyExistsException")
	described := h.fc("DescribePredictor", map[string]any{"PredictorArn": predictorARN})
	if b := described.body; b["Status"] != "ACTIVE" || b["AlgorithmArn"] != forecastAlgorithm || len(anyList(b["DatasetImportJobArns"])) != 2 {
		t.Fatalf("predictor %s", described.raw)
	}
	expect(t, h.fc("DeleteDatasetGroup", map[string]any{"DatasetGroupArn": group}), 400, "ResourceInUseException")
	created = h.fc("CreateForecast", map[string]any{"ForecastName": "f", "PredictorArn": predictorARN})
	expect(t, created, 200, "")
	forecastARN := str(created.body["ForecastArn"])
	expect(t, h.fc("DeletePredictor", map[string]any{"PredictorArn": predictorARN}), 400, "ResourceInUseException")
	listed := h.fc("ListForecasts", map[string]any{"Filters": []any{map[string]any{"Key": "PredictorArn", "Value": predictorARN, "Condition": "IS"}}})
	if items := anyList(listed.body["Forecasts"]); len(items) != 1 || items[0].(map[string]any)["DatasetGroupArn"] != group {
		t.Fatalf("forecasts %s", listed.raw)
	}

	query := func(item string) map[string]any {
		return map[string]any{"ForecastArn": forecastARN, "Filters": map[string]any{"item_id": item}, "EndDate": "2026-01-27T00:00:00"}
	}
	points := func(monday, tuesday string) string {
		return "[map[Timestamp:2026-01-26T00:00:00 Value:" + monday + "] map[Timestamp:2026-01-27T00:00:00 Value:" + tuesday + "]]"
	}
	for item, want := range map[string]string{
		// Mondays 101 (corrected), 2 and 3; Tuesdays 11, 12 and 13.
		"a": "mean:" + points("35.333333333333336", "12") + " p10:" + points("2", "11") + " p50:" + points("3", "12"),
		"b": "mean:" + points("5", "5") + " p10:" + points("5", "5") + " p50:" + points("5", "5"),
	} {
		r := h.json1("forecastquery", "QueryForecast", query(item))
		expect(t, r, 200, "")
		if got := fmt.Sprint(r.body["Forecast"]); got != "map[Predictions:map["+want+"]]" {
			t.Fatalf("item %s: %s, want %s", item, got, want)
		}
	}
	expect(t, h.json1("forecastquery", "QueryForecast", query("c")), 400, "ResourceNotFoundException")

	for _, step := range [][2]string{{"DeleteForecast", forecastARN}, {"DeletePredictor", predictorARN}, {"DeleteDatasetGroup", group}} {
		expect(t, h.fc(step[0], map[string]any{strings.TrimPrefix(step[0], "Delete") + "Arn": step[1]}), 200, "")
	}
	if n := h.fcRows("SELECT count(*) FROM aws_forecast_values"); n != 0 {
		t.Fatalf("%d values outlive their owners", n)
	}
}
