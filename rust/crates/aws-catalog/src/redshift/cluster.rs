use super::*;
use regex::Regex;
use std::sync::LazyLock;

pub(super) fn omit(v: &Fields, keys: &[&str], reason: &str) -> Checked {
    for &key in keys {
        if v.contains_key(key) {
            return Err(invalid(format!("{key} {reason}")));
        }
    }
    Ok(())
}

fn refuse(v: &Fields) -> Checked {
    omit(
        v,
        &[
            "MasterUserPassword",
            "ManageMasterPassword",
            "MasterPasswordSecretKmsKeyId",
        ],
        "is not accepted: the simulator never stores passwords, tokens or secrets. Omit it and create the record without one.",
    )?;
    omit(
        v,
        &["Port", "ElasticIp"],
        "configures a network address or listener. None exists in the simulator, so it is not stored.",
    )?;
    omit(
        v,
        &[
            "ClusterSecurityGroups",
            "HsmClientCertificateIdentifier",
            "HsmConfigurationIdentifier",
            "SnapshotScheduleIdentifier",
            "AdditionalInfo",
            "LoadSampleData",
            "RedshiftIdcApplicationArn",
            "CatalogName",
            "AvailabilityZoneRelocation",
            "AquaConfigurationStatus",
            "NewClusterIdentifier",
        ],
        "is not supported by the simulator: it needs a resource or behavior the stored cluster does not provide.",
    )
}

fn identity(v: &Fields) -> Checked {
    let id = text(v.get(ID));
    if !name(id, 63) || id.bytes().any(|b| b.is_ascii_uppercase()) {
        return Err(invalid(
            "ClusterIdentifier must be 1 to 63 lowercase letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens.",
        ));
    }
    login(v, "MasterUsername", "DBName")
}

pub(super) fn login(v: &Fields, user_key: &str, db_key: &str) -> Checked {
    static USER: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[a-z][a-z0-9_+.@-]{0,127}$").unwrap());
    static DB: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"^[a-z0-9]{1,64}$").unwrap());
    if let Some(Raw::String(user)) = v.get(user_key)
        && (user == "public" || !USER.is_match(user))
    {
        return Err(invalid(format!(
            "{user_key} must be 1 to 128 lowercase letters, digits or _+.@- characters, start with a letter and not be public.",
        )));
    }
    if let Some(Raw::String(db)) = v.get(db_key)
        && !DB.is_match(db)
    {
        return Err(invalid(format!(
            "{db_key} must be 1 to 64 lowercase letters or digits.",
        )));
    }
    Ok(())
}

fn nodes(v: &mut Fields, create: bool) -> Checked {
    let n = number(v, "NumberOfNodes");
    let kind = v.remove("ClusterType");
    if !create && (kind.is_some() || n.is_some()) && !v.contains_key("NodeType") {
        return Err(invalid(
            "NodeType is required together with a new ClusterType or NumberOfNodes.",
        ));
    }
    if n.is_some_and(|x| !(1..=100).contains(&x)) {
        return Err(invalid("NumberOfNodes must be from 1 to 100."));
    }
    match kind.as_ref().map(|s| text(Some(s))) {
        Some("single-node") if n.is_some_and(|x| x != 1) => {
            return Err(invalid("A single-node cluster has one node."));
        }
        Some("multi-node") if n.is_none() => {
            return Err(invalid(
                "NumberOfNodes is required for a multi-node cluster.",
            ));
        }
        Some("single-node" | "multi-node") | None => {}
        _ => return Err(invalid("ClusterType must be multi-node or single-node.")),
    }
    if n.is_none() && (create || kind.is_some()) {
        v.insert("NumberOfNodes".into(), Raw::Number("1".into()));
    }
    Ok(())
}

fn settings(v: &Fields) -> Checked {
    if number(v, "AutomatedSnapshotRetentionPeriod").is_some_and(|x| !(0..=35).contains(&x)) {
        return Err(invalid(
            "AutomatedSnapshotRetentionPeriod must be from 0 to 35.",
        ));
    }
    if number(v, "ManualSnapshotRetentionPeriod")
        .is_some_and(|x| x != -1 && !(1..=3653).contains(&x))
    {
        return Err(invalid(
            "ManualSnapshotRetentionPeriod must be -1 or from 1 to 3653.",
        ));
    }
    if let Some(Raw::String(kind)) = v.get("IpAddressType")
        && !matches!(kind.as_str(), "ipv4" | "dualstack")
    {
        return Err(invalid("IpAddressType must be ipv4 or dualstack."));
    }
    Ok(())
}

fn member(k: &str, id: Raw, status: &str, value: &str) -> Raw {
    Raw::Object(Fields::from([
        (k.into(), id),
        (status.into(), string(value)),
    ]))
}

pub(super) fn role(arn: &str) -> bool {
    static ROLE: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"^arn:aws:iam::[0-9]{12}:role/[A-Za-z0-9+=,.@_/-]{1,512}$").unwrap()
    });
    ROLE.is_match(arn)
}

fn references(v: &mut Fields) -> Checked {
    static PARAM_NAME: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[A-Za-z][A-Za-z0-9.:-]{0,254}$").unwrap());
    lower(v, SUBNET);
    if let Some(Raw::String(s)) = v.remove("ClusterParameterGroupName") {
        if !PARAM_NAME.is_match(&s) {
            return Err(invalid(
                "ClusterParameterGroupName is not a valid group name.",
            ));
        }
        v.insert(
            "ClusterParameterGroups".into(),
            Raw::Array(vec![member(
                PARAM,
                Raw::String(s.to_ascii_lowercase()),
                "ParameterApplyStatus",
                "in-sync",
            )]),
        );
    }
    if let Some(Raw::Array(ids)) = v.remove("VpcSecurityGroupIds") {
        let mut groups = Vec::new();
        for id in ids {
            if !network(text(Some(&id)), "sg-") {
                return Err(invalid(
                    "Security group IDs look like sg-0123456789abcdef0.",
                ));
            }
            groups.push(member("VpcSecurityGroupId", id, "Status", "active"));
        }
        v.insert("VpcSecurityGroups".into(), Raw::Array(groups));
    }
    if let Some(Raw::Array(roles)) = v.remove("IamRoles") {
        if roles.len() > 10 {
            return Err(invalid("A cluster has at most 10 IAM roles."));
        }
        let mut items = Vec::new();
        for arn in roles {
            if !role(text(Some(&arn))) {
                return Err(invalid("IamRoles must be IAM role ARNs."));
            }
            items.push(member("IamRoleArn", arn, "ApplyStatus", "in-sync"));
        }
        v.insert("IamRoles".into(), Raw::Array(items));
    }
    if let Some(Raw::Bool(enabled)) = v.get("MultiAZ") {
        v.insert(
            "MultiAZ".into(),
            string(if *enabled { "Enabled" } else { "Disabled" }),
        );
    }
    Ok(())
}
pub(super) fn configure(v: &mut Fields, create: bool) -> Checked {
    refuse(v)?;
    if create {
        identity(v)?;
    } else {
        lower(v, ID);
    }
    nodes(v, create)?;
    settings(v)?;
    references(v)?;
    if create {
        tags(v)?;
    }
    Ok(())
}
pub(super) fn delete(v: &mut Fields) -> Checked {
    lower(v, ID);
    for k in [
        "FinalClusterSnapshotIdentifier",
        "FinalClusterSnapshotRetentionPeriod",
    ] {
        if v.contains_key(k) {
            return Err(invalid(format!(
                "No snapshot can be taken because the simulator has no snapshots: omit {k} and set SkipFinalClusterSnapshot to true."
            )));
        }
    }
    if v.get("SkipFinalClusterSnapshot") != Some(&Raw::Bool(true)) {
        return Err(invalid(
            "SkipFinalClusterSnapshot must be true: the simulator cannot take a final snapshot.",
        ));
    }
    Ok(())
}
