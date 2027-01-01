//! What the official definitions cannot say about single types. The reviewed
//! definitions name a hook wherever one was needed; a hook without a
//! counterpart here refuses the operation, so nothing passes unchecked.
use super::{
    Answer, Failure, Result,
    call::Call,
    deployments, fail,
    related::Derive,
    store::{documents, find, referrers, rows},
    value::text,
};
use rusqlite::{Transaction, params};
use serde_json::Value;
use std::{
    collections::{BTreeMap, BTreeSet, HashMap},
    net::IpAddr,
};
use tenka_sim_core::Host;
use tenka_sim_rules::policy::lower;

mod balancer;
mod bastion;
mod core;
mod dns;
mod firewall;
mod gateway;
mod network;
mod platform;
mod private_link;
mod storage;
mod vpn;

/// One checked write before it is stored. A hook may refuse it or fill in the
/// members that the server owns.
pub(super) struct Change<'a> {
    /// The members that the caller sent, null for a part of another write.
    pub request: &'a Value,
    /// The document that is about to be stored.
    pub document: &'a mut Value,
    /// The stored document, null for a new resource.
    pub previous: &'a Value,
    /// The document of the parent resource, null in a resource group.
    pub parent: &'a Value,
    /// The other resources of the same type and parent.
    pub siblings: Vec<Value>,
    /// The children by their type paths.
    pub children: BTreeMap<&'a str, Vec<Value>>,
    pub name: &'a str,
    pub key: &'a str,
    pub tx: &'a Transaction<'a>,
    pub taken: Option<Taken>,
    pub host: &'a dyn Host,
}

/// Who has each static private address of a subnet, and the virtual networks
/// whose addresses are already in the map.
#[derive(Default)]
pub(super) struct Taken {
    networks: BTreeSet<String>,
    addresses: HashMap<(String, IpAddr), String>,
}

impl Change<'_> {
    pub fn creating(&self) -> bool {
        self.previous.is_null()
    }

    /// The text at a dotted path of the document.
    pub fn text(&self, path: &str) -> &str {
        text(self.document, path)
    }

    /// The resource with an ID, null if there is none.
    pub fn resource(&self, id: &str) -> Result<Value> {
        Ok(find(self.tx, &lower(id))?.map_or(Value::Null, |row| row.document))
    }

    /// The other resources of a type that refer to an ID.
    pub fn referrers(&self, id: &str, kind: &str) -> Result<Vec<Value>> {
        referrers(self.tx, &lower(id), &lower(kind), self.key)
    }

    /// The other resources of a type that refer to a child of a key.
    pub fn users(&self, key: &str, kind: &str) -> Result<Vec<Value>> {
        // The character after the slash is the zero.
        rows(
            self.tx,
            "type=? AND key<>? AND key IN
             (SELECT source FROM azure_arm_references WHERE target>? AND target<?) ORDER BY seq",
            params![lower(kind), self.key, format!("{key}/"), format!("{key}0")],
        )
        .map(documents)
    }

    /// Whether another resource keeps this one from being deleted.
    pub fn used(&self) -> Result<bool> {
        Ok(self.tx.query_row(
            "SELECT EXISTS(SELECT 1 FROM azure_arm_references
             WHERE target=?1 AND source<>?1 AND in_use<>'')",
            [self.key],
            |row| row.get(0),
        )?)
    }

    /// Return the refusal if another resource needs this one.
    pub fn unused(&self, refusal: Failure) -> Result<()> {
        if self.used()? { Err(refusal) } else { Ok(()) }
    }
}

/// The refusal of something that the Go review serves and this does not.
pub(super) fn unported(what: &str) -> Failure {
    fail(
        501,
        "NotImplemented",
        format!("{what} is not implemented by the simulator."),
    )
}

/// The rules of one type, in the order of the definitions.
type Check = fn(&mut Change<'_>) -> Result<()>;

fn rule(kind: &str) -> Option<Check> {
    let (namespace, name) = kind.split_once('/')?;
    match namespace {
        "Microsoft.KeyVault" => core::rule(name),
        "Microsoft.Storage" => storage::rule(name),
        "Microsoft.Network" => [
            network::rule,
            balancer::rule,
            gateway::rule,
            firewall::rule,
            private_link::rule,
            bastion::rule,
            vpn::rule,
            dns::rule,
        ]
        .iter()
        .find_map(|rule| rule(name)),
        _ => platform::rule(kind),
    }
}

pub(super) fn check(kind: &str, change: &mut Change<'_>) -> Result<()> {
    rule(kind).ok_or_else(|| unported(kind))?(change)
}

/// What a name pattern cannot say about the name of a new resource.
pub(super) fn name(kind: &str, name: &str) -> Result<()> {
    match kind {
        "Microsoft.KeyVault/vaults" => core::vault_name(name),
        "Microsoft.EventHub/namespaces" | "Microsoft.ServiceBus/namespaces" => {
            platform::namespace_name(name)
        }
        _ => Err(unported(kind)),
    }
}

/// How a member that is not stored follows from other state.
pub(super) fn derived(kind: &str, member: &str) -> Option<Derive> {
    let member = member.strip_prefix("properties.")?;
    [
        network::derived,
        balancer::derived,
        gateway::derived,
        firewall::derived,
        private_link::derived,
        dns::derived,
    ]
    .iter()
    .find_map(|derived| derived(kind, member))
}

/// What exists elsewhere because of a new resource.
pub(super) fn created(call: &Call<'_>, tx: &Transaction<'_>, document: &Value) -> Result<()> {
    match call.target().spec.name.as_str() {
        "privateEndpoints" => private_link::created(call, tx, document),
        name => Err(unported(name)),
    }
}

/// Serve an operation that is not the life cycle of a stored resource.
pub(super) fn handle(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    deployments::serve(call, tx)
        .unwrap_or_else(|| Err(unported(&format!("Operation {}", call.bound.id))))
}

/// Serve an operation on resources that a data plane keeps.
pub(super) fn data_plane(call: &Call<'_>, tx: &Transaction<'_>) -> Result<Answer> {
    storage::serve(call, tx)
}

/// Create the data of a new resource with a data plane.
pub(super) fn data_created(call: &Call<'_>, tx: &Transaction<'_>) -> Result<()> {
    storage::created(call, tx)
}

/// Delete the data of every resource at or below a deleted key.
pub(super) fn data_released(
    _: &Call<'_>,
    tx: &Transaction<'_>,
    key: &str,
    below: &str,
) -> Result<()> {
    storage::released(tx, key, below)
}

/// Add the addresses of the data plane to a document that is returned.
pub(super) fn endpoints(call: &Call<'_>, document: &mut Value) {
    storage::endpoints(call, document);
}

/// The number of types, of names and of members that need a hook and have
/// none.
#[cfg(test)]
pub(super) fn missing() -> Vec<String> {
    let mut out = Vec::new();
    for t in super::spec::types() {
        if t.spec.hooked("Check") && rule(&t.full).is_none() {
            out.push(t.full.clone());
        }
        for member in &t.spec.derived {
            if derived(&t.spec.name, member).is_none() {
                out.push(format!("{} {member}", t.full));
            }
        }
    }
    out
}
