//! Absolute service windows. Shorter parent lifetimes cannot make an
//! excessively long original request admissible.
use super::{Error, Result, observer::check};
use crate::qga::Context;
use std::time::Duration;
use tokio::time::Instant;

pub const MAX_PASSIVE_LIFETIME: Duration = Duration::from_secs(24 * 60 * 60);
pub const DEFAULT_BATTLE_LIFETIME: Duration = Duration::from_secs(8 * 60 * 60);

/// Pass the resulting absolute expiry to Context::child so it also has its
/// own timer. Admission still checks the deadline even if timers are delayed.
pub fn deadline(
    parent: Option<&Context>,
    requested: Option<Instant>,
    now: Instant,
) -> Result<Instant> {
    let parent = parent.ok_or(Error::Config)?;
    let requested = requested.ok_or(Error::Config)?;
    check(parent)?;
    if requested <= now {
        return Err(Error::Deadline);
    }
    if requested - now > MAX_PASSIVE_LIFETIME {
        return Err(Error::Config);
    }
    let expiry = parent.deadline().map_or(requested, |d| requested.min(d));
    if expiry <= now {
        return Err(Error::Deadline);
    }
    Ok(expiry)
}

#[cfg(test)]
mod tests;
