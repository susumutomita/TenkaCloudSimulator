package aws

import (
	"context"
	"errors"
	"fmt"
)

// Shutdown is a trusted host lifecycle boundary, not a synthetic participant
// TerminateSession request. The VM owner must still perform its own teardown.
// An error retains unknown guest/transport cleanup debt; callers must not turn
// it into a successful termination receipt or close SQLite before recording it.
func (s *SSMSessionStore) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	entries := make([]*ssmLiveSession, 0, len(s.entries))
	for _, e := range s.entries {
		if !e.over() {
			entries = append(entries, e)
		}
	}
	s.mu.Unlock()
	for _, e := range entries {
		e.mu.Lock()
		e.state = "shutdown"
		e.tokenUsed = true
		e.generation++
		if e.channelCancel != nil {
			e.channelCancel()
		}
		e.mu.Unlock()
	}
	var failures []error
	for _, e := range entries {
		// Cancelled consumers release the gate; no new data-channel admission is
		// possible after marking every entry shutdown.
		joined := make(chan struct{})
		go func() { e.channelGate.Lock(); e.channelGate.Unlock(); close(joined) }()
		select {
		case <-joined:
		case <-ctx.Done():
			failures = append(failures, fmt.Errorf("session %s consumer join: %w", e.id, ctx.Err()))
			e.cancelLifetime()
			continue
		}
		e.mu.Lock()
		driver := e.driver
		e.mu.Unlock()
		if driver == nil {
			e.cancelLifetime()
			failures = append(failures, fmt.Errorf("session %s has no guest exit receipt", e.id))
			continue
		}
		// A shell that ended before the shutdown leaves only this side to close.
		active := driver.Active()
		outcome := "terminated"
		if err := driver.Terminate(ctx); err != nil {
			outcome = "failed"
			if active {
				failures = append(failures, fmt.Errorf("session %s guest exit: %w", e.id, err))
			}
		}
		e.cancelLifetime()
		driver.Revoke() // WaitCleanup below reports the exact bounded outcome.
		if err := driver.WaitCleanup(ctx); err != nil {
			failures = append(failures, fmt.Errorf("session %s transport cleanup: %w", e.id, err))
			continue
		}
		if err := s.settle(ctx, e, outcome); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
