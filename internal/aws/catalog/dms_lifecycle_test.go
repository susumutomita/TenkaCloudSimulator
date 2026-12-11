package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDMSModifyEndpointMergesOrReplacesSettings(t *testing.T) {
	d := newDMSHarness(t)
	_, source, target := d.fixture()
	merged := d.ok("ModifyEndpoint", map[string]any{"EndpointArn": target, "S3Settings": map[string]any{"AddColumnName": true}})["Endpoint"].(map[string]any)
	s := merged["S3Settings"].(map[string]any)
	if s["AddColumnName"] != true || s["BucketFolder"] != "out" || s["BucketName"] != "dms-target" {
		t.Fatalf("merge %v", s)
	}
	exact := d.ok("ModifyEndpoint", map[string]any{"EndpointArn": target, "ExactSettings": true,
		"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target", "CsvDelimiter": "\t"}})["Endpoint"].(map[string]any)
	s = exact["S3Settings"].(map[string]any)
	if _, kept := s["BucketFolder"]; kept || s["AddColumnName"] != false || s["CsvDelimiter"] != "\t" {
		t.Fatalf("exact %v", s)
	}
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "ExactSettings": true, "S3Settings": map[string]any{"BucketName": "dms-target"}}), 400, "ValidationException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "EndpointType": "source"}), 400, "ValidationException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "EngineName": "mysql"}), 400, "ValidationException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "EndpointIdentifier": "src"}), 400, "ResourceAlreadyExistsFault")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "EndpointIdentifier": "bad--name"}), 400, "ValidationException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "ServiceAccessRoleArn": "role"}), 400, "ValidationException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "Password": "x"}), 400, "ValidationException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target + "X"}), 400, "ResourceNotFoundFault")
	renamed := d.ok("ModifyEndpoint", map[string]any{"EndpointArn": target, "EndpointIdentifier": "renamed", "ServiceAccessRoleArn": dmsRole + "-b"})["Endpoint"].(map[string]any)
	if renamed["EndpointIdentifier"] != "renamed" || renamed["ServiceAccessRoleArn"] != dmsRole+"-b" || renamed["S3Settings"].(map[string]any)["ServiceAccessRoleArn"] != dmsRole+"-b" {
		t.Fatalf("renamed %v", renamed)
	}
	src := d.ok("ModifyEndpoint", map[string]any{"EndpointArn": source, "ExternalTableDefinition": strings.Replace(dmsDefinition(), "dept", "division", 1),
		"S3Settings": map[string]any{"IgnoreHeaderRows": 1}})["Endpoint"].(map[string]any)
	if !strings.Contains(str(src["ExternalTableDefinition"]), "division") || fmt.Sprint(src["S3Settings"].(map[string]any)["IgnoreHeaderRows"]) != "1" {
		t.Fatalf("source %v", src)
	}
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": source, "S3Settings": map[string]any{"IgnoreHeaderRows": 2}}), 400, "ValidationException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": source, "ExternalTableDefinition": "{}"}), 400, "ValidationException")
	got := d.ok("DescribeEndpoints", map[string]any{"Filters": []any{map[string]any{"Name": "endpoint-id", "Values": []any{"renamed"}}}})["Endpoints"].([]any)[0].(map[string]any)
	if got["EndpointArn"] != target || got["Status"] != "active" || got["EngineDisplayName"] != "Amazon S3" {
		t.Fatalf("described %v", got)
	}
}

func TestDMSDeletesReturnTheRecordAndFreeTheIdentifier(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	renamed := d.ok("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": task, "ReplicationTaskIdentifier": "load-hr-2", "TableMappings": dmsAllTables})
	if renamed["ReplicationTask"].(map[string]any)["ReplicationTaskIdentifier"] != "load-hr-2" {
		t.Fatalf("rename %v", renamed)
	}
	second := str(d.ok("CreateReplicationTask", map[string]any{"ReplicationTaskIdentifier": "load-hr", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ReplicationInstanceArn": instance, "MigrationType": "full-load", "TableMappings": dmsAllTables})["ReplicationTask"].(map[string]any)["ReplicationTaskArn"])
	expect(t, d.call("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": task, "ReplicationTaskIdentifier": "load-hr"}), 400, "ResourceAlreadyExistsFault")
	expect(t, d.call("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": task, "TableMappings": "[]"}), 400, "ValidationException")
	expect(t, d.call("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": task, "ReplicationTaskIdentifier": "-x"}), 400, "ValidationException")
	expect(t, d.call("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": task, "ReplicationTaskSettings": "{} {}"}), 400, "ValidationException")
	for _, arn := range []string{task, second} {
		deleted := d.ok("DeleteReplicationTask", map[string]any{"ReplicationTaskArn": arn})["ReplicationTask"].(map[string]any)
		if deleted["Status"] != "deleting" || deleted["ReplicationTaskArn"] != arn {
			t.Fatalf("deleted task %v", deleted)
		}
	}
	expect(t, d.call("DeleteReplicationTask", map[string]any{"ReplicationTaskArn": task}), 400, "ResourceNotFoundFault")
	expect(t, d.call("DescribeReplicationTasks", map[string]any{"Filters": []any{map[string]any{"Name": "replication-task-arn", "Values": []any{task}}}}), 400, "ResourceNotFoundFault")
	for _, arn := range []string{source, target} {
		if d.ok("DeleteEndpoint", map[string]any{"EndpointArn": arn})["Endpoint"].(map[string]any)["Status"] != "deleting" {
			t.Fatal("endpoint delete status")
		}
	}
	if d.ok("DeleteReplicationInstance", map[string]any{"ReplicationInstanceArn": instance})["ReplicationInstance"].(map[string]any)["ReplicationInstanceStatus"] != "deleting" {
		t.Fatal("instance delete status")
	}
	expect(t, d.call("DeleteReplicationInstance", map[string]any{"ReplicationInstanceArn": instance}), 400, "ResourceNotFoundFault")
	expect(t, d.call("DescribeReplicationInstances", map[string]any{}), 400, "ResourceNotFoundFault")
	// The identifier is free again.
	d.ok("CreateReplicationInstance", map[string]any{"ReplicationInstanceIdentifier": "rep1", "ReplicationInstanceClass": "dms.t3.medium", "EngineVersion": "3.6.1",
		"AllocatedStorage": 50, "AutoMinorVersionUpgrade": false, "PubliclyAccessible": false})
	got := d.ok("DescribeReplicationInstances", map[string]any{})["ReplicationInstances"].([]any)[0].(map[string]any)
	if got["EngineVersion"] != "3.6.1" || fmt.Sprint(got["AllocatedStorage"]) != "50" || got["AutoMinorVersionUpgrade"] != false || got["PubliclyAccessible"] != false {
		t.Fatalf("instance %v", got)
	}
}

func TestDMSConcurrentCreatesAndStartsNeverFailInternally(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	d.seed()
	var wg sync.WaitGroup
	statuses := make([]int, 24)
	for i := range statuses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var r reply
			switch i % 3 {
			case 0:
				r = d.call("CreateEndpoint", map[string]any{"EndpointIdentifier": "same", "EndpointType": "target", "EngineName": "s3",
					"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target"}})
			case 1:
				r = d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"})
			default:
				r = d.call("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": task, "ReplicationTaskIdentifier": fmt.Sprintf("n%d", i)})
			}
			statuses[i] = r.status
		}(i)
	}
	wg.Wait()
	created, started := 0, 0
	for i, s := range statuses {
		if s >= 500 {
			t.Fatalf("request %d answered %d", i, s)
		}
		if s == 200 && i%3 == 0 {
			created++
		}
		if s == 200 && i%3 == 1 {
			started++
		}
	}
	if created != 1 || started != 1 {
		t.Fatalf("created %d endpoints and started %d times, want 1 and 1", created, started)
	}
}

func TestDMSStorageFailureDuringARunLeavesTargetAndTaskUnchanged(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	d.seed()
	inject(t, d.db, "CREATE TRIGGER dms_fail BEFORE UPDATE ON aws_dms_tasks BEGIN SELECT RAISE(ABORT, 'injected'); END")
	expect(t, d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"}), 500, "InternalFailure")
	if n := d.count("dms_fake_objects WHERE bucket='dms-target'"); n != 0 {
		t.Fatalf("a failed request left %d target objects", n)
	}
	inject(t, d.db, "DROP TRIGGER dms_fail")
	if got := d.ok("DescribeReplicationTasks", map[string]any{})["ReplicationTasks"].([]any)[0].(map[string]any); got["Status"] != "ready" {
		t.Fatalf("task after failure %v", got)
	}
	// A damaged stored document is an internal failure and is left as it was.
	inject(t, d.db, "UPDATE aws_dms_tasks SET doc='{' WHERE arn='"+task+"'")
	expect(t, d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"}), 500, "InternalFailure")
	expect(t, d.call("DescribeReplicationTasks", map[string]any{}), 500, "InternalFailure")
	var doc string
	_ = d.db.QueryRow("SELECT doc FROM aws_dms_tasks WHERE arn=?", task).Scan(&doc)
	if doc != "{" {
		t.Fatalf("damaged row was rewritten: %q", doc)
	}
	// Stored settings that no longer validate fail the run as damaged, not as a client error.
	second := str(d.ok("CreateReplicationTask", map[string]any{"ReplicationTaskIdentifier": "second", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ReplicationInstanceArn": instance, "MigrationType": "full-load", "TableMappings": dmsAllTables})["ReplicationTask"].(map[string]any)["ReplicationTaskArn"])
	inject(t, d.db, "UPDATE aws_dms_endpoints SET doc=json_remove(doc,'$.S3Settings.BucketName') WHERE arn='"+target+"'")
	expect(t, d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": second, "StartReplicationTaskType": "start-replication"}), 500, "InternalFailure")
	inject(t, d.db, "UPDATE aws_dms_endpoints SET doc=json_set(doc,'$.S3Settings.IgnoreHeaderRows',json('1.5')) WHERE arn='"+source+"'")
	expect(t, d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": second, "StartReplicationTaskType": "start-replication"}), 500, "InternalFailure")
	inject(t, d.db, "UPDATE aws_dms_tasks SET doc=json_set(doc,'$.TableMappings','{}') WHERE arn='"+second+"'")
	inject(t, d.db, "UPDATE aws_dms_endpoints SET doc=json_set(doc,'$.S3Settings.BucketName','dms-target') WHERE arn='"+target+"'")
	inject(t, d.db, "UPDATE aws_dms_endpoints SET doc=json_set(doc,'$.S3Settings.IgnoreHeaderRows',0) WHERE arn='"+source+"'")
	expect(t, d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": second, "StartReplicationTaskType": "start-replication"}), 500, "InternalFailure")
	inject(t, d.db, "UPDATE aws_dms_endpoints SET doc='[' WHERE arn='"+source+"'")
	expect(t, d.call("DeleteEndpoint", map[string]any{"EndpointArn": source}), 500, "InternalFailure")
}

func TestDMSStoredCatalogRecordsOfThePreviousReleaseStillServe(t *testing.T) {
	d := newDMSHarness(t)
	// The previous release stored only the generic DMS records.
	d.ok("CreateReplicationSubnetGroup", map[string]any{"ReplicationSubnetGroupIdentifier": "Group1", "ReplicationSubnetGroupDescription": "d", "SubnetIds": []any{"subnet-1", "subnet-2"}})
	inject(t, d.db, "DROP TABLE aws_dms_tasks", "DROP TABLE aws_dms_configs", "DROP TABLE aws_dms_endpoints", "DROP TABLE aws_dms_instances")
	d.open()
	groups := d.ok("DescribeReplicationSubnetGroups", map[string]any{})["ReplicationSubnetGroups"].([]any)
	if len(groups) != 1 || groups[0].(map[string]any)["ReplicationSubnetGroupIdentifier"] != "group1" {
		t.Fatalf("subnet groups %v", groups)
	}
	d.fixture()
}

func TestDMSStorageFaultsAreReportedWithoutPartialState(t *testing.T) {
	type step func(d *dmsHarness, ids [4]string) reply
	writes := map[string]step{
		"start task": func(d *dmsHarness, ids [4]string) reply {
			return d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": ids[3], "StartReplicationTaskType": "start-replication"})
		},
		"create task": func(d *dmsHarness, ids [4]string) reply {
			return d.call("CreateReplicationTask", map[string]any{"ReplicationTaskIdentifier": "t2", "SourceEndpointArn": ids[1], "TargetEndpointArn": ids[2],
				"ReplicationInstanceArn": ids[0], "MigrationType": "full-load", "TableMappings": dmsAllTables})
		},
		"modify task": func(d *dmsHarness, ids [4]string) reply {
			return d.call("ModifyReplicationTask", map[string]any{"ReplicationTaskArn": ids[3], "ReplicationTaskIdentifier": "t3"})
		},
		"delete task": func(d *dmsHarness, ids [4]string) reply {
			return d.call("DeleteReplicationTask", map[string]any{"ReplicationTaskArn": ids[3]})
		},
		"create endpoint": func(d *dmsHarness, ids [4]string) reply {
			return d.call("CreateEndpoint", map[string]any{"EndpointIdentifier": "e9", "EndpointType": "target", "EngineName": "s3",
				"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole, "BucketName": "dms-target"}})
		},
		"modify endpoint": func(d *dmsHarness, ids [4]string) reply {
			return d.call("ModifyEndpoint", map[string]any{"EndpointArn": ids[2], "EndpointIdentifier": "moved"})
		},
		"delete endpoint": func(d *dmsHarness, ids [4]string) reply {
			return d.call("DeleteEndpoint", map[string]any{"EndpointArn": ids[2]})
		},
		"create instance": func(d *dmsHarness, ids [4]string) reply {
			return d.call("CreateReplicationInstance", map[string]any{"ReplicationInstanceIdentifier": "r9", "ReplicationInstanceClass": "dms.t3.small"})
		},
		"delete instance": func(d *dmsHarness, ids [4]string) reply {
			return d.call("DeleteReplicationInstance", map[string]any{"ReplicationInstanceArn": ids[0]})
		},
		"create config": func(d *dmsHarness, ids [4]string) reply {
			return d.call("CreateReplicationConfig", map[string]any{"ReplicationConfigIdentifier": "c9", "SourceEndpointArn": ids[1], "TargetEndpointArn": ids[2],
				"ComputeConfig": map[string]any{"MaxCapacityUnits": 1}, "ReplicationType": "full-load", "TableMappings": dmsAllTables})
		},
	}
	for name, call := range writes {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				d := newDMSHarnessOn(t, db)
				instance, source, target := d.fixture()
				task := ""
				if name != "delete endpoint" && name != "delete instance" {
					task = d.task(instance, source, target)
				}
				d.seed()
				return func(context.Context) error {
					r := call(d, [4]string{instance, source, target, task})
					if r.status == 200 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%s: %s", name, r.raw)
				}
			})
		})
	}
	configSteps := map[string]func(d *dmsHarness, arn, task string) reply{
		"start replication": func(d *dmsHarness, arn, task string) reply {
			return d.call("StartReplication", map[string]any{"ReplicationConfigArn": arn, "StartReplicationType": "start-replication"})
		},
		"modify config": func(d *dmsHarness, arn, task string) reply {
			return d.call("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "ReplicationConfigIdentifier": "c8"})
		},
		"delete config": func(d *dmsHarness, arn, task string) reply {
			return d.call("DeleteReplicationConfig", map[string]any{"ReplicationConfigArn": arn})
		},
		"describe replications": func(d *dmsHarness, arn, task string) reply { return d.call("DescribeReplications", map[string]any{}) },
		"describe configs": func(d *dmsHarness, arn, task string) reply {
			return d.call("DescribeReplicationConfigs", map[string]any{})
		},
		"replication statistics": func(d *dmsHarness, arn, task string) reply {
			return d.call("DescribeReplicationTableStatistics", map[string]any{"ReplicationConfigArn": arn})
		},
		"task statistics": func(d *dmsHarness, arn, task string) reply {
			return d.call("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task})
		},
		"describe tasks": func(d *dmsHarness, arn, task string) reply {
			return d.call("DescribeReplicationTasks", map[string]any{})
		},
		"describe endpoints": func(d *dmsHarness, arn, task string) reply { return d.call("DescribeEndpoints", map[string]any{}) },
		"describe instances": func(d *dmsHarness, arn, task string) reply {
			return d.call("DescribeReplicationInstances", map[string]any{})
		},
	}
	for name, call := range configSteps {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				d := newDMSHarnessOn(t, db)
				instance, source, target := d.fixture()
				task := d.task(instance, source, target)
				d.seed()
				d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"})
				arn := str(d.ok("CreateReplicationConfig", map[string]any{"ReplicationConfigIdentifier": "c1", "SourceEndpointArn": source, "TargetEndpointArn": target,
					"ComputeConfig": map[string]any{"MaxCapacityUnits": 1}, "ReplicationType": "full-load", "TableMappings": dmsAllTables})["ReplicationConfig"].(map[string]any)["ReplicationConfigArn"])
				if name == "replication statistics" {
					d.ok("StartReplication", map[string]any{"ReplicationConfigArn": arn, "StartReplicationType": "start-replication"})
				}
				return func(context.Context) error {
					r := call(d, arn, task)
					if r.status == 200 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%s: %s", name, r.raw)
				}
			})
		})
	}
}

func TestDMSStatisticsAndDescribeInputsAreValidated(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	if got := d.ok("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task})["TableStatistics"].([]any); len(got) != 0 {
		t.Fatalf("a task that never ran reported statistics: %v", got)
	}
	d.seed()
	d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"})
	page := func(input map[string]any) map[string]any {
		input["ReplicationTaskArn"] = task
		return d.ok("DescribeTableStatistics", input)
	}
	first := page(map[string]any{"MaxRecords": 20})
	if len(first["TableStatistics"].([]any)) != 2 || first["Marker"] != nil {
		t.Fatalf("statistics %v", first)
	}
	errored := page(map[string]any{"Filters": []any{map[string]any{"Name": "table-state", "Values": []any{"Table error"}}}})["TableStatistics"].([]any)
	if len(errored) != 1 || errored[0].(map[string]any)["TableName"] != "dept" {
		t.Fatalf("table-state filter %v", errored)
	}
	if got := page(map[string]any{"Filters": []any{map[string]any{"Name": "schema-name", "Values": []any{"sales"}}}})["TableStatistics"].([]any); len(got) != 0 {
		t.Fatalf("schema-name filter %v", got)
	}
	if got := page(map[string]any{"Filters": []any{map[string]any{"Name": "table-name", "Values": []any{"employee"}}}})["TableStatistics"].([]any); len(got) != 1 {
		t.Fatalf("table-name filter %v", got)
	}
	expect(t, d.call("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task, "Filters": []any{map[string]any{"Name": "rows", "Values": []any{"1"}}}}), 400, "ValidationException")
	expect(t, d.call("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task, "MaxRecords": 501}), 400, "ValidationException")
	expect(t, d.call("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task + "X"}), 400, "ResourceNotFoundFault")
	// Paging over a larger checkpoint: the marker resumes at the next table.
	var tables []dmsTable
	for i := 0; i < 25; i++ {
		tables = append(tables, dmsTable{Schema: "s", Table: fmt.Sprintf("t%02d", i), State: dmsCompleted})
	}
	inject(t, d.db, "UPDATE aws_dms_tasks SET tables='"+dmsEncode(tables)+"' WHERE arn='"+task+"'")
	p1 := page(map[string]any{"MaxRecords": 20})
	p2 := page(map[string]any{"MaxRecords": 20, "Marker": p1["Marker"]})
	last := p2["TableStatistics"].([]any)
	if len(p1["TableStatistics"].([]any)) != 20 || len(last) != 5 || last[0].(map[string]any)["TableName"] != "t20" || p2["Marker"] != nil {
		t.Fatalf("pages %v / %v", p1, p2)
	}
	expect(t, d.call("DescribeReplicationInstances", map[string]any{"Filters": []any{map[string]any{"Name": "status", "Values": []any{"x"}}}}), 400, "ValidationException")
	expect(t, d.call("DescribeReplicationTasks", map[string]any{"Filters": []any{map[string]any{"Name": "status", "Values": []any{"x"}}}}), 400, "ValidationException")
	expect(t, d.call("DescribeReplicationConfigs", map[string]any{"Filters": []any{map[string]any{"Name": "status", "Values": []any{"x"}}}}), 400, "ValidationException")
	expect(t, d.call("DescribeReplications", map[string]any{"Filters": []any{map[string]any{"Name": "status", "Values": []any{"x"}}}}), 400, "ValidationException")
	expect(t, d.call("DescribeReplicationConfigs", map[string]any{"MaxRecords": 0}), 400, "ValidationException")
	expect(t, d.call("DescribeReplicationTableStatistics", map[string]any{"ReplicationConfigArn": task}), 400, "ResourceNotFoundFault")
	arn := str(d.ok("CreateReplicationConfig", map[string]any{"ReplicationConfigIdentifier": "c1", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ComputeConfig": map[string]any{"MaxCapacityUnits": 1}, "ReplicationType": "full-load", "TableMappings": dmsAllTables})["ReplicationConfig"].(map[string]any)["ReplicationConfigArn"])
	expect(t, d.call("DescribeReplicationTableStatistics", map[string]any{"ReplicationConfigArn": arn, "MaxRecords": 0}), 400, "ValidationException")
	d.decisions["dms:DescribeReplicationTableStatistics"] = "explicit-deny"
	expect(t, d.call("DescribeReplicationTableStatistics", map[string]any{"ReplicationConfigArn": arn}), 403, "AccessDeniedException")
	delete(d.decisions, "dms:DescribeReplicationTableStatistics")
	d.decisions["dms:DescribeReplications"] = "implicitDeny"
	expect(t, d.call("DescribeReplications", map[string]any{}), 403, "AccessDeniedException")
	expect(t, d.call("CreateEndpoint", map[string]any{"EndpointIdentifier": "c", "EndpointType": "target", "EngineName": "s3", "ServiceAccessRoleArn": dmsRole + "\x01",
		"S3Settings": map[string]any{"BucketName": "dms-target"}}), 400, "ValidationException")
	// A stored document that decodes to null is damaged, not empty.
	inject(t, d.db, "UPDATE aws_dms_instances SET doc='null'")
	expect(t, d.call("DescribeReplicationInstances", map[string]any{}), 500, "InternalFailure")
	inject(t, d.db, "UPDATE aws_dms_tasks SET tables='{' WHERE arn='"+task+"'")
	expect(t, d.call("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task}), 500, "InternalFailure")
	inject(t, d.db, "UPDATE aws_dms_configs SET replication='[' WHERE arn='"+arn+"'")
	expect(t, d.call("DescribeReplications", map[string]any{}), 403, "AccessDeniedException")
	delete(d.decisions, "dms:DescribeReplications")
	expect(t, d.call("DescribeReplications", map[string]any{}), 500, "InternalFailure")
	expect(t, d.call("DescribeReplicationTableStatistics", map[string]any{"ReplicationConfigArn": arn}), 500, "InternalFailure")
}

func TestDMSModifyEndpointChecksPassRoleOnTheRoleItStores(t *testing.T) {
	d := newDMSHarness(t)
	_, source, target := d.fixture()
	admin := "arn:aws:iam::000000000000:role/admin-s3"
	d.decisions["iam:PassRole "+admin] = "explicit-deny"
	// The two members disagree: refused before authorization, nothing changes.
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "ServiceAccessRoleArn": admin,
		"S3Settings": map[string]any{"ServiceAccessRoleArn": dmsRole}}), 400, "ValidationException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": source, "ExternalTableDefinition": dmsDefinition(),
		"S3Settings": map[string]any{"ExternalTableDefinition": strings.Replace(dmsDefinition(), "dept", "other", 1)}}), 400, "ValidationException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "ServiceAccessRoleArn": admin}), 403, "AccessDeniedException")
	expect(t, d.call("ModifyEndpoint", map[string]any{"EndpointArn": target, "S3Settings": map[string]any{"ServiceAccessRoleArn": admin}}), 403, "AccessDeniedException")
	got := d.ok("DescribeEndpoints", map[string]any{"Filters": []any{map[string]any{"Name": "endpoint-arn", "Values": []any{target}}}})["Endpoints"].([]any)[0].(map[string]any)
	if got["ServiceAccessRoleArn"] != dmsRole || got["S3Settings"].(map[string]any)["ServiceAccessRoleArn"] != dmsRole {
		t.Fatalf("a refused modify changed the role: %v", got)
	}
	// Equal members are accepted and stored once.
	other := dmsRole + "-two"
	changed := d.ok("ModifyEndpoint", map[string]any{"EndpointArn": target, "ServiceAccessRoleArn": other, "S3Settings": map[string]any{"ServiceAccessRoleArn": other}})["Endpoint"].(map[string]any)
	if changed["ServiceAccessRoleArn"] != other || changed["S3Settings"].(map[string]any)["ServiceAccessRoleArn"] != other {
		t.Fatalf("modified %v", changed)
	}
}

func TestDMSModifyReplicationConfigMergesComputeConfig(t *testing.T) {
	d := newDMSHarness(t)
	_, source, target := d.fixture()
	arn := str(d.ok("CreateReplicationConfig", map[string]any{"ReplicationConfigIdentifier": "c", "SourceEndpointArn": source, "TargetEndpointArn": target,
		"ComputeConfig": map[string]any{"MaxCapacityUnits": 8, "MinCapacityUnits": 4}, "ReplicationType": "full-load", "TableMappings": dmsAllTables})["ReplicationConfig"].(map[string]any)["ReplicationConfigArn"])
	compute := func(input map[string]any) map[string]any {
		return d.ok("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "ComputeConfig": input})["ReplicationConfig"].(map[string]any)["ComputeConfig"].(map[string]any)
	}
	if got := compute(map[string]any{"MultiAZ": true}); fmt.Sprintf("%v %v %v", got["MaxCapacityUnits"], got["MinCapacityUnits"], got["MultiAZ"]) != "8 4 true" {
		t.Fatalf("MultiAZ only %v", got)
	}
	if got := compute(map[string]any{"MaxCapacityUnits": 16}); fmt.Sprintf("%v %v %v", got["MaxCapacityUnits"], got["MinCapacityUnits"], got["MultiAZ"]) != "16 4 true" {
		t.Fatalf("MaxCapacityUnits only %v", got)
	}
	expect(t, d.call("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "ComputeConfig": map[string]any{"MaxCapacityUnits": 2}}), 400, "ValidationException")
	expect(t, d.call("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "ComputeConfig": map[string]any{"KmsKeyId": "k"}}), 400, "ValidationException")
	inject(t, d.db, "UPDATE aws_dms_configs SET doc=json_set(doc,'$.ComputeConfig.MinCapacityUnits',json('1.5')) WHERE arn='"+arn+"'")
	expect(t, d.call("ModifyReplicationConfig", map[string]any{"ReplicationConfigArn": arn, "ComputeConfig": map[string]any{"MultiAZ": false}}), 400, "ValidationException")
}

func TestDMSStatisticsMarkerBelongsToOneRun(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	d.seed()
	d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"})
	var tables []dmsTable
	for i := 0; i < 25; i++ {
		tables = append(tables, dmsTable{Schema: "s", Table: fmt.Sprintf("t%02d", i), State: dmsCompleted})
	}
	inject(t, d.db, "UPDATE aws_dms_tasks SET tables='"+dmsEncode(tables)+"' WHERE arn='"+task+"'")
	first := d.ok("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task, "MaxRecords": 20})
	d.now = d.now.Add(time.Minute)
	d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "reload-target"})
	expect(t, d.call("DescribeTableStatistics", map[string]any{"ReplicationTaskArn": task, "MaxRecords": 20, "Marker": first["Marker"]}), 400, "ValidationException")
}

func TestDMSSkippedHeaderMayHaveAnyFieldCount(t *testing.T) {
	def := dmsTableDef{Columns: []dmsColumn{{Name: "id", Type: "INT4"}, {Name: "v", Type: "STRING", Length: 5}}}
	rows, err := dmsRows(def, map[string]any{"CsvDelimiter": ",", "IgnoreHeaderRows": int64(1)}, "b", []DMSObject{{Key: "k", Data: []byte("id,v,extra\n1,a\n")}})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %v %v", rows, err)
	}
	if _, err := dmsRows(def, map[string]any{"CsvDelimiter": ",", "IgnoreHeaderRows": int64(1)}, "b", []DMSObject{{Key: "k", Data: []byte("id,v\n1,a,b\n")}}); err == nil {
		t.Fatal("a data record with an extra field was accepted")
	}
}

func TestDMSFirstRunAcceptsOnlyStartReplication(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	d.seed()
	for _, kind := range []string{"resume-processing", "reload-target"} {
		expect(t, d.call("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": kind}), 400, "InvalidResourceStateFault")
	}
	if d.fake.reads != 0 || d.count("dms_fake_objects WHERE bucket='dms-target'") != 0 {
		t.Fatal("a refused first start read or wrote S3")
	}
	got := d.ok("DescribeReplicationTasks", map[string]any{})["ReplicationTasks"].([]any)[0].(map[string]any)
	if got["Status"] != "ready" || got["ReplicationTaskStats"] != nil {
		t.Fatalf("a refused first start changed the task: %v", got)
	}
	d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"})
}

func TestDMSFailedTableRollsBackWhatItWrote(t *testing.T) {
	d := newDMSHarness(t)
	instance, source, target := d.fixture()
	task := d.task(instance, source, target)
	d.seed()
	d.put("dms-source", "landing/hr/dept/LOAD001.csv", "1,1.5\n")
	d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "start-replication"})
	before, _ := d.object("dms-target", "out/hr/dept/LOAD00000001.csv")
	// The reload writes the dept object and is then refused: the savepoint
	// must restore the object the first run wrote.
	d.put("dms-source", "landing/hr/dept/LOAD001.csv", "2,2.5\n")
	d.fake.denied["partial:out/hr/dept/LOAD00000001.csv"] = true
	run := d.ok("StartReplicationTask", map[string]any{"ReplicationTaskArn": task, "StartReplicationTaskType": "reload-target"})["ReplicationTask"].(map[string]any)
	if fmt.Sprint(run["ReplicationTaskStats"].(map[string]any)["TablesErrored"]) != "1" {
		t.Fatalf("run %v", run)
	}
	if after, _ := d.object("dms-target", "out/hr/dept/LOAD00000001.csv"); after != before || before != "1,1.5\n" {
		t.Fatalf("the failed table changed its target: %q -> %q", before, after)
	}
	if got, _ := d.object("dms-target", "out/hr/employee/LOAD00000001.csv"); !strings.Contains(got, "103,") {
		t.Fatalf("the other table did not load: %q", got)
	}
}
