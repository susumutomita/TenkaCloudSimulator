//! Monitoring, configuration, registry, messaging, database and App Service
//! plan metadata.
use super::{Change, Check};
use crate::arm::{
    Result, fail, refuse,
    value::{any_of, assign, between, items, lookup, present, same, text, whole},
    write::location,
};
use serde_json::Value;
use std::collections::BTreeSet;
use tenka_sim_rules::{azure::groups::LOCATIONS, policy::lower};

pub(super) fn rule(kind: &str) -> Option<Check> {
    Some(match kind {
        "Microsoft.OperationalInsights/workspaces" => workspace,
        "Microsoft.AppConfiguration/configurationStores" => configuration,
        "Microsoft.ContainerRegistry/registries" => registry,
        "Microsoft.EventHub/namespaces" | "Microsoft.ServiceBus/namespaces" => namespace,
        "Microsoft.EventHub/namespaces/eventhubs" => event_hub,
        "Microsoft.ServiceBus/namespaces/queues" => queue,
        "Microsoft.DocumentDB/databaseAccounts" => cosmos,
        "Microsoft.Web/serverfarms" => plan,
        _ => return None,
    })
}

fn workspace(c: &mut Change<'_>) -> Result<()> {
    if c.text("properties.sku.name").is_empty() {
        assign(c.document, "properties.sku.name", "PerGB2018");
    }
    between(c.document, "properties.retentionInDays", 30, 730)
}

fn configuration(c: &mut Change<'_>) -> Result<()> {
    if !any_of(
        c.text("sku.name"),
        &["Free", "Developer", "Standard", "Premium"],
    ) {
        return Err(refuse(
            "sku.name must be Free, Developer, Standard or Premium.",
        ));
    }
    if same(c.text("properties.createMode"), "Recover") {
        return Err(refuse(
            "createMode 'Recover' is not supported: the simulator does not retain deleted stores.",
        ));
    }
    between(c.document, "properties.softDeleteRetentionInDays", 1, 7)
}

fn registry(c: &mut Change<'_>) -> Result<()> {
    let sku = c.text("sku.name").to_owned();
    if same(&sku, "Classic") {
        return Err(refuse(
            "The Classic registry SKU is retired; choose Basic, Standard or Premium.",
        ));
    }
    if present(c.document, "properties.networkRuleSet") && !same(&sku, "Premium") {
        return Err(refuse("Network rule sets require the Premium SKU."));
    }
    assign(c.document, "sku.tier", sku);
    Ok(())
}

pub(super) fn namespace_name(name: &str) -> Result<()> {
    let name = lower(name);
    if name.ends_with("-sb") || name.ends_with("-mgmt") {
        return Err(refuse("Namespace names cannot end with -sb or -mgmt."));
    }
    Ok(())
}

fn namespace(c: &mut Change<'_>) -> Result<()> {
    let sku = c.text("sku.name").to_owned();
    let tier = c.text("sku.tier");
    if !tier.is_empty() && !same(tier, &sku) {
        return Err(refuse("sku.tier must equal sku.name."));
    }
    assign(c.document, "sku.tier", sku);
    Ok(())
}

const PARTITIONS: &str = "properties.partitionCount";

fn event_hub(c: &mut Change<'_>) -> Result<()> {
    let count = whole(c.document, PARTITIONS).unwrap_or(4);
    assign(c.document, PARTITIONS, count);
    if !(1..=32).contains(&count) {
        return Err(refuse("partitionCount must be between 1 and 32."));
    }
    if whole(c.previous, PARTITIONS).is_some_and(|before| count < before) {
        return Err(refuse("The partition count cannot be decreased."));
    }
    let ids: Value = (0..count).map(|i| i.to_string()).collect();
    assign(c.document, "properties.partitionIds", ids);
    between(c.document, "properties.messageRetentionInDays", 1, 7)
}

fn queue(c: &mut Change<'_>) -> Result<()> {
    for member in [
        "properties.forwardTo",
        "properties.forwardDeadLetteredMessagesTo",
    ] {
        let target = c.text(member);
        if target.is_empty() {
            continue;
        }
        let known = c.siblings.iter().any(|q| same(text(q, "name"), target));
        if !known || same(target, c.name) {
            return Err(refuse(format!(
                "Member '{member}' must name another existing queue in this namespace."
            )));
        }
    }
    let partitioned = "properties.enablePartitioning";
    if let (Some(before), Some(now)) = (
        lookup(c.previous, partitioned),
        lookup(c.document, partitioned),
    ) && before != now
    {
        return Err(fail(
            400,
            "PropertyChangeNotAllowed",
            format!("Changing property '{partitioned}' is not allowed."),
        ));
    }
    between(c.document, "properties.maxDeliveryCount", 1, 2000)
}

fn cosmos(c: &mut Change<'_>) -> Result<()> {
    if same(c.text("properties.createMode"), "Restore") {
        return Err(refuse(
            "createMode 'Restore' is not supported: the simulator keeps no backups.",
        ));
    }
    let places = items(c.document, "properties.locations");
    if places.is_empty() {
        return Err(refuse("properties.locations needs at least one location."));
    }
    let (mut regions, mut priorities) = (BTreeSet::new(), BTreeSet::new());
    for place in places {
        let region = location(text(place, "locationName"));
        let priority = whole(place, "failoverPriority").unwrap_or_default();
        let fits = LOCATIONS.contains(&region.as_str())
            && usize::try_from(priority).is_ok_and(|p| p < places.len())
            && priorities.insert(priority)
            && regions.insert(region);
        if !fits {
            return Err(refuse(format!(
                "Each location needs a distinct simulator region and a distinct failoverPriority from 0 to {}.",
                places.len() - 1
            )));
        }
    }
    Ok(())
}

fn plan(c: &mut Change<'_>) -> Result<()> {
    if c.text("sku.name").is_empty() {
        return Err(refuse("sku.name is required, for example F1, B1 or P1v3."));
    }
    let id = c.text("id").to_owned();
    let parts: Vec<&str> = id.split('/').collect();
    if let [_, _, subscription, _, group, ..] = parts[..] {
        assign(c.document, "properties.subscription", subscription);
        assign(c.document, "properties.resourceGroup", group);
    }
    Ok(())
}
