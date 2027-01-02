//! RDS declaration sites and typed request validation. Operation names here
//! are the Query Action names, without the service or callback suffix.
use super::{checks, events, instance, parameters, snapshots};
use crate::{
    dispatch::Fields,
    raw::{Fault, Raw},
    value::Failure,
};

/// Includes non-input hooks. The table dispatcher must also install the
/// corresponding authorization, record, projection and runtime handlers.
pub const SITES: &[&str] = &[
    "rds.CreateDBSubnetGroup.check",
    "rds.DescribeDBSubnetGroups.check",
    "rds.ModifyDBSubnetGroup.check",
    "rds.DeleteDBSubnetGroup.check",
    "rds.CreateDBParameterGroup.check",
    "rds.DescribeDBParameterGroups.check",
    "rds.DeleteDBParameterGroup.check",
    "rds.ModifyDBParameterGroup.check",
    "rds.ModifyDBParameterGroup.handle",
    "rds.ResetDBParameterGroup.check",
    "rds.ResetDBParameterGroup.handle",
    "rds.DescribeDBParameters.check",
    "rds.DescribeDBParameters.handle",
    "rds.CreateDBClusterParameterGroup.check",
    "rds.DescribeDBClusterParameterGroups.check",
    "rds.DeleteDBClusterParameterGroup.check",
    "rds.CreateOptionGroup.check",
    "rds.DescribeOptionGroups.check",
    "rds.RestoreDBInstanceFromDBSnapshot.authorizeEach",
    "rds.RestoreDBInstanceFromDBSnapshot.check",
    "rds.RestoreDBInstanceFromDBSnapshot.record",
    "rds.CreateDBInstance.check",
    "rds.DescribeDBInstances.check",
    "rds.StopDBInstance.authorizeEach",
    "rds.StopDBInstance.check",
    "rds.StopDBInstance.guard",
    "rds.StopDBInstance.record",
    "rds.StartDBInstance.check",
    "rds.StartDBInstance.guard",
    "rds.StartDBInstance.record",
    "rds.RebootDBInstance.check",
    "rds.RebootDBInstance.guard",
    "rds.RebootDBInstance.record",
    "rds.ModifyDBInstance.check",
    "rds.ModifyDBInstance.guard",
    "rds.ModifyDBInstance.merged",
    "rds.ModifyDBInstance.record",
    "rds.DeleteDBInstance.check",
    "rds.DeleteDBInstance.checkInUse",
    "rds.DeleteDBInstance.guard",
    "rds.DeleteDBInstance.record",
    "rds.CopyDBSnapshot.authorizeEach",
    "rds.CopyDBSnapshot.check",
    "rds.CopyDBSnapshot.record",
    "rds.CreateDBSnapshot.authorizeEach",
    "rds.CreateDBSnapshot.check",
    "rds.CreateDBSnapshot.record",
    "rds.DescribeDBSnapshots.check",
    "rds.DeleteDBSnapshot.check",
    "rds.DeleteDBSnapshot.guard",
    "rds.RestoreDBClusterFromSnapshot.authorizeEach",
    "rds.RestoreDBClusterFromSnapshot.check",
    "rds.RestoreDBClusterFromSnapshot.record",
    "rds.RestoreDBClusterToPointInTime.authorizeEach",
    "rds.RestoreDBClusterToPointInTime.check",
    "rds.RestoreDBClusterToPointInTime.record",
    "rds.CreateDBCluster.check",
    "rds.DescribeDBClusters.check",
    "rds.ModifyDBCluster.check",
    "rds.DeleteDBCluster.check",
    "rds.DeleteDBCluster.checkInUse",
    "rds.DeleteDBCluster.handle",
    "rds.StartDBCluster.check",
    "rds.StartDBCluster.handle",
    "rds.StopDBCluster.check",
    "rds.StopDBCluster.handle",
    "rds.CopyDBClusterSnapshot.authorizeEach",
    "rds.CopyDBClusterSnapshot.check",
    "rds.CopyDBClusterSnapshot.record",
    "rds.CreateDBClusterSnapshot.authorizeEach",
    "rds.CreateDBClusterSnapshot.check",
    "rds.CreateDBClusterSnapshot.record",
    "rds.DescribeDBClusterSnapshots.check",
    "rds.DeleteDBClusterSnapshot.check",
    "rds.DeleteDBClusterSnapshot.checkInUse",
    "rds.DeleteDBClusterSnapshot.record",
    "rds.DescribeEvents.check",
    "rds.DescribeEvents.handle",
    "rds.AddTagsToResource.check",
    "rds.ListTagsForResource.check",
    "rds.ports",
    "rds.Resources.dbInstance.at",
    "rds.Resources.dbInstance.projectResponse",
    "rds.Resources.dbSnapshot.at",
];

const CLUSTER: &str = "DBClusterIdentifier";
const SNAPSHOT: &str = "DBClusterSnapshotIdentifier";
const FINAL: &str = "FinalDBSnapshotIdentifier";

fn snapshot_name(d: &mut Fields, key: &str, most: usize) -> Result<(), Failure> {
    if let Some(Raw::String(name)) = d.get_mut(key) {
        if !checks::groups::name(name, most, "") || name.ends_with('-') || name.contains("--") {
            return Err(Fault::invalid(format!("{key} must be 1 to {most} letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens.")).into());
        }
        name.make_ascii_lowercase();
    }
    Ok(())
}

fn delete_cluster(d: &mut Fields) -> Result<(), Failure> {
    checks::lower(d, CLUSTER);
    snapshot_name(d, FINAL, 255)?;
    // Unlike DeleteDBInstance, an omitted flag here is false.
    match (
        d.get("SkipFinalSnapshot") == Some(&Raw::Bool(true)),
        d.contains_key(FINAL),
    ) {
        (true, true) => Err(Fault::invalid(
            "FinalDBSnapshotIdentifier cannot be combined with SkipFinalSnapshot true.",
        )
        .into()),
        (false, false) => Err(Fault::invalid(
            "SkipFinalSnapshot is false, so FinalDBSnapshotIdentifier is required.",
        )
        .into()),
        _ => Ok(()),
    }
}

fn describe_snapshots(d: &mut Fields) -> Result<(), Failure> {
    checks::describe(d, SNAPSHOT)?;
    checks::lower(d, CLUSTER);
    if d.contains_key(CLUSTER) && d.contains_key(SNAPSHOT) {
        return Err(Fault::invalid(
            "DBClusterIdentifier can't be used with DBClusterSnapshotIdentifier.",
        )
        .into());
    }
    if let Some(Raw::String(kind)) = d.get("SnapshotType")
        && !matches!(kind.as_str(), "automated" | "manual" | "shared" | "public")
    {
        return Err(Fault::invalid(
            "SnapshotType must be one of automated, manual, shared, public.",
        )
        .into());
    }
    Ok(())
}

pub fn check(op: &str, d: &mut Fields) -> Result<(), Failure> {
    // The filter wrapper precedes all operation-specific checks. The common
    // DescribeDBInstances and DescribeDBClusters paths do this in checks::apply.
    if matches!(
        op,
        "DescribeDBParameters" | "DescribeDBSnapshots" | "DescribeDBClusterSnapshots"
    ) {
        checks::filters(op, d)?;
    }
    match op {
        "DescribeEvents" => events::check(op, d),
        "ModifyDBParameterGroup" | "ResetDBParameterGroup" | "DescribeDBParameters" => {
            parameters::check(op, d)
        }
        "RestoreDBInstanceFromDBSnapshot"
        | "StopDBInstance"
        | "StartDBInstance"
        | "RebootDBInstance"
        | "DeleteDBInstance"
        | "CopyDBSnapshot"
        | "CreateDBSnapshot"
        | "DescribeDBSnapshots"
        | "DeleteDBSnapshot" => instance::check(op, d),
        "CopyDBClusterSnapshot"
        | "RestoreDBClusterFromSnapshot"
        | "RestoreDBClusterToPointInTime" => snapshots::check(op, d),
        "CreateDBClusterSnapshot" => {
            snapshot_name(d, SNAPSHOT, 63)?;
            checks::lower(d, CLUSTER);
            checks::tags(d)
        }
        "DescribeDBClusterSnapshots" => describe_snapshots(d),
        "DeleteDBCluster" => delete_cluster(d),
        _ => checks::apply(op, d),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::raw::json_object;

    #[test]
    fn declared_callbacks_are_unique_and_every_input_hook_dispatches() {
        let declared: serde_json::Value =
            serde_json::from_str(include_str!("../../../../generated/catalog/rds.json")).unwrap();
        let mut sites = std::collections::BTreeSet::new();
        for item in declared["Ops"]
            .as_array()
            .unwrap()
            .iter()
            .chain(declared["Resources"].as_array().unwrap())
            .chain([&declared])
        {
            for site in item
                .as_object()
                .unwrap()
                .values()
                .filter_map(|v| v.as_str())
                .filter(|s| s.starts_with("rds."))
            {
                assert!(sites.insert(site));
                if let Some(op) = site.strip_prefix("rds.").unwrap().strip_suffix(".check")
                    && let Err(failure) = check(op, &mut Fields::new())
                {
                    assert_eq!(failure.fault.kind, "validation", "{op}");
                }
            }
        }
        assert_eq!(sites.len(), SITES.len());
        assert_eq!(sites, SITES.iter().copied().collect());
        assert_eq!(
            check("Unknown", &mut Fields::new()).unwrap_err().fault.kind,
            "internal"
        );
    }

    #[test]
    fn filters_precede_other_describe_errors() {
        for op in [
            "DescribeDBParameters",
            "DescribeDBSnapshots",
            "DescribeDBClusterSnapshots",
        ] {
            let mut input=json_object(br#"{"Filters":[{"Name":"bad"}],"Source":"system","MaxRecords":3,"SnapshotType":"invalid"}"#).unwrap();
            let error = check(op, &mut input).unwrap_err();
            assert!(error.fault.message.starts_with("The filter"), "{op}");
            input.insert("Filters".into(), Raw::Array(Vec::new()));
            assert!(
                !check(op, &mut input)
                    .unwrap_err()
                    .fault
                    .message
                    .starts_with("The filter")
            );
        }
    }

    #[test]
    fn cluster_and_instance_snapshot_types_and_names_are_distinct() {
        let mut input = json_object(br#"{"SnapshotType":"awsbackup"}"#).unwrap();
        check("DescribeDBSnapshots", &mut input).unwrap();
        assert_eq!(
            check("DescribeDBClusterSnapshots", &mut input)
                .unwrap_err()
                .fault
                .message,
            "SnapshotType must be one of automated, manual, shared, public."
        );
        let mut input = json_object(
            br#"{"DBClusterIdentifier":"Source","DBClusterSnapshotIdentifier":"Snap-1"}"#,
        )
        .unwrap();
        check("CreateDBClusterSnapshot", &mut input).unwrap();
        assert_eq!(input[CLUSTER], Raw::String("source".into()));
        assert_eq!(input[SNAPSHOT], Raw::String("snap-1".into()));
        assert!(check("DescribeDBClusterSnapshots", &mut input).is_err());
        for name in ["0snap", "a--b", "snap-", &"a".repeat(64)] {
            input.insert(SNAPSHOT.into(), Raw::String(name.into()));
            assert!(check("CreateDBClusterSnapshot", &mut input).is_err());
        }
    }

    #[test]
    fn final_snapshot_defaults_to_required_and_supports_long_names() {
        let mut input = Fields::new();
        assert!(check("DeleteDBCluster", &mut input).is_err());
        input.insert(FINAL.into(), Raw::String("A".repeat(255)));
        check("DeleteDBCluster", &mut input).unwrap();
        assert_eq!(input[FINAL], Raw::String("a".repeat(255)));
        input.insert("SkipFinalSnapshot".into(), Raw::Bool(true));
        assert!(check("DeleteDBCluster", &mut input).is_err());
        input.insert(FINAL.into(), Raw::String("A".repeat(256)));
        assert!(
            check("DeleteDBCluster", &mut input)
                .unwrap_err()
                .fault
                .message
                .contains("255")
        );
        input.remove(FINAL);
        check("DeleteDBCluster", &mut input).unwrap();
    }
}
