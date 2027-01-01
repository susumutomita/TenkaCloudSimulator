//! Who changes a stack, and what its last change was.
use super::{
    Channel,
    asks::{UNREAD, Unproven},
};
use crate::clock::Ctx;
use anyhow::{Result, bail};
use time::OffsetDateTime;

/// What a stack tells about its last change without its events. A rollback belongs to
/// the change that it undoes.
#[derive(Clone, Debug)]
pub struct StackChange {
    pub created: OffsetDateTime,
    pub updated: Option<OffsetDateTime>,
    /// The IDs and the types of the last operations, the newest one first.
    pub operations: Vec<(String, String)>,
}

impl StackChange {
    pub fn start(&self) -> OffsetDateTime {
        self.updated
            .filter(|updated| *updated > self.created)
            .unwrap_or(self.created)
    }
}

impl Channel {
    /// The access keys of the calls that can have started the running operation of a
    /// stack. The right one is always among them.
    pub fn starters(&self, _ctx: &Ctx, _region: &str, _stack: &str) -> Result<Vec<String>> {
        bail!("cannot find out who changes the stack")
    }

    pub fn last_change(
        &self,
        _ctx: &Ctx,
        _region: &str,
        _stack: &str,
    ) -> Result<StackChange, Unproven> {
        Err(UNREAD)
    }
}
