//! Durable command snapshots. A transaction never crosses a live owner
//! lookup, guest operation or asynchronous wait.
mod record;
pub(crate) use record::valid_id;
pub mod store;
#[cfg(test)]
mod tests;
use super::lease::{self, Database, Lease};
use anyhow::{Context as _, Result, ensure};
pub use record::{Authority, Command, Request, Target};
use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_guest::{
    battle::instance::commands::Journal,
    command::{DurableIntent as Intent, DurableObservation as Observed},
    qga::Context,
};

pub(crate) const INVALID: &str = "invalid or unavailable durable SSM command";
pub(crate) const UNKNOWN: &str = "SSM command outcome requires reconciliation; do not resubmit";
const MAX_BYTES: usize = 2_097_152;

pub fn initialize(db: &Database) -> Result<()> {
    db.lock()
        .map_err(|_| anyhow::anyhow!(UNKNOWN))?
        .execute_batch(include_str!(
            "../../../../generated/schema/source-aws_canonical_commands.sql"
        ))?;
    Ok(())
}

/// Called by Provider::admitted, before even checking for a duplicate.
/// The live provider still has to revalidate this lease after reservation.
pub fn admitted(db: &Database, ctx: &Context, intent: &Intent) -> Result<Lease> {
    ctx.check()?;
    let raw = {
        let conn = db.lock().map_err(|_| anyhow::anyhow!(UNKNOWN))?;
        ctx.check()?;
        conn.query_row(
            "SELECT record FROM aws_ssm_commands WHERE id=?",
            [&intent.command],
            |row| bounded(row, 0),
        )?
    };
    ctx.check()?;
    let command = Command::decode(raw.as_deref().context(INVALID)?)?;
    command
        .targets
        .into_iter()
        .find(|t| t.intent == *intent)
        .map(|t| t.lease)
        .context(INVALID)
}

pub fn transaction<T>(
    db: &Database,
    ctx: &Context,
    run: impl FnOnce(&mut dyn Journal) -> Result<T>,
) -> Result<T> {
    ctx.check()?;
    let mut conn = db.lock().map_err(|_| anyhow::anyhow!(UNKNOWN))?;
    ctx.check()?;
    let tx = conn.transaction()?;
    let value = run(&mut Sql(&tx))?;
    ctx.check()?;
    tx.commit().context(UNKNOWN)?;
    Ok(value)
}

fn bounded(row: &rusqlite::Row<'_>, i: usize) -> rusqlite::Result<Option<String>> {
    let raw = row.get_ref(i)?;
    Ok(raw
        .as_str()
        .ok()
        .filter(|s| s.len() <= MAX_BYTES)
        .map(str::to_owned))
}

struct Sql<'a>(&'a Transaction<'a>);
impl Journal for Sql<'_> {
    fn intent(&self, token: &str) -> Result<Option<Intent>> {
        let raw = self
            .0
            .query_row(
                "SELECT intent FROM aws_canonical_commands WHERE token=?",
                [token],
                |r| bounded(r, 0),
            )
            .optional()?;
        let Some(value) = raw else { return Ok(None) };
        let text = value.context(INVALID)?;
        let intent: Intent = serde_json::from_str(&text).ok().context(INVALID)?;
        ensure!(
            intent.token == token && lease::canonical(&intent)? == text,
            INVALID
        );
        Ok(Some(intent))
    }
    fn read(&self, token: &str) -> Result<(Intent, Observed)> {
        let (key, value) = self.0.query_row(
            "SELECT intent,observation FROM aws_canonical_commands WHERE token=?",
            [token],
            |r| Ok((bounded(r, 0)?, bounded(r, 1)?)),
        )?;
        let text = value.context(UNKNOWN)?;
        let observed: Observed = serde_json::from_str(&text).ok().context(UNKNOWN)?;
        let intent = &observed.intent;
        ensure!(
            intent.token == token
                && key.context(UNKNOWN)? == lease::canonical(intent)?
                && observed.valid_for(intent)
                && lease::canonical(&observed)? == text,
            UNKNOWN
        );
        Ok((intent.clone(), observed))
    }
    fn insert_bounded(&mut self, initial: &Observed, limit: usize) -> Result<()> {
        let i = &initial.intent;
        ensure!(
            *initial
                == Observed {
                    intent: i.clone(),
                    ..Default::default()
                },
            INVALID
        );
        let count = self.0.execute(
            "INSERT INTO aws_canonical_commands(token,intent,observation)
 SELECT ?,?,? WHERE (SELECT count(*) FROM aws_canonical_commands)<?",
            params![
                i.token,
                lease::canonical(i)?,
                lease::canonical(initial)?,
                i64::try_from(limit.min(1024))?
            ],
        )?;
        ensure!(count == 1, UNKNOWN);
        Ok(())
    }
    fn update_if_current(&mut self, old: &Observed, next: &Observed) -> Result<()> {
        ensure!(!old.terminal() && old.allows_transition(next), UNKNOWN);
        let count=self.0.execute(
 "UPDATE aws_canonical_commands SET observation=? WHERE token=? AND intent=? AND observation=?",
 params![lease::canonical(next)?,old.intent.token,lease::canonical(&old.intent)?,lease::canonical(old)?])?;
        ensure!(count == 1, UNKNOWN);
        Ok(())
    }
}
