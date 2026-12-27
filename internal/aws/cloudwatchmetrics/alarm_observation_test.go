package cloudwatchmetrics

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestAlarmInvestigationIsReadOnly(t *testing.T) {
	s, _ := testStore(t, "")
	now := time.Date(2026, 11, 28, 12, 0, 30, 0, time.UTC)
	s.now = func() time.Time { return now }
	const region = "us-east-1"
	alarmServe(t, s, region, "PutMetricAlarm", alarmWire("latency"), func(string, string) bool { return true }, 200)
	// A point in the current minute has no effect until the next minute starts.
	if err := s.put(t.Context(), region, "Training", []sample{observation(now, 11)}, now); err != nil {
		t.Fatal(err)
	}
	before := alarmFrame(t, s.db)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, d := range []time.Duration{0, time.Minute, 2 * time.Minute} {
		o, err := ObserveAlarm(t.Context(), tx, region, "latency", now.Add(d))
		if err != nil {
			t.Fatal(err)
		}
		if d == time.Minute {
			if o.State != "ALARM" || o.SampleCount != 1 || o.Value == nil || *o.Value != 11 || !o.Start.Equal(now.Truncate(time.Minute)) {
				t.Fatal(o)
			}
		} else if o.State != "INSUFFICIENT_DATA" || o.SampleCount != 0 || o.Value != nil {
			t.Fatal(o)
		}
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	for _, ctx := range []context.Context{canceled, expired} {
		if _, err := ObserveAlarm(ctx, tx, region, "latency", now); !errors.Is(err, ctx.Err()) {
			t.Fatalf("got %v, want %v", err, ctx.Err())
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, alarmFrame(t, s.db)) {
		t.Fatal("observing changed alarm state or metric samples")
	}
}
