//! The steps of a cluster that only time completes. The next one and its time
//! are two members of the document that no official shape has, so they never
//! reach a caller.
use super::Call;
use rusqlite::params;
use tenka_sim_aws_catalog::{
    attach::text,
    dispatch::Fields,
    mutation,
    raw::Raw,
    rds::clock,
    references::Result,
    store::{Error, Row, read, write},
    value::stamp,
};
use time::{Duration, OffsetDateTime, format_description::well_known::Rfc3339};

/// AWS documents no duration. This is the delay of its official waiter.
const STEP: Duration = Duration::seconds(2);
const AT: &str = "simulatorSettleAt";
const TO: &str = "simulatorSettleTo";

pub(super) fn set(document: &mut Fields, member: &str, value: &str) {
    document.insert(member.into(), Raw::String(value.into()));
}

/// Put the next step after this time. An empty state keeps the present one.
pub(super) fn schedule(document: &mut Fields, now: OffsetDateTime, state: &str) {
    set(document, AT, &stamp::format(now + STEP));
    set(document, TO, state);
}

pub(super) fn cancel(document: &mut Fields) {
    document.remove(AT);
    document.remove(TO);
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Progress {
    Same,
    Changed,
    Gone,
}

/// Apply every step that is due.
pub(super) fn advance(document: &mut Fields, now: OffsetDateTime) -> Progress {
    let mut progress = Progress::Same;
    loop {
        let Ok(at) = OffsetDateTime::parse(text(document, AT), &Rfc3339) else {
            // A record of an earlier release has no step: it was created long ago.
            if text(document, "status") != "CREATING" {
                return progress;
            }
            set(document, "status", "ACTIVE");
            return Progress::Changed;
        };
        if now < at {
            return progress;
        }
        let state = text(document, TO).to_owned();
        if state == "DELETED" {
            return Progress::Gone;
        }
        cancel(document);
        if let Some(Raw::Object(encryption)) = document.get_mut("encryptionDetails")
            && text(encryption, "encryptionStatus") == "UPDATING"
        {
            set(encryption, "encryptionStatus", "ENABLED");
        }
        if !state.is_empty() {
            set(document, "status", &state);
        }
        if state == "DELETING" {
            schedule(document, at, "DELETED");
        }
        progress = Progress::Changed;
    }
}

pub(super) fn gone(q: &mut Call<'_, '_, '_, '_>, row: &Row) -> Result<bool> {
    let progress = advance(&mut row.document.clone(), clock(q.env.now));
    Ok(progress == Progress::Gone)
}

/// Write the steps that are due in every Region, because peers move together.
pub(super) fn settle(q: &mut Call<'_, '_, '_, '_>) -> Result<()> {
    let now = clock(q.env.now);
    let due = read::list_kind(q.db, "dsql", "cluster")?
        .iter_mut()
        .any(|row| advance(&mut row.document, now) != Progress::Same);
    if !due {
        return Ok(());
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    for mut row in read::list_kind(&tx, "dsql", "cluster")? {
        match advance(&mut row.document, now) {
            Progress::Same => {}
            Progress::Changed => write::update_row(&tx, &row)?,
            Progress::Gone => {
                write::delete_row(&tx, &row)?;
                tx.execute(
                    "DELETE FROM aws_dsql_policies WHERE region=? AND cluster=?",
                    params![row.region, row.id],
                )
                .map_err(Error::from)?;
            }
        }
    }
    Ok(mutation::commit(q.call.request, tx)?)
}
