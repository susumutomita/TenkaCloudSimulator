//! Versioned observation projection only. The caller must independently
//! select and authorize the owner. Missing records convey no settlement.
use super::{Error, MAX_WIRE_MILLIS, OBSERVATION_TIMEOUT, Result, scope};
use crate::net::{
    routes::TcpRoute,
    sessions::{MAX_PROBE_SESSIONS, PROBE_SOURCE_PORT},
};
use serde::{Deserialize, Serialize};
use std::{
    fmt::Write,
    time::{Duration, Instant, SystemTime},
};

#[cfg(test)]
mod tests;

/// Paired observations from a trusted clock. V1 transports wall timestamps,
/// V2 transports process-domain monotonic time. Never reconstruct one from
/// the other for a different backend incarnation.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Time {
    pub epoch: SystemTime,
    pub monotonic: Instant,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields, rename_all = "camelCase")]
pub struct Binding {
    pub owner: String,
    pub deployment: String,
    pub lease: String,
    pub backend_incarnation: String,
}
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Snapshot {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub clock_domain: String,
    pub version: i32,
    pub binding: Binding,
    pub service: scope::Service,
    pub key: String,
    pub started_at_ms: i64,
    pub deadline_ms: i64,
    pub result_ready: bool,
    pub settled: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub route: Option<Route>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub result: Option<Outcome>,
}
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Route {
    #[serde(rename = "localIP")]
    pub local_ip: String,
    #[serde(rename = "peerIP")]
    pub peer_ip: String,
    #[serde(rename = "localMAC")]
    pub local_mac: String,
    #[serde(rename = "peerMAC")]
    pub peer_mac: String,
    pub local_port: u16,
    pub peer_port: u16,
    pub any_peer_port: bool,
}
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Outcome {
    #[serde(skip_serializing_if = "String::is_empty")]
    pub error: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub observation: Option<Observation>,
}
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Observation {
    pub route: Route,
    pub path: String,
    pub status: i32,
    pub started_at_ms: i64,
    pub received_at_ms: i64,
}
fn hex(bytes: &[u8], mac: bool) -> String {
    let mut out = String::with_capacity(bytes.len() * if mac { 3 } else { 2 });
    for (index, byte) in bytes.iter().enumerate() {
        if mac && index != 0 {
            out.push(':');
        }
        write!(&mut out, "{byte:02x}").expect("format into String");
    }
    out
}
impl From<scope::Binding> for Binding {
    fn from(b: scope::Binding) -> Self {
        Self {
            owner: hex(&b.owner, false),
            deployment: hex(&b.deployment, false),
            lease: hex(&b.lease, false),
            backend_incarnation: hex(&b.backend_incarnation, false),
        }
    }
}

fn route(r: TcpRoute, port: u16) -> Result<Route> {
    if !(PROBE_SOURCE_PORT..PROBE_SOURCE_PORT + MAX_PROBE_SESSIONS as u16).contains(&r.local_port)
        || r.peer_port != port
        || r.any_peer_port
        || r.local_mac == [0; 6]
        || r.peer_mac == [0; 6]
    {
        return Err(Error::Config);
    }
    Ok(Route {
        local_ip: r.local_ip.to_string(),
        peer_ip: r.peer_ip.to_string(),
        local_mac: hex(&r.local_mac, true),
        peer_mac: hex(&r.peer_mac, true),
        local_port: r.local_port,
        peer_port: r.peer_port,
        any_peer_port: false,
    })
}

pub fn snapshot(v: scope::ScopedSnapshot) -> Result<Snapshot> {
    snapshot_clock(v, 1, "", |t| {
        let d = t
            .epoch
            .duration_since(SystemTime::UNIX_EPOCH)
            .map_err(|_| Error::Config)?;
        if d < Duration::from_millis(1) || d > Duration::from_millis(MAX_WIRE_MILLIS as u64) {
            return Err(Error::Config);
        }
        Ok(d.as_millis() as i64)
    })
}
pub(super) fn snapshot_clock(
    v: scope::ScopedSnapshot,
    version: i32,
    domain: &str,
    millis: impl Fn(Time) -> Result<i64>,
) -> Result<Snapshot> {
    let op = v.operation;
    if !v.binding.valid()
        || !v.service.valid()
        || op.key == [0; 16]
        || op.port != v.service.port
        || op.path != v.service.path
        || op.settled && op.result.is_none()
    {
        return Err(Error::Config);
    }
    if version == 2 && op.deadline_epoch_only {
        return Err(Error::Config);
    }
    let started_at_ms = millis(op.started_at)?;
    let deadline_ms = millis(op.deadline)?;
    if deadline_ms - started_at_ms > OBSERVATION_TIMEOUT.as_millis() as i64
        || deadline_ms <= started_at_ms && op.route.is_some()
    {
        return Err(Error::Config);
    }
    let route = op.route.map(|r| route(r, op.port)).transpose()?;
    let result = match op.result {
        None => None,
        Some(Err(e)) => Some(Outcome {
            error: match e {
                _ if e.contains(Error::Deadline) => "deadline_exceeded",
                _ if e.contains(Error::Cancelled) => "canceled",
                _ => "probe_failed",
            }
            .into(),
            observation: None,
        }),
        Some(Ok(obs)) => {
            if Some(obs.route) != op.route
                || obs.path != op.path
                || !(100..=599).contains(&obs.status)
                || obs.started_at.monotonic < op.started_at.monotonic
                || obs.received_at.monotonic < obs.started_at.monotonic
                || if op.deadline_epoch_only {
                    obs.received_at.epoch >= op.deadline.epoch
                } else {
                    obs.received_at.monotonic >= op.deadline.monotonic
                }
            {
                return Err(Error::Config);
            }
            let started = millis(obs.started_at)?;
            let received = millis(obs.received_at)?;
            if received >= deadline_ms {
                return Err(Error::Config);
            }
            Some(Outcome {
                error: String::new(),
                observation: Some(Observation {
                    route: route.clone().ok_or(Error::Config)?,
                    path: obs.path,
                    status: obs.status,
                    started_at_ms: started,
                    received_at_ms: received,
                }),
            })
        }
    };
    Ok(Snapshot {
        clock_domain: domain.into(),
        version,
        binding: v.binding.into(),
        service: v.service,
        key: hex(&op.key, false),
        started_at_ms,
        deadline_ms,
        result_ready: result.is_some(),
        settled: op.settled,
        route,
        result,
    })
}
