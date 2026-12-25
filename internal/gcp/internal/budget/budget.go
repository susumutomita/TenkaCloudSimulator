// Package budget bounds what one request may do with the data of a user, so
// that it ends long before the server gives up its reply.
package budget

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// The bounds of every request that uses this package. A unit of work is about
// one byte of JSON that is read, or 16 bytes that are compared.
const (
	Work    = 256 << 20
	Time    = 10 * time.Second
	maxWait = 10 * time.Second
	glance  = 1 << 20 // the work between two looks at the clock
)

// Budget is what a request may still do.
type Budget struct {
	Context     context.Context // is done when the time is over or the client gone
	left, since int
	err         error // why the work ended early
}

func New(ctx context.Context) (*Budget, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, Time)
	return &Budget{Context: ctx, left: Work}, cancel
}

// Spend pays for work, before or just after it is done. Once it refuses, it
// always does, so a caller in the middle of a sort can look at Err later.
func (b *Budget) Spend(units int) error {
	if b.err != nil {
		return b.err
	}
	b.left -= units
	if b.since += units; b.left < 0 {
		b.err = rest.Exhausted("The request reads or compares more data than the simulator allows for one request. Narrow it with a filter or a smaller range.")
	} else if b.since >= glance {
		b.since = 0
		b.err = b.Over(b.Context.Err())
	}
	return b.err
}

func (b *Budget) Err() error { return b.err }

// Over tells the client when an error comes from the end of its time.
func (b *Budget) Over(err error) error {
	if err != nil && errors.Is(b.Context.Err(), context.DeadlineExceeded) {
		return &rest.Error{Code: http.StatusGatewayTimeout, Status: "DEADLINE_EXCEEDED", Message: "The request took longer than the 10 seconds that the simulator allows."}
	}
	return err
}

// Turn lets a few requests at a time do the work that it stands for.
type Turn chan struct{}

// Take waits for a turn, much shorter than the time that the server has for a
// reply. The caller gives the turn back by calling the function.
func (t Turn) Take(ctx context.Context) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	select {
	case t <- struct{}{}:
		return func() { <-t }, nil
	case <-ctx.Done():
		return nil, &rest.Error{Code: http.StatusServiceUnavailable, Status: "UNAVAILABLE", Message: "Other requests of the simulator are still running. Try again."}
	}
}
