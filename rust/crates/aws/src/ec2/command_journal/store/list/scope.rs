//! The cross-authority scan in Go decodes a command into zero-valued fields
//! before checking whose row it is. Omitted and unknown fields do not poison
//! another role's listing, but wrong types in known fields still do. Never
//! use this preliminary view as a command or as evidence of authorization.
use super::{Authority, INVALID};
use crate::parameters::wire::{Fields, normalize};
use anyhow::{Context as _, Result};
use serde::Deserialize;
use serde_json::value::RawValue;

#[derive(Copy, Clone)]
enum Shape {
    Command,
    AuthorityFields,
    Request,
    Parameters,
    Target,
    Lease,
    Owner,
    Acquisition,
    Intent,
    Observation,
}
fn parse<'a, T: Deserialize<'a>>(value: &'a RawValue) -> Result<T> {
    serde_json::from_str(value.get()).ok().context(INVALID)
}

fn walk(shape: Shape, value: &RawValue, authority: &mut Authority) -> Result<()> {
    use Shape::*;
    if value.get() == "null" {
        return Ok(());
    }
    let fields: Fields<'_> = parse(value)?;
    for (key, v) in fields.0 {
        if v.get() == "null" {
            continue;
        }
        // The declared field names are ASCII. Two additional Unicode scalars
        // participate in Go's simple fold for ASCII letters.
        let key = key.replace('ſ', "s").replace('K', "k").to_ascii_lowercase();
        match (shape, key.as_str()) {
            (Command, "authority") => walk(AuthorityFields, v, authority)?,
            (Command, "request") => walk(Request, v, authority)?,
            (Command, "targets") => {
                for target in parse::<Vec<&RawValue>>(v)? {
                    walk(Target, target, authority)?;
                }
            }
            (AuthorityFields, "account") => authority.account = parse(v)?,
            (AuthorityFields, "region") => authority.region = parse(v)?,
            (AuthorityFields, "principal") => authority.principal = parse(v)?,
            (AuthorityFields, "deployment") => authority.deployment = parse(v)?,
            (Request, "parameters") => walk(Parameters, v, authority)?,
            (Parameters, _) | (Request, "instanceids") => {
                parse::<Vec<Option<String>>>(v)?;
            }
            (Target, "lease") => walk(Lease, v, authority)?,
            (Target | Observation, "intent") => walk(Intent, v, authority)?,
            (Target, "observation") => walk(Observation, v, authority)?,
            (Lease, "owner") => walk(Owner, v, authority)?,
            (Lease, "intent") => walk(Acquisition, v, authority)?,
            (Command | Intent, "requestedat")
            | (Request | Intent, "timeoutseconds")
            | (Observation, "startedat" | "finishedat" | "exitcode") => {
                parse::<i64>(v)?;
            }
            (Acquisition, "operation") => {
                parse::<u64>(v)?;
            }
            (Observation, "outputtruncated" | "cleanuprequired") => {
                parse::<bool>(v)?;
            }
            (Command, "commandid")
            | (Request, "documentname" | "comment")
            | (Lease, "state")
            | (
                Owner,
                "account" | "region" | "instance" | "deployment" | "profilename" | "profileid",
            )
            | (Acquisition, "fence" | "action" | "lease")
            | (Intent, "token" | "command" | "lease" | "leasefence" | "request" | "scriptjson")
            | (Observation, "state" | "stdout" | "stderr") => {
                parse::<String>(v)?;
            }
            _ => {}
        }
    }
    Ok(())
}
pub(super) fn extract(raw: &str) -> Result<Authority> {
    let bytes = normalize(raw.as_bytes());
    let value: &RawValue = serde_json::from_slice(&bytes).ok().context(INVALID)?;
    let mut authority = Authority {
        account: String::new(),
        region: String::new(),
        principal: String::new(),
        deployment: String::new(),
    };
    walk(Shape::Command, value, &mut authority)?;
    Ok(authority)
}
