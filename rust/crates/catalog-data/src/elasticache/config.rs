//! Cache settings after the operation-specific refusal checks.
//! The caller retains ownership of unsupported inputs and tag validation.
use super::{Failure, Fields, Raw, fault, rules, string, text};
type Checked = Result<(), Failure>;
const BAD_SECURITY: &str = "Security group IDs look like sg-0123456789abcdef0.";
const BAD_SUBNET: &str = "Subnet IDs look like subnet-0123456789abcdef0.";
fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "InvalidParameterValueException", message)
}
fn lower(input: &mut Fields, key: &str) {
    if let Some(Raw::String(s)) = input.get_mut(key) {
        *s = s
            .chars()
            .map(|c| c.to_lowercase().next().unwrap_or(c))
            .collect();
    }
}
fn identifier(v: &mut Fields, member: &str, max: usize, create: bool) -> Checked {
    if create || v.contains_key(member) {
        if !rules::identifier(text(v.get(member)), max) {
            return Err(invalid(format!(
                "{member} must be 1 to {max} letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens."
            )));
        }
        lower(v, member);
    }
    Ok(())
}

const ENGINES: &[&str] = &["memcached", "redis", "valkey"];

fn engine(v: &Fields, allowed: &[&str]) -> Checked {
    if let Some(Raw::String(s)) = v.get("Engine")
        && !allowed.contains(&s.as_str())
    {
        return Err(invalid(format!(
            "Engine must be one of {}.",
            allowed.join(", ")
        )));
    }
    Ok(())
}

pub fn nodes(v: &Fields) -> Checked {
    if let Some(Raw::Number(value)) = v.get("NumCacheNodes")
        && let Ok(n) = value.parse::<f64>()
        && !rules::valid_nodes(text(v.get("Engine")), n)
    {
        return Err(invalid(
            "NumCacheNodes must be 1 for redis and valkey and from 1 to 40 for memcached.",
        ));
    }
    Ok(())
}

fn references(v: &mut Fields) -> Checked {
    if let Some(Raw::String(name)) = v.get("CacheParameterGroupName") {
        if !rules::parameter_group(name) {
            return Err(invalid(
                "CacheParameterGroupName is not a valid group name.",
            ));
        }
        let group = Fields::from([
            (
                "CacheParameterGroupName".into(),
                Raw::String(name.to_ascii_lowercase()),
            ),
            ("ParameterApplyStatus".into(), string("in-sync")),
            ("CacheNodeIdsToReboot".into(), Raw::Array(vec![])),
        ]);
        v.remove("CacheParameterGroupName");
        v.insert("CacheParameterGroup".into(), Raw::Object(group));
    }
    lower(v, "CacheSubnetGroupName");
    if let Some(Raw::String(topic)) = v.get("NotificationTopicArn") {
        if !rules::topic_arn(topic) {
            return Err(invalid(
                "NotificationTopicArn must be the ARN of an SNS topic.",
            ));
        }
        let config = Fields::from([
            ("TopicArn".into(), string(topic)),
            ("TopicStatus".into(), string("active")),
        ]);
        v.remove("NotificationTopicArn");
        v.insert("NotificationConfiguration".into(), Raw::Object(config));
    }
    if let Some(Raw::Array(ids)) = v.get("SecurityGroupIds") {
        let mut groups = Vec::with_capacity(ids.len());
        for value in ids {
            if !rules::network_id(text(Some(value)), "sg-") {
                return Err(invalid(BAD_SECURITY));
            }
            groups.push(Raw::Object(Fields::from([
                ("SecurityGroupId".into(), value.clone()),
                ("Status".into(), string("active")),
            ])));
        }
        v.remove("SecurityGroupIds");
        v.insert("SecurityGroups".into(), Raw::Array(groups));
    }
    Ok(())
}

pub fn cluster(v: &mut Fields, create: bool) -> Checked {
    identifier(v, "CacheClusterId", 50, create)?;
    engine(v, ENGINES)?;
    nodes(v)?;
    references(v)
}
pub fn group(v: &mut Fields, create: bool) -> Checked {
    identifier(v, "ReplicationGroupId", 40, create)?;
    engine(v, &["redis", "valkey"])?;
    for (request, stored) in [
        ("AutomaticFailoverEnabled", "AutomaticFailover"),
        ("MultiAZEnabled", "MultiAZ"),
        ("DataTieringEnabled", "DataTiering"),
    ] {
        if let Some(Raw::Bool(value)) = v.get(request) {
            let state = if *value { "enabled" } else { "disabled" };
            v.remove(request);
            v.insert(stored.into(), string(state));
        }
    }
    Ok(())
}
pub fn serverless(v: &mut Fields, create: bool) -> Checked {
    if create {
        identifier(v, "ServerlessCacheName", 40, true)?;
    } else {
        lower(v, "ServerlessCacheName");
    }
    for (member, prefix, error) in [
        ("SubnetIds", "subnet-", BAD_SUBNET),
        ("SecurityGroupIds", "sg-", BAD_SECURITY),
    ] {
        if let Some(Raw::Array(ids)) = v.get(member)
            && ids
                .iter()
                .any(|id| !rules::network_id(text(Some(id)), prefix))
        {
            return Err(invalid(error));
        }
    }
    if let Some(Raw::String(time)) = v.get("DailySnapshotTime")
        && !rules::snapshot_time(time)
    {
        return Err(invalid(
            "DailySnapshotTime must be a time of day such as 05:00.",
        ));
    }
    engine(v, ENGINES)
}

#[test]
fn merged_node_count_uses_the_stored_engine() {
    let mut doc = Fields::from([
        ("Engine".into(), string("memcached")),
        ("NumCacheNodes".into(), Raw::Number("40".into())),
    ]);
    nodes(&doc).unwrap();
    doc.insert("Engine".into(), string("valkey"));
    assert_eq!(
        nodes(&doc).unwrap_err().code.as_deref(),
        Some("InvalidParameterValueException")
    );
    doc.insert("NumCacheNodes".into(), Raw::Number("1".into()));
    nodes(&doc).unwrap();
}
