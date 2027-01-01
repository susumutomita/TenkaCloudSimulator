//! Signal catalogs and their nodes.
use super::{
    MODEL, arn, change, corrupt, invalid, items, limit, load, member, named, page, printable,
    purge, word,
};
use rusqlite::{Connection, Transaction, params};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_aws_catalog::{
    attach::{Checked, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{self, Raw},
    references::Result,
    store::{self, Row, write},
    value::Failure,
};

const MAX_NODES: usize = 5000;
const KINDS: [&str; 4] = ["branch", "sensor", "actuator", "attribute"];

/// A member of the Node union.
struct Node<'a> {
    kind: &'a str,
    fqn: &'a str,
    body: &'a Fields,
}

/// A node that the simulator stores. Custom structs and properties are vision
/// system data, which it does not have.
fn node(value: &Raw) -> std::result::Result<Node<'_>, Failure> {
    let Raw::Object(union) = value else {
        return Err(tenka_sim_aws_catalog::authorize::internal());
    };
    let Some((kind, Raw::Object(body))) = union.iter().next() else {
        return Err(tenka_sim_aws_catalog::authorize::internal());
    };
    let fqn = text(body, "fullyQualifiedName");
    if !KINDS.contains(&kind.as_str()) {
        return Err(invalid(format!(
            "Custom structs and properties (vision system data) are not supported by the simulator: {fqn}."
        )));
    }
    if matches!(text(body, "dataType"), "STRUCT" | "STRUCT_ARRAY") {
        return Err(invalid(format!(
            "Node {fqn}: STRUCT and STRUCT_ARRAY data types (vision system data) are not supported by the simulator."
        )));
    }
    if body.contains_key("structFullyQualifiedName") {
        return Err(invalid(format!(
            "Node {fqn}: structFullyQualifiedName (vision system data) is not supported by the simulator."
        )));
    }
    Ok(Node { kind, fqn, body })
}

fn bad(reason: String, node: Option<&Raw>) -> Failure {
    let mut failure = fault("validation", "InvalidNodeException", reason.clone());
    failure.fields.insert("reason".into(), Raw::String(reason));
    if let Some(node) = node {
        failure
            .fields
            .insert("invalidNodes".into(), Raw::Array(vec![node.clone()]));
    }
    failure
}

fn check(input: &Fields, lists: &[&str]) -> Checked {
    printable(input)?;
    let mut seen = BTreeSet::new();
    for value in lists.iter().flat_map(|list| items(input, list)) {
        let fqn = node(value)?.fqn;
        if !seen.insert(fqn) {
            return Err(bad(
                format!("The node {fqn} is named more than once."),
                Some(value),
            ));
        }
    }
    for path in items(input, "nodesToRemove").iter().map(word) {
        if !seen.insert(path) {
            return Err(invalid(format!(
                "The node {path} cannot be removed and added or updated in the same request."
            )));
        }
    }
    Ok(())
}
pub(super) fn check_create(input: &mut Fields) -> Checked {
    check(input, &["nodes"])
}
pub(super) fn check_update(input: &mut Fields) -> Checked {
    check(input, &["nodesToAdd", "nodesToUpdate"])
}

pub(super) struct Stored {
    pub fqn: String,
    pub kind: String,
    pub body: Fields,
}

/// The nodes of a signal catalog in the order of their creation.
pub(super) fn of_catalog(db: &Connection, owner: &str) -> store::Result<Vec<Stored>> {
    let mut query =
        db.prepare("SELECT fqn, kind, node FROM aws_fleetwise_nodes WHERE owner=? ORDER BY rowid")?;
    let mut rows = query.query([owner])?;
    let mut nodes = Vec::new();
    while let Some(row) = rows.next()? {
        let body: String = row.get(2)?;
        nodes.push(Stored {
            fqn: row.get(0)?,
            kind: row.get(1)?,
            body: raw::json_object(body.as_bytes()).map_err(corrupt)?,
        });
    }
    Ok(nodes)
}

pub(super) fn union(node: Stored) -> Raw {
    Raw::Object(Fields::from([(node.kind, Raw::Object(node.body))]))
}

/// The nodes that a campaign can collect or send along, by name.
pub(super) fn signals(db: &Connection, catalog: &str) -> store::Result<BTreeSet<String>> {
    let nodes = of_catalog(db, catalog)?.into_iter();
    let signals = nodes.filter(|node| node.kind != "branch");
    Ok(signals.map(|node| node.fqn).collect())
}

fn counts<'a>(kinds: impl Iterator<Item = &'a str> + Clone) -> Raw {
    let count = |kind: Option<&str>| {
        let counted = kinds.clone().filter(|k| kind.is_none_or(|kind| kind == *k));
        Raw::Number(counted.count().to_string())
    };
    Raw::Object(Fields::from([
        ("totalNodes".into(), count(None)),
        ("totalBranches".into(), count(Some("branch"))),
        ("totalSensors".into(), count(Some("sensor"))),
        ("totalAttributes".into(), count(Some("attribute"))),
        ("totalActuators".into(), count(Some("actuator"))),
        ("totalStructs".into(), count(Some("struct"))),
        ("totalProperties".into(), count(Some("property"))),
    ]))
}

fn put(tx: &Transaction<'_>, owner: &str, node: &Node<'_>, replace: bool) -> Result<()> {
    let body = raw::encode(&Raw::Object(node.body.clone())).map_err(Failure::from)?;
    let body = String::from_utf8_lossy(&body);
    write::exactly_one(if replace {
        tx.execute(
            "UPDATE aws_fleetwise_nodes SET kind=?, node=? WHERE owner=? AND fqn=?",
            params![node.kind, body, owner, node.fqn],
        )
    } else {
        tx.execute(
            "INSERT INTO aws_fleetwise_nodes(owner, fqn, kind, node) VALUES(?,?,?,?)",
            params![owner, node.fqn, node.kind, body],
        )
    })?;
    Ok(())
}

/// Store the nodes of a new signal catalog. Its document keeps their counts.
pub(super) fn store(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    purge(tx)?;
    let nodes = row.document.remove("nodes").unwrap_or(Raw::Null);
    let list = match &nodes {
        Raw::Array(list) => list.as_slice(),
        _ => &[],
    };
    let mut kinds = Vec::new();
    for value in list {
        let node = node(value)?;
        put(tx, &row.id, &node, false)?;
        kinds.push(node.kind);
    }
    row.document
        .insert("nodeCounts".into(), counts(kinds.iter().copied()));
    Ok(())
}

/// Which kind of resource uses each node of a catalog: a vehicle model, or a
/// campaign that names it as a signal or an extra dimension. A refusal never
/// names the resource itself, which its caller may not be allowed to read.
/// A name with a wildcard matches no single node and is not counted.
fn used(db: &Connection, region: &str, catalog: &str) -> Result<BTreeMap<String, &'static str>> {
    let mut used = BTreeMap::new();
    let mut models = db
        .prepare(
            "SELECT m.fqn FROM aws_fleetwise_model_nodes m JOIN aws_catalog_resources r
             ON r.service='iotfleetwise' AND r.kind='modelManifest' AND r.id=m.owner
             WHERE r.region=? AND json_extract(r.document, '$.signalCatalogArn')=?",
        )
        .map_err(store::Error::from)?;
    let nodes = models
        .query_map([region, catalog], |row| row.get::<_, String>(0))
        .map_err(store::Error::from)?;
    for node in nodes {
        used.insert(node.map_err(store::Error::from)?, "a vehicle model");
    }
    for campaign in store::read::list_region(db, MODEL, region, "campaign")? {
        if text(&campaign.document, "signalCatalogArn") != catalog {
            continue;
        }
        let signals = items(&campaign.document, "signalsToCollect").iter();
        let signals = signals
            .map(|signal| member(signal, "name"))
            .filter(|name| !name.contains('*'));
        let extra = items(&campaign.document, "dataExtraDimensions").iter();
        for name in signals.chain(extra.map(word)) {
            used.entry(name.into()).or_insert("a campaign");
        }
    }
    Ok(used)
}

/// The nodes of a catalog after a request that removes, updates and adds some,
/// in this order.
struct Plan<'a> {
    existing: BTreeMap<String, String>,
    used: BTreeMap<String, &'static str>,
    name: &'a str,
}
impl Plan<'_> {
    fn remove(&mut self, fqn: &str) -> Checked {
        if !self.existing.contains_key(fqn) {
            let reason = format!("The node {fqn} is not in the signal catalog.");
            return Err(bad(reason, None));
        }
        if let Some(owner) = self.used.get(fqn) {
            return Err(bad(format!("The node {fqn} is used by {owner}."), None));
        }
        self.existing.remove(fqn);
        Ok(())
    }
    fn update(&mut self, value: &Raw, node: &Node<'_>) -> Checked {
        let (kind, fqn) = (node.kind, node.fqn);
        let Some(before) = self.existing.get(fqn) else {
            let reason = format!("The node {fqn} is not in the signal catalog.");
            return Err(bad(reason, Some(value)));
        };
        if before != kind
            && let Some(owner) = self.used.get(fqn)
        {
            let reason = format!(
                "The node {fqn} is used by {owner} and cannot change from {before} to {kind}."
            );
            return Err(bad(reason, Some(value)));
        }
        self.existing.insert(fqn.into(), kind.into());
        Ok(())
    }
    fn room(&self, more: usize) -> Checked {
        if self.existing.len() + more <= MAX_NODES {
            return Ok(());
        }
        let message = format!("A signal catalog holds at most {MAX_NODES} nodes.");
        Err(limit(message, self.name, "signalCatalog"))
    }
    fn add(&mut self, value: &Raw, node: &Node<'_>) -> Checked {
        let fqn = node.fqn;
        if self.existing.insert(fqn.into(), node.kind.into()).is_some() {
            let reason = format!("The node {fqn} is already in the signal catalog.");
            return Err(bad(reason, Some(value)));
        }
        Ok(())
    }
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "name");
    let target = ("signalCatalog", "signal-catalog", name);
    let row = change(q, target, |q, tx, row| {
        purge(tx)?;
        let nodes = of_catalog(tx, &row.id)?.into_iter();
        let mut plan = Plan {
            existing: nodes.map(|node| (node.fqn, node.kind)).collect(),
            used: used(tx, &q.call.region, &row.arn)?,
            name,
        };
        for fqn in items(q.input, "nodesToRemove").iter().map(word) {
            plan.remove(fqn)?;
            tx.execute(
                "DELETE FROM aws_fleetwise_nodes WHERE owner=? AND fqn=?",
                [&row.id, fqn],
            )
            .map_err(store::Error::from)?;
        }
        for value in items(q.input, "nodesToUpdate") {
            let node = node(value)?;
            plan.update(value, &node)?;
            put(tx, &row.id, &node, true)?;
        }
        let added = items(q.input, "nodesToAdd");
        plan.room(added.len())?;
        for value in added {
            let node = node(value)?;
            plan.add(value, &node)?;
            put(tx, &row.id, &node, false)?;
        }
        if let Some(text) = q.input.get("description") {
            row.document.insert("description".into(), text.clone());
        }
        let kinds = plan.existing.values().map(String::as_str);
        row.document.insert("nodeCounts".into(), counts(kinds));
        Ok(())
    })?;
    named(q, row, "name")
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "name");
    let target = arn(q, "signal-catalog", name);
    q.auth.authorize(&target)?;
    let row = load(q.db, &q.call.region, "signalCatalog", name)?;
    let wanted = text(q.input, "signalNodeType")
        .replace('_', "")
        .to_lowercase();
    let nodes = of_catalog(q.db, &row.id)?.into_iter();
    let nodes = nodes.filter(|node| wanted.is_empty() || wanted == node.kind);
    page(q, input, "nodes", nodes.map(union).collect())
}
