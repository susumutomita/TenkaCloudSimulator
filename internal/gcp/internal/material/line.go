package material

import (
	"context"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

// Line lets one caller at a time make an RSA key, which takes a processor for
// seconds, and a few wait. With more, or with one that has gone away, a key
// would be made of which nobody reads the reply.
type Line struct{ places, turn chan struct{} }

const maxInLine = 5 // with the one whose turn it is

func NewLine() Line { return Line{make(chan struct{}, maxInLine), make(chan struct{}, 1)} }

// Do runs work when its turn comes.
func (l Line) Do(ctx context.Context, work func() error) error {
	select {
	case l.places <- struct{}{}:
		defer func() { <-l.places }()
	default:
		return rest.Exhausted("The simulator makes one RSA key at a time, and %d requests wait for one. Try again.", maxInLine)
	}
	select {
	case l.turn <- struct{}{}:
		defer func() { <-l.turn }()
		return work()
	case <-ctx.Done():
		return ctx.Err()
	}
}
