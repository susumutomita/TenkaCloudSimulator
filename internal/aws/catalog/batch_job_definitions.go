package catalog

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The image name of a job definition is the small subset documented for the
// simulator; a URI, digest, registry port and free-form text are not accepted.
// Which of these names a job can run is decided when it is placed.
var batchDefinitionImage = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?$`)
var batchDefinitionRevision = regexp.MustCompile(`^(arn:aws:batch:[a-z0-9-]{1,32}:[0-9]{12}:job-definition/)?[A-Za-z0-9_-]{1,128}:[1-9][0-9]{0,9}$`)

const batchDefinitionLimit = 50

func (q *request) isBatchJobDefinition() bool {
	return q.b.spec.Model == "batch" && q.op.Resource == "jobDefinition"
}

// batchOnly refuses by name every member that the simulator would have to
// ignore.
func batchOnly(what string, fields map[string]any, allowed ...string) error {
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if !slices.Contains(allowed, key) {
			return invalid("The simulator does not support %s of %s.", key, what)
		}
	}
	return nil
}

func batchRegisterDefinition(input map[string]any) error {
	if err := batchOnly("a job definition", input, "jobDefinitionName", "type", "containerProperties", "platformCapabilities", "parameters", "retryStrategy", "timeout"); err != nil {
		return err
	}
	if err := batchName(input, "jobDefinitionName"); err != nil {
		return err
	}
	if input["type"] != "container" {
		return invalid("Only the single-container job definition type is supported.")
	}
	platform := "EC2"
	if caps, given := input["platformCapabilities"]; given {
		values, _ := caps.([]any)
		if len(values) != 1 || values[0] != "EC2" && values[0] != "FARGATE" {
			return invalid("platformCapabilities must hold either EC2 or FARGATE.")
		}
		platform = dataText(values[0])
	}
	container, _ := input["containerProperties"].(map[string]any)
	if err := batchContainer(container, platform); err != nil {
		return err
	}
	return batchRunRules(input)
}

// batchContainer checks the container of a job definition, and that of a job
// after its overrides.
func batchContainer(container map[string]any, platform string) error {
	if err := batchOnly("containerProperties", container, "image", "resourceRequirements", "command", "environment", "executionRoleArn"); err != nil {
		return err
	}
	image, _ := container["image"].(string)
	if len(image) > 255 || !batchDefinitionImage.MatchString(image) {
		return invalid("A bounded image name (optionally with a tag) is required; no image is pulled.")
	}
	role, given := container["executionRoleArn"]
	if given && !iamRoleARN.MatchString(dataText(role)) {
		return invalid("executionRoleArn must be the ARN of an IAM role.")
	}
	if platform == "FARGATE" && !given {
		return invalid("executionRoleArn is required for jobs that run on Fargate resources.")
	}
	if err := batchEnvironment(container); err != nil {
		return err
	}
	return batchResources(container, platform)
}

func batchResources(container map[string]any, platform string) error {
	resources, _ := container["resourceRequirements"].([]any)
	if len(resources) != 2 {
		return invalid("Provide exactly one MEMORY and one VCPU resource requirement.")
	}
	values := map[string]string{}
	for _, raw := range resources {
		resource, _ := raw.(map[string]any)
		values[dataText(resource["type"])] = dataText(resource["value"])
	}
	memory, err := strconv.ParseInt(values["MEMORY"], 10, 32)
	if err != nil || strconv.FormatInt(memory, 10) != values["MEMORY"] || memory < 4 || len(values) != 2 {
		return invalid("Resource requirements must be one VCPU and one MEMORY, an integer of at least 4 MiB.")
	}
	if platform == "FARGATE" {
		cpu := map[string]int64{"0.25": 256, "0.5": 512, "1": 1 << 10, "2": 2 << 10, "4": 4 << 10, "8": 8 << 10, "16": 16 << 10, "32": 32 << 10}[values["VCPU"]]
		if !fargateSize(cpu, memory) && !(cpu == 32<<10 && slices.Contains([]int64{61440, 122880, 249856}, memory)) {
			return invalid("VCPU %q with MEMORY %q is not a documented size of Fargate resources.", values["VCPU"], values["MEMORY"])
		}
		return nil
	}
	cpu, err := strconv.ParseInt(values["VCPU"], 10, 32)
	if err != nil || strconv.FormatInt(cpu, 10) != values["VCPU"] || cpu < 1 {
		return invalid("VCPU must be an integer of at least 1 for EC2 resources.")
	}
	return nil
}

// The interpreter takes at most 64 variables of 8 KiB together; the rest is
// for the variables that AWS Batch sets.
const (
	batchVariables     = 50
	batchVariableBytes = 7 << 10
)

func batchEnvironment(container map[string]any) error {
	variables, _ := container["environment"].([]any)
	size := 0
	for _, item := range variables {
		variable, _ := item.(map[string]any)
		name, value := dataText(variable["name"]), dataText(variable["value"])
		switch {
		case name == "" || strings.ContainsAny(name, "=\x00") || strings.ContainsRune(value, 0):
			return invalid("An environment variable needs a name without = and no NUL character.")
		case strings.HasPrefix(name, "AWS_BATCH"):
			return invalid("Environment variables cannot start with AWS_BATCH, which AWS Batch reserves.")
		}
		size += len(name) + len(value)
	}
	if len(variables) > batchVariables || size > batchVariableBytes {
		return invalid("The simulator allows at most %d environment variables of %d bytes together.", batchVariables, batchVariableBytes)
	}
	return nil
}

var (
	batchExitPattern   = regexp.MustCompile(`^([0-9]+\*?|\*)$`)
	batchReasonPattern = regexp.MustCompile(`^[A-Za-z0-9.:\s]*\*?$`)
)

// batchRunRules checks the members that say how often and how long a job runs,
// which a job definition and SubmitJob share.
func batchRunRules(input map[string]any) error {
	retry, _ := input["retryStrategy"].(map[string]any)
	if err := batchRange(retry, "attempts", 1, 10); err != nil {
		return err
	}
	rules, _ := retry["evaluateOnExit"].([]any)
	if len(rules) > 10 || len(rules) > 0 && retry["attempts"] == nil {
		return invalid("evaluateOnExit holds at most 10 conditions and needs attempts.")
	}
	for _, item := range rules {
		rule, _ := item.(map[string]any)
		if action := strings.ToUpper(dataText(rule["action"])); action != "RETRY" && action != "EXIT" {
			return invalid("The action of evaluateOnExit must be RETRY or EXIT.")
		}
		for member, pattern := range map[string]*regexp.Regexp{"onExitCode": batchExitPattern, "onReason": batchReasonPattern, "onStatusReason": batchReasonPattern} {
			if text, given := rule[member].(string); given && (len(text) > 512 || !pattern.MatchString(text)) {
				return invalid("%s of evaluateOnExit is not a pattern that the API reference allows.", member)
			}
		}
	}
	timeout, given := input["timeout"].(map[string]any)
	if seconds, _ := timeout["attemptDurationSeconds"].(int64); given && seconds < 60 {
		return invalid("attemptDurationSeconds must be at least 60.")
	}
	return nil
}

func batchDeregisterDefinition(input map[string]any) error {
	identifier, _ := input["jobDefinition"].(string)
	if !batchDefinitionRevision.MatchString(identifier) {
		return invalid("A job definition name:revision or revision ARN is required.")
	}
	return nil
}

func batchRequireActiveDefinition(previous, _ map[string]any) error {
	if previous["status"] != "ACTIVE" {
		return invalid("The active job definition revision does not exist.")
	}
	return nil
}

func (q *request) registerBatchDefinition() (map[string]any, error) {
	name := q.input["jobDefinitionName"].(string)
	res := q.resource()
	// RegisterJobDefinition authorizes the family, not the yet-unknown
	// revision ARN. Do IAM before entering the single-connection transaction.
	if err := q.authorize(q.formatARN(res, name, name, nil)); err != nil {
		return nil, err
	}
	tx, err := q.e.store.db.BeginTx(q.ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	revisions, err := list(tx, q.b.spec.Model, q.region, res.Kind, "")
	if err != nil {
		return nil, err
	}
	if len(revisions) >= res.Limit {
		return nil, &fault{kind: "limit", message: "The simulator job definition revision limit for this region is exhausted."}
	}
	revision := int64(1)
	for _, saved := range revisions {
		if saved.Document["jobDefinitionName"] != name {
			continue
		}
		stored, _ := saved.Document["revision"].(json.Number)
		number, err := stored.Int64()
		if err != nil || number < 1 || number >= 1<<31-1 {
			return nil, fmt.Errorf("invalid stored Batch job definition revision")
		}
		if number >= revision {
			revision = number + 1
		}
	}
	id := fmt.Sprintf("%s:%d", name, revision)
	arn := q.formatARN(res, id, name, nil)
	record := row{Service: q.b.spec.Model, Region: q.region, Kind: res.Kind, ID: id, Name: id, ARN: arn, Tags: map[string]string{},
		Document: map[string]any{
			"jobDefinitionName": name, "jobDefinitionArn": arn, "revision": revision,
			"status": "ACTIVE", "type": "container", "containerOrchestrationType": "ECS", "platformCapabilities": []any{"EC2"},
			"containerProperties": stored(q.input["containerProperties"]),
		},
	}
	for _, member := range []string{"platformCapabilities", "parameters", "retryStrategy", "timeout"} {
		if value, given := q.input[member]; given {
			record.Document[member] = stored(value)
		}
	}
	if err := insertNewResource(tx, res, &record, nil); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return q.output(record, nil), nil
}

func (q *request) describeBatchDefinitions() (map[string]any, error) {
	// DescribeJobDefinitions has no resource-level IAM target. Check before
	// reading any rows, including for exact IDs and empty or paginated lists.
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	inputToken, outputToken, limitKey := q.pagination()
	picks, byRevision := q.input["jobDefinitions"].([]any)
	chosen := map[string]bool{}
	if byRevision {
		if len(q.input) != 1 || len(picks) < 1 || len(picks) > 100 {
			return nil, invalid("Provide 1 to 100 jobDefinitions identifiers without other filters or page members.")
		}
		for _, raw := range picks {
			id, _ := raw.(string)
			if !batchDefinitionRevision.MatchString(id) {
				return nil, invalid("Each jobDefinitions identifier must be name:revision or a revision ARN.")
			}
			chosen[id] = true
		}
	}
	if err := batchName(q.input, "jobDefinitionName"); err != nil {
		return nil, err
	}
	name, _ := q.input["jobDefinitionName"].(string)
	status, hasStatus := q.input["status"].(string)
	if hasStatus && status != "ACTIVE" && status != "INACTIVE" {
		return nil, invalid("The status filter must be ACTIVE or INACTIVE.")
	}
	limit := 100
	if n, given := q.input[limitKey].(int64); given {
		if n < 1 || n > 100 {
			return nil, invalid("maxResults must be between 1 and 100.")
		}
		limit = int(n)
	}
	scope := fingerprint(q.input, inputToken, limitKey)
	var after int64
	if token, given := q.input[inputToken].(string); given {
		var valid bool
		after, valid = pageAfter(token, q.op.Name, q.region, scope)
		if !valid {
			return nil, invalid("Invalid pagination token for this request.")
		}
	}
	revisions, err := list(q.e.store.db, q.b.spec.Model, q.region, q.resource().Kind, "")
	if err != nil {
		return nil, err
	}
	page := []row{}
	next := ""
	for _, saved := range revisions {
		if saved.Seq <= after || byRevision && !chosen[saved.ID] && !chosen[saved.ARN] ||
			name != "" && name != saved.Document["jobDefinitionName"] || hasStatus && status != saved.Document["status"] {
			continue
		}
		if len(page) == limit {
			next = pageToken(q.op.Name, q.region, scope, page[len(page)-1].Seq)
			break
		}
		page = append(page, saved)
	}
	return q.listOutput(page, nil, outputToken, next), nil
}
