//! Service-specific B2BI jobs after official request validation. Generic catalog
//! CRUD owns stored configuration. The caller must roll back on *any* error,
//! including cancellation after the object write and before commit.
#[path = "b2bi/x12.rs"]
mod x12;
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use time::{OffsetDateTime, UtcOffset};

#[derive(Debug, PartialEq)]
pub enum Fault {
    Invalid(String),
    Missing,
    Denied,
    Limit,
    Storage,
    Unsupported,
}
pub type Result<T> = std::result::Result<T, Fault>;
impl From<rusqlite::Error> for Fault {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
fn invalid(msg: &str) -> Fault {
    Fault::Invalid(msg.into())
}

/// Attach to both partnership checks. Omission on update preserves associations.
pub fn partnership(input: &Value) -> Result<()> {
    if input
        .get("capabilities")
        .is_some_and(|v| v.as_array().is_none_or(Vec::is_empty))
    {
        return Err(invalid(
            "Specify at least one trading capability for the partnership.",
        ));
    }
    Ok(())
}

/// Provider-owned transaction-local storage. Missing/oversized input returns
/// None. Bucket and write refusals are validation errors, never failed jobs.
/// Write must store both the JSON object and its native version in this tx.
pub trait Objects {
    fn read(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        max: usize,
    ) -> Result<Option<Vec<u8>>>;
    fn bucket(&self, tx: &Transaction<'_>, region: &str, bucket: &str) -> Result<()>;
    fn write(
        &self,
        tx: &Transaction<'_>,
        region: &str,
        bucket: &str,
        key: &str,
        data: &[u8],
    ) -> Result<()>;
}
pub struct Context<'a> {
    pub account: &'a str,
    pub region: &'a str,
    pub now: OffsetDateTime,
    pub allow: &'a dyn Fn(&str, &str) -> bool,
    pub objects: Option<&'a dyn Objects>,
}
const RETENTION: i64 = 30 * 24 * 60 * 60 * 1000;
const MAX_INPUT: usize = 64 << 10;
const SUCCESS: &str = "Transformed with the simulator's built-in X12 850 004010 purchase-order mapping; the stored mapping template was not evaluated.";
fn eligible(doc: &Value) -> Result<()> {
    let x = &doc["ediType"]["x12Details"];
    if x["transactionSet"] != "X12_850" || x["version"] != "VERSION_4010" {
        return Err(invalid(
            "This simulator runs only transformers whose ediType is X12 transaction set 850 version 4010.",
        ));
    }
    if doc["fileFormat"] != "JSON" {
        return Err(invalid(
            "This simulator runs only transformers whose fileFormat is JSON.",
        ));
    }
    Ok(())
}
fn transformer(tx: &Transaction<'_>, region: &str, id: &str, arn: &str) -> Result<Value> {
    let sql = "SELECT document,tags FROM aws_catalog_resources
               WHERE service='b2bi' AND region=? AND kind='transformer' AND id=? AND arn=?";
    let (raw, tags): (String, String) = tx
        .query_row(sql, params![region, id, arn], |r| {
            Ok((r.get(0)?, r.get(1)?))
        })
        .optional()?
        .ok_or(Fault::Missing)?;
    let _: Option<BTreeMap<String, String>> =
        serde_json::from_str(&tags).map_err(|_| Fault::Storage)?;
    let doc: Value = serde_json::from_str(&raw).map_err(|_| Fault::Storage)?;
    if !doc.is_object() {
        return Err(Fault::Storage);
    }
    Ok(doc)
}
fn get(tx: &Transaction<'_>, region: &str, id: &str, job: &str, now: i64) -> Result<Value> {
    let sql = "SELECT status,message,output_bucket,output_key FROM aws_b2bi_jobs
               WHERE region=? AND job_id=? AND transformer_id=? AND created_ms>?";
    tx.query_row(sql, params![region, job, id, now - RETENTION], |r| {
        let status: String = r.get(0)?;
        let message: String = r.get(1)?;
        let mut out = json!({"status":status,"message":message});
        if let Some(bucket) = r.get::<_, Option<String>>(2)? {
            let key: String = r.get(3)?;
            out["outputFiles"] = json!([{"bucketName":bucket,"key":key}]);
        }
        Ok(out)
    })
    .optional()?
    .ok_or(Fault::Missing)
}
fn prune(tx: &Transaction<'_>, region: &str, now: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_b2bi_jobs WHERE region=? AND created_ms<=?",
        params![region, now - RETENTION],
    )?;
    let count: i64 = tx.query_row(
        "SELECT count(*) FROM aws_b2bi_jobs WHERE region=?",
        [region],
        |r| r.get(0),
    )?;
    if count >= 500 {
        return Err(Fault::Limit);
    }
    Ok(())
}

fn output_key(input: &str, prefix: &str, now: OffsetDateTime) -> String {
    let now = now.to_offset(UtcOffset::UTC);
    let name = input.rsplit('/').next().unwrap_or_default();
    format!(
        "{prefix}{name}.{}T{:02}:{:02}:{:02}.{:03}Z.json",
        now.date(),
        now.hour(),
        now.minute(),
        now.second(),
        now.millisecond()
    )
}

fn job_id(tx: &Transaction<'_>) -> Result<String> {
    let bytes: Vec<u8> = tx.query_row("SELECT randomblob(22)", [], |row| row.get(0))?;
    let mut id = String::from("tj-");
    for byte in bytes {
        id.push(b"abcdefghijklmnopqrstuvwxyz0123456789"[(byte % 36) as usize] as char)
    }
    Ok(id)
}
fn required(value: &Value) -> Result<&str> {
    value
        .as_str()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| invalid("A required job member is missing."))
}
impl Context<'_> {
    fn require(&self, action: &str, arn: &str) -> Result<()> {
        if !(self.allow)(action, arn) {
            return Err(Fault::Denied);
        }
        Ok(())
    }
    pub fn run(&self, tx: &Transaction<'_>, op: &str, input: &Value) -> Result<Value> {
        if !matches!(op, "StartTransformerJob" | "GetTransformerJob") {
            return Err(Fault::Unsupported);
        }
        let id = required(&input["transformerId"])?;
        let region = self.region;
        let arn = format!("arn:aws:b2bi:{region}:{}:transformers/{id}", self.account);
        self.require(&format!("b2bi:{op}"), &arn)?;
        let now = self.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
        if op == "GetTransformerJob" {
            transformer(tx, region, id, &arn)?;
            return get(tx, region, id, required(&input["transformerJobId"])?, now);
        }
        let src = &input["inputFile"];
        let dst = &input["outputLocation"];
        let bucket = required(&src["bucketName"])?;
        let key = required(&src["key"])?;
        let dest = required(&dst["bucketName"])?;
        let prefix = dst.get("key").map_or(Ok(""), |v| {
            v.as_str().ok_or_else(|| invalid("Invalid output prefix."))
        })?;
        if !prefix.is_empty() && !prefix.ends_with('/') {
            return Err(invalid(
                "The output location key must be empty or end with / because the service names the output file.",
            ));
        }
        if key.ends_with('/') {
            return Err(invalid("The input file key must name an object."));
        }
        let objects = self
            .objects
            .ok_or_else(|| invalid("This provider has no S3 source for transformer jobs."))?;
        let output = output_key(key, prefix, self.now);
        if output.len() > 1024 {
            return Err(invalid("The resulting output key exceeds 1024 bytes."));
        }
        self.require("s3:GetObject", &format!("arn:aws:s3:::{bucket}/{key}"))?;
        self.require("s3:PutObject", &format!("arn:aws:s3:::{dest}/{output}"))?;
        eligible(&transformer(tx, region, id, &arn)?)?;
        prune(tx, region, now)?;
        let source = objects.read(tx,region,bucket,key,MAX_INPUT)?
            .filter(|v|v.len()<=MAX_INPUT)
            .ok_or_else(||invalid(
                "The input file must be an existing object of up to 65536 bytes in a bucket of this Region.",
            ))?;
        objects.bucket(tx, region, dest)?;
        let job = job_id(tx)?;
        let (status, message, out_bucket, out_key) = match x12::transform(&source) {
            Ok(data) => {
                objects.write(tx, region, dest, &output, &data)?;
                ("succeeded", SUCCESS.to_owned(), Some(dest), Some(output))
            }
            Err(reason) => ("failed", reason, None, None),
        };
        let insert = "INSERT INTO aws_b2bi_jobs(region,job_id,transformer_id,status,message,
                      created_ms,output_bucket,output_key) VALUES(?,?,?,?,?,?,?,?)";
        let changed = tx.execute(
            insert,
            params![region, job, id, status, message, now, out_bucket, out_key],
        )?;
        if changed != 1 {
            return Err(Fault::Storage);
        }
        Ok(json!({"transformerJobId":job}))
    }
}
