//! Vehicle models (model manifests), which choose nodes of a signal catalog.
use super::{
    arn, by_arn, change, conflict, invalid, items, load, named, nodes, page, printable, purge, word,
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_aws_catalog::{
    attach::{Checked, Input, fault, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::{Error, Result},
    store::{self, Row, read, write},
    value::Failure,
};

pub(super) fn check(input: &mut Fields) -> Checked {
    printable(input)?;
    let mut seen = BTreeSet::new();
    let lists = ["nodes", "nodesToAdd", "nodesToRemove"];
    for path in lists.iter().flat_map(|list| items(input, list)).map(word) {
        if !seen.insert(path) {
            return Err(invalid(format!("The node {path} is named more than once.")));
        }
    }
    writable_status(input)
}

/// The states that a caller can ask for.
pub(super) fn writable_status(input: &Fields) -> Checked {
    match text(input, "status") {
        "" | "ACTIVE" | "DRAFT" => Ok(()),
        status => Err(invalid(format!(
            "status {status} is set only by AWS IoT FleetWise for vision system data, which the simulator does not support."
        ))),
    }
}

fn bad(reason: &str, name: &str) -> Error {
    let signal = Fields::from([
        ("name".into(), Raw::String(name.into())),
        ("reason".into(), Raw::String(reason.into())),
    ]);
    Failure {
        fields: Fields::from([(
            "invalidSignals".into(),
            Raw::Array(vec![Raw::Object(signal)]),
        )]),
        ..fault("validation", "InvalidSignalsException", reason)
    }
    .into()
}

/// Check the nodes of a new vehicle model against its catalog and store them.
pub(super) fn store(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    purge(tx)?;
    let catalog = read::find_arn(tx, super::MODEL, text(&row.document, "signalCatalogArn"))?;
    let paths = row.document.remove("nodes").unwrap_or(Raw::Null);
    match &paths {
        Raw::Array(paths) => add(tx, &catalog.id, &row.id, paths),
        _ => Ok(()),
    }
}

fn add(tx: &Transaction<'_>, catalog: &str, owner: &str, paths: &[Raw]) -> Result<()> {
    let nodes = nodes::of_catalog(tx, catalog)?.into_iter();
    let known = nodes.map(|node| node.fqn).collect::<BTreeSet<_>>();
    for fqn in paths.iter().map(word) {
        if !known.contains(fqn) {
            return Err(bad("The node is not in the signal catalog.", fqn));
        }
        let inserted = write::exactly_one(tx.execute(
            "INSERT INTO aws_fleetwise_model_nodes(owner, fqn) VALUES(?,?)",
            [owner, fqn],
        ));
        match inserted {
            Ok(()) => {}
            Err(store::Error::Fault(_)) => {
                return Err(bad("The node is already in the vehicle model.", fqn));
            }
            Err(error) => return Err(error.into()),
        }
    }
    Ok(())
}

/// The nodes of a vehicle model in the order in which they were added.
pub(super) fn nodes_of(db: &Connection, owner: &str) -> store::Result<Vec<String>> {
    let mut query =
        db.prepare("SELECT fqn FROM aws_fleetwise_model_nodes WHERE owner=? ORDER BY rowid")?;
    let rows = query.query_map([owner], |row| row.get(0))?;
    Ok(rows.collect::<rusqlite::Result<_>>()?)
}

/// The vehicle that names this manifest and so keeps it from changes.
pub(super) fn vehicle_of(
    tx: &Transaction<'_>,
    region: &str,
    member: &str,
    arn: &str,
) -> store::Result<Option<String>> {
    Ok(tx
        .query_row(
            "SELECT name FROM aws_catalog_resources WHERE service='iotfleetwise' AND region=?
             AND kind='vehicle' AND json_extract(document, ?)=? ORDER BY seq LIMIT 1",
            params![region, format!("$.{member}"), arn],
            |row| row.get(0),
        )
        .optional()?)
}

fn remove(tx: &Transaction<'_>, region: &str, model: &Row, fqn: &str) -> Result<()> {
    let removed = write::exactly_one(tx.execute(
        "DELETE FROM aws_fleetwise_model_nodes WHERE owner=? AND fqn=?",
        [model.id.as_str(), fqn],
    ));
    if removed.is_err() {
        return Err(bad("The node is not in the vehicle model.", fqn));
    }
    // A decoder manifest must not keep a decoder for a node that its model no
    // longer has.
    let decoder = tx
        .query_row(
            "SELECT 1 FROM aws_fleetwise_decoders d JOIN aws_catalog_resources r
             ON r.service='iotfleetwise' AND r.kind='decoderManifest' AND r.id=d.owner
             WHERE r.region=? AND json_extract(r.document, '$.modelManifestArn')=? AND d.fqn=?
             LIMIT 1",
            [region, &model.arn, fqn],
            |_| Ok(()),
        )
        .optional()
        .map_err(store::Error::from)?;
    match decoder {
        Some(()) => Err(bad(
            "The node is decoded by a decoder manifest of the model.",
            fqn,
        )),
        None => Ok(()),
    }
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "name");
    let row = change(
        q,
        ("modelManifest", "model-manifest", name),
        |q, tx, row| {
            let region = &q.call.region;
            if let Some(vehicle) = vehicle_of(tx, region, "modelManifestArn", &row.arn)? {
                let message = format!(
                    "The vehicle model is used by the vehicle {vehicle} and cannot be updated."
                );
                return Err(conflict(message, name, "modelManifest").into());
            }
            if text(&row.document, "status") == "ACTIVE" {
                let message = format!("The vehicle model {name} is ACTIVE and cannot be edited.");
                return Err(invalid(message).into());
            }
            for fqn in items(q.input, "nodesToRemove").iter().map(word) {
                remove(tx, region, row, fqn)?;
            }
            if let Some(Raw::Array(added)) = q.input.get("nodesToAdd") {
                let catalog = text(&row.document, "signalCatalogArn");
                let catalog = by_arn(tx, region, "signalCatalog", catalog)?;
                add(tx, &catalog.id, &row.id, added)?;
            }
            for member in ["description", "status"] {
                if let Some(value) = q.input.get(member) {
                    row.document.insert(member.into(), value.clone());
                }
            }
            Ok(())
        },
    )?;
    named(q, row, "name")
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "name");
    let target = arn(q, "model-manifest", name);
    q.auth.authorize(&target)?;
    let row = load(q.db, &q.call.region, "modelManifest", name)?;
    let paths = nodes_of(q.db, &row.id)?;
    let catalog = text(&row.document, "signalCatalogArn");
    let catalog = by_arn(q.db, &row.region, "signalCatalog", catalog)?;
    let nodes = nodes::of_catalog(q.db, &catalog.id)?.into_iter();
    let mut nodes = nodes
        .map(|node| (node.fqn.clone(), node))
        .collect::<BTreeMap<_, _>>();
    let chosen = paths.iter().filter_map(|path| nodes.remove(path));
    page(q, input, "nodes", chosen.map(nodes::union).collect())
}
