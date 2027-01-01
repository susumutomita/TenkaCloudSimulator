//! What a service of the project sends to the App Engine application, and how
//! an attempt to send it ended.
use crate::dataplane::is_name;
use crate::front::{Result, wrong};
use crate::message::{Fields, Kind};
use crate::text::quote;
use serde::{Deserialize, Serialize};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_rules::gcp::appengine::valid_id;

/// An AppEngineHttpRequest of Cloud Tasks and an AppEngineHttpTarget of Cloud
/// Scheduler, which have the same members. Its JSON is that of the two APIs.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub struct Target {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub http_method: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub app_engine_routing: Option<Routing>,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub relative_uri: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub headers: BTreeMap<String, String>,
    #[serde(skip_serializing_if = "Vec::is_empty", with = "base64_text")]
    pub body: Vec<u8>,
}

/// An AppEngineRouting. An empty service or version is the default one at the
/// time of the request. The host is output only.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct Routing {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub service: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub version: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub host: String,
}

pub const METHODS: &[&str] = &[
    "HTTP_METHOD_UNSPECIFIED",
    "POST",
    "GET",
    "HEAD",
    "PUT",
    "DELETE",
    "PATCH",
    "OPTIONS",
];
/// The members of a routing for message::decode.
pub const ROUTING: Fields = &[
    ("service", Kind::Text),
    ("version", Kind::Text),
    ("host", Kind::Text),
];
/// The members of a target for message::decode. What that gives can be read
/// with serde_json::from_value, and then needs check.
pub const TARGET: Fields = &[
    ("httpMethod", Kind::Enum("httpMethod", METHODS)),
    ("appEngineRouting", Kind::Object(ROUTING)),
    ("relativeUri", Kind::Text),
    ("headers", Kind::Texts),
    ("body", Kind::Bytes),
];

const MOST_URI: usize = 2083;
const MOST_HEADERS: usize = 16 << 10;
/// The most bytes in the body of a request to an application.
pub const MOST_BODY: usize = 64 << 10;
const AGENT: &str = "AppEngine-Google; (+http://code.google.com/appengine)";

impl Target {
    /// Checks a target, which its caller knows as member, and writes in it
    /// what a member that was not given stands for. A checked target passes
    /// again without a change, so a caller may send back what it read.
    pub fn check(&mut self, member: &str) -> Result<()> {
        if matches!(self.http_method.as_str(), "" | "HTTP_METHOD_UNSPECIFIED") {
            self.http_method = "POST".into();
        }
        if self.relative_uri.is_empty() {
            self.relative_uri = "/".into();
        }
        let uri = &self.relative_uri;
        if uri.len() > MOST_URI || !uri.starts_with('/') || uri.contains(' ') {
            return Err(wrong(format!(
                "{member}.relativeUri must begin with a slash and have at most {MOST_URI} characters, without spaces."
            )));
        }
        let path = uri.split('?').next().unwrap_or_default();
        if unescape(path).is_none() || uri.bytes().any(|b| b.is_ascii_control()) {
            return Err(wrong(format!("{member}.relativeUri is not a valid URI.")));
        }
        if !self.body.is_empty() && !matches!(self.http_method.as_str(), "POST" | "PUT") {
            return Err(wrong(format!(
                "{member}.body is allowed only with the methods POST and PUT."
            )));
        }
        if self.body.len() > MOST_BODY {
            return Err(wrong(format!(
                "{member}.body is larger than {MOST_BODY} bytes, the most that the simulated App Engine takes."
            )));
        }
        let size: usize = self.headers.iter().map(|(k, v)| k.len() + v.len()).sum();
        if size > MOST_HEADERS {
            return Err(wrong(format!(
                "{member}.headers are larger than {MOST_HEADERS} bytes."
            )));
        }
        let mut seen = BTreeSet::new();
        for (name, value) in &self.headers {
            if !settable(name) || value.contains(['\r', '\n', '\0']) || !seen.insert(lower(name)) {
                let name: String = name.chars().take(64).collect();
                return Err(wrong(format!(
                    "{member}.headers: {} cannot be set, or appears twice.",
                    quote(&name)
                )));
            }
        }
        let agent = self
            .headers
            .keys()
            .find(|name| lower(name) == "user-agent")
            .map_or("User-Agent", String::as_str)
            .to_owned();
        let agent = self.headers.entry(agent).or_default();
        if !agent.ends_with(AGENT) {
            *agent = format!("{agent} {AGENT}").trim().into();
        }
        if !seen.contains("content-type") && !self.body.is_empty() {
            self.headers
                .insert("Content-Type".into(), "application/octet-stream".into());
        }
        match &mut self.app_engine_routing {
            Some(routing) => routing.check(&format!("{member}.appEngineRouting")),
            None => Ok(()),
        }
    }

    /// The path and the query of the relative URI, without a fragment.
    pub(super) fn parts(&self) -> (&str, &str) {
        let uri = self.relative_uri.split('#').next().unwrap_or_default();
        uri.split_once('?').unwrap_or((uri, ""))
    }
}

/// The bytes of an escaped path, None when an escape is not correct.
pub(super) fn unescape(raw: &str) -> Option<Vec<u8>> {
    let mut bytes = raw.bytes();
    let mut out = Vec::with_capacity(raw.len());
    while let Some(byte) = bytes.next() {
        out.push(if byte == b'%' {
            let mut digit = || char::from(bytes.next()?).to_digit(16);
            (digit()? * 16 + digit()?) as u8
        } else {
            byte
        });
    }
    Some(out)
}

impl Routing {
    /// Checks a routing, which its caller knows as member.
    pub fn check(&mut self, member: &str) -> Result<()> {
        self.host.clear();
        if [&self.service, &self.version]
            .iter()
            .any(|id| !id.is_empty() && !valid_id(id))
        {
            return Err(wrong(format!(
                "{member} must hold IDs of a service and a version of App Engine."
            )));
        }
        Ok(())
    }
}

fn lower(name: &str) -> String {
    name.to_lowercase()
}

/// Whether only the project itself may send a header, so that an application
/// can trust it. WSGI gives the application the names with dashes written as
/// underscores. So a name that has an underscore could pass for any other, and
/// is never sent.
pub(super) fn is_reserved(name: &str) -> bool {
    name.contains('_') || lower(name).starts_with("x-appengine-")
}

/// Whether a caller may set a header. The others are of the connection, or App
/// Engine sets them so that a handler can trust them.
fn settable(name: &str) -> bool {
    let name = lower(name);
    name.len() <= 256
        && is_name(&name)
        && !name.starts_with("x-google-")
        && !is_reserved(&name)
        && !matches!(
            name.as_str(),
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

/// How an attempt to reach a target ended: the HTTP status and what a
/// google.rpc.Status says about it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Outcome {
    pub http: u16,
    pub status: Status,
}

/// A google.rpc.Status.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct Status {
    #[serde(skip_serializing_if = "is_zero")]
    pub code: i32,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub message: String,
}

fn is_zero(code: &i32) -> bool {
    *code == 0
}

impl Outcome {
    /// The outcome of an HTTP status with the beginning of the reply, which
    /// need not be a text.
    pub fn new(http: u16, text: &[u8]) -> Self {
        let mut outcome = Self {
            http,
            status: Status::default(),
        };
        if !outcome.ok() {
            let mut shown = String::new();
            let mut broken = false;
            for chunk in text.utf8_chunks() {
                if broken && chunk.valid().is_empty() {
                    continue;
                }
                shown.push_str(chunk.valid());
                broken = !chunk.invalid().is_empty();
                shown.extend(broken.then_some('?'));
            }
            outcome.status = Status {
                code: match http {
                    400 => 3,
                    401 => 16,
                    403 => 7,
                    404 => 5,
                    409 => 10,
                    429 => 8,
                    499 => 1,
                    500 => 13,
                    501 => 12,
                    503 => 14,
                    504 => 4,
                    _ => 2,
                },
                message: format!("HTTP status code {http}: {}", shown.trim()),
            };
        }
        outcome
    }

    /// Whether the target took the request.
    pub fn ok(&self) -> bool {
        (200..=299).contains(&self.http)
    }
}

mod base64_text {
    use base64::{Engine, engine::general_purpose::STANDARD};
    use serde::{Deserialize, Deserializer, Serializer, de::Error};

    pub fn serialize<S: Serializer>(body: &[u8], s: S) -> Result<S::Ok, S::Error> {
        s.serialize_str(&STANDARD.encode(body))
    }
    pub fn deserialize<'de, D: Deserializer<'de>>(d: D) -> Result<Vec<u8>, D::Error> {
        STANDARD
            .decode(String::deserialize(d)?)
            .map_err(D::Error::custom)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_checked_target_has_its_defaults_and_passes_again() {
        let mut target = Target {
            headers: [("user-agent".into(), "mine".into())].into(),
            body: b"x".into(),
            ..Default::default()
        };
        for _ in 0..2 {
            target.check("Target").unwrap();
            assert_eq!(target.headers["user-agent"], format!("mine {AGENT}"));
            assert_eq!(target.headers["Content-Type"], "application/octet-stream");
            assert_eq!(
                (target.http_method.as_str(), target.headers.len()),
                ("POST", 2)
            );
        }
        let text = serde_json::to_string(&target).unwrap();
        assert!(text.contains(r#""body":"eA==""#) && text.contains(r#""relativeUri":"/""#));
        assert_eq!(serde_json::from_str::<Target>(&text).unwrap(), target);
    }

    #[test]
    fn a_target_cannot_pass_for_app_engine() {
        for name in [
            "X-AppEngine-TaskRetryCount",
            "X_AppEngine_TaskRetryCount",
            "x-appengine_a",
            "Content_Length",
            "X-Google-A",
            "Host",
            "a b",
            "",
        ] {
            let headers = [(name.into(), "0".into())].into();
            let mut target = Target {
                headers,
                ..Default::default()
            };
            assert!(target.check("Target").is_err(), "{name}");
        }
        for uri in ["a", "/a b", "/%zz", "/\u{1}", "/?\u{7f}"] {
            let mut target = Target {
                relative_uri: uri.into(),
                ..Default::default()
            };
            assert!(target.check("Target").is_err(), "{uri}");
        }
    }

    #[test]
    fn an_outcome_says_what_the_reply_began_with() {
        assert_eq!(Outcome::new(204, b"ignored").status, Status::default());
        let failed = Outcome::new(500, b" not\xe3\x81 yet\n").status;
        assert_eq!(
            (failed.code, failed.message.as_str()),
            (13, "HTTP status code 500: not? yet")
        );
        assert_eq!(Outcome::new(418, b"").status.code, 2);
    }
}
