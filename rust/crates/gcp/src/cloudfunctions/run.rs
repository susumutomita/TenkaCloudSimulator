//! Runs of a function in the contained interpreter, which all runs share.
use super::serve::Stop;
use super::source::HANDLER;
pub use super::source::fetch;
use super::store::Record;
use crate::front::{Fault, Result, exhausted, wrong};
use crate::{jobs, rest::go_json};
use serde::{Deserialize, de::DeserializeOwned};
use serde_json::{Value, json};
use std::{
    sync::atomic::{AtomicBool, AtomicUsize, Ordering},
    time::Duration,
};
use tenka_sim_python::{Invocation, Termination, Waited};
use tenka_sim_rules::gcp::cloudfunctions::valid_entry;
use tenka_sim_wire::local::local_unicode;

/// The bytes of an event.
const MOST_EVENT: usize = 256 << 10;
/// A run ends after this time with the start of the interpreter.
const RUN: Duration = Duration::from_secs(30);
/// How long a run waits for its turn, and how many runs wait or go on.
const WAIT: Duration = Duration::from_secs(10);
const MOST_RUNS: usize = 10;
/// The server cuts a request after 30 seconds. The reply must be on its way by
/// then, also the one of a run that had to wait.
const ANSWER: Duration = Duration::from_secs(25);

static RUNS: AtomicUsize = AtomicUsize::new(0);
struct Place;
impl Place {
    fn take() -> Option<Self> {
        let place = Self;
        (RUNS.fetch_add(1, Ordering::AcqRel) < MOST_RUNS).then_some(place)
    }
}
impl Drop for Place {
    fn drop(&mut self) {
        RUNS.fetch_sub(1, Ordering::AcqRel);
    }
}

fn busy(why: &str) -> Stop {
    Stop::Said(429, why.into())
}

/// Calls guest.py with an event for r and reads what it returns. asked is when
/// a client asked, None when no one waits for the answer.
pub fn run<T: DeserializeOwned>(
    call: &jobs::Call<'_>,
    r: &Record,
    mut event: Value,
    asked: Option<Duration>,
) -> std::result::Result<T, Stop> {
    let Some(_place) = Place::take() else {
        return Err(busy(
            "The simulator runs one function at a time and too many requests wait.",
        ));
    };
    let mut names = vec![target(r)];
    if r.entry.is_empty() {
        names.push("function");
    }
    event["names"] = json!(names);
    event["kind"] = json!(r.kind);
    let event = go_json(&event).map_err(Fault::from)?.into_bytes();
    if event.len() > MOST_EVENT {
        return Err(Stop::Said(
            413,
            "The request does not fit into the interpreter of the simulator.".into(),
        ));
    }
    let python = (call.python)().ok_or_else(|| Fault::from("the interpreter did not start"))?;
    let left = asked.map(|at| (at + ANSWER).saturating_sub(call.host.elapsed()));
    if left.is_some_and(|left| left.is_zero()) {
        return Err(busy("The interpreter of the simulator is still starting."));
    }
    let limit = Duration::from_secs(r.function.service_config.timeout_seconds.unsigned_abs());
    let began = AtomicBool::new(false);
    let result = python.run(Invocation {
        code: r.code.clone(),
        handler: HANDLER.into(),
        event,
        environment: variables(r),
        timeout: RUN,
        answer: limit,
        background: true,
        wait: WAIT,
        total: left.unwrap_or_default(),
        begin: Some(Box::new(|| {
            began.store(true, Ordering::Release);
            Ok(())
        })),
        ..Invocation::default()
    });
    let result = match result {
        Ok(result) => result,
        Err(error) if began.load(Ordering::Acquire) => return Err(ended(&error.to_string())),
        Err(error) if error.is::<Waited>() => {
            return Err(busy(
                "The interpreter of the simulator was busy with other runs.",
            ));
        }
        Err(error) => return Err(Fault::from(error.to_string()).into()),
    };
    let late = |within: String| Err(Stop::Said(504, within));
    match result.stopped {
        None => {}
        Some(Termination::Deadline) if left.is_some() => {
            return late(format!(
                "The function did not answer within {}s, the limit of the simulator for a request with its wait for the interpreter.",
                ANSWER.as_secs()
            ));
        }
        Some(Termination::Deadline | Termination::Answer) => {
            return late(format!(
                "The function did not answer within {}s.",
                limit.as_secs()
            ));
        }
        Some(stopped) => return Err(ended(&why(&stopped))),
    }
    let payload = local_unicode(&result.payload).unwrap_or_default();
    if result.function_error {
        #[derive(Default, Deserialize)]
        #[serde(default, rename_all = "camelCase")]
        struct Failed {
            error_type: String,
            error_message: String,
        }
        // What is not there stays empty.
        let failed: Failed = serde_json::from_slice(&payload).unwrap_or_default();
        let text = format!("{}: {}", failed.error_type, failed.error_message);
        return Err(Stop::Said(500, cut(&text)));
    }
    serde_json::from_slice(&payload).map_err(|_| {
        Stop::Said(
            500,
            "The function returned something that is not a response.".into(),
        )
    })
}

fn ended(why: &str) -> Stop {
    Stop::Said(
        500,
        cut(&format!("The function ended without an answer: {why}")),
    )
}

fn why(stopped: &Termination) -> String {
    let exited = |how: &str| format!("Python sandbox exited before returning: {how}");
    match stopped {
        Termination::Exit(code) => exited(&format!(
            "module closed with exit_code({})",
            code.cast_unsigned()
        )),
        Termination::Trap(how) => exited(how),
        Termination::Overflow => "Function output exceeded 256 KiB".into(),
        Termination::MissingResult => "Python sandbox returned no result".into(),
        Termination::InvalidResult => "Python sandbox returned an invalid result".into(),
        Termination::Protocol => "Local capability exchange exceeded its protocol limits".into(),
        Termination::Deadline | Termination::Answer => "context deadline exceeded".into(),
        Termination::Cancelled => "context canceled".into(),
    }
}

/// The first bytes of a text, up to a limit that may be inside a character.
fn cut(text: &str) -> String {
    let (head, _) = text.as_bytes().split_at(text.len().min(2000));
    match head.utf8_chunks().next() {
        Some(first) if first.valid().len() < head.len() => format!("{}?", first.valid()),
        _ => text[..head.len()].into(),
    }
}

/// The name in main.py that is called first.
fn target(r: &Record) -> &str {
    let given = &r.function.build_config.entry_point;
    [&r.entry, given, &r.id]
        .into_iter()
        .find(|name| !name.is_empty())
        .map_or("", |name| name)
}

/// The environment of the function.
fn variables(r: &Record) -> std::collections::BTreeMap<String, String> {
    let service = &r.function.service_config;
    let signature = if r.kind == "cloudevent" {
        "event"
    } else {
        "http"
    };
    let mut all: std::collections::BTreeMap<String, String> = [
        ("FUNCTION_TARGET", target(r)),
        ("FUNCTION_SIGNATURE_TYPE", signature),
        ("K_SERVICE", &r.id),
        ("K_CONFIGURATION", &r.id),
        ("K_REVISION", &service.revision),
        ("PORT", "8080"),
    ]
    .map(|(name, value)| (name.to_owned(), value.to_owned()))
    .into();
    all.extend(service.environment_variables.clone());
    all
}

/// Lets the interpreter load the function, and notes what it found.
pub fn check(call: &jobs::Call<'_>, r: &mut Record) -> Result<()> {
    #[derive(Default, Deserialize)]
    #[serde(default)]
    struct Found {
        kind: String,
        name: String,
    }
    let asked = Some(call.host.elapsed());
    let found: Found = run(call, r, json!({"check": true}), asked).map_err(|stop| match stop {
        Stop::Said(429, why) => exhausted(format!("The function could not be loaded: {why}")),
        Stop::Said(_, why) => wrong(format!("The function could not be loaded: {why}")),
        Stop::Fault(fault) => fault,
    })?;
    if !matches!(found.kind.as_str(), "http" | "cloudevent") || !valid_entry(&found.name) {
        return Err(wrong("The function could not be loaded."));
    }
    (r.kind, r.entry) = (found.kind, found.name);
    Ok(())
}
