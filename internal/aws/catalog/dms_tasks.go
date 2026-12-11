package catalog

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

// Replication tasks (on a replication instance) and DMS Serverless
// replication configurations share the full-load runner of dms_migrate.go.

// dmsSettingsMember accepts an omitted settings document or an empty JSON
// object: the local runner honours no task or replication setting.
func dmsSettingsMember(input map[string]any, member string) error {
	text, ok := input[member].(string)
	if !ok {
		return nil
	}
	if err := dmsText(member, text, true); err != nil {
		return err
	}
	object, err := dmsJSON(member, text)
	if err != nil {
		return err
	}
	if len(object) != 0 {
		return invalid("%s must be an empty JSON object: the local Database Migration Service applies no task settings.", member)
	}
	return nil
}

func dmsFullLoad(member string, input map[string]any) error {
	if t, ok := input[member].(string); ok && t != "full-load" {
		return invalid("%s %s is not supported: the local Database Migration Service runs full-load migrations only and captures no changes.", member, t)
	}
	return nil
}

// dmsEndpointPair loads two endpoints and checks their roles.
func (q *request) dmsEndpointPair(tx *sql.Tx, sourceARN, targetARN string) (dmsRow, dmsRow, error) {
	src, err := q.dmsLoad(tx, "aws_dms_endpoints", sourceARN)
	if errors.Is(err, dmsNotLoaded) {
		return src, src, dmsNotFound("Endpoint %s does not exist.", sourceARN)
	}
	if err != nil {
		return src, src, err
	}
	dst, err := q.dmsLoad(tx, "aws_dms_endpoints", targetARN)
	if errors.Is(err, dmsNotLoaded) {
		return src, dst, dmsNotFound("Endpoint %s does not exist.", targetARN)
	}
	if err != nil {
		return src, dst, err
	}
	if src.Doc["EndpointType"] != "source" {
		return src, dst, invalid("SourceEndpointArn must name a source endpoint.")
	}
	if dst.Doc["EndpointType"] != "target" {
		return src, dst, invalid("TargetEndpointArn must name a target endpoint.")
	}
	return src, dst, nil
}

func (q *request) dmsEndpointDoc(tx *sql.Tx, seq int64) (map[string]any, error) {
	var doc string
	if err := tx.QueryRowContext(q.ctx, "SELECT doc FROM aws_dms_endpoints WHERE seq=?", seq).Scan(&doc); err != nil {
		return nil, err
	}
	var r dmsRow
	if err := dmsFill(&r, doc, "", ""); err != nil {
		return nil, err
	}
	return r.Doc, nil
}

// ---- Replication tasks ----

func dmsCreateTask(q *request) (map[string]any, error) {
	in := q.input
	if err := dmsRefuse(in, "Tags", "CdcStartTime", "CdcStartPosition", "CdcStopPosition", "TaskData"); err != nil {
		return nil, err
	}
	ident, _ := in["ReplicationTaskIdentifier"].(string)
	if err := dmsIdentifier("ReplicationTaskIdentifier", ident, 255); err != nil {
		return nil, err
	}
	if err := dmsFullLoad("MigrationType", in); err != nil {
		return nil, err
	}
	mappings, _ := in["TableMappings"].(string)
	if _, err := dmsParseMappings(mappings); err != nil {
		return nil, err
	}
	if err := dmsSettingsMember(in, "ReplicationTaskSettings"); err != nil {
		return nil, err
	}
	sourceARN, _ := in["SourceEndpointArn"].(string)
	targetARN, _ := in["TargetEndpointArn"].(string)
	instanceARN, _ := in["ReplicationInstanceArn"].(string)
	id, err := dmsResourceID(in)
	if err != nil {
		return nil, err
	}
	arn := q.dmsARN("task", id)
	// The service authorization reference lists the Endpoint and
	// ReplicationInstance resources for CreateReplicationTask.
	for _, resource := range []string{instanceARN, sourceARN, targetARN} {
		if err := q.authorize(resource); err != nil {
			return nil, err
		}
	}
	doc := map[string]any{"ReplicationTaskIdentifier": ident, "SourceEndpointArn": sourceARN, "TargetEndpointArn": targetARN,
		"ReplicationInstanceArn": instanceARN, "MigrationType": "full-load", "TableMappings": mappings, "Status": "ready",
		"ReplicationTaskCreationDate": dmsTime(q.now()), "ReplicationTaskArn": arn}
	if s, ok := in["ReplicationTaskSettings"].(string); ok {
		doc["ReplicationTaskSettings"] = s
	}
	err = q.commit(func(tx *sql.Tx) error {
		instance, err := q.dmsLoad(tx, "aws_dms_instances", instanceARN)
		if errors.Is(err, dmsNotLoaded) {
			return dmsNotFound("Replication instance %s does not exist.", instanceARN)
		}
		if err != nil {
			return err
		}
		src, dst, err := q.dmsEndpointPair(tx, sourceARN, targetARN)
		if err != nil {
			return err
		}
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_tasks WHERE region=? AND (ident=? OR arn=?)", q.region, ident, arn); err != nil || n > 0 {
			if err == nil {
				err = dmsExists("Replication task %s already exists.", ident)
			}
			return err
		}
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_tasks WHERE region=?", q.region); err != nil || n >= dmsMaxTasks {
			if err == nil {
				err = dmsQuota("At most %d replication tasks can exist in a Region.", dmsMaxTasks)
			}
			return err
		}
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_tasks WHERE instance=?", instance.Seq); err != nil || n >= dmsMaxTasksPerInstance {
			if err == nil {
				err = dmsQuota("At most %d replication tasks can use one replication instance.", dmsMaxTasksPerInstance)
			}
			return err
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_dms_tasks(region,ident,arn,instance,source,target,doc) VALUES(?,?,?,?,?,?,?)",
			q.region, ident, arn, instance.Seq, src.Seq, dst.Seq, dmsEncode(doc))
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dmsOutput(map[string]any{"ReplicationTask": doc})
}

func dmsTaskView(r dmsRow, withoutSettings bool) map[string]any {
	if withoutSettings {
		delete(r.Doc, "ReplicationTaskSettings")
	}
	return r.Doc
}

func dmsDescribeTasks(q *request) (map[string]any, error) {
	filters, err := dmsFilters(q.input, "replication-task-arn", "replication-task-id", "migration-type", "endpoint-arn", "replication-instance-arn")
	if err != nil {
		return nil, err
	}
	without, _ := q.input["WithoutSettings"].(bool)
	return q.dmsList("aws_dms_tasks", "ReplicationTasks", "tasks", 20, 100, 100, func(r dmsRow) bool {
		src, _ := r.Doc["SourceEndpointArn"].(string)
		dst, _ := r.Doc["TargetEndpointArn"].(string)
		instance, _ := r.Doc["ReplicationInstanceArn"].(string)
		return dmsMatch(filters, "replication-task-arn", r.ARN) && dmsMatch(filters, "replication-task-id", r.Ident) &&
			dmsMatch(filters, "migration-type", "full-load") && (dmsMatch(filters, "endpoint-arn", src) || dmsMatch(filters, "endpoint-arn", dst)) &&
			dmsMatch(filters, "replication-instance-arn", instance)
	}, func(r dmsRow) map[string]any { return dmsTaskView(r, without) })
}

// dmsTaskChange authorizes the task ARN and runs change on the stored task.
func (q *request) dmsTaskChange(change func(tx *sql.Tx, r *dmsRow) error) (map[string]any, error) {
	arn, _ := q.input["ReplicationTaskArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var doc map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.dmsLoad(tx, "aws_dms_tasks", arn)
		if errors.Is(err, dmsNotLoaded) {
			return dmsNotFound("Replication task %s does not exist.", arn)
		}
		if err != nil {
			return err
		}
		if err := change(tx, &r); err != nil {
			return err
		}
		doc = r.Doc
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dmsOutput(map[string]any{"ReplicationTask": doc})
}

func dmsModifyTask(q *request) (map[string]any, error) {
	in := q.input
	if err := dmsRefuse(in, "CdcStartTime", "CdcStartPosition", "CdcStopPosition", "TaskData"); err != nil {
		return nil, err
	}
	ident, rename := in["ReplicationTaskIdentifier"].(string)
	if rename {
		if err := dmsIdentifier("ReplicationTaskIdentifier", ident, 255); err != nil {
			return nil, err
		}
	}
	if err := dmsFullLoad("MigrationType", in); err != nil {
		return nil, err
	}
	mappings, newMappings := in["TableMappings"].(string)
	if newMappings {
		if _, err := dmsParseMappings(mappings); err != nil {
			return nil, err
		}
	}
	if err := dmsSettingsMember(in, "ReplicationTaskSettings"); err != nil {
		return nil, err
	}
	return q.dmsTaskChange(func(tx *sql.Tx, r *dmsRow) error {
		if rename && ident != r.Ident {
			if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_tasks WHERE region=? AND ident=?", q.region, ident); err != nil || n > 0 {
				if err == nil {
					err = dmsExists("Replication task %s already exists.", ident)
				}
				return err
			}
			r.Ident = ident
			r.Doc["ReplicationTaskIdentifier"] = ident
		}
		if newMappings {
			r.Doc["TableMappings"] = mappings
		}
		if s, ok := in["ReplicationTaskSettings"].(string); ok {
			r.Doc["ReplicationTaskSettings"] = s
		}
		_, err := tx.ExecContext(q.ctx, "UPDATE aws_dms_tasks SET ident=?, doc=? WHERE seq=?", r.Ident, dmsEncode(r.Doc), r.Seq)
		return err
	})
}

func dmsDeleteTask(q *request) (map[string]any, error) {
	return q.dmsTaskChange(func(tx *sql.Tx, r *dmsRow) error {
		if _, err := tx.ExecContext(q.ctx, "DELETE FROM aws_dms_tasks WHERE seq=?", r.Seq); err != nil {
			return err
		}
		r.Doc["Status"] = "deleting"
		return nil
	})
}

func dmsStartTask(q *request) (map[string]any, error) {
	if err := dmsRefuse(q.input, "CdcStartTime", "CdcStartPosition", "CdcStopPosition"); err != nil {
		return nil, err
	}
	kind, _ := q.input["StartReplicationTaskType"].(string)
	return q.dmsTaskChange(func(tx *sql.Tx, r *dmsRow) error {
		stats, ran := r.Doc["ReplicationTaskStats"].(map[string]any)
		if kind == "start-replication" && ran {
			return dmsState("Start Type : START_REPLICATION, valid only for tasks running for the first time.")
		}
		if kind != "start-replication" && !ran {
			// StartReplicationTaskType: start-replication is the only valid action
			// for the first run; resume-processing needs a previously executed task.
			return dmsState("Start Type : %s is not valid for the first run of a task; use start-replication.", kind)
		}
		src, err := q.dmsEndpointDoc(tx, r.Source)
		if err != nil {
			return err
		}
		dst, err := q.dmsEndpointDoc(tx, r.Dest)
		if err != nil {
			return err
		}
		now := q.now()
		mappings, _ := r.Doc["TableMappings"].(string)
		tables, failure, err := q.dmsRun(tx, dmsRunInput{Source: src, Target: dst, Mappings: mappings, Previous: r.Tables, Resume: kind == "resume-processing", Now: now})
		if err != nil {
			return err
		}
		at := dmsTime(now)
		next := dmsStats(tables)
		next["StartDate"], next["StopDate"], next["FullLoadStartDate"] = at, at, at
		next["FreshStartDate"] = at
		if fresh, ok := stats["FreshStartDate"]; ok && kind == "resume-processing" {
			next["FreshStartDate"] = fresh
		}
		r.Doc["ReplicationTaskStartDate"] = at
		delete(r.Doc, "LastFailureMessage")
		switch {
		case failure != "":
			r.Doc["Status"], r.Doc["StopReason"], r.Doc["LastFailureMessage"] = "failed", "Stop Reason FATAL_ERROR", failure
		default:
			r.Doc["Status"], r.Doc["StopReason"] = "stopped", "Stop Reason FULL_LOAD_ONLY_FINISHED"
			if next["TablesErrored"] == int64(0) {
				next["FullLoadFinishDate"] = at
			}
		}
		r.Doc["ReplicationTaskStats"] = next
		_, err = tx.ExecContext(q.ctx, "UPDATE aws_dms_tasks SET doc=?, tables=? WHERE seq=?", dmsEncode(r.Doc), dmsEncode(tables), r.Seq)
		return err
	})
}

func dmsStopTask(q *request) (map[string]any, error) {
	return q.dmsTaskChange(func(_ *sql.Tx, r *dmsRow) error {
		return dmsState("Replication task %s is not running: the local full load finishes inside StartReplicationTask.", r.Ident)
	})
}

func dmsDescribeTableStatistics(q *request) (map[string]any, error) {
	arn, _ := q.input["ReplicationTaskArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := q.dmsLoad(q.e.store.db, "aws_dms_tasks", arn)
	if errors.Is(err, dmsNotLoaded) {
		return nil, dmsNotFound("Replication task %s does not exist.", arn)
	}
	if err != nil {
		return nil, err
	}
	epoch, _ := r.Doc["ReplicationTaskStartDate"].(string)
	items, marker, err := q.dmsTableStatistics(r.Tables, 20, 500, epoch)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ReplicationTaskArn": arn, "TableStatistics": items}
	if marker != "" {
		out["Marker"] = marker
	}
	return q.dmsOutput(out)
}

// ---- DMS Serverless replication configurations ----

func dmsCompute(input map[string]any) (map[string]any, error) {
	compute, ok := input["ComputeConfig"].(map[string]any)
	if !ok {
		return nil, nil
	}
	if err := dmsRefuse(compute, "AvailabilityZone", "DnsNameServers", "KmsKeyId", "PreferredMaintenanceWindow", "ReplicationSubnetGroupId", "VpcSecurityGroupIds"); err != nil {
		return nil, err
	}
	for _, member := range []string{"MaxCapacityUnits", "MinCapacityUnits"} {
		// A stored configuration decodes its numbers as json.Number.
		if n, isNumber := compute[member].(json.Number); isNumber {
			value, err := n.Int64()
			if err != nil {
				return nil, invalid("ComputeConfig.%s must be an integer.", member)
			}
			compute[member] = value
		}
	}
	maxDCU, ok := compute["MaxCapacityUnits"].(int64)
	if !ok || !dmsDCUs[maxDCU] {
		return nil, invalid("ComputeConfig.MaxCapacityUnits is required and must be one of 1, 2, 4, 8, 16, 32, 64, 128, 192, 256 or 384.")
	}
	minDCU := int64(1)
	if n, ok := compute["MinCapacityUnits"].(int64); ok {
		if !dmsDCUs[n] || n > maxDCU {
			return nil, invalid("ComputeConfig.MinCapacityUnits must be a valid DCU value not above MaxCapacityUnits.")
		}
		minDCU = n
	}
	out := map[string]any{"MaxCapacityUnits": maxDCU, "MinCapacityUnits": minDCU, "MultiAZ": false}
	if multi, ok := compute["MultiAZ"].(bool); ok {
		out["MultiAZ"] = multi
	}
	return out, nil
}

func dmsConfigInput(in map[string]any, create bool) error {
	if err := dmsRefuse(in, "Tags", "SupplementalSettings"); err != nil {
		return err
	}
	if ident, ok := in["ReplicationConfigIdentifier"].(string); ok || create {
		if err := dmsIdentifier("ReplicationConfigIdentifier", ident, 255); err != nil {
			return err
		}
	}
	if err := dmsFullLoad("ReplicationType", in); err != nil {
		return err
	}
	if mappings, ok := in["TableMappings"].(string); ok {
		if _, err := dmsParseMappings(mappings); err != nil {
			return err
		}
	}
	return dmsSettingsMember(in, "ReplicationSettings")
}

func dmsCreateConfig(q *request) (map[string]any, error) {
	in := q.input
	if err := dmsConfigInput(in, true); err != nil {
		return nil, err
	}
	compute, err := dmsCompute(in)
	if err != nil {
		return nil, err
	}
	ident, _ := in["ReplicationConfigIdentifier"].(string)
	sourceARN, _ := in["SourceEndpointArn"].(string)
	targetARN, _ := in["TargetEndpointArn"].(string)
	id, err := dmsResourceID(in)
	if err != nil {
		return nil, err
	}
	arn := q.dmsARN("replication-config", id)
	// The service authorization reference lists only the Endpoint resource.
	for _, resource := range []string{sourceARN, targetARN} {
		if err := q.authorize(resource); err != nil {
			return nil, err
		}
	}
	now := dmsTime(q.now())
	doc := map[string]any{"ReplicationConfigIdentifier": ident, "ReplicationConfigArn": arn, "SourceEndpointArn": sourceARN, "TargetEndpointArn": targetARN,
		"ReplicationType": "full-load", "ComputeConfig": compute, "TableMappings": in["TableMappings"], "ReplicationConfigCreateTime": now, "ReplicationConfigUpdateTime": now}
	if s, ok := in["ReplicationSettings"].(string); ok {
		doc["ReplicationSettings"] = s
	}
	err = q.commit(func(tx *sql.Tx) error {
		src, dst, err := q.dmsEndpointPair(tx, sourceARN, targetARN)
		if err != nil {
			return err
		}
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_configs WHERE region=? AND (ident=? OR arn=?)", q.region, ident, arn); err != nil || n > 0 {
			if err == nil {
				err = dmsExists("Replication configuration %s already exists.", ident)
			}
			return err
		}
		if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_configs WHERE region=?", q.region); err != nil || n >= dmsMaxConfigs {
			if err == nil {
				err = dmsQuota("At most %d DMS Serverless replications can exist in a Region.", dmsMaxConfigs)
			}
			return err
		}
		_, err = tx.ExecContext(q.ctx, "INSERT INTO aws_dms_configs(region,ident,arn,source,target,doc,replication) VALUES(?,?,?,?,?,?,?)",
			q.region, ident, arn, src.Seq, dst.Seq, dmsEncode(doc), dmsEncode(map[string]any{"Status": "created"}))
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.dmsOutput(map[string]any{"ReplicationConfig": doc})
}

func dmsDescribeConfigs(q *request) (map[string]any, error) {
	filters, err := dmsFilters(q.input, "replication-config-arn", "replication-config-id")
	if err != nil {
		return nil, err
	}
	return q.dmsList("aws_dms_configs", "ReplicationConfigs", "replication configurations", 1, 100, 100, func(r dmsRow) bool {
		return dmsMatch(filters, "replication-config-arn", r.ARN) && dmsMatch(filters, "replication-config-id", r.Ident)
	}, func(r dmsRow) map[string]any { return r.Doc })
}

func dmsReplicationView(r dmsRow) map[string]any {
	out := map[string]any{"ReplicationCreateTime": r.Doc["ReplicationConfigCreateTime"]}
	for _, k := range []string{"ReplicationConfigIdentifier", "ReplicationConfigArn", "SourceEndpointArn", "TargetEndpointArn", "ReplicationType"} {
		out[k] = r.Doc[k]
	}
	for k, v := range r.Replication {
		out[k] = v
	}
	return out
}

func dmsDescribeReplications(q *request) (map[string]any, error) {
	filters, err := dmsFilters(q.input, "replication-config-arn", "replication-config-id")
	if err != nil {
		return nil, err
	}
	return q.dmsList("aws_dms_configs", "Replications", "replications", 1, 100, 100, func(r dmsRow) bool {
		return dmsMatch(filters, "replication-config-arn", r.ARN) && dmsMatch(filters, "replication-config-id", r.Ident)
	}, dmsReplicationView)
}

// dmsConfigChange authorizes the configuration ARN and changes the stored row.
func (q *request) dmsConfigChange(member string, view func(dmsRow) map[string]any, change func(tx *sql.Tx, r *dmsRow) error) (map[string]any, error) {
	arn, _ := q.input["ReplicationConfigArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	var out map[string]any
	err := q.commit(func(tx *sql.Tx) error {
		r, err := q.dmsLoad(tx, "aws_dms_configs", arn)
		if errors.Is(err, dmsNotLoaded) {
			return dmsNotFound("Replication configuration %s does not exist.", arn)
		}
		if err != nil {
			return err
		}
		if err := change(tx, &r); err != nil {
			return err
		}
		out = view(r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q.dmsOutput(map[string]any{member: out})
}

func dmsConfigView(r dmsRow) map[string]any { return r.Doc }

func dmsModifyConfig(q *request) (map[string]any, error) {
	in := q.input
	if err := dmsConfigInput(in, false); err != nil {
		return nil, err
	}
	supplied, _ := in["ComputeConfig"].(map[string]any)
	if err := dmsRefuse(supplied, "AvailabilityZone", "DnsNameServers", "KmsKeyId", "PreferredMaintenanceWindow", "ReplicationSubnetGroupId", "VpcSecurityGroupIds"); err != nil {
		return nil, err
	}
	return q.dmsConfigChange("ReplicationConfig", dmsConfigView, func(tx *sql.Tx, r *dmsRow) error {
		if status, _ := r.Replication["Status"].(string); status != "created" && status != "failed" {
			return dmsState("Replication configuration %s cannot be modified after its replication has started; only created and failed replications can be modified.", r.Ident)
		}
		if ident, ok := in["ReplicationConfigIdentifier"].(string); ok && ident != r.Ident {
			if n, err := q.dmsCount(tx, "SELECT count(*) FROM aws_dms_configs WHERE region=? AND ident=?", q.region, ident); err != nil || n > 0 {
				if err == nil {
					// ModifyReplicationConfig models no ResourceAlreadyExistsFault.
					err = invalid("ReplicationConfigIdentifier %s is already used by another replication configuration.", ident)
				}
				return err
			}
			r.Ident = ident
			r.Doc["ReplicationConfigIdentifier"] = ident
		}
		_, newSource := in["SourceEndpointArn"].(string)
		_, newTarget := in["TargetEndpointArn"].(string)
		if newSource || newTarget {
			for _, k := range []string{"SourceEndpointArn", "TargetEndpointArn"} {
				if v, ok := in[k].(string); ok {
					r.Doc[k] = v
				}
			}
			src, dst, err := q.dmsEndpointPair(tx, r.Doc["SourceEndpointArn"].(string), r.Doc["TargetEndpointArn"].(string))
			if err != nil {
				return err
			}
			r.Source, r.Dest = src.Seq, dst.Seq
		}
		for _, k := range []string{"TableMappings", "ReplicationSettings"} {
			if v, ok := in[k].(string); ok {
				r.Doc[k] = v
			}
		}
		if supplied != nil {
			// Every ComputeConfig member is optional on Modify: the supplied
			// members replace the stored ones and the result is validated.
			merged := map[string]any{}
			stored, _ := r.Doc["ComputeConfig"].(map[string]any)
			for k, v := range stored {
				merged[k] = v
			}
			for k, v := range supplied {
				merged[k] = v
			}
			compute, err := dmsCompute(map[string]any{"ComputeConfig": merged})
			if err != nil {
				return err
			}
			r.Doc["ComputeConfig"] = compute
		}
		r.Doc["ReplicationConfigUpdateTime"] = dmsTime(q.now())
		_, err := tx.ExecContext(q.ctx, "UPDATE aws_dms_configs SET ident=?, source=?, target=?, doc=? WHERE seq=?", r.Ident, r.Source, r.Dest, dmsEncode(r.Doc), r.Seq)
		return err
	})
}

func dmsDeleteConfig(q *request) (map[string]any, error) {
	return q.dmsConfigChange("ReplicationConfig", dmsConfigView, func(tx *sql.Tx, r *dmsRow) error {
		_, err := tx.ExecContext(q.ctx, "DELETE FROM aws_dms_configs WHERE seq=?", r.Seq)
		return err
	})
}

func dmsStartReplication(q *request) (map[string]any, error) {
	if err := dmsRefuse(q.input, "PremigrationAssessmentSettings", "CdcStartTime", "CdcStartPosition", "CdcStopPosition"); err != nil {
		return nil, err
	}
	kind, _ := q.input["StartReplicationType"].(string)
	if !slices.Contains([]string{"start-replication", "reload-target", "resume-processing"}, kind) {
		return nil, invalid("StartReplicationType must be start-replication, reload-target or resume-processing.")
	}
	if kind == "resume-processing" {
		return nil, invalid("resume-processing isn't applicable for a full-load replication; use reload-target.")
	}
	return q.dmsConfigChange("Replication", dmsReplicationView, func(tx *sql.Tx, r *dmsRow) error {
		started := r.Replication["Status"] != "created"
		if kind == "start-replication" && started {
			return dmsState("start-replication is valid only for the first run of a replication; use reload-target.")
		}
		if kind == "reload-target" && !started {
			return dmsState("The first run of a full-load replication must use start-replication.")
		}
		src, err := q.dmsEndpointDoc(tx, r.Source)
		if err != nil {
			return err
		}
		dst, err := q.dmsEndpointDoc(tx, r.Dest)
		if err != nil {
			return err
		}
		now := q.now()
		mappings, _ := r.Doc["TableMappings"].(string)
		tables, failure, err := q.dmsRun(tx, dmsRunInput{Source: src, Target: dst, Mappings: mappings, Now: now})
		if err != nil {
			return err
		}
		at := dmsTime(now)
		stats := dmsStats(tables)
		stats["FreshStartDate"], stats["StartDate"], stats["StopDate"], stats["FullLoadStartDate"] = at, at, at, at
		state := map[string]any{"StartReplicationType": kind, "ReplicationUpdateTime": at, "ReplicationLastStopTime": at, "ReplicationStats": stats}
		if failure != "" {
			state["Status"], state["StopReason"], state["FailureMessages"] = "failed", "Stop Reason FATAL_ERROR", []any{failure}
		} else {
			state["Status"], state["StopReason"] = "stopped", "Stop Reason FULL_LOAD_ONLY_FINISHED"
			if stats["TablesErrored"] == int64(0) {
				stats["FullLoadFinishDate"] = at
			}
		}
		r.Replication, r.Tables = state, tables
		_, err = tx.ExecContext(q.ctx, "UPDATE aws_dms_configs SET replication=?, tables=? WHERE seq=?", dmsEncode(state), dmsEncode(tables), r.Seq)
		return err
	})
}

func dmsStopReplication(q *request) (map[string]any, error) {
	return q.dmsConfigChange("Replication", dmsReplicationView, func(_ *sql.Tx, r *dmsRow) error {
		return dmsState("Replication %s is not running: the local full load finishes inside StartReplication.", r.Ident)
	})
}

func dmsDescribeReplicationTableStatistics(q *request) (map[string]any, error) {
	arn, _ := q.input["ReplicationConfigArn"].(string)
	if err := q.authorize(arn); err != nil {
		return nil, err
	}
	r, err := q.dmsLoad(q.e.store.db, "aws_dms_configs", arn)
	if errors.Is(err, dmsNotLoaded) {
		return nil, dmsNotFound("Replication configuration %s does not exist.", arn)
	}
	if err != nil {
		return nil, err
	}
	epoch, _ := r.Replication["ReplicationUpdateTime"].(string)
	items, marker, err := q.dmsTableStatistics(r.Tables, 1, 500, epoch)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"ReplicationConfigArn": arn, "ReplicationTableStatistics": items}
	if marker != "" {
		out["Marker"] = marker
	}
	return q.dmsOutput(out)
}
