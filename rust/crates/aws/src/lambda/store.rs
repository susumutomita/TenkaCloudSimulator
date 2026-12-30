//! SQLite representation shared by the Lambda API and CloudFormation.
use super::{Error, Result};
use crate::{parameters::wire::encode, roles};
use base64::{Engine, engine::general_purpose::STANDARD};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::collections::BTreeMap;
use tenka_sim_core::Host;
use tenka_sim_rules::roles::PREFIX;

#[cfg(test)]
mod tests;

// Field order, null maps and the padded base64 code string are part of the
// persisted Go LambdaFunction document. Older documents may omit LogGroup.
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Function {
    pub name: String,
    pub region: String,
    pub role: String,
    pub handler: String,
    pub description: String,
    pub modified: String,
    pub revision: String,
    pub log_group: String,
    pub timeout: i64,
    #[serde(serialize_with = "encode_code", deserialize_with = "decode_code")]
    pub code: Vec<u8>,
    pub environment: Option<BTreeMap<String, String>>,
    pub tags: Option<BTreeMap<String, String>>,
}

fn encode_code<S: serde::Serializer>(
    bytes: &[u8],
    serializer: S,
) -> std::result::Result<S::Ok, S::Error> {
    serializer.serialize_str(&STANDARD.encode(bytes))
}

fn decode_code<'de, D: serde::Deserializer<'de>>(de: D) -> std::result::Result<Vec<u8>, D::Error> {
    let text = Option::<String>::deserialize(de)?.unwrap_or_default();
    STANDARD.decode(text).map_err(serde::de::Error::custom)
}

impl Function {
    pub(crate) fn log_group(&self) -> String {
        if self.log_group.is_empty() {
            format!("/aws/lambda/{}", self.name)
        } else {
            self.log_group.clone()
        }
    }
}

pub(crate) fn arn(region: &str, name: &str) -> String {
    format!("arn:aws:lambda:{region}:000000000000:function:{name}")
}

pub(crate) fn configuration(f: &Function) -> Value {
    json!({
        "FunctionName": f.name, "FunctionArn": arn(&f.region,&f.name),
        "Runtime": "python3.12", "Role": f.role, "Handler": f.handler,
        "CodeSize": f.code.len(), "Description": f.description, "Timeout": f.timeout,
        "MemorySize": 128, "LastModified": f.modified,
        "CodeSha256": STANDARD.encode(Sha256::digest(&f.code)),
        "Version":"$LATEST", "RevisionId": f.revision, "State":"Active",
        "LastUpdateStatus":"Successful","PackageType":"Zip",
        "LoggingConfig":{"LogFormat":"Text","LogGroup":f.log_group()},
        "Environment":{"Variables":f.environment}
    })
}

fn document(db: &Connection, region: &str, name: &str) -> Result<Option<String>> {
    Ok(db
        .query_row(
            "SELECT document FROM aws_lambda_functions WHERE region=? AND name=?",
            [region, name],
            |r| r.get(0),
        )
        .optional()?)
}

fn read(raw: Option<String>) -> Result<Function> {
    let raw =
        raw.ok_or_else(|| Error("ResourceNotFoundException", "Function not found.".into()))?;
    serde_json::from_str(&raw).map_err(|_| Error::internal())
}

pub(crate) fn get(db: &Connection, region: &str, name: &str) -> Result<Function> {
    read(document(db, region, name)?)
}

fn invalid(message: &str) -> Error {
    Error("InvalidParameterValueException", message.into())
}

pub(crate) fn execution_role(db: &Connection, arn: &str) -> Result<()> {
    let name = arn.strip_prefix(PREFIX).unwrap_or(arn);
    let owned: bool = db.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_iam_roles WHERE name=?)",
        [name],
        |r| r.get(0),
    )?;
    if !owned {
        // Legacy identities do not carry a native trust document.
        return Ok(());
    }
    let role = roles::get(db, name).map_err(|e| match e.code {
        "NoSuchEntity" => invalid("Native execution role was deleted."),
        _ => Error::internal(),
    })?;
    let trust = roles::document::trust(&role.trust).map_err(|e| Error(e.code, e.message))?;
    if !trust.allows_service("lambda.amazonaws.com") || role.arn() != arn {
        return Err(invalid(
            "Native role trust does not allow the Lambda service.",
        ));
    }
    Ok(())
}

pub(crate) fn save(
    tx: &Transaction<'_>,
    _host: &dyn Host,
    f: &mut Function,
    create: bool,
    revision: &str,
) -> Result<()> {
    let (count, mut total): (i64, i64) = tx.query_row(
        "SELECT count(*),coalesce(sum(code_bytes),0) FROM aws_lambda_functions",
        [],
        |r| Ok((r.get(0)?, r.get(1)?)),
    )?;
    let previous = document(tx, &f.region, &f.name)?;
    if create && previous.is_some() {
        return Err(Error(
            "ResourceConflictException",
            "Function already exists.".into(),
        ));
    }
    if !create {
        let mut old = read(previous)?;
        if !revision.is_empty() && revision != old.revision {
            return Err(Error(
                "PreconditionFailedException",
                "Function revision changed.".into(),
            ));
        }
        total = total
            .checked_sub(old.code.len() as i64)
            .ok_or_else(Error::internal)?;
        // UpdateFunctionCode must preserve the rest of the stored configuration.
        old.code = std::mem::take(&mut f.code);
        old.modified = std::mem::take(&mut f.modified);
        old.revision = std::mem::take(&mut f.revision);
        *f = old;
    }
    let size = f.code.len() as i64;
    if (create && count >= 100) || total.saturating_add(size) > (8 << 20) {
        return Err(Error(
            "TooManyRequestsException",
            "Simulator function count or total code quota exceeded.".into(),
        ));
    }
    let name = f.role.strip_prefix(PREFIX).unwrap_or(&f.role);
    let roles: i64 = tx.query_row(
        "SELECT (SELECT count(*) FROM identity_policies WHERE name=?)
              + (SELECT count(*) FROM aws_iam_roles WHERE name=? AND deleted=0)",
        [name, name],
        |r| r.get(0),
    )?;
    if roles == 0 {
        return Err(invalid(
            "Execution role must be an existing local identity.",
        ));
    }
    execution_role(tx, &f.role)?;
    let data = encode(f);
    if create {
        tx.execute(
            "INSERT INTO aws_lambda_functions VALUES(?,?,?,?)",
            params![f.region, f.name, data, size],
        )?;
    } else {
        tx.execute(
            "UPDATE aws_lambda_functions SET document=?,code_bytes=? WHERE region=? AND name=?",
            params![data, size, f.region, f.name],
        )?;
    }
    Ok(())
}
