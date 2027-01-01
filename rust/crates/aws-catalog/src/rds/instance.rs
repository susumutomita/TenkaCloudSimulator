//! RDS instance lifecycle and manual snapshots. The caller owns authorization,
//! advance-before-guard, transaction boundaries and the outer resource write.
use super::{checks, clusters, events};
use crate::{
    admit,
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::{self, Result, ref_values},
    response::sprint,
    store::{self, Row, read},
    value::{Failure, scalar::date::iso, stamp},
};
use rusqlite::Transaction;
use serde_json::Value;
use time::{Duration, OffsetDateTime};
mod input;
mod protection;
mod snapshot;
#[cfg(all(test, any(feature = "all-services", feature = "service-rds")))]
mod tests;
pub use input::{check, named};
pub use protection::{guard, stack_owned, unprotected};

type Call<'a, 'c, 'e, 'p> = Lookup<'a, 'c, 'e, 'p>;
const INSTANCE: &str = "DBInstanceIdentifier";
const SNAPSHOT: &str = "DBSnapshotIdentifier";
const FINAL: &str = "FinalDBSnapshotIdentifier";
fn text<'a>(d: &'a Fields, key: &str) -> &'a str {
    if let Some(Raw::String(s)) = d.get(key) {
        s
    } else {
        ""
    }
}
fn enabled(d: &Fields, key: &str) -> bool {
    d.get(key) == Some(&Raw::Bool(true))
}
fn fail(kind: &str, code: &str, msg: impl Into<String>) -> Failure {
    Failure {
        fault: Fault {
            kind: kind.into(),
            message: msg.into(),
        },
        code: Some(code.into()),
        fields: Fields::new(),
    }
}
fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}
fn resource<'a>(q: &'a Call<'_, '_, '_, '_>, kind: &str) -> &'a Value {
    q.call
        .service
        .definition()
        .resources
        .iter()
        .find(|res| res["Kind"] == kind)
        .expect("bound RDS resource")
}
pub(crate) fn arn(q: &Call<'_, '_, '_, '_>, kind: &str, id: &str) -> String {
    q.env.arn(
        crate::members::text(resource(q, kind), "ARN"),
        &Row {
            id: id.into(),
            name: id.into(),
            ..Default::default()
        },
        None,
        q.input,
    )
}
fn timestamp(s: &str) -> Option<OffsetDateTime> {
    if !s.ends_with('Z')
        && !s
            .as_bytes()
            .last_chunk::<6>()
            .is_some_and(|zone| matches!(zone[0], b'+' | b'-') && zone[3] == b':')
    {
        return None;
    }
    iso(s)
}
fn start(d: &mut Fields) {
    d.insert("DBInstanceStatus".into(), Raw::String("starting".into()));
    d.remove("AutomaticRestartTime");
}
pub fn advance(row: &mut Row, now: OffsetDateTime) {
    let d = &mut row.document;
    match row.kind.as_str() {
        "dbInstance"
            if timestamp(text(d, "AutomaticRestartTime")).is_some_and(|due| now >= due) =>
        {
            start(d)
        }
        "dbSnapshot"
            if timestamp(text(d, "SnapshotCreateTime"))
                .is_some_and(|made| now - made >= Duration::seconds(3)) =>
        {
            d.insert("Status".into(), Raw::String("available".into()));
            d.insert("PercentProgress".into(), Raw::Number("100".into()));
        }
        _ => (),
    }
}
fn reboot(d: &mut Fields, now: OffsetDateTime) {
    if clusters::aurora_tracked(d) {
        clusters::aurora_mark(d, "rebooting", now);
    } else {
        clusters::mark(d, "rebooting", now);
    }
}
pub fn record(q: &mut Call<'_, '_, '_, '_>, tx: &Transaction<'_>, r: &mut Row) -> Result<()> {
    let now = q.env.now;
    match q.call.name {
        "StopDBInstance" => {
            snapshot::final_snapshot(q, tx, r, SNAPSHOT)?;
            r.document
                .insert("DBInstanceStatus".into(), Raw::String("stopped".into()));
            r.document.insert(
                "AutomaticRestartTime".into(),
                Raw::String(stamp::format(now + Duration::days(7))),
            );
        }
        "StartDBInstance" => start(&mut r.document),
        "RebootDBInstance" => reboot(&mut r.document, now),
        "ModifyDBInstance" => {
            if q.input.contains_key("NewDBInstanceIdentifier")
                && (clusters::aurora_tracked(&r.document) || clusters::tracked(&r.document))
            {
                events::record(tx, r, "RebootDBInstance", now)?;
                reboot(&mut r.document, now);
            }
        }
        "DeleteDBInstance" => snapshot::final_snapshot(q, tx, r, FINAL)?,
        "CreateDBSnapshot" => snapshot::create(q, tx, r)?,
        "CopyDBSnapshot" => snapshot::copy(q, tx, r)?,
        "RestoreDBInstanceFromDBSnapshot" => snapshot::restore(q, tx, r)?,
        _ => return Err(store::Error::Invalid("unbound RDS instance record").into()),
    }
    Ok(())
}
