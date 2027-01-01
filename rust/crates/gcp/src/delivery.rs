//! What Cloud Tasks and Cloud Scheduler share: the request that they send to
//! the App Engine application of the project, and how an attempt ended.
use crate::PROJECT;
use crate::front::{Result, wrong};
use crate::jobs::Work;
use crate::message::{self, Fields, Kind};
use base64::{Engine, engine::general_purpose::STANDARD};
use rusqlite::{Connection, OptionalExtension};
use serde::{Deserialize, Deserializer, Serialize, Serializer, de::DeserializeOwned, de::Error};
use serde_json::{Map, Value};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_rules::gcp::appengine_locations::LOCATIONS;

pub const REGIONS: &[&str] = &[
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];

/// The most bytes of a body that the simulated App Engine takes.
const MAX_BODY: usize = 64 << 10;
const MAX_URI: usize = 2083;
const MAX_HEADERS: usize = 16 << 10;
const AGENT: &str = "AppEngine-Google; (+http://code.google.com/appengine)";
const METHODS: &[&str] = &[
    "HTTP_METHOD_UNSPECIFIED",
    "POST",
    "GET",
    "HEAD",
    "PUT",
    "DELETE",
    "PATCH",
    "OPTIONS",
];

/// A span of time in nanoseconds, a google.protobuf.Duration in JSON.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Span(pub i64);

impl Serialize for Span {
    fn serialize<S: Serializer>(&self, s: S) -> std::result::Result<S::Ok, S::Error> {
        s.serialize_str(&message::seconds_text(self.0))
    }
}
impl<'de> Deserialize<'de> for Span {
    fn deserialize<D: Deserializer<'de>>(d: D) -> std::result::Result<Self, D::Error> {
        let text = String::deserialize(d)?;
        message::nanos(&text).map(Self).map_err(D::Error::custom)
    }
}

/// A bytes field, base64 in JSON.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Bytes(pub Vec<u8>);

impl Bytes {
    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }
}
impl Serialize for Bytes {
    fn serialize<S: Serializer>(&self, s: S) -> std::result::Result<S::Ok, S::Error> {
        s.serialize_str(&STANDARD.encode(&self.0))
    }
}
impl<'de> Deserialize<'de> for Bytes {
    fn deserialize<D: Deserializer<'de>>(d: D) -> std::result::Result<Self, D::Error> {
        let text = String::deserialize(d)?;
        let data = message::bytes(&text).ok_or_else(|| D::Error::custom("not base64"))?;
        Ok(Self(data))
    }
}

pub fn is_zero(n: &i64) -> bool {
    *n == 0
}

/// The members of a message that are not at their standard values.
pub fn members(message: &impl Serialize) -> Result<Map<String, Value>> {
    match serde_json::to_value(message)? {
        Value::Object(members) => Ok(members),
        _ => Ok(Map::new()),
    }
}
pub fn message<T: DeserializeOwned>(members: Map<String, Value>) -> Result<T> {
    Ok(serde_json::from_value(Value::Object(members))?)
}

/// An AppEngineRouting. An empty service or version is the default one at the
/// time of the request. The host is output only.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct Routing {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub service: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub version: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub host: String,
}
pub const ROUTING: Fields = &[
    ("service", Kind::Text),
    ("version", Kind::Text),
    ("host", Kind::Text),
];

/// An AppEngineHttpRequest of Cloud Tasks and an AppEngineHttpTarget of Cloud
/// Scheduler, which have the same members.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Target {
    #[serde(
        skip_serializing_if = "String::is_empty",
        deserialize_with = "http_method"
    )]
    pub http_method: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub app_engine_routing: Option<Routing>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub relative_uri: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub headers: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "Bytes::is_empty")]
    pub body: Bytes,
}
pub const TARGET: Fields = &[
    ("httpMethod", Kind::Enum("httpMethod", METHODS)),
    ("appEngineRouting", Kind::Object(ROUTING)),
    ("relativeUri", Kind::Text),
    ("headers", Kind::Texts),
    ("body", Kind::Bytes),
];

fn http_method<'de, D: Deserializer<'de>>(d: D) -> std::result::Result<String, D::Error> {
    let name = String::deserialize(d)?;
    Ok(if name == METHODS[0] {
        String::new()
    } else {
        name
    })
}

/// Whether a URI that begins with a slash can be sent.
fn is_uri(uri: &str) -> bool {
    let path = uri.split('?').next().unwrap_or("");
    let mut escapes = path.split('%').skip(1);
    !uri.bytes().any(|b| b.is_ascii_control())
        && escapes
            .all(|rest| rest.len() >= 2 && rest.bytes().take(2).all(|b| b.is_ascii_hexdigit()))
}

/// Whether a caller may set a header. The others are of the connection, or App
/// Engine sets them so that a handler can trust them. WSGI writes the dashes of
/// a name as underscores, so a name with an underscore could pass for another.
fn is_settable(lower: &str) -> bool {
    (1..=256).contains(&lower.len())
        && lower
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"!#$%&'*+.^`|~-".contains(&b))
        && !lower.starts_with("x-google-")
        && !lower.starts_with("x-appengine-")
        && !matches!(
            lower,
            "host"
                | "content-length"
                | "connection"
                | "keep-alive"
                | "te"
                | "trailer"
                | "transfer-encoding"
                | "upgrade"
        )
}

impl Target {
    /// Checks a target, which the caller knows as member, and writes in it what
    /// a member that was not given stands for.
    pub fn check(&mut self, member: &str) -> Result<()> {
        if self.http_method.is_empty() {
            self.http_method = "POST".into();
        }
        if self.relative_uri.is_empty() {
            self.relative_uri = "/".into();
        }
        let uri = &self.relative_uri;
        if uri.len() > MAX_URI || !uri.starts_with('/') || uri.contains(' ') {
            return Err(wrong(format!(
                "{member}.relativeUri must begin with a slash and have at most {MAX_URI} characters, without spaces."
            )));
        }
        if !is_uri(uri) {
            return Err(wrong(format!("{member}.relativeUri is not a valid URI.")));
        }
        let takes_body = matches!(self.http_method.as_str(), "POST" | "PUT");
        if !self.body.is_empty() && !takes_body {
            return Err(wrong(format!(
                "{member}.body is allowed only with the methods POST and PUT."
            )));
        }
        if self.body.0.len() > MAX_BODY {
            return Err(wrong(format!(
                "{member}.body is larger than {MAX_BODY} bytes, the most that the simulated App Engine takes."
            )));
        }
        self.check_headers(member)?;
        match &mut self.app_engine_routing {
            Some(routing) => routing.check(&format!("{member}.appEngineRouting")),
            None => Ok(()),
        }
    }

    fn check_headers(&mut self, member: &str) -> Result<()> {
        let mut seen = BTreeSet::new();
        let mut size = 0;
        let mut agent = "User-Agent".to_owned();
        for (name, value) in &self.headers {
            size += name.len() + value.len();
            if size > MAX_HEADERS {
                return Err(wrong(format!(
                    "{member}.headers are larger than {MAX_HEADERS} bytes."
                )));
            }
            let lower = name.to_lowercase();
            if lower == "user-agent" {
                agent.clone_from(name);
            }
            if !is_settable(&lower) || value.contains(['\r', '\n', '\0']) || !seen.insert(lower) {
                return Err(wrong(format!(
                    "{member}.headers: {} cannot be set, or appears twice.",
                    message::quoted(name, 64)
                )));
            }
        }
        // It is there when the caller sends back what it read.
        let agent = self.headers.entry(agent).or_default();
        if !agent.ends_with(AGENT) {
            *agent = format!("{agent} {AGENT}").trim().into();
        }
        if !seen.contains("content-type") && !self.body.is_empty() {
            self.headers
                .insert("Content-Type".into(), "application/octet-stream".into());
        }
        Ok(())
    }
}

fn is_id(id: &str) -> bool {
    id.len() <= 63
        && !id.starts_with('-')
        && !id.ends_with('-')
        && id
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

impl Routing {
    /// Checks a routing, which the caller knows as member.
    pub fn check(&mut self, member: &str) -> Result<()> {
        self.host.clear();
        if is_id(&self.service) && is_id(&self.version) {
            return Ok(());
        }
        Err(wrong(format!(
            "{member} must hold IDs of a service and a version of App Engine."
        )))
    }
}

/// How an attempt to reach a target ended: the HTTP status and what a
/// google.rpc.Status says about it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Outcome {
    pub http: u16,
    pub status: Status,
}

/// A google.rpc.Status.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct Status {
    #[serde(skip_serializing_if = "is_zero")]
    pub code: i64,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub message: String,
}

impl Outcome {
    /// The outcome of an HTTP status with a text about it.
    pub fn new(http: u16, text: &str) -> Self {
        let mut status = Status::default();
        if !(200..300).contains(&http) {
            status.code = match http {
                499 => 1,
                400 => 3,
                504 => 4,
                404 => 5,
                403 => 7,
                429 => 8,
                409 => 10,
                501 => 12,
                500 => 13,
                503 => 14,
                401 => 16,
                _ => 2, // UNKNOWN
            };
            status.message = format!("HTTP status code {http}: {}", text.trim());
        }
        Self { http, status }
    }
    /// Whether the target took the request.
    pub fn is_ok(&self) -> bool {
        (200..300).contains(&self.http)
    }
}

/// Where a target goes: the region of the application, None when the project has
/// none, and the routing with the host that it reaches.
pub struct Route {
    pub region: Option<&'static str>,
    pub routing: Routing,
}

pub fn route(db: &Connection, routing: Option<&Routing>) -> Result<Route> {
    let mut routing = routing.cloned().unwrap_or_default();
    // A build without App Engine has not its tables.
    let has_table: bool = db.query_row(
        "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='gcp_appengine_applications')",
        [],
        |r| r.get(0),
    )?;
    let location: Option<String> = if has_table {
        db.query_row(
            "SELECT location FROM gcp_appengine_applications WHERE project=?",
            [PROJECT.get()],
            |r| r.get(0),
        )
        .optional()?
    } else {
        None
    };
    let Some(location) = location else {
        return Ok(Route {
            region: None,
            routing,
        });
    };
    let found = LOCATIONS.iter().find(|l| l.id == location);
    let (region, short) = found.map_or(("", ""), |l| (l.region, l.region_id));
    let service = match (routing.service.as_str(), routing.version.as_str()) {
        ("", "") => "",
        ("", _) => "default",
        (service, _) => service,
    };
    let mut host = format!("{PROJECT}.{short}.r.appspot.com");
    for part in [service, &routing.version] {
        if !part.is_empty() {
            host = format!("{part}-dot-{host}");
        }
    }
    routing.host = host;
    Ok(Route {
        region: Some(region),
        routing,
    })
}

/// Headers that tell a handler who sent a request.
pub type Marks = [(&'static str, String)];

/// Sends a target that check accepted to the application, with the headers that
/// mark it. A failure is one of the simulator: the attempt has no outcome.
pub fn send(_work: &Work<'_>, _target: &Target, _marks: &Marks) -> Result<Outcome> {
    Err("the App Engine application is not connected".into())
}

#[cfg(test)]
pub mod testing;
