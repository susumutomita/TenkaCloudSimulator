//! DNS zones, private DNS zones, their record sets and network links. They are
//! records: no name server answers.
use super::{Change, Check};
use crate::arm::{
    Failure, Result, fail, refuse,
    related::Derive,
    value::{any_of, flag, lookup, same, text, texts, whole},
};
use serde_json::{Value, json};
use std::{
    collections::BTreeSet,
    net::{Ipv4Addr, Ipv6Addr},
};
use tenka_sim_rules::{
    azure::dns::{NAME_SERVERS, domain, record_fits, reserved, service, zone_fits},
    policy::lower,
};

const RECORDS: usize = 20;
const TEXT_RECORDS: usize = 400;
const TEXT_CHARACTERS: usize = 4096;
const MAX_TTL: i64 = i32::MAX as i64;
const LINK: &str = "Microsoft.Network/privateDnsZones/virtualNetworkLinks";

/// What the two official definitions spell differently.
struct Flavor {
    ttl: &'static str,
    minimum_ttl: &'static str,
    /// The types of the record sets, and the member of each.
    sets: &'static [&'static str],
    members: &'static [&'static str],
}

static PUBLIC: Flavor = Flavor {
    ttl: "TTL",
    minimum_ttl: "minimumTTL",
    sets: &[
        "Microsoft.Network/dnsZones/A",
        "Microsoft.Network/dnsZones/AAAA",
        "Microsoft.Network/dnsZones/CAA",
        "Microsoft.Network/dnsZones/CNAME",
        "Microsoft.Network/dnsZones/MX",
        "Microsoft.Network/dnsZones/NS",
        "Microsoft.Network/dnsZones/PTR",
        "Microsoft.Network/dnsZones/SOA",
        "Microsoft.Network/dnsZones/SRV",
        "Microsoft.Network/dnsZones/TXT",
    ],
    members: &[
        "ARecords",
        "AAAARecords",
        "caaRecords",
        "CNAMERecord",
        "MXRecords",
        "NSRecords",
        "PTRRecords",
        "SOARecord",
        "SRVRecords",
        "TXTRecords",
    ],
};

static PRIVATE: Flavor = Flavor {
    ttl: "ttl",
    minimum_ttl: "minimumTtl",
    sets: &[
        "Microsoft.Network/privateDnsZones/A",
        "Microsoft.Network/privateDnsZones/AAAA",
        "Microsoft.Network/privateDnsZones/CNAME",
        "Microsoft.Network/privateDnsZones/MX",
        "Microsoft.Network/privateDnsZones/PTR",
        "Microsoft.Network/privateDnsZones/SOA",
        "Microsoft.Network/privateDnsZones/SRV",
        "Microsoft.Network/privateDnsZones/TXT",
    ],
    members: &[
        "aRecords",
        "aaaaRecords",
        "cnameRecord",
        "mxRecords",
        "ptrRecords",
        "soaRecord",
        "srvRecords",
        "txtRecords",
    ],
};

impl Flavor {
    /// Each record type with its member.
    fn members(&self) -> impl Iterator<Item = (&'static str, &'static str)> {
        let kinds = self.sets.iter().map(|set| leaf(set));
        kinds.zip(self.members.iter().copied())
    }

    fn member(&self, kind: &str) -> &'static str {
        self.members()
            .find_map(|(other, member)| (other == kind).then_some(member))
            .unwrap_or_default()
    }

    fn has(&self, name: &str) -> bool {
        self.sets
            .iter()
            .any(|set| set.split_once('/').is_some_and(|(_, set)| set == name))
    }
}

fn leaf(set: &str) -> &str {
    set.rsplit('/').next().unwrap_or_default()
}

pub(super) fn rule(name: &str) -> Option<Check> {
    Some(match name {
        "dnsZones" => public_zone,
        "privateDnsZones" => private_zone,
        "privateDnsZones/virtualNetworkLinks" => link,
        _ if PUBLIC.has(name) => |c| record_set(c, &PUBLIC),
        _ if PRIVATE.has(name) => |c| record_set(c, &PRIVATE),
        _ => return None,
    })
}

pub(super) fn derived(kind: &str, member: &str) -> Option<Derive> {
    Some(Derive::Counted(match (kind, member) {
        ("dnsZones", "numberOfRecordSets") => PUBLIC.sets,
        ("privateDnsZones", "numberOfRecordSets") => PRIVATE.sets,
        ("privateDnsZones", "numberOfVirtualNetworkLinks") => &[LINK],
        _ => return None,
    }))
}

fn bad_record(message: impl Into<String>) -> Failure {
    fail(400, "BadRequest", message)
}

fn zone_name(c: &Change<'_>) -> Result<()> {
    if c.creating() && !zone_fits(c.name) {
        return Err(fail(
            400,
            "InvalidResourceName",
            "A zone name has at most 63 characters and 34 labels.",
        ));
    }
    Ok(())
}

fn public_zone(c: &mut Change<'_>) -> Result<()> {
    zone_name(c)?;
    if !same(c.text("properties.zoneType"), "Public") {
        return Err(refuse(
            "Member 'properties.zoneType' must be Public; private zones are Microsoft.Network/privateDnsZones.",
        ));
    }
    Ok(())
}

fn private_zone(c: &mut Change<'_>) -> Result<()> {
    zone_name(c)?;
    if reserved(c.name) {
        return Err(bad_record(format!(
            "The private DNS zone name '{}' is reserved.",
            c.name
        )));
    }
    Ok(())
}

fn link(c: &mut Change<'_>) -> Result<()> {
    const NETWORK: &str = "properties.virtualNetwork.id";
    if flag(c.document, "properties.registrationEnabled", true) {
        return Err(refuse(
            "Member 'properties.registrationEnabled' must be false: the simulator has no virtual machine to register.",
        ));
    }
    let network = c.text(NETWORK);
    if network.is_empty() {
        return Err(refuse(
            "Member 'properties.virtualNetwork.id' must name a virtual network.",
        ));
    }
    let before = text(c.previous, NETWORK);
    if !before.is_empty() && !same(before, network) {
        return Err(fail(
            400,
            "PropertyChangeNotAllowed",
            "Changing property 'properties.virtualNetwork' is not allowed.",
        ));
    }
    if let Some(other) = c.siblings.iter().find(|s| same(text(s, NETWORK), network)) {
        return Err(fail(
            409,
            "Conflict",
            format!(
                "The virtual network is already linked to this zone by '{}'.",
                text(other, "name")
            ),
        ));
    }
    if c.text("properties.resolutionPolicy") == "NxDomainRedirect"
        && !lower(text(c.parent, "name")).starts_with("privatelink.")
    {
        return Err(bad_record(
            "The resolution policy NxDomainRedirect is only for private link zones (privatelink.*).",
        ));
    }
    Ok(())
}

fn record_set(c: &mut Change<'_>, flavor: &Flavor) -> Result<()> {
    let kind = leaf(c.text("type")).to_owned();
    let zone = text(c.parent, "name");
    if c.creating() {
        record_name(c, flavor, &kind, zone)?;
    }
    let properties = &c.document["properties"];
    for (other, member) in flavor.members() {
        if other != kind && properties.get(member).is_some() {
            return Err(bad_record(format!(
                "A record set of type {kind} cannot have the member '{member}'."
            )));
        }
    }
    if !whole(properties, flavor.ttl).is_some_and(|ttl| (1..=MAX_TTL).contains(&ttl)) {
        return Err(bad_record(format!(
            "The member '{}' of a record set must be between 1 and {MAX_TTL}.",
            flavor.ttl
        )));
    }
    let properties = &mut c.document["properties"];
    properties["fqdn"] = json!(match c.name {
        "@" => format!("{zone}."),
        name => format!("{name}.{zone}."),
    });
    if text(c.parent, "type") == "Microsoft.Network/privateDnsZones" {
        properties["isAutoRegistered"] = json!(false);
    }
    let member = flavor.member(&kind);
    match kind.as_str() {
        "CNAME" => target(&kind, &properties[member], "cname"),
        "SOA" => authority(
            &mut properties[member],
            lookup(c.previous, &format!("properties.{member}")),
            flavor,
        ),
        _ => {
            let records = properties[member].as_array().map_or(&[][..], Vec::as_slice);
            records_of(&kind, records, c.name)
        }
    }
}

/// The rules for the name of a new record set. One of them is that a CNAME
/// record set shares its name with no other record set.
fn record_name(c: &Change<'_>, flavor: &Flavor, kind: &str, zone: &str) -> Result<()> {
    if !record_fits(c.name, zone) {
        return Err(fail(
            400,
            "InvalidResourceName",
            "A name has at most 253 characters with its zone, and 63 in each label.",
        ));
    }
    if kind == "SOA" && c.name != "@" || kind == "CNAME" && c.name == "@" {
        return Err(bad_record(format!(
            "A record set of type {kind} cannot have the name '{}'.",
            c.name
        )));
    }
    if kind == "NS" && c.name.starts_with('*') {
        return Err(bad_record("A record set of type NS cannot be a wildcard."));
    }
    if kind == "SRV" && !service(c.name) {
        return Err(bad_record(
            "The name of an SRV record set must start with a service and a protocol, such as _sip._tcp.",
        ));
    }
    let zone = text(c.parent, "id");
    for (other, _) in flavor.members() {
        let alone = kind == "CNAME" || other == "CNAME";
        if other == kind || !alone {
            continue;
        }
        if !c.resource(&format!("{zone}/{other}/{}", c.name))?.is_null() {
            return Err(fail(
                409,
                "Conflict",
                format!(
                    "A record set of type {kind} cannot be created: '{}' already has a record set of type {other}, and a CNAME record set must be the only one with its name.",
                    c.name
                ),
            ));
        }
    }
    Ok(())
}

/// Keep the host of the zone and every member that the request leaves out.
fn authority(record: &mut Value, before: Option<&Value>, flavor: &Flavor) -> Result<()> {
    if !record.is_object() {
        *record = json!({});
    }
    for (field, value) in before.and_then(Value::as_object).into_iter().flatten() {
        if record.get(field).is_none() {
            record[field] = value.clone();
        }
    }
    if !same(text(record, "host"), NAME_SERVERS[0]) {
        return Err(bad_record("The host of the SOA record cannot be changed."));
    }
    if !domain(text(record, "email"), 253) {
        return Err(bad_record(
            "The email of the SOA record must be written as a domain name, such as hostmaster.example.com.",
        ));
    }
    for field in [
        "serialNumber",
        "refreshTime",
        "retryTime",
        "expireTime",
        flavor.minimum_ttl,
    ] {
        if u32::try_from(whole(record, field).unwrap_or_default()).is_err() {
            return Err(bad_record(format!(
                "The member '{field}' of the SOA record is out of range."
            )));
        }
    }
    Ok(())
}

/// Check a record whose value is one name.
fn target(kind: &str, record: &Value, member: &str) -> Result<()> {
    if !domain(text(record, member), 254) {
        return Err(bad_record(format!(
            "The member '{member}' of a {kind} record must be a domain name."
        )));
    }
    Ok(())
}

fn records_of(kind: &str, records: &[Value], name: &str) -> Result<()> {
    let limit = if kind == "TXT" { TEXT_RECORDS } else { RECORDS };
    if records.len() > limit {
        return Err(bad_record(format!(
            "A record set of type {kind} has at most {limit} records."
        )));
    }
    let (mut seen, mut characters) = (BTreeSet::new(), 0);
    for item in records {
        record(kind, item, &mut characters)?;
        if !seen.insert(lower(&item.to_string())) && kind != "TXT" {
            return Err(bad_record("The record set has the same record twice."));
        }
    }
    if kind == "NS" && name == "@" {
        for server in NAME_SERVERS {
            if !seen.contains(&json!({"nsdname":server}).to_string()) {
                return Err(bad_record(format!(
                    "The name server '{server}' of the zone cannot be removed from the NS record set at '@'."
                )));
            }
        }
    }
    Ok(())
}

/// Check one record of a list. `characters` counts the text of the whole
/// record set.
fn record(kind: &str, record: &Value, characters: &mut usize) -> Result<()> {
    let short = |members: &[&str]| match members
        .iter()
        .find(|member| !whole(record, member).is_some_and(|n| (0..=65535).contains(&n)))
    {
        None => Ok(()),
        Some(member) => Err(bad_record(format!(
            "The member '{member}' of a {kind} record must be between 0 and 65535."
        ))),
    };
    match kind {
        "A" if text(record, "ipv4Address").parse::<Ipv4Addr>().is_err() => {
            Err(bad_record("An A record needs an IPv4 address."))
        }
        "AAAA" if text(record, "ipv6Address").parse::<Ipv6Addr>().is_err() => {
            Err(bad_record("An AAAA record needs an IPv6 address."))
        }
        "CAA" => {
            if !whole(record, "flags").is_some_and(|flags| (0..=255).contains(&flags)) {
                return Err(bad_record(
                    "The flags of a CAA record must be between 0 and 255.",
                ));
            }
            let fits = any_of(text(record, "tag"), &["issue", "issuewild", "iodef"])
                && (1..=1024).contains(&text(record, "value").len());
            if !fits {
                return Err(bad_record(
                    "A CAA record needs a tag issue, issuewild or iodef and a value of at most 1,024 characters.",
                ));
            }
            Ok(())
        }
        "MX" => {
            short(&["preference"])?;
            target(kind, record, "exchange")
        }
        "NS" => target(kind, record, "nsdname"),
        "PTR" => target(kind, record, "ptrdname"),
        "SRV" => {
            short(&["priority", "weight", "port"])?;
            target(kind, record, "target")
        }
        "TXT" => {
            let values = texts(record, "value");
            if values.is_empty() {
                return Err(bad_record("A TXT record needs at least one string."));
            }
            for value in values {
                let length = value.chars().count();
                *characters += length;
                if length > 255 || *characters > TEXT_CHARACTERS {
                    return Err(bad_record(format!(
                        "A string of a TXT record has at most 255 characters, and a TXT record set at most {TEXT_CHARACTERS}."
                    )));
                }
            }
            Ok(())
        }
        _ => Ok(()),
    }
}
