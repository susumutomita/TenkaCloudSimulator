// Package retry holds the waits between attempts, which Cloud Tasks and Cloud
// Scheduler describe in the same words.
package retry

import (
	"math"
	"time"
)

// Backoff is the wait after an attempt that failed. It begins at Min, doubles
// Doublings times and then grows by the same amount each time, up to Max.
type Backoff struct {
	Min, Max  time.Duration
	Doublings int
}

// Least is the shortest wait. A resource without a backoff leaves room for
// other work with it.
const Least = 100 * time.Millisecond

// After is the wait after so many attempts.
func (b Backoff) After(attempts int) time.Duration {
	steps := math.Pow(2, float64(min(attempts-1, b.Doublings))) * float64(max(attempts-b.Doublings, 1))
	return max(time.Duration(min(steps*float64(max(b.Min, 1)), float64(b.Max))), Least)
}
