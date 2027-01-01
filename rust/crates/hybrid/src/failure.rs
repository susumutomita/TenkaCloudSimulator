//! The failures that an AWS client can read.
use crate::{
    Reply,
    provision::{self, Fault, Word, new_fault, status_fault},
};
use http::{Response, StatusCode, header};
use std::{error::Error, fmt};

/// A failure with the code of an AWS error. Its message is for the caller.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Failure {
    pub code: String,
    pub message: String,
}

impl Failure {
    pub fn new(code: impl Into<String>, message: impl Into<String>) -> Self {
        Self {
            code: code.into(),
            message: message.into(),
        }
    }

    pub fn invalid(message: impl Into<String>) -> Self {
        Self::new("ValidationError", message)
    }

    /// The failure of this kind in a chain of errors, if there is one.
    pub fn of(error: &anyhow::Error) -> Option<&Self> {
        error.chain().find_map(|e| e.downcast_ref())
    }
}

impl fmt::Display for Failure {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}: {}", self.code, self.message)
    }
}

impl Error for Failure {}

/// Why the simulator cannot serve a signed request. It says nothing about the
/// credentials.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Refusal {
    pub service: String,
    pub reason: String,
}

impl fmt::Display for Refusal {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.reason)
    }
}

impl Error for Refusal {}

impl Refusal {
    pub fn new(service: &str, reason: impl Into<String>) -> Self {
        Self {
            service: service.into(),
            reason: reason.into(),
        }
    }

    /// A service that has no owner for signed requests.
    pub fn unserved(service: &str) -> Self {
        Self::new(
            service,
            format!(
                "TenkaCloud Simulator does not serve signed {service} requests from this caller. The delegation policy does not give the service to the AWS Emulator."
            ),
        )
    }

    /// The answer in the error format that a client of the service can read.
    pub fn reply(&self, media: &str) -> Reply {
        const CODE: &str = "UnsupportedOperation";
        if matches!(self.service.as_str(), "s3" | "cloudfront" | "route53")
            || media.starts_with("application/x-www-form-urlencoded")
        {
            return stack_failure(&Failure::new(CODE, &self.reason).into());
        }
        let media = if media.starts_with("application/x-amz-json-") {
            media
        } else {
            "application/json"
        };
        let body = serde_json::json!({"__type": CODE, "message": self.reason});
        Response::builder()
            .status(StatusCode::BAD_REQUEST)
            .header(header::CONTENT_TYPE, media)
            .header("x-amzn-errortype", CODE)
            .body(format!("{body}\n").into_bytes())
            .expect("the headers of a refusal")
    }
}

/// A call to the AWS Emulator that it answered with an error. Its text leaves the
/// emulator's message out: it answers a call of the operator, but whoever may
/// read the events of a stack can read the reason of a failure.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct EmulatorFailure {
    pub operation: String,
    pub code: String,
    pub message: String,
    pub status: u16,
}

impl EmulatorFailure {
    pub fn fault(&self) -> Fault {
        let known = self.code.len() <= 100
            && self
                .code
                .starts_with(|first: char| first.is_ascii_alphabetic())
            && self
                .code
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b == b'.');
        let kind = if known { &self.code } else { "unknown error" };
        new_fault(Word::received(&self.operation), "", Word::received(kind))
    }

    pub fn of(error: &anyhow::Error) -> Option<&Self> {
        error.chain().find_map(|e| e.downcast_ref())
    }
}

impl fmt::Display for EmulatorFailure {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        self.fault().fmt(f)
    }
}

impl Error for EmulatorFailure {}

/// Describes a call without the wanted answer. The status is zero if there was
/// no answer.
pub fn unanswered(operation: impl Into<Word>, field: impl Into<Word>, status: u16) -> Fault {
    match status {
        0 => new_fault(operation, field, "the AWS Emulator gave no usable answer"),
        200 => new_fault(
            operation,
            field,
            "the answer of the AWS Emulator is incomplete",
        ),
        _ => status_fault(operation, field, status),
    }
}

/// Gives a failure the public text of `fault`.
pub fn publicly(fault: Fault, error: impl Into<anyhow::Error>) -> anyhow::Error {
    error.into().context(fault)
}

/// The public text of a failure, if it has one. A context that somebody added is
/// not in the chain itself, so the error gets asked first.
pub fn public(error: &anyhow::Error) -> Option<Fault> {
    if let Some(fault) = error.downcast_ref::<Fault>() {
        return Some(fault.clone());
    }
    if let Some(failure) = error.downcast_ref::<EmulatorFailure>() {
        return Some(failure.fault());
    }
    error.chain().find_map(|e| {
        e.downcast_ref::<Fault>()
            .cloned()
            .or_else(|| {
                e.downcast_ref::<EmulatorFailure>()
                    .map(EmulatorFailure::fault)
            })
            .or_else(|| e.downcast_ref::<provision::Error>()?.fault().cloned())
    })
}

fn escaped(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    for c in text.chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&#34;"),
            '\'' => out.push_str("&#39;"),
            '\t' => out.push_str("&#x9;"),
            '\n' => out.push_str("&#xA;"),
            '\r' => out.push_str("&#xD;"),
            c if c < ' ' || matches!(c, '\u{fffe}' | '\u{ffff}') => out.push('\u{fffd}'),
            c => out.push(c),
        }
    }
    out
}

/// Text inside an XML element.
pub fn xml_text(text: &str) -> String {
    escaped(text)
}

/// The answer to a Query API request that failed.
pub fn stack_failure(error: &anyhow::Error) -> Reply {
    let (code, message, status) = match Failure::of(error) {
        Some(failure) => {
            let status = match failure.code.as_str() {
                "AccessDenied" => StatusCode::FORBIDDEN,
                "NotImplemented" => StatusCode::NOT_IMPLEMENTED,
                _ => StatusCode::BAD_REQUEST,
            };
            (failure.code.as_str(), failure.message.as_str(), status)
        }
        None => (
            "InternalFailure",
            "Simulator stack operation failed.",
            StatusCode::INTERNAL_SERVER_ERROR,
        ),
    };
    let body = format!(
        r#"<ErrorResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><Error><Type>Sender</Type><Code>{}</Code><Message>{}</Message></Error><RequestId>local-simulator</RequestId></ErrorResponse>"#,
        escaped(code),
        escaped(message)
    );
    Response::builder()
        .status(status)
        .header(header::CONTENT_TYPE, "text/xml")
        .body(body.into_bytes())
        .expect("the headers of a failure")
}

/// A plain answer of this simulator.
pub fn plain(status: StatusCode, message: &str) -> Reply {
    Response::builder()
        .status(status)
        .header(header::CONTENT_TYPE, "text/plain; charset=utf-8")
        .header(header::X_CONTENT_TYPE_OPTIONS, "nosniff")
        .body(format!("{message}\n").into_bytes())
        .expect("the headers of a plain answer")
}

#[test]
fn a_public_failure_holds_no_message_of_the_emulator() {
    let failure = EmulatorFailure {
        operation: "GetRole".into(),
        code: "NoSuchEntity".into(),
        message: "a private name".into(),
        status: 404,
    };
    let wrapped = anyhow::Error::from(failure.clone()).context("the stack");
    assert_eq!(
        public(&wrapped).unwrap().to_string(),
        "GetRole failed: NoSuchEntity"
    );
    assert!(!failure.to_string().contains("private"));
    let lost = anyhow::anyhow!("a broken connection to a private address");
    let lost = lost.context(unanswered("GetRole", "RoleName", 0));
    assert_eq!(
        public(&lost.context("the stack")).unwrap().to_string(),
        "GetRole failed: RoleName: the AWS Emulator gave no usable answer"
    );
    let absent = anyhow::Context::context(None::<()>, unanswered("GetRole", "", 200));
    assert!(public(&absent.unwrap_err()).is_some());
    let lost = publicly(
        unanswered("GetRole", "", 0),
        anyhow::anyhow!("a private address"),
    );
    assert_eq!(
        public(&lost.context("the stack")).unwrap(),
        unanswered("GetRole", "", 0)
    );
    let reply = stack_failure(&Failure::new("AccessDenied", "<no>").into());
    assert_eq!(reply.status(), 403);
    assert!(String::from_utf8_lossy(reply.body()).contains("&lt;no&gt;"));
}
