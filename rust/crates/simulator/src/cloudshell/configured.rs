use super::*;
use serde_json::{Value, json};
use std::sync::Arc;
use tenka_sim_aws::cloudshell::{Channel, CloudShell, Error, Result, Status, Visit};
use tenka_sim_guest::qga::Context;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(super) enum Operation {
    Status,
    Open,
    Stop,
}

/// A validated upgrade may try exactly one opening. The visit comes from the
/// original console binding, never a token supplied in the opening message.
pub struct Opening {
    shell: Arc<CloudShell>,
    visit: Option<Visit>,
}
pub(super) fn valid_opening(token: &str, rows: u16, cols: u16) -> bool {
    token.is_empty() && (1..=300).contains(&rows) && (1..=500).contains(&cols)
}
impl Opening {
    pub async fn attach(self, ctx: &Context, token: &str, rows: u16, cols: u16) -> Result<Channel> {
        if !valid_opening(token, rows, cols) {
            return Err(Error::Visit);
        }
        let visit = self.visit.as_ref().ok_or(Error::Visit)?;
        self.shell.attach(ctx, visit, rows, cols).await
    }
}

/// Called only for a configured service. The embedding transport owns the
/// upgrade, scoped cancellation, terminal framing and eventual channel close.
pub fn handle(
    ctx: &Context,
    shell: &Arc<CloudShell>,
    visit: Option<&Visit>,
    req: &mut Input,
    upgrade: impl FnOnce(&mut Input, Opening) -> Reply,
) -> Option<Reply> {
    route(
        req,
        |operation| {
            let visit = visit.ok_or(Error::Visit)?;
            match operation {
                Operation::Status => shell.status(ctx, visit),
                Operation::Open => shell.open(ctx, visit),
                Operation::Stop => shell.stop(ctx, visit),
            }
        },
        |request| {
            upgrade(
                request,
                Opening {
                    shell: shell.clone(),
                    visit: visit.cloned(),
                },
            )
        },
    )
}

pub(super) fn route(
    req: &mut Input,
    operate: impl FnOnce(Operation) -> Result<Status>,
    upgrade: impl FnOnce(&mut Input) -> Reply,
) -> Option<Reply> {
    if path(req)? == Path::Channel {
        let h = req.headers();
        if h.get_all(header::ORIGIN).iter().count() != 1
            || h[header::ORIGIN].is_empty()
            || tenka_sim_wire::websocket::check(req).is_err()
        {
            return Some(error(400, "Unsupported terminal upgrade"));
        }
        if h.get(header::SEC_WEBSOCKET_PROTOCOL)
            .is_some_and(|v| !v.is_empty())
        {
            return Some(error(400, "Unsupported terminal subprotocol"));
        }
        return Some(upgrade(req));
    }
    let op = match req.method().as_str() {
        "GET" => Operation::Status,
        "POST" => Operation::Open,
        "DELETE" => Operation::Stop,
        _ => {
            return Some(
                Response::builder()
                    .status(405)
                    .header(header::ALLOW, "GET, POST, DELETE")
                    .body(vec![])
                    .expect("fixed methods"),
            );
        }
    };
    Some(match operate(op) {
        Ok(status) => {
            let mut s = serde_json::to_string(&status)
                .expect("CloudShell status")
                .replace('&', "\\u0026")
                .replace('<', "\\u003c")
                .replace('>', "\\u003e")
                .replace('\u{2028}', "\\u2028")
                .replace('\u{2029}', "\\u2029");
            s.push('\n');
            Response::builder()
                .header(header::CONTENT_TYPE, "application/json")
                .body(s.into_bytes())
                .expect("fixed status headers")
        }
        Err(e @ (Error::Visit | Error::Denied(_))) => error(403, &e.to_string()),
        Err(Error::Busy) => error(
            423,
            "CloudShell is open with another role or in another region. Close its page, then try again.",
        ),
        Err(_) => error(409, "CloudShell is unavailable"),
    })
}

/// Append the handoff destination only to an authenticated capabilities
/// document. The console page additionally requires an active scoped visit.
pub fn capabilities(shell: Option<&CloudShell>, document: &mut Value) {
    if shell.is_some() {
        advertise(document)
    }
}
pub(super) fn advertise(document: &mut Value) {
    let Some(destinations) = document
        .pointer_mut("/consoleHandoff/services")
        .and_then(Value::as_array_mut)
    else {
        return;
    };
    if !destinations.iter().any(|v| v == "cloudshell") {
        destinations.push(json!("cloudshell"));
    }
    if document.get("consoleScope").is_some_and(Value::is_object)
        && let Some(services) = document.get_mut("services").and_then(Value::as_object_mut)
    {
        services.insert("cloudshell".into(), json!({"console":true}));
    }
}
