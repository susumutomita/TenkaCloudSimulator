package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Amazon Braket devices and quantum tasks. The device catalog holds one
// device: the local state-vector backend (braket_circuit.go), served under
// the ARN of the on-demand simulator SV1 so that SDK code written for SV1
// runs unchanged. A quantum task runs inside CreateQuantumTask: the program
// is parsed and simulated outside any transaction, and the write
// transaction stores the result file in the local S3 store and the task.

const (
	braketSV1          = "arn:aws:braket:::device/quantum-simulator/amazon/sv1"
	braketTaskKind     = "quantumTask"
	braketTaskCap      = 1000                // simulator limit of tasks kept per Region
	braketTaskKeep     = 90 * 24 * time.Hour // simulator retention of tasks
	braketDefaultPage  = 100                 // simulator choice: the API reference states no default
	braketMaxActionLen = 5 * 1000 * 1000     // documented: the quantum task action is limited to 5MB
	braketResultsFile  = "results.json"      // the Braket SDK reads <outputS3Directory>/results.json
	braketProgramName  = "braket.ir.openqasm.program"
	braketParamsHeader = "braket.device_schema.simulators.gate_model_simulator_device_parameters"
)

// braketRegions are the Regions of the simulator that the Braket developer
// guide lists for SV1 ("Amazon Braket supported regions and devices").
var braketRegions = map[string]bool{"us-east-1": true, "us-west-2": true}

// BraketResultRequest is one result file Braket writes into local S3.
type BraketResultRequest struct {
	Region, Bucket, Key string
	Data                []byte
}

// BraketResultError is a refusal of the result write (missing bucket,
// another Region, invalid key); CreateQuantumTask answers it as a
// ValidationException and stores nothing.
type BraketResultError struct{ Message string }

func (e *BraketResultError) Error() string { return e.Message }

func braketFault(code, format string, args ...any) *fault {
	kind := map[string]string{"ResourceNotFoundException": "notfound", "ConflictException": "conflict", "ServiceQuotaExceededException": "limit"}[code]
	if kind == "" {
		kind = "validation"
	}
	return &fault{kind: kind, code: code, message: fmt.Sprintf(format, args...)}
}

func braketInvalid(format string, args ...any) *fault {
	return braketFault("ValidationException", format, args...)
}

// braketCapabilities describes what the local backend runs, in the
// GateModelSimulatorDeviceCapabilities schema the Braket SDK parses.
func braketCapabilities() string {
	capabilities := map[string]any{
		"braketSchemaHeader": map[string]any{"name": "braket.device_schema.simulators.gate_model_simulator_device_capabilities", "version": "1"},
		"service": map[string]any{
			"braketSchemaHeader": map[string]any{"name": "braket.device_schema.device_service_properties", "version": "1"},
			"executionWindows":   []any{map[string]any{"executionDay": "Everyday", "windowStartHour": "00:00", "windowEndHour": "23:59:59"}},
			"shotsRange":         []any{1, braketMaxShots},
		},
		"action": map[string]any{braketProgramName: map[string]any{
			"actionType": braketProgramName, "version": []any{"1"},
			"supportedOperations": braketGateNames(), "supportedModifiers": []any{}, "supportedPragmas": []any{},
			"forbiddenPragmas": []any{}, "supportedResultTypes": []any{},
		}},
		"paradigm": map[string]any{
			"braketSchemaHeader": map[string]any{"name": "braket.device_schema.simulators.gate_model_simulator_paradigm_properties", "version": "1"},
			"qubitCount":         braketMaxQubits,
		},
		"deviceParameters": map[string]any{},
	}
	data, _ := json.Marshal(capabilities)
	return string(data)
}

func braketDeviceSummary() map[string]any {
	return map[string]any{"deviceArn": braketSV1, "deviceName": "SV1", "providerName": "Amazon Braket", "deviceType": "SIMULATOR", "deviceStatus": "ONLINE"}
}

func (q *request) braketProject(value map[string]any) (map[string]any, error) {
	enc := &encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("invalid Amazon Braket output")
	}
	return out.(map[string]any), nil
}

func braketGetDevice(q *request) (map[string]any, error) {
	arn := dataText(q.input["deviceArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if arn != braketSV1 || !braketRegions[q.region] {
		return nil, braketFault("ResourceNotFoundException", "The device %s is not in the local device catalog of %s.", arn, q.region)
	}
	out := braketDeviceSummary()
	out["deviceCapabilities"] = braketCapabilities()
	return q.braketProject(out)
}

func braketSearchDevices(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	filters, _ := q.input["filters"].([]any)
	match := true
	for _, raw := range filters {
		filter, _ := raw.(map[string]any)
		if name := dataText(filter["name"]); name != "deviceArn" {
			return nil, braketInvalid("Only the deviceArn filter is supported; %q is not.", name)
		}
		values, _ := filter["values"].([]any)
		match = match && slices.Contains(values, any(braketSV1))
	}
	if _, err := q.braketPage("SearchDevices", ""); err != nil {
		return nil, err
	}
	devices := []any{}
	if match && braketRegions[q.region] {
		devices = append(devices, braketDeviceSummary())
	}
	return q.braketProject(map[string]any{"devices": devices})
}

// braketPage reads maxResults and the sequence a nextToken continues after.
func (q *request) braketPage(op, scope string) ([2]int64, error) {
	limit := int64(braketDefaultPage)
	if n, ok := q.input["maxResults"].(int64); ok {
		limit = n
	}
	var after int64
	if token, ok := q.input["nextToken"].(string); ok {
		seq, valid := pageAfter(token, op, q.region, scope)
		if !valid {
			return [2]int64{}, braketInvalid("The nextToken is not valid for this request.")
		}
		after = seq
	}
	return [2]int64{limit, after}, nil
}

// braketKeyPrefix applies the documented outputS3KeyPrefix rules: no "../"
// or "./", none of the characters {}[]<>\|^~`%#", and, in the simulator, no
// control characters.
var braketKeyPrefixChars = regexp.MustCompile("[{}\\[\\]<>\\\\|^~`%#\"]")

var braketBucketName = regexp.MustCompile(`^[a-z0-9][.\-a-z0-9]{1,61}[a-z0-9]$`)

func braketText(member, value string) error {
	if !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return braketInvalid("%s must not contain control characters.", member)
	}
	return nil
}

// braketAction reads the action: one OpenQASM program object with no inputs.
func braketAction(text string) (*braketCircuit, json.RawMessage, error) {
	if len(text) > braketMaxActionLen {
		return nil, nil, braketInvalid("The action exceeds the documented 5MB limit.")
	}
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var action struct {
		Header *struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"braketSchemaHeader"`
		Source *string        `json:"source"`
		Inputs map[string]any `json:"inputs"`
	}
	var rest json.RawMessage
	if err := decoder.Decode(&action); err != nil || decoder.Decode(&rest) != io.EOF {
		return nil, nil, braketInvalid("The action must be one JSON object.")
	}
	if action.Header == nil || action.Header.Name != braketProgramName || action.Header.Version != "1" {
		return nil, nil, braketInvalid("The local SV1 backend runs only %s version 1 actions.", braketProgramName)
	}
	if action.Source == nil {
		return nil, nil, braketInvalid("The OpenQASM program has no source.")
	}
	if len(action.Inputs) > 0 {
		return nil, nil, braketInvalid("Program inputs are not supported by the local SV1 backend.")
	}
	circuit, err := braketParse(*action.Source)
	if err != nil {
		return nil, nil, braketInvalid("The OpenQASM program is not supported by the local SV1 backend: %v.", err)
	}
	return circuit, json.RawMessage(text), nil
}

// braketDeviceParameters accepts the SV1 parameter document, which is
// stored and echoed; the local backend takes the qubit count from the program.
func braketDeviceParameters(text string) error {
	decoder := json.NewDecoder(strings.NewReader(text))
	var parameters struct {
		Header *struct {
			Name string `json:"name"`
		} `json:"braketSchemaHeader"`
	}
	var rest json.RawMessage
	if err := decoder.Decode(&parameters); err != nil || decoder.Decode(&rest) != io.EOF {
		return braketInvalid("deviceParameters must be one JSON object.")
	}
	if parameters.Header != nil && parameters.Header.Name != braketParamsHeader {
		return braketInvalid("deviceParameters must be %s parameters for SV1.", braketParamsHeader)
	}
	return nil
}

func (q *request) braketTaskARN(id string) string {
	return "arn:aws:braket:" + q.region + ":" + q.e.cfg.Account + ":quantum-task/" + id
}

// braketVisible hides tasks created longer ago than the retention.
func (q *request) braketVisible(r row) (bool, error) {
	created, err := time.Parse(time.RFC3339Nano, dataText(r.Document["createdAt"]))
	if err != nil {
		return false, errors.New("invalid stored Braket task time")
	}
	return !created.Before(q.now().Add(-braketTaskKeep)), nil
}

func braketCreateQuantumTask(q *request) (map[string]any, error) {
	if err := refuseMembers(q.input, "ValidationException", "hybrid jobs, reservations and experimental capabilities are not simulated.", "jobToken", "associations"); err != nil {
		return nil, err
	}
	if experimental, ok := q.input["experimentalCapabilities"].(map[string]any); ok && dataText(experimental["enabled"]) == "ALL" {
		return nil, braketInvalid("Experimental capabilities are not available on the local SV1 backend.")
	}
	device := dataText(q.input["deviceArn"])
	bucket, prefix := dataText(q.input["outputS3Bucket"]), dataText(q.input["outputS3KeyPrefix"])
	shots, _ := q.input["shots"].(int64)
	for member, value := range map[string]string{"deviceArn": device, "outputS3Bucket": bucket, "outputS3KeyPrefix": prefix, "deviceParameters": dataText(q.input["deviceParameters"])} {
		if err := braketText(member, value); err != nil {
			return nil, err
		}
	}
	if !braketBucketName.MatchString(bucket) {
		return nil, braketInvalid("outputS3Bucket must be a valid S3 bucket name.")
	}
	if strings.Contains(prefix, "../") || strings.Contains(prefix, "./") || braketKeyPrefixChars.MatchString(prefix) {
		return nil, braketInvalid("outputS3KeyPrefix must not contain ../, ./ or any of the characters {}[]<>\\|^~`%%#\".")
	}
	if shots < 1 || shots > braketMaxShots {
		return nil, braketInvalid("shots must be between 1 and %d on the local SV1 backend; shots=0 result types are not supported.", braketMaxShots)
	}
	parameters, hasParameters := q.input["deviceParameters"].(string)
	if hasParameters {
		if err := braketDeviceParameters(parameters); err != nil {
			return nil, err
		}
	} else {
		parameters = "{}"
	}
	tags := map[string]string{}
	if raw, ok := q.input["tags"].(map[string]any); ok {
		for key, value := range raw {
			text, _ := value.(string)
			if err := braketText("tags", key+text); err != nil {
				return nil, err
			}
			tags[key] = text
		}
	}
	if len(tags) > maxTagsPerResource {
		return nil, braketInvalid("At most %d tags are supported per resource.", maxTagsPerResource)
	}
	if q.e.cfg.BraketResult == nil {
		return nil, braketInvalid("This simulator has no local S3 store bound for Braket results.")
	}
	id, err := newID("uuid", "")
	if err != nil {
		return nil, err
	}
	arn := q.braketTaskARN(id)
	if err := q.authorize(device); err != nil {
		return nil, err
	}
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("braket:TagResource", arn); err != nil {
			return nil, err
		}
	}
	if device != braketSV1 {
		return nil, braketInvalid("The device %s is not in the local device catalog; only SV1 (%s) runs quantum tasks.", device, braketSV1)
	}
	if !braketRegions[q.region] {
		return nil, braketInvalid("SV1 is not offered in %s; the simulator serves it in us-east-1 and us-west-2.", q.region)
	}
	circuit, action, err := braketAction(dataText(q.input["action"]))
	if err != nil {
		return nil, err
	}
	directory := strings.TrimSuffix(prefix, "/") + "/" + id
	key := directory + "/" + braketResultsFile
	if len(key) > 1024 {
		return nil, braketInvalid("outputS3KeyPrefix is too long: the result key %s/%s would exceed 1024 bytes.", "<prefix>/"+id, braketResultsFile)
	}
	token := dataText(q.input["clientToken"])
	request := fingerprint(q.input, "clientToken")
	replayed, err := q.braketReplay(token, request)
	if err != nil || replayed != "" {
		if err != nil {
			return nil, err
		}
		return q.braketProject(map[string]any{"quantumTaskArn": replayed})
	}
	// Simulate before the write transaction so the store is never held.
	created := q.now()
	measurements := circuit.sample(int(shots), arn)
	result := map[string]any{
		"braketSchemaHeader": map[string]any{"name": "braket.task_result.gate_model_task_result", "version": "1"},
		"measurements":       measurements,
		"measuredQubits":     circuit.measured,
		"taskMetadata": map[string]any{
			"braketSchemaHeader": map[string]any{"name": "braket.task_result.task_metadata", "version": "1"},
			"id":                 arn, "shots": shots, "deviceId": device, "status": "COMPLETED",
			"createdAt": created.Format(time.RFC3339Nano), "endedAt": created.Format(time.RFC3339Nano),
		},
		"additionalMetadata": map[string]any{"action": action},
	}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	err = q.commit(func(tx *sql.Tx) error {
		replay, err := q.braketIdempotent(tx, token, request)
		if err != nil || replay != "" {
			if replay != "" {
				replayed = replay
			}
			return err
		}
		if err := q.braketPurge(tx); err != nil {
			return err
		}
		held, err := countKind(tx, "braket", q.region, braketTaskKind, "")
		if err != nil {
			return err
		}
		if held >= braketTaskCap {
			return braketFault("ServiceQuotaExceededException", "The simulator keeps at most %d quantum tasks per Region; tasks are kept for 90 days.", braketTaskCap)
		}
		if err := q.e.cfg.BraketResult(q.ctx, tx, BraketResultRequest{Region: q.region, Bucket: bucket, Key: key, Data: data}); err != nil {
			var refused *BraketResultError
			if errors.As(err, &refused) {
				return braketInvalid("The result cannot be written: %s", refused.Message)
			}
			return err
		}
		at := created.Format(time.RFC3339Nano)
		document := map[string]any{"quantumTaskArn": arn, "status": "COMPLETED", "deviceArn": device, "deviceParameters": parameters,
			"shots": shots, "outputS3Bucket": bucket, "outputS3Directory": directory, "createdAt": at, "endedAt": at, "numSuccessfulShots": shots}
		seq, err := nextSeq(tx)
		if err != nil {
			return err
		}
		if err := insertRow(tx, row{Service: "braket", Region: q.region, Kind: braketTaskKind, ID: id, Name: id, ARN: arn, Document: document, Tags: tags, Seq: seq}); err != nil {
			return err
		}
		return q.braketRemember(tx, token, request, arn)
	})
	if err != nil {
		return nil, err
	}
	if replayed != "" {
		arn = replayed
	}
	return q.braketProject(map[string]any{"quantumTaskArn": arn})
}

// braketReplay answers a replayed clientToken before anything is simulated.
func (q *request) braketReplay(token, request string) (string, error) {
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	return q.braketIdempotent(tx, token, request)
}

func (q *request) braketIdempotent(tx *sql.Tx, token, request string) (string, error) {
	var previous, arn string
	err := tx.QueryRow("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service='braket' AND region=? AND operation=? AND token=? AND created>?",
		q.region, q.op.Name, token, q.now().Unix()-idempotencyLifetime).Scan(&previous, &arn)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if previous != request {
		return "", braketInvalid("The clientToken was already used with different parameters.")
	}
	return arn, nil
}

func (q *request) braketRemember(tx *sql.Tx, token, request, arn string) error {
	if _, err := tx.Exec("DELETE FROM aws_catalog_idempotency WHERE created<=?", q.now().Unix()-idempotencyLifetime); err != nil {
		return err
	}
	var held int
	if err := tx.QueryRow("SELECT count(*) FROM aws_catalog_idempotency").Scan(&held); err != nil {
		return err
	}
	if held >= maxIdempotencyRows {
		return braketInvalid("The simulator client-token budget is exhausted.")
	}
	return exactlyOne(tx.Exec("INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)", "braket", q.region, q.op.Name, token, request, arn, q.now().Unix()))
}

// braketPurge removes the tasks of this Region the retention already hides.
func (q *request) braketPurge(tx *sql.Tx) error {
	rows, err := list(tx, "braket", q.region, braketTaskKind, "")
	if err != nil {
		return err
	}
	for _, r := range rows {
		visible, err := q.braketVisible(r)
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

// braketTask loads a task of this Region by its exact ARN, after authorization.
func (q *request) braketTask(reader querier, arn string) (row, error) {
	r, err := findARN(reader, "braket", arn)
	visible := false
	if err == nil && r.Kind == braketTaskKind && r.Region == q.region {
		if visible, err = q.braketVisible(r); err != nil {
			return row{}, err
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return row{}, err
	}
	if !visible {
		return row{}, braketFault("ResourceNotFoundException", "The quantum task %s was not found.", arn)
	}
	return r, nil
}

// braketTaskOutput turns stored times into time values for the projection.
func braketTaskOutput(r row) (map[string]any, error) {
	out := map[string]any{}
	for key, value := range r.Document {
		out[key] = value
	}
	for _, member := range []string{"createdAt", "endedAt"} {
		at, err := time.Parse(time.RFC3339Nano, dataText(out[member]))
		if err != nil {
			return nil, errors.New("invalid stored Braket task time")
		}
		out[member] = at
	}
	tags := map[string]any{}
	for key, value := range r.Tags {
		tags[key] = value
	}
	out["tags"] = tags
	return out, nil
}

func braketGetQuantumTask(q *request) (map[string]any, error) {
	arn := dataText(q.input["quantumTaskArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := q.braketTask(q.readStore(), arn)
	if err != nil {
		return nil, err
	}
	out, err := braketTaskOutput(r)
	if err != nil {
		return nil, err
	}
	// QueueInfo for a finished task, as the Braket SDK documents it for
	// a COMPLETED task: no position and a message naming the status.
	if names, ok := q.input["additionalAttributeNames"].([]any); ok && slices.Contains(names, any("QueueInfo")) {
		status := dataText(r.Document["status"])
		out["queueInfo"] = map[string]any{"queue": "QUANTUM_TASKS_QUEUE", "queuePriority": "Normal", "position": "None",
			"message": "Task is in " + status + " status. AmazonBraket does not show queue position for this status."}
	}
	return q.braketProject(out)
}

func braketCancelQuantumTask(q *request) (map[string]any, error) {
	arn := dataText(q.input["quantumTaskArn"])
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := q.braketTask(q.readStore(), arn)
	if err != nil {
		return nil, err
	}
	return nil, braketFault("ConflictException", "The quantum task %s is %s and can no longer be cancelled.", arn, dataText(r.Document["status"]))
}

// braketTaskFilter is one SearchQuantumTasks filter.
type braketTaskFilter struct {
	name, operator string
	values         []string
	times          []time.Time
}

var braketTextFilters = map[string]string{"quantumTaskArn": "quantumTaskArn", "deviceArn": "deviceArn", "jobArn": "jobArn", "status": "status"}

func braketTaskFilters(raw []any) ([]braketTaskFilter, error) {
	var filters []braketTaskFilter
	for _, item := range raw {
		node, _ := item.(map[string]any)
		f := braketTaskFilter{name: dataText(node["name"]), operator: dataText(node["operator"])}
		values, _ := node["values"].([]any)
		for _, value := range values {
			text, _ := value.(string)
			f.values = append(f.values, text)
		}
		switch {
		case braketTextFilters[f.name] != "":
			if f.operator != "EQUAL" {
				return nil, braketInvalid("The %s filter takes the EQUAL operator in the simulator.", f.name)
			}
		case f.name == "createdAt":
			for _, text := range f.values {
				at, err := time.Parse(time.RFC3339Nano, text)
				if err != nil || at.UTC().Year() < 1 || at.UTC().Year() > 9999 {
					return nil, braketInvalid("createdAt filter values must be RFC 3339 timestamps.")
				}
				f.times = append(f.times, at.UTC())
			}
			if (f.operator == "BETWEEN") != (len(f.times) == 2) || f.operator != "BETWEEN" && len(f.times) != 1 {
				return nil, braketInvalid("The createdAt filter takes one value, or two values with BETWEEN.")
			}
		default:
			return nil, braketInvalid("Filter name %q is not supported; use quantumTaskArn, deviceArn, jobArn, status or createdAt.", f.name)
		}
		filters = append(filters, f)
	}
	return filters, nil
}

func (f braketTaskFilter) keeps(r row) (bool, error) {
	if field := braketTextFilters[f.name]; field != "" {
		return slices.Contains(f.values, dataText(r.Document[field])), nil
	}
	created, err := time.Parse(time.RFC3339Nano, dataText(r.Document["createdAt"]))
	if err != nil {
		return false, errors.New("invalid stored Braket task time")
	}
	switch f.operator {
	case "LT":
		return created.Before(f.times[0]), nil
	case "LTE":
		return !created.After(f.times[0]), nil
	case "EQUAL":
		return created.Equal(f.times[0]), nil
	case "GT":
		return created.After(f.times[0]), nil
	case "GTE":
		return !created.Before(f.times[0]), nil
	}
	return !created.Before(f.times[0]) && !created.After(f.times[1]), nil
}

func braketSearchQuantumTasks(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	raw, _ := q.input["filters"].([]any)
	filters, err := braketTaskFilters(raw)
	if err != nil {
		return nil, err
	}
	scope := fingerprint(map[string]any{"filters": raw})
	page, err := q.braketPage("SearchQuantumTasks", scope)
	if err != nil {
		return nil, err
	}
	rows, err := list(q.readStore(), "braket", q.region, braketTaskKind, "")
	if err != nil {
		return nil, err
	}
	tasks, next, last := []any{}, "", int64(0)
	for _, r := range rows {
		if r.Seq <= page[1] {
			continue
		}
		keep, err := q.braketVisible(r)
		for _, f := range filters {
			if err != nil || !keep {
				break
			}
			keep, err = f.keeps(r)
		}
		if err != nil {
			return nil, err
		}
		if !keep {
			continue
		}
		if int64(len(tasks)) == page[0] {
			next = pageToken("SearchQuantumTasks", q.region, scope, last)
			break
		}
		out, err := braketTaskOutput(r)
		if err != nil {
			return nil, err
		}
		tasks, last = append(tasks, out), r.Seq
	}
	result := map[string]any{"quantumTasks": tasks}
	if next != "" {
		result["nextToken"] = next
	}
	return q.braketProject(result)
}
