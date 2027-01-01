//! Provider-owned command records and durable backend contract, independent
//! from process-local QGA handles. Field order matches guestcommand/durable.go.
use crate::qga::Context;
use serde::{Deserialize, Serialize};

/// The provider commits this exact intent before dispatch. ScriptJSON is an
/// ordered JSON array. It conveys no host paths, identity or transport rights.
#[derive(Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct DurableIntent {
    pub token: String,
    pub command: String,
    pub lease: String,
    pub lease_fence: String,
    pub request: String,
    #[serde(rename = "ScriptJSON")]
    pub script_json: String,
    pub timeout_seconds: i64,
    pub requested_at: i64,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub enum DurableState {
    #[default]
    Unknown,
    InProgress,
    Success,
    Failed,
    TimedOut,
    Rejected,
}

#[derive(Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase", deny_unknown_fields)]
pub struct DurableObservation {
    pub intent: DurableIntent,
    pub state: DurableState,
    pub started_at: i64,
    pub finished_at: i64,
    pub exit_code: i64,
    pub stdout: String,
    pub stderr: String,
    pub output_truncated: bool,
    pub cleanup_required: bool,
}

impl DurableObservation {
    /// Same admission rules as ssmObservationValid. Times are Unix milliseconds.
    pub fn valid_for(&self, intent: &DurableIntent) -> bool {
        let requested = intent.requested_at;
        if &self.intent != intent
            || self.stdout.len() > 4096
            || self.stderr.len() > 4096
            || self.started_at < 0
            || self.finished_at < 0
            || (self.started_at != 0 && self.started_at < requested)
        {
            return false;
        }
        let empty = self.exit_code == 0
            && self.stdout.is_empty()
            && self.stderr.is_empty()
            && !self.output_truncated;
        match self.state {
            DurableState::Unknown => {
                (self.started_at == 0 || self.cleanup_required) && self.finished_at == 0 && empty
            }
            DurableState::InProgress => {
                self.started_at >= requested
                    && self.finished_at == 0
                    && empty
                    && !self.cleanup_required
            }
            DurableState::Rejected => {
                self.started_at == 0
                    && self.finished_at >= requested
                    && empty
                    && !self.cleanup_required
            }
            DurableState::Failed | DurableState::Success | DurableState::TimedOut => {
                self.started_at >= requested
                    && self.finished_at >= self.started_at
                    && !self.cleanup_required
                    && (self.state != DurableState::Success
                        || (self.exit_code == 0 && !self.output_truncated))
            }
        }
    }
    pub fn terminal(&self) -> bool {
        !matches!(self.state, DurableState::Unknown | DurableState::InProgress)
    }
    /// Check before the authoritative store's conditional write. A repeated
    /// terminal observation must be identical down to the timestamps and bytes.
    pub fn allows_transition(&self, next: &Self) -> bool {
        self.valid_for(&self.intent)
            && next.valid_for(&self.intent)
            && if self.terminal() {
                self == next
            } else {
                self.started_at == 0 || next.started_at == self.started_at
            }
    }
}

/// Implementations must durably bind the token to every intent field before
/// any effect, reject conflicting reuse, suppress duplicates across restarts
/// and fence dispatch against the authoritative lease and release high water
/// mark. Both operations honor cancellation. Observation is bounded, read-only
/// and authoritative. Transport loss never proves guest cancellation.
pub trait DurableBackend: Send + Sync {
    type Error;
    fn dispatch(
        &self,
        ctx: &Context,
        intent: &DurableIntent,
    ) -> impl Future<Output = Result<(), Self::Error>> + Send;
    fn observe(
        &self,
        ctx: &Context,
        intent: &DurableIntent,
    ) -> impl Future<Output = Result<DurableObservation, Self::Error>> + Send;
}

#[test]
fn records_preserve_identity_and_terminal_observations() {
    let mut record = DurableObservation {
        intent: DurableIntent {
            token: "fixture".into(),
            script_json: "[]".into(),
            requested_at: 10,
            ..Default::default()
        },
        ..Default::default()
    };
    let wire = serde_json::to_string(&record).unwrap();
    assert_eq!(
        wire,
        r#"{"Intent":{"Token":"fixture","Command":"","Lease":"","LeaseFence":"","Request":"","ScriptJSON":"[]","TimeoutSeconds":0,"RequestedAt":10},"State":"Unknown","StartedAt":0,"FinishedAt":0,"ExitCode":0,"Stdout":"","Stderr":"","OutputTruncated":false,"CleanupRequired":false}"#
    );
    let pending = serde_json::from_str::<DurableObservation>(&wire).unwrap();
    record.started_at = 11;
    assert!(!pending.allows_transition(&record));
    record.state = DurableState::InProgress;
    assert!(pending.allows_transition(&record));
    let mut done = record.clone();
    done.finished_at = 12;
    done.state = DurableState::Success;
    assert!(record.allows_transition(&done) && done.allows_transition(&done));
    for i in 0..6 {
        let mut changed = done.clone();
        match i {
            0 => changed.cleanup_required = true,
            1 => changed.output_truncated = true,
            2 => changed.exit_code = 1,
            3 => changed.intent.lease_fence = "replaced".into(),
            4 => changed.started_at = 12,
            _ => changed.stdout = "a".repeat(4097),
        }
        assert!(!record.allows_transition(&changed));
    }
    let mut revised = done.clone();
    revised.stdout = "ok".into();
    assert!(record.allows_transition(&revised) && !done.allows_transition(&revised));
}
