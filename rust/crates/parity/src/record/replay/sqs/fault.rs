//! Reapply the two batch rollback faults from sqs_batch_delete.py. SQL
//! and the affected fixture names are local constants, never recorded data.
use super::*;
use rusqlite::{Connection, OpenFlags, types::Value as Cell};
use std::path::Path;

type Rows = Vec<Vec<Cell>>;
fn rows(db: &Connection, query: &str) -> Result<Rows> {
    let mut stmt = db.prepare(query)?;
    let columns = stmt.column_count();
    let result = stmt
        .query_map([], |row| (0..columns).map(|i| row.get(i)).collect())?
        .collect::<rusqlite::Result<_>>()?;
    Ok(result)
}
fn snapshot(db: &Connection) -> Result<(Rows, Rows)> {
    Ok((
        rows(db, "SELECT * FROM aws_sqs_messages ORDER BY id")?,
        rows(db, "SELECT * FROM aws_sqs_queues ORDER BY region,name")?,
    ))
}
// Unlike cross-runtime normalization, a restart must preserve even the
// generated fields byte for byte, including the active delivery deadline.
#[derive(PartialEq)]
pub(crate) struct Restart {
    messages: Rows,
    queues: Rows,
    redrive: Rows,
    topics: Rows,
    policies: Rows,
    generations: Rows,
    subscriptions: Rows,
    publications: Rows,
    deliveries: Rows,
}

impl Restart {
    pub(crate) fn read(path: &Path) -> Result<Self> {
        let db = Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_ONLY)?;
        let (messages, queues) = snapshot(&db)?;
        let redrive = rows(&db, "SELECT * FROM aws_sqs_redrive ORDER BY region,name")?;
        Ok(Self {
            messages,
            queues,
            redrive,
            topics: rows(&db, "SELECT * FROM aws_sns_topics ORDER BY region,name")?,
            policies: rows(
                &db,
                "SELECT * FROM aws_sns_notification_policies ORDER BY generation",
            )?,
            generations: rows(
                &db,
                "SELECT * FROM sqlite_sequence WHERE name='aws_sns_notification_policies' ORDER BY seq",
            )?,
            subscriptions: rows(&db, "SELECT * FROM aws_sns_subscriptions ORDER BY arn")?,
            publications: rows(&db, "SELECT * FROM aws_sns_messages ORDER BY id")?,
            deliveries: rows(
                &db,
                "SELECT * FROM aws_sns_deliveries ORDER BY message_id,subscription_arn",
            )?,
        })
    }

    pub(crate) fn verify(self, path: &Path) -> Result<()> {
        ensure!(
            self == Self::read(path)?,
            "SQS or SNS rows changed during restart"
        );
        Ok(())
    }
}

pub(crate) struct Batch {
    db: Connection,
    before: Option<(Rows, Rows)>,
}
impl Tracker {
    pub(crate) fn inject(&mut self, path: &Path, body: &[u8]) -> Result<Option<Batch>> {
        let payload: Value = serde_json::from_slice(body)?;
        if !payload["QueueUrl"]
            .as_str()
            .is_some_and(|s| s.ends_with("/000000000000/faults"))
            || payload["Entries"][0]["Id"] != "first"
            || payload["Entries"][1]["Id"] != "second"
        {
            return Ok(None);
        }
        self.batch += 1;
        let db = Connection::open_with_flags(path, OpenFlags::SQLITE_OPEN_READ_WRITE)?;
        if self.batch == 1 {
            let changed = db.execute(
                "UPDATE aws_sqs_messages SET sent=0
                 WHERE region='us-east-1' AND queue='faults' AND body='fixture-expiry'",
                [],
            )?;
            ensure!(changed == 1, "missing expiry fixture");
        }
        for (i, label) in ["fault-first", "fault-second"].iter().enumerate() {
            let receipt = payload["Entries"][i]["ReceiptHandle"]
                .as_str()
                .context("batch receipt")?;
            let count: i64 = db.query_row(
                "SELECT count(*) FROM aws_sqs_messages
                 WHERE region='us-east-1' AND queue='faults' AND body=? AND receipt=?",
                [*label, receipt],
                |r| r.get(0),
            )?;
            ensure!(count == 1, "fault fixture receipt not current");
        }
        let action = match self.batch {
            1 => "RAISE(ABORT, 'private SQL diagnostic')",
            2 => "RAISE(IGNORE)",
            3 => return Ok(Some(Batch { db, before: None })),
            _ => anyhow::bail!("unexpected batch fault repetition"),
        };
        let before = snapshot(&db)?;
        db.execute_batch(&format!(
            "CREATE TRIGGER batch_fault BEFORE DELETE ON aws_sqs_messages
             WHEN OLD.region='us-east-1' AND OLD.queue='faults' AND OLD.body='fault-second'
             BEGIN SELECT {action}; END"
        ))?;
        Ok(Some(Batch {
            db,
            before: Some(before),
        }))
    }
}
impl Batch {
    pub(crate) fn verify(self) -> Result<()> {
        let Some(before) = self.before else {
            let count: i64 = self.db.query_row(
                "SELECT count(*) FROM aws_sqs_messages WHERE region='us-east-1' AND queue='faults'",
                [],
                |r| r.get(0),
            )?;
            ensure!(count == 0, "batch left acknowledged or expired messages");
            return Ok(());
        };
        self.db.execute_batch("DROP TRIGGER batch_fault")?;
        ensure!(
            snapshot(&self.db)? == before,
            "SQS failed batch did not roll back"
        );
        Ok(())
    }
}

#[test]
fn restart_rejects_changed_visibility_deadlines_and_policy_sequences() -> Result<()> {
    let path = tempfile::NamedTempFile::new()?;
    let db = Connection::open(path.path())?;
    db.execute_batch(
        "CREATE TABLE aws_sqs_queues(region TEXT, name TEXT);
         CREATE TABLE aws_sqs_redrive(region TEXT, name TEXT);
         CREATE TABLE aws_sqs_messages(id TEXT, visible REAL);
         CREATE TABLE aws_sns_topics(region TEXT, name TEXT);
         CREATE TABLE aws_sns_notification_policies(generation INTEGER PRIMARY KEY AUTOINCREMENT);
         CREATE TABLE aws_sns_subscriptions(arn TEXT);
         CREATE TABLE aws_sns_messages(id TEXT);
         CREATE TABLE aws_sns_deliveries(message_id TEXT, subscription_arn TEXT);
         INSERT INTO aws_sqs_messages VALUES('one', 200.125);",
    )?;
    Restart::read(path.path())?.verify(path.path())?;
    let before = Restart::read(path.path())?;
    db.execute("UPDATE aws_sqs_messages SET visible=200.126", [])?;
    assert!(before.verify(path.path()).is_err());
    let before = Restart::read(path.path())?;
    db.execute_batch(
        "INSERT INTO aws_sns_notification_policies DEFAULT VALUES;
                      DELETE FROM aws_sns_notification_policies;",
    )?;
    assert!(before.verify(path.path()).is_err());
    Ok(())
}
