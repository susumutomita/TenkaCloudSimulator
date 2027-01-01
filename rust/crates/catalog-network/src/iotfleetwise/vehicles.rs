//! Vehicles, the AWS IoT thing of each, and the fleets that they belong to.
use super::{
    absent, arn, authorize_named, by_arn, change, conflict, decoders, generic, invalid, items,
    limit, load, models, named, nodes, page, printable, touch, word,
};
use rusqlite::{OptionalExtension, Transaction};
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    attach::{self, Checked, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, Row, read, write},
};

const MAX_FLEET_VEHICLES: i64 = 2000;
/// What the thing kind of AWS IoT Core keeps in a Region.
const MAX_THINGS: i64 = 500;

pub(super) fn check(input: &mut Fields) -> Checked {
    printable(input)?;
    for member in [
        "stateTemplates",
        "stateTemplatesToAdd",
        "stateTemplatesToRemove",
        "stateTemplatesToUpdate",
    ] {
        if input.contains_key(member) {
            return Err(invalid(format!(
                "{member} is not supported by the simulator: state templates are not implemented."
            )));
        }
    }
    Ok(())
}

pub(super) fn check_update(input: &mut Fields) -> Checked {
    if input.contains_key("attributes") != input.contains_key("attributeUpdateMode") {
        return Err(invalid(
            "attributeUpdateMode is sent together with attributes, and only then.",
        ));
    }
    check(input)
}

/// The manifests of a vehicle are active and belong together, and each of its
/// attributes is an attribute of the vehicle model.
fn fits(tx: &Transaction<'_>, region: &str, document: &Fields) -> Result<()> {
    let model = by_arn(
        tx,
        region,
        "modelManifest",
        text(document, "modelManifestArn"),
    )?;
    let manifest = text(document, "decoderManifestArn");
    let manifest = by_arn(tx, region, "decoderManifest", manifest)?;
    if [&model, &manifest]
        .iter()
        .any(|row| text(&row.document, "status") != "ACTIVE")
    {
        let message = "The vehicle model and the decoder manifest must both be ACTIVE.";
        return Err(invalid(message).into());
    }
    if text(&manifest.document, "modelManifestArn") != model.arn {
        let message = format!(
            "The decoder manifest {} belongs to another vehicle model.",
            manifest.name
        );
        return Err(invalid(message).into());
    }
    // The model may have gained a node after the manifest became active.
    let gaps = decoders::gaps(tx, region, &manifest.id, &model.arn)?;
    if !gaps.is_empty() {
        let message = format!(
            "The decoder manifest {} has no decoder for {} of the vehicle model.",
            manifest.name,
            gaps.join(", ")
        );
        return Err(invalid(message).into());
    }
    let Some(Raw::Object(attributes)) = document.get("attributes") else {
        return Ok(());
    };
    if attributes.is_empty() {
        return Ok(());
    }
    let catalog = text(&model.document, "signalCatalogArn");
    let catalog = by_arn(tx, region, "signalCatalog", catalog)?;
    let nodes = nodes::of_catalog(tx, &catalog.id)?.into_iter();
    let known = nodes
        .filter(|node| node.kind == "attribute")
        .map(|node| node.fqn)
        .collect::<BTreeSet<_>>();
    let paths = models::nodes_of(tx, &model.id)?;
    match attributes
        .keys()
        .find(|name| !known.contains(*name) || !paths.contains(name))
    {
        Some(name) => Err(invalid(format!(
            "The attribute {name} is not an attribute of the vehicle model."
        ))
        .into()),
        None => Ok(()),
    }
}

/// Check the manifests of a new vehicle, and create its AWS IoT thing or find
/// the one that the caller says exists.
pub(super) fn store(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    fits(tx, &row.region, &row.document)?;
    let behavior = row.document.remove("associationBehavior");
    let existing = behavior.as_ref().map(word) == Some("ValidateIotThingExists");
    let thing = format!(
        "arn:aws:iot:{}:{}:thing/{}",
        row.region, q.env.account, row.name
    );
    let exists = match read::find_by(tx, "iot", &row.region, "thing", "", &row.name, "name") {
        Ok(_) => true,
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => false,
        Err(error) => return Err(error.into()),
    };
    match (existing, exists) {
        (true, false) => return Err(absent("thing", &row.name).into()),
        (true, true) => {}
        (false, true) => {
            let message = format!(
                "The AWS IoT thing {} already exists; create the vehicle with associationBehavior ValidateIotThingExists.",
                row.name
            );
            return Err(conflict(message, &row.name, "thing").into());
        }
        (false, false) => create_thing(q, tx, row, &thing)?,
    }
    row.document.insert("thingArn".into(), Raw::String(thing));
    Ok(())
}

/// What CreateThing of AWS IoT Core stores for a thing with a name only.
fn create_thing(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    vehicle: &Row,
    arn: &str,
) -> Result<()> {
    let (region, name) = (&vehicle.region, &vehicle.name);
    let count = read::count_kind(tx, "iot", region, "thing", "")?;
    if count >= MAX_THINGS {
        let message =
            format!("The Region already has {count} AWS IoT things, the simulator's limit.");
        return Err(limit(message, name, "thing").into());
    }
    let id = attach::issue(q, "uuid")?;
    let text = |value: &str| Raw::String(value.into());
    let document = Fields::from([
        ("thingName".into(), text(name)),
        ("thingArn".into(), text(arn)),
        ("thingId".into(), text(&id)),
        ("defaultClientId".into(), text(name)),
        ("version".into(), Raw::Number("1".into())),
        ("attributes".into(), Raw::Object(Fields::new())),
    ]);
    let thing = Row {
        service: "iot".into(),
        region: region.clone(),
        kind: "thing".into(),
        id,
        name: name.clone(),
        arn: arn.into(),
        document,
        seq: write::next_seq(tx)?,
        ..Row::default()
    };
    write::insert_row(tx, &thing)?;
    Ok(())
}

const MANIFESTS: [&str; 2] = ["modelManifestArn", "decoderManifestArn"];

pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    authorize_named(q, &MANIFESTS)?;
    generic(q, input, out)
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    authorize_named(q, &MANIFESTS)?;
    let name = text(q.input, "vehicleName");
    let row = change(q, ("vehicle", "vehicle", name), |q, tx, row| {
        for member in MANIFESTS {
            if let Some(arn) = q.input.get(member) {
                row.document.insert(member.into(), arn.clone());
            }
        }
        if let Some(Raw::Object(given)) = q.input.get("attributes") {
            let mut attributes = match row.document.remove("attributes") {
                Some(Raw::Object(current)) if text(q.input, "attributeUpdateMode") == "Merge" => {
                    current
                }
                _ => Fields::new(),
            };
            attributes.extend(given.clone());
            row.document
                .insert("attributes".into(), Raw::Object(attributes));
        }
        fits(tx, &q.call.region, &row.document)
    })?;
    named(q, row, "vehicleName")
}

/// A vehicle or fleet that a campaign targets stays, so a campaign never
/// follows a deleted target to a new resource of the same name.
pub(super) fn targeted(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let campaign = tx
        .query_row(
            "SELECT 1 FROM aws_catalog_resources WHERE service='iotfleetwise' AND kind='campaign'
             AND region=? AND json_extract(document, '$.targetArn')=? LIMIT 1",
            [&row.region, &row.arn],
            |_| Ok(()),
        )
        .optional()
        .map_err(store::Error::from)?;
    match campaign {
        Some(()) => Err(invalid(format!(
            "The {} {} is the target of a campaign; delete the campaign first.",
            row.kind, row.name
        ))
        .into()),
        None => Ok(()),
    }
}

/// The fleets of a vehicle, by ARN.
pub(super) fn fleets(vehicle: &Row) -> impl Iterator<Item = &str> {
    items(&vehicle.document, "fleetArns").iter().map(word)
}

const MEMBERS: &str = "FROM aws_catalog_resources r, json_each(r.document, '$.fleetArns') f
    WHERE r.service='iotfleetwise' AND r.region=? AND r.kind='vehicle' AND f.value=?";

pub(super) fn join(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let (name, id) = (text(q.input, "vehicleName"), text(q.input, "fleetId"));
    for target in [arn(q, "fleet", id), arn(q, "vehicle", name)] {
        q.auth.authorize(&target)?;
    }
    let associate = q.call.name == "AssociateVehicleFleet";
    let region = &q.call.region;
    let tx = mutation::begin(q.call.request, q.db)?;
    let fleet = load(&tx, region, "fleet", id)?;
    let mut vehicle = load(&tx, region, "vehicle", name)?;
    let mut list = fleets(&vehicle).map(String::from).collect::<Vec<_>>();
    if list.contains(&fleet.arn) != associate {
        if associate {
            let count = tx
                .query_row(
                    &format!("SELECT count(*) {MEMBERS}"),
                    [region, &fleet.arn],
                    |row| row.get::<_, i64>(0),
                )
                .map_err(store::Error::from)?;
            if count >= MAX_FLEET_VEHICLES {
                let message = format!("A fleet holds at most {MAX_FLEET_VEHICLES} vehicles.");
                return Err(limit(message, id, "fleet").into());
            }
            list.push(fleet.arn);
        } else {
            list.retain(|arn| *arn != fleet.arn);
        }
        let list = list.into_iter().map(Raw::String).collect();
        vehicle
            .document
            .insert("fleetArns".into(), Raw::Array(list));
        touch(q, &mut vehicle);
        write::update_row(&tx, &vehicle)?;
    }
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}

pub(super) fn list(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let region = &q.call.region;
    if q.call.name == "ListVehiclesInFleet" {
        let id = text(q.input, "fleetId");
        let target = arn(q, "fleet", id);
        q.auth.authorize(&target)?;
        let fleet = load(q.db, region, "fleet", id)?;
        let mut query =
            q.db.prepare(&format!("SELECT r.name {MEMBERS} ORDER BY r.seq"))
                .map_err(store::Error::from)?;
        let names = query
            .query_map([region, &fleet.arn], |row| Ok(Raw::String(row.get(0)?)))
            .and_then(Iterator::collect)
            .map_err(store::Error::from)?;
        return page(q, input, "vehicles", names);
    }
    let name = text(q.input, "vehicleName");
    let target = arn(q, "vehicle", name);
    q.auth.authorize(&target)?;
    let vehicle = load(q.db, region, "vehicle", name)?;
    let names = fleets(&vehicle).map(|arn| arn.rsplit('/').next().unwrap_or(arn));
    let names = names.map(|name| Raw::String(name.into())).collect();
    page(q, input, "fleets", names)
}
