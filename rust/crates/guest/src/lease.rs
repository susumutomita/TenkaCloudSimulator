//! Trusted guest lease boundary. Persist the intent before dispatch. After an
//! uncertain outcome or restart, reconcile by observation and never redispatch.
//! No participant-provided paths or resource identifiers cross this boundary.
use crate::qga::Context;
use serde::{Deserialize, Serialize};
use std::{future::Future, pin::Pin};

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Action {
    Acquire,
    Contain,
    Release,
}

/// A random incarnation, increasing operation and backend-issued opaque lease.
/// The lease is empty until acquisition has been observed.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Intent {
    pub fence: String,
    pub operation: u64,
    pub action: Action,
    pub lease: String,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Disposition {
    #[default]
    Uncertain,
    Accepted,
    /// Nothing was performed or queued.
    Rejected,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum State {
    #[default]
    Unknown,
    Acquired,
    Contained,
    Released,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Observation {
    pub intent: Intent,
    pub lease: String,
    pub state: State,
}

pub type Pending<'a, T> = Pin<Box<dyn Future<Output = T> + Send + 'a>>;

/// The backend durably binds each fence to a single immutable guest and lease.
/// It must bound work and honor cancellation. Retain high-water marks and
/// terminal tombstones through restart, including for in-flight continuations.
pub trait Backend: Send + Sync {
    type Error: std::error::Error + Send + Sync;

    /// Durably record the entire intent keyed by (fence, operation) before
    /// acceptance. Reject conflicting requests and never repeat effects for
    /// duplicates. Fence every effect against newer operations, so delayed
    /// work cannot undo containment or revive a released guest. Any error
    /// requires reconciliation regardless of the accompanying disposition.
    fn dispatch<'a>(
        &'a self,
        ctx: &'a Context,
        intent: Intent,
    ) -> Pending<'a, (Disposition, Option<Self::Error>)>;

    /// Side-effect-free evidence of completed work. A request echo, local
    /// cache, error or missing transport cannot establish containment or
    /// release. Contained precludes guest work and Released rules out both a
    /// live guest and any possibility of revival by delayed work.
    fn observe<'a>(
        &'a self,
        ctx: &'a Context,
        intent: Intent,
    ) -> Pending<'a, Result<Observation, Self::Error>>;
}
