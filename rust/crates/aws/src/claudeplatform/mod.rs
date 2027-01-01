//! Claude Platform on AWS for one team: workspaces, uploaded files, models and
//! text messages. A local model that the operator mapped answers, never Claude.
mod files;
mod form;
mod gateway;
mod models;
mod request;
mod sniff;
#[cfg(test)]
mod tests;
mod workspaces;

pub use gateway::{Caller, capabilities, handle};
pub use request::{body_limit, matches};

use crate::bedrock_runtime;
use rusqlite::Transaction;
use serde::Serialize;
use sha2::{Digest, Sha256};
use std::{collections::BTreeMap, sync::Mutex};
use tenka_sim_core::{
    Host, id,
    policy::{Decision, Snapshot},
    schema::Database,
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

/// The SigV4 service name and the namespace of the IAM actions.
const SERVICE: &str = "aws-external-anthropic";

/// A refusal in the terms of the Claude API.
#[derive(Debug, PartialEq)]
struct Fault {
    status: u16,
    kind: &'static str,
    message: String,
    /// The optional error.details.error_code.
    code: Option<&'static str>,
    /// A repeated request would only meet this server error again.
    last: bool,
}

#[derive(Debug)]
enum Error {
    Refused(Fault),
    Inference(bedrock_runtime::Error),
    /// The state, the clock or the random source failed. The answer names none.
    State,
}

type State = Mutex<Database>;
type Result<T> = std::result::Result<T, Error>;

impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        Self::State
    }
}

fn refused(status: u16, kind: &'static str, message: impl Into<String>) -> Error {
    Error::Refused(Fault {
        status,
        kind,
        message: message.into(),
        code: None,
        last: false,
    })
}

fn coded(status: u16, kind: &'static str, code: &'static str, message: String) -> Error {
    Error::Refused(Fault {
        status,
        kind,
        message,
        code: Some(code),
        last: false,
    })
}

fn invalid(message: impl Into<String>) -> Error {
    refused(400, "invalid_request_error", message)
}

fn missing(message: impl Into<String>) -> Error {
    refused(404, "not_found_error", message)
}

fn too_large(limit: usize) -> Error {
    let message = format!("The simulator accepts at most {limit} bytes in this request.");
    refused(413, "request_too_large", message)
}

/// The identity of a request with the policy that it had at the start, and the
/// last decision, which the answer names in a header.
struct Access<'a> {
    principal: &'a str,
    policy: Snapshot,
    decision: Option<Decision>,
}

impl Access<'_> {
    /// Decides an action on a resource that has these tags. This service knows
    /// the tags of a workspace and no other condition key.
    fn check(
        &mut self,
        action: &str,
        resource: &str,
        tags: &BTreeMap<String, String>,
    ) -> Result<()> {
        let action = format!("{SERVICE}:{action}");
        let values = tags
            .iter()
            .map(|(key, value)| (format!("aws:ResourceTag/{key}"), value.clone()))
            .collect();
        let decision =
            self.policy
                .decision_known(&action, resource, &values, &["aws:ResourceTag/"]);
        self.decision = Some(decision);
        if decision == Decision::Allowed {
            return Ok(());
        }
        let (decision, principal) = (decision.as_str(), self.principal);
        let message =
            format!("IAM evaluation: {decision} for {principal} ({action} on {resource}).");
        Err(refused(403, "permission_error", message))
    }
}

/// Keeps the changes of `run` only when it returns no error. The state is
/// locked for this one transaction.
fn transact<T>(state: &State, run: impl FnOnce(&Transaction<'_>) -> Result<T>) -> Result<T> {
    let mut db = state.lock().map_err(|_| Error::State)?;
    let tx = db.transaction()?;
    let value = run(&tx)?;
    tx.commit()?;
    Ok(value)
}

fn random_text(host: &dyn Host) -> Result<String> {
    id::random_text(host).map_err(|_| Error::State)
}

fn new_id(host: &dyn Host, prefix: &str) -> Result<String> {
    Ok(format!("{prefix}_01{}", &random_text(host)?[..22]))
}

/// The same 26 letters and digits for the same name in every process.
fn fixed_text(name: &str) -> String {
    const ALPHABET: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZ234567";
    let sum = Sha256::digest(name);
    (0..26)
        .map(|index| {
            let bit = index * 5;
            let pair = u16::from_be_bytes([sum[bit / 8], sum[bit / 8 + 1]]);
            char::from(ALPHABET[usize::from(pair >> (11 - bit % 8) & 31)])
        })
        .collect()
}

fn moment(milliseconds: i64) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(milliseconds) * 1_000_000)
        .ok()
        .and_then(|at| at.format(&Rfc3339).ok())
        .ok_or(Error::State)
}

/// One JSON line as Go writes it without HTML escapes.
fn encode(value: &impl Serialize) -> Result<Vec<u8>> {
    let mut text = serde_json::to_string(value)
        .map_err(|_| Error::State)?
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029");
    text.push('\n');
    Ok(text.into_bytes())
}
