use super::*;
fn names(op: &str) -> Option<&'static [&'static str]> {
    Some(match op {
        "DescribeDBParameters" => &["parameter-name"],
        "DescribeDBInstances" => &[
            "db-cluster-id",
            "db-instance-id",
            "dbi-resource-id",
            "engine",
        ],
        "DescribeDBSnapshots" => &[
            "db-instance-id",
            "db-snapshot-id",
            "dbi-resource-id",
            "snapshot-type",
            "engine",
        ],
        "DescribeDBClusters" => &["db-cluster-id", "engine"],
        "DescribeDBClusterSnapshots" => &[
            "db-cluster-id",
            "db-cluster-snapshot-id",
            "snapshot-type",
            "engine",
        ],
        _ => return None,
    })
}
pub fn filters(op: &str, input: &mut Fields) -> Check {
    let names = names(op).ok_or_else(crate::authorize::internal)?;
    for item in array(input, "Filters") {
        let name = match item {
            Raw::Object(filter) => text(filter, "Name").unwrap_or_default(),
            _ => "",
        };
        if !names.contains(&name) {
            return Err(invalid(format!(
                "The filter {} is not supported: the simulator serves {} for this operation.",
                crate::handover::quote(name),
                names.join(", ")
            )));
        }
        if !matches!(item,Raw::Object(filter) if !array(filter,"Values").is_empty()) {
            return Err(invalid(format!(
                "The filter {name} needs at least one value."
            )));
        }
    }
    Ok(())
}
fn member(name: &str) -> Option<(&'static str, Option<&'static str>)> {
    Some(match name {
        "db-cluster-id" => ("DBClusterIdentifier", Some("dbCluster")),
        "db-cluster-snapshot-id" => ("DBClusterSnapshotIdentifier", None),
        "db-instance-id" => ("DBInstanceIdentifier", Some("dbInstance")),
        "db-snapshot-id" => ("DBSnapshotIdentifier", None),
        "dbi-resource-id" => ("DbiResourceId", None),
        "engine" => ("Engine", None),
        "parameter-name" => ("ParameterName", None),
        "snapshot-type" => ("SnapshotType", None),
        _ => return None,
    })
}
pub fn selects_in(input: &Fields, document: &Fields, arn: impl Fn(&str, &str) -> String) -> bool {
    array(input, "Filters").iter().all(|item| {
        let Raw::Object(filter) = item else {
            return false;
        };
        let Some((key, kind)) = text(filter, "Name").and_then(member) else {
            return false;
        };
        let Some(stored) = text(document, key) else {
            return false;
        };
        let target = kind.map(|kind| arn(kind, stored)).filter(|s| !s.is_empty());
        array(filter, "Values")
            .iter()
            .any(|value| matches!(value,Raw::String(v) if v==stored || target.as_ref()==Some(v)))
    })
}
pub fn selects(input: &Fields, document: &Fields) -> bool {
    selects_in(input, document, |kind, id| {
        let prefix = [
            "DBInstanceArn",
            "DBClusterArn",
            "DBSnapshotArn",
            "DBClusterSnapshotArn",
        ]
        .iter()
        .find_map(|key| {
            let value = text(document, key)?;
            let tail = value.splitn(6, ':').nth(5)?;
            value.strip_suffix(tail)
        });
        let Some(prefix) = prefix else {
            return String::new();
        };
        let resource = if kind == "dbInstance" {
            "db"
        } else {
            "cluster"
        };
        format!("{prefix}{resource}:{id}")
    })
}
