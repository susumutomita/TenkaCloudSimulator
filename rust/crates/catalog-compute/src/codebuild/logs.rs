//! The default log of a build in the worker. A log that cannot be written
//! changes nothing about the build.
use super::{
    Scope,
    build::{Build, object},
    ports::LogEvent,
};
use rusqlite::Connection;
use tenka_sim_aws_catalog::{attach::text, dispatch::Fields};

/// An event for the log that a build has of its own, or none.
pub fn event<'a>(snapshot: &'a Fields, status: &'a str) -> Option<LogEvent<'a>> {
    let logs = object(snapshot, "logs")?;
    let stream = text(logs, "streamName");
    (!stream.is_empty()).then(|| LogEvent {
        role: text(snapshot, "serviceRole"),
        group: text(logs, "groupName"),
        stream,
        status,
    })
}

/// Report the end of a build that this request ended. The role is asked again
/// after the commit, so that its log cannot undo the result.
pub fn end(scope: &Scope<'_>, db: &Connection, build: &Build, status: &str) {
    let (Some(logs), Some(event)) = (&scope.config().logs, event(&build.snapshot, status)) else {
        return;
    };
    let emit = db.unchecked_transaction().ok().and_then(|tx| {
        let emit = logs.prepare(scope.caller(), &tx, event).ok()?;
        tx.rollback().ok()?;
        emit
    });
    if let Some(emit) = emit {
        emit(db);
    }
}
