//! A replay is looked up only after authorization. Service-specific
//! reauthorization uses the original ARN after releasing the transaction.
use super::{
    Canonical, Error, Fault, Result, Row, fingerprint, read::find_arn, write::exactly_one,
};
use crate::model::Shape;
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use std::collections::BTreeMap;
#[cfg(test)]
mod tests;

const DAY: i64 = 24 * 3600;
const MISMATCH: &str = "The client token was already used with different parameters.";
pub fn lifetime(service: &str, operation: &str) -> i64 {
    match (service, operation) {
        ("appflow" | "ds-data" | "wickr", _)
        | ("devops-agent", "CreateAgentSpace")
        | ("supplychain", "SendDataIntegrationEvent") => 8 * 3600,
        ("continuum", _) | ("m2", "CreateEnvironment") => 3600,
        ("mediaconvert", _) => 60,
        _ => DAY,
    }
}
pub fn member(ec2: bool, shape: &Shape) -> Option<&str> {
    shape
        .members
        .iter()
        .find(|(name, m)| m.idempotency_token || (ec2 && name.as_str() == "ClientToken"))
        .map(|(k, _)| k.as_str())
}

#[derive(Debug, PartialEq)]
pub enum Replay {
    Miss,
    Current(Box<Row>),
    /// The billing adapter must check access to this resource before
    /// returning a modeled conflict. No stored fields may be exposed.
    CheckBillingConflict(String),
}
pub struct Intent<'a> {
    operation: &'a str,
    row: &'a Row,
    token: &'a str,
    digest: String,
}
type Input = BTreeMap<String, Canonical>;
fn appflow(input: &Input) -> Result<String> {
    let mut safe = input.clone();
    if let Some(Canonical::Object(config)) = safe.get_mut("connectorProfileConfig") {
        config.remove("connectorProfileCredentials");
    }
    Ok(fingerprint(&safe, &["clientToken"])?)
}
fn mismatch(message: &str) -> Error {
    Error::Fault(Fault {
        kind: "mismatch".into(),
        message: message.into(),
    })
}
impl<'a> Intent<'a> {
    pub fn new(
        row: &'a Row,
        operation: &'a str,
        input: &'a Input,
        field: &str,
        override_digest: Option<&str>,
    ) -> Result<Option<Self>> {
        let Some(Canonical::String(token)) = input.get(field).filter(|_| !field.is_empty()) else {
            return Ok(None);
        };
        if token.is_empty() {
            return Ok(None);
        }
        let digest = if row.service == "appflow" {
            appflow(input)?
        } else if let Some(value) = override_digest.filter(|d| !d.is_empty()) {
            value.into()
        } else {
            fingerprint(input, &[field])?
        };
        Ok(Some(Self {
            row,
            operation,
            token,
            digest,
        }))
    }
    /// The request that recorded the token, and what it recorded of its result.
    fn previous(&self, db: &Connection, now: i64) -> Result<Option<(String, String)>> {
        let r = self.row;
        Ok(db.query_row("SELECT fingerprint, arn FROM aws_catalog_idempotency WHERE service=? AND region=? AND operation=? AND token=? AND created>?",params![r.service,r.region,self.operation,self.token,now.saturating_sub(lifetime(&r.service,self.operation))],|r|Ok((r.get::<_,String>(0)?,r.get::<_,String>(1)?))).optional()?)
    }
    /// What `record` kept of the same request in the place of an ARN, for an
    /// answer that needs more than the resource.
    pub fn outcome(&self, db: &Connection, now_seconds: i64) -> Result<Option<String>> {
        match self.previous(db, now_seconds)? {
            Some((digest, _)) if digest != self.digest => Err(mismatch(MISMATCH)),
            previous => Ok(previous.map(|(_, outcome)| outcome)),
        }
    }
    fn lookup(&self, db: &Connection, now: i64, create: bool) -> Result<Replay> {
        let r = self.row;
        let previous = self.previous(db, now)?;
        let Some((digest, arn)) = previous else {
            return Ok(Replay::Miss);
        };
        if !create && r.service == "pcs" && r.arn != arn {
            return Err(mismatch(
                "The client token was already used for another resource.",
            ));
        }
        if digest != self.digest {
            if create && r.service == "billingconductor" {
                return Ok(Replay::CheckBillingConflict(arn));
            }
            return Err(mismatch(MISMATCH));
        }
        if !create {
            return Ok(Replay::Current(Box::new(find_arn(db, &r.service, &r.arn)?)));
        }
        match find_arn(db, &r.service, &arn) {
            Ok(current) if current.kind == r.kind => Ok(Replay::Current(Box::new(current))),
            Ok(_) | Err(Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
                Err(Error::Fault(Fault {
                    kind: "conflict".into(),
                    message: "The resource created with this client token no longer exists.".into(),
                }))
            }
            Err(e) => Err(e),
        }
    }
    pub fn create_replay(&self, tx: &Transaction<'_>, now_seconds: i64) -> Result<Replay> {
        self.lookup(tx, now_seconds, true)
    }
    pub fn update_replay(&self, db: &Connection, now_seconds: i64) -> Result<Replay> {
        self.lookup(db, now_seconds, false)
    }
    pub fn update_token(&self, tx: &Transaction<'_>, now_seconds: i64) -> Result<Replay> {
        let replay = self.update_replay(tx, now_seconds)?;
        if replay == Replay::Miss {
            if self.row.service == "appflow" {
                tx.execute("DELETE FROM aws_catalog_idempotency WHERE created<=? OR service='appflow' AND created<=?",params![now_seconds.saturating_sub(DAY),now_seconds.saturating_sub(lifetime("appflow",self.operation))])?;
                self.insert(tx, now_seconds)?;
            } else {
                self.record(tx, now_seconds)?;
            }
        }
        Ok(replay)
    }
    /// Call only on a miss. Roll back with the rest of the mutation on error.
    pub fn record(&self, tx: &Transaction<'_>, now: i64) -> Result<()> {
        let r = self.row;
        tx.execute("DELETE FROM aws_catalog_idempotency WHERE (service!='efs' OR operation!='CreateFileSystem') AND (created<=? OR service=? AND operation=? AND created<=?)",params![now.saturating_sub(DAY),r.service,self.operation,now.saturating_sub(lifetime(&r.service,self.operation))])?;
        self.insert(tx, now)
    }
    fn insert(&self, tx: &Transaction<'_>, now: i64) -> Result<()> {
        let r = self.row;
        let rows: i64 = tx.query_row("SELECT count(*) FROM aws_catalog_idempotency", [], |r| {
            r.get(0)
        })?;
        if rows >= 10000 {
            return Err(Error::Fault(Fault {
                kind: "limit".into(),
                message: "The simulator client-token budget is exhausted.".into(),
            }));
        }
        exactly_one(tx.execute(
            "INSERT INTO aws_catalog_idempotency VALUES(?,?,?,?,?,?,?)",
            params![
                r.service,
                r.region,
                self.operation,
                self.token,
                self.digest,
                r.arn,
                now
            ],
        ))
    }
}
