//! Builtin managed policies share a database with customer policies. The
//! slash-prefixed keys, default versions, and dates come from iam_builtin.go.
use rusqlite::{Transaction, params};
use tenka_sim_core::schema::Result;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

struct Pin {
    key: &'static str,
    id: &'static str,
    path: &'static str,
    description: &'static str,
    created: &'static str,
    updated: &'static str,
    document: &'static str,
    version: i64,
}
const PINS: &[Pin] = include!(concat!(env!("OUT_DIR"), "/iam_pins.rs"));
const INVALID: &str = "invalid persisted local IAM managed policy state";

/// All pins belong to the caller's transaction. Their dates are fixed,
/// independent of the simulator clock.
pub fn bind(tx: &Transaction<'_>, _host: &dyn tenka_sim_core::Host) -> Result<()> {
    initialize(tx)
}

fn initialize(tx: &Transaction<'_>) -> Result<()> {
    for pin in PINS {
        let count: i64 = tx.query_row(
            "SELECT count(*) FROM aws_iam_managed_policies WHERE name=?",
            [pin.key],
            |r| r.get(0),
        )?;
        if count == 0 {
            let inserted = tx.execute(
                "INSERT INTO aws_iam_managed_policies VALUES(?,?,?,?,?,?,?,?,0)",
                params![
                    pin.key,
                    pin.id,
                    pin.path,
                    pin.description,
                    pin.created,
                    pin.updated,
                    pin.version,
                    pin.version + 1
                ],
            )?;
            if inserted != 1
                || tx.execute(
                    "INSERT INTO aws_iam_managed_policy_versions VALUES(?,?,?,?,?)",
                    params![pin.key, pin.id, pin.version, pin.document, pin.updated],
                )? != 1
            {
                return Err("local IAM required write was not acknowledged".into());
            }
        }
        pin.verify(tx)?;
    }
    Ok(())
}

impl Pin {
    fn verify(&self, tx: &Transaction<'_>) -> Result<()> {
        let mut policies = tx.prepare(
            "SELECT name,policy_id,path,description,created,updated,default_version,next_version,deleted
             FROM aws_iam_managed_policies WHERE name=?",
        )?;
        let mut rows = policies.query([self.key])?;
        let row = rows
            .next()?
            .ok_or("The customer managed policy does not exist.")?;
        let deleted: i64 = row.get(8)?;
        if deleted == 1 {
            return Err("The customer managed policy does not exist.".into());
        }
        // Lookup uses NOCASE but the persisted builtin name must be exact.
        if row.get::<_, String>(0)? != self.key {
            return Err("The exact customer policy ARN does not exist.".into());
        }
        if deleted != 0
            || row.get::<_, String>(1)? != self.id
            || row.get::<_, String>(2)? != self.path
            || row.get::<_, String>(3)? != self.description
            || row.get::<_, String>(4)? != self.created
            || row.get::<_, String>(5)? != self.updated
            || row.get::<_, i64>(6)? != self.version
            || row.get::<_, i64>(7)? != self.version + 1
        {
            return Err(INVALID.into());
        }

        let mut versions = tx.prepare(
            "SELECT version_number,document,created FROM aws_iam_managed_policy_versions
             WHERE policy_name=? AND policy_id=?",
        )?;
        let mut rows = versions.query([self.key, self.id])?;
        let version = rows.next()?.ok_or(INVALID)?;
        let created = version.get::<_, String>(2)?;
        // Go compares the version timestamp after formatting to whole seconds.
        let date = OffsetDateTime::parse(&created, &Rfc3339).map_err(|_| INVALID)?;
        if version.get::<_, i64>(0)? != self.version
            || version.get::<_, String>(1)? != self.document
            || date.replace_nanosecond(0)?.format(&Rfc3339)? != self.updated
            || rows.next()?.is_some()
        {
            return Err(INVALID.into());
        }
        self.verify_attachments(tx)
    }

    fn verify_attachments(&self, tx: &Transaction<'_>) -> Result<()> {
        let mut query = tx.prepare(
            "SELECT a.role_name,a.role_id,r.role_id,r.deleted,a.policy_id
            FROM aws_iam_role_managed_policies a LEFT JOIN aws_iam_roles r ON r.name=a.role_name
            WHERE a.policy_name=?",
        )?;
        let mut roles = query.query([self.key])?;
        let mut count = 0;
        while let Some(row) = roles.next()? {
            count += 1;
            let name: String = row.get(0)?;
            let current: String = row.get(2)?;
            if count > 1000
                || !(1..=64).contains(&name.len())
                || !name
                    .bytes()
                    .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'-'))
                || !current.strip_prefix("AROA").is_some_and(|id| {
                    id.len() == 16 && id.bytes().all(|b| matches!(b, b'0'..=b'9' | b'A'..=b'F'))
                })
                || row.get::<_, String>(1)? != current
                || row.get::<_, i64>(3)? != 0
                || row.get::<_, String>(4)? != self.id
            {
                return Err(INVALID.into());
            }
        }
        // Go's read also fails if the boundary-usage lookup cannot be made.
        tx.query_row(
            "SELECT count(*) FROM aws_iam_role_boundaries WHERE policy_name=?",
            [self.key],
            |r| r.get::<_, i64>(0),
        )?;
        Ok(())
    }
}

#[test]
fn invalid_persisted_version_rolls_back_new_pins_without_repair() -> Result<()> {
    let mut db = crate::schema::test_db()?;
    let tx = db.transaction()?;
    initialize(&tx)?;
    initialize(&tx)?;
    tx.commit()?;

    let first = PINS[0].key;
    let last = PINS.last().unwrap().key;
    db.execute(
        "DELETE FROM aws_iam_managed_policy_versions WHERE policy_name=?",
        [first],
    )?;
    db.execute("DELETE FROM aws_iam_managed_policies WHERE name=?", [first])?;
    db.execute(
        "UPDATE aws_iam_managed_policy_versions SET document='{}' WHERE policy_name=?",
        [last],
    )?;

    let tx = db.transaction()?;
    assert_eq!(initialize(&tx).unwrap_err().to_string(), INVALID);
    tx.rollback()?;
    let count: i64 = db.query_row(
        "SELECT count(*) FROM aws_iam_managed_policies WHERE name=?",
        [first],
        |r| r.get(0),
    )?;
    assert_eq!(count, 0);
    let doc: String = db.query_row(
        "SELECT document FROM aws_iam_managed_policy_versions WHERE policy_name=?",
        [last],
        |r| r.get(0),
    )?;
    assert_eq!(doc, "{}");
    Ok(())
}
