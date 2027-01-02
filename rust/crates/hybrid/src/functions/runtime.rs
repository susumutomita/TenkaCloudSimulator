//! The Lambda Runtime API and Extensions API for one container, which handles one
//! event at a time.
use super::{
    fault::Fault,
    hosted::{About, Invocation},
};
use crate::sign::hex;
use http::{HeaderMap, HeaderName, HeaderValue, Method, Response, StatusCode, request::Parts};
use http_body_util::BodyExt;
use hyper::{Request, body::Incoming};
use serde::Deserialize;
use serde_json::{Value, json, value::RawValue};
use std::{
    collections::HashMap,
    sync::{Arc, Mutex, MutexGuard, PoisonError},
};
use tenka_sim_workload::service::{self, Body, Handler, full};
use tokio::sync::{oneshot, watch};

const RUNTIME: &str = "/2018-06-01/runtime/";
const EXTENSION: &str = "/2020-01-01/extension/";
const TOKEN: &str = "lambda-extension-identifier";
pub const MAX_EXTENSIONS: usize = 10;
/// Lambda's limit for a synchronous answer.
const PAYLOAD: usize = (6 << 20) + 100;

/// The answer to an event.
pub type Outcome = Result<Vec<u8>, Fault>;

#[derive(Default)]
struct Extension {
    /// It asked for INVOKE events.
    invokes: bool,
    waiting: bool,
    /// What it still has to get.
    event: Option<Arc<Invocation>>,
}

struct Current {
    event: Arc<Invocation>,
    given: bool,
    done: oneshot::Sender<Outcome>,
}

#[derive(Default)]
struct State {
    handler: String,
    /// Extensions of the image, which must register.
    expected: usize,
    /// The runtime asks for an event.
    waiting: bool,
    /// How often it asked. Nobody reads the answer to an earlier question.
    asked: u64,
    extensions: HashMap<String, Extension>,
    current: Option<Current>,
    /// Why the container can serve no more events.
    fault: Option<Fault>,
    closed: bool,
}

impl State {
    fn registered(&self) -> bool {
        self.extensions.len() >= self.expected
            && self
                .extensions
                .values()
                .all(|extension| extension.waiting && extension.event.is_none())
    }

    fn finish(&mut self, outcome: Outcome) {
        if let Some(current) = self.current.take() {
            let _ = current.done.send(outcome); // The event can be over already.
        }
    }
}

pub struct Runtime {
    about: About,
    state: Mutex<State>,
    change: watch::Sender<()>,
}

pub fn random_id() -> String {
    let mut id = [0; 16];
    openssl::rand::rand_bytes(&mut id).expect("the system has random numbers");
    hex(&id)
}

impl Runtime {
    pub fn new(about: About) -> Self {
        Self {
            about,
            state: Mutex::default(),
            change: watch::Sender::new(()),
        }
    }

    fn state(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn changed(&self) {
        self.change.send_replace(());
    }

    /// Waits for a state that gives a value.
    async fn until<T>(&self, mut found: impl FnMut(&mut State) -> Option<T>) -> T {
        let mut change = self.change.subscribe();
        loop {
            change.borrow_and_update();
            if let Some(value) = found(&mut self.state()) {
                return value;
            }
            // The sender lives as long as this.
            let _ = change.changed().await;
        }
    }

    /// Returns when the runtime and every extension ask for an event, or with the
    /// reason why they never will.
    pub async fn ready(&self) -> Result<(), Fault> {
        self.until(|state| match &state.fault {
            Some(fault) => Some(Err(fault.clone())),
            None => {
                (state.current.is_none() && state.waiting && state.registered()).then_some(Ok(()))
            }
        })
        .await
    }

    /// Names the first word of the command that the container runs.
    pub fn handles(&self, handler: &str) {
        self.state().handler = handler.into();
    }

    /// Says how many extensions of the image have to register.
    pub fn expect(&self, count: usize) {
        self.state().expected = count;
        self.changed();
    }

    /// Gives one event to a container that is ready.
    pub fn invoke(&self, event: &Arc<Invocation>) -> oneshot::Receiver<Outcome> {
        let (done, outcome) = oneshot::channel();
        {
            let mut state = self.state();
            if let Some(fault) = &state.fault {
                let _ = done.send(Err(fault.clone()));
            } else {
                for extension in state.extensions.values_mut().filter(|one| one.invokes) {
                    // The runtime can be faster than an extension.
                    extension.event = Some(event.clone());
                }
                state.current = Some(Current {
                    event: event.clone(),
                    given: false,
                    done,
                });
            }
        }
        self.changed();
        outcome
    }

    /// Ends the service of the container. The first reason counts.
    pub fn fail(&self, fault: Fault) {
        {
            let mut state = self.state();
            if state.fault.is_some() {
                return;
            }
            state.fault = Some(fault.clone());
            state.finish(Err(fault));
        }
        self.changed();
    }

    pub fn failed(&self) -> bool {
        self.state().fault.is_some()
    }

    /// Ends the requests that wait for an event.
    pub fn close(&self) {
        self.state().closed = true;
        self.changed();
    }

    async fn answer(&self, request: &Parts, body: &[u8]) -> Response<Body> {
        let path = request.uri.path();
        let (get, post) = (
            request.method == Method::GET,
            request.method == Method::POST,
        );
        if let Some(action) = path.strip_prefix(RUNTIME) {
            match action {
                "invocation/next" if get => return self.next().await,
                "init/error" if post => {
                    self.fail(reported(&request.headers, body));
                    return accepted();
                }
                _ if post => return self.result(&request.headers, action, body),
                _ => {}
            }
        }
        match path.strip_prefix(EXTENSION) {
            Some("register") if post => self.register(&request.headers, body),
            Some("event/next") if get => self.next_for(&request.headers).await,
            Some("init/error" | "exit/error") if post => {
                let kind = text(&request.headers, "lambda-extension-function-error-type");
                let kind = if kind.is_empty() {
                    "Extension.Crash"
                } else {
                    kind
                };
                self.fail(Fault::of_request(kind, "An extension reported an error"));
                accepted()
            }
            _ => refusal(
                StatusCode::NOT_IMPLEMENTED,
                "TenkaCloudSimulator.Unsupported",
                &format!(
                    "TenkaCloud Simulator does not offer {} {path} to a container image.",
                    request.method
                ),
            ),
        }
    }

    async fn next(&self) -> Response<Body> {
        let turn = {
            let mut state = self.state();
            state.waiting = true;
            state.asked += 1;
            state.asked
        };
        self.changed();
        let event = self
            .until(|state| {
                if state.closed || state.asked != turn {
                    return Some(None);
                }
                let current = state.current.as_mut().filter(|current| !current.given)?;
                current.given = true;
                let event = current.event.clone();
                state.waiting = false;
                Some(Some(event))
            })
            .await;
        self.changed();
        let Some(event) = event else { return ended() };
        let mut response = Response::new(full(event.event.clone().into_bytes()));
        let deadline = event.deadline.to_string();
        for (name, value) in [
            ("content-type", "application/json"),
            ("lambda-runtime-aws-request-id", &event.id),
            ("lambda-runtime-deadline-ms", &deadline),
            ("lambda-runtime-invoked-function-arn", &event.arn),
            ("lambda-runtime-trace-id", &event.trace),
            ("lambda-runtime-client-context", &event.client),
            ("lambda-runtime-cognito-identity", &event.identity),
        ] {
            if !matches!(value, "" | "null") {
                let line = value.replace(['\r', '\n'], " ");
                if let Ok(value) = HeaderValue::from_bytes(line.as_bytes()) {
                    let name = HeaderName::from_static(name);
                    response.headers_mut().insert(name, value);
                }
            }
        }
        response
    }

    /// Takes the answer or the error of the current event.
    fn result(&self, headers: &HeaderMap, action: &str, body: &[u8]) -> Response<Body> {
        let rest = action.strip_prefix("invocation/").unwrap_or(action);
        let (id, kind) = rest.split_once('/').unwrap_or((rest, ""));
        let mut state = self.state();
        let given = |current: &Current| current.given && current.event.id == id;
        if !matches!(kind, "response" | "error") || !state.current.as_ref().is_some_and(given) {
            return refusal(
                StatusCode::BAD_REQUEST,
                "InvalidRequestID",
                "Invalid request ID",
            );
        }
        let streams = text(headers, "lambda-runtime-function-response-mode");
        let large = body.len() > PAYLOAD;
        let outcome = if kind == "error" {
            Err(reported(headers, body))
        } else if streams.eq_ignore_ascii_case("streaming") {
            Err(Fault::new(
                "TenkaCloudSimulator.Unsupported",
                "TenkaCloud Simulator does not support response streaming of a container image",
            ))
        } else if large {
            Err(Fault::new(
                "Function.ResponseSizeTooLarge",
                format!(
                    "Response payload size exceeded maximum allowed payload size ({PAYLOAD} bytes)."
                ),
            ))
        } else {
            Ok(body.to_vec())
        };
        let too_large = matches!(&outcome, Err(fault) if fault.kind == "Function.ResponseSizeTooLarge" && kind == "response");
        state.finish(outcome);
        drop(state);
        self.changed();
        if too_large {
            return refusal(
                StatusCode::PAYLOAD_TOO_LARGE,
                "RequestEntityTooLarge",
                "Exceeded maximum allowed payload size",
            );
        }
        accepted()
    }

    fn register(&self, headers: &HeaderMap, body: &[u8]) -> Response<Body> {
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "PascalCase")]
        struct Wish {
            #[serde(alias = "events")]
            events: Option<Vec<String>>,
        }
        let wish = if body.trim_ascii().is_empty() {
            Some(Wish::default())
        } else {
            serde_json::from_slice::<Wish>(body).ok()
        };
        let named = !text(headers, "lambda-extension-name").is_empty();
        let Some(wish) = wish.filter(|_| named) else {
            return refusal(
                StatusCode::BAD_REQUEST,
                "InvalidRequestFormat",
                "An extension needs a name and a list of events",
            );
        };
        let token = random_id();
        let handler = {
            let mut state = self.state();
            if state.extensions.len() >= MAX_EXTENSIONS {
                return refusal(
                    StatusCode::FORBIDDEN,
                    "TooManyExtensions",
                    &format!(
                        "An execution environment can have at most {MAX_EXTENSIONS} extensions"
                    ),
                );
            }
            let events = wish.events.unwrap_or_default();
            let extension = Extension {
                invokes: events.iter().any(|event| event == "INVOKE"),
                ..Extension::default()
            };
            state.extensions.insert(token.clone(), extension);
            state.handler.clone()
        };
        self.changed();
        let about = &self.about;
        let answer = json!({"accountId": about.account, "functionName": about.name,
            "functionVersion": about.version, "handler": handler});
        with(reply(StatusCode::OK, &answer), TOKEN, &token)
    }

    async fn next_for(&self, headers: &HeaderMap) -> Response<Body> {
        let token = text(headers, TOKEN);
        let known = {
            let mut state = self.state();
            let extension = state.extensions.get_mut(token);
            extension.map(|extension| extension.waiting = true)
        };
        if known.is_none() {
            return refusal(
                StatusCode::FORBIDDEN,
                "InvalidExtensionIdentifier",
                "Invalid extension identifier",
            );
        }
        self.changed();
        let event = self
            .until(|state| {
                if state.closed {
                    return Some(None);
                }
                let extension = state.extensions.get_mut(token)?;
                let event = extension.event.take()?;
                extension.waiting = false;
                Some(Some(event))
            })
            .await;
        let Some(event) = event else { return ended() };
        let answer = json!({"deadlineMs": event.deadline, "eventType": "INVOKE",
            "invokedFunctionArn": event.arn, "requestId": event.id,
            "tracing": {"type": "X-Amzn-Trace-Id", "value": event.trace}});
        let answer = reply(StatusCode::OK, &answer);
        with(answer, "lambda-extension-event-identifier", &random_id())
    }
}

impl Handler for Runtime {
    fn handle<'a>(&'a self, request: Request<Incoming>) -> service::Reply<'a> {
        Box::pin(async move {
            let (head, mut body) = request.into_parts();
            let mut data = Vec::new();
            // One more byte than the limit tells a content that is too large.
            while data.len() <= PAYLOAD
                && let Some(frame) = body.frame().await
            {
                let Ok(frame) = frame else { return ended() };
                if let Ok(part) = frame.into_data() {
                    data.extend_from_slice(&part);
                }
            }
            self.answer(&head, &data).await
        })
    }
}

fn text<'a>(headers: &'a HeaderMap, name: &str) -> &'a str {
    let value = headers.get(name).and_then(|value| value.to_str().ok());
    value.unwrap_or_default()
}

fn with(mut response: Response<Body>, name: &'static str, value: &str) -> Response<Body> {
    if let Ok(value) = HeaderValue::from_str(value) {
        response.headers_mut().insert(name, value);
    }
    response
}

fn reply(status: StatusCode, value: &Value) -> Response<Body> {
    let mut response = Response::new(full(format!("{value}\n")));
    *response.status_mut() = status;
    with(response, "content-type", "application/json")
}

fn refusal(status: StatusCode, kind: &str, message: &str) -> Response<Body> {
    reply(status, &json!({"errorMessage": message, "errorType": kind}))
}

fn accepted() -> Response<Body> {
    reply(StatusCode::ACCEPTED, &json!({"status": "OK"}))
}

/// For a client that is gone.
fn ended() -> Response<Body> {
    refusal(
        StatusCode::GONE,
        "TenkaCloudSimulator.Ended",
        "The execution environment ends",
    )
}

/// The error that a runtime reports.
fn reported(headers: &HeaderMap, body: &[u8]) -> Fault {
    #[derive(Default, Deserialize)]
    #[serde(default, rename_all = "camelCase")]
    struct Report {
        error_type: Option<String>,
        error_message: Option<String>,
        stack_trace: Option<Vec<Box<RawValue>>>,
    }
    let report = serde_json::from_slice::<Report>(body).unwrap_or_default();
    let stated = [
        report.error_type.unwrap_or_default(),
        text(headers, "lambda-runtime-function-error-type").into(),
        "Runtime.Unknown".into(),
    ];
    let trace = report.stack_trace.unwrap_or_default();
    let line = |line: Box<RawValue>| {
        serde_json::from_str::<String>(line.get()).unwrap_or_else(|_| line.get().into())
    };
    Fault {
        kind: stated
            .into_iter()
            .find(|kind| !kind.is_empty())
            .unwrap_or_default(),
        message: report.error_message.unwrap_or_default(),
        trace: trace.into_iter().map(line).collect(),
        request: false,
    }
}
