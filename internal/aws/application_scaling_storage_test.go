package aws

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"reflect"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// The frames include actual native capacities, ownership, pending work, activities
// and the token key. A rejected request must preserve every physical row.
func scalingStorageFrame(t *testing.T, db *sql.DB) [][][]any {
	t.Helper()
	var frame [][][]any
	for _, query := range []string{
		"SELECT table_id,read_units,write_units FROM aws_dynamodb_tables ORDER BY rowid",
		"SELECT * FROM aws_app_scaling_targets ORDER BY rowid",
		"SELECT * FROM aws_app_scaling_policies ORDER BY rowid",
		"SELECT * FROM aws_app_scaling_schedules ORDER BY rowid",
		"SELECT * FROM aws_app_scaling_activities ORDER BY rowid",
		"SELECT * FROM aws_app_scaling_settings ORDER BY rowid",
	} {
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			rows.Close()
			t.Fatal(err)
		}
		var entries [][]any
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err = rows.Scan(pointers...); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			entries = append(entries, values)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatal(err)
		}
		frame = append(frame, entries)
	}
	return frame
}

type scalingStorageFault struct {
	action sqlite3.AuthorizerActionCode
	table  string
	field  string
}

func (cut scalingStorageFault) refuse(t *testing.T, db *sql.DB, call func() error) {
	t.Helper()
	db.SetMaxOpenConns(1)
	fired := false
	snsSetAuthorizer(t, db, func(action sqlite3.AuthorizerActionCode, table, field, _, _ string) sqlite3.AuthorizerReturnCode {
		if action == cut.action && table == cut.table && (cut.field == "" || field == cut.field) {
			fired = true
			return sqlite3.AUTH_DENY
		}
		return sqlite3.AUTH_OK
	})
	defer snsSetAuthorizer(t, db, nil)
	if err := call(); err == nil || !fired {
		t.Fatalf("expected refusal at %v/%s/%s, observed=%t error=%v", cut.action, cut.table, cut.field, fired, err)
	}
}

func TestApplicationScalingStorageBootstrapKeepsKeyAndSchema(t *testing.T) {
	for _, cut := range []scalingStorageFault{
		{sqlite3.AUTH_CREATE_TABLE, "aws_app_scaling_policies", ""},
		{sqlite3.AUTH_INSERT, "aws_app_scaling_settings", ""},
		{sqlite3.AUTH_READ, "aws_app_scaling_settings", "page_key"},
		{sqlite3.AUTH_TRANSACTION, "COMMIT", ""},
	} {
		t.Run(fmt.Sprintf("%s/%d", cut.table, cut.action), func(t *testing.T) {
			h := aspSetup(t)
			db := h.db.Database()
			cut.refuse(t, db, func() error {
				_, err := NewApplicationScaling(db, h.plans, h.ids.DecisionSnapshot)
				return err
			})
			var count int
			if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE type='table' AND name LIKE 'aws_app_scaling_%' AND name != 'aws_app_scaling_targets'").Scan(&count); err != nil || count != 0 {
				t.Fatalf("bootstrap leaked schema: %d, %v", count, err)
			}
			first, err := NewApplicationScaling(db, h.plans, h.ids.DecisionSnapshot)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("PRAGMA ignore_check_constraints=ON; UPDATE aws_app_scaling_settings SET page_key=X'45'; PRAGMA ignore_check_constraints=OFF"); err != nil {
				t.Fatal(err)
			}
			if _, err = NewApplicationScaling(db, h.plans, h.ids.DecisionSnapshot); err == nil {
				t.Fatal("accepted damaged pagination identity")
			}
			var key []byte
			if err = db.QueryRow("SELECT page_key FROM aws_app_scaling_settings WHERE id=1").Scan(&key); err != nil || !reflect.DeepEqual(key, []byte{0x45}) {
				t.Fatal("failed re-open rewrote stored key", key, err)
			}
			if _, err = db.Exec("UPDATE aws_app_scaling_settings SET page_key=? WHERE id=1", first.pageKey[:]); err != nil {
				t.Fatal(err)
			}
			reopened, err := NewApplicationScaling(db, h.plans, h.ids.DecisionSnapshot)
			if err != nil || reopened.pageKey != first.pageKey {
				t.Fatal("re-open did not recover the original token identity", err)
			}
		})
	}
}

func TestApplicationScalingStorageMutationFrameAndRetry(t *testing.T) {
	register := map[string]any{"MinCapacity": int64(8), "MaxCapacity": int64(11)}
	for _, row := range []struct {
		name, operation string
		create          bool
		cut             scalingStorageFault
	}{
		{"plan ownership read", "RegisterScalableTarget", true, scalingStorageFault{sqlite3.AUTH_READ, "aws_autoscaling_plan_resources", "region"}},
		{"new target insertion", "RegisterScalableTarget", true, scalingStorageFault{sqlite3.AUTH_INSERT, "aws_app_scaling_targets", ""}},
		{"exact target bounds", "RegisterScalableTarget", false, scalingStorageFault{sqlite3.AUTH_UPDATE, "aws_app_scaling_targets", "min_cap"}},
		{"native resize", "RegisterScalableTarget", false, scalingStorageFault{sqlite3.AUTH_UPDATE, "aws_dynamodb_tables", "read_units"}},
		{"activity retention", "RegisterScalableTarget", false, scalingStorageFault{sqlite3.AUTH_DELETE, "aws_app_scaling_activities", ""}},
		{"commit underlying resize", "RegisterScalableTarget", false, scalingStorageFault{sqlite3.AUTH_TRANSACTION, "COMMIT", ""}},
		{"policy lookup", "PutScalingPolicy", false, scalingStorageFault{sqlite3.AUTH_READ, "aws_app_scaling_policies", "config"}},
		{"schedule lookup", "PutScheduledAction", false, scalingStorageFault{sqlite3.AUTH_READ, "aws_app_scaling_schedules", "at_ms"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			h := newScalingFixture(t)
			db := h.legacy.db.Database()
			if !row.create {
				h.mutate(t, "RegisterScalableTarget", "", map[string]any{"MinCapacity": int64(1), "MaxCapacity": int64(12)})
			}
			input := maps.Clone(h.input)
			switch row.operation {
			case "RegisterScalableTarget":
				maps.Copy(input, register)
			case "PutScalingPolicy":
				maps.Copy(input, appScalingTestPolicy("read"))
			case "PutScheduledAction":
				maps.Copy(input, map[string]any{"ScheduledActionName": "after", "Schedule": "at(" + h.legacy.clock.Add(time.Hour).UTC().Format(appScalingClock) + ")", "ScalableTargetAction": map[string]any{"MaxCapacity": int64(9)}})
			}
			call := func() error {
				_, _, err := h.app.Invoke(t.Context(), core.Administrator, "us-east-1", row.operation, input)
				return err
			}
			before := scalingStorageFrame(t, db)
			row.cut.refuse(t, db, call)
			if got := scalingStorageFrame(t, db); !reflect.DeepEqual(got, before) {
				t.Fatal("refusal committed changes", got, before)
			}
			if err := call(); err != nil {
				t.Fatal("normal retry failed", err)
			}
			published := scalingStorageFrame(t, db)
			if reflect.DeepEqual(published, before) {
				t.Fatal("successful retry published nothing")
			}
			if err := call(); err != nil || !reflect.DeepEqual(scalingStorageFrame(t, db), published) {
				t.Fatal("replay changed capacity, generations or receipts", err)
			}
		})
	}
}

func TestApplicationScalingStorageWorkerPublication(t *testing.T) {
	for _, cut := range []scalingStorageFault{
		{sqlite3.AUTH_READ, "aws_app_scaling_targets", "region"},
		{sqlite3.AUTH_READ, "aws_app_scaling_schedules", "name"},
		{sqlite3.AUTH_READ, "aws_app_scaling_policies", "config"},
		{sqlite3.AUTH_READ, "aws_cloudwatch_samples", "value"},
		{sqlite3.AUTH_UPDATE, "aws_app_scaling_policies", "last_minute"},
		{sqlite3.AUTH_TRANSACTION, "COMMIT", ""},
	} {
		t.Run(cut.table+cut.field, func(t *testing.T) {
			f := newAppWorkerFixture(t)
			f.target("orders")
			policy := cut.table == "aws_app_scaling_policies" || cut.table == "aws_cloudwatch_samples"
			want := int64(12)
			checkpointQuery := "SELECT executed FROM aws_app_scaling_schedules"
			checkpoint := int64(1)
			if policy {
				f.policy("orders", false, 0)
				f.sample("orders", "Percent", f.now, 75)
				f.sample("orders", "Percent", f.now.Add(time.Minute), 75)
				f.now = f.now.Add(2 * time.Minute)
				want = 15
				checkpointQuery = "SELECT last_minute FROM aws_app_scaling_policies"
				checkpoint = f.now.Unix() / 60
			} else {
				f.scheduled("orders", "lower", f.now, 12, nil)
			}
			before := scalingStorageFrame(t, f.db)
			cut.refuse(t, f.db, func() error { return f.worker.runAppScalingDue(t.Context(), f.now) })
			if !reflect.DeepEqual(before, scalingStorageFrame(t, f.db)) {
				t.Fatal("failed work changed native capacity, a checkpoint or an activity")
			}
			f.run()
			if f.volume("orders") != want || f.count("SELECT count(*) FROM aws_app_scaling_activities") != 1 || f.count(checkpointQuery) != checkpoint {
				t.Fatal("retry did not publish one complete native change")
			}
			after := scalingStorageFrame(t, f.db)
			f.run()
			if !reflect.DeepEqual(after, scalingStorageFrame(t, f.db)) {
				t.Fatal("duplicate evaluation changed stored work")
			}
		})
	}
}

func TestApplicationScalingStorageCorruptPolicyAndWorkerGeneration(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("orders")
	f.policy("orders", false, 0)
	f.worker.snapshot = func(context.Context, string) (func(string, string) string, error) {
		return func(string, string) string { return "allowed" }, nil
	}
	key := appWorkerKey{region: "us-east-1", resource: "table/orders", dimension: autoScalingReadDimension, uid: "orders"}
	var original string
	if err := f.db.QueryRow("SELECT config FROM aws_app_scaling_policies").Scan(&original); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"{", "null"} {
		f.exec("UPDATE aws_app_scaling_policies SET config=?", bad)
		frame := scalingStorageFrame(t, f.db)
		out, _, err := f.worker.Invoke(t.Context(), "admin", "us-east-1", "DescribeScalingPolicies", map[string]any{"ServiceNamespace": "dynamodb"})
		if err == nil || out != nil {
			t.Fatal("read returned corrupt configuration", out, err)
		}
		if err = f.worker.runAppScalingTarget(t.Context(), key, f.now, f.now.Unix()/60); err == nil {
			t.Fatal("worker accepted corrupt policy data", bad)
		}
		if !reflect.DeepEqual(frame, scalingStorageFrame(t, f.db)) {
			t.Fatal("changed storage while rejecting corruption")
		}
	}
	f.exec("UPDATE aws_app_scaling_policies SET config=?", original)
	f.scheduled("orders", "raise", f.now, 17, nil)
	wrong := key
	wrong.uid = "old-target"
	if err := f.worker.runAppScalingTarget(t.Context(), wrong, f.now, f.now.Unix()/60); err != nil || f.volume("orders") != 10 || f.count("SELECT executed FROM aws_app_scaling_schedules") != 0 {
		t.Fatal("stale selected worker touched replacement", err)
	}
	f.run()
	if f.volume("orders") != 17 || f.count("SELECT count(*) FROM aws_app_scaling_activities") != 1 {
		t.Fatal("repair did not resume pending work")
	}
	f.exec("DELETE FROM aws_app_scaling_targets")
	f.run()
	if f.volume("orders") != 17 || f.count("SELECT COUNT(*) FROM aws_app_scaling_schedules") != 0 || f.count("SELECT COUNT(*) FROM aws_app_scaling_policies") != 0 {
		t.Fatal("work survived target cleanup or native capacity was reset")
	}
}

func TestApplicationScalingStorageUnusableTargetAndScheduleRows(t *testing.T) {
	// SQLite affinity permits legacy text in an integer field. Both native
	// readers must refuse the damaged row and leave it for explicit repair.
	for _, row := range []struct {
		name, query, undo, describe string
	}{
		{"target creation time", "UPDATE aws_app_scaling_targets SET created_ms='invalid'", "UPDATE aws_app_scaling_targets SET created_ms=0", "DescribeScalableTargets"},
		{"scheduled capacity", "UPDATE aws_app_scaling_schedules SET max_cap='invalid'", "UPDATE aws_app_scaling_schedules SET max_cap=24", "DescribeScheduledActions"},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newAppWorkerFixture(t)
			f.target("orders")
			f.scheduled("orders", "adjust", f.now, 16, 24)
			f.worker.snapshot = func(context.Context, string) (func(string, string) string, error) {
				return func(string, string) string { return "allowed" }, nil
			}
			f.exec(row.query)
			before := scalingStorageFrame(t, f.db)
			_, _, err := f.worker.Invoke(t.Context(), "reader", "us-east-1", row.describe, map[string]any{"ServiceNamespace": "dynamodb"})
			if err == nil {
				t.Fatal("described a corrupted row")
			}
			if err = f.worker.runAppScalingDue(t.Context(), f.now); err == nil {
				t.Fatal("executed damaged work")
			}
			if row.describe == "DescribeScalableTargets" {
				in := map[string]any{"ServiceNamespace": "dynamodb", "ResourceId": "table/orders", "ScalableDimension": autoScalingReadDimension, "MinCapacity": int64(5), "MaxCapacity": int64(35)}
				if _, _, err = f.worker.Invoke(t.Context(), "owner", "us-east-1", "RegisterScalableTarget", in); err == nil {
					t.Fatal("re-registered over damaged ownership data")
				}
			}
			if !reflect.DeepEqual(before, scalingStorageFrame(t, f.db)) {
				t.Fatal("refusal changed the damaged records")
			}
			f.exec(row.undo)
			f.run()
			if f.volume("orders") != 16 || f.count("SELECT executed FROM aws_app_scaling_schedules") != 1 || f.count("SELECT count(*) FROM aws_app_scaling_activities") != 1 {
				t.Fatal("explicit repair did not resume exactly once")
			}
		})
	}
}

func TestApplicationScalingStorageQueryAndMissingDependency(t *testing.T) {
	h := newScalingFixture(t)
	db := h.legacy.db.Database()
	bounds := map[string]any{"MinCapacity": int64(1), "MaxCapacity": int64(10)}
	h.mutate(t, "RegisterScalableTarget", "", bounds)
	input := maps.Clone(h.input)
	maps.Copy(input, bounds)
	describe := map[string]any{"ServiceNamespace": "dynamodb"}
	decide, err := h.app.snapshot(t.Context(), core.Administrator)
	if err != nil {
		t.Fatal(err)
	}
	h.app.snapshot = func(context.Context, string) (func(string, string) string, error) { return decide, nil }
	call := func(op string, in map[string]any) func() error {
		return func() error {
			_, _, err := h.app.Invoke(t.Context(), core.Administrator, "us-east-1", op, in)
			return err
		}
	}
	start := scalingStorageFrame(t, db)
	for _, row := range []struct {
		name, op string
		in       map[string]any
		cut      scalingStorageFault
	}{
		{"read transaction", "DescribeScalableTargets", describe, scalingStorageFault{sqlite3.AUTH_TRANSACTION, "BEGIN", ""}},
		{"mutation transaction", "RegisterScalableTarget", input, scalingStorageFault{sqlite3.AUTH_TRANSACTION, "BEGIN", ""}},
		{"failed read", "DescribeScalableTargets", describe, scalingStorageFault{sqlite3.AUTH_READ, "aws_app_scaling_targets", "max_cap"}},
		{"native table read", "RegisterScalableTarget", input, scalingStorageFault{sqlite3.AUTH_READ, "aws_dynamodb_tables", "schema"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			row.cut.refuse(t, db, call(row.op, row.in))
			if !reflect.DeepEqual(scalingStorageFrame(t, db), start) {
				t.Fatal("query failure published a partial result")
			}
			if err := call(row.op, row.in)(); err != nil {
				t.Fatalf("restored query failed: %v", err)
			}
		})
	}
	peer := aspSetup(t)
	if _, err := NewApplicationScaling(db, peer.plans, h.legacy.ids.DecisionSnapshot); err == nil {
		t.Fatal("accepted plan ownership from a different database")
	}
	cut := scalingStorageFault{sqlite3.AUTH_TRANSACTION, "BEGIN", ""}
	cut.refuse(t, db, func() error {
		_, err := NewApplicationScaling(db, h.legacy.plans, h.legacy.ids.DecisionSnapshot)
		return err
	})
	if _, err := NewApplicationScaling(db, h.legacy.plans, h.legacy.ids.DecisionSnapshot); err != nil {
		t.Fatal("failed to re-open same DB after unavailable transaction", err)
	}
	if !reflect.DeepEqual(start, scalingStorageFrame(t, db)) {
		t.Fatal("dependency failure changed existing assets")
	}
}

func TestApplicationScalingScheduleChangesOnlyRegisteredRegionalWriteCapacity(t *testing.T) {
	h := newScalingFixture(t)
	h.legacy.table(t, "us-west-2", "orders", "PROVISIONED", 11, 13)
	request := maps.Clone(h.input)
	request["ScalableDimension"] = autoScalingWriteDimension
	request["MinCapacity"], request["MaxCapacity"] = int64(7), int64(16)
	run := func(region, op string, input map[string]any) map[string]any {
		t.Helper()
		result, _, err := h.app.Invoke(t.Context(), core.Administrator, region, op, input)
		if err != nil {
			t.Fatalf("%s in %s: %v", op, region, err)
		}
		return result
	}
	run("us-east-1", "RegisterScalableTarget", request)
	run("us-west-2", "RegisterScalableTarget", request)
	action := maps.Clone(h.input)
	action["ScalableDimension"] = autoScalingWriteDimension
	action["ScheduledActionName"] = "limit-write"
	action["Schedule"] = "at(" + h.legacy.clock.Add(time.Hour).UTC().Format(appScalingClock) + ")"
	action["ScalableTargetAction"] = map[string]any{"MaxCapacity": int64(9)}
	run("us-west-2", "PutScheduledAction", action)
	filter := map[string]any{"ServiceNamespace": "dynamodb", "ScheduledActionNames": []any{"limit-write"}}
	for _, region := range []string{"us-east-1", "us-west-2"} {
		rows := run(region, "DescribeScheduledActions", filter)["ScheduledActions"].([]map[string]any)
		if region == "us-east-1" {
			if len(rows) != 0 {
				t.Fatal("schedule leaked into a neighboring region", rows)
			}
		} else if len(rows) != 1 || !reflect.DeepEqual(rows[0]["ScalableTargetAction"], map[string]int64{"MaxCapacity": 9}) {
			t.Fatal("upper-only scheduled bound changed during readback", rows)
		}
	}
	if err := h.app.runAppScalingDue(t.Context(), h.legacy.clock.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		region      string
		read, write int64
	}{{"us-east-1", 3, 7}, {"us-west-2", 11, 9}} {
		r, w := h.legacy.units(t, tc.region, "orders")
		if r != tc.read || w != tc.write {
			t.Fatalf("%s changed the wrong table/dimension: got %d/%d", tc.region, r, w)
		}
	}
}

func TestApplicationScalingRejectedRequestsPreserveRegisteredWork(t *testing.T) {
	h := newScalingFixture(t)
	h.mutate(t, "RegisterScalableTarget", "", map[string]any{"MinCapacity": int64(2), "MaxCapacity": int64(12)})
	h.mutate(t, "PutScalingPolicy", "", appScalingTestPolicy("load"))
	db := h.legacy.db.Database()
	before := scalingStorageFrame(t, db)
	filter := map[string]any{"ServiceNamespace": "dynamodb"}
	for _, who := range []string{"snapshot-failed", "snapshot-missing", "denied"} {
		h.app.snapshot = func(context.Context, string) (func(string, string) string, error) {
			switch who {
			case "snapshot-failed":
				return nil, fmt.Errorf("identity store unavailable")
			case "snapshot-missing":
				return nil, nil
			default:
				return func(string, string) string { return "implicitDeny" }, nil
			}
		}
		out, code, err := h.app.Invoke(t.Context(), who, "us-east-1", "DescribeScalingPolicies", filter)
		if err == nil || out != nil || (who == "denied") != (code == "AccessDeniedException") {
			t.Fatalf("%s: %v %s %v", who, out, code, err)
		}
	}
	h.app.snapshot = h.legacy.ids.DecisionSnapshot
	h.callAs(t, core.Administrator, "DescribeScalingActivities", "ValidationException", map[string]any{"ServiceNamespace": "dynamodb", "IncludeNotScaledActivities": true})
	h.callAs(t, core.Administrator, "DescribeScalingPolicies", "ValidationException", map[string]any{"ServiceNamespace": "dynamodb", "PolicyNames": []any{"bad/name"}})
	schedule := map[string]any{"ScheduledActionName": "next", "Schedule": "at(" + h.legacy.clock.Add(time.Hour).UTC().Format(appScalingClock) + ")"}
	for _, invalid := range []map[string]any{{"MinCapacity": int64(-2)}, {"FutureCapacity": int64(5)}} {
		schedule["ScalableTargetAction"] = invalid
		h.mutate(t, "PutScheduledAction", "ValidationException", schedule)
	}
	for _, input := range []map[string]any{{"ServiceNamespace": "ecs"}, {"ScalableDimension": "dynamodb:index:WriteCapacityUnits"}, {"ResourceId": "index/orders"}} {
		h.mutate(t, "DeregisterScalableTarget", "ValidationException", input)
	}
	// An incomplete cascade must roll back even if the target DELETE reports success.
	if _, err := db.Exec("PRAGMA foreign_keys=OFF"); err != nil {
		t.Fatal(err)
	}
	if out, _, err := h.app.Invoke(t.Context(), core.Administrator, "us-east-1", "DeregisterScalableTarget", h.input); err == nil || out != nil {
		t.Fatal("acknowledged orphaned policy", out, err)
	}
	if _, err := db.Exec("PRAGMA foreign_keys=ON"); err != nil {
		t.Fatal(err)
	}
	if after := scalingStorageFrame(t, db); !reflect.DeepEqual(before, after) {
		t.Fatal("failed call changed native table, target, policy or history")
	}
	h.mutate(t, "DeregisterScalableTarget", "", nil)
	if rows := h.callAs(t, core.Administrator, "DescribeScalingPolicies", "", filter)["ScalingPolicies"].([]map[string]any); len(rows) != 0 {
		t.Fatal("fresh retry left policy behind", rows)
	}
}

func TestApplicationScalingWorkerRetriesAfterPhysicalTableFailure(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("orders")
	f.policy("orders", false, 0)
	f.sample("orders", "Percent", f.now, 50)
	f.sample("orders", "Percent", f.now.Add(time.Minute), 75)
	f.now = f.now.Add(2 * time.Minute)
	f.run()
	if f.volume("orders") != 10 || f.count("SELECT count(*) FROM aws_app_scaling_activities") != 0 {
		t.Fatal("mixed metric windows changed native capacity")
	}
	f.sample("orders", "Percent", f.now, 75)
	f.sample("orders", "Percent", f.now.Add(time.Minute), 75)
	f.now = f.now.Add(2 * time.Minute)
	cuts := []scalingStorageFault{{sqlite3.AUTH_READ, "aws_dynamodb_tables", "read_units"}, {sqlite3.AUTH_UPDATE, "aws_dynamodb_tables", "read_units"}}
	for _, cut := range cuts {
		before := scalingStorageFrame(t, f.db)
		cut.refuse(t, f.db, func() error { return f.worker.runAppScalingDue(t.Context(), f.now) })
		if !reflect.DeepEqual(before, scalingStorageFrame(t, f.db)) {
			t.Fatal("failed table access advanced a policy checkpoint or capacity")
		}
	}
	f.run()
	if f.volume("orders") != 15 || f.count("SELECT count(*) FROM aws_app_scaling_activities") != 1 {
		t.Fatal("repair failed to publish exactly one change")
	}
	key := appWorkerKey{region: "us-east-1", resource: "table/orders", dimension: autoScalingReadDimension, uid: "orders"}
	f.exec("DELETE FROM aws_app_scaling_targets")
	if err := f.worker.runAppScalingTarget(t.Context(), key, f.now, f.now.Unix()/60); err != nil || f.volume("orders") != 15 {
		t.Fatal("worker did not discard removed registration", err)
	}
}

func TestApplicationScalingVerifiesFinalAPIStateBeforeCommit(t *testing.T) {
	for _, tc := range []struct{ name, op, trigger string }{
		{"target missing", "RegisterScalableTarget", "AFTER INSERT ON aws_app_scaling_targets BEGIN DELETE FROM aws_app_scaling_targets WHERE uid=NEW.uid; END"},
		{"capacity restored after activity", "RegisterScalableTarget", "AFTER INSERT ON aws_app_scaling_activities BEGIN UPDATE aws_dynamodb_tables SET read_units=3 WHERE name='orders'; END"},
		{"activity removed", "RegisterScalableTarget", "AFTER INSERT ON aws_app_scaling_activities BEGIN DELETE FROM aws_app_scaling_activities WHERE uid=NEW.uid; END"},
		{"policy config reverted", "PutScalingPolicy", "AFTER UPDATE OF config ON aws_app_scaling_policies BEGIN UPDATE aws_app_scaling_policies SET config=OLD.config WHERE uid=NEW.uid; END"},
		{"policy removal reverted", "DeleteScalingPolicy", "AFTER DELETE ON aws_app_scaling_policies BEGIN INSERT INTO aws_app_scaling_policies VALUES(OLD.target_uid,OLD.name,OLD.uid,OLD.config,OLD.created_ms,OLD.updated_ms,OLD.last_minute,OLD.last_change_ms); END"},
		{"schedule not published", "PutScheduledAction", "AFTER INSERT ON aws_app_scaling_schedules BEGIN DELETE FROM aws_app_scaling_schedules WHERE uid=NEW.uid; END"},
		{"schedule removal reverted", "DeleteScheduledAction", "AFTER DELETE ON aws_app_scaling_schedules BEGIN INSERT INTO aws_app_scaling_schedules VALUES(OLD.target_uid,OLD.name,OLD.uid,OLD.at_ms,OLD.min_cap,OLD.max_cap,OLD.created_ms,OLD.executed); END"},
		{"target reappeared after cascade", "DeregisterScalableTarget", "AFTER DELETE ON aws_app_scaling_targets BEGIN INSERT INTO aws_app_scaling_targets VALUES(OLD.region,OLD.resource,OLD.dimension,OLD.uid,OLD.table_id,OLD.min_cap,OLD.max_cap,OLD.created_ms); END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newScalingFixture(t)
			db := h.legacy.db.Database()
			bounds := map[string]any{"MinCapacity": int64(5), "MaxCapacity": int64(12)}
			policy := appScalingTestPolicy("load")
			schedule := map[string]any{"ScheduledActionName": "raise", "Schedule": "at(" + h.legacy.clock.Add(time.Hour).UTC().Format(appScalingClock) + ")", "ScalableTargetAction": map[string]any{"MinCapacity": int64(7)}}
			if tc.op != "RegisterScalableTarget" {
				h.mutate(t, "RegisterScalableTarget", "", bounds)
			}
			request := maps.Clone(h.input)
			switch tc.op {
			case "RegisterScalableTarget":
				maps.Copy(request, bounds)
			case "PutScalingPolicy", "DeleteScalingPolicy":
				h.mutate(t, "PutScalingPolicy", "", policy)
				if tc.op == "PutScalingPolicy" {
					policy["TargetTrackingScalingPolicyConfiguration"].(map[string]any)["TargetValue"] = float64(70)
					maps.Copy(request, policy)
				} else {
					request["PolicyName"] = "load"
				}
			case "PutScheduledAction":
				maps.Copy(request, schedule)
			case "DeleteScheduledAction":
				h.mutate(t, "PutScheduledAction", "", schedule)
				request["ScheduledActionName"] = "raise"
			case "DeregisterScalableTarget":
				h.mutate(t, "PutScalingPolicy", "", policy)
				h.mutate(t, "PutScheduledAction", "", schedule)
			}
			before := scalingStorageFrame(t, db)
			if _, err := db.Exec("CREATE TRIGGER reverse_result " + tc.trigger); err != nil {
				t.Fatal(err)
			}
			if reply, _, err := h.app.Invoke(t.Context(), core.Administrator, "us-east-1", tc.op, request); err == nil || reply != nil {
				t.Fatalf("reported success for reverted %s: %#v %v", tc.op, reply, err)
			}
			if !reflect.DeepEqual(before, scalingStorageFrame(t, db)) {
				t.Fatal("failure changed a target, its children, capacities or history")
			}
			if _, err := db.Exec("DROP TRIGGER reverse_result"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := h.app.Invoke(t.Context(), core.Administrator, "us-east-1", tc.op, request); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestApplicationScalingWorkerVerifiesTheLastDependentWrite(t *testing.T) {
	for _, mode := range []string{"schedule", "policy"} {
		for _, fault := range []string{"activity", "target bounds", "read capacity", "peer write capacity", "checkpoint"} {
			t.Run(mode+"/"+fault, func(t *testing.T) {
				f := newAppWorkerFixture(t)
				f.target("orders")
				f.target("peer")
				table, column := "aws_app_scaling_schedules", "executed"
				if mode == "policy" {
					table, column = "aws_app_scaling_policies", "last_minute"
					f.policy("orders", false, 0)
					f.sample("orders", "Percent", f.now, 75)
					f.sample("orders", "Percent", f.now.Add(time.Minute), 75)
					f.now = f.now.Add(2 * time.Minute)
				} else {
					f.scheduled("orders", "raise", f.now, 15, nil)
				}
				var alter string
				switch fault {
				case "activity":
					alter = "DELETE FROM aws_app_scaling_activities WHERE resource='table/orders'"
				case "target bounds":
					alter = "UPDATE aws_app_scaling_targets SET max_cap=39 WHERE uid='orders'"
				case "read capacity":
					alter = "UPDATE aws_dynamodb_tables SET read_units=10 WHERE name='orders'"
				case "peer write capacity":
					alter = "UPDATE aws_dynamodb_tables SET write_units=1 WHERE name='orders'"
				case "checkpoint":
					alter = "UPDATE " + table + " SET " + column + "=OLD." + column + " WHERE uid=NEW.uid"
				}
				f.exec("CREATE TRIGGER lose_last_write AFTER UPDATE OF " + column + " ON " + table + " BEGIN " + alter + "; END")
				before := scalingStorageFrame(t, f.db)
				if err := f.worker.runAppScalingDue(t.Context(), f.now); err == nil {
					t.Fatal("executed work without its observable result")
				}
				if !reflect.DeepEqual(before, scalingStorageFrame(t, f.db)) {
					t.Fatal("failed worker changed either target, capacity, activity or consumed work")
				}
				f.exec("DROP TRIGGER lose_last_write")
				f.run()
				if f.volume("orders") != 15 || f.volume("peer") != 10 || f.count("SELECT count(*) FROM aws_app_scaling_activities") != 1 {
					t.Fatal("repair did not produce exactly one native change")
				}
				good := scalingStorageFrame(t, f.db)
				f.run()
				if !reflect.DeepEqual(good, scalingStorageFrame(t, f.db)) {
					t.Fatal("already-completed work was replayed")
				}
			})
		}
	}
}

func TestApplicationScalingTrackingNoChangePreservesNativeCapacity(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("orders")
	f.policy("orders", false, 0)
	// A native operator can change provisioned units after registration. Without
	// enough samples there is no scaling decision and no activity to publish.
	f.exec("UPDATE aws_dynamodb_tables SET read_units=45 WHERE name='orders'")
	f.exec("CREATE TRIGGER no_native_change BEFORE UPDATE OF read_units ON aws_dynamodb_tables BEGIN SELECT RAISE(ABORT,'unexpected adjustment'); END")
	f.run()
	if f.volume("orders") != 45 || f.count("SELECT count(*) FROM aws_app_scaling_activities") != 0 || f.count("SELECT last_minute FROM aws_app_scaling_policies") != f.now.Unix()/60 {
		t.Fatal("no-op policy changed capacity or lost its evaluated minute")
	}
}
