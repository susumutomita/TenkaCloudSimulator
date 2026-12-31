//! Account-wide Incident Manager replication settings. The catalog validates
//! the SDK model and supplies the selected identity, clock and team database.
//! Existing incident records can be managed locally without starting incidents.
#[path = "incident_replication/records.rs"]
mod records;
#[path = "incident_replication/settings.rs"]
mod settings;
use rusqlite::{Connection, OptionalExtension, Transaction, TransactionBehavior, params};
use serde_json::{Value, json};
use settings::{Change, Document};
use sha2::{Digest, Sha256};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    ValidationException,
    AccessDeniedException,
    ResourceNotFoundException,
    ConflictException,
    ServiceQuotaExceededException,
    UnknownOperationException,
    InternalServerException,
    Cancelled,
}
type Result<T> = std::result::Result<T, Error>;
const INVALID: Error = Error::ValidationException;
const INTERNAL: Error = Error::InternalServerException;
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        INTERNAL
    }
}
impl From<serde_json::Error> for Error {
    fn from(_: serde_json::Error) -> Self {
        INTERNAL
    }
}

/// The shared catalog supplies storage checks and the host clock. Failure aborts the same
/// transaction that allocated the sequence or changed the document.
pub trait Catalog {
    fn event_time_ms(&self) -> i64;
    fn next_sequence(&self, tx: &Transaction<'_>) -> Result<i64>;
    fn within_budget(&self, tx: &Transaction<'_>) -> Result<()>;
}

pub struct Request<'a> {
    pub account: &'a str,
    pub principal: &'a str,
    pub regions: &'a [&'a str],
    pub now_ms: i64,
    pub catalog: &'a dyn Catalog,
    pub allowed: &'a dyn Fn(&str, &str) -> bool,
}
fn encode(value: &impl serde::Serialize) -> Result<String> {
    Ok(serde_json::to_string(value)?
        .replace('&', "\\u0026")
        .replace('<', "\\u003c")
        .replace('>', "\\u003e")
        .replace('\u{2028}', "\\u2028")
        .replace('\u{2029}', "\\u2029"))
}
fn digest(s: &str) -> String {
    use std::fmt::Write;
    let mut hash = String::with_capacity(64);
    for byte in Sha256::digest(s.as_bytes()) {
        write!(hash, "{byte:02x}").expect("write to String")
    }
    hash
}
fn timestamp(ms: i64) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .map_err(|_| INTERNAL)?
        .format(&Rfc3339)
        .map_err(|_| INTERNAL)
}
fn one(n: usize) -> Result<()> {
    if n != 1 {
        return Err(Error::ConflictException);
    }
    Ok(())
}
struct Row {
    seq: i64,
    generation: i64,
    doc: Document,
}
fn current(tx: &Transaction<'_>) -> Result<Option<Row>> {
    let row = tx
        .query_row(
            "SELECT seq,generation,arn,document FROM aws_catalog_resources
 WHERE service='ssm-incidents' AND region='aws-global' AND kind='replicationSet'
 AND parent='' ORDER BY seq LIMIT 1",
            [],
            |r| {
                Ok((
                    r.get(0)?,
                    r.get(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, String>(3)?,
                ))
            },
        )
        .optional()?;
    let Some((seq, generation, arn, raw)) = row else {
        return Ok(None);
    };
    let doc: Document = serde_json::from_str(&raw)?;
    if doc.arn != arn {
        return Err(INTERNAL);
    }
    Ok(Some(Row {
        seq,
        generation,
        doc,
    }))
}
fn list(row: Option<Row>, input: &Value) -> Result<Value> {
    if input
        .get("maxResults")
        .is_some_and(|n| !n.as_u64().is_some_and(|n| (1..=100).contains(&n)))
    {
        return Err(INVALID);
    }
    let mut arns: Vec<_> = row.into_iter().map(|r| r.doc.arn).collect();
    // One set per account, so there is never a next page to issue. As in
    // Go, a supplied cursor must still belong to this operation and scope.
    if let Some(token) = input.get("nextToken")
        && token != ""
    {
        let scope = digest("{}");
        let prefix = digest(&format!("ListReplicationSets\0aws-global\0{scope}"));
        let offset = token
            .as_str()
            .and_then(|s| s.strip_prefix(&prefix[..16]))
            .ok_or(INVALID)?;
        match offset {
            "0000000000000000" => (),
            "0000000000000001" if !arns.is_empty() => arns.clear(),
            _ => return Err(INVALID),
        }
    }
    Ok(json!({"replicationSetArns":arns}))
}
impl Request<'_> {
    fn authorize(&self, op: &str, resource: &str) -> Result<()> {
        if self.principal.is_empty() || !(self.allowed)(&format!("ssm-incidents:{op}"), resource) {
            return Err(Error::AccessDeniedException);
        }
        Ok(())
    }
    /// UUID comes from the host's generator, never a client request member.
    pub fn run(
        &self,
        db: &mut Connection,
        op: &str,
        input: &Value,
        fresh_uuid: impl FnOnce() -> Result<String>,
        cancelled: impl FnOnce() -> bool,
    ) -> Result<Value> {
        if !input.is_object() {
            return Err(INVALID);
        }
        let target = match op {
            "CreateReplicationSet" | "ListReplicationSets" => "*",
            "GetTimelineEvent" => input["incidentRecordArn"].as_str().ok_or(INVALID)?,
            "GetIncidentRecord"
            | "UpdateIncidentRecord"
            | "DeleteIncidentRecord"
            | "GetReplicationSet"
            | "UpdateReplicationSet"
            | "UpdateDeletionProtection" => input["arn"].as_str().ok_or(INVALID)?,
            _ => return Err(Error::UnknownOperationException),
        };
        self.authorize(op, target)?;
        let tx = db.transaction_with_behavior(TransactionBehavior::Immediate)?;

        let result = match op {
            "CreateReplicationSet" => self.create(&tx, input, current(&tx)?, fresh_uuid)?,
            "ListReplicationSets" => list(current(&tx)?, input)?,
            "GetTimelineEvent" => {
                records::get_event(&tx, target, input["eventId"].as_str().ok_or(INVALID)?)?
            }
            "GetIncidentRecord" | "UpdateIncidentRecord" | "DeleteIncidentRecord" => {
                self.record(&tx, op, target, input, fresh_uuid)?
            }
            _ => {
                let mut row = current(&tx)?
                    .filter(|r| r.doc.arn == target)
                    .ok_or(Error::ResourceNotFoundException)?;
                if op == "GetReplicationSet" {
                    json!({"replicationSet":row.doc.view()?})
                } else {
                    let change = Change::parse(op, input, self.regions)?;
                    row.doc.apply(change, self.principal, self.now_ms)?;
                    let body = row.doc.stored()?;
                    one(tx.execute(
                        "UPDATE aws_catalog_resources SET document=?,generation=generation+1
 WHERE service='ssm-incidents' AND region='aws-global' AND kind='replicationSet'
 AND arn=? AND seq=? AND generation=?",
                        params![body, target, row.seq, row.generation],
                    )?)?;
                    self.catalog.within_budget(&tx)?;
                    Value::Null
                }
            }
        };
        if cancelled() {
            return Err(Error::Cancelled);
        }
        tx.commit()?;
        Ok(result)
    }
    fn create(
        &self,
        tx: &Transaction<'_>,
        input: &Value,
        existing: Option<Row>,
        fresh_uuid: impl FnOnce() -> Result<String>,
    ) -> Result<Value> {
        let mut fields = input.as_object().ok_or(INVALID)?.clone();
        let token = fields.remove("clientToken").unwrap_or(json!(""));
        let token = token.as_str().ok_or(INVALID)?;
        let fingerprint = digest(&encode(&fields)?);
        let replay = existing
            .as_ref()
            .filter(|r| !token.is_empty() && r.doc.simulator_token == token);
        let same = replay.filter(|row| row.doc.simulator_fingerprint == fingerprint);
        let tags = input.get("tags").cloned().unwrap_or(json!({}));
        let tags = tags.as_object().ok_or(INVALID)?;
        let id = fresh_uuid()?;
        let arn = format!(
            "arn:aws:ssm-incidents::{}:replication-set/{id}",
            self.account
        );
        if !tags.is_empty() {
            self.authorize("TagResource", same.map_or(&arn, |r| &r.doc.arn))?;
        }
        let regions = input["regions"].as_object().ok_or(INVALID)?;
        if !(1..=3).contains(&regions.len())
            || regions.keys().any(|s| !self.regions.contains(&s.as_str()))
        {
            return Err(INVALID);
        }
        if let Some(row) = same {
            return Ok(json!({"arn":row.doc.arn}));
        }
        if replay.is_some() {
            return Err(Error::ConflictException);
        }
        if existing.is_some() {
            return Err(Error::ServiceQuotaExceededException);
        }
        let doc = Document::new(
            &arn,
            regions,
            self.principal,
            self.now_ms,
            token,
            fingerprint,
        )?;
        let seq = self.catalog.next_sequence(tx)?;
        one(tx.execute(
            "INSERT INTO aws_catalog_resources
 (service,region,kind,parent,id,name,arn,document,tags,seq,generation)
 VALUES('ssm-incidents','aws-global','replicationSet','',?,?,?,?,?,?,1)",
            params![id, id, arn, doc.stored()?, encode(tags)?, seq],
        )?)?;
        self.catalog.within_budget(tx)?;
        Ok(json!({"arn":arn}))
    }
}
