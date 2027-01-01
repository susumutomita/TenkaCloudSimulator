//! The events that Lambda accepted from a service, each kept until its run
//! has ended and its result is in the record of the call. A function can
//! therefore run twice for one event, as in Lambda.
use rusqlite::{Connection, OptionalExtension, params};
use time::{Duration, OffsetDateTime};

/// Lambda discards an event that waited for longer (documented).
const AGE: Duration = Duration::hours(6);

/// The tables in which a service keeps its events and the records of its calls.
#[derive(Clone, Copy)]
pub struct Tables {
    pub events: &'static str,
    pub records: &'static str,
}

pub struct Accepted {
    tables: Tables,
    attempt: i64,
    pub function: String,
    pub event: Vec<u8>,
    /// Since the Unix epoch, in milliseconds.
    accepted: i64,
}

impl Tables {
    /// The oldest event that this runner did not take yet.
    pub fn take(self, db: &Connection, runner: i64) -> rusqlite::Result<Option<Accepted>> {
        let events = self.events;
        let sql = format!(
            "UPDATE {events} SET runner=?1 WHERE attempt=(SELECT min(attempt) FROM {events} WHERE runner<>?1)
            RETURNING attempt, function, event, accepted"
        );
        db.query_row(&sql, [runner], |row| {
            Ok(Accepted {
                tables: self,
                attempt: row.get(0)?,
                function: row.get(1)?,
                event: row.get(2)?,
                accepted: row.get(3)?,
            })
        })
        .optional()
    }
}

impl Accepted {
    pub fn is_stale(&self, now: OffsetDateTime) -> bool {
        let now = now.unix_timestamp_nanos() / 1_000_000;
        now - i128::from(self.accepted) > AGE.whole_milliseconds()
    }

    /// Keep what became of the event. None stands for one that was too old to
    /// run.
    pub fn finish(&self, db: &Connection, ran: Option<Result<(), String>>) -> rusqlite::Result<()> {
        let detail = match ran {
            None => "Lambda accepted the event, but discarded it: it waited for more than 6 hours."
                .into(),
            Some(Ok(())) => "The function ran without an error.".into(),
            Some(Err(reason)) => {
                format!("Lambda accepted the event, but the function failed: {reason}")
            }
        };
        let Tables { events, records } = self.tables;
        let tx = db.unchecked_transaction()?;
        tx.execute(
            &format!("UPDATE {records} SET detail=? WHERE seq=?"),
            params![detail, self.attempt],
        )?;
        tx.execute(
            &format!("DELETE FROM {events} WHERE attempt=?"),
            [self.attempt],
        )?;
        tx.commit()
    }
}
