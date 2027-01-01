//! The data plane of Azure Key Vault: the secrets and the software keys of the
//! vaults that the resource catalog holds, for the configured local owner. No
//! Microsoft Entra token, role or access policy is checked.
//!
//! Secret values and private keys lie unencrypted in the state file. They are
//! in no error, no log and no list.
mod crypto;
mod input;
mod keys;
mod objects;
mod store;
use crate::OWNER;
use crate::dataplane::{encode, named, network};
use http::{HeaderValue, Request, Response, header};
use keys::{Made, Source, Turn, Work};
use rusqlite::{Connection, Transaction};
use serde_json::{Map, Value, json};
use std::{
    sync::{Mutex, MutexGuard},
    time::Duration,
};
use tenka_sim_core::{Host, id::random_hex};
use tenka_sim_rules::{
    azure::{
        dataplane::{Authorized, Refusal as Unauthorized, authorize},
        keyvault::{self as rules, Action, Refusal, Target, refuse},
    },
    policy::{equal_fold, lower},
};

type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;
type Result<T> = std::result::Result<T, Failure>;
type Query = Vec<(String, String)>;

/// Removes the deleted objects whose retention period is over.
pub(crate) const EXPIRE: &str = "DELETE FROM azure_keyvault_objects WHERE purge<=?";

enum Failure {
    Refused(Refusal),
    /// The caller must send a token. It says for which tenant.
    Challenge(String),
    /// The storage or the library failed. A caller learns no more, and it is
    /// never "not found".
    Internal,
}
impl From<Refusal> for Failure {
    fn from(refusal: Refusal) -> Self {
        Self::Refused(refusal)
    }
}
impl From<rusqlite::Error> for Failure {
    fn from(_: rusqlite::Error) -> Self {
        Self::Internal
    }
}
impl From<serde_json::Error> for Failure {
    fn from(_: serde_json::Error) -> Self {
        Self::Internal
    }
}

/// How an operation ends.
enum Outcome {
    Reply(u16, Option<Value>),
    /// Work with a key, which must not hold up the one connection.
    Later(Work),
    /// The operation had no effect. It needs this key and must run again.
    Wanted(Source),
}

fn ok(body: Value) -> Result<Outcome> {
    Ok(Outcome::Reply(200, Some(body)))
}

/// A vault of the resource catalog, with the settings that count here.
struct Vault {
    key: String,
    url: String,
    retention: rules::Retention,
}

/// What the caller asks for.
struct Asked<'a> {
    access: &'a Authorized,
    host: &'a dyn Host,
    vault: &'a str,
    target: Target,
    query: Query,
    body: &'a [u8],
    /// Whether the request has no bearer token.
    anonymous: bool,
    /// Seconds since 1970.
    now: i64,
}

/// One operation in its transaction.
struct Call<'a> {
    tx: &'a Transaction<'a>,
    asked: &'a Asked<'a>,
    vault: Vault,
    made: Option<&'a Made>,
}

pub fn capabilities() -> Value {
    json!({
        "endpoint": "/_simulator/providers/azure-keyvault/{vault}",
        "apiVersion": rules::VERSIONS[0],
        "operations": rules::operations::served().collect::<Vec<_>>(),
        "bounds": rules::BOUNDS,
    })
}

/// Serves "/<vault>/…". The state comes without its lock, because making a key
/// can take seconds.
pub fn handle(state: &Mutex<Connection>, host: &dyn Host, subject: &str, r: &Input) -> Reply {
    let (status, body, challenge) = match serve(state, host, subject, r) {
        Ok((status, body)) => (status, body, None),
        Err(failure) => {
            let (refusal, challenge) = explain(failure);
            let mut error = json!({"code": refusal.code, "message": refusal.message});
            if !refusal.inner.is_empty() {
                error["innererror"] = json!({"code": refusal.inner});
            }
            (refusal.status, Some(json!({"error": error})), challenge)
        }
    };
    let mut reply = Response::new(Vec::new());
    *reply.status_mut() = http::StatusCode::from_u16(status).expect("a status of the rules");
    let headers = reply.headers_mut();
    if let Ok(id) = random_hex::<16>(host) {
        let id = id.parse().expect("hexadecimal digits");
        headers.insert("x-ms-request-id", id);
    }
    headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    headers.insert("x-simulator-encryption", HeaderValue::from_static("none"));
    if let Some(challenge) = challenge {
        headers.insert(header::WWW_AUTHENTICATE, challenge);
    }
    if let Some(body) = body {
        headers.insert(
            header::CONTENT_TYPE,
            HeaderValue::from_static("application/json; charset=utf-8"),
        );
        *reply.body_mut() = (encode(&body) + "\n").into_bytes();
    }
    reply
}

fn explain(failure: Failure) -> (Refusal, Option<HeaderValue>) {
    let internal = || {
        refuse(
            500,
            "InternalServerError",
            "Local storage operation failed.",
        )
    };
    match failure {
        Failure::Refused(refusal) => (refusal, None),
        Failure::Internal => (internal(), None),
        // It names no sign-in service that exists. The token that the client
        // sends afterwards is not read.
        Failure::Challenge(tenant) => {
            let challenge = format!(
                r#"Bearer authorization="https://login.invalid/{tenant}", resource="https://vault.azure.net""#
            );
            match challenge.parse() {
                Ok(challenge) => (
                    refuse(
                        401,
                        "Unauthorized",
                        "The request has no body and no bearer token.",
                    ),
                    Some(challenge),
                ),
                Err(_) => (internal(), None),
            }
        }
    }
}

fn lock(state: &Mutex<Connection>) -> Result<MutexGuard<'_, Connection>> {
    state.lock().map_err(|_| Failure::Internal)
}

fn serve(
    state: &Mutex<Connection>,
    host: &dyn Host,
    subject: &str,
    r: &Input,
) -> Result<(u16, Option<Value>)> {
    static TURN: Turn = Turn::new();
    // Nobody else learns which vaults exist.
    let access = authorize(&OWNER, Some(subject)).map_err(|reason| {
        let (status, code) = match reason {
            Unauthorized::Unauthorized => (401, "Unauthorized"),
            _ => (403, "Forbidden"),
        };
        let message = "Only the configured local Azure owner may use the vaults.";
        refuse(status, code, message)
    })?;
    let path = input::path(r.uri().path())?;
    let (vault, parts) = path.split_first().ok_or(Failure::Internal)?;
    let parts = parts.iter().map(String::as_str).collect::<Vec<_>>();
    let target = rules::route(r.method().as_str(), &parts)?;
    let query = input::query(r.uri().query().unwrap_or_default())?;
    target.operation.check_query(&query)?;
    let body = access
        .body(None, r.body(), rules::MAX_REQUEST)
        .map_err(|_| {
            refuse(
                413,
                "RequestEntityTooLarge",
                "The request body is too large.",
            )
        })?;
    let media = r
        .headers()
        .get(header::CONTENT_TYPE)
        .map(|value| String::from_utf8_lossy(value.as_bytes()))
        .unwrap_or_default();
    target.operation.check_body(body.is_empty(), &media)?;
    let asked = Asked {
        access: &access,
        host,
        vault,
        target,
        query,
        body,
        anonymous: r
            .headers()
            .get(header::AUTHORIZATION)
            .is_none_or(HeaderValue::is_empty),
        now: host.unix_millis().div_euclid(1000),
    };
    // This is not a part of the operation, which can be refused and undone.
    lock(state)?.execute(EXPIRE, [asked.now])?;
    let mut made = None;
    // A second change of the wish is a race.
    for _ in 0..3 {
        // The lock ends with this statement, before any work with a key.
        let outcome = attempt(&mut *lock(state)?, &asked, made.as_ref())?;
        match outcome {
            Outcome::Reply(status, body) => return Ok((status, body)),
            Outcome::Later(work) => return Ok((200, Some(work.finish()?))),
            Outcome::Wanted(source) => {
                let wait = Duration::from_secs(rules::MAX_WAIT_SECONDS);
                made = Some(TURN.make(&source, wait)?);
            }
        }
    }
    Err(rules::raced().into())
}

fn attempt(db: &mut Connection, asked: &Asked<'_>, made: Option<&Made>) -> Result<Outcome> {
    let tx = db.transaction()?;
    let (key, document) =
        named(&tx, rules::RESOURCE_TYPE, asked.vault)?.ok_or_else(rules::no_vault)?;
    let document = serde_json::from_str(&document)?;
    let (retention, tenant) = settings(&document)?;
    rules::reachable(&network(asked.access, &document))?;
    // The official clients first send a request without its body and expect the
    // challenge of Key Vault.
    if asked.body.is_empty() && asked.target.operation.action.has_body() && asked.anonymous {
        return Err(Failure::Challenge(tenant));
    }
    let vault = Vault {
        key,
        url: format!("https://{}.vault.azure.net", lower(asked.vault)),
        retention,
    };
    let call = Call {
        tx: &tx,
        asked,
        vault,
        made,
    };
    let outcome = call.run()?;
    if matches!(outcome, Outcome::Wanted(_)) {
        tx.rollback()?;
    } else {
        tx.commit()?;
    }
    Ok(outcome)
}

/// How the vault keeps deleted objects, and the tenant that it names.
fn settings(document: &Value) -> Result<(rules::Retention, String)> {
    // Stored names have the letter case of the request that wrote them.
    fn member<'a>(object: &'a Map<String, Value>, name: &str) -> Option<&'a Value> {
        object
            .iter()
            .rfind(|(key, value)| equal_fold(key, name) && !value.is_null())
            .map(|(_, value)| value)
    }
    fn typed<T>(value: Option<&Value>, read: impl Fn(&Value) -> Option<T>) -> Result<Option<T>> {
        value
            .map(|value| read(value).ok_or(Failure::Internal))
            .transpose()
    }
    let none = Map::new();
    let object = document.as_object().ok_or(Failure::Internal)?;
    let properties = match member(object, "properties") {
        Some(value) => value.as_object().ok_or(Failure::Internal)?,
        None => &none,
    };
    let flag = |name| typed(member(properties, name), Value::as_bool);
    let days = typed(
        member(properties, "softDeleteRetentionInDays"),
        Value::as_i64,
    )?;
    let tenant = typed(member(properties, "tenantId"), |v| {
        v.as_str().map(str::to_owned)
    })?;
    Ok((
        rules::Retention::new(
            flag("enableSoftDelete")?,
            flag("enablePurgeProtection")?.unwrap_or_default(),
            days,
        ),
        tenant.unwrap_or_default(),
    ))
}

impl Call<'_> {
    fn run(&self) -> Result<Outcome> {
        match self.asked.target.operation.action {
            Action::List => self.list(false),
            Action::ListDeleted => self.list(true),
            Action::ListVersions => self.list_versions(),
            Action::SetSecret => self.set_secret(),
            Action::GetSecret => self.get_secret(),
            Action::CreateKey => self.create_key(),
            Action::ImportKey => self.import_key(),
            Action::RotateKey => self.rotate_key(),
            Action::GetKey => self.show(false),
            Action::Use(operation) => self.use_key(operation),
            Action::Update => self.update(),
            Action::Delete => self.delete(),
            Action::GetDeleted => self.show(true),
            Action::Purge => self.purge(),
            Action::Recover => self.recover(),
            Action::Refuse => Err(Failure::Internal),
        }
    }
}

#[cfg(test)]
mod tests;
