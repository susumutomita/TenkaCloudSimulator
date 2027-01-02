//! Pure operator request contracts. A deployment and key only correlate a
//! ready provider receipt. Neither creates authority or selects guest addresses.
use super::document::{field, integer, members, scalar};
use crate::probe::{scope::Service, wire};
use serde::Serialize;
use serde_json::value::RawValue;
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, BTreeSet};

#[cfg(test)]
mod tests;

pub const PATH: &str = "/_simulator/v1/battle-capabilities";
pub const MAX_BODY: usize = 8192;

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Deployment {
    pub event_id: String,
    pub team_id: String,
    pub job_id: String,
    pub unit_hash: String,
    pub deployed_at: i64,
    pub stack_id: String,
    pub instance_id: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct Lease {
    pub id: String,
    pub incarnation: String,
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct Binding {
    pub owner: Deployment,
    pub lease: Lease,
    pub endpoints: BTreeMap<String, String>,
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
pub struct Target {
    #[serde(rename = "localIP")]
    pub local_ip: String,
    #[serde(rename = "peerIP")]
    pub peer_ip: String,
    #[serde(rename = "localMAC")]
    pub local_mac: String,
    #[serde(rename = "peerMAC")]
    pub peer_mac: String,
    #[serde(rename = "peerPort")]
    pub peer_port: u16,
    pub path: String,
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct OperationBinding {
    pub owner: Deployment,
    pub lease: Lease,
    pub slot: String,
    pub backend_incarnation: String,
    pub target: Target,
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Mapping {
    pub wire_binding: wire::Binding,
    pub service: Service,
    pub binding: OperationBinding,
}
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Receipt {
    pub version: i32,
    pub handle: String,
    pub clock_domain: String,
    pub binding: Binding,
    pub slots: BTreeMap<String, Mapping>,
}

fn hex(s: &str) -> bool {
    s.len() == 64 && s.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
}
impl Deployment {
    pub fn valid(&self) -> bool {
        (1..1 << 53).contains(&self.deployed_at)
            && hex(&self.unit_hash)
            && [
                &self.event_id,
                &self.team_id,
                &self.job_id,
                &self.stack_id,
                &self.instance_id,
            ]
            .into_iter()
            .all(|s| {
                (1..=1024).contains(&s.len())
                    && s.trim() == s
                    && !s.contains(char::is_control)
                    && !s.contains(char::REPLACEMENT_CHARACTER)
            })
    }

    pub fn key(&self) -> String {
        let mut h = Sha256::new();
        for s in [
            &self.event_id,
            &self.team_id,
            &self.job_id,
            &self.unit_hash,
            &self.deployed_at.to_string(),
            &self.stack_id,
            &self.instance_id,
        ] {
            h.update(s.len().to_string());
            h.update(b":");
            h.update(s);
        }
        format!("{:x}", h.finalize())
    }

    fn merge(&mut self, raw: &RawValue) -> anyhow::Result<()> {
        for (name, v) in members(raw.get())? {
            match field(&name).as_str() {
                "eventid" => scalar(v, &mut self.event_id)?,
                "teamid" => scalar(v, &mut self.team_id)?,
                "jobid" => scalar(v, &mut self.job_id)?,
                "unithash" => scalar(v, &mut self.unit_hash)?,
                "deployedat" => integer(v, &mut self.deployed_at)?,
                "stackid" => scalar(v, &mut self.stack_id)?,
                "instanceid" => scalar(v, &mut self.instance_id)?,
                _ => anyhow::bail!("unknown deployment field"),
            }
        }
        Ok(())
    }
}

// Exact duplicate rejection runs before Go's case-insensitive struct decoder.
// The runtime file uses a different, case-insensitive duplicate policy.
fn unique(value: &RawValue, depth: u8) -> anyhow::Result<()> {
    anyhow::ensure!(depth <= 8, "depth");
    let raw = value.get();
    match raw.as_bytes()[0] {
        b'{' => {
            let mut seen = BTreeSet::new();
            for (name, v) in members(raw)? {
                anyhow::ensure!(seen.insert(name), "duplicate");
                unique(v, depth + 1)?;
            }
        }
        b'[' => {
            for item in serde_json::from_str::<Vec<&RawValue>>(raw)? {
                unique(item, depth + 1)?;
            }
        }
        b'0'..=b'9' | b'-' => anyhow::ensure!(raw.parse::<f64>()?.is_finite(), "out of range"),
        _ => {}
    }
    Ok(())
}

#[derive(Debug, PartialEq, Eq)]
pub enum Request<'a> {
    Clock {
        nonce: String,
    },
    Availability,
    Resolve {
        owner: Deployment,
        key: String,
    },
    Seal {
        owner: Deployment,
        key: String,
    },
    Command {
        handle: &'a str,
        slot: &'a str,
        action: &'a str,
        raw: &'a [u8],
    },
}

#[derive(Debug, Copy, Clone, PartialEq, Eq)]
pub struct Error(pub u16, pub &'static str);

/// The operator flag must come from the authenticated provider context.
/// Pass Go URL.Path (already percent-decoded) and RawQuery independently.
pub fn precheck(operator: bool, method: &str, path: &str, raw_query: &str) -> Result<(), Error> {
    if !operator {
        return Err(Error(403, "Operator authentication required"));
    }
    if method != "POST"
        || !raw_query.is_empty()
        || !path.strip_prefix(PATH).is_some_and(|p| p.starts_with('/'))
    {
        return Err(Error(400, "Invalid Battle request"));
    }
    Ok(())
}

pub fn decode<'a>(
    operator: bool,
    method: &str,
    path: &'a str,
    raw_query: &str,
    body: &'a [u8],
    monotonic: bool,
) -> Result<Request<'a>, Error> {
    precheck(operator, method, path, raw_query)?;
    let bad = Error(400, "Invalid Battle body");
    if body.len() > MAX_BODY {
        return Err(bad);
    }
    let bytes = tenka_sim_wire::local::local_unicode(body).ok_or(bad)?;
    let root = serde_json::from_slice::<&RawValue>(&bytes).map_err(|_| bad)?;
    unique(root, 0).map_err(|_| bad)?;
    let suffix = &path[PATH.len() + 1..];
    let (error, expected) = match suffix {
        "clock" => (Error(400, "Clock unavailable"), 2),
        "availability" => (Error(400, "Invalid availability request"), 1),
        "resolve" | "seal" => (Error(400, "Invalid Battle correlation"), 1),
        _ => {
            let mut pieces = suffix.split('/');
            return match (pieces.next(), pieces.next(), pieces.next(), pieces.next()) {
                (Some(handle), Some(slot), Some(action @ ("start" | "read")), None) => {
                    Ok(Request::Command {
                        handle,
                        slot,
                        action,
                        raw: body,
                    })
                }
                _ => Err(Error(404, "404 page not found")),
            };
        }
    };
    if suffix == "clock" && !monotonic {
        return Err(error);
    }
    let mut version = 0;
    let mut nonce = String::new();
    let mut key = String::new();
    let mut owner = Deployment::default();
    for (name, value) in members(root.get()).map_err(|_| error)? {
        match (suffix, field(&name).as_str()) {
            (_, "version") => integer(value, &mut version),
            ("clock", "nonce") => scalar(value, &mut nonce),
            ("resolve" | "seal", "key") => scalar(value, &mut key),
            ("resolve" | "seal", "owner") => owner.merge(value),
            _ => return Err(error),
        }
        .map_err(|_| error)?;
    }
    if version != expected {
        return Err(error);
    }
    match suffix {
        "clock" if !hex(&nonce) => Err(Error(400, "Invalid clock nonce")),
        "clock" => Ok(Request::Clock { nonce }),
        "availability" => Ok(Request::Availability),
        _ if !owner.valid() || owner.key() != key => Err(error),
        "resolve" => Ok(Request::Resolve { owner, key }),
        _ => Ok(Request::Seal { owner, key }),
    }
}

/// Apply after the registry has selected the exact handle and slot. Go's
/// HTTP precheck always decodes V1, including before a V2 dispatcher.
pub fn check_command(action: &str, raw: &[u8], known: bool, blocked: bool) -> Result<(), Error> {
    if !known {
        return Err(Error(409, "Unknown Battle receipt"));
    }
    if !crate::probe::command::decode(raw).is_ok_and(|cmd| cmd.command == action) {
        return Err(Error(400, "Invalid Battle command"));
    }
    if action == "start" && blocked {
        return Err(Error(409, "Battle admission sealed"));
    }
    Ok(())
}
pub mod registry;
pub mod response;
