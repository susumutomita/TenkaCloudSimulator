package catalog

import (
	"testing"
	"time"
)

// Nobody accepts a request after its 7 days, and an accepted one never expires.
func TestEC2PeeringRequestExpires(t *testing.T) {
	made := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := row{ID: "pcx-0123456789abcdef0", Document: map[string]any{}}
	peeringBecomes(&r, peeringPending, "")
	r.Document["ExpirationTime"] = made.Add(peeringLifetime).Format(time.RFC3339Nano)
	if peeringAt(r.Document, made.Add(peeringLifetime-time.Second)); peeringAwaits(r) != nil {
		t.Fatal("the request expired early", r.Document)
	}
	if peeringAt(r.Document, made.Add(peeringLifetime)); peeringStatus(r) != "expired" || peeringAwaits(r) == nil {
		t.Fatal("the request did not expire", r.Document)
	}
	peeringBecomes(&r, peeringActive, "")
	if peeringAt(r.Document, made.AddDate(1, 0, 0)); peeringStatus(r) != peeringActive {
		t.Fatal("an accepted connection expired", r.Document)
	}
}
