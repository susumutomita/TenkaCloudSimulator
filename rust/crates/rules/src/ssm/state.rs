//! Durable SSM state. A channel resume rotates only ephemeral state.
const QUOTA: i64 = 100;
const MAX_LIFETIME_MS: i64 = 12 * 60 * 60 * 1000;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum State {
    Starting,
    Connected,
    Terminated,
    Failed,
}

/// Only a joined channel has an exit outcome. If cleanup is still pending,
/// the live owner must retain the reservation and retry cleanup later.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Event {
    ChannelReady,
    ExitConfirmed,
    ExitUnconfirmed,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Error {
    InvalidBinding,
    Storage,
    Entropy,
    Quota,
    Occupied,
    NotAcknowledged,
    InvalidTransition,
}

impl State {
    pub fn name(self) -> &'static str {
        match self {
            Self::Starting => "starting",
            Self::Connected => "connected",
            Self::Terminated => "terminated",
            Self::Failed => "failed",
        }
    }
    pub fn transition(self, event: Event) -> Result<Self, Error> {
        match (self, event) {
            (Self::Starting, Event::ChannelReady) => Ok(Self::Connected),
            (Self::Starting | Self::Connected, Event::ExitConfirmed) => Ok(Self::Terminated),
            (Self::Starting | Self::Connected, Event::ExitUnconfirmed) => Ok(Self::Failed),
            _ => Err(Error::InvalidTransition),
        }
    }
}

pub fn deadline(
    now_ms: i64,
    expires_ms: i64,
    owner: &str,
    region: &str,
    stack: &str,
    instance: &str,
) -> Result<i64, Error> {
    if now_ms >= expires_ms
        || owner.is_empty()
        || owner.len() > 79
        || region.is_empty()
        || stack.is_empty()
        || instance.is_empty()
    {
        return Err(Error::InvalidBinding);
    }
    Ok(expires_ms.min(now_ms.saturating_add(MAX_LIFETIME_MS)))
}

pub fn reclaim(count: i64) -> i64 {
    (count - (QUOTA - 1)).max(0)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn deadlines_are_capped_and_expired_bindings_never_start() {
        let end = |expires, owner: &str| {
            deadline(1_000, expires, owner, "us-east-1", "stack", "instance")
        };
        assert_eq!(end(2_001, "owner"), Ok(2_001));
        assert_eq!(end(i64::MAX, "owner"), Ok(43_201_000));
        assert_eq!(end(1_000, "owner"), Err(Error::InvalidBinding));
        assert_eq!(end(2_000, &"a".repeat(80)), Err(Error::InvalidBinding));
        assert_eq!(reclaim(99), 0);
        assert_eq!(reclaim(100), 1);
        assert_eq!(reclaim(104), 5);
    }
}
