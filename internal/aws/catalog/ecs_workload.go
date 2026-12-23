package catalog

import (
	"cmp"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"strings"
	"time"
)

// ECS services and tasks are rows of aws_catalog_resources (kinds "service"
// and "task", parent = cluster name), so the generic tag operations reach
// them by ARN. A task that the simulator can run gets its states from the
// worker in ecs_worker.go; any other fails to start, which is derived on read
// from its stored times and the engine clock.
const (
	// ecsStartWindowMS is how long a task that the simulator cannot run stays
	// PROVISIONING before its start fails (a simulator choice; AWS documents no
	// duration).
	ecsStartWindowMS = 2000
	// ecsRetentionMS keeps a stopped task or an INACTIVE service visible.
	// DescribeTasks documents "at least one hour" for stopped tasks; the
	// simulator keeps both for exactly one hour.
	ecsRetentionMS = 3600 * 1000
	// ecsRunCountMax is the documented "Tasks launched per run-task" quota.
	ecsRunCountMax = 10
	// ecsServicesPerCluster is the documented "Services per cluster" quota.
	ecsServicesPerCluster = 5000
	// ecsTasksPerCluster bounds retained task rows per cluster (simulator).
	ecsTasksPerCluster = 1000
	// ecsOverridesMax is the documented 8192-character overrides limit.
	ecsOverridesMax = 8192
	// ecsFailedToStart is the stoppedReason of a task that an earlier version
	// accepted. Since then a task stores its own reason (_failReason).
	ecsFailedToStart = "Task failed to start: the simulator has no container runtime, so no container image was pulled or run."
)

var (
	ecsTaskID      = regexp.MustCompile(`^[0-9a-f]{32}$`)
	ecsStartedBy   = regexp.MustCompile(`^[A-Za-z0-9/_-]{1,128}$`)
	ecsServiceName = ecsName
)

func ecsNotFound(code, message string) error {
	return &fault{kind: "notfound", code: code, message: message}
}

func ecsInvalid(message string) error {
	return &fault{kind: "validation", code: "InvalidParameterException", message: message}
}

func ecsRandomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// ecsDeploymentID is "ecs-svc/" and 19 decimal digits, the documented form.
func ecsDeploymentID() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(8_000_000_000_000_000_000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("ecs-svc/%019d", n.Int64()+1_000_000_000_000_000_000), nil
}

// ecsNoControl refuses U+0000 and other C0 controls in every stored string.
func ecsNoControl(value any) error {
	switch v := value.(type) {
	case string:
		for _, r := range v {
			if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
				return ecsInvalid("Control characters are not allowed in request strings.")
			}
		}
	case []any:
		for _, item := range v {
			if err := ecsNoControl(item); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, item := range v {
			if err := ecsNoControl(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func (q *request) ecsARN(kind, path string) string {
	return fmt.Sprintf("arn:aws:ecs:%s:%s:%s/%s", q.region, q.e.cfg.Account, kind, path)
}

// ecsClusterName resolves the cluster member (short name or ARN of this
// Region and account) without reading the store. The default cluster is
// assumed when the member is absent, as every operation documents.
func (q *request) ecsClusterName() (string, error) {
	ident, _ := q.input["cluster"].(string)
	if ident == "" {
		return "default", nil
	}
	if strings.HasPrefix(ident, "arn:") {
		name, ok := strings.CutPrefix(ident, q.ecsARN("cluster", ""))
		if !ok || !ecsName.MatchString(name) {
			return "", ecsNotFound("ClusterNotFoundException", "The referenced cluster was not found.")
		}
		return name, nil
	}
	if !ecsName.MatchString(ident) {
		return "", ecsNotFound("ClusterNotFoundException", "The referenced cluster was not found.")
	}
	return ident, nil
}

// ecsCluster reads the stored cluster row. Clusters are deleted on
// DeleteCluster, so a stored row is an ACTIVE cluster.
func (q *request) ecsCluster(db querier, name string) (row, error) {
	r, err := findARN(db, "ecs", q.ecsARN("cluster", name))
	if errors.Is(err, sql.ErrNoRows) || err == nil && (r.Kind != "cluster" || r.Region != q.region) {
		return row{}, ecsNotFound("ClusterNotFoundException", "The referenced cluster was not found.")
	}
	return r, err
}

// ecsSameCluster rechecks inside a write transaction that the cluster read
// before authorization is still the same incarnation.
func (q *request) ecsSameCluster(tx *sql.Tx, cluster row) error {
	current, err := q.ecsCluster(tx, cluster.Name)
	if err != nil {
		return err
	}
	if current.Seq != cluster.Seq {
		return ecsNotFound("ClusterNotFoundException", "The referenced cluster was not found.")
	}
	return nil
}

func ecsInt(doc map[string]any, key string) int64 {
	switch v := doc[key].(type) {
	case json.Number:
		n, _ := v.Int64()
		return n
	case int64:
		return v
	}
	return 0
}

func ecsTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

// ecsTaskStop returns when and why a task stopped, evaluated at now.
func ecsTaskStop(doc map[string]any, now int64) (stopped bool, at int64, code string) {
	if at := ecsInt(doc, "_stopMS"); at != 0 {
		// Before tasks could run, only StopTask stored a stop, without a code.
		return true, at, cmp.Or(dataText(doc["_stopCode"]), "UserInitiated")
	}
	if fail := ecsInt(doc, "_failMS"); fail != 0 && now >= fail {
		return true, fail, "TaskFailedToStart"
	}
	return false, 0, ""
}

// ecsDesiredStop reports whether the desired status of a task is STOPPED: it
// has stopped, or StopTask asked its program to end.
func ecsDesiredStop(doc map[string]any, now int64) bool {
	stopped, _, _ := ecsTaskStop(doc, now)
	return stopped || ecsInt(doc, "_stoppingMS") != 0
}

func ecsTaskVisible(doc map[string]any, now int64) bool {
	stopped, at, _ := ecsTaskStop(doc, now)
	return !stopped || now < at+ecsRetentionMS
}

func ecsServiceVisible(doc map[string]any, now int64) bool {
	if doc["status"] != "INACTIVE" {
		return true
	}
	return now < ecsInt(doc, "_inactiveMS")+ecsRetentionMS
}

// ecsVisible reports whether a service or task row is still retained; other
// ECS rows are always visible. Generic tag operations use it too.
func ecsVisible(r row, now time.Time) bool {
	switch r.Kind {
	case "task":
		return ecsTaskVisible(r.Document, now.UnixMilli())
	case "service":
		return ecsServiceVisible(r.Document, now.UnixMilli())
	}
	return true
}

// ecsTaskView is the official Task structure at now.
func (q *request) ecsTaskView(r row, now int64, tags bool) map[string]any {
	doc := r.Document
	out := map[string]any{}
	for _, key := range []string{"taskArn", "clusterArn", "taskDefinitionArn", "group", "launchType", "capacityProviderName", "platformVersion", "cpu", "memory", "overrides", "startedBy"} {
		if value, ok := doc[key]; ok {
			out[key] = value
		}
	}
	out["createdAt"] = ecsTime(ecsInt(doc, "_createdMS"))
	out["enableExecuteCommand"] = false
	out["attachments"] = []any{}
	out["healthStatus"] = "UNKNOWN"
	stopped, at, code := ecsTaskStop(doc, now)
	last, desired, containerStatus, version := cmp.Or(dataText(doc["_status"]), "PROVISIONING"), "RUNNING", "PENDING", 1+ecsInt(doc, "_changes")
	reason, reasoned := doc["_stopReason"].(string)
	details := map[string]any{}
	if last == "RUNNING" {
		containerStatus = "RUNNING"
	}
	if started := ecsInt(doc, "_startedMS"); started != 0 {
		out["startedAt"] = ecsTime(started)
	}
	if ecsDesiredStop(doc, now) {
		desired = "STOPPED"
		out["stopCode"] = cmp.Or(code, "UserInitiated")
		out["stoppingAt"] = ecsTime(cmp.Or(ecsInt(doc, "_stoppingMS"), at))
	}
	if stopped {
		last, containerStatus, version = "STOPPED", "STOPPED", max(version, 2)
		out["stoppedAt"] = ecsTime(at)
		if out["startedAt"] != nil {
			out["executionStoppedAt"] = ecsTime(at)
		}
		if exit, exited := doc["_exitCode"]; exited {
			details["exitCode"] = exit
		}
		if text, given := doc["_containerReason"]; given {
			details["reason"] = text
		}
		if doc["_stopMS"] == nil {
			reason, reasoned = cmp.Or(dataText(doc["_failReason"]), ecsFailedToStart), true
			details["reason"] = reason
		}
	}
	if reasoned {
		out["stoppedReason"] = reason
	}
	out["lastStatus"], out["desiredStatus"], out["version"] = last, desired, version
	containers := []any{}
	stored, _ := doc["containers"].([]any)
	for _, item := range stored {
		c, _ := item.(map[string]any)
		view := map[string]any{"containerArn": c["containerArn"], "taskArn": doc["taskArn"], "name": c["name"], "image": c["image"], "lastStatus": containerStatus}
		maps.Copy(view, details)
		containers = append(containers, view)
	}
	out["containers"] = containers
	if tags {
		out["tags"] = q.renderTags("Tags", r.Tags)
	}
	return out
}

func (q *request) ecsProject(shape string, value map[string]any) map[string]any {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	out, _ := enc.project(shape, value, 0)
	projected, _ := out.(map[string]any)
	return projected
}

func ecsIncludeTags(input map[string]any) bool {
	include, _ := input["include"].([]any)
	for _, item := range include {
		if item == "TAGS" {
			return true
		}
	}
	return false
}

// ecsTags validates a request tag list: unique keys and no aws: prefix on a
// key or a value, as the Tag documentation states.
func (q *request) ecsTags() (map[string]string, error) {
	tags := map[string]string{}
	list, _ := q.input["tags"].([]any)
	for _, item := range list {
		pair, _ := item.(map[string]any)
		key, _ := pair["key"].(string)
		value, _ := pair["value"].(string)
		if _, dup := tags[key]; dup {
			return nil, ecsInvalid("Tag keys must be unique.")
		}
		if strings.HasPrefix(strings.ToLower(key), "aws:") || strings.HasPrefix(strings.ToLower(value), "aws:") {
			return nil, ecsInvalid("Tag keys and values must not start with the reserved aws: prefix.")
		}
		tags[key] = value
	}
	return tags, nil
}

// ecsClientToken applies the documented character range (33-126) and length.
func ecsClientToken(input map[string]any, max int) (string, error) {
	token, ok := input["clientToken"].(string)
	if !ok {
		return "", nil
	}
	if token == "" || len(token) > max {
		return "", ecsInvalid(fmt.Sprintf("clientToken must have 1 to %d characters.", max))
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 33 || token[i] > 126 {
			return "", ecsInvalid("clientToken characters must be in the ASCII range 33-126.")
		}
	}
	return token, nil
}

// ecsTaskDefinition resolves family, family:revision or a revision ARN to an
// ACTIVE revision. A non-empty action is authorized on it before the answer
// says whether it exists.
func (q *request) ecsTaskDefinition(ident string, action string) (row, error) {
	prefix := q.ecsARN("task-definition", "")
	key, isARN := strings.CutPrefix(ident, prefix)
	if strings.HasPrefix(ident, "arn:") && !isARN {
		key = ""
	}
	var found row
	var err error
	arn := prefix + key
	switch {
	case ecsName.MatchString(key) && !isARN:
		found, err = scanRow(q.e.store.db.QueryRow("SELECT "+columns+` FROM aws_catalog_resources
WHERE service='ecs' AND region=? AND kind='taskDefinition' AND name=?
AND substr(arn,1,length(?))=? AND json_extract(document,'$.status')='ACTIVE'
ORDER BY seq DESC LIMIT 1`, q.region, key, prefix, prefix))
		arn += ":*"
	case key != "":
		found, err = findARN(q.e.store.db, "ecs", arn)
	default:
		err = sql.ErrNoRows
		arn = prefix + "*"
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return row{}, err
	}
	if err == nil {
		arn = found.ARN
	}
	if action != "" {
		if err := q.authorizeAction(action, arn); err != nil {
			return row{}, err
		}
	}
	if errors.Is(err, sql.ErrNoRows) || found.Kind != "taskDefinition" || found.Region != q.region {
		return row{}, Failure("ClientException", "The task definition does not exist.")
	}
	if found.Document["status"] != "ACTIVE" {
		return row{}, Failure("ClientException", "An INACTIVE task definition cannot run new tasks or be used by a service.")
	}
	if !ecsFargateCompatible(found.Document) {
		return row{}, Failure("ClientException", "Task definition does not support launch_type FARGATE.")
	}
	return found, nil
}

func ecsFargateCompatible(doc map[string]any) bool {
	list, _ := doc["requiresCompatibilities"].([]any)
	for _, item := range list {
		if item == "FARGATE" {
			return true
		}
	}
	return false
}

// ecsPlacement resolves launchType or a capacity provider strategy. Only
// Fargate capacity exists; EC2 and EXTERNAL have no container instance.
func ecsPlacement(input map[string]any, cluster row) (launchType string, strategy []any, err error) {
	launchType, _ = input["launchType"].(string)
	strategy, hasStrategy := input["capacityProviderStrategy"].([]any)
	if launchType != "" && hasStrategy && len(strategy) > 0 {
		return "", nil, ecsInvalid("Specify either launchType or capacityProviderStrategy, not both.")
	}
	if launchType == "" && len(strategy) == 0 {
		strategy, _ = cluster.Document["defaultCapacityProviderStrategy"].([]any)
		if len(strategy) == 0 {
			launchType = "EC2"
		}
	}
	switch launchType {
	case "FARGATE":
		return launchType, nil, nil
	case "EC2", "EXTERNAL":
		return "", nil, ecsInvalid("No Container Instances were found in your cluster.")
	case "MANAGED_INSTANCES":
		return "", nil, ecsInvalid("Amazon ECS Managed Instances require capacityProviderStrategy; the simulator has no Managed Instances capacity provider.")
	}
	if len(strategy) > 20 {
		return "", nil, ecsInvalid("A capacity provider strategy can contain at most 20 capacity providers.")
	}
	associated := map[string]bool{}
	providers, _ := cluster.Document["capacityProviders"].([]any)
	for _, p := range providers {
		name, _ := p.(string)
		associated[name] = true
	}
	bases, weighted, seen := 0, 0, map[string]bool{}
	for _, item := range strategy {
		entry, _ := item.(map[string]any)
		name, _ := entry["capacityProvider"].(string)
		if name != "FARGATE" && name != "FARGATE_SPOT" || !associated[name] {
			return "", nil, ecsInvalid("The capacity provider " + name + " is not associated with the cluster.")
		}
		if seen[name] {
			return "", nil, ecsInvalid("A capacity provider can appear only once in a strategy.")
		}
		seen[name] = true
		if ecsInt(entry, "base") > 0 {
			bases++
		}
		if ecsInt(entry, "weight") > 0 {
			weighted++
		}
	}
	if bases > 1 {
		return "", nil, ecsInvalid("Only one capacity provider in a capacity provider strategy can have a base defined.")
	}
	if len(strategy) > 1 && weighted == 0 {
		return "", nil, ecsInvalid("At least one capacity provider in the strategy must have a weight greater than zero.")
	}
	return "", strategy, nil
}

// ecsProviders assigns each of count tasks a provider: the base first, then
// by weight (the provider with the lowest assigned/weight ratio next).
func ecsProviders(strategy []any, count int) []string {
	type slot struct {
		name         string
		base, weight int64
		assigned     int64
	}
	slots := []*slot{}
	for _, item := range strategy {
		entry, _ := item.(map[string]any)
		name, _ := entry["capacityProvider"].(string)
		slots = append(slots, &slot{name: name, base: ecsInt(entry, "base"), weight: ecsInt(entry, "weight")})
	}
	out := []string{}
	for _, s := range slots {
		for s.assigned < s.base && len(out) < count {
			s.assigned++
			out = append(out, s.name)
		}
	}
	for len(out) < count {
		var best *slot
		for _, s := range slots {
			if s.weight == 0 && len(slots) > 1 {
				continue
			}
			if best == nil || s.assigned*max(best.weight, 1) < best.assigned*max(s.weight, 1) {
				best = s
			}
		}
		best.assigned++
		out = append(out, best.name)
	}
	return out
}

// ecsPlatform accepts LATEST and 1.4.0, the Linux Fargate platform versions
// the simulator names; others answer PlatformUnknownException.
func ecsPlatform(input map[string]any) (string, error) {
	version, ok := input["platformVersion"].(string)
	if !ok {
		return "LATEST", nil
	}
	if version != "LATEST" && version != "1.4.0" {
		return "", ecsNotFound("PlatformUnknownException", "The specified platform version does not exist.")
	}
	return version, nil
}

// ecsNetwork requires the awsvpc configuration that Fargate needs. Subnets
// and security groups are stored but not resolved.
func ecsNetwork(input map[string]any) (map[string]any, error) {
	network, _ := input["networkConfiguration"].(map[string]any)
	vpc, _ := network["awsvpcConfiguration"].(map[string]any)
	if vpc == nil {
		return nil, ecsInvalid("Network Configuration must be provided when networkMode 'awsvpc' is specified.")
	}
	subnets, _ := vpc["subnets"].([]any)
	if len(subnets) == 0 || len(subnets) > 16 {
		return nil, ecsInvalid("awsvpcConfiguration requires 1 to 16 subnets.")
	}
	if groups, _ := vpc["securityGroups"].([]any); len(groups) > 5 {
		return nil, ecsInvalid("awsvpcConfiguration accepts at most 5 security groups.")
	}
	return network, nil
}

func ecsEmpty(input map[string]any, members ...string) error {
	for _, name := range members {
		value, ok := input[name]
		if !ok {
			continue
		}
		if list, isList := value.([]any); isList && len(list) == 0 {
			continue
		}
		return ecsInvalid(fmt.Sprintf("%s is not supported by the simulator: it has no load balancer, service registry, placement engine, Amazon EBS or VPC Lattice integration.", name))
	}
	return nil
}

func ecsRefuse(input map[string]any, members ...string) error {
	for _, name := range members {
		if _, ok := input[name]; ok {
			return ecsInvalid(name + " is not supported by the simulator.")
		}
	}
	return nil
}

func ecsFalseOnly(input map[string]any, members ...string) error {
	for _, name := range members {
		if input[name] == true {
			return ecsInvalid(name + " cannot be true: the simulator has no ECS Exec or ECS managed tags.")
		}
	}
	return nil
}
