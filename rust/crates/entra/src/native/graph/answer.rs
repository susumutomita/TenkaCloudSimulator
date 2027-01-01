//! Complete answers in the form of Graph, and the JSON in them.
use super::super::Reply;
use base64::{Engine, prelude::BASE64_STANDARD};
use http::{HeaderValue, StatusCode, header};
use serde::Serialize;
use std::collections::BTreeMap;

/// The members of one JSON object, in the order of their names.
pub(super) type Fields = BTreeMap<&'static str, Item>;

#[derive(Clone, Debug, PartialEq, Serialize)]
#[serde(untagged)]
pub(super) enum Item {
    Null,
    Flag(bool),
    Number(u64),
    Text(String),
    List(Vec<Item>),
    Object(Fields),
    Role(Role),
}

/// The role that an application exposes to its users. Its members have the
/// order of the template.
#[derive(Clone, Debug, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct Role {
    pub id: String,
    pub display_name: &'static str,
    pub description: &'static str,
    pub origin: &'static str,
    pub allowed_member_types: [&'static str; 1],
    pub is_enabled: bool,
    pub value: Option<&'static str>,
}

impl Item {
    /// An empty text is a value that is not set.
    pub fn optional(text: &str) -> Self {
        if text.is_empty() {
            Self::Null
        } else {
            text.into()
        }
    }
    pub fn bytes(data: &[u8]) -> Self {
        Self::Text(BASE64_STANDARD.encode(data))
    }
}
impl From<&str> for Item {
    fn from(text: &str) -> Self {
        Self::Text(text.into())
    }
}
impl From<&String> for Item {
    fn from(text: &String) -> Self {
        Self::Text(text.clone())
    }
}
impl From<String> for Item {
    fn from(text: String) -> Self {
        Self::Text(text)
    }
}
impl From<bool> for Item {
    fn from(flag: bool) -> Self {
        Self::Flag(flag)
    }
}
impl From<Fields> for Item {
    fn from(fields: Fields) -> Self {
        Self::Object(fields)
    }
}
impl<T: Into<Item>> FromIterator<T> for Item {
    fn from_iter<I: IntoIterator<Item = T>>(items: I) -> Self {
        Self::List(items.into_iter().map(Into::into).collect())
    }
}

/// JSON that is also safe inside HTML and scripts.
pub(super) fn encode(value: &impl Serialize) -> serde_json::Result<String> {
    let text = serde_json::to_string(value)?;
    // These characters can only be a part of a string.
    Ok(text
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029"))
}

/// An answer is complete before it is sent. A client that reads slowly must
/// not hold the directory, which every sign-in needs too.
pub(super) struct Answer {
    pub status: StatusCode,
    body: Option<String>,
    /// The connection ends after the answer.
    last: bool,
}

impl Answer {
    pub const DONE: Self = Self {
        status: StatusCode::NO_CONTENT,
        body: None,
        last: false,
    };
    pub fn new(status: StatusCode, value: &impl Serialize) -> Self {
        match encode(value) {
            Ok(text) => Self {
                status,
                body: Some(text + "\n"),
                last: false,
            },
            Err(_) => Self {
                status: StatusCode::INTERNAL_SERVER_ERROR,
                body: None,
                last: false,
            },
        }
    }
    pub fn send(self) -> Reply {
        let mut reply = Reply::new(Vec::new());
        *reply.status_mut() = self.status;
        let headers = reply.headers_mut();
        headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
        headers.insert(
            header::X_CONTENT_TYPE_OPTIONS,
            HeaderValue::from_static("nosniff"),
        );
        if self.last {
            headers.insert(header::CONNECTION, HeaderValue::from_static("close"));
        }
        if let Some(body) = self.body {
            headers.insert(
                header::CONTENT_TYPE,
                HeaderValue::from_static("application/json"),
            );
            *reply.body_mut() = body.into_bytes();
        }
        reply
    }
}

pub(super) fn ok(fields: Fields) -> Outcome {
    Ok(Answer::new(StatusCode::OK, &fields))
}
pub(super) fn created(fields: Fields) -> Outcome {
    Ok(Answer::new(StatusCode::CREATED, &fields))
}
/// A page with all objects of a collection.
pub(super) fn page(rows: Vec<Fields>) -> Outcome {
    ok(Fields::from([("value", rows.into_iter().collect())]))
}

/// A refused request has changed nothing.
#[derive(Debug)]
pub(super) enum Refusal {
    Status(StatusCode),
    /// The body is too long. Its rest can still be on the connection.
    TooLong,
    /// A Graph error with its own code and text.
    Coded(&'static str, String),
    /// An error of the token endpoint.
    Token(StatusCode, &'static str),
}
pub(super) type Outcome = Result<Answer, Refusal>;

pub(super) const BAD_REQUEST: &str = "Request_BadRequest";
pub(super) const INVALID: Refusal = Refusal::Status(StatusCode::BAD_REQUEST);
pub(super) const UNAUTHORIZED: Refusal = Refusal::Status(StatusCode::UNAUTHORIZED);
pub(super) const DENIED: Refusal = Refusal::Status(StatusCode::FORBIDDEN);
pub(super) const ABSENT: Refusal = Refusal::Status(StatusCode::NOT_FOUND);
pub(super) const CONFLICT: Refusal = Refusal::Status(StatusCode::CONFLICT);
pub(super) const FULL: Refusal = Refusal::Status(StatusCode::TOO_MANY_REQUESTS);
/// The directory has a new owner, or its database or the host failed.
pub(super) const UNAVAILABLE: Refusal = Refusal::Status(StatusCode::SERVICE_UNAVAILABLE);

/// A refusal that the caller can correct.
pub(super) fn correct(message: impl Into<String>) -> Refusal {
    Refusal::Coded(BAD_REQUEST, message.into())
}

fn code(status: StatusCode) -> &'static str {
    match status {
        StatusCode::BAD_REQUEST => BAD_REQUEST,
        StatusCode::UNAUTHORIZED => "InvalidAuthenticationToken",
        StatusCode::FORBIDDEN => "Authorization_RequestDenied",
        StatusCode::NOT_FOUND => "Request_ResourceNotFound",
        StatusCode::CONFLICT => "Conflict",
        StatusCode::TOO_MANY_REQUESTS => "TooManyRequests",
        _ => "ServiceUnavailable",
    }
}

impl From<Refusal> for Answer {
    fn from(refusal: Refusal) -> Self {
        let (status, code, message) = match refusal {
            Refusal::Status(status) => {
                let message = "Directory request refused.".to_owned();
                (status, code(status), message)
            }
            Refusal::TooLong => {
                return Self {
                    last: true,
                    ..INVALID.into()
                };
            }
            Refusal::Coded(code, message) => (StatusCode::BAD_REQUEST, code, message),
            Refusal::Token(status, error) => {
                return Self::new(status, &Fields::from([("error", error.into())]));
            }
        };
        let error = Fields::from([("code", code.into()), ("message", message.into())]);
        Self::new(status, &Fields::from([("error", error.into())]))
    }
}

pub(super) fn complete(outcome: Outcome) -> Answer {
    outcome.unwrap_or_else(Into::into)
}
