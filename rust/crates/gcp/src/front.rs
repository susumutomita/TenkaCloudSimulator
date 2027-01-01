//! What the Google APIs under projects/{project} have in common: a table of
//! methods, the refusals, and lists in pages. A service is called only after
//! the caller, the method, the IDs, the query and the body were checked.
use crate::rest::{self, Api, Checked};
use crate::{OWNER, PROJECT};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use hmac::{Hmac, KeyInit, Mac};
use http::{Request, Response};
use serde_json::{Map, Value, json};
use sha2::Sha256;
use std::collections::BTreeMap;
use tenka_sim_rules::gcp::rest::{self as rules, Refusal, invalid};

/// A served method: its HTTP method and path after the project with a star for
/// every ID, its name in the discovery document, the first IAM permission that
/// it requires, the query parameters that it reads and the most bytes of a body.
pub type Method = (
    &'static str,
    &'static str,
    &'static str,
    &'static [&'static str],
    usize,
);

pub struct Service {
    pub name: &'static str,
    /// The provider-relative path up to "projects/".
    pub prefix: &'static str,
    pub locations: &'static [&'static str],
    pub methods: &'static [Method],
    /// Why, for the methods that a caller is most likely to try.
    pub unserved: &'static [(&'static str, &'static str)],
    pub valid_id: fn(&str, &str) -> bool,
}

/// Why an operation has no answer.
#[derive(Debug)]
pub enum Fault {
    Refused(Refusal<'static>),
    /// The state or the host failed. The caller sees no detail.
    Internal(String),
}
pub type Result<T> = std::result::Result<T, Fault>;

impl From<Refusal<'static>> for Fault {
    fn from(refusal: Refusal<'static>) -> Self {
        Self::Refused(refusal)
    }
}
impl From<rusqlite::Error> for Fault {
    fn from(error: rusqlite::Error) -> Self {
        Self::Internal(error.to_string())
    }
}
impl From<serde_json::Error> for Fault {
    fn from(error: serde_json::Error) -> Self {
        Self::Internal(error.to_string())
    }
}
impl From<String> for Fault {
    fn from(error: String) -> Self {
        Self::Internal(error)
    }
}
impl From<&str> for Fault {
    fn from(error: &str) -> Self {
        Self::Internal(error.into())
    }
}

pub fn fault(code: u16, status: &'static str, message: impl Into<String>) -> Fault {
    Fault::Refused(Refusal {
        code,
        status,
        message: message.into(),
        permission: None,
    })
}
pub fn wrong(message: impl Into<String>) -> Fault {
    Fault::Refused(invalid(message))
}
pub fn precondition(message: impl Into<String>) -> Fault {
    fault(400, "FAILED_PRECONDITION", message)
}
pub fn missing(message: impl Into<String>) -> Fault {
    fault(404, "NOT_FOUND", message)
}
pub fn exists(message: impl Into<String>) -> Fault {
    fault(409, "ALREADY_EXISTS", message)
}
pub fn exhausted(message: impl Into<String>) -> Fault {
    fault(429, "RESOURCE_EXHAUSTED", message)
}
pub fn unserved(message: impl Into<String>) -> Fault {
    fault(501, "UNIMPLEMENTED", message)
}

impl Service {
    /// Serves one request. answer sees only an authorized and checked call.
    pub fn serve(
        &self,
        subject: &str,
        request: &Request<Vec<u8>>,
        answer: impl FnOnce(&Checked<'_>) -> Result<Value>,
    ) -> Response<Vec<u8>> {
        let api = Api {
            config: rules::Project {
                service: self.name,
                project: PROJECT.get(),
                owner: OWNER.get(),
                locations: self.locations,
            },
            prefix: self.prefix,
            methods: self
                .methods
                .iter()
                .map(|(key, _, permission, query, body_limit)| {
                    let method = rules::Method {
                        permission,
                        query,
                        body_limit: *body_limit,
                    };
                    (*key, method)
                })
                .collect(),
            unserved: self.unserved.iter().copied().collect(),
            valid_id: self.valid_id,
        };
        match api.admit(subject, request) {
            Ok(call) => self.reply(answer(&call)),
            Err(refused) => *refused,
        }
    }

    pub fn reply(&self, answer: Result<Value>) -> Response<Vec<u8>> {
        match answer {
            Ok(body) => rest::reply(200, &body),
            Err(Fault::Refused(refusal)) => rest::refused(&refusal),
            Err(Fault::Internal(_)) => rest::error(
                500,
                "INTERNAL",
                &format!("The local {} operation did not complete.", self.name),
            ),
        }
    }

    /// The name of the called method in the discovery document.
    pub fn id(&self, call: &Checked<'_>) -> &'static str {
        let called = |method: &&Method| method.0 == call.key();
        self.methods.iter().find(called).map_or("", |m| m.1)
    }

    /// The names of the served methods, sorted.
    pub fn ids(&self) -> Vec<&'static str> {
        let mut ids: Vec<&str> = self.methods.iter().map(|m| m.1).collect();
        ids.sort_unstable();
        ids
    }
}

/// A query parameter, empty when it is not given.
pub fn parameter<'a>(query: &'a BTreeMap<String, String>, name: &str) -> &'a str {
    query.get(name).map_or("", String::as_str)
}

/// The part of all that the request asks for, and the token of the next page.
/// all is sorted by key. A token holds the name of the list and the key of the
/// last item. The reader is the owner, so a changed token shows nothing new.
pub fn page<T>(
    query: &BTreeMap<String, String>,
    list: &str,
    most: usize,
    mut all: Vec<T>,
    key: impl Fn(&T) -> String,
) -> Result<(Vec<T>, Option<String>)> {
    let mut size = most;
    let text = parameter(query, "pageSize");
    if !text.is_empty() {
        let n = text
            .parse::<i32>()
            .ok()
            .and_then(|n| usize::try_from(n).ok())
            .ok_or_else(|| wrong("pageSize must be a whole number that is not negative."))?;
        if n > 0 {
            size = n.min(most);
        }
    }
    let token = parameter(query, "pageToken");
    if !token.is_empty() {
        let bad = || wrong("The page token is not one of this list.");
        let raw = URL_SAFE_NO_PAD.decode(token).map_err(|_| bad())?;
        let last = raw
            .strip_prefix(format!("{list}\n").as_bytes())
            .ok_or_else(bad)?;
        // The item of the token may be gone: skip all that is not after it.
        all.retain(|item| key(item).as_bytes() > last);
    }
    if all.len() <= size {
        return Ok((all, None));
    }
    all.truncate(size);
    let last = all.last().map(&key).unwrap_or_default();
    Ok((all, Some(URL_SAFE_NO_PAD.encode(format!("{list}\n{last}")))))
}

/// The reply of a list method, of the items as shown gives them.
pub fn list<T>(
    query: &BTreeMap<String, String>,
    member: &str,
    most: usize,
    all: Vec<T>,
    key: impl Fn(&T) -> String,
    shown: impl FnMut(&T) -> Value,
) -> Result<Value> {
    let (items, next) = page(query, member, most, all, key)?;
    let mut reply = Map::new();
    if !items.is_empty() {
        let items: Vec<Value> = items.iter().map(shown).collect();
        reply.insert(member.into(), items.into());
    }
    if let Some(next) = next {
        reply.insert("nextPageToken".into(), next.into());
    }
    Ok(Value::Object(reply))
}

/// A statement that must change exactly one row.
pub fn one(changed: usize) -> Result<()> {
    if changed == 1 {
        Ok(())
    } else {
        Err("a state write did not change exactly one row".into())
    }
}

/// The ID in a resource name projects/{project}/{collection}/{id} of the
/// local project.
pub fn local_id<'a>(collection: &str, name: &'a str) -> Option<&'a str> {
    name.strip_prefix(&format!("projects/{PROJECT}/{collection}/"))
        .filter(|id| !id.is_empty() && !id.contains('/'))
}

pub fn empty() -> Value {
    json!({})
}

// What the APIs share that read their own paths.

pub type Values = BTreeMap<String, Vec<String>>;

/// The parameters of a query, None when it is malformed.
pub fn parameters(raw: &str) -> Option<Values> {
    let mut values = Values::new();
    for (name, value) in rest::pairs(raw)? {
        values.entry(name).or_default().push(value);
    }
    Some(values)
}

/// The first value of a parameter, empty when it is not given.
pub fn first<'a>(values: &'a Values, name: &str) -> &'a str {
    values
        .get(name)
        .and_then(|v| v.first())
        .map_or("", String::as_str)
}

/// The answer in JSON. broken is the message for a failure of the state.
pub fn plain(answer: Result<Value>, broken: &str) -> Response<Vec<u8>> {
    let mut response = match answer {
        Ok(body) => rest::reply(200, &body),
        Err(Fault::Refused(refusal)) => rest::refused(&refusal),
        Err(Fault::Internal(_)) => rest::error(500, "INTERNAL", broken),
    };
    response.headers_mut().insert(
        "content-type",
        http::HeaderValue::from_static("application/json; charset=utf-8"),
    );
    response
}

/// The key that signs the page tokens of this run of the program.
pub fn run_key(host: &dyn tenka_sim_core::Host) -> Result<&'static [u8; 32]> {
    static KEY: std::sync::OnceLock<[u8; 32]> = std::sync::OnceLock::new();
    if let Some(key) = KEY.get() {
        return Ok(key);
    }
    let mut key = [0; 32];
    host.random(&mut key)?;
    Ok(KEY.get_or_init(|| key))
}

const TAG: usize = 32;

/// A page token that only the holder of the key can write.
pub fn seal(key: &[u8], body: &[u8]) -> String {
    let mut mac = Hmac::<Sha256>::new_from_slice(key).expect("HMAC takes a key of any length");
    mac.update(body);
    let mut raw = body.to_vec();
    raw.extend_from_slice(&mac.finalize().into_bytes());
    URL_SAFE_NO_PAD.encode(raw)
}

/// Whether a token has the form of a sealed one.
pub fn is_sealed(token: &str) -> bool {
    URL_SAFE_NO_PAD
        .decode(token)
        .is_ok_and(|raw| raw.len() > TAG)
}

/// The body of a page token, None when its signature is not right.
pub fn unseal(key: &[u8], token: &str) -> Option<Vec<u8>> {
    let mut raw = URL_SAFE_NO_PAD.decode(token).ok()?;
    if raw.len() <= TAG {
        return None;
    }
    let tag = raw.split_off(raw.len() - TAG);
    let mut mac = Hmac::<Sha256>::new_from_slice(key).expect("HMAC takes a key of any length");
    mac.update(&raw);
    mac.verify_slice(&tag).ok()?;
    Some(raw)
}

/// Whether nothing but white space is in a body.
pub fn blank(body: &[u8]) -> bool {
    body.trim_ascii().is_empty()
}
