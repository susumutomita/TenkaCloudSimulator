//! Native SSM admission precedes Parameter Store body validation.
pub mod documents;
pub mod inventory;
pub mod parameters;
pub mod session;
use crate::parameters::{Failure, Result};
pub mod state;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Native {
    Session,
    Command,
}

impl Native {
    pub fn parse(target: &[u8]) -> Option<Self> {
        match target {
            b"AmazonSSM.StartSession"
            | b"AmazonSSM.ResumeSession"
            | b"AmazonSSM.TerminateSession" => Some(Self::Session),
            b"AmazonSSM.SendCommand"
            | b"AmazonSSM.GetCommandInvocation"
            | b"AmazonSSM.ListCommands" => Some(Self::Command),
            _ => None,
        }
    }

    /// The standalone process has no retained interactive guest or command
    /// backend. Check the participant binding before reporting availability.
    pub fn standalone(self, caller: Result<&str>) -> Failure {
        let message = match self {
            Self::Session => {
                if let Err(err) = caller {
                    return err;
                }
                "A qualified interactive guest backend is not configured."
            }
            Self::Command => {
                let Ok(user_id) = caller else {
                    return Failure::denied("A verified assumed-role request is required.");
                };
                if command_principal(user_id).is_none() {
                    return Failure::denied("A native local role incarnation is required.");
                }
                "A qualified durable command backend is not configured."
            }
        };
        Failure::new("UnknownOperationException", message)
    }
}

pub fn participant(expiry: Option<i64>, now: i64) -> Result<()> {
    if expiry.is_some_and(|expires| now < expires) {
        Ok(())
    } else {
        Err(Failure::denied(
            "A verified participant session is required.",
        ))
    }
}

/// The role generation remains stable across renewed local SDK credentials.
pub fn command_principal(user_id: &str) -> Option<&str> {
    let (role, session) = user_id.split_once(':')?;
    let suffix = role.strip_prefix("AROA")?;
    (!session.is_empty()
        && suffix.len() == 16
        && suffix
            .bytes()
            .all(|b| b.is_ascii_uppercase() || b.is_ascii_digit()))
    .then_some(role)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn native_selection_is_exact() {
        for target in [
            "AmazonSSM.StartSession",
            "AmazonSSM.ResumeSession",
            "AmazonSSM.TerminateSession",
        ] {
            assert_eq!(Native::parse(target.as_bytes()), Some(Native::Session));
        }
        for target in [
            "AmazonSSM.SendCommand",
            "AmazonSSM.GetCommandInvocation",
            "AmazonSSM.ListCommands",
        ] {
            assert_eq!(Native::parse(target.as_bytes()), Some(Native::Command));
        }
        assert_eq!(Native::parse(b"AmazonSSM.DescribeSessions"), None);
        assert_eq!(Native::parse(b"AmazonSSM.GetParameter"), None);
        assert_eq!(Native::parse(b"AmazonSSM.startSession"), None);
    }

    #[test]
    fn live_participant_precedes_backend_check() {
        for expiry in [None, Some(9), Some(10)] {
            assert_eq!(
                participant(expiry, 10).unwrap_err().code,
                "AccessDeniedException"
            );
        }
        let valid = participant(Some(11), 10).map(|_| "AROA1234567890ABCDEF:user");
        assert_eq!(
            Native::Session.standalone(valid).code,
            "UnknownOperationException"
        );
        assert_eq!(
            Native::Command
                .standalone(Ok("AROA1234567890ABCDEF:user"))
                .code,
            "UnknownOperationException"
        );
        for invalid in [
            "AROA1234567890ABCDEF:",
            "AROA1234567890ABCDE:user",
            "AROA1234567890ABCDEf:user",
            "ROLE1234567890ABCDEF:user",
        ] {
            assert_eq!(
                Native::Command.standalone(Ok(invalid)).code,
                "AccessDeniedException"
            );
        }
    }
}
