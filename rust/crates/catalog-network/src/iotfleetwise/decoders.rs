//! Decoder manifests: the network interfaces of a vehicle and how the signals
//! of its model are read from them. Only CAN and OBD II, as the others carry
//! vision system data or are gated features.
use super::{
    arn, authorize_named, by_arn, change, conflict, corrupt, generic, invalid, items, limit, load,
    member, models, named, nodes, page, printable, purge, word,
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
    store::{self, Row},
    value::Failure,
};

const MAX_PER_MODEL: i64 = 100;

/// A type of decoder, the member that it needs and the interface it reads.
struct Pair {
    decoder: &'static str,
    member: &'static str,
    missing: &'static str,
    interface: &'static str,
    interface_member: &'static str,
    interface_missing: &'static str,
}
const PAIRS: [Pair; 2] = [
    Pair {
        decoder: "CAN_SIGNAL",
        member: "canSignal",
        missing: "CAN_SIGNAL_INFO_IS_NULL",
        interface: "CAN_INTERFACE",
        interface_member: "canInterface",
        interface_missing: "CAN_NETWORK_INTERFACE_INFO_IS_NULL",
    },
    Pair {
        decoder: "OBD_SIGNAL",
        member: "obdSignal",
        missing: "OBD_SIGNAL_INFO_IS_NULL",
        interface: "OBD_INTERFACE",
        interface_member: "obdInterface",
        interface_missing: "OBD_NETWORK_INTERFACE_INFO_IS_NULL",
    },
];

fn refused(message: String, list: &str, entries: Vec<Raw>) -> Failure {
    Failure {
        fields: Fields::from([(list.into(), Raw::Array(entries))]),
        ..fault("validation", "DecoderManifestValidationException", message)
    }
}
fn entry(key: &str, id: &str, reason: &str) -> Raw {
    Raw::Object(Fields::from([
        (key.into(), Raw::String(id.into())),
        ("reason".into(), Raw::String(reason.into())),
    ]))
}
fn bad_signal(message: String, fqn: &str, reason: &str) -> Failure {
    refused(message, "invalidSignals", vec![entry("name", fqn, reason)])
}
fn bad_interface(message: String, id: &str, reason: &str) -> Failure {
    let entry = entry("interfaceId", id, reason);
    refused(message, "invalidNetworkInterfaces", vec![entry])
}

fn object(value: &Raw) -> std::result::Result<&Fields, Failure> {
    match value {
        Raw::Object(fields) => Ok(fields),
        _ => Err(tenka_sim_aws_catalog::authorize::internal()),
    }
}

fn check_interface(interface: &Fields) -> Checked {
    let (id, kind) = (text(interface, "interfaceId"), text(interface, "type"));
    let Some(pair) = PAIRS.iter().find(|pair| pair.interface == kind) else {
        return Err(invalid(format!(
            "Network interface {id}: type {kind} is not supported by the simulator; use CAN_INTERFACE or OBD_INTERFACE."
        )));
    };
    let member = pair.interface_member;
    if !interface.contains_key(member) {
        let message = format!("The network interface {id} of type {kind} must set {member}.");
        return Err(bad_interface(message, id, pair.interface_missing));
    }
    if interface.len() != 3 {
        return Err(invalid(format!(
            "Network interface {id} of type {kind} must set only interfaceId, type and {member}."
        )));
    }
    Ok(())
}

fn check_decoder(decoder: &Fields) -> Checked {
    let (fqn, kind) = (text(decoder, "fullyQualifiedName"), text(decoder, "type"));
    let Some(pair) = PAIRS.iter().find(|pair| pair.decoder == kind) else {
        return Err(invalid(format!(
            "Signal decoder {fqn}: type {kind} is not supported by the simulator; use CAN_SIGNAL or OBD_SIGNAL."
        )));
    };
    let member = pair.member;
    if !decoder.contains_key(member) {
        let message = format!("The signal decoder {fqn} of type {kind} must set {member}.");
        return Err(bad_signal(message, fqn, pair.missing));
    }
    if decoder.len() != 4 {
        return Err(invalid(format!(
            "Signal decoder {fqn} of type {kind} must set only fullyQualifiedName, type, interfaceId and {member}."
        )));
    }
    Ok(())
}

pub(super) fn check(input: &mut Fields) -> Checked {
    printable(input)?;
    if input.contains_key("defaultForUnmappedSignals") {
        return Err(invalid(
            "defaultForUnmappedSignals is a gated feature that the simulator does not support.",
        ));
    }
    models::writable_status(input)?;
    let mut interfaces = BTreeSet::new();
    for list in [
        "networkInterfaces",
        "networkInterfacesToAdd",
        "networkInterfacesToUpdate",
    ] {
        for value in items(input, list) {
            let interface = object(value)?;
            let id = text(interface, "interfaceId");
            if !interfaces.insert(id) {
                let message = format!("The network interface {id} is named more than once.");
                return Err(bad_interface(message, id, "DUPLICATE_NETWORK_INTERFACE"));
            }
            check_interface(interface)?;
        }
    }
    let mut signals = BTreeSet::new();
    for list in [
        "signalDecoders",
        "signalDecodersToAdd",
        "signalDecodersToUpdate",
    ] {
        for value in items(input, list) {
            let decoder = object(value)?;
            let fqn = text(decoder, "fullyQualifiedName");
            if !signals.insert(fqn) {
                let message = format!("The signal decoder {fqn} is named more than once.");
                return Err(bad_signal(message, fqn, "DUPLICATE_SIGNAL"));
            }
            check_decoder(decoder)?;
        }
    }
    for (list, what, named) in [
        ("signalDecodersToRemove", "signal decoder", &signals),
        (
            "networkInterfacesToRemove",
            "network interface",
            &interfaces,
        ),
    ] {
        for id in items(input, list).iter().map(word) {
            if named.contains(id) {
                return Err(invalid(format!(
                    "The {what} {id} cannot be removed and added or updated in the same request."
                )));
            }
        }
    }
    Ok(())
}

/// Objects by one of their members, in stored order.
#[derive(Default)]
struct Ordered {
    keys: Vec<String>,
    values: BTreeMap<String, Fields>,
}
impl Ordered {
    fn put(&mut self, key: &str, value: Fields) {
        if self.values.insert(key.into(), value).is_none() {
            self.keys.push(key.into());
        }
    }
    fn remove(&mut self, key: &str) -> bool {
        self.keys.retain(|k| k != key);
        self.values.remove(key).is_some()
    }
    fn iter(&self) -> impl Iterator<Item = (&String, &Fields)> {
        let keys = self.keys.iter();
        keys.filter_map(|key| Some((key, self.values.get(key)?)))
    }
    fn into_items(mut self) -> Vec<Raw> {
        let keys = std::mem::take(&mut self.keys).into_iter();
        keys.filter_map(|key| self.values.remove(&key))
            .map(Raw::Object)
            .collect()
    }
}

/// The network interfaces and the signal decoders of a manifest.
#[derive(Default)]
struct Manifest {
    interfaces: Ordered,
    decoders: Ordered,
}

fn read(db: &Connection, query: &str, owner: &str, key: &str) -> store::Result<Ordered> {
    let mut query = db.prepare(query)?;
    let mut rows = query.query([owner])?;
    let mut found = Ordered::default();
    while let Some(row) = rows.next()? {
        let body: String = row.get(0)?;
        let value = raw::json_object(body.as_bytes()).map_err(corrupt)?;
        found.put(text(&value, key).to_owned().as_str(), value);
    }
    Ok(found)
}

impl Manifest {
    fn load(db: &Connection, owner: &str) -> store::Result<Self> {
        Ok(Self {
            interfaces: read(
                db,
                "SELECT interface FROM aws_fleetwise_interfaces WHERE owner=? ORDER BY rowid",
                owner,
                "interfaceId",
            )?,
            decoders: read(
                db,
                "SELECT decoder FROM aws_fleetwise_decoders WHERE owner=? ORDER BY rowid",
                owner,
                "fullyQualifiedName",
            )?,
        })
    }

    fn save(&self, tx: &Transaction<'_>, owner: &str) -> Result<()> {
        let encoded = |value: &Fields| {
            let data = raw::encode(&Raw::Object(value.clone()))?;
            Ok::<_, raw::Fault>(String::from_utf8_lossy(&data).into_owned())
        };
        let mut queries = Vec::new();
        for (id, interface) in self.interfaces.iter() {
            let text = encoded(interface).map_err(Failure::from)?;
            queries.push((id, text, None));
        }
        for (fqn, decoder) in self.decoders.iter() {
            let body = encoded(decoder).map_err(Failure::from)?;
            queries.push((fqn, body, Some(text(decoder, "interfaceId"))));
        }
        for table in ["interfaces", "decoders"] {
            let query = format!("DELETE FROM aws_fleetwise_{table} WHERE owner=?");
            tx.execute(&query, [owner]).map_err(store::Error::from)?;
        }
        for (key, body, interface) in queries {
            match interface {
                None => tx.execute(
                    "INSERT INTO aws_fleetwise_interfaces(owner, interface_id, interface) VALUES(?,?,?)",
                    params![owner, key, body],
                ),
                Some(id) => tx.execute(
                    "INSERT INTO aws_fleetwise_decoders(owner, fqn, interface_id, decoder) VALUES(?,?,?,?)",
                    params![owner, key, id, body],
                ),
            }
            .map_err(store::Error::from)?;
        }
        Ok(())
    }

    /// Apply the lists of a request. Every decoder that it sets names a node
    /// of the vehicle model, and in the end every decoder has an interface of
    /// its type.
    fn apply(&mut self, input: &Fields, suffix: &str, model: &[String]) -> Checked {
        for value in items(input, &format!("networkInterfaces{suffix}")) {
            let id = member(value, "interfaceId");
            if self.interfaces.values.contains_key(id) {
                let message =
                    format!("The network interface {id} is already in the decoder manifest.");
                let reason = "NETWORK_INTERFACE_TO_ADD_ALREADY_EXISTS";
                return Err(bad_interface(message, id, reason));
            }
            self.interfaces.put(id, object(value)?.clone());
        }
        let no_interface = |id: &str| {
            invalid(format!(
                "The network interface {id} is not in the decoder manifest."
            ))
        };
        for value in items(input, "networkInterfacesToUpdate") {
            let id = member(value, "interfaceId");
            if !self.interfaces.values.contains_key(id) {
                return Err(no_interface(id));
            }
            self.interfaces.put(id, object(value)?.clone());
        }
        let no_decoder = |fqn: &str| {
            invalid(format!(
                "The signal decoder {fqn} is not in the decoder manifest."
            ))
        };
        for fqn in items(input, "signalDecodersToRemove").iter().map(word) {
            if !self.decoders.remove(fqn) {
                return Err(no_decoder(fqn));
            }
        }
        for value in items(input, &format!("signalDecoders{suffix}")) {
            let fqn = member(value, "fullyQualifiedName");
            if self.decoders.values.contains_key(fqn) {
                let message =
                    format!("The signal decoder {fqn} is already in the decoder manifest.");
                return Err(bad_signal(message, fqn, "SIGNAL_TO_ADD_ALREADY_EXISTS"));
            }
            self.decode(fqn, object(value)?, model)?;
        }
        for value in items(input, "signalDecodersToUpdate") {
            let fqn = member(value, "fullyQualifiedName");
            if !self.decoders.values.contains_key(fqn) {
                return Err(no_decoder(fqn));
            }
            self.decode(fqn, object(value)?, model)?;
        }
        let removed = items(input, "networkInterfacesToRemove");
        for id in removed.iter().map(word) {
            if !self.interfaces.remove(id) {
                return Err(no_interface(id));
            }
        }
        self.connected(removed)
    }

    fn decode(&mut self, fqn: &str, decoder: &Fields, model: &[String]) -> Checked {
        self.decoders.put(fqn, decoder.clone());
        if model.iter().any(|node| node == fqn) {
            return Ok(());
        }
        let message = format!("The signal {fqn} is not in the vehicle model.");
        Err(bad_signal(message, fqn, "SIGNAL_NOT_IN_MODEL"))
    }

    fn connected(&self, removed: &[Raw]) -> Checked {
        for (fqn, decoder) in self.decoders.iter() {
            let (id, kind) = (text(decoder, "interfaceId"), text(decoder, "type"));
            let Some(interface) = self.interfaces.values.get(id) else {
                if removed.iter().any(|value| word(value) == id) {
                    return Err(bad_interface(
                        format!(
                            "The network interface {id} is still used by the signal decoder {fqn}."
                        ),
                        id,
                        "NETWORK_INTERFACE_TO_REMOVE_ASSOCIATED_WITH_SIGNALS",
                    ));
                }
                return Err(bad_signal(
                    format!(
                        "The signal decoder {fqn} names the network interface {id}, which the decoder manifest does not have."
                    ),
                    fqn,
                    "SIGNAL_NOT_ASSOCIATED_WITH_NETWORK_INTERFACE",
                ));
            };
            let found = text(interface, "type");
            let pair = PAIRS.iter().find(|pair| pair.decoder == kind);
            if pair.map_or("", |pair| pair.interface) != found {
                return Err(bad_signal(
                    format!(
                        "The signal decoder {fqn} of type {kind} cannot use the {found} network interface {id}."
                    ),
                    fqn,
                    "NETWORK_INTERFACE_TYPE_INCOMPATIBLE_WITH_SIGNAL_DECODER_TYPE",
                ));
            }
        }
        Ok(())
    }
}

/// The signals that a decoder manifest decodes.
pub(super) fn decoded(db: &Connection, owner: &str) -> store::Result<BTreeSet<String>> {
    let manifest = Manifest::load(db, owner)?;
    Ok(manifest.decoders.keys.into_iter().collect())
}

/// The sensors and actuators of a vehicle model that a manifest does not
/// decode. Each of them needs a decoder before the manifest is active.
pub(super) fn gaps(db: &Connection, region: &str, owner: &str, model: &str) -> Result<Vec<String>> {
    let model = by_arn(db, region, "modelManifest", model)?;
    let catalog = text(&model.document, "signalCatalogArn");
    let catalog = by_arn(db, region, "signalCatalog", catalog)?;
    let nodes = nodes::of_catalog(db, &catalog.id)?.into_iter();
    let moving = nodes
        .filter(|node| matches!(node.kind.as_str(), "sensor" | "actuator"))
        .map(|node| node.fqn)
        .collect::<BTreeSet<_>>();
    let paths = models::nodes_of(db, &model.id)?.into_iter();
    let decoded = decoded(db, owner)?;
    Ok(paths
        .filter(|fqn| moving.contains(fqn) && !decoded.contains(fqn))
        .collect())
}

fn apply(
    tx: &Transaction<'_>,
    region: &str,
    input: &Fields,
    (owner, model): (&str, &str),
    suffix: &str,
) -> Result<()> {
    let model = by_arn(tx, region, "modelManifest", model)?;
    let nodes = models::nodes_of(tx, &model.id)?;
    let mut manifest = Manifest::load(tx, owner)?;
    manifest.apply(input, suffix, &nodes)?;
    manifest.save(tx, owner)
}

/// Store the lists of a new decoder manifest.
pub(super) fn store(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    purge(tx)?;
    let model = text(&row.document, "modelManifestArn").to_owned();
    let count = tx
        .query_row(
            "SELECT count(*) FROM aws_catalog_resources WHERE service='iotfleetwise' AND region=?
             AND kind='decoderManifest' AND json_extract(document, '$.modelManifestArn')=?",
            [&row.region, &model],
            |row| row.get::<_, i64>(0),
        )
        .map_err(store::Error::from)?;
    if count >= MAX_PER_MODEL {
        let message = format!("A vehicle model has at most {MAX_PER_MODEL} decoder manifests.");
        return Err(limit(message, &model, "modelManifest").into());
    }
    let mut lists = Fields::new();
    for list in ["signalDecoders", "networkInterfaces"] {
        if let Some(value) = row.document.remove(list) {
            lists.insert(list.into(), value);
        }
    }
    apply(tx, &row.region, &lists, (&row.id, &model), "")
}

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    authorize_named(q, &["modelManifestArn"])?;
    generic(q, input, out)
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "name");
    let target = ("decoderManifest", "decoder-manifest", name);
    let row = change(q, target, |q, tx, row| {
        let region = &q.call.region;
        if let Some(vehicle) = models::vehicle_of(tx, region, "decoderManifestArn", &row.arn)? {
            let message = format!(
                "The decoder manifest is used by the vehicle {vehicle} and cannot be updated."
            );
            return Err(conflict(message, name, "decoderManifest").into());
        }
        if text(&row.document, "status") == "ACTIVE" {
            let message = format!("The decoder manifest {name} is ACTIVE and cannot be edited.");
            return Err(invalid(message).into());
        }
        let model = text(&row.document, "modelManifestArn").to_owned();
        apply(tx, region, q.input, (&row.id, &model), "ToAdd")?;
        if let Some(text) = q.input.get("description") {
            row.document.insert("description".into(), text.clone());
        }
        if let Some(status) = q.input.get("status") {
            if word(status) == "ACTIVE" {
                complete(&gaps(tx, region, &row.id, &model)?)?;
            }
            row.document.insert("status".into(), status.clone());
        }
        Ok(())
    })?;
    named(q, row, "name")
}

fn complete(gaps: &[String]) -> Checked {
    if gaps.is_empty() {
        return Ok(());
    }
    let signals = gaps.iter();
    let signals = signals.map(|fqn| entry("name", fqn, "NO_DECODER_INFO_FOR_SIGNAL_IN_MODEL"));
    Err(refused(
        format!(
            "Every sensor and actuator of the vehicle model needs a signal decoder before the decoder manifest can be ACTIVE: {}.",
            gaps.join(", ")
        ),
        "invalidSignals",
        signals.collect(),
    ))
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "name");
    let target = arn(q, "decoder-manifest", name);
    q.auth.authorize(&target)?;
    let row = load(q.db, &q.call.region, "decoderManifest", name)?;
    let manifest = Manifest::load(q.db, &row.id)?;
    if q.call.name == "ListDecoderManifestNetworkInterfaces" {
        let interfaces = manifest.interfaces.into_items();
        page(q, input, "networkInterfaces", interfaces)
    } else {
        page(q, input, "signalDecoders", manifest.decoders.into_items())
    }
}
