//! What Lightsail allows: names, zones, tags, quotas and attachments. These
//! functions take values and answer with values or the refusal.
use super::rows::{Kind, Row};
use std::{collections::BTreeSet, sync::LazyLock};
use tenka_sim_aws_catalog::{
    attach::{fault, text},
    dispatch::Fields,
    raw::Raw,
    value::Failure,
};
use tenka_sim_rules::policy::quoted_key;

/// The simulator's choice for each Region.
pub(super) const DISKS: i64 = 100;
/// The documented default quota for each Region.
pub(super) const STATIC_IPS: i64 = 5;
/// The documented default quota of 20 vCPUs: every bundle here has 2.
pub(super) const INSTANCES: i64 = 10;
/// Documented quotas: the tags of a resource, the disks of an instance and
/// the attached space of a Region.
const TAGS: usize = 50;
const HOST_DISKS: usize = 15;
const ATTACHED_GB: i64 = 20_000;
const DISK_GB: std::ops::RangeInclusive<i64> = 8..=16_000;
const NAME: usize = 255;
/// The RFC 5737 TEST-NET-3 documentation block.
const ADDRESSES: &str = "203.0.113.";

pub(super) fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "InvalidInputException", message)
}

/// A change that the present state does not allow.
pub(super) fn failed(message: impl Into<String>) -> Failure {
    fault("validation", "OperationFailureException", message)
}

pub(super) fn missing(kind: Option<Kind>, name: &str) -> Failure {
    let label = kind.map_or("resource", Kind::label);
    let message = format!("The {label} {name} does not exist.");
    fault("notfound", "NotFoundException", message)
}

/// The zone of a creation, which must be one of the Region. Nothing that the
/// add-ons would do exists here.
pub(super) fn placement<'a>(input: &'a Fields, region: &str) -> Result<&'a str, Failure> {
    let zone = text(input, "availabilityZone");
    let letter = zone.strip_prefix(region).unwrap_or_default();
    if !matches!(letter.as_bytes(), [b'a'..=b'z']) {
        return Err(invalid(format!(
            "availabilityZone must be an Availability Zone of {region} such as {region}a; Local Zones are not supported."
        )));
    }
    if matches!(input.get("addOns"), Some(Raw::Array(items)) if !items.is_empty()) {
        return Err(invalid(
            "Add-ons (automatic snapshots, stop on idle) are not supported by this simulator.",
        ));
    }
    Ok(zone)
}

pub(super) fn disk_size(input: &Fields) -> Result<i64, Failure> {
    let size = match input.get("sizeInGb") {
        Some(Raw::Number(size)) => size.parse().unwrap_or_default(),
        _ => 0,
    };
    if !DISK_GB.contains(&size) {
        let (least, most) = (DISK_GB.start(), DISK_GB.end());
        return Err(invalid(format!(
            "sizeInGb must be between {least} and {most}."
        )));
    }
    Ok(size)
}

/// Add tags to the ones of a resource. A key that it has keeps its place.
pub(super) fn tagged(added: Option<&Raw>, mut tags: Vec<Raw>) -> Result<Vec<Raw>, Failure> {
    static ALLOWED: LazyLock<regex::Regex> =
        LazyLock::new(|| regex::Regex::new(r"^[\p{L}\p{Nd}+\-=._:/@ ]*$").expect("fixed pattern"));
    let added = match added {
        Some(Raw::Array(items)) => items.as_slice(),
        _ => &[],
    };
    let mut seen = BTreeSet::new();
    for tag in added {
        let Raw::Object(tag) = tag else { continue };
        let (key, value) = (text(tag, "key"), text(tag, "value"));
        if key.is_empty() {
            return Err(invalid("A tag needs a key."));
        }
        if !seen.insert(key) {
            return Err(invalid(format!(
                "Tag keys must be unique per resource; {} is repeated.",
                quoted_key(key)
            )));
        }
        if key.chars().count() > 128 || value.chars().count() > 256 {
            return Err(invalid(
                "Tag keys accept at most 128 characters and tag values at most 256.",
            ));
        }
        if !ALLOWED.is_match(key) || !ALLOWED.is_match(value) {
            return Err(invalid(
                "Tags accept letters, numbers, spaces and + - = . _ : / @ only.",
            ));
        }
        let stored = Raw::Object(tag.clone());
        match tags.iter_mut().find(|tag| tag_key(tag) == key) {
            Some(tag) => *tag = stored,
            None => tags.push(stored),
        }
    }
    if tags.len() > TAGS {
        return Err(invalid(format!("A resource has at most {TAGS} tags.")));
    }
    Ok(tags)
}

pub(super) fn tag_key(tag: &Raw) -> &str {
    match tag {
        Raw::Object(tag) => text(tag, "key"),
        _ => "",
    }
}

pub(super) fn short_name(name: &str) -> Result<(), Failure> {
    if name.chars().count() > NAME {
        return Err(invalid(format!(
            "Names are at most {NAME} characters in this simulator."
        )));
    }
    Ok(())
}

pub(super) fn instance_name(name: &str) -> Result<(), Failure> {
    let word = |c: &u8| c.is_ascii_alphanumeric() || *c == b'_';
    let bytes = name.as_bytes();
    let valid = bytes.len() >= 2
        && bytes.iter().all(|c| word(c) || *c == b'-')
        && bytes.first().is_some_and(word)
        && bytes.last().is_some_and(word);
    if !valid {
        return Err(invalid(format!(
            "The instance name {} must have at least 2 letters, digits, - or _ and must not start or end with -.",
            quoted_key(name)
        )));
    }
    Ok(())
}

/// The lowest host of the documentation block that no static IP of any
/// Region has. The quotas keep the use of the block far below its 254 hosts.
pub(super) fn free_address(used: &BTreeSet<String>) -> String {
    (1u32..)
        .map(|host| format!("{ADDRESSES}{host}"))
        .find(|address| !used.contains(address))
        .unwrap_or_default()
}

/// Whether an instance takes one more disk, at this path, or a static IP.
pub(super) fn room(row: &Row, host: &Row, attached: &[Row], path: &str) -> Result<(), Failure> {
    let mut same = attached.iter().filter(|other| other.kind == row.kind);
    if row.kind == Kind::StaticIp {
        return match same.next() {
            Some(other) => Err(failed(format!(
                "The instance {} already has the static IP {}; an instance has at most one.",
                host.name, other.name
            ))),
            None => Ok(()),
        };
    }
    if let Some(other) = same.clone().find(|other| other.path == path) {
        return Err(invalid(format!(
            "The disk path {path} of the instance {} is used by the disk {}.",
            host.name, other.name
        )));
    }
    if same.count() >= HOST_DISKS {
        return Err(invalid(format!(
            "The instance {} already has {HOST_DISKS} disks, the quota per instance.",
            host.name
        )));
    }
    if row.zone() != host.zone() {
        return Err(invalid(format!(
            "The disk {} is in {} and the instance {} in {}; both must be in the same Availability Zone.",
            row.name,
            row.zone(),
            host.name,
            host.zone()
        )));
    }
    Ok(())
}

pub(super) fn attached_space(total: i64) -> Result<(), Failure> {
    if total > ATTACHED_GB {
        return Err(invalid(format!(
            "The Region allows {ATTACHED_GB} GB of attached disk space, the documented quota."
        )));
    }
    Ok(())
}
