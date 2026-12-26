package material

import (
	"context"
	"errors"
	"testing"

	"github.com/susumutomita/TenkaCloudSimulator/internal/gcp/internal/rest"
)

func TestLine(t *testing.T) {
	l, begun, end, results := NewLine(), make(chan struct{}), make(chan struct{}), make(chan error, maxInLine)
	go func() { results <- l.Do(t.Context(), func() error { close(begun); <-end; return nil }) }()
	<-begun
	for range maxInLine - 1 {
		l.places <- struct{}{} // others that wait
	}
	work := func() error { t.Error("work out of turn"); return nil }
	var refusal *rest.Error
	if err := l.Do(t.Context(), work); !errors.As(err, &refusal) || refusal.Code != 429 {
		t.Error(err)
	}
	<-l.places
	gone, leave := context.WithCancel(t.Context())
	leave()
	if err := l.Do(gone, work); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	close(end)
	if err := <-results; err != nil || len(l.places) != maxInLine-2 || len(l.turn) != 0 {
		t.Error(err, len(l.places), len(l.turn))
	}
}
