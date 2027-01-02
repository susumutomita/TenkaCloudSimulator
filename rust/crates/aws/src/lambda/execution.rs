//! Shared preparation and response handling. No borrowed transaction or
//! request extension survives the authorization phase.
use super::*;
use crate::logs::lambda::{Destination, Outcome, Run, deliver};
use base64::{Engine, engine::general_purpose::STANDARD};
use std::time::Duration;
use tenka_sim_python::{Execution, Termination};

pub(super) enum Prepared {
    Ready(Output),
    Run(Box<Call>),
}

pub(super) struct Call {
    pub function: Function,
    pub event: Vec<u8>,
    pub mode: Mode,
    pub header: Option<&'static str>,
}

#[derive(Clone, Copy)]
pub(super) enum Mode {
    Direct {
        tail: bool,
    },
    #[cfg(all(feature = "browser-stack", target_family = "wasm"))]
    Gateway,
    Url,
}

impl Prepared {
    pub(super) fn run(function: Function, event: Vec<u8>, mode: Mode) -> Self {
        Self::Run(Box::new(Call {
            function,
            event,
            mode,
            header: None,
        }))
    }
}

impl Context<'_> {
    pub(super) fn invoke(&self, r: &Input, region: &str, name: &str) -> Result<Prepared> {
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
            return Ok(Prepared::Ready(respond(204, None)));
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

        Ok(Prepared::run(
            f,
            event,
            Mode::Direct {
                tail: log == "Tail",
            },
        ))
    }
    pub(super) fn destination(&self, f: &Function) -> Result<Destination> {
        let runtime = self.runtime;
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

        Ok(dest)
    }
}

pub(super) fn context(f: &Function, dest: &Destination) -> BTreeMap<String, String> {
    [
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
    .collect()
}

pub(super) fn logs(
    state: &Mutex<Connection>,
    host: &dyn Host,
    role: &str,
    dest: &Destination,
    (started_ms, start): (i64, Duration),
    output: &Execution,
) {
    let outcome = match &output.stopped {
        Some(Termination::Deadline) => Outcome::Deadline,
        Some(Termination::Cancelled) => Outcome::CallerLeft,
        Some(_) => Outcome::Stopped,
        None if output.function_error => Outcome::FunctionError(&output.payload),
        None => Outcome::Success,
    };
    let log = Run {
        started_ms,
        ended_ms: host.unix_millis(),
        elapsed: host.elapsed().saturating_sub(start),
        logs: &output.logs,
        log_tail: &output.log_tail,
        outcome,
    };
    if !state
        .lock()
        .is_ok_and(|mut db| deliver(&mut db, host, role, dest, log).is_ok())
    {
        host.log("Lambda log delivery failed");
    }
}

impl Mode {
    pub(super) fn render(self, output: Result<Execution>, header: Option<&'static str>) -> Output {
        #[cfg(all(feature = "browser-stack", target_family = "wasm"))]
        if matches!(self, Self::Gateway) {
            return crate::apigateway::finish(output.ok());
        }
        if matches!(self, Self::Url) {
            return url::visit::render(output);
        }
        let mut output = output.unwrap_or_else(|_| Execution {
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
        if matches!(self, Self::Direct { tail: true }) {
            response = response.header("x-amz-log-result", STANDARD.encode(output.log_tail));
        }
        if let Some(decision) = header {
            response = response.header("x-simulator-iam-decision", decision);
        }
        response.body(output.payload).expect("valid Lambda headers")
    }
}
