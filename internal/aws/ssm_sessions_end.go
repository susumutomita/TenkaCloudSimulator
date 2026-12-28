package aws

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	ssmSessionQuota = 100
	// The owner of a session may come back with ResumeSession, for example after
	// a page reload. After this time another participant may use the instance.
	ssmSessionReturnTime = 10 * time.Second
	// How long the end of a session waits for the guest to confirm it.
	ssmSessionExitTime = 5 * time.Second
)

// ErrSSMSessionBusy refuses a session while another one is in use on the instance.
var ErrSSMSessionBusy error = ssmFailure{"TargetNotConnected", "Another session is open on this instance. The local relay serves one session at a time. Close it, then start again."}

// admit reserves the instance for entry. AWS allows several sessions on one
// instance. The relay in the guest has one channel, so an earlier session that
// nobody uses any more is ended first, and one in use keeps the instance.
func (s *SSMSessionStore) admit(entry *ssmLiveSession) error {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return fmt.Errorf("session store shutting down")
		}
		s.forgetOldest()
		full := len(s.entries) >= ssmSessionQuota
		var earlier *ssmLiveSession
		for _, other := range s.entries {
			if other.target == entry.target && !other.over() || full && other.ended() {
				earlier = other
				break
			}
		}
		if earlier == nil {
			defer s.mu.Unlock()
			if full {
				return fmt.Errorf("local session quota reached")
			}
			s.entries[entry.id] = entry
			return nil
		}
		s.mu.Unlock()
		if !earlier.giveWay(entry.owner, time.Now()) {
			return ErrSSMSessionBusy
		}
		if err := s.end(earlier); err != nil {
			return err
		}
	}
}

// forgetOldest drops the oldest session that is over once the quota is reached.
func (s *SSMSessionStore) forgetOldest() {
	if len(s.entries) < ssmSessionQuota {
		return
	}
	var oldest *ssmLiveSession
	for _, e := range s.entries {
		if e.over() && (oldest == nil || e.deadline.Before(oldest.deadline)) {
			oldest = e
		}
	}
	if oldest != nil {
		delete(s.entries, oldest.id)
	}
}

// over reports that this side of the channel is closed and joined. The state is
// "terminated" if the guest confirmed the end of the shell, otherwise "failed".
func (e *ssmLiveSession) over() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state == "terminated" || e.state == "failed"
}

// ended reports a shell that is over, for example after exit, and that no new
// session on its instance has finished yet.
func (e *ssmLiveSession) ended() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state == "connected" && e.driver != nil && !e.driver.Active()
}

// giveWay closes the session for a new one of caller, unless it is still in use.
func (e *ssmLiveSession) giveWay(caller ssmSessionCaller, now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch e.state {
	case "terminated", "failed": // It ended while the caller looked at it.
		return true
	case "closing": // An earlier end left the channel open.
	case "connected":
		// A shell that ended itself, reached its time limit or failed is over.
		returning := !caller.owns(e.owner) && now.Sub(e.detachedAt) < ssmSessionReturnTime
		if e.driver.Active() && (e.attached || returning) {
			return false
		}
	default:
		return false
	}
	e.close()
	return true
}

// close ends the admission of data channels. The caller holds e.mu.
func (e *ssmLiveSession) close() {
	e.state = "closing"
	e.revokeChannel()
}

// revokeChannel detaches the data channel and its token. The caller holds e.mu.
func (e *ssmLiveSession) revokeChannel() {
	e.tokenUsed = true
	e.generation++
	if e.attached {
		e.attached, e.detachedAt = false, time.Now()
	}
	if e.channelCancel != nil {
		e.channelCancel()
	}
}

// end finishes a closed session without a request of its owner. The guest may
// fail to confirm the exit: its relay ends the shell when the channel closes, and
// the backend opens the next channel only to a newly started relay.
func (s *SSMSessionStore) end(e *ssmLiveSession) error {
	if err := s.finish(context.Background(), e); err != nil && !e.over() {
		return err
	}
	return nil
}

// finish asks the guest to end the shell, closes the channel, joins its reader
// and records the outcome. Its error reports an exit that the guest did not
// confirm, or a channel that is not closed; only the latter keeps the session.
func (s *SSMSessionStore) finish(ctx context.Context, e *ssmLiveSession) error {
	e.channelGate.Lock() // The canceled reader of the data channel has left.
	defer e.channelGate.Unlock()
	e.mu.Lock()
	driver, state := e.driver, e.state
	e.mu.Unlock()
	switch state { // Someone else finished it first.
	case "terminated":
		return nil
	case "failed":
		return fmt.Errorf("the guest did not confirm the end of the session")
	}
	outcome := "failed"
	exit := fmt.Errorf("session has no actual guest channel")
	if driver != nil {
		ask, stop := context.WithTimeout(ctx, ssmSessionExitTime)
		if exit = driver.Terminate(ask); exit == nil {
			outcome = "terminated"
		}
		stop()
	}
	e.cancelLifetime()
	// The caller may have gone. What follows is local and does not wait for the guest.
	local, cancel := context.WithTimeout(context.WithoutCancel(ctx), ssmSessionExitTime)
	defer cancel()
	if driver != nil {
		driver.Revoke()
		if err := driver.WaitCleanup(local); err != nil {
			return errors.Join(exit, err)
		}
	}
	if err := s.settle(local, e, outcome); err != nil {
		return errors.Join(exit, err)
	}
	return exit
}

// settle records how a session ended.
func (s *SSMSessionStore) settle(ctx context.Context, e *ssmLiveSession, outcome string) error {
	var from string
	if err := s.db.QueryRowContext(ctx, `SELECT state FROM aws_ssm_sessions WHERE id=?`, e.id).Scan(&from); err != nil {
		return err
	}
	if err := s.transition(ctx, e, from, outcome); err != nil {
		return err
	}
	e.mu.Lock()
	e.state = outcome
	e.mu.Unlock()
	return nil
}
