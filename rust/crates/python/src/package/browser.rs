//! The simulator owns authority and deadlines. Only Python inputs, mounted
//! files and the bounded result cross the disposable worker boundary.
use super::{Package, module};
use crate::{Execution, Termination};
use anyhow::{Context, Result, bail, ensure};
use base64::prelude::*;
use serde::{Deserialize, Serialize};
use serde_json::{Value, value::RawValue};
use std::{collections::BTreeMap, time::Duration};

const OUTPUT: usize = 256 << 10;

pub struct Frame<'a> {
    pub handler: &'a str,
    pub event: &'a [u8],
    pub environment: &'a BTreeMap<String, String>,
    pub context: &'a BTreeMap<String, String>,
    /// None disables the SDK channel, including its bootstrap import.
    pub modules: Option<&'a BTreeMap<String, Vec<u8>>>,
    pub timeout: Duration,
    pub answer: Duration,
}

/// Serialize a validated deployment without parsing or rounding event numbers.
pub fn encode(package: &Package, input: Frame<'_>) -> Result<Vec<u8>> {
    #[derive(Serialize)]
    struct Request<'a> {
        program: BTreeMap<&'a str, Option<String>>,
        handler: &'a str,
        event: &'a RawValue,
        environment: &'a BTreeMap<String, String>,
        context: &'a BTreeMap<String, String>,
        modules: BTreeMap<&'a str, String>,
        capabilities: bool,
        timeout_ms: u128,
        answer_ms: u128,
    }
    ensure!(input.event.len() <= OUTPUT, "event too large");
    ensure!(
        (1..=60000).contains(&input.timeout.as_millis()),
        "invalid deadline"
    );
    let target = module(input.handler)?;
    let mut program = BTreeMap::new();
    for file in &package.entries {
        let content = file
            .content
            .as_ref()
            .map(|data| BASE64_STANDARD.encode(data));
        ensure!(
            program.insert(file.name.as_str(), content).is_none(),
            "duplicate file"
        );
    }
    ensure!(
        matches!(program.get(target.as_str()), Some(Some(_))),
        "missing handler"
    );
    let modules = input
        .modules
        .into_iter()
        .flatten()
        .map(|(name, data)| (name.as_str(), BASE64_STANDARD.encode(data)))
        .collect();
    let bytes = serde_json::to_vec(&Request {
        program,
        handler: input.handler,
        event: serde_json::from_slice(input.event)?,
        environment: input.environment,
        context: input.context,
        modules,
        capabilities: input.modules.is_some(),
        timeout_ms: input.timeout.as_millis(),
        answer_ms: input.answer.as_millis(),
    })?;
    ensure!(bytes.len() <= 4 << 20, "invocation too large");
    Ok(bytes)
}

fn reason(text: &str) -> Result<Termination> {
    let stop = match text {
        "Deadline" => Termination::Deadline,
        "Answer" => Termination::Answer,
        "Cancelled" => Termination::Cancelled,
        "Protocol" => Termination::Protocol,
        "Overflow" => Termination::Overflow,
        "MissingResult" => Termination::MissingResult,
        "InvalidResult" => Termination::InvalidResult,
        _ => {
            let body = text.strip_suffix(')').context("invalid termination")?;
            if let Some(code) = body.strip_prefix("Exit(") {
                Termination::Exit(code.parse()?)
            } else if let Some(message) = body.strip_prefix("Trap(") {
                Termination::Trap(serde_json::from_str(message)?)
            } else {
                bail!("invalid termination")
            }
        }
    };
    ensure!(format!("{stop:?}") == text, "noncanonical termination");
    Ok(stop)
}

/// Decode the Rust host's execution envelope. A stopped guest may have no
/// payload. A completed guest, including an exception, must return JSON.
pub fn decode(bytes: &[u8]) -> Result<Execution> {
    #[derive(Deserialize)]
    #[serde(deny_unknown_fields)]
    struct Reply<'a> {
        payload: &'a str,
        function_error: bool,
        logs: &'a str,
        log_end: &'a str,
        log_tail: &'a str,
        stopped: Value,
    }
    ensure!(bytes.len() <= 1 << 20, "execution too large");
    let reply: Reply<'_> = serde_json::from_slice(bytes)?;
    let stopped = match reply.stopped {
        Value::Null => None,
        Value::String(s) => Some(reason(&s)?),
        _ => bail!("invalid termination"),
    };
    let read = |s: &str, limit: usize| -> Result<Vec<u8>> {
        let data = BASE64_STANDARD.decode(s)?;
        ensure!(data.len() <= limit, "execution field too large");
        Ok(data)
    };
    let payload = read(reply.payload, OUTPUT)?;
    if stopped.is_none() {
        serde_json::from_slice::<serde::de::IgnoredAny>(&payload)?;
    }
    Ok(Execution {
        payload,
        function_error: reply.function_error,
        stopped,
        logs: read(reply.logs, 65536)?,
        log_end: read(reply.log_end, 65536)?,
        log_tail: read(reply.log_tail, 4096)?,
    })
}
