//! Canonical attachment journal. Decoding inspection metadata grants no
//! physical authority. Only a live coordinator may provide a sealed permit.
use super::{Error, Lease, Result, State, database::canonical, hex};
use rusqlite::{OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use std::net::IpAddr;
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

macro_rules! record {
    ($name:ident { $($(#[$attr:meta])* $field:ident:$ty:ty),* $(,)? }) => {
        #[derive(Debug,Clone,PartialEq,Eq,Serialize,Deserialize)]
        #[serde(rename_all="PascalCase")]
        pub struct $name { $($(#[$attr])* pub $field:$ty,)* }
    };
}

record!(Record {
    issuance: Issuance,
    descriptor: Descriptor,
    supervisor: String,
    deadline: String,
    original_lifetime: String,
});
record!(Issuance {
    lease: Lease,
    backend_incarnation: [u8; 32],
    policy_generation: String,
});
record!(Descriptor {
    config:Config,
    binding:Binding,
    services:Option<Vec<Service>>,
    passive:Route,
    #[serde(rename="ARP")] arp:Option<Arp>,
});
record!(Config {
    #[serde(rename="NIC")] nic:Nic,
    paths:Option<Vec<String>>,
    evidence_limit:i64,
});
record!(Nic {
    #[serde(rename="LocalIP")] local_ip:String,
    #[serde(rename="PeerIP")] peer_ip:String,
    #[serde(rename="LocalMAC")] local_mac:[u8;6],
    #[serde(rename="PeerMAC")] peer_mac:[u8;6],
    service_ports:Option<Vec<u16>>,
});
record!(Binding {
    owner: [u8; 32],
    deployment: [u8; 32],
    lease: [u8; 32],
    backend_incarnation: [u8; 32],
});
record!(Service {
    name: String,
    port: u16,
    path: String
});
record!(Route {
    #[serde(rename = "LocalIP")]
    local_ip: String,
    #[serde(rename = "PeerIP")]
    peer_ip: String,
    #[serde(rename = "LocalMAC")]
    local_mac: [u8; 6],
    #[serde(rename = "PeerMAC")]
    peer_mac: [u8; 6],
    local_port: u16,
    peer_port: u16,
    any_peer_port: bool,
});
record!(Arp {
    #[serde(rename = "GuestIP")]
    guest_ip: String,
    #[serde(rename = "GatewayIP")]
    gateway_ip: String,
    #[serde(rename = "GuestMAC")]
    guest_mac: [u8; 6],
    #[serde(rename = "GatewayMAC")]
    gateway_mac: [u8; 6],
});

// netip.Addr marshals its zero value as an empty string. A failed
// constructor can leave exactly such an immutable cleanup obligation.
fn address(s: &str) -> bool {
    if s.is_empty() {
        return true;
    }
    let (host, zone) = s.split_once('%').map_or((s, None), |(h, z)| (h, Some(z)));
    host.parse::<IpAddr>().is_ok_and(|ip| {
        ip.to_string() == host && zone.is_none_or(|z| ip.is_ipv6() && !z.is_empty())
    })
}
fn timestamp(raw: &str) -> Result<OffsetDateTime> {
    let t = OffsetDateTime::parse(raw, &Rfc3339).map_err(|_| Error::invalid())?;
    if t.unix_timestamp_nanos() == -62_135_596_800_000_000_000
        || t.format(&Rfc3339).map_err(Error::cause)? != raw
    {
        return Err(Error::invalid());
    }
    Ok(t)
}

pub fn decode(raw: &str) -> Result<Record> {
    if raw.is_empty() || raw.len() > 32_768 {
        return Err(Error::invalid());
    }
    let r: Record = serde_json::from_str(raw).map_err(|_| Error::invalid())?;
    let i = &r.issuance;
    let d = &r.descriptor;
    let nic = &d.config.nic;
    if !i.lease.valid()
        || i.lease.state != State::Held
        || !hex(&r.supervisor)
        || !hex(&i.policy_generation)
        || i.backend_incarnation == [0; 32]
        || d.binding.backend_incarnation != i.backend_incarnation
        || ![
            &nic.local_ip,
            &nic.peer_ip,
            &d.passive.local_ip,
            &d.passive.peer_ip,
        ]
        .into_iter()
        .all(|s| address(s))
        || d.arp
            .as_ref()
            .is_some_and(|arp| !address(&arp.guest_ip) || !address(&arp.gateway_ip))
        || timestamp(&r.deadline)? > timestamp(&r.original_lifetime)?
        || canonical(&r)? != raw
    {
        return Err(Error::invalid());
    }
    Ok(r)
}

pub(in crate::ec2) trait Permit: Sync {
    fn raw(&self) -> &str;
    fn sealed(&self) -> bool;
}

fn table(tx: &Transaction<'_>, name: &str) -> Result<bool> {
    Ok(tx
        .prepare("SELECT 1 FROM sqlite_master WHERE type='table' AND name=?")?
        .exists([name])?)
}

pub(super) fn guard(
    tx: &Transaction<'_>,
    expected: &Lease,
    permit: Option<&dyn Permit>,
) -> Result<()> {
    if !table(tx, "aws_ec2_guest_attachments")? {
        return Ok(());
    }
    let o = &expected.owner;
    let key = params![o.account, o.region, o.instance];
    let row:Option<(String,String)>=tx.query_row("SELECT record,state FROM aws_ec2_guest_attachments WHERE account=? AND region=? AND instance=?",key,
        |r|Ok((r.get(0)?,r.get(1)?))).optional()?;
    let Some((raw, state)) = row else {
        if table(tx,"aws_ec2_vm_nic_launches")?&&tx.prepare("SELECT 1 FROM aws_ec2_vm_nic_launches WHERE account=? AND region=? AND instance=?")?.exists(key)?{
            return Err(Error::pending())
        }
        return Ok(());
    };
    let original = decode(&raw)?.issuance.lease;
    if original.owner != *o
        || original.intent.lease != expected.intent.lease
        || original.intent.fence != expected.intent.fence
    {
        return Err(Error::invalid());
    }
    if state == "locally_drained"
        || state == "seal_pending" && permit.is_some_and(|p| p.raw() == raw && p.sealed())
    {
        Ok(())
    } else {
        Err(Error::pending())
    }
}
