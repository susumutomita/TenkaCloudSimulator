//! Public errors use fixed descriptions, never the backend's response body.
use super::Operation;
use http::{Response, StatusCode, header};
use serde_json::{Value, json};
use std::time::Duration;
use tenka_sim_rules::policy::quoted_key;

#[derive(Debug, PartialEq)]
pub enum Error {
    Disabled,
    Configuration,
    MissingModel(String),
    Invalid(String),
    TooLarge,
    TranslatedTooLarge,
    Backend(u16, Reason),
    LocalModelMissing,
    Busy,
    SlotsBusy(u8),
    Timeout(Duration),
    Unavailable,
    Canceled,
    /// A failure of the Apple helper, in fixed words.
    Apple(Kind, String),
}

/// What a failure of a helper means for the caller.
#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Kind {
    Unavailable,
    Busy,
    Timeout,
    Failure,
    Unrepresentable,
    TooLarge,
}

#[derive(Debug, PartialEq)]
pub enum Reason {
    Encoding,
    Unread,
    Oversize,
    Http,
    Media,
    Malformed,
    Reported,
    Remote,
    Incomplete,
    NonText,
    Completion,
}

impl Reason {
    fn message(&self, status: u16) -> String {
        match self {
            Self::Encoding => "The local inference request could not be encoded.",
            Self::Unread => "The local backend response could not be read.",
            Self::Oversize => "The local backend response exceeds 1048576 bytes.",
            Self::Http => return format!("The local Ollama backend returned HTTP {status}."),
            Self::Media => "The local backend returned a non-JSON response.",
            Self::Malformed => "The local backend returned malformed JSON.",
            Self::Reported => "The local Ollama backend reported an error.",
            Self::Remote => "The Ollama backend reported remote execution, which this local adapter refuses.",
            Self::Incomplete => "The local backend returned an incomplete chat response.",
            Self::NonText => "The local model returned reasoning, tool-call or image output, which this text-only adapter cannot represent.",
            Self::Completion => "The local backend returned an unsupported completion reason.",
        }.into()
    }
}

// Go renders the validated 1s..5m budget as e.g. 1m0s or 1.25s.
fn timeout_message(timeout: Duration) -> String {
    let minutes = timeout.as_secs() / 60;
    let prefix = if minutes == 0 {
        String::new()
    } else {
        format!("{minutes}m")
    };
    let seconds = timeout.as_secs() % 60;
    let nanos = timeout.subsec_nanos();
    let fraction = if nanos == 0 {
        String::new()
    } else {
        format!(".{nanos:09}").trim_end_matches('0').to_owned()
    };
    format!(
        "The local backend did not finish before the request deadline (at most {prefix}{seconds}{fraction}s)."
    )
}

fn slots_message(slots: u8) -> String {
    format!("All {slots} local inference slots are busy; retry later.")
}

const UNAVAILABLE: &str = "The configured local Ollama backend is unreachable.";
const CANCELED: &str = "The request was canceled before the local backend finished.";
const MISSING: &str =
    "The mapped local model is not available from Ollama; the simulator never downloads models.";
const BUSY: &str = "The local Ollama backend is busy.";
const LIMIT: &str =
    "The translated request exceeds the 2097152-byte local backend transport limit.";

pub(super) fn response(status: StatusCode, body: Value) -> Response<Value> {
    let mut reply = Response::new(body);
    *reply.status_mut() = status;
    reply.headers_mut().insert(
        header::CONTENT_TYPE,
        header::HeaderValue::from_static("application/json"),
    );
    reply
}

pub(super) fn bedrock(status: StatusCode, code: &'static str, message: &str) -> Response<Value> {
    let mut reply = response(status, json!({"message":message}));
    reply
        .headers_mut()
        .insert("x-amzn-errortype", header::HeaderValue::from_static(code));
    reply
}

fn model_error(model: &str, status: u16, message: &str) -> Response<Value> {
    let mut reply = bedrock(
        StatusCode::FAILED_DEPENDENCY,
        "ModelErrorException",
        message,
    );
    reply.body_mut()["resourceName"] = model.into();
    if status > 0 {
        reply.body_mut()["originalStatusCode"] = status.into();
    }
    reply
}

impl Error {
    /// Why there is no text, for a service with errors of its own.
    pub fn reason(&self) -> String {
        match self {
            Self::TranslatedTooLarge => LIMIT.into(),
            Self::LocalModelMissing => MISSING.into(),
            Self::Busy => BUSY.into(),
            Self::SlotsBusy(slots) => slots_message(*slots),
            Self::Timeout(timeout) => timeout_message(*timeout),
            Self::Unavailable => UNAVAILABLE.into(),
            Self::Canceled => CANCELED.into(),
            Self::Backend(status, reason) => reason.message(*status),
            Self::Invalid(message) | Self::Apple(_, message) => message.clone(),
            Self::Disabled | Self::Configuration | Self::MissingModel(_) | Self::TooLarge => {
                "The local inference request is incomplete.".into()
            }
        }
    }

    /// What the operator reads when startup cannot use the backend.
    pub fn message(&self) -> String {
        match self {
            Self::Apple(_, message) => message.clone(),
            // Go names the longest generation here, not the time of the check.
            Self::Timeout(_) => timeout_message(Duration::from_secs(300)),
            _ => UNAVAILABLE.into(),
        }
    }

    /// The caller supplies the same Claude request ID it sends in Request-Id.
    /// Invalid startup configuration must stop startup, never reach the wire.
    pub fn response(self, operation: Operation<'_>, request_id: &str) -> Option<Response<Value>> {
        match operation {
            Operation::Claude(_) => self.claude(request_id),
            Operation::InvokeModel(_) | Operation::Converse(_) if self == Self::Configuration => {
                None
            }
            Operation::InvokeModel(model) | Operation::Converse(model) => Some(self.bedrock(model)),
        }
    }

    /// Configuration errors stop startup, so they have no reply here.
    pub(super) fn bedrock(self, model: &str) -> Response<Value> {
        let invalid =
            |message: &str| bedrock(StatusCode::BAD_REQUEST, "ValidationException", message);
        let missing =
            |message: &str| bedrock(StatusCode::NOT_FOUND, "ResourceNotFoundException", message);
        match self {
            Self::Disabled | Self::Configuration => bedrock(
                StatusCode::NOT_IMPLEMENTED,
                "UnknownOperationException",
                "Amazon Bedrock Runtime inference is disabled in this simulator process. The operator must explicitly select a local backend; there is no cloud or synthetic fallback.",
            ),
            Self::MissingModel(id) => missing(&format!(
                "Model {id} is not mapped to a local backend model by the simulator operator."
            )),
            Self::Invalid(message) => invalid(&message),
            Self::TooLarge => invalid("Request bodies are limited to 1048576 bytes."),
            Self::TranslatedTooLarge => invalid(LIMIT),
            Self::LocalModelMissing => missing(MISSING),
            Self::Unavailable => bedrock(
                StatusCode::SERVICE_UNAVAILABLE,
                "ServiceUnavailableException",
                UNAVAILABLE,
            ),
            Self::Canceled => bedrock(
                StatusCode::SERVICE_UNAVAILABLE,
                "ServiceUnavailableException",
                CANCELED,
            ),
            Self::Timeout(t) => bedrock(
                StatusCode::REQUEST_TIMEOUT,
                "ModelTimeoutException",
                &timeout_message(t),
            ),
            Self::SlotsBusy(n) => bedrock(
                StatusCode::TOO_MANY_REQUESTS,
                "ThrottlingException",
                &slots_message(n),
            ),
            Self::Busy => bedrock(StatusCode::TOO_MANY_REQUESTS, "ThrottlingException", BUSY),
            Self::Backend(status, reason) => model_error(model, status, &reason.message(status)),
            Self::Apple(kind, message) => {
                let (status, code) = match kind {
                    Kind::Unavailable => (
                        StatusCode::SERVICE_UNAVAILABLE,
                        "ServiceUnavailableException",
                    ),
                    Kind::Busy => (StatusCode::TOO_MANY_REQUESTS, "ThrottlingException"),
                    Kind::Timeout => (StatusCode::REQUEST_TIMEOUT, "ModelTimeoutException"),
                    Kind::TooLarge => (StatusCode::BAD_REQUEST, "ValidationException"),
                    Kind::Failure | Kind::Unrepresentable => {
                        return model_error(model, 0, &message);
                    }
                };
                bedrock(status, code, &message)
            }
        }
    }

    pub(super) fn claude(self, id: &str) -> Option<Response<Value>> {
        let overload = StatusCode::from_u16(529).expect("Claude overload status");
        let api_error = |message: &str| {
            (
                StatusCode::INTERNAL_SERVER_ERROR,
                "api_error",
                message.to_owned(),
                false,
            )
        };
        let (status, kind, message, no_retry) = match self {
            Self::Configuration => return None,
            Self::Disabled => (
                StatusCode::NOT_IMPLEMENTED, "api_error",
                "Inference is disabled. The operator can map a Claude model ID to a local model; the simulator never contacts Claude.".into(),
                true,
            ),
            Self::Invalid(message) => (StatusCode::BAD_REQUEST, "invalid_request_error", message, false),
            Self::MissingModel(model) => (
                StatusCode::NOT_FOUND, "not_found_error",
                format!(
                    "The operator has not mapped the model {} to a local model.",
                    quoted_key(&model)
                ), false,
            ),
            Self::TooLarge => (
                StatusCode::PAYLOAD_TOO_LARGE, "request_too_large",
                "The simulator accepts at most 1048576 bytes in this request.".into(), false,
            ),
            Self::TranslatedTooLarge => (StatusCode::PAYLOAD_TOO_LARGE, "request_too_large", LIMIT.into(), false),
            Self::LocalModelMissing => (StatusCode::NOT_FOUND, "not_found_error", MISSING.into(), false),
            Self::Unavailable => api_error(UNAVAILABLE),
            Self::Canceled => api_error(CANCELED),
            Self::Timeout(t) => (StatusCode::GATEWAY_TIMEOUT, "timeout_error", timeout_message(t), true),
            Self::Busy => (overload, "overloaded_error", BUSY.into(), false),
            Self::SlotsBusy(n) => (overload, "overloaded_error", slots_message(n), false),
            Self::Backend(status, reason) => (
                StatusCode::INTERNAL_SERVER_ERROR, "api_error", reason.message(status),
                matches!(reason, Reason::Remote | Reason::NonText),
            ),
            Self::Apple(kind, message) => {
                let (status, code, no_retry) = match kind {
                    Kind::Busy => (overload, "overloaded_error", false),
                    Kind::Timeout => (StatusCode::GATEWAY_TIMEOUT, "timeout_error", true),
                    Kind::TooLarge => (StatusCode::PAYLOAD_TOO_LARGE, "request_too_large", false),
                    Kind::Unavailable | Kind::Failure => {
                        (StatusCode::INTERNAL_SERVER_ERROR, "api_error", false)
                    }
                    Kind::Unrepresentable => (StatusCode::INTERNAL_SERVER_ERROR, "api_error", true),
                };
                (status, code, message, no_retry)
            }
        };
        let mut reply = response(
            status,
            json!({"type":"error","error":{"type":kind,"message":message},"request_id":id}),
        );
        if no_retry {
            reply
                .headers_mut()
                .insert("x-should-retry", header::HeaderValue::from_static("false"));
        }
        Some(reply)
    }
}
