use super::*;

const ENGINES: &[&str] = &["memcached", "redis", "valkey"];

fn refuse(v: &Fields, unsupported: &[&str]) -> Checked {
    for member in ["AuthToken", "AuthTokenUpdateStrategy"] {
        if v.contains_key(member) {
            return Err(invalid(format!(
                "The simulator never stores passwords, tokens or secrets: omit {member} and create the record without one."
            )));
        }
    }
    if v.contains_key("Port") {
        return Err(invalid(
            "The operating system chooses the local port of a cache: omit Port and read the endpoint from the Describe operation.",
        ));
    }
    for &member in unsupported {
        if v.contains_key(member) {
            return Err(invalid(format!(
                "{member} is not supported by the simulator: it needs a resource or behavior the stored record does not provide."
            )));
        }
    }
    Ok(())
}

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

pub(super) fn nodes(v: &Fields) -> Checked {
    if let Some(Raw::Number(value)) = v.get("NumCacheNodes")
        && let Ok(n) = value.parse::<f64>()
    {
        let max = if matches!(text(v.get("Engine")), "redis" | "valkey") {
            1.0
        } else {
            40.0
        };
        if !(1.0..=max).contains(&n) || n.fract() != 0.0 {
            return Err(invalid(
                "NumCacheNodes must be 1 for redis and valkey and from 1 to 40 for memcached.",
            ));
        }
    }
    Ok(())
}

fn references(v: &mut Fields) -> Checked {
    static REFERENCE: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[A-Za-z][A-Za-z0-9.:-]{0,254}$").unwrap());
    static TOPIC: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^arn:aws:sns:[a-z0-9-]+:[0-9]{12}:[A-Za-z0-9_-]{1,256}$").unwrap()
    });
    if let Some(Raw::String(name)) = v.get("CacheParameterGroupName") {
        if !REFERENCE.is_match(name) {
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
    lower(v, SUBNET);
    if let Some(Raw::String(topic)) = v.get("NotificationTopicArn") {
        if !TOPIC.is_match(topic) {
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
            if !network_id(text(Some(value)), "sg-") {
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

pub(super) fn cluster(v: &mut Fields, create: bool) -> Checked {
    refuse(
        v,
        if create {
            &[
                "CacheSecurityGroupNames",
                "ReplicationGroupId",
                "LogDeliveryConfigurations",
                "PreferredOutpostArn",
                "NotificationTopicStatus",
            ]
        } else {
            &[
                "CacheSecurityGroupNames",
                "LogDeliveryConfigurations",
                "NotificationTopicStatus",
            ]
        },
    )?;
    identifier(v, CLUSTER, 50, create)?;
    engine(v, ENGINES)?;
    nodes(v)?;
    references(v)?;
    if create {
        tags(v)?;
    }
    Ok(())
}

pub(super) fn group(v: &mut Fields, create: bool) -> Checked {
    refuse(
        v,
        if create {
            &[
                "UserGroupIds",
                "LogDeliveryConfigurations",
                "GlobalReplicationGroupId",
                "PrimaryClusterId",
                "CacheSecurityGroupNames",
            ]
        } else {
            &[
                "UserGroupIdsToAdd",
                "UserGroupIdsToRemove",
                "RemoveUserGroups",
                "LogDeliveryConfigurations",
                "CacheSecurityGroupNames",
                "NotificationTopicStatus",
            ]
        },
    )?;
    identifier(v, GROUP, 40, create)?;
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
    if create {
        tags(v)?;
    }
    Ok(())
}

pub(super) fn serverless(v: &mut Fields, create: bool) -> Checked {
    static TIME: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^(?:[01][0-9]|2[0-3]):[0-5][0-9]$").unwrap());
    if create {
        refuse(v, &["UserGroupId", "SnapshotArnsToRestore"])?;
        identifier(v, SERVERLESS, 40, true)?;
    } else {
        refuse(v, &["UserGroupId", "RemoveUserGroup"])?;
        lower(v, SERVERLESS);
    }
    for (member, prefix, error) in [
        ("SubnetIds", "subnet-", BAD_SUBNET),
        ("SecurityGroupIds", "sg-", BAD_SECURITY),
    ] {
        if let Some(Raw::Array(ids)) = v.get(member)
            && ids.iter().any(|id| !network_id(text(Some(id)), prefix))
        {
            return Err(invalid(error));
        }
    }
    if let Some(Raw::String(time)) = v.get("DailySnapshotTime")
        && !TIME.is_match(time)
    {
        return Err(invalid(
            "DailySnapshotTime must be a time of day such as 05:00.",
        ));
    }
    engine(v, ENGINES)?;
    if create {
        tags(v)?;
    }
    Ok(())
}
