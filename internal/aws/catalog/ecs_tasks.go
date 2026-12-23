package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ecsRunTask records count tasks of an ACTIVE Fargate task definition. The
// worker in ecs_worker.go runs a task whose program the simulator can run. Any
// other task is PROVISIONING for ecsStartWindowMS and then STOPPED with
// stopCode TaskFailedToStart and the reason.
func ecsRunTask(q *request) (map[string]any, error) {
	if err := ecsNoControl(q.input); err != nil {
		return nil, err
	}
	count := int64(1)
	if c, ok := q.input["count"].(int64); ok {
		if c < 1 || c > ecsRunCountMax {
			return nil, ecsInvalid(fmt.Sprintf("count must be between 1 and %d.", ecsRunCountMax))
		}
		count = c
	}
	token, err := ecsClientToken(q.input, 64)
	if err != nil {
		return nil, err
	}
	if err := ecsRefuse(q.input, "referenceId"); err != nil {
		return nil, err
	}
	if err := ecsEmpty(q.input, "placementConstraints", "placementStrategy", "volumeConfigurations"); err != nil {
		return nil, err
	}
	if err := ecsFalseOnly(q.input, "enableExecuteCommand", "enableECSManagedTags"); err != nil {
		return nil, err
	}
	propagate, _ := q.input["propagateTags"].(string)
	if propagate == "SERVICE" {
		return nil, ecsInvalid("propagateTags SERVICE is not valid when running a task.")
	}
	startedBy, hasStartedBy := q.input["startedBy"].(string)
	if hasStartedBy && !ecsStartedBy.MatchString(startedBy) {
		return nil, ecsInvalid("startedBy allows up to 128 letters, numbers, hyphens, forward slashes and underscores.")
	}
	platform, err := ecsPlatform(q.input)
	if err != nil {
		return nil, err
	}
	tags, err := q.ecsTags()
	if err != nil {
		return nil, err
	}
	overrides, _ := q.input["overrides"].(map[string]any)
	if overrides != nil {
		encoded, _ := json.Marshal(overrides)
		if len(encoded) > ecsOverridesMax {
			return nil, ecsInvalid("Task overrides are limited to 8192 characters.")
		}
		if list, _ := overrides["inferenceAcceleratorOverrides"].([]any); len(list) > 0 {
			return nil, ecsInvalid("Amazon Elastic Inference is no longer available.")
		}
	}
	clusterName, err := q.ecsClusterName()
	if err != nil {
		return nil, err
	}
	ident, _ := q.input["taskDefinition"].(string)
	definition, err := q.ecsTaskDefinition(ident, "ecs:RunTask")
	if err != nil {
		return nil, err
	}
	if overrides != nil {
		if err := ecsRegistrationPermissions(q.e.cfg.Account, row{Document: overrides}, q.authorizeAction); err != nil {
			return nil, err
		}
	}
	ids := make([]string, count)
	for i := range ids {
		if ids[i], err = ecsRandomHex(16); err != nil {
			return nil, err
		}
		if len(tags) > 0 {
			if err := q.authorizeAction("ecs:TagResource", q.ecsARN("task", clusterName+"/"+ids[i])); err != nil {
				return nil, err
			}
		}
	}
	cluster, err := q.ecsCluster(q.e.store.db, clusterName)
	if err != nil {
		return nil, err
	}
	launchType, strategy, err := ecsPlacement(q.input, cluster)
	if err != nil {
		return nil, err
	}
	network, err := ecsNetwork(q.input)
	if err != nil {
		return nil, err
	}
	_ = network // Stored nowhere: no network interface is created.
	names := map[string]string{}
	definitions, _ := definition.Document["containerDefinitions"].([]any)
	for _, item := range definitions {
		c, _ := item.(map[string]any)
		name, _ := c["name"].(string)
		image, _ := c["image"].(string)
		names[name] = image
	}
	if overrides != nil {
		list, _ := overrides["containerOverrides"].([]any)
		for _, item := range list {
			c, _ := item.(map[string]any)
			name, _ := c["name"].(string)
			if _, ok := names[name]; !ok {
				return nil, ecsInvalid("Override for container named " + name + " is not a container in the TaskDefinition.")
			}
			if files, _ := c["environmentFiles"].([]any); len(files) > 0 {
				return nil, ecsInvalid("environmentFiles are not supported: the simulator reads no Amazon S3 object for a task.")
			}
		}
	}
	allTags := map[string]string{}
	if propagate == "TASK_DEFINITION" {
		for k, v := range definition.Tags {
			allTags[k] = v
		}
	}
	for k, v := range tags {
		allTags[k] = v
	}
	if len(allTags) > maxTagsPerResource {
		return nil, ecsInvalid("A task can have at most 50 tags.")
	}
	providers := []string{}
	if strategy != nil {
		providers = ecsProviders(strategy, int(count))
	}
	now := q.now().UnixMilli()
	request := fingerprint(q.input, "clientToken")
	rows := make([]row, count)
	for i, id := range ids {
		arn := q.ecsARN("task", clusterName+"/"+id)
		containers := []any{}
		for _, item := range definitions {
			c, _ := item.(map[string]any)
			suffix, err := ecsRandomHex(16)
			if err != nil {
				return nil, err
			}
			uuid := suffix[:8] + "-" + suffix[8:12] + "-" + suffix[12:16] + "-" + suffix[16:20] + "-" + suffix[20:]
			containers = append(containers, map[string]any{"containerArn": q.ecsARN("container", clusterName+"/"+id+"/"+uuid), "name": c["name"], "image": c["image"]})
		}
		doc := map[string]any{"taskArn": arn, "clusterArn": cluster.ARN, "taskDefinitionArn": definition.ARN,
			"group": "family:" + definition.Name, "platformVersion": platform, "cpu": definition.Document["cpu"], "memory": definition.Document["memory"],
			"containers": containers, "_family": definition.Name, "_createdMS": now}
		if group, ok := q.input["group"].(string); ok {
			doc["group"] = group
		}
		if launchType != "" {
			doc["launchType"] = launchType
		} else {
			doc["capacityProviderName"] = providers[i]
		}
		if overrides != nil {
			doc["overrides"] = overrides
			for _, key := range []string{"cpu", "memory"} {
				if value, ok := overrides[key].(string); ok {
					doc[key] = value
				}
			}
		}
		if hasStartedBy {
			doc["startedBy"] = startedBy
		}
		if token != "" {
			doc["_token"], doc["_fingerprint"] = token, request
		}
		tagCopy := map[string]string{}
		for k, v := range allTags {
			tagCopy[k] = v
		}
		rows[i] = row{Service: "ecs", Region: q.region, Kind: "task", Parent: clusterName, ID: id, Name: id, ARN: arn, Document: doc, Tags: tagCopy}
		if err := ecsAccept(q.e.cfg.Account, definition, rows[i], now); err != nil {
			return nil, err
		}
	}
	var replay []row
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.ecsSameCluster(tx, cluster); err != nil {
			return err
		}
		if token != "" {
			previous, err := q.ecsTokenTasks(tx, token, now)
			if err != nil {
				return err
			}
			if len(previous) > 0 {
				arns := []any{}
				for _, r := range previous {
					arns = append(arns, r.ARN)
				}
				if previous[0].Document["_fingerprint"] != request {
					return &fault{kind: "conflict", code: "ConflictException", message: "The provided clientToken is already in use with a different RunTask request.", fields: map[string]any{"resourceIds": arns}}
				}
				replay = previous
				return nil
			}
		}
		retained, err := q.ecsPurgeTasks(tx, clusterName, now)
		if err != nil {
			return err
		}
		if retained+len(rows) > ecsTasksPerCluster {
			return ecsInvalid(fmt.Sprintf("The simulator retains at most %d tasks per cluster.", ecsTasksPerCluster))
		}
		for i := range rows {
			if rows[i].Seq, err = nextSeq(tx); err != nil {
				return err
			}
			if err := insertRow(tx, rows[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if replay != nil {
		rows = replay
	}
	q.e.wakeECSTasks()
	tasks := []any{}
	for _, r := range rows {
		tasks = append(tasks, q.ecsTaskView(r, now, false))
	}
	return q.ecsProject(q.official.Output, map[string]any{"tasks": tasks, "failures": []any{}}), nil
}

// ecsTokenTasks lists the retained tasks a RunTask client token created. The
// token lives exactly as long as those tasks are retained.
func (q *request) ecsTokenTasks(db querier, token string, now int64) ([]row, error) {
	rows, err := db.Query("SELECT "+columns+` FROM aws_catalog_resources WHERE service='ecs' AND region=? AND kind='task'
AND json_extract(document,'$._token')=? ORDER BY seq`, q.region, token)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []row{}
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		if ecsTaskVisible(r.Document, now) {
			out = append(out, r)
		}
	}
	return out, rows.Err()
}

// ecsPurgeTasks deletes the cluster's tasks whose retention has ended and
// returns how many remain.
func (q *request) ecsPurgeTasks(tx *sql.Tx, cluster string, now int64) (int, error) {
	tasks, err := list(tx, "ecs", q.region, "task", cluster)
	if err != nil {
		return 0, err
	}
	kept := 0
	for _, r := range tasks {
		if ecsTaskVisible(r.Document, now) {
			kept++
			continue
		}
		if err := deleteRow(tx, r); err != nil {
			return 0, err
		}
	}
	return kept, nil
}

// ecsTaskARN resolves a task ID or a task ARN of this Region, account and
// cluster. ok is false for an identifier that names no task of the cluster.
func (q *request) ecsTaskARN(cluster, ident string) (string, bool) {
	if ecsTaskID.MatchString(ident) {
		return q.ecsARN("task", cluster+"/"+ident), true
	}
	rest, ok := strings.CutPrefix(ident, q.ecsARN("task", cluster+"/"))
	return ident, ok && ecsTaskID.MatchString(rest)
}

// ecsVisibleTask reads one retained task by ARN.
func (q *request) ecsVisibleTask(db querier, arn string, now int64) (row, bool, error) {
	r, err := findARN(db, "ecs", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	if err != nil {
		return row{}, false, err
	}
	return r, r.Kind == "task" && r.Region == q.region && ecsTaskVisible(r.Document, now), nil
}

func ecsStopTask(q *request) (map[string]any, error) {
	if err := ecsNoControl(q.input); err != nil {
		return nil, err
	}
	clusterName, err := q.ecsClusterName()
	if err != nil {
		return nil, err
	}
	ident, _ := q.input["task"].(string)
	arn, valid := q.ecsTaskARN(clusterName, ident)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if _, err := q.ecsCluster(q.e.store.db, clusterName); err != nil {
		return nil, err
	}
	missing := ecsInvalid("The referenced task was not found.")
	if !valid {
		return nil, missing
	}
	now := q.now().UnixMilli()
	var r row
	err = q.commit(func(tx *sql.Tx) error {
		// The worker changes tasks too, so the task is read where it is written.
		var found bool
		if r, found, err = q.ecsVisibleTask(tx, arn, now); err != nil {
			return err
		}
		if !found {
			return missing
		}
		if ecsDesiredStop(r.Document, now) {
			return nil
		}
		if reason, ok := q.input["reason"].(string); ok {
			if r.Document["_status"] != nil && utf8.RuneCountInString(reason) > ecsReasonMax {
				return ecsInvalid(fmt.Sprintf("The simulator keeps at most %d characters of a reason.", ecsReasonMax))
			}
			r.Document["_stopReason"] = reason
		}
		if r.Document["_status"] == "RUNNING" {
			// The task stops when its program has ended.
			r.Document["_stoppingMS"], r.Document["_changes"] = now, ecsInt(r.Document, "_changes")+1
		} else {
			ecsStop(r.Document, now, "UserInitiated")
		}
		// StopTask documents that the task's tags are deleted.
		r.Tags = map[string]string{}
		return updateRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	q.e.ecsGuest.stop(func(g *containerGuest) bool { return g.arn == arn })
	return q.ecsProject(q.official.Output, map[string]any{"task": q.ecsTaskView(r, now, false)}), nil
}

func ecsDescribeTasks(q *request) (map[string]any, error) {
	clusterName, err := q.ecsClusterName()
	if err != nil {
		return nil, err
	}
	idents, _ := q.input["tasks"].([]any)
	if len(idents) == 0 || len(idents) > 100 {
		return nil, ecsInvalid("tasks must name 1 to 100 task IDs or ARNs.")
	}
	arns := make([]string, len(idents))
	valid := make([]bool, len(idents))
	for i, item := range idents {
		ident, _ := item.(string)
		arns[i], valid[i] = q.ecsTaskARN(clusterName, ident)
		if err := q.authorize(arns[i]); err != nil {
			return nil, err
		}
	}
	if _, err := q.ecsCluster(q.e.store.db, clusterName); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	tags := ecsIncludeTags(q.input)
	tasks, failures, seen := []any{}, []any{}, map[string]bool{}
	for i, arn := range arns {
		if seen[arn] {
			continue
		}
		seen[arn] = true
		r, found := row{}, false
		if valid[i] {
			if r, found, err = q.ecsVisibleTask(q.e.store.db, arn, now); err != nil {
				return nil, err
			}
		}
		if !found {
			failures = append(failures, map[string]any{"arn": arn, "reason": "MISSING"})
			continue
		}
		tasks = append(tasks, q.ecsTaskView(r, now, tags))
	}
	return q.ecsProject(q.official.Output, map[string]any{"tasks": tasks, "failures": failures}), nil
}

func ecsListTasks(q *request) (map[string]any, error) {
	clusterName, err := q.ecsClusterName()
	if err != nil {
		return nil, err
	}
	if _, ok := q.input["startedBy"]; ok {
		for _, other := range []string{"family", "serviceName", "desiredStatus", "launchType", "containerInstance"} {
			if _, ok := q.input[other]; ok {
				return nil, ecsInvalid("When you specify startedBy as the filter, it must be the only filter that you use.")
			}
		}
	}
	limit, err := ecsPageSize(q.input, 100)
	if err != nil {
		return nil, err
	}
	scope := fingerprint(q.input, "nextToken", "maxResults")
	after, err := ecsCursor(q, scope)
	if err != nil {
		return nil, err
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if _, err := q.ecsCluster(q.e.store.db, clusterName); err != nil {
		return nil, err
	}
	if service, ok := q.input["serviceName"].(string); ok {
		r, err := findARN(q.e.store.db, "ecs", q.ecsARN("service", clusterName+"/"+service))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err != nil || r.Kind != "service" || !ecsServiceVisible(r.Document, q.now().UnixMilli()) {
			return nil, ecsNotFound("ServiceNotFoundException", "The referenced service was not found.")
		}
	}
	rows, err := list(q.e.store.db, "ecs", q.region, "task", clusterName)
	if err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	desired, _ := q.input["desiredStatus"].(string)
	if desired == "" {
		desired = "RUNNING"
	}
	_, byService := q.input["serviceName"]
	_, byInstance := q.input["containerInstance"]
	family, _ := q.input["family"].(string)
	startedBy, _ := q.input["startedBy"].(string)
	launchType, _ := q.input["launchType"].(string)
	arns, next, last := []any{}, "", int64(0)
	for _, r := range rows {
		if r.Seq <= after || !ecsTaskVisible(r.Document, now) {
			continue
		}
		stopped := ecsDesiredStop(r.Document, now)
		switch {
		case startedBy != "":
			if r.Document["startedBy"] != startedBy {
				continue
			}
		case byService || byInstance:
			// Services never start tasks and no container instance exists.
			continue
		case desired == "PENDING" || desired == "RUNNING" && stopped || desired == "STOPPED" && !stopped:
			continue
		case family != "" && r.Document["_family"] != family:
			continue
		case launchType != "" && r.Document["launchType"] != launchType:
			continue
		}
		if len(arns) == limit {
			next = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		arns = append(arns, r.ARN)
		last = r.Seq
	}
	out := map[string]any{"taskArns": arns}
	if next != "" {
		out["nextToken"] = next
	}
	return q.ecsProject(q.official.Output, out), nil
}
