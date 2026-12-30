//! Query validation hooks for ElastiCache. The shape decoder has already
//! checked member types. Some hooks replace request members with stored ones.
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};
use regex::Regex;
use std::{collections::BTreeSet, sync::LazyLock};

mod cache;
mod snapshot;
#[cfg(test)]
mod tests;
mod user;

type Checked = Result<(), Failure>;

const CLUSTER: &str = "CacheClusterId";
const GROUP: &str = "ReplicationGroupId";
const SERVERLESS: &str = "ServerlessCacheName";
const SUBNET: &str = "CacheSubnetGroupName";
const COMBINATION: &str = "InvalidParameterCombinationException";
const USER_MERGED: &str = "elasticache.ModifyUser.merged";
const CLUSTER_MERGED: &str = "elasticache.ModifyCacheCluster.merged";

// Keep the callback allowlist and the dispatch branches in sync.
macro_rules! checks {
    ($v:ident; $($site:literal => $run:expr),+ $(,)?) => {
        pub const SITES: &[&str] = &[$($site,)+ USER_MERGED, CLUSTER_MERGED];
        pub fn apply(id: &str, $v: &mut Fields) -> Result<(), Failure> {
            match id {
                $($site => $run,)+
                _ => Err(crate::authorize::internal()),
            }
        }
    }
}

checks! { v;
    "elasticache.CreateCacheParameterGroup.check" => parameters(v),
    "elasticache.DescribeCacheParameterGroups.check" => records(v, 100),
    "elasticache.CreateCacheSubnetGroup.check" => subnets(v, true),
    "elasticache.DescribeCacheSubnetGroups.check" => { lower(v, SUBNET); records(v, 100) },
    "elasticache.ModifyCacheSubnetGroup.check" => subnets(v, false),
    "elasticache.DeleteCacheSubnetGroup.check" => { lower(v, SUBNET); Ok(()) },
    "elasticache.CreateUser.check" => user::check(v, true),
    "elasticache.ModifyUser.check" => user::check(v, false),
    "elasticache.CreateCacheCluster.check" => cache::cluster(v, true),
    "elasticache.ModifyCacheCluster.check" => cache::cluster(v, false),
    "elasticache.DescribeCacheClusters.check" => {
        v.remove("ShowCacheClustersNotInReplicationGroups");
        identifier(v, CLUSTER, 50, false)?;
        records(v, 100)
    },
    "elasticache.DeleteCacheCluster.check" => snapshot::delete(v, CLUSTER, 50),
    "elasticache.CreateReplicationGroup.check" => cache::group(v, true),
    "elasticache.ModifyReplicationGroup.check" => cache::group(v, false),
    "elasticache.DescribeReplicationGroups.check" => { identifier(v, GROUP, 40, false)?; records(v, 100) },
    "elasticache.DeleteReplicationGroup.check" => snapshot::delete(v, GROUP, 40),
    "elasticache.CreateSnapshot.check" => snapshot::create(v),
    "elasticache.DescribeSnapshots.check" => snapshot::describe(v),
    "elasticache.DeleteSnapshot.check" => snapshot::name(v,"SnapshotName"),
    "elasticache.CreateServerlessCache.check" => cache::serverless(v, true),
    "elasticache.ModifyServerlessCache.check" => cache::serverless(v, false),
    "elasticache.DescribeServerlessCaches.check" => { lower(v, SERVERLESS); Ok(()) },
    "elasticache.DeleteServerlessCache.check" => {
        lower(v, SERVERLESS);
        if v.contains_key("FinalSnapshotName") {
            Err(invalid("No final snapshot can be taken because serverless cache snapshots are not implemented: omit FinalSnapshotName."))
        } else { Ok(()) }
    },
    "elasticache.AddTagsToResource.check" => { resource(v)?; tags(v) },
    "elasticache.RemoveTagsFromResource.check" => resource(v),
    "elasticache.ListTagsForResource.check" => resource(v),
}

pub fn merged(id: &str, document: &mut Fields, supplied: &Fields) -> Result<(), Failure> {
    match id {
        USER_MERGED => {
            if let Some(Raw::String(engine)) = supplied.get("Engine") {
                user::version(document, engine);
            }
            Ok(())
        }
        CLUSTER_MERGED => {
            if supplied.contains_key("Engine") || supplied.contains_key("NumCacheNodes") {
                cache::nodes(document)?;
            }
            Ok(())
        }
        _ => Err(crate::authorize::internal()),
    }
}

fn failure(code: &str, message: impl Into<String>) -> Failure {
    Failure {
        fault: Fault::invalid(message),
        code: Some(code.into()),
        fields: Fields::new(),
    }
}
fn invalid(message: impl Into<String>) -> Failure {
    failure("InvalidParameterValueException", message)
}
fn text(value: Option<&Raw>) -> &str {
    match value {
        Some(Raw::String(s)) => s,
        _ => "",
    }
}
fn string(s: &str) -> Raw {
    Raw::String(s.into())
}
fn lower(input: &mut Fields, key: &str) {
    if let Some(Raw::String(s)) = input.get_mut(key) {
        // Go uses the simple lower-case mapping, independent of context.
        *s = s
            .chars()
            .map(|c| c.to_lowercase().next().unwrap_or(c))
            .collect();
    }
}

fn records(input: &Fields, high: i64) -> Checked {
    if let Some(Raw::Number(s)) = input.get("MaxRecords")
        && let Ok(n) = s.parse::<i64>()
        && !(20..=high).contains(&n)
    {
        return Err(Fault::invalid(format!("MaxRecords must be from 20 to {high}.")).into());
    }
    Ok(())
}

fn resource(input: &Fields) -> Checked {
    static ARN: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^arn:[a-z-]+:elasticache:[a-z0-9-]*:[0-9]{12}:[a-z]+:[^:]+$").unwrap()
    });
    if !ARN.is_match(text(input.get("ResourceName"))) {
        return Err(failure(
            "InvalidARNFault",
            "ResourceName must be the ARN of an ElastiCache resource.",
        ));
    }
    Ok(())
}

fn tags(input: &Fields) -> Checked {
    let Some(Raw::Array(tags)) = input.get("Tags") else {
        return Ok(());
    };
    if tags.len() > 50 {
        return Err(failure(
            "TagQuotaPerResourceExceeded",
            "A resource holds at most 50 tags.",
        ));
    }
    // Go checks all required keys before any lengths or duplicates.
    let mut pairs = Vec::with_capacity(tags.len());
    for tag in tags {
        let Raw::Object(pair) = tag else {
            return Err(crate::authorize::internal());
        };
        let key = text(pair.get("Key"));
        if key.is_empty() || key.get(..4).is_some_and(|s| s.eq_ignore_ascii_case("aws:")) {
            return Err(invalid(
                "Tag keys are required and must not start with aws:.",
            ));
        }
        pairs.push((key, text(pair.get("Value"))));
    }
    let mut seen = BTreeSet::new();
    for (key, value) in pairs {
        if key.chars().count() > 128 || value.chars().count() > 256 {
            return Err(invalid(
                "A tag key is at most 128 characters and a tag value at most 256.",
            ));
        }
        if !seen.insert(key) {
            return Err(invalid(format!("Tag key {key} is listed twice.")));
        }
    }
    Ok(())
}

fn parameters(v: &Fields) -> Checked {
    const FAMILIES: &[&str] = &[
        "memcached1.4",
        "memcached1.5",
        "memcached1.6",
        "redis2.6",
        "redis2.8",
        "redis3.2",
        "redis4.0",
        "redis5.0",
        "redis6.x",
        "redis6.2",
        "redis7",
        "valkey7",
        "valkey8",
    ];
    if !FAMILIES.contains(&text(v.get("CacheParameterGroupFamily"))) {
        return Err(invalid(format!(
            "CacheParameterGroupFamily must be one of {}.",
            FAMILIES.join(", ")
        )));
    }
    tags(v)
}

fn simple(name: &str, max: usize) -> bool {
    (1..=max).contains(&name.len()) && name.bytes().all(|b| b == b'-' || b.is_ascii_alphanumeric())
}
fn validate(name: &str, member: &str, most: usize) -> Checked {
    if !simple(name, most)
        || !name.as_bytes()[0].is_ascii_alphabetic()
        || name.ends_with('-')
        || name.contains("--")
    {
        return Err(invalid(format!(
            "{member} must be 1 to {most} letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens."
        )));
    }
    Ok(())
}
fn identifier(v: &mut Fields, member: &str, most: usize, required: bool) -> Checked {
    if required || v.contains_key(member) {
        validate(text(v.get(member)), member, most)?;
        lower(v, member);
    }
    Ok(())
}

fn network_id(id: &str, prefix: &str) -> bool {
    id.strip_prefix(prefix).is_some_and(|s| {
        matches!(s.len(), 8 | 17)
            && s.bytes()
                .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
    })
}
const BAD_SUBNET: &str = "Subnet IDs look like subnet-0123456789abcdef0.";
const BAD_SECURITY: &str = "Security group IDs look like sg-0123456789abcdef0.";

fn subnets(v: &mut Fields, create: bool) -> Checked {
    if create && !simple(text(v.get(SUBNET)), 255) {
        return Err(invalid(
            "Cache subnet group names are 1 to 255 letters, digits or hyphens.",
        ));
    }
    lower(v, SUBNET);
    if !create && !v.contains_key("SubnetIds") {
        return Ok(());
    }
    let mut seen = BTreeSet::new();
    let mut items = Vec::new();
    if let Some(Raw::Array(ids)) = v.get("SubnetIds") {
        for value in ids {
            let id = text(Some(value));
            if !network_id(id, "subnet-") {
                return Err(failure("InvalidSubnet", BAD_SUBNET));
            }
            if !seen.insert(id) {
                return Err(Fault::invalid(format!("Subnet {id} is listed twice.")).into());
            }
            items.push(Raw::Object(Fields::from([(
                "SubnetIdentifier".into(),
                value.clone(),
            )])));
        }
    }
    if items.is_empty() {
        return Err(Fault::invalid("Specify at least one subnet ID.").into());
    }
    if items.len() > 20 {
        return Err(failure(
            "CacheSubnetQuotaExceededFault",
            "A subnet group holds at most 20 subnets.",
        ));
    }
    v.remove("SubnetIds");
    v.insert("Subnets".into(), Raw::Array(items));
    if create {
        tags(v)?;
    }
    Ok(())
}

/// The Go list evaluator receives the post-check input for both lookup
/// and cursor binding. Keep the model's typed numbers and booleans.
pub(crate) fn list_input(
    input: &mut std::collections::BTreeMap<String, crate::value::Canonical>,
    checked: &Fields,
) {
    input.retain(|key, _| checked.contains_key(key));
    for (key, value) in checked {
        if let Raw::String(s) = value {
            input.insert(key.clone(), crate::value::Canonical::String(s.clone()));
        }
    }
}
