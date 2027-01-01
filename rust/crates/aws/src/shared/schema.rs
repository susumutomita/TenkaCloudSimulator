//! Singleton state created alongside the default AWS services.
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::schema::Result;
use tenka_sim_core::{Host, id};
use tenka_sim_rules::aws::{self as rules, Authority, KEY_BYTES, repost};

// Only a freshly created catalog has a known origin. A legacy catalog may
// legitimately lack both a creation date and an account profile.
pub fn bind_origin(tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
    tx.execute(
        "INSERT INTO aws_catalog_origin(id,created_ms) VALUES(1,?) ON CONFLICT(id) DO NOTHING",
        [host.unix_millis()],
    )?;
    Ok(())
}

pub fn bind(tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
    #[cfg(feature = "dynamodb")]
    crate::plans::check(tx)?;
    bind_kms(tx, host)?;
    #[cfg(feature = "dynamodb")]
    crate::dynamodb::store::check(tx).map_err(|e| e.1)?;
    crate::sqs::store::check(tx).map_err(|e| e.1)?;
    crate::sns::store::check(tx).map_err(|e| e.1)?;
    bind_sequence(tx)?;
    tx.execute(
        "INSERT OR IGNORE INTO aws_fsx_usage VALUES(1,?,?,?)",
        rules::FSX_START,
    )?;
    tx.execute(
        "INSERT OR IGNORE INTO aws_kinesisvideo_creation_clock VALUES(1,?)",
        [rules::VIDEO_START_MS],
    )?;
    tx.execute(
        "INSERT INTO aws_account_profile(account_id,name,created_ms)
           VALUES(?,?,(SELECT created_ms FROM aws_catalog_origin WHERE id=1))
           ON CONFLICT(account_id) DO NOTHING",
        [rules::ACCOUNT, rules::PROFILE],
    )?;

    // Audit Manager starts after the last CloudTrail event per aws.Regions.
    for region in rules::REGIONS {
        let last = tx.query_row(
            "SELECT max(seq) FROM aws_cloudtrail_events WHERE region=?",
            [region],
            |r| r.get(0),
        )?;
        tx.execute(
            "INSERT INTO aws_auditmanager_collection(region,seq) VALUES(?,?) ON CONFLICT DO NOTHING",
            (region, rules::audit_cursor(last)),
        )?;
    }

    // Go uses randomblob(32) for these tables. Keep the entropy boundary
    // common to native and wasm, and never replace an existing authority.
    for table in [
        "aws_org_key",
        "aws_guardduty_page_key",
        "aws_cloud9_cursor_key",
        "aws_codeguru_page_key",
        "aws_mgh_cursor_key",
        "aws_cloudmap_key",
    ] {
        insert_key(tx, host, table)?;
    }

    // These services additionally load and check their keys at startup.
    for (table, column, authority) in [
        ("aws_secret_settings", "cursor_key", Authority::Secrets),
        ("aws_logs_settings", "secret", Authority::Logs),
        ("aws_app_scaling_settings", "page_key", Authority::Scaling),
        ("aws_kinesis_authority", "key", Authority::Kinesis),
    ] {
        bind_authority(tx, host, table, column, authority)?;
    }

    // CloudWatch alarms store a hex string instead of a BLOB.
    let saved: Option<String> = tx
        .query_row(
            "SELECT secret FROM aws_cloudwatch_alarm_settings WHERE id=1",
            [],
            |row| row.get(0),
        )
        .optional()?;
    if rules::needs_alarm_key(saved.as_deref())? {
        tx.execute(
            "INSERT INTO aws_cloudwatch_alarm_settings VALUES(1,?)",
            [id::random_hex::<KEY_BYTES>(host)?],
        )?;
    }
    crate::monitoring::startup(tx, host).map_err(|e| e.1)?;
    Ok(())
}

/// Narrow profiles need the same pagination authority as the full Logs service.
pub fn bind_logs(tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
    bind_authority(tx, host, "aws_logs_settings", "secret", Authority::Logs)
}

fn bind_authority(
    tx: &Transaction<'_>,
    host: &dyn Host,
    table: &'static str,
    column: &'static str,
    authority: Authority,
) -> Result<()> {
    insert_key(tx, host, table)?;
    let len: i64 = tx.query_row(
        &format!("SELECT length(CAST({column} AS BLOB)) FROM {table} WHERE id=1"),
        [],
        |row| row.get(0),
    )?;
    authority.verify(len)?;
    Ok(())
}

/// Finish the deletions that became due while the Simulator was stopped.
pub fn bind_kms(tx: &Transaction<'_>, host: &dyn Host) -> Result<()> {
    crate::kms::store::reap(tx, host.unix_millis()).map_err(|_| "invalid KMS state")?;
    insert_key(tx, host, "aws_kms_grant_signer")
}

fn insert_key(tx: &Transaction<'_>, host: &dyn Host, table: &'static str) -> Result<()> {
    let mut key = [0u8; KEY_BYTES];
    host.random(&mut key)?;
    tx.execute(&format!("INSERT OR IGNORE INTO {table} VALUES(1,?)"), [key])?;
    Ok(())
}

#[cfg(all(test, not(target_family = "wasm")))]
mod tests {
    use super::*;
    use std::time::Duration;
    use tenka_sim_core::Task;

    struct Fixture(u8);
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            i64::from(self.0)
        }
        fn elapsed(&self) -> Duration {
            Duration::ZERO
        }
        fn random(&self, buf: &mut [u8]) -> std::result::Result<(), String> {
            buf.fill(self.0);
            Ok(())
        }
        fn log(&self, _: &str) {}
        fn sleep(&self, _: Duration) -> Task {
            panic!("unexpected sleep")
        }
        fn spawn(&self, _: Task) {
            panic!("unexpected task")
        }
    }

    #[test]
    fn restart_preserves_authorities_origin_and_counters() -> Result<()> {
        let mut db = super::test_db()?;
        let tx = db.transaction()?;
        bind_origin(&tx, &Fixture(10))?;
        bind(&tx, &Fixture(10))?;
        tx.execute_batch(
            "UPDATE aws_catalog_sequence SET next=8;
                          UPDATE aws_account_profile SET name='Updated';
                          UPDATE aws_fsx_usage SET next=24;
                          UPDATE aws_kinesisvideo_creation_clock SET last_ms=301;",
        )?;
        tx.commit()?;
        let tx = db.transaction()?;
        bind(&tx, &Fixture(11))?;
        let valid: bool = tx.query_row(
            "SELECT name='Updated' AND created_ms=10 AND
                (SELECT next FROM aws_catalog_sequence)=8 AND
                (SELECT next FROM aws_fsx_usage)=24 AND
                (SELECT last_ms FROM aws_kinesisvideo_creation_clock)=301 AND
                (SELECT secret FROM aws_cloudwatch_alarm_settings)=? AND
                (SELECT cursor_key FROM aws_secret_settings)=?
             FROM aws_account_profile WHERE account_id='000000000000'",
            rusqlite::params!["0a".repeat(32), [10u8; 32]],
            |row| row.get(0),
        )?;
        assert!(valid);
        tx.execute(
            "UPDATE aws_cloudwatch_alarm_settings SET secret=?",
            ["z".repeat(64)],
        )?;
        assert_eq!(
            bind(&tx, &Fixture(12)).unwrap_err().to_string(),
            "invalid alarm cursor authority"
        );
        Ok(())
    }

    #[test]
    fn legacy_profile_omits_unknown_date_and_audit_starts_after_existing_events() -> Result<()> {
        let mut db = super::test_db()?;
        let tx = db.transaction()?;
        tx.execute_batch("INSERT INTO aws_cloudtrail_events(region,event_id,event_s,source,name,read_only,username,access_key,record)
            VALUES ('us-east-1','first',0,'','','','','',''),('eu-west-1','second',0,'','','','','','');")?;
        bind(&tx, &Fixture(1))?;
        tx.execute("DELETE FROM aws_cloudtrail_events", [])?;
        bind(&tx, &Fixture(2))?;
        let valid: bool = tx.query_row(
            "SELECT created_ms IS NULL AND
                (SELECT count(*) FROM aws_auditmanager_collection)=4 AND
                (SELECT seq FROM aws_auditmanager_collection WHERE region='eu-west-1')=2 AND
                (SELECT seq FROM aws_auditmanager_collection WHERE region='us-east-1')=1 AND
                (SELECT seq FROM aws_auditmanager_collection WHERE region='us-west-2')=0
             FROM aws_account_profile",
            [],
            |row| row.get(0),
        )?;
        assert!(valid);
        Ok(())
    }
}

pub fn is_fresh(tx: &Transaction<'_>) -> Result<bool> {
    let new_catalog = !tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='aws_catalog_resources')",
        [], |row| row.get::<_, bool>(0))?;
    Ok(new_catalog)
}
#[cfg(test)]
pub(crate) fn test_db() -> Result<rusqlite::Connection> {
    tenka_sim_core::schema::initialize(rusqlite::Connection::open_in_memory()?, |tx| {
        tx.execute_batch(include_str!("../../../../generated/schema/default.sql"))?;
        Ok(())
    })
}
// Match OpenRePostMembers: omission never transfers an accessor to someone
// else. Check and reserve all requested pairs in the startup transaction.
pub fn bind_repost_members(tx: &rusqlite::Transaction<'_>, entries: &[String]) -> Result<()> {
    if !repost::requested(entries.len())? {
        return Ok(());
    }
    let mut seen = std::collections::BTreeSet::new();
    let mut saved = tx.prepare("SELECT accessor FROM aws_repost_member_ids WHERE principal=?")?;
    let mut insert =
        tx.prepare("INSERT INTO aws_repost_member_ids(principal,accessor) VALUES(?,?)")?;
    for entry in entries {
        let (name, id) = entry.split_once('=').ok_or(repost::INVALID)?;
        repost::validate(name, id, !seen.insert(name))?;
        let prior = saved
            .query_row([name], |row| row.get::<_, String>(0))
            .optional()?;
        if repost::reserve(prior.as_deref(), id)? {
            insert.execute([name, id]).map_err(|_| repost::CONFLICT)?;
        }
    }
    let count = tx.query_row("SELECT count(*) FROM aws_repost_member_ids", [], |r| {
        r.get(0)
    })?;
    repost::capacity(count)?;
    Ok(())
}

#[test]
fn repost_omission_preserves_reservations_and_conflict_rolls_back() -> Result<()> {
    let mut db = test_db()?;
    db.execute_batch(include_str!("../../../../generated/schema/repostspace.sql"))?;
    let mut start = |entries: &[&str]| -> Result<()> {
        let tx = db.transaction()?;
        let options: Vec<_> = entries.iter().map(|s| String::from(*s)).collect();
        bind_repost_members(&tx, &options)?;
        tx.commit()?;
        Ok(())
    };
    start(&["alice=A", "bob=B"])?;
    start(&[])?;
    assert!(start(&["carol=C", "alice=D"]).is_err());
    assert_eq!(
        start(&["dave=A"]).unwrap_err().to_string(),
        repost::CONFLICT
    );
    assert_eq!(
        start(&["alice=A", "alice=A"]).unwrap_err().to_string(),
        repost::INVALID
    );
    start(&["alice=A", "carol=D"])?;
    let count: i64 = db.query_row("SELECT count(*) FROM aws_repost_member_ids", [], |r| {
        r.get(0)
    })?;
    assert_eq!(count, 3);
    Ok(())
}

pub fn bind_sequence(tx: &Transaction<'_>) -> Result<()> {
    tx.execute(
        "INSERT OR IGNORE INTO aws_catalog_sequence VALUES(1,?)",
        [rules::NEXT_SEQUENCE],
    )?;
    Ok(())
}
