package catalog

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"math"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Vehicle telemetry. In AWS the Edge Agent of a vehicle decodes the signals,
// applies the campaigns deployed to it and sends what they collect over MQTT.
// The simulator has no agent and no MQTT, so its operator supplies decoded
// samples of one vehicle and the simulator applies the vehicle's campaigns to
// them and writes the result to the campaigns' own destinations. A fixture is
// not stored: each one is applied on its own, and only delivered rows remain.

const (
	fwMaxSamples = 1000 // samples of one fixture (a simulator bound)
	// The refusal of a condition never repeats it: the model marks campaign
	// expressions as sensitive.
	fwConditionRefusal = "The simulator does not evaluate the campaign's condition. It supports $variable.`<signal>` of numeric and Boolean signals of the signal catalog, decimal numbers, true, false, parentheses and the operators + - * / < <= > >= == != && || !."
)

// FleetWiseDestinations is the trusted local IAM and S3 composition that
// campaigns deliver with, inside the caller's transaction.
type FleetWiseDestinations struct {
	// Role returns what a local role that trusts AWS IoT FleetWise may do. A
	// role that cannot be assumed is an *ObjectRefusal.
	Role func(ctx context.Context, tx *sql.Tx, roleARN string) (func(action, resource string) bool, error)
	// Write stores one object in a bucket of the Region. A correctable
	// refusal is an *ObjectRefusal.
	Write func(ctx context.Context, tx *sql.Tx, region, bucket, key, contentType string, data []byte) error
}

// FleetWiseTelemetry is the operator's fixture: decoded samples of one vehicle.
type FleetWiseTelemetry struct {
	Region      string            `json:"region"`
	VehicleName string            `json:"vehicleName"`
	Samples     []FleetWiseSample `json:"samples"`
}

// FleetWiseSample is the value a signal had at a time.
type FleetWiseSample struct {
	Signal string          `json:"signal"`
	TimeMs int64           `json:"timeMs"` // milliseconds since the epoch
	Value  json.RawMessage `json:"value"`
}

// FleetWiseIngestion reports what each campaign that targets the vehicle, or
// one of its fleets, did with a fixture.
type FleetWiseIngestion struct {
	VehicleName string                `json:"vehicleName"`
	Campaigns   []FleetWiseCollection `json:"campaigns"`
}

// FleetWiseCollection is the part of a fixture that one campaign collected.
// Reason says why it collected nothing.
type FleetWiseCollection struct {
	CampaignName  string              `json:"campaignName"`
	Status        string              `json:"status"`
	Events        int                 `json:"events"`
	CollectedRows int                 `json:"collectedRows"`
	Reason        string              `json:"reason,omitempty"`
	Deliveries    []FleetWiseDelivery `json:"deliveries"`
}

// FleetWiseDelivery counts the rows a destination really holds after the
// delivery. Reason says why collected rows are missing.
type FleetWiseDelivery struct {
	Destination   string `json:"destination"`
	DeliveredRows int    `json:"deliveredRows"`
	Reason        string `json:"reason,omitempty"`
}

// fwReading is one checked sample. kind is the column type that the
// destination schemas of the developer guide give the signal's data type.
type fwReading struct {
	signal, kind, text string
	at                 int64
	number             float64 // the value in a condition; Booleans are 0 and 1
}

// fwMeasures maps the node data types the simulator collects to their column
// type and, for integers, their range. Arrays, timestamps and structs have no
// documented scalar column.
var fwMeasures = map[string]struct {
	kind     string
	min, max int64
}{
	"INT8": {"BIGINT", math.MinInt8, math.MaxInt8}, "UINT8": {"BIGINT", 0, math.MaxUint8},
	"INT16": {"BIGINT", math.MinInt16, math.MaxInt16}, "UINT16": {"BIGINT", 0, math.MaxUint16},
	"INT32": {"BIGINT", math.MinInt32, math.MaxInt32}, "UINT32": {"BIGINT", 0, math.MaxUint32},
	"INT64": {"BIGINT", math.MinInt64, math.MaxInt64}, "UINT64": {"BIGINT", 0, math.MaxInt64},
	"FLOAT": {kind: "DOUBLE"}, "DOUBLE": {kind: "DOUBLE"}, "BOOLEAN": {kind: "BOOLEAN"}, "STRING": {kind: "VARCHAR"},
}

// fwMeasure checks a sample's JSON value against the signal's data type.
func fwMeasure(dataType string, value json.RawMessage) (fwReading, bool) {
	measure := fwMeasures[dataType]
	r := fwReading{kind: measure.kind, text: string(value)}
	switch r.kind {
	case "BIGINT":
		n, err := strconv.ParseInt(r.text, 10, 64)
		r.number = float64(n)
		return r, err == nil && n >= measure.min && n <= measure.max
	case "DOUBLE":
		n, err := strconv.ParseFloat(r.text, 64)
		r.number = n
		return r, err == nil
	case "BOOLEAN":
		r.number = fwTruth(r.text == "true")
		return r, r.text == "true" || r.text == "false"
	case "VARCHAR":
		r.text = "" // null leaves it empty
		return r, json.Unmarshal(value, &r.text) == nil && r.text != ""
	}
	return r, false
}

func fwTruth(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

// ---- Collection ----

// fwCampaign is the collection configuration of a stored campaign.
type fwCampaign struct {
	start, expiry int64
	signals       []fwSignalRule
	// triggers reports whether the time at, with the latest value of every
	// signal, starts a collection event, and the last time that event collects.
	triggers func(at int64, latest map[string]float64) (until int64, started bool)
}

type fwSignalRule struct {
	name                string
	maxSamples, spacing int64
}

func fwCampaignOf(document map[string]any, dataTypes map[string]string) (fwCampaign, error) {
	var c fwCampaign
	for member, target := range map[string]*int64{"startTime": &c.start, "expiryTime": &c.expiry} {
		at, err := time.Parse(time.RFC3339, dataText(document[member]))
		if err != nil {
			return c, fmt.Errorf("corrupt stored campaign %s", member)
		}
		*target = at.UnixMilli()
	}
	whole := func(value any) int64 { n, _ := Number(value); return int64(n) }
	signals, _ := document["signalsToCollect"].([]any)
	for _, value := range signals {
		signal, _ := value.(map[string]any)
		c.signals = append(c.signals, fwSignalRule{dataText(signal["name"]), whole(signal["maxSampleCount"]), whole(signal["minimumSamplingIntervalMs"])})
	}
	// A signal's own entry applies before a wildcard that also matches it.
	slices.SortStableFunc(c.signals, func(a, b fwSignalRule) int { return strings.Count(a.name, "*") - strings.Count(b.name, "*") })
	scheme, _ := document["collectionScheme"].(map[string]any)
	if timed, ok := scheme["timeBasedCollectionScheme"].(map[string]any); ok {
		period, last := whole(timed["periodMs"]), int64(-1)
		c.triggers = func(at int64, _ map[string]float64) (int64, bool) {
			current := (at - c.start) / period
			started := current != last
			last = current
			return c.start + (current+1)*period - 1, started
		}
		return c, nil
	}
	event, _ := scheme["conditionBasedCollectionScheme"].(map[string]any)
	condition, ok := fwCondition(dataText(event["expression"]), dataTypes)
	if !ok {
		return c, &ObjectRefusal{Message: fwConditionRefusal}
	}
	interval, after := whole(event["minimumTriggerIntervalMs"]), whole(document["postTriggerCollectionDuration"])
	rising := event["triggerMode"] == "RISING_EDGE"
	met, triggered, last := false, false, int64(0)
	c.triggers = func(at int64, latest map[string]float64) (int64, bool) {
		before := met
		met = condition(latest)
		if !met || rising && before || triggered && at-last < interval {
			return 0, false
		}
		triggered, last = true, at
		return at + after, true
	}
	return c, nil
}

// rule returns the signalsToCollect entry that applies to a signal.
func (c fwCampaign) rule(signal string) (fwSignalRule, bool) {
	for _, rule := range c.signals {
		if matched, _ := path.Match(rule.name, signal); matched {
			return rule, true
		}
	}
	return fwSignalRule{}, false
}

// collect returns the readings of each collection event, from readings in
// time order. A reading belongs to the newest event that still collects at
// its time, so it is collected at most once.
func (c fwCampaign) collect(readings []fwReading) [][]fwReading {
	var events [][]fwReading
	var until int64
	latest, taken := map[string]float64{}, map[string]int64{}
	for len(readings) > 0 {
		at, n := readings[0].at, 1
		for n < len(readings) && readings[n].at == at {
			n++
		}
		batch := readings[:n]
		readings = readings[n:]
		if at < c.start || at >= c.expiry {
			continue
		}
		for _, r := range batch {
			latest[r.signal] = r.number
		}
		if end, started := c.triggers(at, latest); started {
			events, until = append(events, nil), end
		}
		if len(events) == 0 || at > until {
			continue
		}
		for _, r := range batch {
			rule, wanted := c.rule(r.signal)
			if before, seen := taken[r.signal]; wanted && (!seen || at-before >= rule.spacing) {
				taken[r.signal] = at
				events[len(events)-1] = append(events[len(events)-1], r)
			}
		}
	}
	for i, event := range events {
		counts := map[string]int64{}
		slices.Reverse(event)
		event = slices.DeleteFunc(event, func(r fwReading) bool {
			rule, _ := c.rule(r.signal)
			counts[r.signal]++
			return rule.maxSamples > 0 && counts[r.signal] > rule.maxSamples
		})
		slices.Reverse(event)
		events[i] = event
	}
	return slices.DeleteFunc(events, func(event []fwReading) bool { return len(event) == 0 })
}

// ---- Conditions ----

// fwOperators are the binary operators of a condition: the type of both
// operands ("" for two of the same type), the type of the result and its value.
var fwOperators = map[token.Token]struct {
	operands, result string
	apply            func(a, b float64) float64
}{
	token.ADD:  {"number", "number", func(a, b float64) float64 { return a + b }},
	token.SUB:  {"number", "number", func(a, b float64) float64 { return a - b }},
	token.MUL:  {"number", "number", func(a, b float64) float64 { return a * b }},
	token.QUO:  {"number", "number", func(a, b float64) float64 { return a / b }},
	token.LSS:  {"number", "boolean", func(a, b float64) float64 { return fwTruth(a < b) }},
	token.LEQ:  {"number", "boolean", func(a, b float64) float64 { return fwTruth(a <= b) }},
	token.GTR:  {"number", "boolean", func(a, b float64) float64 { return fwTruth(a > b) }},
	token.GEQ:  {"number", "boolean", func(a, b float64) float64 { return fwTruth(a >= b) }},
	token.EQL:  {"", "boolean", func(a, b float64) float64 { return fwTruth(a == b) }},
	token.NEQ:  {"", "boolean", func(a, b float64) float64 { return fwTruth(a != b) }},
	token.LAND: {"boolean", "boolean", func(a, b float64) float64 { return a * b }},
	token.LOR:  {"boolean", "boolean", func(a, b float64) float64 { return max(a, b) }},
}

var fwDecimal = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?$`)

// fwCondition compiles a campaign's logical expression, or reports that the
// simulator does not evaluate it. The condition is not met before every
// signal it names has a value. The expression syntax with its signal
// references written as `<signal>` is a subset of a Go expression with the
// same operator precedence, so the standard parser reads it.
func fwCondition(text string, dataTypes map[string]string) (func(latest map[string]float64) bool, bool) {
	const reference = "$variable.`"
	source := strings.ReplaceAll(text, reference, "`")
	if strings.Count(text, "`") != 2*strings.Count(text, reference) || strings.Contains(source, "//") || strings.Contains(source, "/*") {
		return nil, false
	}
	node, err := parser.ParseExpr(source)
	if err != nil {
		return nil, false
	}
	named := map[string]bool{}
	kind, value := fwTerm(node, dataTypes, named)
	return func(latest map[string]float64) bool {
		for signal := range named {
			if _, known := latest[signal]; !known {
				return false
			}
		}
		return value(latest) == 1
	}, kind == "boolean"
}

// fwTerm returns the type and the value of one node, or no type when the
// node, or the types of its operands, are outside the supported subset.
func fwTerm(node ast.Expr, dataTypes map[string]string, named map[string]bool) (string, func(map[string]float64) float64) {
	switch n := node.(type) {
	case *ast.ParenExpr:
		return fwTerm(n.X, dataTypes, named)
	case *ast.Ident:
		if n.Name == "true" || n.Name == "false" {
			value := fwTruth(n.Name == "true")
			return "boolean", func(map[string]float64) float64 { return value }
		}
	case *ast.BasicLit:
		if signal, ok := strings.CutPrefix(n.Value, "`"); ok {
			signal = strings.TrimSuffix(signal, "`")
			named[signal] = true
			kind := map[string]string{"BIGINT": "number", "DOUBLE": "number", "BOOLEAN": "boolean"}[fwMeasures[dataTypes[signal]].kind]
			return kind, func(latest map[string]float64) float64 { return latest[signal] }
		}
		if value, err := strconv.ParseFloat(n.Value, 64); err == nil && fwDecimal.MatchString(n.Value) {
			return "number", func(map[string]float64) float64 { return value }
		}
	case *ast.UnaryExpr:
		kind, value := fwTerm(n.X, dataTypes, named)
		if n.Op == token.NOT && kind == "boolean" {
			return kind, func(latest map[string]float64) float64 { return 1 - value(latest) }
		}
		if n.Op == token.SUB && kind == "number" {
			return kind, func(latest map[string]float64) float64 { return -value(latest) }
		}
	case *ast.BinaryExpr:
		kind, left := fwTerm(n.X, dataTypes, named)
		other, right := fwTerm(n.Y, dataTypes, named)
		if operator, ok := fwOperators[n.Op]; ok && kind != "" && kind == other && (operator.operands == "" || operator.operands == kind) {
			return operator.result, func(latest map[string]float64) float64 { return operator.apply(left(latest), right(latest)) }
		}
	}
	return "", nil
}

// ---- Ingestion ----

// FleetWiseIngest applies the campaigns of a vehicle to a telemetry fixture
// and delivers what they collect. It is not an AWS API; the server exposes it
// to the operator only. A fixture is checked whole before a campaign sees it.
func (e *Engine) FleetWiseIngest(ctx context.Context, fixture FleetWiseTelemetry) (FleetWiseIngestion, error) {
	out := FleetWiseIngestion{VehicleName: fixture.VehicleName, Campaigns: []FleetWiseCollection{}}
	if !slices.Contains(e.cfg.Regions, fixture.Region) {
		return out, controlRefusal(http.StatusBadRequest, "Region %q is not served.", fixture.Region)
	}
	if len(fixture.Samples) == 0 || len(fixture.Samples) > fwMaxSamples {
		return out, controlRefusal(http.StatusBadRequest, "Supply 1 to %d samples.", fwMaxSamples)
	}
	if e.cfg.FleetWise == nil {
		return out, controlRefusal(http.StatusServiceUnavailable, "The local destinations of AWS IoT FleetWise are not configured.")
	}
	q := &request{e: e, region: fixture.Region, ctx: ctx}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	vehicle, err := fwLoad(q, tx, "vehicle", fixture.VehicleName)
	var missing *fault
	if errors.As(err, &missing) {
		return out, controlRefusal(http.StatusNotFound, "%s", missing.message)
	}
	if err != nil {
		return out, err
	}
	dataTypes, decoded, err := fwVehicleSignals(tx, vehicle)
	if err != nil {
		return out, err
	}
	readings, seen, now := make([]fwReading, 0, len(fixture.Samples)), map[string]bool{}, q.now().UnixMilli()
	for i, sample := range fixture.Samples {
		if !decoded[sample.Signal] {
			return out, controlRefusal(http.StatusBadRequest, "Sample %d: the vehicle's decoder manifest does not decode the signal %q.", i, sample.Signal)
		}
		if sample.TimeMs < 0 || sample.TimeMs > now {
			return out, controlRefusal(http.StatusBadRequest, "Sample %d: timeMs must be milliseconds since the epoch and not in the future.", i)
		}
		reading, ok := fwMeasure(dataTypes[sample.Signal], sample.Value)
		if !ok {
			return out, controlRefusal(http.StatusBadRequest, "Sample %d: the value is not a scalar of the signal's data type %s, or the simulator does not collect that type.", i, dataTypes[sample.Signal])
		}
		reading.signal, reading.at = sample.Signal, sample.TimeMs
		identity := fmt.Sprint(reading.at, " ", reading.signal)
		if seen[identity] {
			return out, controlRefusal(http.StatusBadRequest, "Sample %d: the signal %s already has a value at that time.", i, sample.Signal)
		}
		seen[identity] = true
		readings = append(readings, reading)
	}
	slices.SortStableFunc(readings, func(a, b fwReading) int { return cmp.Compare(a.at, b.at) })
	campaigns, err := fwVehicleCampaigns(tx, vehicle)
	if err != nil {
		return out, err
	}
	for _, campaign := range campaigns {
		collection, err := q.fwApplyCampaign(tx, vehicle, campaign, dataTypes, readings)
		if err != nil {
			return out, err
		}
		out.Campaigns = append(out.Campaigns, collection)
	}
	return out, tx.Commit()
}

// fwVehicleSignals returns the data type of every signal of the vehicle's
// signal catalog and the signals its decoder manifest decodes.
func fwVehicleSignals(tx querier, vehicle row) (map[string]string, map[string]bool, error) {
	model, err := fwByARN(tx, vehicle.Region, "modelManifest", dataText(vehicle.Document["modelManifestArn"]))
	if err != nil {
		return nil, nil, err
	}
	catalog, err := fwByARN(tx, vehicle.Region, "signalCatalog", dataText(model.Document["signalCatalogArn"]))
	if err != nil {
		return nil, nil, err
	}
	nodes, err := fwCatalogNodes(tx, catalog.ID)
	if err != nil {
		return nil, nil, err
	}
	dataTypes := map[string]string{}
	for _, node := range nodes {
		dataTypes[node.fqn] = dataText(node.body["dataType"])
	}
	manifest, err := fwByARN(tx, vehicle.Region, "decoderManifest", dataText(vehicle.Document["decoderManifestArn"]))
	if err != nil {
		return nil, nil, err
	}
	_, decoders, err := fwDecoderState(tx, manifest.ID)
	if err != nil {
		return nil, nil, err
	}
	decoded := map[string]bool{}
	for _, signal := range decoders.keys {
		decoded[signal] = true
	}
	return dataTypes, decoded, nil
}

func (q *request) fwApplyCampaign(tx *sql.Tx, vehicle, campaign row, dataTypes map[string]string, readings []fwReading) (FleetWiseCollection, error) {
	out := FleetWiseCollection{CampaignName: campaign.Name, Status: dataText(campaign.Document["status"]), Deliveries: []FleetWiseDelivery{}}
	if out.Status != "RUNNING" {
		out.Reason = "Only a RUNNING campaign collects data."
		return out, nil
	}
	config, err := fwCampaignOf(campaign.Document, dataTypes)
	var refused *ObjectRefusal
	if errors.As(err, &refused) {
		out.Reason = refused.Message
		return out, nil
	}
	if err != nil {
		return out, err
	}
	events := map[string][]fwReading{}
	var ids []string
	for _, event := range config.collect(readings) {
		id, err := newID("uuid", "")
		if err != nil {
			return out, err
		}
		ids, events[id] = append(ids, id), event
		out.CollectedRows += len(event)
	}
	out.Events = len(ids)
	if out.Events == 0 {
		out.Reason = "The campaign collects none of these samples."
		return out, nil
	}
	destinations, _ := campaign.Document["dataDestinationConfigs"].([]any)
	if len(destinations) == 0 {
		out.Reason = "The campaign has no data destination."
	}
	for _, value := range destinations {
		// CreateCampaign admits only these two destination types.
		destination, _ := value.(map[string]any)
		deliver, settings := q.fwDeliverS3, destination["s3Config"]
		if settings == nil {
			deliver, settings = q.fwDeliverTimestream, destination["timestreamConfig"]
		}
		fields, _ := settings.(map[string]any)
		delivery, err := deliver(tx, vehicle, campaign, fields, ids, events)
		if errors.As(err, &refused) {
			delivery.DeliveredRows, delivery.Reason, err = 0, refused.Message, nil
		}
		if err != nil {
			return out, err
		}
		out.Deliveries = append(out.Deliveries, delivery)
	}
	return out, nil
}

// fwDeliverS3 writes the collected rows as one object of JSON lines under the
// documented processed-data key.
func (q *request) fwDeliverS3(tx *sql.Tx, vehicle, campaign row, config map[string]any, ids []string, events map[string][]fwReading) (FleetWiseDelivery, error) {
	out := FleetWiseDelivery{Destination: dataText(config["bucketArn"])}
	if dataText(config["dataFormat"]) != "JSON" {
		return out, &ObjectRefusal{Message: "The simulator writes JSON only; the destination's dataFormat is PARQUET, which is also the default."}
	}
	bucket, ok := strings.CutPrefix(out.Destination, "arn:aws:s3:::")
	if !ok {
		return out, &ObjectRefusal{Message: "The bucket is not in the simulator's partition."}
	}
	id, err := newID("uuid", "")
	if err != nil {
		return out, err
	}
	key := "processed-data/" + q.now().Format("year=2006/month=01/day=02/hour=15") + "/part-0000-" + id + ".json"
	if prefix := strings.TrimSuffix(dataText(config["prefix"]), "/"); prefix != "" {
		key = prefix + "/" + key
	}
	var data bytes.Buffer
	file, contentType := io.WriteCloser(fwPlainFile{&data}), "application/json"
	if dataText(config["storageCompressionFormat"]) != "NONE" { // GZIP is the documented default
		file, key, contentType = gzip.NewWriter(&data), key+".gz", "application/gzip"
	}
	lines := json.NewEncoder(file)
	for _, event := range ids {
		for _, r := range events[event] {
			var value any = json.RawMessage(r.text)
			if r.kind == "VARCHAR" {
				value = r.text
			}
			if err := lines.Encode(map[string]any{"eventId": event, "vehicleName": vehicle.Name, "name": campaign.Name, "time": r.at, "measure_name": r.signal, "measure_value_" + r.kind: value}); err != nil {
				return out, err
			}
			out.DeliveredRows++
		}
	}
	if err := file.Close(); err != nil {
		return out, err
	}
	if err := q.e.cfg.FleetWise.Write(q.ctx, tx, q.region, bucket, key, contentType, data.Bytes()); err != nil {
		return out, err
	}
	out.Destination = "s3://" + bucket + "/" + key
	return out, nil
}

type fwPlainFile struct{ io.Writer }

func (fwPlainFile) Close() error { return nil }

// fwDeliverTimestream writes the collected rows into a local Timestream table
// with the campaign's execution role and the rules of WriteRecords.
func (q *request) fwDeliverTimestream(tx *sql.Tx, vehicle, campaign row, config map[string]any, ids []string, events map[string][]fwReading) (FleetWiseDelivery, error) {
	out := FleetWiseDelivery{Destination: dataText(config["timestreamTableArn"])}
	allowed, err := q.e.cfg.FleetWise.Role(q.ctx, tx, dataText(config["executionRoleArn"]))
	if err != nil {
		return out, err
	}
	if !allowed("timestream:WriteRecords", out.Destination) {
		return out, &ObjectRefusal{Message: "The campaign's execution role is not allowed timestream:WriteRecords on the table."}
	}
	table, err := findARN(tx, "timestream-write", out.Destination)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (table.Kind != "table" || table.Region != q.region) {
		return out, &ObjectRefusal{Message: "The Timestream table does not exist in this Region."}
	}
	if err != nil {
		return out, err
	}
	dimension := func(name, value string) any { return map[string]any{"Name": name, "Value": value} }
	common := []any{dimension("vehicleName", vehicle.Name), dimension("name", campaign.Name)}
	attributes, _ := vehicle.Document["attributes"].(map[string]any)
	extra, _ := campaign.Document["dataExtraDimensions"].([]any)
	for _, attribute := range extra {
		if value := dataText(attributes[dataText(attribute)]); value != "" {
			common = append(common, dimension(dataText(attribute), value))
		}
	}
	var records []any
	for _, event := range ids {
		for _, r := range events[event] {
			records = append(records, map[string]any{"Dimensions": []any{dimension("eventId", event)}, "Time": r.at,
				"MeasureName": r.signal, "MeasureValueType": r.kind, "MeasureValue": r.text})
		}
	}
	accepted, rejected, err := q.storeTimeRecords(tx, table, map[string]any{"Dimensions": common}, records)
	if err != nil {
		return out, err
	}
	out.DeliveredRows = accepted
	if len(rejected) > 0 {
		out.Reason = fmt.Sprintf("Timestream rejected %d rows. The first reason: %s", len(rejected), rejected[0].Reason)
	}
	return out, nil
}
