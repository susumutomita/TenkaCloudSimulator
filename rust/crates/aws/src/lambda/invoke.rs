//! A call may read SSM or S3 while it runs. The request thread handles those
//! operations under the saved role, never holding a database lock while waiting.
use super::*;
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
    Began,
    Call(Vec<u8>, Instant, mpsc::Sender<Vec<u8>>),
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
) -> Result<Execution> {
    let (tx, rx) = mpsc::channel();
    let start = tx.clone();
    let input = Invocation {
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
            start.send(Message::Began)?;
            Ok(())
        })),
        exchange: Some(Box::new(move |body, deadline| {
            let (answer, receiver) = mpsc::channel();
            tx.send(Message::Call(body.to_vec(), deadline, answer))?;
            Ok(receiver.recv_timeout(deadline.saturating_duration_since(Instant::now()))?)
        })),
        ..Default::default()
    };
    let mut began = None;
    let output = std::thread::scope(|scope| -> Result<Execution> {
        let worker = std::thread::Builder::new()
            .name("lambda-python".into())
            .spawn_scoped(scope, move || runner.run(input))
            .map_err(|_| Error::internal())?;
        for message in rx {
            match message {
                Message::Began => began = Some((ctx.host.unix_millis(), ctx.host.elapsed())),
                Message::Call(body, deadline, reply) => {
                    let mut db = ctx.db()?;
                    if Instant::now() < deadline {
                        let result =
                            bridge::exchange(&mut db, ctx.host, &f.role, &f.region, &body, ctx.key);
                        let _ = reply.send(result);
                    }
                }
            }
        }
        worker
            .join()
            .map_err(|_| Error::internal())?
            .map_err(|_| Error::internal())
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
        let runtime = self.runtime;
        let runner = self.runner()?;
        if runtime.process.get().is_none() {
            let _ = runtime
                .process
                .set(tenka_sim_core::id::random_text(self.host).map_err(|_| Error::internal())?);
        }
        let dest = Destination::new(
            self.host,
            runtime.process.get().ok_or_else(Error::internal)?,
            &f.region,
            &f.name,
            &f.revision,
            &f.log_group,
        )
        .map_err(|_| Error::internal())?;
        run(self, runner, f, &dest, event)
    }
}

#[test]
fn shutdown_seals_lazy_runtime_and_cancels_an_active_program() {
    let unused = Runtime::default();
    unused.close();
    assert!(matches!(unused.native.get(), Some(None)));
    let runtime = Runtime::default();
    let native = runtime
        .native
        .get_or_init(|| Some(Native::new().unwrap()))
        .as_ref()
        .unwrap();
    let bundle = tenka_sim_python::package::Program {
        source: "import time; time.sleep(45)".into(),
        argv: Some(vec!["-c".into()]),
    }
    .invocation()
    .unwrap();
    let (sent, started) = mpsc::channel();
    #[expect(
        clippy::disallowed_methods,
        reason = "native shutdown while the interpreter holds a worker permit"
    )]
    std::thread::scope(|scope| {
        let running = scope.spawn(|| {
            native.run(Invocation {
                code: bundle.code,
                handler: bundle.handler,
                event: bundle.event,
                timeout: Duration::from_secs(60),
                begin: Some(Box::new(move || {
                    sent.send(()).unwrap();
                    Ok(())
                })),
                ..Default::default()
            })
        });
        started.recv_timeout(Duration::from_secs(10)).unwrap();
        runtime.close();
        assert_eq!(
            running.join().unwrap().unwrap().stopped,
            Some(Termination::Cancelled)
        );
    });
}
