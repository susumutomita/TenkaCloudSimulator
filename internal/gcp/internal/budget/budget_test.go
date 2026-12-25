package budget

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestWorkIsBounded runs out of each part of the budget.
func TestWorkIsBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	b, done := New(ctx)
	defer done()
	if err := b.Spend(Work - 1); err != nil {
		t.Fatal(err)
	}
	if err := b.Spend(2); err == nil || b.Spend(0) != err {
		t.Error("the work has no end", err)
	}
	b, done = New(ctx)
	defer done()
	cancel()
	if err := b.Spend(glance); err != context.Canceled {
		t.Error("a request whose client is gone still works", err)
	}
	b, done = New(context.Background())
	defer done()
	b.Context, done = context.WithTimeout(context.Background(), time.Nanosecond)
	defer done()
	<-b.Context.Done()
	if err := b.Spend(glance); err == nil || !strings.Contains(err.Error(), "10 seconds") {
		t.Error("the time has no end", err)
	}
	busy := make(Turn, 1)
	release, err := busy.Take(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := busy.Take(ctx); err == nil {
		t.Error("two at a time")
	}
	release()
	if _, err := busy.Take(context.Background()); err != nil {
		t.Error(err)
	}
}
