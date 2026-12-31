// SPDX-License-Identifier: MIT
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.
//! Local KMS key operations. Only metadata crosses the response boundary.
use super::{Error, Input, Result};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use tenka_sim_core::Host;
use tenka_sim_rules::aws::{ACCOUNT, REGIONS};
mod deletion;
mod list;
#[cfg(test)]
mod tests;
pub use deletion::{begin, invalid_state, reap, write};

pub const DEFAULT_POLICY: &str = r#"{"Version":"2012-10-17","Id":"key-default-1","Statement":[{"Sid":"Enable IAM User Permissions","Effect":"Allow","Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"kms:*","Resource":"*"}]}"#;
pub const MAX_ENCRYPTIONS: i64 = 1 << 32;

pub fn uuid(value: &str) -> bool {
    value.len() == 36
        && value.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            14 => b == b'4',
            19 => matches!(b, b'8' | b'9' | b'a' | b'b'),
            _ => b.is_ascii_digit() || (b'a'..=b'f').contains(&b),
        })
}

pub fn arn(region: &str, id: &str) -> String {
    format!("arn:aws:kms:{region}:{ACCOUNT}:key/{id}")
}

pub fn id<'a>(region: &str, key: &'a str) -> Result<&'a str> {
    let key = key.strip_prefix(&arn(region, "")).unwrap_or(key);
    if REGIONS.contains(&region) && uuid(key) {
        Ok(key)
    } else {
        Err(Error::invalid())
    }
}

pub fn require_one(n: usize) -> Result<()> {
    if n == 1 {
        Ok(())
    } else {
        Err(Error::internal())
    }
}

// Do not derive Debug or Serialize on a struct containing key material.
pub struct Key {
    pub id: String,
    pub created: f64,
    pub state: String,
    pub material: Vec<u8>,
    pub encryptions: i64,
    description: String,
    due: Option<i64>,
}

fn seconds(ms: i64) -> Value {
    if ms % 1000 == 0 {
        json!(ms / 1000)
    } else {
        json!(ms as f64 / 1000.0)
    }
}

impl Key {
    pub fn metadata(&self, region: &str) -> Value {
        let mut result = json!({
            "AWSAccountId":ACCOUNT,"KeyId":self.id,"Arn":arn(region,&self.id),
            "CreationDate":self.created,"Enabled":self.state=="Enabled",
            "Description":self.description,"KeyUsage":"ENCRYPT_DECRYPT","KeyState":self.state,
            "Origin":"AWS_KMS","KeyManager":"CUSTOMER","KeySpec":"SYMMETRIC_DEFAULT",
            "EncryptionAlgorithms":["SYMMETRIC_DEFAULT"],"MultiRegion":false
        });
        if self.created.fract() == 0.0 && self.created < i64::MAX as f64 {
            result["CreationDate"] = json!(self.created as i64);
        }
        if let Some(due) = self.due {
            result["DeletionDate"] = seconds(due);
        }
        result
    }
}

pub fn read(db: &Connection, region: &str, id: &str) -> Result<Key> {
    let query = "SELECT k.description,k.created,k.state,k.material,k.encryptions,k.policy,d.due_ms
        FROM aws_kms_keys k LEFT JOIN aws_kms_pending_deletions d USING(region,key_id)
        WHERE k.region=? AND k.key_id=?";
    let (mut key, policy) = db
        .query_row(query, [region, id], |r| {
            Ok((
                Key {
                    id: id.into(),
                    description: r.get(0)?,
                    created: r.get(1)?,
                    state: r.get(2)?,
                    material: r.get(3)?,
                    encryptions: r.get(4)?,
                    due: r.get(6)?,
                },
                r.get::<_, String>(5)?,
            ))
        })
        .optional()?
        .ok_or(Error(
            "NotFoundException",
            "KMS key does not exist in this local region.",
        ))?;
    if !REGIONS.contains(&region)
        || !uuid(id)
        || key.description.chars().count() > 8192
        || key.created <= 0.0
        || !key.created.is_finite()
        || !matches!(key.state.as_str(), "Enabled" | "Disabled")
        || key.material.len() != 32
        || !(0..=MAX_ENCRYPTIONS).contains(&key.encryptions)
        || policy != DEFAULT_POLICY
    {
        return Err(Error::internal());
    }
    if let Some(due) = key.due {
        if due <= 0 || key.state != "Disabled" {
            return Err(Error::internal());
        }
        key.state = "PendingDeletion".into();
    }
    Ok(key)
}

fn create(db: &mut Connection, host: &dyn Host, region: &str, description: &str) -> Result<Value> {
    if !REGIONS.contains(&region) || description.chars().count() > 8192 {
        return Err(Error::invalid());
    }
    let mut material = vec![0; 32];
    host.random(&mut material).map_err(|_| Error::internal())?;
    let key = Key {
        id: crate::parameters::audit::uuid(host).map_err(|_| Error::internal())?,
        created: host.unix_millis() as f64 / 1000.0,
        description: description.into(),
        state: "Enabled".into(),
        encryptions: 0,
        due: None,
        material,
    };
    let tx = begin(db, host)?;
    let count: i64 = tx.query_row("SELECT count(*) FROM aws_kms_keys", [], |r| r.get(0))?;
    if count >= 1000 {
        return Err(Error(
            "LimitExceededException",
            "Local KMS key limit reached.",
        ));
    }
    require_one(tx.execute(
        "INSERT INTO aws_kms_keys VALUES(?,?,?,?,'Enabled',?,0,?)",
        params![
            region,
            key.id,
            description,
            key.created,
            key.material,
            DEFAULT_POLICY
        ],
    )?)?;
    tx.commit()?;
    Ok(json!({"KeyMetadata":key.metadata(region)}))
}

pub fn run(
    db: &mut Connection,
    host: &dyn Host,
    region: &str,
    op: &str,
    input: &Input,
) -> Result<Value> {
    match op {
        "CreateKey" => return create(db, host, region, &input.description),
        "ListKeys" => return list::keys(db, host, region, input.limit, &input.marker),
        "ScheduleKeyDeletion" if !(7..=30).contains(&input.pending_window_in_days) => {
            return Err(Error::invalid());
        }
        _ => {}
    }
    let parsed = id(region, &input.key_id)?;
    let (tx, now) = deletion::begin_at(db, host)?;
    let key = read(&tx, region, parsed)?;
    let out = match op {
        "DescribeKey" => json!({"KeyMetadata":key.metadata(region)}),
        "GetKeyPolicy" => json!({"Policy":DEFAULT_POLICY,"PolicyName":"default"}),
        "EnableKey" | "DisableKey" => {
            if key.state == "PendingDeletion" {
                return Err(invalid_state());
            }
            let state = if op == "EnableKey" {
                "Enabled"
            } else {
                "Disabled"
            };
            require_one(tx.execute(
                "UPDATE aws_kms_keys SET state=? WHERE region=? AND key_id=?",
                [state, region, parsed],
            )?)?;
            Value::Null
        }
        "ScheduleKeyDeletion" => {
            deletion::schedule(&tx, region, &key, now, input.pending_window_in_days)?
        }
        "CancelKeyDeletion" => deletion::cancel(&tx, region, &key)?,
        _ => return Err(Error::invalid()),
    };
    tx.commit()?;
    Ok(out)
}
