//! The deliveries: which one is next, how it ends and when it is tried again.
//! The SQL triggers of the objects of Cloud Storage write them, in the
//! transaction that changes the object.
use super::destinations;
use super::event::{Event, Outcome};
use super::triggers::{Destination, FUNCTIONS, WORKFLOWS};
use crate::front::{Fault, Result};
use crate::jobs::{Call, Next, Work};
use crate::{PROJECT, moment, rest::go_json};
use rusqlite::{OptionalExtension, Transaction, params};
use std::time::Duration;
use tenka_sim_core::Host;
use tenka_sim_rules::gcp::eventarc::{self as rules, Attempt, Failed};

/// An SQL trigger cannot wake the worker, so it looks this often.
const POLL: Duration = Duration::from_millis(500);

/// An event for a destination.
struct Delivery {
    seq: i64,
    source: i64,
    attempt: Attempt,
    to: Destination,
    event: Event,
}

/// Delivers the first event for a workflow that is due. start writes in the
/// transaction that ends the delivery.
pub fn to_workflow(
    work: &Work<'_>,
    start: impl Fn(&Transaction<'_>, &dyn Host, &str, &str, &str) -> Result<()>,
) -> Result<Next> {
    let mut due = None;
    let next = work.transact(|tx| {
        let (next, first) = look(tx, work.host, WORKFLOWS)?;
        due = first;
        if let Some(d) = &due {
            start(tx, work.host, &d.to.at, &d.to.id, &go_json(&d.event)?)?;
            settle(tx, work.host, d, Outcome::Taken)?;
        }
        Ok(next)
    });
    match (due, next) {
        (Some(d), Err(Fault::Refused(refusal))) => {
            let how = Outcome::Failed {
                code: refusal.status.into(),
                problem: refusal.message,
            };
            work.transact(|tx| settle(tx, work.host, &d, how))?;
            Ok(Next::Step)
        }
        (due, next) => {
            if due.is_some() && next.is_ok() {
                destinations::started();
            }
            next
        }
    }
}

/// Delivers the first event for a function that is due. The state is not locked
/// during the call.
pub fn to_function(
    work: &Work<'_>,
    call: impl Fn(&Call<'_>, &str, &str, &Event) -> Outcome,
) -> Result<Next> {
    let (next, due) = work.transact(|tx| look(tx, work.host, FUNCTIONS))?;
    let Some(d) = due else {
        return Ok(next);
    };
    let mut how = if d.attempt.is_spent() {
        Outcome::Failed {
            code: "ABORTED".into(),
            problem: "the simulator stopped during the call.".into(),
        }
    } else {
        call(&work.into(), &d.to.at, &d.to.id, &d.event)
    };
    if (work.closing)() && how != Outcome::Taken {
        how = Outcome::Busy; // The next start calls the function again.
    }
    work.transact(|tx| settle(tx, work.host, &d, how))?;
    Ok(next)
}

/// Takes the first event that is due for a kind of destination, and says when
/// the next look is. An event that nobody can get any more is dropped instead.
fn look(tx: &Transaction<'_>, host: &dyn Host, kind: &str) -> Result<(Next, Option<Delivery>)> {
    let pattern = format!("{kind}/*");
    let now = host.unix_nanos();
    let row = tx
        .query_row(
            "SELECT d.seq, d.source, d.attempts+1, t.once, d.destination, d.at, d.type, d.bucket, d.object
             FROM gcp_eventarc_deliveries d JOIN gcp_eventarc_triggers t ON t.seq=d.source
             WHERE t.project=? AND d.destination GLOB ? AND d.due<=? ORDER BY d.seq LIMIT 1",
            params![PROJECT, pattern, millis(now)],
            |r| {
                let attempt = Attempt {
                    number: r.get(2)?,
                    once: r.get(3)?,
                    made: 0,
                };
                let texts: [String; 5] = [r.get(4)?, r.get(5)?, r.get(6)?, r.get(7)?, r.get(8)?];
                Ok((r.get(0)?, r.get(1)?, attempt, texts))
            },
        )
        .optional()?;
    let Some((seq, source, mut attempt, [to, made, kind, bucket, object])) = row else {
        let watching: bool = tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM gcp_eventarc_triggers WHERE project=? AND destination GLOB ?)",
            params![PROJECT, pattern],
            |r| r.get(0),
        )?;
        let next = if watching { Next::In(POLL) } else { Next::Bell };
        return Ok((next, None));
    };
    let time = moment::parse(&made).ok_or_else(|| format!("its time is {made:?}"));
    let found = time.and_then(|time| {
        let event = Event::read(seq, kind, bucket, &object, made);
        Ok((time, event.map_err(|e| e.to_string())?))
    });
    let (code, problem) = match found {
        Ok((time, event)) => {
            attempt.made = time;
            if !attempt.is_late(now) {
                // Counted before the call, so that a crash does not repeat it for ever.
                tx.execute(
                    "UPDATE gcp_eventarc_deliveries SET attempts=? WHERE seq=?",
                    [attempt.number, seq],
                )?;
                let to = Destination::read(&to)?;
                let delivery = Delivery {
                    seq,
                    source,
                    attempt,
                    to,
                    event,
                };
                return Ok((Next::Step, Some(delivery)));
            }
            ("DEADLINE_EXCEEDED", "it is older than 24 hours.")
        }
        Err(problem) => {
            // It must not hold up the ones behind it, and no later attempt can read it.
            host.log(&format!("The stored event {seq} is damaged: {problem}"));
            ("INTERNAL", "the simulator cannot read the stored event.")
        }
    };
    let problem = format!("Event {seq} was not delivered: {problem}");
    end(tx, seq, source, (code, &problem))?;
    Ok((Next::Step, None))
}

fn millis(nanos: i128) -> i64 {
    (nanos / 1_000_000) as i64
}

/// Ends a delivery or plans the next attempt.
fn settle(tx: &Transaction<'_>, host: &dyn Host, d: &Delivery, how: Outcome) -> Result<()> {
    let now = host.unix_nanos();
    let (code, problem) = match how {
        Outcome::Taken => return end(tx, d.seq, d.source, ("", "")),
        Outcome::Busy => {
            tx.execute(
                "UPDATE gcp_eventarc_deliveries SET attempts=attempts-1, due=? WHERE seq=?",
                [millis(rules::after_busy(now)), d.seq],
            )?;
            return Ok(());
        }
        Outcome::Failed { code, problem } => (code, problem),
    };
    match d.attempt.failed(now) {
        Failed::Lost(what) => {
            let problem = format!("Event {} {what}: {problem}", d.seq);
            end(tx, d.seq, d.source, (&code, &problem))
        }
        Failed::Again(next) => {
            // A failed start took the count of its attempt back.
            tx.execute(
                "UPDATE gcp_eventarc_deliveries SET attempts=?, due=? WHERE seq=?",
                [d.attempt.number, millis(next), d.seq],
            )?;
            let at = moment::stamp(next);
            let problem = format!("Event {} is delivered again at {at}: {problem}", d.seq);
            note(tx, d.source, (&code, &problem))
        }
    }
}

fn end(tx: &Transaction<'_>, seq: i64, source: i64, how: (&str, &str)) -> Result<()> {
    tx.execute("DELETE FROM gcp_eventarc_deliveries WHERE seq=?", [seq])?;
    note(tx, source, how)
}

/// Stores how the last delivery of a trigger ended.
fn note(tx: &Transaction<'_>, source: i64, (code, problem): (&str, &str)) -> Result<()> {
    tx.execute(
        "UPDATE gcp_eventarc_triggers SET code=?, problem=? WHERE seq=?",
        params![code, problem, source],
    )?;
    Ok(())
}
