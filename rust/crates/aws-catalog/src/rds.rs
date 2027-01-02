//! RDS request and transaction helpers.
pub mod checks;
pub mod clusters;
pub mod endpoints;
pub mod events;
pub mod instance;
mod kms;
pub mod parameters;
pub mod snapshots;
pub mod stack;
pub mod topology;
pub mod view;
use crate::{lookup::Lookup, store::Row};
use kms::kms_enabled;
use topology::private_topology;

/// Process-local authority. Neither a caller nor restored JSON can select
/// a running PostgreSQL process or enable topology validation.
#[derive(Clone, Copy, Default)]
pub struct Runtime<'a> {
    pub validate_topology: bool,
    /// None in a process without any option.
    pub operator: Option<&'a crate::attach::Operator>,
    /// None in a process with the catalog alone.
    pub platform: Option<&'a dyn crate::attach::Platform>,
    pub owns: Option<&'a dyn Fn(&Row) -> bool>,
}
pub(crate) fn owns_private(q: &Lookup<'_, '_, '_, '_>, row: &Row) -> bool {
    q.rds.owns.is_some_and(|owns| owns(row))
}

/// Mirrors request.now in semantics.go. Only truncate the execution clock,
/// preserving sub-millisecond timestamps in stored and client-provided fields.
pub fn clock(now: time::OffsetDateTime) -> time::OffsetDateTime {
    let utc = now.to_offset(time::UtcOffset::UTC);
    utc.replace_millisecond(utc.millisecond())
        .expect("millisecond in range")
}

#[test]
fn transitions_use_the_request_clock() {
    use time::{Duration, OffsetDateTime};
    let t = OffsetDateTime::UNIX_EPOCH + Duration::nanoseconds(123456789);
    let mut d = crate::dispatch::Fields::new();
    clusters::mark(&mut d, "creating", clock(t));
    assert_eq!(
        d["SimulatorDocDBSince"],
        crate::raw::Raw::String("1970-01-01T00:00:00.123Z".into())
    );
    assert_eq!(
        clusters::status(
            &d,
            OffsetDateTime::UNIX_EPOCH + Duration::milliseconds(3123)
        )
        .unwrap(),
        "available"
    );
    assert_eq!(
        clock(OffsetDateTime::UNIX_EPOCH - Duration::NANOSECOND),
        OffsetDateTime::UNIX_EPOCH - Duration::MILLISECOND
    );
}
pub mod control;
pub mod input;
pub(crate) mod write;
pub(crate) use instance::arn;
