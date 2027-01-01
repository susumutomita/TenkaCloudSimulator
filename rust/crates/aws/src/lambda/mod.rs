//! Lambda REST API. Each simulator keeps its own interpreter and log
//! stream identity. The database lock never spans Python execution.
mod audit;
mod bridge;
#[cfg(any(test, target_family = "wasm"))]
mod browser;
mod deploy;
mod execution;
#[cfg(not(target_family = "wasm"))]
mod invoke;
#[cfg(target_family = "wasm")]
pub use browser::{Pending, Start};
use execution::{Mode, Prepared};
#[cfg(not(target_family = "wasm"))]
pub use invoke::Guest;
pub mod policy;
pub(crate) mod source;
pub(crate) mod store;
pub(crate) mod url;
use crate::sdk::Verified;
use http::{Request, Response};
#[derive(Default)]
pub struct Runtime {
    #[cfg(not(target_family = "wasm"))]
    native: OnceLock<Option<tenka_sim_python::Native>>,
    process: OnceLock<String>,
}
use rusqlite::Connection;
use serde_json::{Value, json};
use std::{
    collections::BTreeMap,
    sync::{Mutex, OnceLock},
};
use store::{Function, arn, configuration};
use tenka_sim_core::{
    Host,
    policy::{Decision, Identities},
};
use tenka_sim_rules::lambda as rules;
type Input = Request<Vec<u8>>;
type Output = Response<Vec<u8>>;
type Result<T> = std::result::Result<T, Error>;
#[derive(Debug)]
pub struct Error(pub &'static str, pub String);
impl Error {
    fn internal() -> Self {
        Self(
            "ServiceException",
            "Simulator function operation failed.".into(),
        )
    }
    fn invalid(s: impl Into<String>) -> Self {
        Self("InvalidParameterValueException", s.into())
    }
    fn unsupported(s: impl Into<String>) -> Self {
        Self("NotImplementedException", s.into())
    }
    fn oversized(message: impl Into<String>) -> Self {
        Self("BodyLimit", message.into())
    }
    fn reply(self, version: http::Version) -> Output {
        if self.0 == "BodyLimit" {
            let mut reply = Self::invalid(self.1).reply(version);
            if version == http::Version::HTTP_11 {
                reply.headers_mut().insert(
                    http::header::CONNECTION,
                    http::HeaderValue::from_static("close"),
                );
            }
            return reply;
        }

        let status = match self.0 {
            "AccessDeniedException" => 403,
            "ResourceNotFoundException" => 404,
            "ResourceConflictException" => 409,
            "PreconditionFailedException" => 412,
            "TooManyRequestsException" => 429,
            "NotImplementedException" => 501,
            "ServiceException" => 500,
            _ => 400,
        };
        let mut reply = respond(status, Some(json!({"Type":"User","message":self.1})));
        reply
            .headers_mut()
            .insert("x-amzn-errortype", http::HeaderValue::from_static(self.0));
        reply
    }
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::internal()
    }
}
impl From<rules::Error> for Error {
    fn from(rules::Error(c, m): rules::Error) -> Self {
        Self(c, m)
    }
}
fn field<'a>(r: &'a Input, k: &str) -> &'a str {
    r.headers()
        .get(k)
        .map_or("", |v| v.to_str().unwrap_or("\u{fffd}"))
}
pub fn matches(r: &Input) -> bool {
    rules::selected(field(r, "x-simulator-service"), field(r, "authorization"))
}
fn respond(status: u16, body: Option<Value>) -> Output {
    let data = body.map_or_else(Vec::new, |v| {
        let mut text = crate::shared::wire::encode(&v);
        text.push('\n');
        text.into_bytes()
    });
    Response::builder()
        .status(status)
        .header("content-type", "application/json")
        .body(data)
        .unwrap()
}
pub struct Context<'a> {
    pub runtime: &'a Runtime,
    pub sequence: &'a std::sync::atomic::AtomicU64,
    pub state: &'a Mutex<Connection>,
    pub host: &'a dyn Host,
    pub principal: &'a str,
    pub bound: bool,
    pub key: Option<&'a [u8; 32]>,
}
impl Context<'_> {
    fn db(&self) -> Result<std::sync::MutexGuard<'_, Connection>> {
        self.state.lock().map_err(|_| Error::internal())
    }
    fn prepare(&self, r: &Input) -> Prepared {
        let mut header = None;
        let mut audit = None;
        let mut result = match self.dispatch(r, &mut header, &mut audit) {
            Ok(Prepared::Ready(reply)) => reply,
            Ok(Prepared::Run(mut call)) => {
                // Only synchronous code changes produce an audit record.
                call.header = header;
                return Prepared::Run(call);
            }
            Err(error) => error.reply(r.version()),
        };
        if let Some(record) = audit
            && let Ok(mut db) = self.db()
        {
            record.finish(&mut db, self.host, r, self.principal, &mut result);
        }
        if let Some(decision) = header {
            result.headers_mut().insert(
                "x-simulator-iam-decision",
                http::HeaderValue::from_static(decision),
            );
        }
        Prepared::Ready(result)
    }
    fn dispatch(
        &self,
        r: &Input,
        header: &mut Option<&'static str>,
        audit: &mut Option<audit::Audit>,
    ) -> Result<Prepared> {
        let region = rules::region(
            field(r, "x-simulator-service"),
            field(r, "x-simulator-region"),
            field(r, "authorization"),
            field(r, "x-amz-security-token"),
            field(r, "x-amz-target"),
        )?;
        let path = percent_encoding::percent_decode_str(r.uri().path()).decode_utf8_lossy();
        let (name, parts) = rules::path(&path, region)?;
        let method = r.method().as_str();
        let query = parameters(method, &parts, r.uri().query().unwrap_or_default())?;
        let mut db = self.db()?;
        let role = r.extensions().get::<Verified>().and_then(Verified::role);
        let tx = db.transaction()?;
        let policy = if let Some(s) = role {
            s.snapshot(&tx)
                .filter(|_| s.name() == self.principal && s.expires() > self.host.unix_millis())
                .ok_or_else(Error::internal)?
        } else {
            Identities::snapshot_in(&tx, self.principal).map_err(|_| Error::internal())?
        };
        tx.commit()?;
        let mut authorize = |action: &str, resource: &str| {
            let mut values = BTreeMap::new();
            if let Some(s) = r.extensions().get::<Verified>() {
                values.insert("aws:userid".into(), s.caller().0.into());
            }
            if action == "iam:PassRole" {
                values.insert("iam:passedtoservice".into(), "lambda.amazonaws.com".into());
            }
            let result = policy.decision_known(action, resource, &values, &[]);
            let decision = if self.bound {
                "implicitDeny"
            } else {
                result.as_str()
            };
            *header = Some(decision);
            if self.bound || result != Decision::Allowed {
                return Err(Error(
                    "AccessDeniedException",
                    format!("IAM evaluation: {decision}"),
                ));
            }
            Ok(())
        };
        let function = arn(region, name);
        let (status, body) = match (method, parts.as_slice()) {
            (_, [_, "url"]) => url::config(&mut db, self.host, region, name, r, &mut authorize)?,
            (_, [_, "policy", ..]) => {
                policy::handle(&mut db, self.host, region, name, &parts, r, &mut authorize)?
            }
            ("GET", []) => {
                authorize("lambda:ListFunctions", "*")?;
                (200, Some(list(&db, region, &query)?))
            }
            ("POST", []) | ("PUT", [_, "code"]) => {
                if method == "PUT" {
                    *audit = Some(audit::Audit::begin(&db, region, name));
                }
                deploy::save(&mut db, self.host, region, name, r.body(), &mut authorize)?
            }
            ("DELETE", [_]) => {
                authorize("lambda:DeleteFunction", &function)?;
                if db.execute(
                    "DELETE FROM aws_lambda_functions WHERE region=? AND name=?",
                    [region, name],
                )? == 0
                {
                    return Err(Error(
                        "ResourceNotFoundException",
                        "Function not found.".into(),
                    ));
                }
                (204, None)
            }
            ("GET", [_]) | ("GET", [_, "configuration"]) => {
                let config = parts.len() == 2;
                authorize(
                    if config {
                        "lambda:GetFunctionConfiguration"
                    } else {
                        "lambda:GetFunction"
                    },
                    &function,
                )?;
                let f = store::get(&db, region, name)?;
                let mut value = configuration(&f);
                if !config {
                    value = json!({"Configuration":value});
                    if let Some(tags) = f.tags
                        && !tags.is_empty()
                    {
                        value["Tags"] = json!(tags);
                    }
                }
                (200, Some(value))
            }
            ("POST", [_, "invocations"]) => {
                authorize("lambda:InvokeFunction", &function)?;
                drop(db);
                return self.invoke(r, region, name);
            }
            _ => {
                return Err(Error::unsupported(
                    "This Lambda operation is not implemented.",
                ));
            }
        };
        Ok(Prepared::Ready(respond(status, body)))
    }
}
type Query = BTreeMap<String, String>;
fn parameters(method: &str, parts: &[&str], query: &str) -> Result<Query> {
    if !crate::shared::query::valid_form(query.as_bytes()) {
        return Err(Error::invalid("Malformed Lambda query string."));
    }
    let mut map = Query::new();
    for (key, value) in form_urlencoded::parse(query.as_bytes()).into_owned() {
        if map.insert(key, value).is_some() {
            return Err(Error::invalid("Duplicate query fields are unsupported."));
        }
    }
    for (k, v) in &map {
        match k.as_str() {
            "Qualifier" => {
                if v != "$LATEST"
                    || !matches!(
                        (method, parts),
                        ("GET", [_, "configuration"]) | ("POST", [_, "invocations"])
                    )
                {
                    return Err(Error::unsupported("Versions and aliases are unsupported."));
                }
            }
            "RevisionId" => {
                if method != "DELETE" || parts.len() != 3 {
                    return Err(Error::invalid(
                        "Resource policy revision is only valid on RemovePermission.",
                    ));
                }
            }
            "Marker" | "MaxItems" => {
                if method != "GET" || !parts.is_empty() {
                    return Err(Error::invalid("Pagination is only valid on ListFunctions."));
                }
            }
            _ => return Err(Error::invalid(format!("Unsupported query field: {k}"))),
        }
    }
    Ok(map)
}
fn list(db: &Connection, region: &str, query: &Query) -> Result<Value> {
    let limit = match query.get("MaxItems").map(String::as_str) {
        None | Some("") => 50,
        Some(raw) => raw
            .parse::<usize>()
            .ok()
            .filter(|n| (1..=10000).contains(n))
            .ok_or_else(|| Error::invalid("MaxItems must be 1–10000."))?
            .min(50),
    };
    let marker = query.get("Marker").map_or("", String::as_str);
    if !marker.is_empty() && !rules::name(marker) {
        return Err(Error::invalid("Invalid function marker."));
    }
    let mut stmt = db.prepare(
        "SELECT document FROM aws_lambda_functions WHERE region=? AND name>? ORDER BY name LIMIT ?",
    )?;
    let mut functions = Vec::new();
    let mut result = json!({});
    let mut last = String::new();
    for row in stmt.query_map((region, marker, limit as i64 + 1), |row| {
        row.get::<_, String>(0)
    })? {
        let f: Function = serde_json::from_str(&row?).map_err(|_| Error::internal())?;
        if functions.len() == limit {
            result["NextMarker"] = json!(last);
            break;
        }
        functions.push(configuration(&f));
        last = f.name;
    }
    result["Functions"] = Value::Array(functions);
    Ok(result)
}

impl Context<'_> {
    pub fn editor(&self, r: &Input) -> Output {
        let mut decision = None;
        let mut audit = None;
        let mut response = self
            .edit(r, &mut decision, &mut audit)
            .unwrap_or_else(|error| error.reply(r.version()));
        if let Some(record) = audit
            && let Ok(mut db) = self.db()
        {
            record.finish(&mut db, self.host, r, self.principal, &mut response);
        }
        response
            .headers_mut()
            .insert("cache-control", http::HeaderValue::from_static("no-store"));
        if let Some(outcome) = decision {
            response.headers_mut().insert(
                "x-simulator-iam-decision",
                http::HeaderValue::from_static(outcome),
            );
        }
        response
    }
    fn edit(
        &self,
        r: &Input,
        header: &mut Option<&'static str>,
        audit: &mut Option<audit::Audit>,
    ) -> Result<Output> {
        if !field(r, "authorization").is_empty()
            || r.uri().query().is_some_and(|s| !s.is_empty())
            || !field(r, "x-amz-target").is_empty()
        {
            return Err(Error::invalid(
                "Use the local session source API without AWS signing or query options.",
            ));
        }
        if !matches!(field(r, "x-simulator-service"), "" | "lambda") {
            return Err(Error::invalid("Use the Lambda service scope."));
        }
        let region = rules::region(
            "",
            field(r, "x-simulator-region"),
            "",
            field(r, "x-amz-security-token"),
            "",
        )?;
        let path = percent_encoding::percent_decode_str(r.uri().path()).decode_utf8_lossy();
        let name = path
            .strip_prefix("/_simulator/v1/lambda/")
            .and_then(|s| s.strip_suffix("/source"))
            .ok_or_else(|| Error::invalid("Unsupported local source path."))?;
        if !rules::name(name) {
            return Err(Error::invalid("Use an unqualified local function name."));
        }
        let actions: &[&str] = match r.method().as_str() {
            "GET" => &["lambda:GetFunction"],
            "PUT" => &["lambda:GetFunction", "lambda:UpdateFunctionCode"],
            _ => {
                return Ok(Response::builder()
                    .status(405)
                    .header("Allow", "GET, PUT")
                    .body(Vec::new())
                    .unwrap());
            }
        };
        let mut db = self.db()?;
        if r.method() == "PUT" {
            *audit = Some(audit::Audit::begin(&db, region, name));
        }
        let tx = db.transaction()?;
        let snapshot =
            Identities::snapshot_in(&tx, self.principal).map_err(|_| Error::internal())?;
        for action in actions {
            let result = snapshot.decision(action, &arn(region, name));
            let outcome = if self.bound {
                "implicitDeny"
            } else {
                result.as_str()
            };
            *header = Some(outcome);
            if self.bound || result != Decision::Allowed {
                return Err(Error(
                    "AccessDeniedException",
                    format!("IAM evaluation: {outcome}"),
                ));
            }
        }
        let mut f = store::get(&tx, region, name)?;
        let (path, mut text) = source::saved(&f)?;
        if r.method() == "PUT" {
            let revision = f.revision.clone();
            text = source::edit(self.host, &mut f, r.body())?;
            store::save(&tx, self.host, &mut f, false, &revision)?;
        }
        tx.commit()?;
        let mut output = configuration(&f);
        output["Path"] = json!(path);
        output["Source"] = json!(text);
        Ok(respond(200, Some(output)))
    }
}

/// Captured from services.lambda of the Go capabilities response at 0044818b.
pub fn capabilities() -> Value {
    serde_json::from_str(include_str!("capabilities.json"))
        .expect("checked Lambda capability document")
}
