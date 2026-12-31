//! SNS state. Mutations never commit independently of the caller's
//! authorization checks, local delivery receipts and queue writes.
use super::{Error, Result, internal};
use rusqlite::{Connection, OptionalExtension, Params, Row, Transaction, params};
use tenka_sim_core::{Host, id::random_hex};
mod fanout;
mod publication;
mod subscriptions;
#[cfg(test)]
mod tests;
pub(crate) use fanout::{publish_queues, subscribe_queue};
pub(crate) use publication::publish_with_id;
pub use publication::{Message, delivery_count, list_messages};
pub(crate) use subscriptions::*;

const TOPICS: i64 = 1000;
const SUBSCRIPTIONS: i64 = 10000;
const MESSAGES: i64 = 10000;
const BYTES: i64 = 64 << 20;
const DELIVERIES: i64 = 100000;

#[derive(Clone, Debug, Default, PartialEq)]
pub(crate) struct Topic {
    pub region: String,
    pub name: String,
    pub arn: String,
    pub display_name: String,
    pub fifo: bool,
    pub created_at: f64,
}

pub(crate) fn arn(region: &str, name: &str) -> String {
    format!("arn:aws:sns:{region}:000000000000:{name}")
}

fn checked(ok: bool) -> Result<()> {
    if ok { Ok(()) } else { Err(internal()) }
}
fn limit(message: &str) -> Error {
    Error("LimitExceededException", message.into())
}
fn invalid(message: &str) -> Error {
    Error("InvalidParameterException", message.into())
}
fn missing() -> Error {
    Error("NotFoundException", "Topic does not exist.".into())
}
fn now(host: &dyn Host) -> f64 {
    host.unix_millis() as f64 / 1000.0
}
fn id(host: &dyn Host) -> Result<String> {
    random_hex::<16>(host).map_err(|_| internal())
}

fn count(db: &Connection, sql: &str, args: impl Params) -> Result<i64> {
    Ok(db.query_row(sql, args, |r| r.get(0))?)
}
fn expect_count(db: &Connection, want: i64, sql: &str, args: impl Params) -> Result<()> {
    checked(count(db, sql, args)? == want)
}
fn require(db: &Connection, arn: &str) -> Result<bool> {
    db.query_row("SELECT fifo FROM aws_sns_topics WHERE arn=?", [arn], |r| {
        r.get(0)
    })
    .optional()?
    .ok_or_else(missing)
}

pub(crate) fn check(db: &Connection) -> Result<()> {
    let (messages, bytes) = publication::usage(db)?;
    if count(db, "SELECT count(*) FROM aws_sns_topics", [])? > TOPICS
        || count(db, "SELECT count(*) FROM aws_sns_subscriptions", [])? > SUBSCRIPTIONS
        || messages > MESSAGES
        || bytes > BYTES
        || count(db, "SELECT count(*) FROM aws_sns_deliveries", [])? > DELIVERIES
    {
        return Err(Error(
            internal().0,
            "persisted SNS state exceeds local limits".into(),
        ));
    }
    // Historical delivery records outlive a subscription, but not its message.
    let orphans=count(db,"SELECT
 (SELECT count(*) FROM aws_sns_notification_policies p WHERE NOT EXISTS(SELECT 1 FROM aws_sns_topics t WHERE t.arn=p.topic_arn AND t.fifo=0))+
 (SELECT count(*) FROM aws_sns_subscriptions s WHERE NOT EXISTS(SELECT 1 FROM aws_sns_topics t WHERE t.arn=s.topic_arn))+
 (SELECT count(*) FROM aws_sns_messages m WHERE NOT EXISTS(SELECT 1 FROM aws_sns_topics t WHERE t.arn=m.topic_arn))+
 (SELECT count(*) FROM aws_sns_deliveries d WHERE NOT EXISTS(SELECT 1 FROM aws_sns_messages m WHERE m.id=d.message_id))",[])?;
    if orphans != 0 {
        return Err(Error(internal().0,"persisted SNS state has orphan records; legacy audit-only state requires a fresh database".into()));
    }
    Ok(())
}

fn topic(r: &Row<'_>) -> rusqlite::Result<Topic> {
    Ok(Topic {
        region: r.get(0)?,
        name: r.get(1)?,
        arn: r.get(2)?,
        display_name: r.get(3)?,
        fifo: r.get(4)?,
        created_at: r.get(5)?,
    })
}
pub(crate) fn create_topic(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    display_name: &str,
    fifo: bool,
) -> Result<(Topic, bool)> {
    if let Some(t)=tx.query_row("SELECT region,name,arn,display_name,fifo,created FROM aws_sns_topics WHERE region=? AND name=?",[region,name],topic).optional()?{
 return Ok((t,false))
 }
    if count(tx, "SELECT count(*) FROM aws_sns_topics", [])? >= TOPICS {
        return Err(limit("Simulator topic limit reached."));
    }
    let t = Topic {
        region: region.into(),
        name: name.into(),
        arn: arn(region, name),
        display_name: display_name.into(),
        fifo,
        created_at: now(host),
    };
    checked(
        tx.execute(
            "INSERT INTO aws_sns_topics VALUES(?,?,?,?,?,?)",
            params![region, name, t.arn, display_name, fifo, t.created_at],
        )? == 1,
    )?;
    expect_count(
        tx,
        1,
        "SELECT count(*) FROM aws_sns_topics WHERE arn=? AND region=? AND name=? AND display_name=? AND fifo=?",
        params![t.arn, region, name, display_name, fifo],
    )?;
    Ok((t, true))
}
pub(crate) fn get_topic(db: &Connection, arn: &str) -> Result<Topic> {
    db.query_row(
        "SELECT region,name,arn,display_name,fifo,created FROM aws_sns_topics WHERE arn=?",
        [arn],
        topic,
    )
    .optional()?
    .ok_or_else(missing)
}
pub(crate) fn list_topics(db: &Connection, region: &str) -> Result<Vec<Topic>> {
    let mut q=db.prepare("SELECT region,name,arn,display_name,fifo,created FROM aws_sns_topics WHERE region=? ORDER BY arn")?;
    Ok(q.query_map([region], topic)?
        .collect::<rusqlite::Result<_>>()?)
}
fn ids(db: &Connection, sql: &str, arn: &str) -> Result<Vec<String>> {
    let mut q = db.prepare(sql)?;
    Ok(q.query_map([arn], |r| r.get(0))?
        .collect::<rusqlite::Result<_>>()?)
}
fn no_deliveries(db: &Connection, column: &str, ids: &[String]) -> Result<()> {
    for chunk in ids.chunks(200) {
        let slots = vec!["?"; chunk.len()].join(",");
        expect_count(
            db,
            0,
            &format!("SELECT count(*) FROM aws_sns_deliveries WHERE {column} IN ({slots})"),
            rusqlite::params_from_iter(chunk),
        )?;
    }
    Ok(())
}
pub(crate) fn delete_topic(tx: &Transaction<'_>, arn: &str) -> Result<()> {
    match require(tx, arn) {
        Err(e) if e.0 == "NotFoundException" => return Ok(()),
        result => {
            result?;
        }
    }
    let messages = ids(tx, "SELECT id FROM aws_sns_messages WHERE topic_arn=?", arn)?;
    let subs = ids(
        tx,
        "SELECT arn FROM aws_sns_subscriptions WHERE topic_arn=?",
        arn,
    )?;
    tx.execute("DELETE FROM aws_sns_deliveries WHERE message_id IN (SELECT id FROM aws_sns_messages WHERE topic_arn=?) OR subscription_arn IN (SELECT arn FROM aws_sns_subscriptions WHERE topic_arn=?)",[arn,arn])?;
    let tables = [
        "aws_sns_messages",
        "aws_sns_subscriptions",
        "aws_sns_notification_policies",
    ];
    for table in tables {
        tx.execute(&format!("DELETE FROM {table} WHERE topic_arn=?"), [arn])?;
    }
    checked(tx.execute("DELETE FROM aws_sns_topics WHERE arn=?", [arn])? == 1)?;
    for table in tables {
        expect_count(
            tx,
            0,
            &format!("SELECT count(*) FROM {table} WHERE topic_arn=?"),
            [arn],
        )?;
    }
    expect_count(
        tx,
        0,
        "SELECT count(*) FROM aws_sns_topics WHERE arn=?",
        [arn],
    )?;
    no_deliveries(tx, "message_id", &messages)?;
    no_deliveries(tx, "subscription_arn", &subs)
}

pub(crate) fn publish(
    tx: &Transaction<'_>,
    host: &dyn Host,
    topic: &Topic,
    message: &str,
    subject: &str,
) -> Result<(String, i64)> {
    publish_with_id(tx, host, topic, &id(host)?, message, subject)
}
