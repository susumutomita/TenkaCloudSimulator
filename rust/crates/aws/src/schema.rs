//! Singleton state created alongside the default AWS services.
use rusqlite::{OptionalExtension, Transaction};
use tenka_sim_core::schema::Result;
use tenka_sim_core::{Host, id};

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
    tx.execute_batch(
        "INSERT OR IGNORE INTO aws_catalog_sequence VALUES(1,1);
         INSERT OR IGNORE INTO aws_fsx_usage VALUES(1,0,0,16);
         INSERT OR IGNORE INTO aws_kinesisvideo_creation_clock VALUES(1,1);
         INSERT INTO aws_account_profile(account_id,name,created_ms)
           VALUES('000000000000','Local simulator account',
                  (SELECT created_ms FROM aws_catalog_origin WHERE id=1))
           ON CONFLICT(account_id) DO NOTHING;",
    )?;

    // Audit Manager starts after the last CloudTrail event per aws.Regions.
    for region in ["us-east-1", "us-west-2", "ap-northeast-1", "eu-west-1"] {
        tx.execute(
            "INSERT INTO aws_auditmanager_collection(region,seq)
             SELECT ?1,COALESCE(max(seq),0) FROM aws_cloudtrail_events WHERE region=?1
             ON CONFLICT DO NOTHING",
            [region],
        )?;
    }

    // Go uses randomblob(32) for these tables. Keep the entropy boundary
    // common to native and wasm, and never replace an existing authority.
    for table in [
        "aws_kms_grant_signer",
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
    for (table, column, error) in [
        (
            "aws_secret_settings",
            "cursor_key",
            "invalid secret cursor state",
        ),
        (
            "aws_logs_settings",
            "secret",
            "invalid persisted Logs cursor key",
        ),
        (
            "aws_app_scaling_settings",
            "page_key",
            "invalid Application Auto Scaling page key",
        ),
        (
            "aws_kinesis_authority",
            "key",
            "invalid Kinesis iterator authority",
        ),
    ] {
        insert_key(tx, host, table)?;
        let len: i64 = tx.query_row(
            &format!("SELECT length(CAST({column} AS BLOB)) FROM {table} WHERE id=1"),
            [],
            |row| row.get(0),
        )?;
        if len != 32 {
            return Err(error.into());
        }
    }

    // CloudWatch alarms store a hex string instead of a BLOB.
    let saved: Option<String> = tx
        .query_row(
            "SELECT secret FROM aws_cloudwatch_alarm_settings WHERE id=1",
            [],
            |row| row.get(0),
        )
        .optional()?;
    if let Some(key) = saved {
        if key.len() != 64 || !key.bytes().all(|b| b.is_ascii_hexdigit()) {
            return Err("invalid alarm cursor authority".into());
        }
    } else {
        tx.execute(
            "INSERT INTO aws_cloudwatch_alarm_settings VALUES(1,?)",
            [id::random_hex::<32>(host)?],
        )?;
    }
    Ok(())
}

fn insert_key(tx: &Transaction<'_>, host: &dyn Host, table: &'static str) -> Result<()> {
    let mut key = [0u8; 32];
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
        tx.execute_batch(include_str!("../../../generated/schema/default.sql"))?;
        Ok(())
    })
}
// Match OpenRePostMembers: omission never transfers an accessor to someone
// else. Check and reserve all requested pairs in the startup transaction.
pub fn bind_repost_members(tx: &rusqlite::Transaction<'_>, entries: &[String]) -> Result<()> {
    const INVALID: &str = "--repostspace-member requires a unique participant=accessor-id";
    const CONFLICT: &str =
        "cannot bind re:Post Private member, each participant and accessor must be unique";
    if entries.len() > 1000 {
        return Err("re:Post Private accepts up to 1000 member bindings".into());
    }
    let mut seen = std::collections::BTreeSet::new();
    let mut saved = tx.prepare("SELECT accessor FROM aws_repost_member_ids WHERE principal=?")?;
    let mut insert =
        tx.prepare("INSERT INTO aws_repost_member_ids(principal,accessor) VALUES(?,?)")?;
    for entry in entries {
        let (name, id) = entry.split_once('=').ok_or(INVALID)?;
        if !(1..=64).contains(&name.len())
            || !name
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
            || name == "simulator-admin"
            || !seen.insert(name)
            || matches!(id, "" | "." | "..")
            || id.chars().count() > 128
            || id
                .chars()
                .any(|c| c == '=' || c.is_control() || c.is_whitespace())
        {
            return Err(INVALID.into());
        }
        match saved
            .query_row([name], |row| row.get::<_, String>(0))
            .optional()?
        {
            Some(prior) if prior != id => {
                return Err("cannot reassign a re:Post Private member in this database".into());
            }
            Some(_) => {}
            None => {
                insert.execute([name, id]).map_err(|_| CONFLICT)?;
            }
        }
    }
    let count: i64 = tx.query_row("SELECT count(*) FROM aws_repost_member_ids", [], |r| {
        r.get(0)
    })?;
    if count > 1000 {
        return Err(
            "the re:Post Private database already has its maximum of 1000 member bindings".into(),
        );
    }
    Ok(())
}
