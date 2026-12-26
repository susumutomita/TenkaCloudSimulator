package retry

import (
	"testing"
	"time"
)

func TestBackoff(t *testing.T) {
	// The example of maxDoublings in the references of both services.
	for i, want := range []time.Duration{10, 20, 40, 80, 160, 240, 300, 300} {
		if got := (Backoff{10 * time.Second, 300 * time.Second, 3}).After(i + 1); got != want*time.Second {
			t.Errorf("wait %d is %s, want %ds", i+1, got, want)
		}
	}
	if got := (Backoff{Doublings: 5000}).After(4000); got != Least {
		t.Error(got)
	}
	if got := (Backoff{time.Second, time.Hour, 5000}).After(4000); got != time.Hour {
		t.Error(got)
	}
}
