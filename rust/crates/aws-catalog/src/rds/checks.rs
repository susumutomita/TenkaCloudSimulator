//! RDS request checks run on typed inputs before authorization and storage.
//! The Check stage also converts request-only names to description members.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};
mod filter;
pub(super) mod groups;
mod record;
mod references;
pub use filter::{filters, selects, selects_in};
pub use groups::tags;
pub use record::{cluster_instance, cluster_protection, identifier, refuse_members, settings};
pub use references::{cluster_references, instance_references, merged, omit};
#[cfg(test)]
mod tests;

type Check = Result<(), Failure>;
fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}
fn text<'a>(input: &'a Fields, key: &str) -> Option<&'a str> {
    if let Some(Raw::String(s)) = input.get(key) {
        Some(s)
    } else {
        None
    }
}
fn array<'a>(input: &'a Fields, key: &str) -> &'a [Raw] {
    if let Some(Raw::Array(v)) = input.get(key) {
        v
    } else {
        &[]
    }
}
fn number(input: &Fields, key: &str) -> Option<i64> {
    if let Some(Raw::Number(v)) = input.get(key) {
        v.parse().ok()
    } else {
        None
    }
}

pub fn lower(input: &mut Fields, key: &str) {
    if let Some(Raw::String(v)) = input.get_mut(key) {
        // strings.ToLower uses the single-codepoint mapping.
        *v = v
            .chars()
            .map(|c| c.to_lowercase().next().unwrap_or(c))
            .collect();
    }
}

pub fn no_filters(input: &mut Fields) -> Check {
    if matches!(input.get("Filters"),Some(Raw::Array(items)) if items.is_empty()) {
        input.remove("Filters");
    }
    Ok(())
}
pub fn max_records(input: &Fields) -> Check {
    if number(input, "MaxRecords").is_some_and(|n| !(20..=100).contains(&n)) {
        return Err(invalid("MaxRecords must be from 20 to 100."));
    }
    Ok(())
}
pub fn describe(input: &mut Fields, key: &str) -> Check {
    no_filters(input)?;
    lower(input, key);
    max_records(input)
}
fn option_groups(input: &mut Fields) -> Check {
    no_filters(input)?;
    let engine = input.contains_key("EngineName");
    let major = input.contains_key("MajorEngineVersion");
    if input.contains_key("OptionGroupName") && (engine || major) {
        return Err(invalid(
            "OptionGroupName cannot be used together with EngineName or MajorEngineVersion.",
        ));
    }
    if major && !engine {
        return Err(invalid(
            "MajorEngineVersion can be used only together with EngineName.",
        ));
    }
    max_records(input)
}

pub fn apply(op: &str, doc: &mut Fields) -> Check {
    match op {
        "CreateDBSubnetGroup" | "ModifyDBSubnetGroup" => {
            groups::subnets(doc, op == "CreateDBSubnetGroup")
        }
        "CreateDBParameterGroup" | "CreateDBClusterParameterGroup" | "CreateOptionGroup" => {
            groups::create(op, doc)
        }
        "DescribeDBSubnetGroups" => describe(doc, "DBSubnetGroupName"),
        "DescribeDBParameterGroups" => describe(doc, "DBParameterGroupName"),
        "DescribeDBClusterParameterGroups" => describe(doc, "DBClusterParameterGroupName"),
        "DescribeOptionGroups" => option_groups(doc),
        "DescribeDBClusters" | "DescribeDBInstances" => {
            filters(op, doc)?;
            describe(
                doc,
                if op == "DescribeDBClusters" {
                    "DBClusterIdentifier"
                } else {
                    "DBInstanceIdentifier"
                },
            )
        }
        "CreateDBInstance" | "ModifyDBInstance" | "CreateDBCluster" | "ModifyDBCluster" => {
            record::check(op, doc)
        }
        "AddTagsToResource" => tags(doc),
        "ListTagsForResource" => no_filters(doc),
        _ => {
            let key = match op {
                "DeleteDBSubnetGroup" => "DBSubnetGroupName",
                "DeleteDBParameterGroup" => "DBParameterGroupName",
                "DeleteDBClusterParameterGroup" => "DBClusterParameterGroupName",
                "StartDBInstance" => "DBInstanceIdentifier",
                "StartDBCluster" | "StopDBCluster" => "DBClusterIdentifier",
                "DeleteDBSnapshot" => "DBSnapshotIdentifier",
                "DeleteDBClusterSnapshot" => "DBClusterSnapshotIdentifier",
                _ => return Err(crate::authorize::internal()),
            };
            lower(doc, key);
            Ok(())
        }
    }
}
