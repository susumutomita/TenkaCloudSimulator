//! Builtin managed policies share a database with customer policies. The
//! slash-prefixed keys, default versions, and dates come from iam_builtin.go.
pub mod identity;
pub mod roles;

use rusqlite::{OptionalExtension, Transaction, params};
use tenka_sim_core::schema::Result;
use tenka_sim_rules::aws::iam::{Attachment, INVALID, Pin, Policy, acknowledged};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const PINS: &[Pin] = include!(concat!(env!("OUT_DIR"), "/iam_pins.rs"));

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
        if let Some(next) = pin.initialize(count) {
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
                    next
                ],
            )?;
            acknowledged(inserted)?;
            acknowledged(tx.execute(
                "INSERT INTO aws_iam_managed_policy_versions VALUES(?,?,?,?,?)",
                params![pin.key, pin.id, pin.version, pin.document, pin.updated],
            )?)?;
        }
        verify(tx, pin)?;
    }
    Ok(())
}

fn verify(tx: &Transaction<'_>, pin: &Pin) -> Result<()> {
    let policy = tx.query_row(
        "SELECT name,policy_id,path,description,created,updated,default_version,next_version,deleted
        FROM aws_iam_managed_policies WHERE name=?",
        [pin.key],
        |row| Ok(Policy {
            name: row.get(0)?,
            id: row.get(1)?,
            path: row.get(2)?,
            description: row.get(3)?,
            created: row.get(4)?,
            updated: row.get(5)?,
            version: row.get(6)?,
            next: row.get(7)?,
            deleted: row.get(8)?,
        }),
    ).optional()?;
    pin.verify(policy)?;
    let mut versions = tx.prepare(
        "SELECT version_number,document,created FROM aws_iam_managed_policy_versions
             WHERE policy_name=? AND policy_id=?",
    )?;
    let mut rows = versions.query([pin.key, pin.id])?;
    let version = rows.next()?.ok_or(INVALID)?;
    let created = version.get::<_, String>(2)?;
    // Go compares the version timestamp after formatting to whole seconds.
    let date = OffsetDateTime::parse(&created, &Rfc3339).map_err(|_| INVALID)?;
    let number = version.get(0)?;
    let document: String = version.get(1)?;
    pin.verify_version(
        number,
        &document,
        &date.replace_nanosecond(0)?.format(&Rfc3339)?,
        rows.next()?.is_some(),
    )?;
    verify_attachments(tx, pin)
}

fn verify_attachments(tx: &Transaction<'_>, pin: &Pin) -> Result<()> {
    let mut query = tx.prepare(
        "SELECT a.role_name,a.role_id,r.role_id,r.deleted,a.policy_id
            FROM aws_iam_role_managed_policies a LEFT JOIN aws_iam_roles r ON r.name=a.role_name
            WHERE a.policy_name=?",
    )?;
    let mut roles = query.query([pin.key])?;
    let mut count = 0;
    while let Some(row) = roles.next()? {
        count += 1;
        pin.verify_attachment(
            count,
            Attachment {
                name: row.get(0)?,
                attached: row.get(1)?,
                current: row.get(2)?,
                deleted: row.get(3)?,
                policy: row.get(4)?,
            },
        )?;
    }
    // Go's read also fails if the boundary-usage lookup cannot be made.
    tx.query_row(
        "SELECT count(*) FROM aws_iam_role_boundaries WHERE policy_name=?",
        [pin.key],
        |r| r.get::<_, i64>(0),
    )?;
    Ok(())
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

#[test]
fn pin_rejects_stale_attachments_and_extra_versions() {
    let pin = &PINS[0];
    let role = || Attachment {
        name: "exercise".into(),
        attached: "AROA0123456789ABCDEF".into(),
        current: "AROA0123456789ABCDEF".into(),
        deleted: 0,
        policy: pin.id.into(),
    };
    assert_eq!(pin.verify_attachment(1000, role()), Ok(()));
    assert_eq!(pin.verify_attachment(1001, role()), Err(INVALID));
    let mut stale = role();
    stale.attached = "AROA0123456789ABCDE0".into();
    assert_eq!(pin.verify_attachment(1, stale), Err(INVALID));
    assert_eq!(
        pin.verify_version(pin.version, pin.document, pin.updated, true),
        Err(INVALID)
    );
}
