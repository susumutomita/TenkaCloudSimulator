use super::*;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use std::{
    collections::{BTreeMap, BTreeSet},
    fmt::Write,
};

#[derive(Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Authority {
    pub account: String,
    pub region: String,
    pub principal: String,
    pub deployment: String,
}
impl Authority {
    pub fn valid(&self) -> bool {
        self.account == lease::ACCOUNT
            && lease::name(&self.region)
            && lease::name(&self.principal)
            && lease::name(&self.deployment)
    }
}
#[derive(Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Request {
    pub document_name: String,
    pub instance_ids: Vec<String>,
    pub parameters: BTreeMap<String, Vec<String>>,
    pub comment: String,
    pub timeout_seconds: i64,
}
impl Request {
    pub fn valid(&self) -> bool {
        let Some(items) = self.parameters.get("commands") else {
            return false;
        };
        self.document_name == "AWS-RunShellScript"
            && (30..=3600).contains(&self.timeout_seconds)
            && self.comment.len() <= 100
            && !self.comment.contains('\0')
            && (1..=8).contains(&self.instance_ids.len())
            && self.parameters.len() == 1
            && (1..=32).contains(&items.len())
            && items.iter().all(|v| !v.contains('\0'))
            && (1..=8192).contains(&items.iter().map(String::len).sum::<usize>())
            && self.instance_ids.iter().all(|s| lease::name(s))
            && self.instance_ids.windows(2).all(|v| v[0] < v[1])
    }
}
#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Target {
    pub lease: Lease,
    pub intent: Intent,
    pub observation: Observed,
}
#[derive(Clone, Serialize, Deserialize)]
#[serde(rename_all = "PascalCase")]
pub struct Command {
    pub command_id: String,
    pub authority: Authority,
    pub request: Request,
    pub requested_at: i64,
    pub targets: Vec<Target>,
}

pub(super) fn valid_id(id: &str) -> bool {
    id.len() == 36
        && id.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            14 => b == b'4',
            19 => matches!(b, b'8' | b'9' | b'a' | b'b'),
            _ => matches!(b,b'0'..=b'9'|b'a'..=b'f'),
        })
}
impl Command {
    pub fn decode(raw: &str) -> Result<Self> {
        ensure!(raw.len() <= MAX_BYTES, INVALID);
        let c: Self = serde_json::from_str(raw).ok().context(INVALID)?;
        ensure!(c.valid() && lease::canonical(&c)? == raw, INVALID);
        Ok(c)
    }
    pub fn digest(&self) -> Result<String> {
        #[derive(Serialize)]
        #[serde(rename_all = "PascalCase")]
        struct Identity<'a> {
            #[serde(rename = "ID")]
            id: &'a str,
            authority: &'a Authority,
            request: &'a Request,
            at: i64,
            leases: Vec<&'a Lease>,
            tokens: Vec<&'a str>,
        }
        let raw = lease::canonical(&Identity {
            id: &self.command_id,
            authority: &self.authority,
            request: &self.request,
            at: self.requested_at,
            leases: self.targets.iter().map(|t| &t.lease).collect(),
            tokens: self
                .targets
                .iter()
                .map(|t| t.intent.token.as_str())
                .collect(),
        })?;
        let mut result = String::with_capacity(64);
        for b in Sha256::digest(raw) {
            write!(result, "{b:02x}")?;
        }
        Ok(result)
    }
    pub fn valid(&self) -> bool {
        if !valid_id(&self.command_id)
            || !self.authority.valid()
            || !self.request.valid()
            || self.requested_at <= 0
            || self.targets.len() != self.request.instance_ids.len()
        {
            return false;
        }
        let Ok(hash) = self.digest() else {
            return false;
        };
        let Ok(scripts) = lease::canonical(&self.request.parameters["commands"]) else {
            return false;
        };
        let mut seen = BTreeSet::new();
        self.targets
            .iter()
            .zip(&self.request.instance_ids)
            .all(|(target, id)| {
                let l = &target.lease;
                let i = &target.intent;
                l.valid()
                    && l.state == lease::State::Held
                    && l.owner.account == self.authority.account
                    && l.owner.region == self.authority.region
                    && l.owner.deployment == self.authority.deployment
                    && l.owner.instance == *id
                    && lease::hex(&i.token)
                    && seen.insert(&i.token)
                    && i.command == self.command_id
                    && i.lease == l.intent.lease
                    && i.lease_fence == l.intent.fence
                    && i.request == hash
                    && i.script_json == scripts
                    && i.timeout_seconds == self.request.timeout_seconds
                    && i.requested_at == self.requested_at
                    && target.observation.valid_for(i)
            })
    }
}
