//! The rows of queues and messages.
use crate::storage::{INTERNAL, QUOTA, Result, date, one, refuse, uuid};
use rusqlite::{OptionalExtension, Row, ToSql, Transaction, params};
use tenka_sim_core::{Host, id::random_hex};
use tenka_sim_rules::azure::queue::{MAX_QUEUES, fits};

pub(super) fn now(host: &dyn Host) -> i64 {
    host.unix_millis().div_euclid(1000)
}

pub(super) fn stamp(seconds: i64) -> Result<String> {
    date::format(seconds).ok_or(INTERNAL)
}

pub(super) fn exists(tx: &Transaction<'_>, queue: &str) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM azure_queues WHERE name=?)",
        [queue],
        |r| r.get(0),
    )?)
}

/// Whether the queue is new.
pub(super) fn create(tx: &Transaction<'_>, queue: &str) -> Result<bool> {
    if exists(tx, queue)? {
        return Ok(false);
    }
    let count: i64 = tx.query_row("SELECT count(*) FROM azure_queues", [], |r| r.get(0))?;
    if count >= MAX_QUEUES {
        return Err(QUOTA);
    }
    one(tx.execute("INSERT INTO azure_queues VALUES(?)", [queue])?)?;
    if !exists(tx, queue)? {
        return Err(INTERNAL);
    }
    Ok(true)
}

pub(super) fn delete(tx: &Transaction<'_>, queue: &str) -> Result<()> {
    remove(tx, "azure_queues", "name=?", &[&queue])?;
    let left: i64 = tx.query_row(
        "SELECT count(*) FROM azure_queue_messages WHERE queue=?",
        [queue],
        |r| r.get(0),
    )?;
    if left != 0 {
        return Err(INTERNAL);
    }
    Ok(())
}

/// Delete rows, and make sure that exactly the selected ones are gone. The
/// table and the condition are texts of this program.
pub(super) fn remove(
    tx: &Transaction<'_>,
    table: &str,
    filter: &str,
    values: &[&dyn ToSql],
) -> Result<()> {
    let count = || {
        tx.query_row(
            &format!("SELECT count(*) FROM {table} WHERE {filter}"),
            values,
            |r| r.get::<_, i64>(0),
        )
    };
    let before = count()?;
    let gone = tx.execute(&format!("DELETE FROM {table} WHERE {filter}"), values)?;
    if gone as i64 != before || count()? != 0 {
        return Err(INTERNAL);
    }
    Ok(())
}

const MESSAGES: &str = "azure_queue_messages";

/// Delete the messages that have expired, in one queue or in all.
pub(super) fn expire(tx: &Transaction<'_>, queue: Option<&str>, now: i64) -> Result<()> {
    match queue {
        Some(queue) => remove(tx, MESSAGES, "queue=? AND expires<=?", &[&queue, &now]),
        None => remove(tx, MESSAGES, "expires<=?", &[&now]),
    }
}

pub(super) fn clear(tx: &Transaction<'_>, queue: &str) -> Result<()> {
    remove(tx, MESSAGES, "queue=?", &[&queue])
}

/// Whether a text fits into the account, perhaps in place of another one.
pub(super) fn budget(tx: &Transaction<'_>, replaced: Option<&str>, text: &str) -> Result<()> {
    let (messages, stored) = tx.query_row(
        "SELECT count(*),coalesce(sum(length(CAST(text AS BLOB))),0) FROM azure_queue_messages",
        [],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    if !fits(messages, stored, replaced.map(str::len), text.len()) {
        return Err(QUOTA);
    }
    Ok(())
}

#[derive(Clone, PartialEq)]
pub(super) struct Message {
    pub id: String,
    pub text: String,
    pub receipt: String,
    pub inserted: i64,
    pub expires: i64,
    pub visible: i64,
    pub dequeues: i64,
}

const READ: &str = "SELECT id,text,receipt,inserted,expires,visible,dequeues
    FROM azure_queue_messages WHERE queue=?";

impl Message {
    pub(super) fn new(
        host: &dyn Host,
        text: String,
        inserted: i64,
        expires: i64,
        visible: i64,
    ) -> Result<Self> {
        let mut out = Self {
            id: uuid(host)?,
            text,
            receipt: String::new(),
            inserted,
            expires,
            visible,
            dequeues: 0,
        };
        out.renew(host)?;
        Ok(out)
    }

    /// The old receipt no longer opens the message.
    pub(super) fn renew(&mut self, host: &dyn Host) -> Result<()> {
        self.receipt = random_hex::<24>(host).map_err(|_| INTERNAL)?;
        Ok(())
    }

    fn read(r: &Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            id: r.get(0)?,
            text: r.get(1)?,
            receipt: r.get(2)?,
            inserted: r.get(3)?,
            expires: r.get(4)?,
            visible: r.get(5)?,
            dequeues: r.get(6)?,
        })
    }

    /// The message that the receipt opens.
    pub(super) fn open(
        tx: &Transaction<'_>,
        queue: &str,
        id: &str,
        receipt: &str,
        now: i64,
    ) -> Result<Self> {
        let found = tx
            .query_row(
                &format!("{READ} AND id=? AND expires>?"),
                params![queue, id, now],
                Self::read,
            )
            .optional()?
            .ok_or(refuse(404, "MessageNotFound"))?;
        if found.receipt != receipt {
            return Err(refuse(400, "PopReceiptMismatch"));
        }
        Ok(found)
    }

    /// The first messages that can be seen.
    pub(super) fn visible(
        tx: &Transaction<'_>,
        queue: &str,
        now: i64,
        count: i64,
    ) -> Result<Vec<Self>> {
        Ok(tx
            .prepare(&format!(
                "{READ} AND visible<=? AND expires>? ORDER BY seq LIMIT ?"
            ))?
            .query_map(params![queue, now, now, count], Self::read)?
            .collect::<rusqlite::Result<_>>()?)
    }

    pub(super) fn insert(&self, tx: &Transaction<'_>, queue: &str) -> Result<()> {
        one(tx.execute(
            "INSERT INTO azure_queue_messages(queue,id,text,inserted,expires,visible,receipt,dequeues)
             VALUES(?,?,?,?,?,?,?,?)",
            params![
                queue,
                self.id,
                self.text,
                self.inserted,
                self.expires,
                self.visible,
                self.receipt,
                self.dequeues
            ],
        )?)?;
        self.verify(tx, queue)
    }

    pub(super) fn update(&self, tx: &Transaction<'_>, queue: &str) -> Result<()> {
        one(tx.execute(
            "UPDATE azure_queue_messages SET text=?,visible=?,receipt=?,dequeues=? WHERE id=?",
            params![
                self.text,
                self.visible,
                self.receipt,
                self.dequeues,
                self.id
            ],
        )?)?;
        self.verify(tx, queue)
    }

    pub(super) fn delete(&self, tx: &Transaction<'_>, queue: &str) -> Result<()> {
        remove(tx, MESSAGES, "queue=? AND id=?", &[&queue, &self.id])
    }

    fn verify(&self, tx: &Transaction<'_>, queue: &str) -> Result<()> {
        let stored = tx.query_row(&format!("{READ} AND id=?"), [queue, &self.id], Self::read)?;
        if stored != *self {
            return Err(INTERNAL);
        }
        Ok(())
    }
}
