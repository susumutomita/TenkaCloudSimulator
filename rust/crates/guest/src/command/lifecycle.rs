//! Transitions operate only on the current job and an explicit time sample.
//! RPCs and scheduling are confined to the adapter in command.rs.
use super::*;

pub(super) struct Job {
    pub snapshot: Snapshot,
    handle: Option<qga::Handle>,
    polling: bool,
    next_poll: Option<Instant>,
    abort: Option<Reason>,
}
pub(super) enum Poll {
    Return(Observation),
    Call(qga::Handle, Instant),
}

impl Job {
    pub fn new(deadline: Instant) -> Self {
        Self {
            snapshot: Snapshot {
                state: State::Starting,
                deadline,
                result: qga::Status::default(),
                cleanup_required: false,
                reason: Reason::None,
                polls: 0,
            },
            handle: None,
            polling: false,
            next_poll: None,
            abort: None,
        }
    }
    pub fn observe(&self, error: Option<Error>) -> Observation {
        Observation {
            snapshot: self.snapshot.clone(),
            error,
        }
    }
    pub fn quarantined(&self) -> bool {
        self.abort.is_some()
            || self.snapshot.state == State::Uncertain
            || (self.snapshot.state == State::Rejected && self.snapshot.reason != Reason::None)
    }
    pub fn cancel(&mut self, reason: Reason) {
        match self.snapshot.state {
            State::Starting => {
                // An in-flight start may still be classified as proven unsent.
                self.abort.get_or_insert(reason);
            }
            State::Accepted => self.uncertain(reason),
            _ => {}
        }
    }
    pub fn uncertain(&mut self, reason: Reason) {
        if matches!(self.snapshot.state, State::Starting | State::Accepted) {
            self.snapshot.state = State::Uncertain;
            self.snapshot.reason = self.abort.unwrap_or(reason);
            self.snapshot.cleanup_required = true;
        }
    }
    pub fn started(&mut self, now: Instant, result: qga::Result<qga::Handle>) -> Observation {
        let expired = now >= self.snapshot.deadline;
        let error = match result {
            Ok(handle) if self.abort.is_none() && !expired => {
                self.handle = Some(handle);
                self.snapshot.state = State::Accepted;
                None
            }
            Ok(_) => {
                self.uncertain(Reason::DeadlineExpired);
                Some(Error::cleanup(None))
            }
            Err(e @ qga::Error::StartUncertain(_)) => {
                self.uncertain(if expired {
                    Reason::DeadlineExpired
                } else {
                    Reason::ControlLost
                });
                Some(Error::cleanup(Some(Error::Client(e))))
            }
            Err(e) => {
                self.snapshot.state = State::Rejected;
                if self.abort.is_some()
                    || !matches!(e, qga::Error::Remote { .. } | qga::Error::InvalidCommand)
                {
                    self.snapshot.reason = self.abort.unwrap_or(Reason::ControlLost);
                }
                Some(Error::Client(e))
            }
        };
        self.observe(error)
    }
    pub fn begin_poll(&mut self, now: Instant) -> Poll {
        let error = if self.snapshot.state != State::Accepted {
            self.snapshot.cleanup_required.then(|| Error::cleanup(None))
        } else if self.polling {
            Some(Error::Busy)
        } else if now >= self.snapshot.deadline {
            self.uncertain(Reason::DeadlineExpired);
            Some(Error::cleanup(None))
        } else if self.snapshot.polls == MAX_POLLS {
            self.uncertain(Reason::PollBudgetExhausted);
            Some(Error::cleanup(Some(Error::PollLimit)))
        } else if self.next_poll.is_some_and(|d| now < d) {
            Some(Error::PollTooSoon)
        } else {
            self.snapshot.polls += 1;
            self.next_poll = Some(now + MIN_POLL_INTERVAL);
            self.polling = true;
            return Poll::Call(
                self.handle.as_ref().expect("accepted QGA handle").clone(),
                self.snapshot.deadline,
            );
        };
        Poll::Return(self.observe(error))
    }
    pub fn polled(&mut self, now: Instant, result: qga::Result<qga::Status>) -> Observation {
        self.polling = false;
        if self.snapshot.state == State::Uncertain || now >= self.snapshot.deadline {
            self.uncertain(Reason::DeadlineExpired);
            return self.observe(Some(Error::cleanup(result.err().map(Error::Client))));
        }
        let error = match result {
            Ok(status) => {
                if status.exited {
                    self.snapshot.state = State::Exited;
                    self.snapshot.result = status;
                }
                None
            }
            Err(e @ qga::Error::OutputTruncated) => {
                self.snapshot.state = State::OutputUnavailable;
                Some(Error::Client(e))
            }
            Err(e) => {
                self.uncertain(Reason::ControlLost);
                Some(Error::cleanup(Some(Error::Client(e))))
            }
        };
        self.observe(error)
    }
}
