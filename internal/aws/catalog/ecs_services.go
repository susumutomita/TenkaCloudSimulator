package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ecsPageSize validates maxResults (1 to 100, as ListTasks and ListServices
// document) and returns the documented default when it is absent.
func ecsPageSize(input map[string]any, fallback int) (int, error) {
	value, ok := input["maxResults"].(int64)
	if !ok {
		return fallback, nil
	}
	if value < 1 || value > 100 {
		return 0, ecsInvalid("maxResults must be between 1 and 100.")
	}
	return int(value), nil
}

// ecsCursor returns the sequence a nextToken continues after. A token is
// bound to the operation, Region and every filter of the request.
func ecsCursor(q *request, scope string) (int64, error) {
	token, ok := q.input["nextToken"].(string)
	if !ok {
		return 0, nil
	}
	after, valid := pageAfter(token, q.op.Name, q.region, scope)
	if !valid {
		return 0, ecsInvalid("The nextToken is not valid for this request.")
	}
	return after, nil
}

func ecsTimeText(ms int64) string { return ecsTime(ms).Format(time.RFC3339Nano) }

// ecsServiceARN resolves the service member (a name, or a service ARN of
// this Region, account and cluster).
func (q *request) ecsServiceARN(cluster, ident string) (string, bool) {
	if ecsServiceName.MatchString(ident) {
		return q.ecsARN("service", cluster+"/"+ident), true
	}
	rest, ok := strings.CutPrefix(ident, q.ecsARN("service", cluster+"/"))
	return ident, ok && ecsServiceName.MatchString(rest)
}

func (q *request) ecsVisibleService(db querier, arn string, now int64) (row, bool, error) {
	r, err := findARN(db, "ecs", arn)
	if errors.Is(err, sql.ErrNoRows) {
		return row{}, false, nil
	}
	if err != nil {
		return row{}, false, err
	}
	return r, r.Kind == "service" && r.Region == q.region && ecsServiceVisible(r.Document, now), nil
}

// ecsDeploymentConfiguration keeps the rolling-update members and applies the
// documented REPLICA defaults (maximumPercent 200, minimumHealthyPercent 100).
func ecsDeploymentConfiguration(input map[string]any, previous map[string]any) (map[string]any, error) {
	out := map[string]any{"maximumPercent": int64(200), "minimumHealthyPercent": int64(100)}
	for key, value := range previous {
		out[key] = value
	}
	given, ok := input["deploymentConfiguration"].(map[string]any)
	if !ok {
		return out, nil
	}
	for key, value := range given {
		switch key {
		case "maximumPercent", "minimumHealthyPercent":
			if n, _ := value.(int64); n < 0 {
				return nil, ecsInvalid(key + " must not be negative.")
			}
		case "deploymentCircuitBreaker":
		case "strategy":
			if value != "ROLLING" {
				return nil, ecsInvalid("Only the ROLLING deployment strategy is supported by the simulator.")
			}
		default:
			return nil, ecsInvalid("deploymentConfiguration." + key + " is not supported by the simulator.")
		}
		out[key] = value
	}
	return out, nil
}

// ecsServiceChecks applies the members both CreateService and UpdateService
// refuse because the simulator cannot honour them.
func ecsServiceChecks(input map[string]any) error {
	if err := ecsNoControl(input); err != nil {
		return err
	}
	if err := ecsRefuse(input, "healthCheckGracePeriodSeconds", "serviceConnectConfiguration"); err != nil {
		return err
	}
	if err := ecsEmpty(input, "loadBalancers", "serviceRegistries", "placementConstraints", "placementStrategy", "volumeConfigurations", "vpcLatticeConfigurations"); err != nil {
		return err
	}
	if err := ecsFalseOnly(input, "enableExecuteCommand", "enableECSManagedTags"); err != nil {
		return err
	}
	if controller, ok := input["deploymentController"].(map[string]any); ok && controller["type"] != "ECS" {
		return ecsInvalid("Only the ECS deployment controller is supported by the simulator.")
	}
	if count, ok := input["desiredCount"].(int64); ok && count != 0 {
		return ecsInvalid("desiredCount must be 0: the simulator keeps no service tasks running.")
	}
	return nil
}

func ecsNewDeployment(doc map[string]any, now int64) (map[string]any, error) {
	id, err := ecsDeploymentID()
	if err != nil {
		return nil, err
	}
	d := map[string]any{"id": id, "status": "PRIMARY", "taskDefinition": doc["taskDefinition"], "desiredCount": int64(0),
		"pendingCount": int64(0), "runningCount": int64(0), "failedTasks": int64(0), "createdAt": ecsTimeText(now),
		"updatedAt": ecsTimeText(now), "platformVersion": doc["platformVersion"], "networkConfiguration": doc["networkConfiguration"],
		"rolloutState": "COMPLETED"}
	if lt, ok := doc["launchType"]; ok {
		d["launchType"] = lt
	}
	if s, ok := doc["capacityProviderStrategy"]; ok {
		d["capacityProviderStrategy"] = s
	}
	return d, nil
}

func (q *request) ecsServiceView(r row, tags bool) map[string]any {
	out := map[string]any{"runningCount": int64(0), "pendingCount": int64(0), "loadBalancers": []any{}, "serviceRegistries": []any{},
		"placementConstraints": []any{}, "placementStrategy": []any{}, "events": []any{}, "schedulingStrategy": "REPLICA",
		"deploymentController": map[string]any{"type": "ECS"}, "enableECSManagedTags": false, "enableExecuteCommand": false}
	for key, value := range r.Document {
		if !strings.HasPrefix(key, "_") {
			out[key] = value
		}
	}
	if tags {
		out["tags"] = q.renderTags("Tags", r.Tags)
	}
	return out
}

func ecsCreateService(q *request) (map[string]any, error) {
	if err := ecsServiceChecks(q.input); err != nil {
		return nil, err
	}
	if err := ecsRefuse(q.input, "role"); err != nil {
		return nil, err
	}
	name, _ := q.input["serviceName"].(string)
	if !ecsServiceName.MatchString(name) {
		return nil, ecsInvalid("Service names contain up to 255 letters, numbers, underscores and hyphens.")
	}
	token, err := ecsClientToken(q.input, 36)
	if err != nil {
		return nil, err
	}
	if q.input["schedulingStrategy"] == "DAEMON" {
		return nil, ecsInvalid("Tasks using the Fargate launch type don't support the DAEMON scheduling strategy.")
	}
	if _, ok := q.input["desiredCount"]; !ok {
		return nil, ecsInvalid("desiredCount is required for the REPLICA scheduling strategy.")
	}
	ident, ok := q.input["taskDefinition"].(string)
	if !ok {
		return nil, ecsInvalid("A task definition must be specified for the ECS deployment controller.")
	}
	deployment, err := ecsDeploymentConfiguration(q.input, nil)
	if err != nil {
		return nil, err
	}
	platform, err := ecsPlatform(q.input)
	if err != nil {
		return nil, err
	}
	tags, err := q.ecsTags()
	if err != nil {
		return nil, err
	}
	clusterName, err := q.ecsClusterName()
	if err != nil {
		return nil, err
	}
	arn := q.ecsARN("service", clusterName+"/"+name)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	if len(tags) > 0 {
		if err := q.authorizeAction("ecs:TagResource", arn); err != nil {
			return nil, err
		}
	}
	cluster, err := q.ecsCluster(q.e.store.db, clusterName)
	if err != nil {
		return nil, err
	}
	definition, err := q.ecsTaskDefinition(ident, "")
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
	now := q.now().UnixMilli()
	request := fingerprint(q.input, "clientToken")
	doc := map[string]any{"serviceArn": arn, "serviceName": name, "clusterArn": cluster.ARN, "status": "ACTIVE", "desiredCount": int64(0),
		"platformVersion": platform, "taskDefinition": definition.ARN, "deploymentConfiguration": deployment,
		"networkConfiguration": network, "createdAt": ecsTimeText(now), "_createdMS": now}
	if launchType != "" {
		doc["launchType"] = launchType
	} else {
		doc["capacityProviderStrategy"] = strategy
	}
	if value, ok := q.input["propagateTags"]; ok {
		doc["propagateTags"] = value
	} else {
		doc["propagateTags"] = "NONE"
	}
	if value, ok := q.input["availabilityZoneRebalancing"]; ok {
		doc["availabilityZoneRebalancing"] = value
	}
	if token != "" {
		doc["_token"], doc["_fingerprint"] = token, request
	}
	first, err := ecsNewDeployment(doc, now)
	if err != nil {
		return nil, err
	}
	doc["deployments"] = []any{first}
	r := row{Service: "ecs", Region: q.region, Kind: "service", Parent: clusterName, ID: name, Name: name, ARN: arn, Document: doc, Tags: tags}
	err = q.commit(func(tx *sql.Tx) error {
		if err := q.ecsSameCluster(tx, cluster); err != nil {
			return err
		}
		existing, err := findARN(tx, "ecs", arn)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			if existing.Document["status"] == "ACTIVE" {
				if token != "" && existing.Document["_token"] == token && existing.Document["_fingerprint"] == request {
					r = existing
					return nil
				}
				return ecsInvalid("A service named " + name + " is already ACTIVE in the cluster.")
			}
			// An INACTIVE service of the same name is replaced.
			if err := deleteRow(tx, existing); err != nil {
				return err
			}
		}
		services, err := list(tx, "ecs", q.region, "service", clusterName)
		if err != nil {
			return err
		}
		active := 0
		for _, s := range services {
			if s.Document["status"] == "ACTIVE" {
				active++
			} else if !ecsServiceVisible(s.Document, now) {
				if err := deleteRow(tx, s); err != nil {
					return err
				}
			}
		}
		if active >= ecsServicesPerCluster {
			return ecsInvalid(fmt.Sprintf("A cluster can have at most %d services.", ecsServicesPerCluster))
		}
		if r.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		return insertRow(tx, r)
	})
	if err != nil {
		return nil, err
	}
	return q.ecsProject(q.official.Output, map[string]any{"service": q.ecsServiceView(r, false)}), nil
}

// ecsServiceTarget authorizes the named service, then reads its cluster and
// the retained service row.
func (q *request) ecsServiceTarget() (cluster row, service row, err error) {
	clusterName, err := q.ecsClusterName()
	if err != nil {
		return row{}, row{}, err
	}
	ident, _ := q.input["service"].(string)
	arn, valid := q.ecsServiceARN(clusterName, ident)
	if err := q.authorize(arn); err != nil {
		return row{}, row{}, err
	}
	if cluster, err = q.ecsCluster(q.e.store.db, clusterName); err != nil {
		return row{}, row{}, err
	}
	missing := ecsNotFound("ServiceNotFoundException", "The referenced service was not found.")
	if !valid {
		return row{}, row{}, missing
	}
	service, found, err := q.ecsVisibleService(q.e.store.db, arn, q.now().UnixMilli())
	if err != nil {
		return row{}, row{}, err
	}
	if !found {
		return row{}, row{}, missing
	}
	return cluster, service, nil
}

func ecsUpdateService(q *request) (map[string]any, error) {
	if err := ecsServiceChecks(q.input); err != nil {
		return nil, err
	}
	cluster, r, err := q.ecsServiceTarget()
	if err != nil {
		return nil, err
	}
	if r.Document["status"] != "ACTIVE" {
		return nil, &fault{kind: "validation", code: "ServiceNotActiveException", message: "The service is not ACTIVE."}
	}
	doc := r.Document
	now := q.now().UnixMilli()
	redeploy := q.input["forceNewDeployment"] == true
	if ident, ok := q.input["taskDefinition"].(string); ok {
		definition, err := q.ecsTaskDefinition(ident, "")
		if err != nil {
			return nil, err
		}
		doc["taskDefinition"] = definition.ARN
		redeploy = true
	}
	if _, ok := q.input["platformVersion"]; ok {
		if doc["platformVersion"], err = ecsPlatform(q.input); err != nil {
			return nil, err
		}
		redeploy = true
	}
	if _, ok := q.input["networkConfiguration"]; ok {
		if doc["networkConfiguration"], err = ecsNetwork(q.input); err != nil {
			return nil, err
		}
		redeploy = true
	}
	if strategy, ok := q.input["capacityProviderStrategy"].([]any); ok {
		// The documented transitions do not include a Fargate launch type to a
		// Fargate capacity provider; an empty list (back to a launch type)
		// would leave the launch type unspecified.
		if _, launch := doc["launchType"]; launch || len(strategy) == 0 {
			return nil, ecsInvalid("The simulator changes a capacity provider strategy only to another non-empty Fargate capacity provider strategy.")
		}
		if _, strategy, err = ecsPlacement(map[string]any{"capacityProviderStrategy": strategy}, cluster); err != nil {
			return nil, err
		}
		doc["capacityProviderStrategy"] = strategy
	}
	previous, _ := doc["deploymentConfiguration"].(map[string]any)
	if doc["deploymentConfiguration"], err = ecsDeploymentConfiguration(q.input, previous); err != nil {
		return nil, err
	}
	for _, key := range []string{"propagateTags", "availabilityZoneRebalancing"} {
		if value, ok := q.input[key]; ok {
			doc[key] = value
		}
	}
	if redeploy {
		next, err := ecsNewDeployment(doc, now)
		if err != nil {
			return nil, err
		}
		doc["deployments"] = []any{next}
	} else if list, _ := doc["deployments"].([]any); len(list) == 1 {
		if d, ok := list[0].(map[string]any); ok {
			d["updatedAt"] = ecsTimeText(now)
			if s, ok := doc["capacityProviderStrategy"]; ok {
				d["capacityProviderStrategy"] = s
			}
		}
	}
	// DeleteCluster refuses while this service is ACTIVE and updateRow is
	// generation-checked, so the service row alone guards the write.
	if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, r) }); err != nil {
		return nil, err
	}
	return q.ecsProject(q.official.Output, map[string]any{"service": q.ecsServiceView(r, false)}), nil
}

// ecsDeleteService deletes a service. Its desired count is always 0 and it
// never has tasks, so it becomes INACTIVE at once (DeleteService documents
// DRAINING only while tasks still need cleanup); force changes nothing.
func ecsDeleteService(q *request) (map[string]any, error) {
	_, r, err := q.ecsServiceTarget()
	if err != nil {
		return nil, err
	}
	if r.Document["status"] != "ACTIVE" {
		return nil, ecsNotFound("ServiceNotFoundException", "The referenced service was not found.")
	}
	now := q.now().UnixMilli()
	r.Document["status"] = "INACTIVE"
	r.Document["_inactiveMS"] = now
	// DeleteCluster refuses while this service is ACTIVE and updateRow is
	// generation-checked, so the service row alone guards the write.
	if err := q.commit(func(tx *sql.Tx) error { return updateRow(tx, r) }); err != nil {
		return nil, err
	}
	return q.ecsProject(q.official.Output, map[string]any{"service": q.ecsServiceView(r, false)}), nil
}

func ecsDescribeServices(q *request) (map[string]any, error) {
	clusterName, err := q.ecsClusterName()
	if err != nil {
		return nil, err
	}
	idents, _ := q.input["services"].([]any)
	if len(idents) == 0 || len(idents) > 10 {
		return nil, ecsInvalid("services must name 1 to 10 services.")
	}
	arns := make([]string, len(idents))
	valid := make([]bool, len(idents))
	for i, item := range idents {
		ident, _ := item.(string)
		arns[i], valid[i] = q.ecsServiceARN(clusterName, ident)
		if err := q.authorize(arns[i]); err != nil {
			return nil, err
		}
	}
	if _, err := q.ecsCluster(q.e.store.db, clusterName); err != nil {
		return nil, err
	}
	now := q.now().UnixMilli()
	tags := ecsIncludeTags(q.input)
	services, failures, seen := []any{}, []any{}, map[string]bool{}
	for i, arn := range arns {
		if seen[arn] {
			continue
		}
		seen[arn] = true
		r, found := row{}, false
		if valid[i] {
			if r, found, err = q.ecsVisibleService(q.e.store.db, arn, now); err != nil {
				return nil, err
			}
		}
		if !found {
			failures = append(failures, map[string]any{"arn": arn, "reason": "MISSING"})
			continue
		}
		services = append(services, q.ecsServiceView(r, tags))
	}
	return q.ecsProject(q.official.Output, map[string]any{"services": services, "failures": failures}), nil
}

func ecsListServices(q *request) (map[string]any, error) {
	clusterName, err := q.ecsClusterName()
	if err != nil {
		return nil, err
	}
	limit, err := ecsPageSize(q.input, 10)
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
	rows, err := list(q.e.store.db, "ecs", q.region, "service", clusterName)
	if err != nil {
		return nil, err
	}
	launchType, _ := q.input["launchType"].(string)
	scheduling, _ := q.input["schedulingStrategy"].(string)
	management, _ := q.input["resourceManagementType"].(string)
	arns, next, last := []any{}, "", int64(0)
	for _, r := range rows {
		switch {
		case r.Seq <= after || r.Document["status"] != "ACTIVE":
			continue
		case launchType != "" && r.Document["launchType"] != launchType:
			continue
		case scheduling != "" && scheduling != "REPLICA":
			continue
		case management == "ECS":
			// Every simulator service is customer managed.
			continue
		}
		if len(arns) == limit {
			next = pageToken(q.op.Name, q.region, scope, last)
			break
		}
		arns = append(arns, r.ARN)
		last = r.Seq
	}
	out := map[string]any{"serviceArns": arns}
	if next != "" {
		out["nextToken"] = next
	}
	return q.ecsProject(q.official.Output, out), nil
}

// ecsClustersCounted serves the operations that answer with stored clusters and
// adds the counts of their ACTIVE services and of their tasks.
func ecsClustersCounted(q *request) (map[string]any, error) {
	out, err := q.executeKind()
	if err != nil {
		return nil, err
	}
	for _, item := range append(refItems(out, "clusters[]"), refItems(out, "cluster")...) {
		c, _ := item.(map[string]any)
		var services, running, pending int64
		if err := q.e.store.db.QueryRow(`SELECT
 count(*) FILTER (WHERE kind='service' AND json_extract(document,'$.status')='ACTIVE'),
 count(*) FILTER (WHERE kind='task' AND json_extract(document,'$._status')='RUNNING'),
 count(*) FILTER (WHERE kind='task' AND json_extract(document,'$._status')='PENDING')
FROM aws_catalog_resources WHERE service='ecs' AND region=? AND kind IN ('service','task') AND parent=?`, q.region, dataText(c["clusterName"])).Scan(&services, &running, &pending); err != nil {
			return nil, err
		}
		c["activeServicesCount"], c["runningTasksCount"], c["pendingTasksCount"] = services, running, pending
	}
	return out, nil
}

// ecsClusterInUse refuses deleting a cluster with an ACTIVE service or a task
// that has not stopped at the engine clock, then removes the cluster's
// INACTIVE services and stopped tasks with it.
func ecsClusterInUse(q *request, db querier, cluster row) error {
	tx, ok := db.(*sql.Tx)
	if !ok {
		return errors.New("ecs cluster deletion requires its write transaction")
	}
	now := q.now().UnixMilli()
	services, err := list(tx, "ecs", cluster.Region, "service", cluster.Name)
	if err != nil {
		return err
	}
	for _, s := range services {
		if s.Document["status"] == "ACTIVE" {
			return &fault{kind: "dependents", code: "ClusterContainsServicesException", message: "The cluster contains one or more active services; delete them first."}
		}
	}
	tasks, err := list(tx, "ecs", cluster.Region, "task", cluster.Name)
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if stopped, _, _ := ecsTaskStop(t.Document, now); !stopped {
			return &fault{kind: "dependents", code: "ClusterContainsTasksException", message: "The cluster contains tasks that have not stopped."}
		}
	}
	_, err = tx.Exec("DELETE FROM aws_catalog_resources WHERE service='ecs' AND region=? AND parent=? AND kind IN ('service','task')", cluster.Region, cluster.Name)
	return err
}
