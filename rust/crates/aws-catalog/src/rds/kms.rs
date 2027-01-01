//! Read only KMS metadata inside the caller's RDS transaction. Aliases are
//! optional in older stores. Resolution never creates tables or reaps keys.
use crate::{references::Result, store};
use regex::Regex;
use rusqlite::{OptionalExtension, Transaction};
use std::sync::LazyLock;

const REGIONS: &[&str] = &["us-east-1", "us-west-2", "ap-northeast-1", "eu-west-1"];
const ACCOUNT: &str = "000000000000";
const POLICY: &str = r#"{"Version":"2012-10-17","Id":"key-default-1","Statement":[{"Sid":"Enable IAM User Permissions","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"kms:*","Resource":"*"}]}"#;
static UUID: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$").unwrap()
});

struct Alias {
    id: String,
    target_created: f64,
    created: f64,
    updated: f64,
}

fn alias(tx: &Transaction<'_>, region: &str, name: &str) -> store::Result<Option<Alias>> {
    let created: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='aws_kms_aliases')",
        [],
        |r| r.get(0),
    )?;
    if !created
        || name.len() > 256
        || name.starts_with("alias/aws/")
        || !name.strip_prefix("alias/").is_some_and(|suffix| {
            !suffix.is_empty()
                && suffix
                    .bytes()
                    .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'/' | b'_' | b'-'))
        })
    {
        return Ok(None);
    }
    let sql = "SELECT key_id,target_created,created,updated
        FROM aws_kms_aliases WHERE region=? AND name=?";
    Ok(tx
        .query_row(sql, [region, name], |r| {
            Ok(Alias {
                id: r.get(0)?,
                target_created: r.get(1)?,
                created: r.get(2)?,
                updated: r.get(3)?,
            })
        })
        .optional()?)
}

fn key_id<'a>(prefix: &str, key: &'a str) -> Option<&'a str> {
    let id = if key.starts_with("arn:") {
        key.strip_prefix(prefix)?.strip_prefix("key/")?
    } else {
        key
    };
    UUID.is_match(id).then_some(id)
}

fn state(tx: &Transaction<'_>, region: &str, id: &str) -> store::Result<Option<(f64, bool)>> {
    let sql = "SELECT k.description,k.created,k.state,length(CAST(k.material AS BLOB)),k.encryptions,k.policy,d.due_ms
         FROM aws_kms_keys k LEFT JOIN aws_kms_pending_deletions d USING(region,key_id)
         WHERE k.region=? AND k.key_id=?";
    let row = tx
        .query_row(sql, [region, id], |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, f64>(1)?,
                r.get::<_, String>(2)?,
                r.get::<_, i64>(3)?,
                r.get::<_, i64>(4)?,
                r.get::<_, String>(5)?,
                r.get::<_, Option<i64>>(6)?,
            ))
        })
        .optional()?;
    let Some((description, created, state, size, count, policy, due)) = row else {
        return Ok(None);
    };
    if description.chars().count() > 8192
        || created <= 0.0
        || !created.is_finite()
        || !matches!(state.as_str(), "Enabled" | "Disabled")
        || size != 32
        || !(0..=(1_i64 << 32)).contains(&count)
        || policy != POLICY
    {
        return Err(store::Error::Invalid("invalid persisted KMS key state"));
    }
    if due.is_some_and(|d| d <= 0 || state != "Disabled") {
        return Err(store::Error::Invalid(
            "invalid persisted KMS pending deletion",
        ));
    }
    Ok(Some((created, state == "Enabled")))
}

pub fn kms_enabled(tx: &Transaction<'_>, region: &str, key: &str) -> Result<bool> {
    if !REGIONS.contains(&region) {
        return Ok(false);
    }
    let prefix = format!("arn:aws:kms:{region}:{ACCOUNT}:");
    let name = key.strip_prefix(&prefix).unwrap_or(key);
    let binding = if name.starts_with("alias/") {
        let Some(binding) = alias(tx, region, name)? else {
            return Ok(false);
        };
        Some(binding)
    } else {
        None
    };
    let target = binding.as_ref().map_or(key, |a| a.id.as_str());
    let Some(id) = key_id(&prefix, target) else {
        return Ok(false);
    };
    let Some((created, enabled)) = state(tx, region, id)? else {
        return Ok(false);
    };
    if let Some(a) = binding
        && (a.target_created != created
            || a.created <= 0.0
            || !a.created.is_finite()
            || a.updated < a.created
            || !a.updated.is_finite())
    {
        return Err(store::Error::Invalid("invalid persisted KMS alias state").into());
    }
    Ok(enabled)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::store::testing::db;
    const REGION: &str = "us-east-1";
    const KEY: &str = "01234567-89ab-4cde-8abc-0123456789ab";
    fn insert(tx: &Transaction<'_>) {
        tx.execute("INSERT INTO aws_kms_keys(region,key_id,description,created,state,material,encryptions,policy)
        VALUES(?1,?2,'test',1.5,'Enabled',zeroblob(32),0,?3)",[REGION,KEY,POLICY]).unwrap();
    }

    #[test]
    fn reads_only_the_requested_region_and_account() {
        let db = db();
        let tx = db.unchecked_transaction().unwrap();
        let arn = format!("arn:aws:kms:{REGION}:{ACCOUNT}:key/{KEY}");
        assert!(!kms_enabled(&tx, REGION, KEY).unwrap());
        insert(&tx);
        assert!(kms_enabled(&tx, REGION, KEY).unwrap());
        assert!(kms_enabled(&tx, REGION, &arn).unwrap());
        assert!(!kms_enabled(&tx, "us-west-2", KEY).unwrap());
        for other in [
            arn.replace(REGION, "us-west-2"),
            arn.replace(ACCOUNT, "123456789012"),
            KEY.to_uppercase(),
            format!("key/{KEY}"),
        ] {
            assert!(!kms_enabled(&tx, REGION, &other).unwrap());
        }
        tx.execute("UPDATE aws_kms_keys SET state='Disabled'", [])
            .unwrap();
        assert!(!kms_enabled(&tx, REGION, KEY).unwrap());
        tx.execute(
            "INSERT INTO aws_kms_pending_deletions VALUES(?1,?2,1,7,604800001)",
            [REGION, KEY],
        )
        .unwrap();
        assert!(!kms_enabled(&tx, REGION, &arn).unwrap());
        tx.execute("UPDATE aws_kms_keys SET state='Enabled'", [])
            .unwrap();
        assert!(kms_enabled(&tx, REGION, KEY).is_err());
    }

    #[test]
    fn alias_uses_the_original_target_creation_time() {
        let db = db();
        let tx = db.unchecked_transaction().unwrap();
        insert(&tx);
        let name = "alias/test/database";
        let arn = format!("arn:aws:kms:{REGION}:{ACCOUNT}:{name}");
        assert!(!kms_enabled(&tx, REGION, name).unwrap());
        tx.execute_batch(
            "CREATE TABLE aws_kms_aliases (
          region TEXT NOT NULL,name TEXT NOT NULL,key_id TEXT NOT NULL,target_created REAL NOT NULL,
          created REAL NOT NULL,updated REAL NOT NULL,PRIMARY KEY(region,name),
          FOREIGN KEY(region,key_id) REFERENCES aws_kms_keys(region,key_id) ON DELETE RESTRICT);",
        )
        .unwrap();
        assert!(!kms_enabled(&tx, REGION, name).unwrap());
        for alias in [name, "alias/aws/test", "alias/not.valid", "alias/"] {
            tx.execute(
                "INSERT INTO aws_kms_aliases VALUES(?,?,?,1.5,2,3)",
                [REGION, alias, KEY],
            )
            .unwrap();
            assert_eq!(kms_enabled(&tx, REGION, alias).unwrap(), alias == name);
        }
        assert!(kms_enabled(&tx, REGION, &arn).unwrap());
        assert!(!kms_enabled(&tx, REGION, &arn.replace(REGION, "eu-west-1")).unwrap());
        tx.execute("UPDATE aws_kms_keys SET state='Disabled'", [])
            .unwrap();
        assert!(!kms_enabled(&tx, REGION, name).unwrap());
        tx.execute("UPDATE aws_kms_keys SET created=2", []).unwrap();
        assert!(kms_enabled(&tx, REGION, name).is_err());
        tx.execute("UPDATE aws_kms_keys SET policy='{}'", [])
            .unwrap();
        assert!(kms_enabled(&tx, REGION, KEY).is_err());
    }
}
