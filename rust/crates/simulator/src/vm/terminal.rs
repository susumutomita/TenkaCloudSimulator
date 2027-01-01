//! The terminal of the console: requests of a page that is bound to one
//! instance, and the WebSocket between the page and the shell.
mod page;

use super::{Machines, plain};
use crate::{Host, NativeHost, access::terminal::bound::Bound};
use http::{Request, Response, StatusCode, header};
use percent_encoding::{AsciiSet, NON_ALPHANUMERIC, percent_decode_str, utf8_percent_encode};
use std::{sync::Arc, time::Duration};
use tenka_sim_aws::{
    ec2::machine::{Instances, Terminals},
    ssm::sessions::{Error, Sessions, Ticket},
};
use tenka_sim_guest::{battle::instance::sessions::Slot, qga::Context};
use tenka_sim_wire::websocket;
use tokio::time::Instant;

pub(super) type Store = Sessions<Terminals>;
type Reply = Response<Vec<u8>>;

const CHANNEL: &str = "/_simulator/v1/terminal-channel/";
/// A start waits for the shell, and perhaps for the end of an earlier one.
const WAIT: Duration = Duration::from_secs(60);
const UPGRADE: Duration = Duration::from_secs(5);

pub(super) struct Shells {
    store: Arc<Store>,
    /// Where a page opens the channel of a session.
    base: String,
}

impl Shells {
    pub(super) fn new(
        machines: &Arc<Instances>,
        db: &super::Shared,
        origin: &str,
        lifetime: Context,
        image_sha256: String,
    ) -> anyhow::Result<Self> {
        let backend = Slot::default().get(Terminals::new(machines.clone()), image_sha256)?;
        let host = Arc::new(NativeHost::default());
        Ok(Self {
            store: Arc::new(Sessions::new(db.clone(), host, backend, lifetime)?),
            base: format!("{}{CHANNEL}", origin.replacen("http", "ws", 1)),
        })
    }
    pub(super) async fn shutdown(&self, ctx: &Context) -> anyhow::Result<()> {
        self.store.shutdown(ctx).await
    }
}

fn json(content: &str, body: &serde_json::Value) -> Reply {
    Response::builder()
        .header(header::CONTENT_TYPE, content)
        .body(format!("{body}\n").into_bytes())
        .expect("fixed headers")
}

#[derive(Default)]
struct Input {
    target: String,
    document: String,
    session: String,
}
/// Exactly these text fields, each at most once, in any case.
fn input(body: &[u8]) -> Option<Input> {
    if body.len() > 4096 {
        return None;
    }
    let document = tenka_sim_wire::local::terminal_document(body)?;
    let fields: std::collections::BTreeMap<String, Option<String>> =
        serde_json::from_slice(&document).ok()?;
    let mut input = Input::default();
    for (key, value) in fields {
        let place = match key.to_ascii_lowercase().as_str() {
            "target" => &mut input.target,
            "documentname" => &mut input.document,
            "sessionid" => &mut input.session,
            _ => return None,
        };
        *place = value.unwrap_or_default();
    }
    Some(input)
}

impl Machines {
    /// A request of a page. Its role and its cookie are checked already.
    pub(crate) fn terminal(&self, bound: &Bound, mut request: Request<Vec<u8>>) -> Reply {
        let Some(shells) = &self.shells else {
            return plain(StatusCode::FORBIDDEN, "Participant terminal unavailable");
        };
        let path = percent_decode_str(request.uri().path())
            .decode_utf8_lossy()
            .into_owned();
        match path.as_str() {
            "/_simulator/v1/terminal-control" => self.control(shells, bound, &request),
            "/_simulator/v1/terminal-readiness" => self.readiness(shells, bound, &request),
            _ => match path.strip_prefix(CHANNEL) {
                Some(id) if request.method() == "GET" => {
                    self.channel(shells, bound, id, &mut request)
                }
                _ => plain(StatusCode::NOT_FOUND, "404 page not found"),
            },
        }
    }

    /// Only whether the shell could be opened now. It starts nothing.
    fn readiness(&self, shells: &Shells, bound: &Bound, request: &Request<Vec<u8>>) -> Reply {
        if request.method() != "GET" {
            let mut reply = Reply::default();
            *reply.status_mut() = StatusCode::METHOD_NOT_ALLOWED;
            return reply;
        }
        let ctx = Context::until(Instant::now() + WAIT);
        let connectable = self.wait(
            shells
                .store
                .connectable(&ctx, &bound.region, &bound.instance),
        );
        let mut reply = json(
            "application/json",
            &serde_json::json!({
                "Target": bound.instance, "Region": bound.region, "Connectable": connectable
            }),
        );
        reply.headers_mut().insert(
            header::CACHE_CONTROL,
            header::HeaderValue::from_static("no-store"),
        );
        reply
    }

    fn control(&self, shells: &Shells, bound: &Bound, request: &Request<Vec<u8>>) -> Reply {
        let invalid = || plain(StatusCode::BAD_REQUEST, "Invalid terminal request");
        let headers = request.headers();
        let json_type = "application/x-amz-json-1.1";
        if request.method() != "POST"
            || headers
                .get(header::CONTENT_TYPE)
                .is_none_or(|v| v != json_type)
            || headers.get_all("x-amz-target").iter().count() != 1
        {
            return invalid();
        }
        let Some(input) = input(request.body()) else {
            return invalid();
        };
        let (caller, region, store) = (bound.caller(), &bound.region, &shells.store);
        let ctx = Context::until(Instant::now() + WAIT);
        let named =
            input.target.is_empty() && input.document.is_empty() && !input.session.is_empty();
        let opened = |ticket: Ticket| {
            serde_json::json!({
                "SessionId": ticket.session,
                "StreamUrl": format!("{}{}", shells.base, utf8_percent_encode(&ticket.session, SEGMENT)),
                "TokenValue": ticket.token
            })
        };
        // A fixed name: the log never repeats what the request says.
        let (action, result) = match headers["x-amz-target"].as_bytes() {
            b"AmazonSSM.StartSession" => {
                if input.target != bound.instance || !input.session.is_empty() {
                    return plain(StatusCode::FORBIDDEN, "Terminal target mismatch");
                }
                let started = store.start(&ctx, &caller, region, &input.target, &input.document);
                ("StartSession", self.wait(started).map(opened))
            }
            b"AmazonSSM.ResumeSession" if named => {
                let resumed = store.resume(&caller, region, &input.session);
                ("ResumeSession", self.wait(resumed).map(opened))
            }
            b"AmazonSSM.TerminateSession" if named => {
                let ended = self.wait(store.terminate(&ctx, &caller, region, &input.session));
                let body = serde_json::json!({"SessionId": input.session});
                ("TerminateSession", ended.map(|()| body))
            }
            b"AmazonSSM.ResumeSession" | b"AmazonSSM.TerminateSession" => return invalid(),
            _ => return plain(StatusCode::BAD_REQUEST, "Unsupported terminal action"),
        };
        match result {
            Ok(body) => json(json_type, &body),
            Err(Error::Busy) => plain(
                StatusCode::LOCKED,
                "Another terminal is open on this instance",
            ),
            Err(e) => {
                let reason = match e {
                    Error::Internal(e) => format!("{e:#}"),
                    other => other.failure().message,
                };
                NativeHost::default().log(&format!("Terminal {action} did not work: {reason}"));
                plain(
                    StatusCode::CONFLICT,
                    "Terminal operation refused or outcome unknown",
                )
            }
        }
    }

    fn channel(
        &self,
        shells: &Shells,
        bound: &Bound,
        id: &str,
        request: &mut Request<Vec<u8>>,
    ) -> Reply {
        let bad = |message| plain(StatusCode::BAD_REQUEST, message);
        if id.is_empty() || id.len() > 256 || id.contains(['/', '?', '#']) {
            return bad("Invalid session");
        }
        let headers = request.headers();
        if headers.get_all(header::ORIGIN).iter().count() != 1 || websocket::check(request).is_err()
        {
            return bad("Unsupported terminal upgrade");
        }
        if headers
            .get(header::SEC_WEBSOCKET_PROTOCOL)
            .is_some_and(|v| !v.is_empty())
        {
            return bad("Unsupported terminal subprotocol");
        }
        let Ok((reply, upgrade)) = websocket::accept(request, "") else {
            return plain(
                StatusCode::INTERNAL_SERVER_ERROR,
                "Terminal upgrade unavailable",
            );
        };
        let (store, bound, id) = (shells.store.clone(), bound.clone(), id.to_owned());
        self.handle.spawn(async move {
            let Ok(socket) = upgrade.within(UPGRADE).await else {
                return;
            };
            let caller = bound.caller();
            tokio::select! {
                _ = bound.open.cancelled() => {}
                _ = page::converse(socket, &store, &caller, &id) => {}
            }
        });
        reply
    }
}

/// What Go leaves as it is in a path segment of a URL.
const SEGMENT: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'~')
    .remove(b'$')
    .remove(b'&')
    .remove(b'+')
    .remove(b'=')
    .remove(b':')
    .remove(b'@');
