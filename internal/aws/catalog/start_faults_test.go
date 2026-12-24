package catalog

import (
	"errors"
	"testing"
)

// TestStartReportsEveryStorageFault fails each statement of the start once on
// the state that the failed starts before it left.
func TestStartReportsEveryStorageFault(t *testing.T) {
	h := newHarness(t)
	for _, service := range Services() {
		for fault := "storage"; fault != ""; {
			var err error
			fault = h.faults.fresh(func() { _, err = New(h.db, h.engine.cfg, []*Service{service}) })
			if fault == "storage" && !errors.Is(err, errInjectedStorage) || fault == "" && err != nil {
				t.Fatalf("the start of %s with the fault %q: %v", service.Model, fault, err)
			}
		}
	}
}
