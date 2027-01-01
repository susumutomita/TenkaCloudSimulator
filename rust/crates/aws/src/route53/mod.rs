//! Public hosted zones are global simulator state. A single transaction
//! holds the identity snapshot, DNS data and change receipt. TestDNSAnswer
//! follows aliases only within the selected zone and never contacts DNS.
mod dns;
mod input;
mod output;
mod store;
#[cfg(test)]
mod tests;
mod xml;
use http::{Request, Response};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use std::{collections::BTreeMap, fmt::Write};
use tenka_sim_core::{
    Host, clock, id,
    policy::{ADMINISTRATOR, Decision, Identities},
};
type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;
type Result<T> = std::result::Result<T, Error>;
const NS: &str = "ns.simulator.invalid.";
const NAMESPACE: &str = "https://route53.amazonaws.com/doc/2013-04-01/";
const PREFIX: &str = "/2013-04-01/";
#[derive(Debug)]
struct Error(&'static str, String);
fn invalid(msg: impl Into<String>) -> Error {
    Error("InvalidInput", msg.into())
}
fn denied(msg: &str) -> Error {
    Error("AccessDenied", msg.into())
}
fn internal() -> Error {
    Error(
        "InternalFailure",
        "Simulator Route53 state operation failed.".into(),
    )
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
impl From<serde_json::Error> for Error {
    fn from(_: serde_json::Error) -> Self {
        internal()
    }
}

#[derive(Debug, PartialEq)]
struct Zone {
    id: String,
    name: String,
    reference: String,
    comment: String,
    count: i64,
}
#[derive(Debug, PartialEq, Clone, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
struct Record {
    name: String,
    #[serde(rename = "Type")]
    kind: String,
    #[serde(rename = "TTL")]
    ttl: Option<i64>,
    values: Vec<String>,
}
#[derive(Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
struct Receipt {
    #[serde(rename = "ID")]
    id: String,
    status: String,
    submitted_at: String,
    comment: String,
}
struct Change {
    action: String,
    record: Record,
}
pub use input::{matches, selected};

pub fn capabilities() -> serde_json::Value {
    serde_json::from_str(include_str!("route53/capabilities.json")).expect("Route53 capabilities")
}

pub fn handle(db: &mut Connection, host: &dyn Host, principal: &str, r: &Input) -> Reply {
    let mut decision = None;
    let result = (|| {
        input::headers(r)?;
        let tx = db.transaction()?;
        let principal = if principal.is_empty() {
            ADMINISTRATOR
        } else {
            principal
        };
        let policy = Identities::snapshot_in(&tx, principal).map_err(|_| internal())?;
        if principal != ADMINISTRATOR && policy.policy().is_none() {
            return Err(denied("Route53 identity is unavailable."));
        }
        let (op, id) = input::operation(r)?;
        let arn = if id.is_empty() {
            "*".into()
        } else {
            let resource = if op == "GetChange" {
                "change"
            } else {
                "hostedzone"
            };
            format!("arn:aws:route53:::{resource}/{id}")
        };
        let mut gate = |action: &str, resource: &str, message: &str| {
            let d = policy.decision(action, resource);
            decision = Some(d.as_str());
            if d == Decision::Allowed {
                Ok(())
            } else {
                Err(denied(message))
            }
        };
        gate(
            &format!("route53:{op}"),
            &arn,
            "Route53 action is not permitted.",
        )?;
        if op == "CreateHostedZone" {
            gate(
                "ec2:DescribeVpcs",
                "*",
                "CreateHostedZone requires ec2:DescribeVpcs.",
            )?;
        }
        let query = input::query(r, op)?;
        let reply = execute(&tx, host, op, id, r.body(), &query)?;
        tx.commit()?;
        Ok(reply)
    })();
    let mut response = result.unwrap_or_else(output::failure);
    if let Some(d) = decision {
        response.headers_mut().insert(
            "x-simulator-iam-decision",
            http::HeaderValue::from_static(d),
        );
    }
    response
}

fn execute(
    tx: &Transaction<'_>,
    host: &dyn Host,
    op: &str,
    id: &str,
    data: &[u8],
    q: &input::Query,
) -> Result<Reply> {
    let body = match op {
        "CreateHostedZone" => {
            let (name, reference, comment) = xml::zone(data)?;
            let (zone, receipt) = store::create(tx, host, name, reference, comment)?;
            let mut reply = output::response(
                201,
                "CreateHostedZoneResponse",
                format!("{}{}{}", zone.xml(), receipt.xml(), output::delegation()),
            );
            reply.headers_mut().insert(
                "location",
                format!("{PREFIX}hostedzone/{}", zone.id)
                    .parse()
                    .map_err(|_| internal())?,
            );
            return Ok(reply);
        }
        "GetHostedZone" => {
            let (zone, _) = store::snapshot(tx, id)?;
            format!("{}{}", zone.xml(), output::delegation())
        }
        "DeleteHostedZone" => store::remove(tx, host, id)?.xml(),
        "ChangeResourceRecordSets" => {
            let (comment, changes) = xml::batch(data)?;
            store::change(tx, host, id, comment, changes)?.xml()
        }
        "GetChange" => store::get_change(tx, id)?.xml(),
        "ListHostedZones" => output::zones(tx, q)?,
        "ListResourceRecordSets" => output::records(tx, id, q)?,
        "TestDNSAnswer" => output::answer(tx, q)?,
        _ => return Err(internal()),
    };
    Ok(output::response(200, &format!("{op}Response"), body))
}
