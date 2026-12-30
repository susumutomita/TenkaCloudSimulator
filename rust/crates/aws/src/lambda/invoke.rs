//! A call may read SSM or S3 while it runs. The request thread handles those
//! operations under the saved role, never holding a database lock while waiting.
use super::*;
use crate::apigateway::Caller;

#[cfg(test)]
mod tests;

#[derive(Clone, Copy)]
struct Proxy<'a> {
    deadline: Instant,
    caller: Option<Caller<'a>>,
}
impl<'a> Proxy<'a> {
    fn new(now: Instant, caller: Option<Caller<'a>>) -> Self {
        let limit = now + Duration::from_secs(29);
        Self {
            deadline: caller.map_or(limit, |c| limit.min(c.deadline)),
            caller,
        }
    }
    fn finish(self, completed: Instant, result: &mut Execution) {
        if result.stopped.is_none() && self.stopped(completed) {
            result.stopped = Some(Termination::Cancelled);
            result.payload.clear();
        }
    }
    fn stopped(self, now: Instant) -> bool {
        now >= self.deadline || self.caller.is_some_and(|c| (c.stop)())
    }
}

use crate::cfn::{
    callback,
    driver::{Outcome as Completion, Work},
};
struct Background<'a> {
    work: &'a Work,
    stopping: &'a dyn Fn() -> bool,
    started: bool,
}

use crate::logs::lambda::{Destination, Outcome, Run, deliver};
use base64::{Engine, engine::general_purpose::STANDARD};
use std::{
    sync::mpsc,
    time::{Duration, Instant},
};
use tenka_sim_python::{Execution, Invocation, Native, Termination};

#[derive(Default)]
pub struct Runtime {
    native: OnceLock<Option<Native>>,
    process: OnceLock<String>,
}
impl Runtime {
    /// Seal lazy initialization too, so a queued request cannot start a fresh interpreter.
    pub fn close(&self) {
        if let Some(native) = self.native.get_or_init(|| None) {
            native.close();
        }
    }
}
enum Message {
    Began(mpsc::Sender<()>),
    Call(Vec<u8>, Instant, mpsc::Sender<Vec<u8>>),
}

// Queue admission uses the saved absolute callback deadline. Once the
// runtime has acknowledged start, only the service duration applies.
fn expired(
    start: Option<Duration>,
    queued_until: i64,
    limit: Duration,
    now: i128,
    elapsed: Duration,
) -> bool {
    match start {
        None => now >= i128::from(queued_until),
        Some(start) => elapsed.saturating_sub(start) >= limit,
    }
}
#[test]
fn queued_and_running_callbacks_use_distinct_deadlines() {
    let limit = Duration::from_secs(3);
    assert!(!expired(None, 42, limit, 41, limit));
    assert!(expired(None, 42, limit, 42, Duration::ZERO));
    assert!(!expired(Some(limit), 42, limit, 43, limit));
    assert!(expired(Some(limit), 42, limit, 43, limit + limit));
}

fn callback_stopped(
    ctx: &Context<'_>,
    request: &callback::Request,
    limit: Duration,
    start: Option<Duration>,
    stopping: &dyn Fn() -> bool,
) -> bool {
    if stopping()
        || expired(
            start,
            request.deadline,
            limit,
            ctx.host.unix_nanos(),
            ctx.host.elapsed(),
        )
    {
        return true;
    }
    let r = &request.reference;
    ctx.db().is_ok_and(|db| {
        db.query_row(
            "SELECT state='CANCELLED' FROM aws_cfn_custom_callbacks WHERE stack_id=? AND request_id=?",
            [&r.stack_id, &r.request_id],
            |row|row.get(0),
        ).unwrap_or(false)
    })
}

// Check after receiving and before dispatch, even when SDK calls keep
// the channel busy enough that the idle timeout never expires.
fn next_message(
    rx: &mpsc::Receiver<Message>,
    cancelled: &std::sync::atomic::AtomicBool,
    stop: impl Fn() -> bool,
) -> Option<Message> {
    loop {
        let message = rx.recv_timeout(Duration::from_millis(100));
        if matches!(message, Err(mpsc::RecvTimeoutError::Disconnected)) {
            return None;
        }
        if stop() {
            cancelled.store(true, std::sync::atomic::Ordering::Release);
            return None;
        }
        if let Ok(message) = message {
            return Some(message);
        }
    }
}

#[test]
#[expect(
    clippy::disallowed_methods,
    reason = "SDK messages carry a monotonic deadline"
)]
fn cancellation_preempts_a_ready_sdk_call() {
    use std::sync::atomic::{AtomicBool, Ordering};
    let (tx, rx) = mpsc::channel();
    let (reply, answer) = mpsc::channel();
    let cancelled = AtomicBool::new(false);
    tx.send(Message::Call(
        Vec::new(),
        Instant::now() + Duration::from_secs(30),
        reply,
    ))
    .unwrap();
    assert!(next_message(&rx, &cancelled, || true).is_none());
    assert!(cancelled.load(Ordering::Acquire));
    assert_eq!(answer.try_recv(), Err(mpsc::TryRecvError::Disconnected));
}

#[expect(
    clippy::disallowed_methods,
    reason = "Native WASI invocation has an independent worker and monotonic deadline"
)]
fn run(
    ctx: &Context<'_>,
    runner: &Native,
    f: &Function,
    dest: &Destination,
    event: Vec<u8>,
    mut background: Option<&mut Background<'_>>,
    proxy: Option<Proxy<'_>>,
) -> Result<Execution> {
    let (tx, rx) = mpsc::channel();
    let start = tx.clone();
    let input = Invocation {
        background: background.is_some(),
        nested: proxy.and_then(|p| p.caller).is_some(),
        answer: proxy
            .and_then(|p| p.caller)
            .map(|c| c.answer)
            .unwrap_or_default(),
        code: f.code.clone(),
        handler: f.handler.clone(),
        event,
        environment: f.environment.clone().unwrap_or_default(),
        context: [
            ("function_name", f.name.clone()),
            ("function_version", "$LATEST".into()),
            ("invoked_function_arn", arn(&f.region, &f.name)),
            ("memory_limit_in_mb", "128".into()),
            ("aws_request_id", dest.request_id.clone()),
            ("log_group_name", dest.group.clone()),
            ("log_stream_name", dest.stream.clone()),
        ]
        .into_iter()
        .map(|(k, v)| (k.to_string(), v))
        .collect(),
        timeout: Duration::from_secs(f.timeout.try_into().map_err(|_| Error::internal())?),
        modules: bridge::modules(),
        begin: Some(Box::new(move || {
            let (ack, wait) = mpsc::channel();
            start.send(Message::Began(ack))?;
            wait.recv()?;
            Ok(())
        })),
        exchange: Some(Box::new(move |body, deadline| {
            let (answer, receiver) = mpsc::channel();
            tx.send(Message::Call(body.to_vec(), deadline, answer))?;
            Ok(receiver.recv_timeout(deadline.saturating_duration_since(Instant::now()))?)
        })),
        ..Default::default()
    };
    let cancelled = input.cancelled.clone();
    let mut http_count = 0;
    let proxy_deadline = proxy.map(|p| p.deadline);
    let mut began = None;
    let output = std::thread::scope(|scope| -> Result<Execution> {
        let worker = std::thread::Builder::new()
            .name("lambda-python".into())
            .spawn_scoped(scope, move || (runner.run(input), Instant::now()))
            .map_err(|_| Error::internal())?;
        loop {
            // This poll also runs while the nested interpreter waits for
            // admission, before it can send its first Began notification.
            let stop = || {
                if proxy.is_some_and(|p| p.stopped(Instant::now())) {
                    return true;
                }
                background.as_ref().is_some_and(|b| {
                    callback_stopped(
                        ctx,
                        &b.work.request,
                        b.work.limit,
                        began.map(|(_, start)| start),
                        b.stopping,
                    )
                })
            };
            let Some(message) = next_message(&rx, &cancelled, stop) else {
                break;
            };
            match message {
                Message::Began(ack) => {
                    if let Some(b) = &mut background {
                        if (b.stopping)()
                            || callback::start(
                                &*ctx.db()?,
                                ctx.host,
                                &b.work.request.reference,
                                b.work.limit,
                            )
                            .is_err()
                        {
                            continue;
                        }
                        b.started = true;
                    }
                    began = Some((ctx.host.unix_millis(), ctx.host.elapsed()));
                    let _ = ack.send(());
                }
                Message::Call(body, deadline, reply) => {
                    let deadline = proxy_deadline.map_or(deadline, |end| deadline.min(end));
                    if Instant::now() >= deadline {
                        continue;
                    }
                    if let Some(bg) = &background {
                        let db = ctx.db()?;
                        if Instant::now() >= deadline {
                            continue;
                        }
                        if let Some(result) = bg
                            .work
                            .sink
                            .exchange(&db, ctx.host, &body)
                            .map_err(|_| Error::internal())?
                        {
                            let _ = reply.send(result);
                            continue;
                        }
                    }
                    // An in-process REST request can enter a different Lambda.
                    // It must acquire its own role and never inherit the writer.
                    if let Some(result) = crate::apigateway::guest::exchange(
                        ctx,
                        &body,
                        &mut http_count,
                        proxy.and_then(|p| p.caller).is_none(),
                        deadline,
                        &stop,
                    ) {
                        if stop() {
                            cancelled.store(true, std::sync::atomic::Ordering::Release);
                            break;
                        }
                        // Dropping the response sender propagates a transport
                        // error through Python's normal CapabilityFailure path.
                        if let Ok(result) = result
                            && Instant::now() < deadline
                        {
                            let _ = reply.send(result);
                        }
                        continue;
                    }
                    let mut db = ctx.db()?;
                    if Instant::now() < deadline {
                        let result = bridge::scoped_exchange(
                            &mut db,
                            ctx.host,
                            &f.role,
                            &f.region,
                            &body,
                            ctx.key,
                            background.as_ref().map(|b| &b.work.writer),
                        );
                        let _ = reply.send(result);
                    }
                }
            }
        }
        // Release any waiting SDK reply before joining a cancelled guest.
        drop(rx);
        // The worker can finish between polls. Charge the actual completion
        // time to the integration, excluding scheduling delay after exit.
        let (result, completed) = worker.join().map_err(|_| Error::internal())?;
        let mut result = result.map_err(|_| Error::internal())?;
        if let Some(proxy) = proxy {
            proxy.finish(completed, &mut result);
        }
        Ok(result)
    })?;
    if let Some((started_ms, start)) = began {
        let outcome = match &output.stopped {
            Some(Termination::Deadline) => Outcome::Deadline,
            Some(Termination::Cancelled) => Outcome::CallerLeft,
            Some(_) => Outcome::Stopped,
            None if output.function_error => Outcome::FunctionError(&output.payload),
            None => Outcome::Success,
        };
        let log = Run {
            started_ms,
            ended_ms: ctx.host.unix_millis(),
            elapsed: ctx.host.elapsed().saturating_sub(start),
            logs: &output.logs,
            log_tail: &output.log_tail,
            outcome,
        };
        if !ctx
            .db()
            .is_ok_and(|mut db| deliver(&mut db, ctx.host, &f.role, dest, log).is_ok())
        {
            ctx.host.log("Lambda log delivery failed");
        }
    }
    Ok(output)
}

impl Context<'_> {
    pub(super) fn invoke(&self, r: &Input, region: &str, name: &str) -> Result<Output> {
        let kind = field(r, "x-amz-invocation-type");
        let log = field(r, "x-amz-log-type");
        if !matches!(kind, "" | "RequestResponse" | "DryRun")
            || !matches!(log, "" | "None" | "Tail")
            || kind == "DryRun" && log == "Tail"
            || !field(r, "x-amz-client-context").is_empty()
        {
            return Err(Error::unsupported(
                "Only synchronous invocation (optional Tail) or DryRun without Tail is supported; client context is unsupported.",
            ));
        }
        let f = {
            let db = self.db()?;
            let f = store::get(&db, region, name)?;
            store::execution_role(&db, &f.role)?;
            f
        };
        if kind == "DryRun" {
            return Ok(respond(204, None));
        }
        if r.body().len() > 256 << 10 {
            return Err(Error::oversized("Invocation payload exceeds 256 KiB."));
        }
        let event = if r.body().is_empty() {
            b"{}".to_vec()
        } else {
            r.body().clone()
        };
        if serde_json::from_slice::<serde::de::IgnoredAny>(&event).is_err() {
            return Err(Error::invalid("Invocation payload must be JSON."));
        }
        self.runner()?;
        let mut output = self.execute(&f, event).unwrap_or_else(|_| Execution {
            stopped: Some(Termination::MissingResult),
            ..Default::default()
        });
        if output.stopped.is_some() {
            output.function_error = true;
            output.payload=br#"{"errorMessage":"Function execution stopped: time, memory, output, cancellation or sandbox limit.","errorType":"Runtime.SandboxError"}"#.to_vec();
        }
        let mut response = Response::builder()
            .header("content-type", "application/json")
            .header("x-amz-executed-version", "$LATEST");
        if output.function_error {
            response = response.header("x-amz-function-error", "Unhandled");
        }
        if log == "Tail" {
            response = response.header("x-amz-log-result", STANDARD.encode(output.log_tail));
        }
        response.body(output.payload).map_err(|_| Error::internal())
    }

    fn runner(&self) -> Result<&Native> {
        self.runtime
            .native
            .get_or_init(|| Native::new().ok())
            .as_ref()
            .ok_or_else(Error::internal)
    }
    pub(crate) fn execute(&self, f: &Function, event: Vec<u8>) -> Result<Execution> {
        self.execute_with(f, event, None, None)
    }
    #[expect(
        clippy::disallowed_methods,
        reason = "Start the native proxy budget before lazy interpreter setup"
    )]
    pub(crate) fn execute_proxy(
        &self,
        f: &Function,
        event: Vec<u8>,
        answer: Option<Caller<'_>>,
    ) -> Result<Execution> {
        let proxy = Proxy::new(Instant::now(), answer);
        self.execute_with(f, event, None, Some(proxy))
    }
    pub(crate) fn run_custom(&self, mut work: Work, stopping: &dyn Fn() -> bool) -> Completion {
        let event = std::mem::take(&mut work.event);
        let mut b = Background {
            work: &work,
            started: false,
            stopping,
        };
        let result = self.execute_with(&work.function, event, Some(&mut b), None);
        let reason = match result {
            _ if !b.started => "The simulator could not start the function.".into(),
            Ok(e) if e.stopped == Some(Termination::Deadline) => {
                "The function ended at its time limit without an answer.".into()
            }
            Err(_) => "The function stopped without an answer.".into(),
            Ok(e) if e.stopped.is_some() => "The function stopped without an answer.".into(),
            Ok(e) if e.function_error => {
                let payload: Value = serde_json::from_slice(&e.payload).unwrap_or_default();
                format!(
                    "The function failed without an answer: {}.",
                    payload["errorType"].as_str().unwrap_or_default()
                )
            }
            Ok(_) => "The function returned without an answer to its ResponseURL.".into(),
        };
        Completion {
            started: b.started,
            reason,
            interrupted: false,
        }
    }
    #[expect(
        clippy::disallowed_methods,
        reason = "Check native setup against the original proxy deadline"
    )]
    fn execute_with(
        &self,
        f: &Function,
        event: Vec<u8>,
        background: Option<&mut Background<'_>>,
        proxy: Option<Proxy<'_>>,
    ) -> Result<Execution> {
        let check = || {
            if proxy.is_some_and(|p| p.stopped(Instant::now())) {
                return Err(Error::internal());
            }
            Ok(())
        };
        check()?;
        let runtime = self.runtime;
        let runner = self.runner()?;
        if runtime.process.get().is_none() {
            let _ = runtime
                .process
                .set(tenka_sim_core::id::random_text(self.host).map_err(|_| Error::internal())?);
        }
        let mut dest = Destination::new(
            self.host,
            runtime.process.get().ok_or_else(Error::internal)?,
            &f.region,
            &f.name,
            &f.revision,
            &f.log_group,
        )
        .map_err(|_| Error::internal())?;
        if let Some(b) = &background {
            dest.request_id = b.work.request.reference.invocation_id.clone();
        }
        check()?;
        run(self, runner, f, &dest, event, background, proxy)
    }
}
