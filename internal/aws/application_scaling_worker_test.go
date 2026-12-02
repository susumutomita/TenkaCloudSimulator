package aws

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/cloudwatchmetrics"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

type appWorkerFixture struct {
	t       *testing.T
	db      *sql.DB
	dynamo  *DynamoDBStore
	metrics *cloudwatchmetrics.Store
	worker  *ApplicationScaling
	now     time.Time
}

func newAppWorkerFixture(t *testing.T) *appWorkerFixture {
	t.Helper()
	f := &appWorkerFixture{t: t, now: time.Now().UTC().Truncate(time.Minute).Add(-35 * time.Minute)}
	store, err := core.New(filepath.Join(t.TempDir(), "scaling.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	f.db = store.Database()
	f.db.SetMaxOpenConns(1)
	f.dynamo, err = NewDynamoDBStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	plans, err := NewAutoScalingPlansStore(f.db, f.dynamo)
	if err != nil {
		t.Fatal(err)
	}
	f.worker, err = NewApplicationScaling(f.db, plans, func(context.Context, string) (func(string, string) string, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	f.worker.now = func() time.Time { return f.now }
	f.metrics, err = cloudwatchmetrics.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	return f
}
func (f *appWorkerFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(query, args...); err != nil {
		f.t.Fatal(err)
	}
}
func (f *appWorkerFixture) count(query string, args ...any) int64 {
	f.t.Helper()
	var n int64
	if err := f.db.QueryRow(query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}
func (f *appWorkerFixture) createTable(name string) DynamoDBTable {
	f.t.Helper()
	v, e := f.dynamo.CreateTable(DynamoDBTable{Region: "us-east-1", Name: name, BillingMode: "PROVISIONED", ReadUnits: 10, WriteUnits: 7, KeySchema: []DynamoDBKeyElement{{"id", "HASH"}}, Definitions: map[string]string{"id": "S"}})
	if e != nil {
		f.t.Fatal(e)
	}
	return v
}
func (f *appWorkerFixture) target(name string) {
	f.t.Helper()
	table := f.createTable(name)
	f.exec(`INSERT INTO aws_app_scaling_targets(region,resource,dimension,uid,table_id,min_cap,max_cap,created_ms) VALUES('us-east-1',?,?,?,?,1,40,?)`, "table/"+name, autoScalingReadDimension, name, table.TableID, f.now.UnixMilli())
}
func (f *appWorkerFixture) volume(name string) int64 {
	f.t.Helper()
	table, err := f.dynamo.GetTable("us-east-1", name)
	if err != nil || table.WriteUnits != 7 {
		f.t.Fatal(table, err)
	}
	return table.ReadUnits
}
func (f *appWorkerFixture) run() {
	f.t.Helper()
	if err := f.worker.runAppScalingDue(f.t.Context(), f.now); err != nil {
		f.t.Fatal(err)
	}
}
func (f *appWorkerFixture) policy(name string, disable bool, cooldown int) {
	f.t.Helper()
	config := map[string]any{"TargetValue": 50, "DisableScaleIn": disable, "ScaleInCooldown": cooldown, "ScaleOutCooldown": cooldown, "CustomizedMetricSpecification": map[string]any{"Namespace": "Training/Orders", "MetricName": "Util", "Unit": "Percent", "Statistic": "Average", "Dimensions": []map[string]string{{"Name": "TableName", "Value": name}}}}
	body, e := json.Marshal(config)
	if e != nil {
		f.t.Fatal(e)
	}
	f.exec(`INSERT INTO aws_app_scaling_policies(target_uid,name,uid,config,created_ms,updated_ms) VALUES(?,?,?,?,?,?) ON CONFLICT(target_uid) DO UPDATE SET config=excluded.config,updated_ms=excluded.updated_ms,last_minute=0,last_change_ms=0`, name, "tracking", name+"-policy", string(body), f.now.UnixMilli(), f.now.UnixMilli())
}
func (f *appWorkerFixture) sample(name, unit string, at time.Time, values ...int) {
	f.t.Helper()
	form := url.Values{"Action": {"PutMetricData"}, "Version": {"2010-08-01"}, "Namespace": {"Training/Orders"}}
	for i, v := range values {
		p := fmt.Sprintf("MetricData.member.%d.", i+1)
		form.Set(p+"MetricName", "Util")
		form.Set(p+"Unit", unit)
		form.Set(p+"Timestamp", at.Format(time.RFC3339Nano))
		form.Set(p+"Value", strconv.Itoa(v))
		form.Set(p+"Dimensions.member.1.Name", "TableName")
		form.Set(p+"Dimensions.member.1.Value", name)
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.metrics.ServeQuery(rec, req, "us-east-1", func(string, string) (bool, error) { return true, nil })
	if rec.Code != 200 {
		f.t.Fatal(rec.Code, rec.Body.String())
	}
}
func (f *appWorkerFixture) scheduled(name, action string, at time.Time, lo, hi any) {
	f.t.Helper()
	f.exec(`INSERT INTO aws_app_scaling_schedules(target_uid,name,uid,at_ms,min_cap,max_cap,created_ms) VALUES(?,?,?,?,?,?,?)`, name, action, name+"-"+action, at.UnixMilli(), lo, hi, f.now.UnixMilli())
}

func TestApplicationScalingWorkerClosedAverageAndFreshWindows(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("orders")
	f.policy("orders", false, 121)
	start := f.now
	f.sample("orders", "Percent", start.Add(-time.Minute), 100)
	f.sample("orders", "Percent", start, 80, 120)
	f.sample("orders", "Percent", start.Add(time.Minute), 20, 130)
	f.sample("orders", "Count", start.Add(time.Minute), 900)
	f.sample("other", "Percent", start.Add(time.Minute), 1000)
	f.now = start.Add(time.Minute)
	f.run()
	if v := f.volume("orders"); v != 10 {
		t.Fatalf("used pre-policy or open bucket: %d", v)
	}
	f.now = start.Add(2 * time.Minute)
	f.run()
	if v := f.volume("orders"); v != 15 {
		t.Fatalf("expected ceil(10*75/50), got %d", v)
	}
	f.sample("orders", "Percent", start.Add(time.Minute), 200)
	f.run()
	if f.volume("orders") != 15 {
		t.Fatal("replayed previously closed window")
	}
	for i := 2; i <= 4; i++ {
		f.sample("orders", "Percent", start.Add(time.Duration(i)*time.Minute), 200)
		f.now = start.Add(time.Duration(i+1) * time.Minute)
		f.run()
		if i < 4 && f.volume("orders") != 15 {
			t.Fatal("scale-out cooldown ignored")
		}
	}
	if f.volume("orders") != 40 || f.count("SELECT COUNT(*) FROM aws_app_scaling_activities") != 2 {
		t.Fatal("upper bound or activity count differed")
	}
}

func TestApplicationScalingWorkerScaleInNeedsFifteenConsecutiveMinutes(t *testing.T) {
	for _, disable := range []bool{false, true} {
		t.Run(strconv.FormatBool(disable), func(t *testing.T) {
			f := newAppWorkerFixture(t)
			f.target("orders")
			start := f.now
			f.policy("orders", disable, 0)
			for i := 0; i < 16; i++ {
				if i != 1 {
					f.sample("orders", "Percent", start.Add(time.Duration(i)*time.Minute), 15)
				}
			}
			f.now = start.Add(16 * time.Minute)
			f.run()
			if f.volume("orders") != 10 {
				t.Fatal("accepted a gap among lower datapoints")
			}
			f.sample("orders", "Percent", f.now, 15)
			f.now = f.now.Add(time.Minute)
			f.run()
			want := int64(3)
			if disable {
				want = 10
			}
			if got := f.volume("orders"); got != want {
				t.Fatalf("after 15 periods: %d, want %d", got, want)
			}
		})
	}
}

func TestApplicationScalingWorkerDueGenerationRollbackAndPeerProgress(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("first")
	f.target("second")
	f.scheduled("first", "lower", f.now.Add(time.Minute), 16, nil)
	f.scheduled("second", "lower", f.now.Add(time.Minute), 18, nil)
	f.run()
	if f.volume("second") != 10 {
		t.Fatal("applied schedule before due")
	}
	if _, err := f.dynamo.DeleteTable("us-east-1", "first"); err != nil {
		t.Fatal(err)
	}
	f.createTable("first")
	f.now = f.now.Add(time.Minute)
	f.run()
	if f.count("SELECT COUNT(*) FROM aws_app_scaling_activities WHERE resource='table/first' AND status='Failed'") != 1 {
		t.Fatal("permanently unavailable generation has no failed activity")
	}
	if f.volume("first") != 10 || f.volume("second") != 18 || f.count("SELECT executed FROM aws_app_scaling_schedules WHERE target_uid='first'") != 1 || f.count("SELECT executed FROM aws_app_scaling_schedules WHERE target_uid='second'") != 1 {
		t.Fatal("stale generation applied or blocked a healthy target")
	}
	f.exec("DELETE FROM aws_app_scaling_targets WHERE uid='first'")
	f.scheduled("second", "upper", f.now, nil, 20)
	f.scheduled("second", "lower-again", f.now.Add(time.Second), 19, nil)
	f.now = f.now.Add(time.Second)
	f.exec(`CREATE TRIGGER ignore_schedule BEFORE UPDATE OF executed ON aws_app_scaling_schedules WHEN OLD.name='lower-again' BEGIN SELECT RAISE(IGNORE); END`)
	if err := f.worker.runAppScalingDue(t.Context(), f.now); err == nil {
		t.Fatal("ignored execution marker accepted")
	}
	if f.volume("second") != 18 || f.count("SELECT COUNT(*) FROM aws_app_scaling_activities WHERE status='Successful'") != 1 || f.count("SELECT max_cap FROM aws_app_scaling_targets WHERE uid='second'") != 20 {
		t.Fatal("partial scheduled writes committed")
	}
	f.exec("DROP TRIGGER ignore_schedule")
	f.run()
	f.run()
	if f.volume("second") != 19 || f.count("SELECT COUNT(*) FROM aws_app_scaling_activities WHERE status='Successful'") != 2 || f.count("SELECT max_cap FROM aws_app_scaling_targets WHERE uid='second'") != 20 {
		t.Fatal("fresh retry or one-time action failed")
	}
}

func TestApplicationScalingWorkerCanceledAtLastWrite(t *testing.T) {
	for _, policy := range []bool{false, true} {
		t.Run(strconv.FormatBool(policy), func(t *testing.T) {
			f := newAppWorkerFixture(t)
			f.target("orders")
			table := "aws_app_scaling_schedules"
			if policy {
				f.policy("orders", false, 0)
				f.sample("orders", "Percent", f.now, 80)
				f.sample("orders", "Percent", f.now.Add(time.Minute), 80)
				f.now = f.now.Add(2 * time.Minute)
				table = "aws_app_scaling_policies"
			} else {
				f.scheduled("orders", "now", f.now, 16, 20)
			}
			ctx, release := kmsCancelDeletionAfter(t, f.db, sqlite3.AUTH_UPDATE, table, 1)
			if err := f.worker.runAppScalingDue(ctx, f.now); err == nil || ctx.Err() == nil {
				t.Fatal("canceled operation completed", err)
			}
			release()
			if f.volume("orders") != 10 || f.count("SELECT COUNT(*) FROM aws_app_scaling_activities") != 0 {
				t.Fatal("canceled capacity or activity committed")
			}
			if policy {
				if f.count("SELECT last_minute FROM aws_app_scaling_policies") != 0 {
					t.Fatal("canceled policy marked evaluated")
				}
			} else if f.count("SELECT executed FROM aws_app_scaling_schedules") != 0 {
				t.Fatal("canceled schedule marked executed")
			}
			f.run()
			if f.volume("orders") != 16 || f.count("SELECT COUNT(*) FROM aws_app_scaling_activities") != 1 {
				t.Fatal("uncanceled retry failed")
			}
		})
	}
}

func TestApplicationScalingWorkerRecoverDueOnceOnStartup(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("orders")
	f.scheduled("orders", "due", f.now, 12, 15)
	f.scheduled("orders", "future", f.now.Add(time.Minute), 13, 16)
	// A process starting with an already-due action must not need an API read
	// to deliver it. Stop the real worker as soon as the committed row is visible.
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	done := make(chan struct{})
	go func() { defer close(done); f.worker.Run(ctx) }()
	for f.count("SELECT executed FROM aws_app_scaling_schedules WHERE name='due'") == 0 {
		select {
		case <-ctx.Done():
			t.Fatal("startup did not execute durable action")
		case <-time.After(5 * time.Millisecond):
		}
	}
	stop()
	<-done
	if f.volume("orders") != 12 || f.count("SELECT executed FROM aws_app_scaling_schedules WHERE name='future'") != 0 {
		t.Fatal("startup ran future work")
	}
	f.run()
	if f.count("SELECT COUNT(*) FROM aws_app_scaling_activities") != 1 {
		t.Fatal("duplicate activity after worker restart")
	}
}

func TestApplicationScalingWorkerPolicyUpdateEstablishesNewObservationCutoff(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("orders")
	f.policy("orders", false, 0)
	start := f.now
	f.sample("orders", "Percent", start, 80)
	f.sample("orders", "Percent", start.Add(time.Minute), 80)
	f.now = start.Add(2 * time.Minute)
	f.policy("orders", false, 0)
	f.run()
	if f.volume("orders") != 10 {
		t.Fatal("new policy adopted earlier datapoints")
	}
	f.sample("orders", "Percent", f.now, 50)
	f.sample("orders", "Percent", f.now, 110)
	f.sample("orders", "Percent", f.now.Add(time.Minute), 50)
	f.now = f.now.Add(2 * time.Minute)
	f.run()
	if f.volume("orders") != 10 {
		t.Fatal("equality triggered scale-out")
	}
	f.sample("orders", "Percent", f.now, 95)
	f.sample("orders", "Percent", f.now.Add(time.Minute), 93)
	f.now = f.now.Add(2 * time.Minute)
	f.run()
	if f.volume("orders") != 19 {
		t.Fatal("new policy did not use fresh observations with conservative rounding")
	}
}

func TestApplicationScalingWorkerIndependentScaleInCooldownAndLowerBound(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("orders")
	start := f.now
	f.policy("orders", false, 0)
	// last_change_ms records the physical activity. The incoming direction's
	// cooldown applies even if the opposite cooldown has already expired.
	f.exec(`UPDATE aws_app_scaling_policies SET config=json_set(config,'$.ScaleInCooldown',180),last_change_ms=?`, start.Add(14*time.Minute).UnixMilli())
	for i := 0; i < 17; i++ {
		f.sample("orders", "Percent", start.Add(time.Duration(i)*time.Minute), 0)
	}
	f.now = start.Add(15 * time.Minute)
	f.run()
	if f.volume("orders") != 10 {
		t.Fatal("scale-in ignored cooldown")
	}
	f.now = start.Add(17 * time.Minute)
	f.run()
	if f.volume("orders") != 1 {
		t.Fatal("zero utilization failed to clamp to minimum")
	}
}

func TestApplicationScalingWorkerSeparatelySettlesOverdueActions(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("orders")
	f.policy("orders", false, 0)
	start := f.now
	f.scheduled("orders", "first-max", start.Add(time.Second), nil, 4)
	f.scheduled("orders", "conflicting-min", start.Add(2*time.Second), 9, nil)
	f.scheduled("orders", "last-range", start.Add(3*time.Second), 2, 3)
	f.sample("orders", "Percent", start, 90)
	f.sample("orders", "Percent", start.Add(time.Minute), 90)
	f.now = start.Add(2 * time.Minute)
	f.run()
	f.run()
	if f.volume("orders") != 3 || f.count("SELECT min_cap FROM aws_app_scaling_targets WHERE uid='orders'") != 2 || f.count("SELECT max_cap FROM aws_app_scaling_targets WHERE uid='orders'") != 3 {
		t.Fatal("a contradictory action blocked a valid sibling")
	}
	if f.count("SELECT SUM(executed) FROM aws_app_scaling_schedules") != 3 || f.count("SELECT COUNT(*) FROM aws_app_scaling_activities") != 3 || f.count("SELECT count(*) FROM aws_app_scaling_activities WHERE cause='Scheduled action conflicting-min' AND status='Failed' AND description LIKE '%minimum 9%maximum 4%'") != 1 {
		t.Fatal("missing or duplicate terminal action status")
	}
	if f.count("SELECT last_minute FROM aws_app_scaling_policies") != f.now.Unix()/60 {
		t.Fatal("policy evaluation stalled")
	}
}

func TestApplicationScalingWorkerPendingFailedReceiptCannotReverseChronology(t *testing.T) {
	f := newAppWorkerFixture(t)
	f.target("aaa")
	f.target("bbb")
	now := f.now
	f.scheduled("aaa", "first-max", now.Add(time.Second), nil, 4)
	f.scheduled("aaa", "conflict", now.Add(2*time.Second), 9, nil)
	f.scheduled("aaa", "next", now.Add(3*time.Second), 2, 3)
	f.scheduled("bbb", "other", now, 20, 24)
	f.now = now.Add(time.Minute)
	f.exec(`CREATE TRIGGER ignore_failed BEFORE INSERT ON aws_app_scaling_activities WHEN NEW.status='Failed' BEGIN SELECT RAISE(IGNORE); END`)
	if err := f.worker.runAppScalingDue(t.Context(), f.now); err == nil {
		t.Fatal("ignored failed receipt was acknowledged")
	}
	if f.volume("aaa") != 4 || f.volume("bbb") != 20 || f.count("SELECT SUM(executed) FROM aws_app_scaling_schedules WHERE target_uid='aaa'") != 1 || f.count("SELECT COUNT(*) FROM aws_app_scaling_activities WHERE status='Failed'") != 0 {
		t.Fatal("prior commit, pending FIFO barrier, or peer progress broken")
	}
	f.exec("DROP TRIGGER ignore_failed")
	f.run()
	f.run()
	if f.volume("aaa") != 3 || f.count("SELECT count(*) FROM aws_app_scaling_activities WHERE status='Failed'") != 1 || f.count("SELECT SUM(executed) FROM aws_app_scaling_schedules") != 4 {
		t.Fatal("retry failed to settle each action exactly once")
	}
}
