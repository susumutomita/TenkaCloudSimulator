package aws

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/ncruces/go-sqlite3"
	sqlitedriver "github.com/ncruces/go-sqlite3/driver"
	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
)

// Keep database/sql's asynchronous notification pending while the original HTTP
// request is already cancelled. Observe the real write through SQLite's trigger.
type appScalingDelayedContext struct {
	context.Context
	source  context.Context
	deliver <-chan struct{}
}

func (c appScalingDelayedContext) Done() <-chan struct{} { return c.source.Done() }
func (c appScalingDelayedContext) Err() error            { return c.source.Err() }
func (c appScalingDelayedContext) AfterFunc(f func()) func() bool {
	return context.AfterFunc(c.source, func() { <-c.deliver; f() })
}
func TestApplicationScalingCanceledPublicationAtLastWrite(t *testing.T) {
	cases := []struct {
		op, point   string
		countBefore int
	}{
		{"RegisterScalableTarget", "AFTER INSERT ON aws_app_scaling_activities", 0},
		{"PutScalingPolicy", "AFTER INSERT ON aws_app_scaling_policies", 0},
		{"PutScheduledAction", "AFTER INSERT ON aws_app_scaling_schedules", 0},
		{"DeleteScalingPolicy", "AFTER DELETE ON aws_app_scaling_policies", 1},
		{"DeleteScheduledAction", "AFTER DELETE ON aws_app_scaling_schedules", 1},
		{"DeregisterScalableTarget", "AFTER DELETE ON aws_app_scaling_targets", 1},
	}
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			h := newScalingFixture(t)
			db := h.legacy.db.Database()
			bounds := map[string]any{"MinCapacity": int64(5), "MaxCapacity": int64(10)}
			policy := appScalingTestPolicy("load")
			schedule := map[string]any{"ScheduledActionName": "tomorrow", "Schedule": "at(" + h.legacy.clock.Add(24*time.Hour).UTC().Format(appScalingClock) + ")", "ScalableTargetAction": map[string]any{"MinCapacity": int64(6)}}
			q := maps.Clone(h.input)
			table := "aws_app_scaling_targets"
			if tc.op != "RegisterScalableTarget" {
				h.mutate(t, "RegisterScalableTarget", "", bounds)
			}
			switch tc.op {
			case "RegisterScalableTarget":
				maps.Copy(q, bounds)
			case "PutScalingPolicy":
				maps.Copy(q, policy)
				table = "aws_app_scaling_policies"
			case "PutScheduledAction":
				maps.Copy(q, schedule)
				table = "aws_app_scaling_schedules"
			case "DeleteScalingPolicy":
				h.mutate(t, "PutScalingPolicy", "", policy)
				q["PolicyName"] = "load"
				table = "aws_app_scaling_policies"
			case "DeleteScheduledAction":
				h.mutate(t, "PutScheduledAction", "", schedule)
				q["ScheduledActionName"] = "tomorrow"
				table = "aws_app_scaling_schedules"
			case "DeregisterScalableTarget":
				h.mutate(t, "PutScalingPolicy", "", policy)
				h.mutate(t, "PutScheduledAction", "", schedule)
			}
			source, cancel := context.WithCancel(t.Context())
			defer cancel()
			deliver := make(chan struct{})
			defer close(deliver)
			ctx := appScalingDelayedContext{t.Context(), source, deliver}
			conn, err := db.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			err = conn.Raw(func(raw any) error {
				return raw.(sqlitedriver.Conn).Raw().CreateFunction("cancel_scaling_request", 0, 0, func(fn sqlite3.Context, _ ...sqlite3.Value) { calls++; cancel(); fn.ResultNull() })
			})
			if closeErr := conn.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
			if _, err = db.Exec("CREATE TEMP TRIGGER witness " + tc.point + " BEGIN SELECT cancel_scaling_request(); END"); err != nil {
				t.Fatal(err)
			}
			_, _, err = h.app.Invoke(ctx, core.Administrator, "us-east-1", tc.op, q)
			if calls != 1 || !errors.Is(err, context.Canceled) {
				t.Fatalf("%s writes=%d err=%v", tc.op, calls, err)
			}
			var got int
			if err = db.QueryRow("SELECT count(*) FROM " + table).Scan(&got); err != nil || got != tc.countBefore {
				t.Fatal(got, err)
			}
			if tc.op == "RegisterScalableTarget" {
				if r, w := h.legacy.units(t, "us-east-1", "orders"); r != 3 || w != 6 {
					t.Fatal(r, w)
				}
			}
			if tc.op == "DeregisterScalableTarget" {
				for _, child := range []string{"aws_app_scaling_policies", "aws_app_scaling_schedules"} {
					if err = db.QueryRow("SELECT count(*) FROM " + child).Scan(&got); err != nil || got != 1 {
						t.Fatal(child, got, err)
					}
				}
			}
			if _, err = db.Exec(`DROP TRIGGER witness`); err != nil {
				t.Fatal(err)
			}
			h.callAs(t, core.Administrator, tc.op, "", q)
			if err = db.QueryRow("SELECT count(*) FROM " + table).Scan(&got); err != nil || got == tc.countBefore {
				t.Fatalf("fresh retry did not publish once: %d, %v", got, err)
			}
		})
	}
}
