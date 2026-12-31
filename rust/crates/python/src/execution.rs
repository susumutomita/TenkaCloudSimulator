//! Shared result framing, terminal status and bounded log capture.
#[cfg(any(not(target_family = "wasm"), feature = "browser-host"))]
use crate::{
    exchange::{self, RESULT},
    wasi::{Host, Instant},
};
#[cfg(any(not(target_family = "wasm"), feature = "browser-host"))]
use anyhow::Result;
#[cfg(any(not(target_family = "wasm"), feature = "browser-host"))]
use serde_json::value::RawValue;

#[derive(Debug, PartialEq, Eq)]
pub enum Termination {
    Deadline,
    Answer,
    Cancelled,
    Protocol,
    Overflow,
    Exit(i32),
    Trap(String),
    MissingResult,
    InvalidResult,
}

#[derive(Debug, Default)]
pub struct Execution {
    pub payload: Vec<u8>,
    pub function_error: bool,
    pub logs: Vec<u8>,
    pub log_end: Vec<u8>,
    pub log_tail: Vec<u8>,
    pub stopped: Option<Termination>,
}

#[cfg(any(not(target_family = "wasm"), feature = "browser-host"))]
#[cfg_attr(
    not(target_family = "wasm"),
    expect(clippy::disallowed_methods, reason = "native interpreter deadline")
)]
pub(crate) fn capture(
    mut h: Host,
    exit: Option<i32>,
    call: Result<()>,
    interrupted: Option<Termination>,
) -> Execution {
    let pending = h.exchange.as_ref().map_or(&[][..], |c| &c.pending);
    let mut answer = Execution {
        log_tail: exchange::tail(&h.stdout, pending, &h.stderr),
        ..Execution::default()
    };
    let mut end = h.stdout.len();
    answer.stopped = if interrupted.is_some() {
        interrupted
    } else if h.stopped() {
        Some(Termination::Cancelled)
    } else if Instant::now() >= h.deadline {
        Some(if h.answer_timed_out {
            Termination::Answer
        } else {
            Termination::Deadline
        })
    } else if h
        .exchange
        .as_ref()
        .is_some_and(|c| !c.finish(&mut h.stdout))
    {
        return Execution {
            stopped: Some(Termination::Protocol),
            ..answer
        };
    } else {
        end = h.stdout.len();
        if h.overflow {
            Some(Termination::Overflow)
        } else if let Some(status) = exit.filter(|code| *code != 0) {
            Some(Termination::Exit(status))
        } else if let Err(e) = call
            && exit.is_none()
        {
            Some(Termination::Trap(e.to_string()))
        } else if let Some(i) = h.stdout.windows(RESULT.len()).rposition(|w| w == RESULT) {
            #[derive(serde::Deserialize)]
            struct Frame<'a> {
                #[serde(borrow)]
                payload: &'a RawValue,
                #[serde(default)]
                error: bool,
            }
            let Ok(frame) = serde_json::from_slice::<Frame<'_>>(&h.stdout[i + RESULT.len()..])
            else {
                return Execution {
                    stopped: Some(Termination::InvalidResult),
                    ..answer
                };
            };
            answer.payload = frame.payload.get().as_bytes().to_vec();
            answer.function_error = frame.error;
            end = i;
            None
        } else {
            Some(Termination::MissingResult)
        }
    };
    let text = [&h.stdout[..end], &h.stderr[..]].concat();
    answer.logs = text[..text.len().min(65536)].to_vec();
    answer.log_end = text[text.len().saturating_sub(65536)..].to_vec();
    answer
}
