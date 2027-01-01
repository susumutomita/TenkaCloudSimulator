use super::*;

// Unlike the source identifiers, snapshot names retain their original case.
pub(super) fn name(input: &Fields, member: &str) -> Checked {
    if let Some(Raw::String(s)) = input.get(member) {
        validate(s, member, 255)?;
    }
    Ok(())
}

fn selectors(v: &mut Fields) -> Checked {
    identifier(v, CLUSTER, 50, false)?;
    identifier(v, GROUP, 40, false)?;
    name(v, "SnapshotName")
}

pub(super) fn create(v: &mut Fields) -> Checked {
    if v.contains_key(CLUSTER) == v.contains_key(GROUP) {
        return Err(failure(
            COMBINATION,
            "Specify exactly one of CacheClusterId and ReplicationGroupId.",
        ));
    }
    if v.contains_key("KmsKeyId") {
        return Err(invalid(
            "KmsKeyId is not supported by the simulator: a snapshot holds no data to encrypt and no key is checked.",
        ));
    }
    selectors(v)?;
    tags(v)
}

pub(super) fn describe(v: &mut Fields) -> Checked {
    if let Some(Raw::Bool(show)) = v.get("ShowNodeGroupConfig") {
        if *show {
            return Err(invalid(
                "ShowNodeGroupConfig is not supported: no node group exists in the simulator.",
            ));
        }
        v.remove("ShowNodeGroupConfig");
    }
    if let Some(Raw::String(source)) = v.get_mut("SnapshotSource") {
        *source = match source.as_str() {
            "user" => "manual",
            "system" => "automated",
            _ => return Err(invalid("SnapshotSource must be user or system.")),
        }
        .into();
    }
    selectors(v)?;
    records(v, 50)
}

pub(super) fn delete(v: &mut Fields, member: &str, most: usize) -> Checked {
    identifier(v, member, most, false)?;
    if matches!(v.get("RetainPrimaryCluster"), Some(Raw::Bool(true))) {
        return Err(invalid(
            "RetainPrimaryCluster true is not supported: a replication group has no primary cluster to retain in the simulator.",
        ));
    }
    name(v, "FinalSnapshotIdentifier")
}
