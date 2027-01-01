//! What a request must satisfy before anything is read.
use super::{
    names::{FROZEN_LEVELS, frozen_depth, is_type, lower},
    quota,
};
use regex::Regex;
use std::{collections::BTreeSet, sync::LazyLock};
use tenka_sim_aws_catalog::{
    attach::{Checked, refuse, text},
    dispatch::Fields,
    raw::Raw,
    value::Failure,
};

/// The keyspaces that every account has. The API does not list them.
pub(super) const SYSTEM: [&str; 4] = [
    "system",
    "system_schema",
    "system_schema_mcs",
    "system_multiregion_info",
];

/// Only keyspaces and tables are resources with tags.
static RESOURCE: LazyLock<Option<Regex>> = LazyLock::new(|| {
    Regex::new(
        "^arn:aws:cassandra:[a-z0-9-]+:[0-9]{12}:/keyspace/[A-Za-z0-9_]+/(table/[A-Za-z0-9_]+)?$",
    )
    .ok()
});
static TAG: LazyLock<Option<Regex>> =
    LazyLock::new(|| Regex::new(r"^[\p{L}\p{Z}\p{N}_.:/=+\-]+$").ok());

fn fits(pattern: &Option<Regex>, text: &str) -> bool {
    pattern
        .as_ref()
        .is_some_and(|pattern| pattern.is_match(text))
}

pub(super) fn refused(message: impl Into<String>) -> Failure {
    refuse("ValidationException", message)
}

/// The objects of a list. Empty when the value is not a list.
pub(super) fn objects(value: Option<&Raw>) -> impl Iterator<Item = &Fields> {
    let items = match value {
        Some(Raw::Array(items)) => items.as_slice(),
        _ => &[],
    };
    items.iter().filter_map(|item| match item {
        Raw::Object(fields) => Some(fields),
        _ => None,
    })
}

pub(super) fn object<'a>(fields: &'a Fields, key: &str) -> Option<&'a Fields> {
    match fields.get(key) {
        Some(Raw::Object(fields)) => Some(fields),
        _ => None,
    }
}

fn tags(input: &Fields) -> Checked {
    for tag in objects(input.get("tags")) {
        let key = text(tag, "key");
        if key.starts_with("aws:") {
            return Err(refused("Tag keys cannot start with aws:."));
        }
        if !fits(&TAG, key) || !fits(&TAG, text(tag, "value")) {
            return Err(refused(
                "Tag keys and values may contain letters, white space, numbers and + - = . _ : / only.",
            ));
        }
    }
    Ok(())
}

pub fn taggable(input: &mut Fields) -> Checked {
    if !fits(&RESOURCE, text(input, "resourceArn")) {
        return Err(refused(
            "resourceArn must be the ARN of a keyspace or a table; user-defined types have no ARN and streams do not exist.",
        ));
    }
    Ok(())
}

pub fn tag(input: &mut Fields) -> Checked {
    taggable(input)?;
    tags(input)
}

pub fn create_keyspace(input: &mut Fields) -> Checked {
    let name = text(input, "keyspaceName");
    if SYSTEM.contains(&lower(name).as_str()) {
        return Err(refuse(
            "ConflictException",
            format!("The keyspace {name} is an AWS-owned system keyspace."),
        ));
    }
    if let Some(spec) = object(input, "replicationSpecification")
        && (text(spec, "replicationStrategy") != "SINGLE_REGION" || spec.contains_key("regionList"))
    {
        return Err(refused(
            "Only single-Region keyspaces are supported: use SINGLE_REGION without regionList.",
        ));
    }
    tags(input)
}

fn column(name: &str, kind: &str) -> Checked {
    if name.is_empty() || name.contains(char::is_control) {
        return Err(refused(
            "A column name must be non-empty and free of control characters.",
        ));
    }
    if !is_type(kind, true) {
        return Err(refused(format!(
            "The type of column {name} is not a supported CQL data type."
        )));
    }
    if frozen_depth(kind) > FROZEN_LEVELS {
        return Err(quota(format!(
            "The type of column {name} nests more than 8 frozen collections."
        )));
    }
    Ok(())
}

fn schema(schema: &Fields) -> Checked {
    let mut columns = BTreeSet::new();
    for item in objects(schema.get("allColumns")) {
        let name = lower(text(item, "name"));
        if columns.contains(&name) {
            return Err(refused(format!("The column {name} is defined twice.")));
        }
        column(&name, text(item, "type"))?;
        columns.insert(name);
    }
    let mut keys = BTreeSet::new();
    for member in ["partitionKeys", "clusteringKeys", "staticColumns"] {
        let mut entries = objects(schema.get(member)).peekable();
        if member == "partitionKeys" && entries.peek().is_none() {
            return Err(refused("A table needs at least one partition key."));
        }
        for item in entries {
            let name = lower(text(item, "name"));
            if !columns.contains(&name) {
                return Err(refused(format!(
                    "The {member} entry {name} is not one of allColumns."
                )));
            }
            match (member, keys.contains(&name)) {
                ("staticColumns", true) => {
                    return Err(refused(format!("The key column {name} cannot be static.")));
                }
                ("staticColumns", false) => {}
                (_, true) => {
                    return Err(refused(format!("The key column {name} is listed twice.")));
                }
                (_, false) => {
                    keys.insert(name);
                }
            }
        }
    }
    Ok(())
}

/// The settings that both table operations take.
fn options(input: &Fields) -> Checked {
    for member in [
        "replicaSpecifications",
        "cdcSpecification",
        "autoScalingSpecification",
    ] {
        if input.contains_key(member) {
            return Err(refused(format!(
                "{member} is not supported: the simulator has one Region, no change streams and no auto scaling."
            )));
        }
    }
    if let Some(spec) = object(input, "capacitySpecification") {
        let read = spec.contains_key("readCapacityUnits");
        let write = spec.contains_key("writeCapacityUnits");
        match text(spec, "throughputMode") {
            "PROVISIONED" if !(read && write) => {
                return Err(refused(
                    "Provisioned capacity mode requires readCapacityUnits and writeCapacityUnits.",
                ));
            }
            "PAY_PER_REQUEST" if read || write => {
                return Err(refused("On-demand capacity mode takes no capacity units."));
            }
            _ => {}
        }
    }
    if let Some(spec) = object(input, "encryptionSpecification") {
        let key = spec.contains_key("kmsKeyIdentifier");
        match text(spec, "type") {
            "CUSTOMER_MANAGED_KMS_KEY" if !key => {
                return Err(refused("A customer managed key requires kmsKeyIdentifier."));
            }
            "AWS_OWNED_KMS_KEY" if key => {
                return Err(refused(
                    "kmsKeyIdentifier applies only to a customer managed key.",
                ));
            }
            _ => {}
        }
    }
    Ok(())
}

pub fn create_table(input: &mut Fields) -> Checked {
    options(input)?;
    tags(input)?;
    schema(object(input, "schemaDefinition").unwrap_or(&Fields::new()))
}

pub fn update_table(input: &mut Fields) -> Checked {
    options(input)?;
    let settings = [
        "addColumns",
        "capacitySpecification",
        "encryptionSpecification",
        "pointInTimeRecovery",
        "ttl",
        "defaultTimeToLive",
        "clientSideTimestamps",
    ];
    if settings
        .iter()
        .filter(|member| input.contains_key(**member))
        .count()
        > 1
    {
        return Err(refused(
            "Only one table setting can be updated per UpdateTable operation.",
        ));
    }
    let mut seen = BTreeSet::new();
    for item in objects(input.get("addColumns")) {
        let name = lower(text(item, "name"));
        if seen.contains(&name) {
            return Err(refused(format!("The column {name} is added twice.")));
        }
        column(&name, text(item, "type"))?;
        seen.insert(name);
    }
    Ok(())
}

/// Lowercase a type name, as the service does for an unquoted name.
pub fn type_name(input: &mut Fields) -> Checked {
    if let Some(Raw::String(name)) = input.get_mut("typeName") {
        *name = lower(name);
    }
    Ok(())
}

pub fn create_type(input: &mut Fields) -> Checked {
    let name = text(input, "typeName");
    if !name.starts_with(|c: char| c.is_ascii_alphabetic())
        || name.len() > 48
        || !name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
    {
        return Err(refused(
            "Type names are 1 to 48 letters, digits and underscores starting with a letter; double-quoted names are not supported.",
        ));
    }
    type_name(input)?;
    let mut seen = BTreeSet::new();
    for field in objects(input.get("fieldDefinitions")) {
        let (name, kind) = (lower(text(field, "name")), text(field, "type"));
        if seen.contains(&name) {
            return Err(refused(format!("The field {name} is defined twice.")));
        }
        if name.contains(char::is_control) {
            return Err(refused("A field name must be free of control characters."));
        }
        if !is_type(kind, false) {
            return Err(refused(format!(
                "The type of field {name} is not a supported CQL data type; a nested user-defined type must be frozen."
            )));
        }
        if frozen_depth(kind) > FROZEN_LEVELS {
            return Err(quota(format!(
                "The type of field {name} nests more than 8 frozen collections."
            )));
        }
        seen.insert(name);
    }
    if seen.is_empty() {
        return Err(refused("A type needs at least one field."));
    }
    Ok(())
}
