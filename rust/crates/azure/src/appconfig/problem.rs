//! Every answer other than success.
use super::{RESOURCE, Reply};
use crate::dataplane::encode;
use http::{HeaderValue, Response, StatusCode, header};
use serde_json::json;
use std::borrow::Cow;
use tenka_sim_rules::azure::{appconfig::Refusal, dataplane};

pub type Result<T, E = Problem> = std::result::Result<T, E>;

/// Without a title it has no body, as for a missing resource and a condition
/// that does not hold.
#[derive(Debug)]
pub struct Problem {
    status: StatusCode,
    kind: &'static str,
    title: Cow<'static, str>,
    name: String,
    detail: Cow<'static, str>,
    /// The header WWW-Authenticate.
    challenge: &'static str,
}

const BLANK: &str = "about:blank";
const INVALID: &str = "https://azconfig.io/errors/invalid-argument";

const fn plain(status: StatusCode, title: &'static str, detail: &'static str) -> Problem {
    Problem {
        status,
        kind: BLANK,
        title: Cow::Borrowed(title),
        name: String::new(),
        detail: Cow::Borrowed(detail),
        challenge: "",
    }
}

const fn bare(status: StatusCode) -> Problem {
    plain(status, "", "")
}

pub const NOT_FOUND: Problem = bare(StatusCode::NOT_FOUND);
pub const NO_RANGE: Problem = bare(StatusCode::RANGE_NOT_SATISFIABLE);
pub const METHOD: Problem = plain(StatusCode::METHOD_NOT_ALLOWED, "Method Not Allowed", "");
pub const MEDIA: Problem = plain(
    StatusCode::UNSUPPORTED_MEDIA_TYPE,
    "Unsupported Media Type",
    "The body must be JSON.",
);
pub const LARGE_BODY: Problem = plain(
    StatusCode::PAYLOAD_TOO_LARGE,
    "The request body is too large",
    "",
);
/// A failure of the storage is never "not found", and its text stays inside.
pub const INTERNAL: Problem = plain(
    StatusCode::INTERNAL_SERVER_ERROR,
    "Local storage operation failed",
    "",
);
pub const FORBIDDEN: Problem = plain(
    StatusCode::FORBIDDEN,
    "Forbidden",
    "The store has publicNetworkAccess Disabled. The simulator has no private endpoint, so nothing reaches its key-values.",
);
/// Azure deletes the access keys of a store that turns them off.
pub fn no_keys() -> Problem {
    Problem {
        challenge: r#"HMAC-SHA256 error="invalid_token" error_description="Invalid Credential", Bearer"#,
        ..plain(
            StatusCode::UNAUTHORIZED,
            "Unauthorized",
            "The store has disableLocalAuth: a request that is signed with an access key is refused.",
        )
    }
}

/// The answer does not depend on the store, or on whether it exists.
pub fn not_the_owner(refusal: dataplane::Refusal) -> Problem {
    let (status, title) = match refusal {
        dataplane::Refusal::Unauthorized => (StatusCode::UNAUTHORIZED, "Unauthorized"),
        _ => (StatusCode::FORBIDDEN, "Forbidden"),
    };
    plain(
        status,
        title,
        "Only the configured local Azure owner may use this store.",
    )
}

pub fn no_store() -> Problem {
    Problem {
        detail: format!("Create it through Azure Resource Manager as {RESOURCE}.").into(),
        ..plain(StatusCode::NOT_FOUND, "No such configuration store", "")
    }
}

pub fn version(title: &'static str, detail: impl Into<Cow<'static, str>>) -> Problem {
    Problem {
        kind: INVALID,
        name: "api-version".into(),
        detail: detail.into(),
        ..plain(StatusCode::BAD_REQUEST, title, "")
    }
}

pub fn invalid(name: &str, detail: impl Into<Cow<'static, str>>) -> Problem {
    Problem {
        kind: INVALID,
        title: format!("Invalid request parameter '{name}'").into(),
        name: name.into(),
        detail: detail.into(),
        ..bare(StatusCode::BAD_REQUEST)
    }
}

impl From<Refusal> for Problem {
    fn from(refusal: Refusal) -> Self {
        match refusal {
            Refusal::Invalid(name, detail) => invalid(&name, detail),
            Refusal::NotFound => NOT_FOUND,
            Refusal::Unmet => bare(StatusCode::PRECONDITION_FAILED),
            Refusal::Unchanged => bare(StatusCode::NOT_MODIFIED),
            Refusal::Locked(key) => Self {
                kind: "https://azconfig.io/errors/key-locked",
                title: format!("Modifying key '{key}' is not allowed").into(),
                name: key,
                detail: "The key is read-only. To allow modification unlock it first.".into(),
                ..bare(StatusCode::CONFLICT)
            },
            Refusal::Exists => Self {
                kind: "https://azconfig.io/errors/already-exists",
                ..plain(StatusCode::CONFLICT, "The resource already exists.", "")
            },
            Refusal::LargeKeyValue => Self {
                name: "entity".into(),
                ..plain(
                    StatusCode::PAYLOAD_TOO_LARGE,
                    "The key-value is too large",
                    "A key-value has at most 10 KB with its key, label, content type, tags and description.",
                )
            },
            Refusal::LargeSnapshot => plain(
                StatusCode::PAYLOAD_TOO_LARGE,
                "The snapshot is too large",
                "A snapshot holds at most 1 MB.",
            ),
            Refusal::OverQuota => Self {
                kind: "https://azconfig.io/errors/too-many-requests",
                ..plain(
                    StatusCode::TOO_MANY_REQUESTS,
                    "Resource utilization has surpassed the assigned quota",
                    "",
                )
            },
        }
    }
}

macro_rules! internal {
    ($($error:ty),*) => {$(
        impl From<$error> for Problem {
            fn from(_: $error) -> Self {
                INTERNAL
            }
        }
    )*};
}
internal!(
    rusqlite::Error,
    serde_json::Error,
    http::header::InvalidHeaderValue
);

impl Problem {
    pub fn reply(self) -> Reply {
        let mut reply = Response::new(Vec::new());
        *reply.status_mut() = self.status;
        let headers = reply.headers_mut();
        if !self.challenge.is_empty() {
            headers.insert(
                header::WWW_AUTHENTICATE,
                HeaderValue::from_static(self.challenge),
            );
        }
        // The space of the stores is the only thing that runs out.
        let full = self.status == StatusCode::TOO_MANY_REQUESTS;
        if full {
            headers.insert("retry-after-ms", HeaderValue::from_static("10"));
        }
        if self.title.is_empty() {
            return reply;
        }
        headers.insert(
            header::CONTENT_TYPE,
            HeaderValue::from_static("application/problem+json; charset=utf-8"),
        );
        let mut body = String::from("{");
        for (member, value) in [
            ("type", self.kind),
            ("title", &self.title),
            ("name", &self.name),
            ("detail", &self.detail),
            ("policy", if full { "Storage" } else { "" }),
        ] {
            if !value.is_empty() {
                body += &format!("\"{member}\":{},", encode(&json!(value)));
            }
        }
        body += &format!("\"status\":{}}}\n", self.status.as_u16());
        *reply.body_mut() = body.into_bytes();
        reply
    }
}
