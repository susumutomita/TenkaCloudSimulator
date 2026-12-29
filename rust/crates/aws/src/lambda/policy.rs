//! Resource policies are held separately from the function's execution role.
//! The wire API returns the same JSON text as the SQLite document.
use super::{Error, Result, store::arn};
use crate::parameters::wire::{Fields, encode, normalize};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id::random_hex};

mod sources;
pub use sources::{allows, allows_api, allows_elb};
#[cfg(test)]
mod tests;

const INVOKE: &str = "lambda:InvokeFunction";
const URL: &str = "lambda:InvokeFunctionUrl";

#[derive(Debug, Deserialize, Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct Policy {
    version: String,
    id: String,
    pub(crate) statement: Vec<Statement>,
}

type Attributes = BTreeMap<String, String>;
#[derive(Debug, Deserialize, Serialize)]
#[serde(rename_all = "PascalCase")]
pub struct Statement {
    pub(crate) sid: String,
    effect: String,
    #[serde(
        serialize_with = "write_principal",
        deserialize_with = "read_principal"
    )]
    principal: Attributes,
    action: String,
    resource: String,
    condition: BTreeMap<String, Attributes>,
}

fn write_principal<S: serde::Serializer>(
    principal: &Attributes,
    s: S,
) -> std::result::Result<S::Ok, S::Error> {
    if principal.get("AWS").is_some_and(|v| v == "*") {
        s.serialize_str("*")
    } else {
        principal.serialize(s)
    }
}

fn read_principal<'de, D: serde::Deserializer<'de>>(
    de: D,
) -> std::result::Result<Attributes, D::Error> {
    let raw = Box::<serde_json::value::RawValue>::deserialize(de)?;
    if raw.get() == r#""*""# {
        Ok(pair("AWS", "*"))
    } else {
        serde_json::from_str(raw.get()).map_err(serde::de::Error::custom)
    }
}

fn pair(k: &str, v: &str) -> Attributes {
    BTreeMap::from([(k.into(), v.into())])
}

pub fn allows_url(policy: &Policy, region: &str, name: &str) -> bool {
    let resource = arn(region, name);
    [URL, INVOKE].iter().all(|action| {
        policy.statement.iter().any(|s| {
            s.effect == "Allow"
                && s.principal.get("AWS").is_some_and(|v| v == "*")
                && s.action == *action
                && s.resource == resource
        })
    })
}

pub fn read(db: &Connection, region: &str, name: &str) -> Result<(Policy, String)> {
    let exists: bool = db.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_lambda_functions WHERE region=? AND name=?)",
        [region, name],
        |r| r.get(0),
    )?;
    if !exists {
        return Err(Error(
            "ResourceNotFoundException",
            "Function not found.".into(),
        ));
    }
    let row:Option<(String,String)>=db.query_row(
        "SELECT revision,document FROM aws_lambda_resource_policies WHERE region=? AND function_name=?",
        [region,name],|r|Ok((r.get(0)?,r.get(1)?))
    ).optional()?;
    match row {
        Some((revision, raw)) => Ok((
            serde_json::from_str(&raw).map_err(|_| Error::internal())?,
            revision,
        )),
        None => Ok((
            Policy {
                version: "2012-10-17".into(),
                id: "default".into(),
                statement: Vec::new(),
            },
            String::new(),
        )),
    }
}

fn invalid(msg: &str) -> Error {
    Error("InvalidParameterValueException", msg.into())
}

#[derive(Debug, Default)]
pub(crate) struct Grant {
    pub principal: String,
    pub action: String,
    pub source_arn: String,
    pub function_url_auth_type: String,
    pub invoked_via_function_url: bool,
}

impl Grant {
    pub(crate) fn statement(&self, region: &str, name: &str, sid: &str) -> Result<Statement> {
        if !(1..=100).contains(&sid.len())
            || !sid
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
        {
            return Err(invalid(
                "Use a statement ID of 1 to 100 letters, digits, hyphens and underscores.",
            ));
        }
        let mut condition = BTreeMap::new();
        let principal = if self.principal == "*" {
            let auth = self.function_url_auth_type.as_str();
            let via = self.invoked_via_function_url;
            if !self.source_arn.is_empty()
                || !matches!(auth, "" | "NONE")
                || !(self.action == URL && auth == "NONE" && !via || self.action == INVOKE && via)
            {
                return Err(invalid(
                    "Everyone may only use a function URL: lambda:InvokeFunctionUrl with FunctionUrlAuthType NONE, or lambda:InvokeFunction with InvokedViaFunctionUrl.",
                ));
            }
            if !auth.is_empty() {
                condition.insert(
                    "StringEquals".into(),
                    pair("lambda:FunctionUrlAuthType", auth),
                );
            }
            if via {
                condition.insert("Bool".into(), pair("lambda:InvokedViaFunctionUrl", "true"));
            }
            pair("AWS", "*")
        } else {
            if !sources::local(&self.principal, region, &self.source_arn)
                || self.action != INVOKE
                || !self.function_url_auth_type.is_empty()
                || self.invoked_via_function_url
            {
                return Err(invalid(
                    "Use a bounded local API Gateway, Elastic Load Balancing target group, VPC Lattice target group or AWS IoT rule SourceArn and InvokeFunction permission.",
                ));
            }
            condition.insert("ArnLike".into(), pair("AWS:SourceArn", &self.source_arn));
            pair("Service", &self.principal)
        };
        Ok(Statement {
            sid: sid.into(),
            effect: "Allow".into(),
            principal,
            action: self.action.clone(),
            resource: arn(region, name),
            condition,
        })
    }
}

fn checked(tx: &Transaction<'_>, region: &str, name: &str, revision: &str) -> Result<Policy> {
    let (policy, current) = read(tx, region, name)?;
    if !revision.is_empty() && revision != current {
        return Err(Error(
            "PreconditionFailedException",
            "Resource policy revision changed.".into(),
        ));
    }
    Ok(policy)
}

pub(crate) fn add_tx(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    sid: &str,
    grant: &Grant,
    revision: &str,
) -> Result<Statement> {
    let statement = grant.statement(region, name, sid)?;
    let mut policy = checked(tx, region, name, revision)?;
    if policy.statement.iter().any(|s| s.sid == sid) {
        return Err(Error(
            "ResourceConflictException",
            "Statement already exists.".into(),
        ));
    }
    if policy.statement.len() >= 20 {
        return Err(Error(
            "PolicyLengthExceededException",
            "Local resource policy supports at most20statements.".into(),
        ));
    }
    policy.statement.push(statement);
    let data = encode(&policy);
    if data.len() > 20 << 10 {
        return Err(Error(
            "PolicyLengthExceededException",
            "Resource policy exceeds20KiB.".into(),
        ));
    }
    let next = random_hex::<16>(host).map_err(|_| Error::internal())?;
    tx.execute(
        "INSERT INTO aws_lambda_resource_policies(region,function_name,revision,document)
        VALUES(?,?,?,?) ON CONFLICT(region,function_name) DO UPDATE SET
        revision=excluded.revision,document=excluded.document",
        params![region, name, next, data],
    )?;
    policy.statement.pop().ok_or_else(Error::internal)
}

pub(crate) fn remove_tx(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    sid: &str,
    revision: &str,
) -> Result<()> {
    let mut policy = checked(tx, region, name, revision)?;
    let index = policy
        .statement
        .iter()
        .position(|s| s.sid == sid)
        .ok_or_else(|| Error("ResourceNotFoundException", "Statement not found.".into()))?;
    policy.statement.remove(index);
    let next = random_hex::<16>(host).map_err(|_| Error::internal())?;
    tx.execute(
        "UPDATE aws_lambda_resource_policies SET revision=?,document=?
        WHERE region=? AND function_name=?",
        params![next, encode(&policy), region, name],
    )?;
    Ok(())
}

fn decode(raw: &[u8]) -> Result<(String, Grant, String)> {
    let bad = || invalid("Use the documented bounded service permission fields.");
    if raw.len() > 32 << 10 {
        return Err(Error::oversized(bad().1));
    }
    let raw = normalize(raw);
    let Fields(fields) = serde_json::from_slice(&raw).map_err(|_| bad())?;
    let (mut sid, mut grant, mut revision) = (String::new(), Grant::default(), String::new());
    // Go assigns in order, rejecting any mistyped occurrence and ignoring
    // null when decoding a string or boolean field.
    for (key, value) in fields {
        let text = value.get();
        let target = match key.as_str() {
            "StatementId" => &mut sid,
            "Principal" => &mut grant.principal,
            "Action" => &mut grant.action,
            "SourceArn" => &mut grant.source_arn,
            "RevisionId" => &mut revision,
            "FunctionUrlAuthType" => &mut grant.function_url_auth_type,
            "InvokedViaFunctionUrl" => {
                if text != "null" {
                    grant.invoked_via_function_url =
                        serde_json::from_str(text).map_err(|_| bad())?;
                }
                continue;
            }
            _ => return Err(bad()),
        };
        if text != "null" {
            *target = serde_json::from_str(text).map_err(|_| bad())?;
        }
    }
    Ok((sid, grant, revision))
}

pub(super) fn handle(
    db: &mut Connection,
    host: &dyn Host,
    region: &str,
    name: &str,
    parts: &[&str],
    request: &http::Request<Vec<u8>>,
    authorize: &mut dyn FnMut(&str, &str) -> Result<()>,
) -> Result<(u16, Option<Value>)> {
    let resource = arn(region, name);
    match (parts, request.method().as_str()) {
        ([_, _], "GET") => {
            authorize("lambda:GetPolicy", &resource)?;
            let (policy, revision) = read(db, region, name)?;
            if policy.statement.is_empty() {
                return Err(Error(
                    "ResourceNotFoundException",
                    "Function resource policy not found.".into(),
                ));
            }
            Ok((
                200,
                Some(json!({"Policy": encode(&policy),"RevisionId":revision})),
            ))
        }
        ([_, _], "POST") => {
            authorize("lambda:AddPermission", &resource)?;
            let (sid, grant, revision) = decode(request.body())?;
            let tx = db.transaction()?;
            let statement = add_tx(&tx, host, region, name, &sid, &grant, &revision)?;
            tx.commit()?;
            Ok((201, Some(json!({"Statement":encode(&statement)}))))
        }
        ([_, _, sid], "DELETE") => {
            authorize("lambda:RemovePermission", &resource)?;
            let query = request.uri().query().unwrap_or_default();
            let revision = form_urlencoded::parse(query.as_bytes())
                .find(|(k, _)| k == "RevisionId")
                .map(|(_, v)| v)
                .unwrap_or_default();
            let tx = db.transaction()?;
            remove_tx(&tx, host, region, name, sid, &revision)?;
            tx.commit()?;
            Ok((204, None))
        }
        _ => Err(Error(
            "NotImplementedException",
            "This Lambda resource policy operation is not implemented.".into(),
        )),
    }
}
