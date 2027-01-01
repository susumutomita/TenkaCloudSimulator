//! A part of the VMware Cloud on AWS API: the organization, its connected AWS
//! account, SDDCs with their clusters and hosts, and tasks. All of it is
//! configuration. Nothing here runs vSphere, so an SDDC is FAILED and never
//! READY. docs/vmware-cloud-on-aws.md lists every choice.
mod account;
mod check;
mod sddc;
mod spec;
mod store;
#[cfg(test)]
mod tests;

use http::{Request, Response, header};
use percent_encoding::percent_decode_str;
use rusqlite::{Connection, Transaction};
use serde_json::{Map, Value, json};
use spec::Action;
pub use spec::capabilities;
use store::Entity;
use tenka_sim_core::Host;
use tenka_sim_rules::partners::vmware_cloud::{self as rules, Fault, invalid};
use time::{OffsetDateTime, macros::format_description};

/// The official client sends an API token to this path as refresh_token and
/// gets an access token, which it then sends in TOKEN_HEADER. The host serves
/// the exchange, because it knows the local tokens.
pub const TOKEN_PATH: &str = "/csp/gateway/am/api/auth/api-tokens/authorize";
pub const TOKEN_HEADER: &str = "csp-auth-token";

type Reply = Response<Vec<u8>>;

/// A subnet of the connected AWS account.
#[derive(Clone)]
pub struct Subnet {
    pub id: String,
    pub name: String,
    pub cidr: String,
    pub zone: String,
    pub zone_id: String,
    pub vpc: String,
    pub vpc_cidr: String,
}

pub struct Failure(Fault);
pub type Result<T> = std::result::Result<T, Failure>;

impl Failure {
    pub fn internal() -> Self {
        Self(Fault(
            500,
            "INTERNAL_ERROR",
            "The simulator could not finish the request.".into(),
        ))
    }
}
impl From<Fault> for Failure {
    fn from(fault: Fault) -> Self {
        Self(fault)
    }
}
impl From<rusqlite::Error> for Failure {
    fn from(_: rusqlite::Error) -> Self {
        Self::internal()
    }
}
impl From<rusqlite::types::FromSqlError> for Failure {
    fn from(_: rusqlite::types::FromSqlError) -> Self {
        Self::internal()
    }
}
impl From<serde_json::Error> for Failure {
    fn from(_: serde_json::Error) -> Self {
        Self::internal()
    }
}

/// Reads the subnets of an AWS Region in the transaction of the request.
pub type Subnets<'a> = dyn Fn(&Transaction<'_>, &str) -> Result<Vec<Subnet>> + 'a;

pub struct Context<'a> {
    pub host: &'a dyn Host,
    /// The exercise identity that owns the organization.
    pub owner: &'a str,
    pub subject: &'a str,
    pub subnets: &'a Subnets<'a>,
}

/// One admitted request with its transaction.
struct Call<'a, 'c> {
    tx: &'a Transaction<'c>,
    cx: &'a Context<'a>,
    org: store::Organization,
    now: String,
    names: spec::Names,
    query: Map<String, Value>,
    body: Map<String, Value>,
}

fn identifier(host: &dyn Host) -> Result<String> {
    let mut bytes = [0; 16];
    host.random(&mut bytes).map_err(|_| Failure::internal())?;
    bytes[6] = bytes[6] & 0x0f | 0x40;
    bytes[8] = bytes[8] & 0x3f | 0x80;
    let hex: String = bytes.iter().map(|b| format!("{b:02x}")).collect();
    Ok(format!(
        "{}-{}-{}-{}-{}",
        &hex[..8],
        &hex[8..12],
        &hex[12..16],
        &hex[16..20],
        &hex[20..]
    ))
}

fn stamp(host: &dyn Host) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(host.unix_millis()) * 1_000_000)
        .ok()
        .and_then(|now| {
            now.format(format_description!(
                "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]Z"
            ))
            .ok()
        })
        .ok_or_else(Failure::internal)
}

impl Call<'_, '_> {
    fn id(&self) -> Result<String> {
        identifier(self.cx.host)
    }
    fn entity(&self) -> Result<Entity> {
        Ok(Entity::new(self.id()?, &self.now, self.cx.subject))
    }
}

/// Make the organization at the first start of a database. At every later
/// start its identifiers and its time stay as they are.
pub fn initialize(tx: &Transaction<'_>, host: &dyn Host) -> std::result::Result<(), String> {
    let values = || Ok::<_, Failure>([identifier(host)?, identifier(host)?, stamp(host)?]);
    let values = values().map_err(|Failure(fault)| fault.2)?;
    tx.execute(
        "INSERT INTO vmware_cloud_organization VALUES(1,?,?,?) ON CONFLICT DO NOTHING",
        values,
    )
    .map_err(|e| e.to_string())?;
    Ok(())
}

/// The identifier of the only organization.
pub fn organization(db: &mut Connection) -> rusqlite::Result<String> {
    Ok(store::organization(&db.transaction()?)?.id)
}

fn reply(status: u16, value: &Value) -> Reply {
    let mut reply = Response::new(value.to_string().into_bytes());
    *reply.status_mut() = http::StatusCode::from_u16(status).expect("valid status");
    reply.headers_mut().insert(
        header::CONTENT_TYPE,
        http::HeaderValue::from_static("application/json"),
    );
    reply
}

fn refuse(path: &str, Fault(status, code, message): Fault) -> Reply {
    reply(
        status,
        &json!({
            "status": status, "path": path, "retryable": false,
            "error_code": code, "error_messages": [message]
        }),
    )
}

/// The answer to a request below the provider that has no valid token.
pub fn unauthenticated(path: &str) -> Reply {
    refuse(path, rules::unauthenticated())
}

/// The answer to a token exchange that failed. The official client shows the
/// text as it is.
pub fn refuse_token(status: u16, code: &str, message: &str) -> Reply {
    reply(
        status,
        &json!({"statusCode": status, "message": format!("{code}: {message}")}),
    )
}

pub fn issue_token(token: &str, seconds: i64) -> Reply {
    reply(
        200,
        &json!({"access_token": token, "token_type": "bearer", "expires_in": seconds}),
    )
}

/// The path is the one below the provider.
pub fn handle(db: &mut Connection, cx: &Context<'_>, request: &Request<Vec<u8>>) -> Reply {
    let result = answer(db, cx, request);
    match result {
        Ok((status, value)) => reply(status, &value),
        Err(Failure(fault)) => {
            if fault.0 == 500 {
                cx.host.log("VMware Cloud on AWS request failed");
            }
            let path = percent_decode_str(request.uri().path()).decode_utf8_lossy();
            refuse(&path, fault)
        }
    }
}

// Ask who calls before anything else, so that nobody but the owner learns what
// the organization has.
fn answer(
    db: &mut Connection,
    cx: &Context<'_>,
    request: &Request<Vec<u8>>,
) -> Result<(u16, Value)> {
    if cx.subject.is_empty() {
        return Err(rules::unauthenticated().into());
    }
    let path = request.uri().path();
    let segments = path
        .trim_start_matches('/')
        .split('/')
        .map(|s| {
            let text = percent_decode_str(s).decode_utf8().ok();
            text.filter(|_| check::escaped(s)).map(String::from)
        })
        .collect::<Option<Vec<_>>>()
        .ok_or_else(|| invalid("The path is not valid."))?;
    let found = spec::find(request.method().as_str(), &segments);
    let listing = matches!(&found, Ok((o, _)) if o.action == Action::ListOrgs);
    if !rules::access(cx.subject, cx.owner, listing)? {
        return Ok((200, json!([])));
    }
    let (operation, names) = found?;
    let tx = db.transaction()?;
    let org = store::organization(&tx)?;
    if names.org.as_ref().is_some_and(|name| *name != org.id) {
        return Err(if operation.action == Action::GetOrg {
            rules::missing("organization", "with this identifier")
        } else {
            rules::forbidden()
        }
        .into());
    }
    let call = Call {
        tx: &tx,
        cx,
        org,
        now: stamp(cx.host)?,
        names,
        query: check::query(operation.query, request.uri().query().unwrap_or_default())?,
        body: check::body(operation.body, request.body())?,
    };
    let value = match operation.action {
        Action::ListOrgs => json!([call.organization()?]),
        Action::GetOrg => call.organization()?,
        Action::ListAccounts => call.accounts()?,
        Action::ListSubnets => call.compatible_subnets()?,
        Action::ListConnections => call.connections()?,
        Action::ListSddcs => call.sddcs()?,
        Action::CreateSddc => call.create()?,
        Action::GetSddc => call.sddc()?,
        Action::RenameSddc => call.rename()?,
        Action::DeleteSddc => call.delete()?,
        Action::GetPrimaryCluster => call.primary_cluster()?,
        Action::AddCluster => call.create_cluster()?,
        Action::RemoveCluster => call.delete_cluster()?,
        Action::ChangeHosts => call.change_hosts()?,
        Action::ListTasks => call.tasks()?.into(),
        Action::GetTask => call.task()?,
        Action::CancelTask => call.cancel()?,
    };
    tx.commit()?;
    Ok((operation.status, value))
}
