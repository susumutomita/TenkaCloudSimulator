use super::{Connection, Failure, Host, internal, read, rules, versions};
use rusqlite::{OptionalExtension, TransactionBehavior};
use std::{borrow::BorrowMut, sync::Mutex};
use time::Date;

// Saved UTC timestamps sort lexically to the second. A cutoff before year
// zero cannot match any saved object and may exceed the calendar's range.
fn cutoff(days_since_epoch: i64) -> Option<String> {
    let day = i32::try_from(days_since_epoch)
        .ok()?
        .checked_add(time::OffsetDateTime::UNIX_EPOCH.date().to_julian_day())?;
    let date = Date::from_julian_day(day).ok()?;
    (date.year() >= 0).then(|| format!("{date}T00:00:00"))
}

fn batch(db: &mut Connection, host: &dyn Host, bucket: &str, now: i64) -> Result<usize, Failure> {
    let tx = db
        .transaction_with_behavior(TransactionBehavior::Immediate)
        .map_err(|_| internal())?;
    let config = tx
        .query_row(
            "SELECT lifecycle FROM aws_s3_config WHERE bucket=?",
            [bucket],
            |r| r.get::<_, Option<String>>(0),
        )
        .optional()
        .map_err(|_| internal())?
        .flatten();
    let Some(raw) = config else { return Ok(0) };
    let mut removed = 0;
    for rule in read(&raw)? {
        let Some(before) = rule.cutoff(now)?.and_then(cutoff) else {
            continue;
        };
        let sql = "SELECT key FROM objects WHERE bucket=?1
            AND substr(key,1,length(?2))=?2 AND substr(modified,1,19)<?3
            ORDER BY key LIMIT ?4";
        let keys = tx
            .prepare(sql)
            .map_err(|_| internal())?
            .query_map(
                (
                    bucket,
                    rule.prefix(),
                    before,
                    (rules::BATCH - removed) as i64,
                ),
                |r| r.get::<_, String>(0),
            )
            .map_err(|_| internal())?
            .collect::<rusqlite::Result<Vec<_>>>()
            .map_err(|_| internal())?;
        // A suppressed write must not turn the sweep into an endless loop
        // over unchanged keys. Check the projection in this same transaction.
        let mut remaining = tx
            .prepare_cached("SELECT 1 FROM objects WHERE bucket=? AND key=?")
            .map_err(|_| internal())?;
        for key in &keys {
            versions::delete(&tx, host, bucket, key, "")?;
            if remaining.exists((bucket, key)).map_err(|_| internal())? {
                return Err(internal());
            }
        }
        removed += keys.len();
        if removed == rules::BATCH {
            break;
        }
    }
    tx.commit().map_err(|_| internal())?;
    Ok(removed)
}

/// Run once at startup and every minute. Each batch re-reads the policy in
/// its transaction. A failed bucket does not prevent other buckets expiring.
pub fn expire_objects(db: &mut Connection, host: &dyn Host) -> Result<(), Failure> {
    expire_until(&Mutex::new(db), host, || false)
}

/// Release the simulator's shared database between transactions. Stop only at
/// transaction boundaries, so shutdown never exposes a partial batch.
pub fn expire_until<C: BorrowMut<Connection>>(
    state: &Mutex<C>,
    host: &dyn Host,
    stopping: impl Fn() -> bool,
) -> Result<(), Failure> {
    if stopping() {
        return Ok(());
    }
    let now = host.unix_millis();
    let buckets = (*state.lock().map_err(|_| internal())?)
        .borrow_mut()
        .prepare("SELECT bucket FROM aws_s3_config WHERE lifecycle IS NOT NULL ORDER BY bucket")
        .map_err(|_| internal())?
        .query_map([], |r| r.get::<_, String>(0))
        .map_err(|_| internal())?
        .collect::<rusqlite::Result<Vec<_>>>()
        .map_err(|_| internal())?;
    let mut result = Ok(());
    for bucket in buckets {
        loop {
            if stopping() {
                return result;
            }
            let outcome = {
                let mut db = state.lock().map_err(|_| internal())?;
                batch((*db).borrow_mut(), host, &bucket, now)
            };
            match outcome {
                Ok(0) => break,
                Ok(_) => continue,
                Err(e) => {
                    result = Err(e);
                    break;
                }
            }
        }
    }
    result
}
