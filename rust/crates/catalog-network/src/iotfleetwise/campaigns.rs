//! Data collection campaigns. No vehicle checks in, so an approved campaign
//! stays READY on its vehicles.
use super::{
    MODEL, absent, arn, attach, authorize_named, by_arn, change, generic, invalid, items, limit,
    load, member, nodes, page, printable, vehicles, word,
};
use rusqlite::{Connection, Transaction};
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    attach::{Checked, Input, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::Raw,
    references::Result,
    store::{self, Row, read},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

const MAX_SIGNALS: usize = 500;

fn time(input: &Fields, member: &str) -> Option<OffsetDateTime> {
    OffsetDateTime::parse(text(input, member), &Rfc3339).ok()
}

pub(super) fn check(input: &mut Fields) -> Checked {
    printable(input)?;
    for (member, why) in [
        ("dataPartitions", "data partitions are a gated feature"),
        ("signalsToFetch", "signal fetching is a gated feature"),
    ] {
        if input.contains_key(member) {
            return Err(invalid(format!(
                "{member} is not supported by the simulator: {why}."
            )));
        }
    }
    let gated = |value: &Raw, member: &str| matches!(value, Raw::Object(fields) if fields.contains_key(member));
    for destination in items(input, "dataDestinationConfigs") {
        if gated(destination, "mqttTopicConfig") {
            return Err(invalid(
                "mqttTopicConfig is a gated feature that the simulator does not support.",
            ));
        }
    }
    let signals = items(input, "signalsToCollect");
    if signals.len() > MAX_SIGNALS {
        let message = format!("A campaign collects at most {MAX_SIGNALS} signals.");
        return Err(limit(message, text(input, "name"), "campaign"));
    }
    let mut seen = BTreeSet::new();
    for signal in signals {
        let name = member(signal, "name");
        if !seen.insert(name) {
            return Err(invalid(format!(
                "The signal {name} is collected more than once."
            )));
        }
        if gated(signal, "dataPartitionId") {
            return Err(invalid(
                "dataPartitionId is not supported by the simulator: data partitions are a gated feature.",
            ));
        }
    }
    if let (Some(start), Some(expiry)) = (time(input, "startTime"), time(input, "expiryTime"))
        && expiry <= start
    {
        return Err(invalid("expiryTime must be later than startTime."));
    }
    Ok(())
}

fn known(signals: &BTreeSet<String>, dimensions: &[Raw]) -> Checked {
    match dimensions
        .iter()
        .map(word)
        .find(|name| !signals.contains(*name))
    {
        Some(name) => Err(invalid(format!(
            "The data extra dimension {name} is not a sensor, actuator or attribute of the signal catalog."
        ))),
        None => Ok(()),
    }
}

/// Check a new campaign against what is stored: its target, and its signals
/// and extra dimensions. A name with a wildcard is not checked.
pub(super) fn store(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<()> {
    let target = text(&row.document, "targetArn");
    match read::find_arn(tx, MODEL, target) {
        Ok(found)
            if found.region == row.region && matches!(found.kind.as_str(), "vehicle" | "fleet") => {
        }
        Ok(_) | Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(absent("target", target).into());
        }
        Err(error) => return Err(error.into()),
    }
    let catalog = text(&row.document, "signalCatalogArn");
    let catalog = by_arn(tx, &row.region, "signalCatalog", catalog)?;
    let signals = nodes::signals(tx, &catalog.id)?;
    for signal in items(&row.document, "signalsToCollect") {
        let name = member(signal, "name");
        if !name.contains('*') && !signals.contains(name) {
            let message = format!(
                "The signal {name} is not a sensor, actuator or attribute of the signal catalog."
            );
            return Err(invalid(message).into());
        }
    }
    known(&signals, items(&row.document, "dataExtraDimensions"))?;
    Ok(())
}

/// The caller passes the role of a Timestream destination to the campaign.
pub(super) fn create(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    authorize_named(q, &["targetArn", "signalCatalogArn"])?;
    for destination in items(q.input, "dataDestinationConfigs") {
        if let Raw::Object(config) = destination
            && let Some(Raw::Object(timestream)) = config.get("timestreamConfig")
        {
            q.auth
                .action("iam:PassRole", text(timestream, "executionRoleArn"))?;
        }
    }
    generic(q, input, out)
}

/// The state that an action leaves from and the one that it moves to.
fn moves(action: &str) -> Option<(&'static str, &'static str)> {
    match action {
        "APPROVE" => Some(("WAITING_FOR_APPROVAL", "RUNNING")),
        "SUSPEND" => Some(("RUNNING", "SUSPENDED")),
        "RESUME" => Some(("SUSPENDED", "RUNNING")),
        _ => None,
    }
}

fn step(
    input: &Fields,
    name: &str,
    status: &str,
) -> std::result::Result<Option<&'static str>, super::Failure> {
    let action = text(input, "action");
    let Some((from, to)) = moves(action) else {
        return Ok(None);
    };
    if status != from {
        return Err(invalid(format!(
            "{action} applies to a {from} campaign; the campaign {name} is {status}."
        )));
    }
    for (member, verb) in [("description", "is"), ("dataExtraDimensions", "are")] {
        if input.contains_key(member) {
            return Err(invalid(format!(
                "{member} {verb} changed only by the UPDATE action."
            )));
        }
    }
    Ok(Some(to))
}

pub(super) fn update(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "name");
    let row = change(q, ("campaign", "campaign", name), |q, tx, row| {
        if let Some(status) = step(q.input, name, text(&row.document, "status"))? {
            row.document
                .insert("status".into(), Raw::String(status.into()));
            return Ok(());
        }
        if let Some(text) = q.input.get("description") {
            row.document.insert("description".into(), text.clone());
        }
        if let Some(dimensions) = q.input.get("dataExtraDimensions") {
            let catalog = text(&row.document, "signalCatalogArn");
            let catalog = by_arn(tx, &q.call.region, "signalCatalog", catalog)?;
            let signals = nodes::signals(tx, &catalog.id)?;
            known(&signals, items(q.input, "dataExtraDimensions"))?;
            row.document
                .insert("dataExtraDimensions".into(), dimensions.clone());
        }
        Ok(())
    })?;
    let status = row.document.get("status").cloned().unwrap_or(Raw::Null);
    attach::output(
        q,
        Fields::from([
            ("name".into(), Raw::String(row.name)),
            ("arn".into(), Raw::String(row.arn)),
            ("status".into(), status),
        ]),
    )
}

/// The campaigns that target a vehicle or one of its fleets.
pub(super) fn of_vehicle(db: &Connection, vehicle: &Row) -> store::Result<Vec<Row>> {
    let mut campaigns = read::list_region(db, MODEL, &vehicle.region, "campaign")?;
    campaigns.retain(|campaign| {
        let target = text(&campaign.document, "targetArn");
        target == vehicle.arn || vehicles::fleets(vehicle).any(|fleet| fleet == target)
    });
    Ok(campaigns)
}

pub(super) fn status(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let name = text(q.input, "vehicleName");
    let target = arn(q, "vehicle", name);
    q.auth.authorize(&target)?;
    let vehicle = load(q.db, &q.call.region, "vehicle", name)?;
    let campaigns = of_vehicle(q.db, &vehicle)?.into_iter().map(|campaign| {
        let status = match text(&campaign.document, "status") {
            "WAITING_FOR_APPROVAL" => "CREATED",
            "RUNNING" => "READY",
            "SUSPENDED" => "SUSPENDED",
            _ => "",
        };
        Raw::Object(Fields::from([
            ("campaignName".into(), Raw::String(campaign.name)),
            ("vehicleName".into(), Raw::String(vehicle.name.clone())),
            ("status".into(), Raw::String(status.into())),
        ]))
    });
    page(q, input, "campaigns", campaigns.collect())
}
