//! Who may use the one shell of an instance, and for how long. AWS allows
//! several sessions on an instance. The relay in the guest has one channel.
use crate::parameters::{Failure, Result};
use alloc::{format, string::String};

/// Sessions that one simulator remembers.
pub const QUOTA: usize = 100;
/// The owner of a session may come back to it, for example after a reload of
/// the page. After this time another participant may use the instance.
pub const RETURN_MS: u64 = 10_000;
/// A token opens one data channel, and only soon.
pub const TOKEN_MS: u64 = 60_000;
pub const OPEN_CHANNEL: &str = "ssmmessages:OpenDataChannel";
const DOCUMENT: &str = "SSM-SessionManagerRunShell";

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Phase {
    Starting,
    Connected,
    /// Its owner asked for a new token. The old channel is on its way out.
    Resuming,
    /// It has to end, but the guest or this side has not finished with it.
    Closing,
    /// The simulator ends.
    Shutdown,
    /// The guest confirmed the end of the shell.
    Terminated,
    /// The channel is closed, but the guest did not confirm the end.
    Failed,
}
impl Phase {
    pub fn over(self) -> bool {
        matches!(self, Self::Terminated | Self::Failed)
    }
}

/// The session that has the instance while somebody asks for a new one.
pub struct Use {
    pub phase: Phase,
    /// The shell in the guest still runs.
    pub active: bool,
    /// A page or an SDK client holds the data channel.
    pub attached: bool,
    /// How long nobody has held it.
    pub detached_ms: u64,
    /// The one who asks also owns this session.
    pub same_owner: bool,
}

#[derive(Debug, PartialEq, Eq)]
pub enum Turn {
    Free,
    /// End that session first.
    Close,
    Busy,
}

pub fn turn(u: &Use) -> Turn {
    match u.phase {
        Phase::Terminated | Phase::Failed => Turn::Free,
        Phase::Closing => Turn::Close,
        Phase::Connected => {
            let returning = !u.same_owner && u.detached_ms < RETURN_MS;
            if u.active && (u.attached || returning) {
                Turn::Busy
            } else {
                Turn::Close
            }
        }
        Phase::Starting | Phase::Resuming | Phase::Shutdown => Turn::Busy,
    }
}

pub fn document(name: &str) -> Result<()> {
    if name.is_empty() || name == DOCUMENT {
        return Ok(());
    }
    Err(Failure::new(
        "InvalidDocument",
        "Only the local shell session document is supported.",
    ))
}

pub type Permission = (&'static str, String);
pub fn start(region: &str, instance: &str) -> [Permission; 2] {
    let action = "ssm:StartSession";
    [
        (
            action,
            format!("arn:aws:ec2:{region}:000000000000:instance/{instance}"),
        ),
        (action, format!("arn:aws:ssm:{region}::document/{DOCUMENT}")),
    ]
}
pub fn on(action: &'static str, region: &str, session: &str) -> Permission {
    (
        action,
        format!("arn:aws:ssm:{region}:000000000000:session/{session}"),
    )
}

pub fn busy() -> Failure {
    Failure::new(
        "TargetNotConnected",
        "Another session is open on this instance. The local relay serves one session at a time. Close it, then start again.",
    )
}
pub fn unavailable() -> Failure {
    Failure::new(
        "TargetNotConnected",
        "No retained interactive guest target.",
    )
}
pub fn foreign() -> Failure {
    Failure::denied("The session is not owned by this participant credential.")
}
pub fn refused() -> Failure {
    Failure::denied("The participant policy does not allow this session action.")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_session_in_use_keeps_the_instance_and_an_abandoned_one_gives_way() {
        let of = |phase, active, attached, detached_ms, same_owner| {
            turn(&Use {
                phase,
                active,
                attached,
                detached_ms,
                same_owner,
            })
        };
        use Phase::*;
        assert_eq!(of(Connected, true, true, 0, true), Turn::Busy);
        // Its owner asks again at once. Anybody else waits for the owner.
        assert_eq!(of(Connected, true, false, 0, true), Turn::Close);
        assert_eq!(of(Connected, true, false, 9_999, false), Turn::Busy);
        assert_eq!(of(Connected, true, false, 10_000, false), Turn::Close);
        // The shell ended by itself.
        assert_eq!(of(Connected, false, true, 0, false), Turn::Close);
        assert_eq!(of(Closing, true, false, 0, false), Turn::Close);
        for phase in [Starting, Resuming, Shutdown] {
            assert_eq!(of(phase, false, false, 60_000, true), Turn::Busy);
        }
        for phase in [Terminated, Failed] {
            assert_eq!(of(phase, false, false, 0, false), Turn::Free);
            assert!(phase.over());
        }
    }
}
