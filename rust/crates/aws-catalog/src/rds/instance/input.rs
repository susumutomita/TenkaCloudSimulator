use super::*;

fn snapshot_name(d: &mut Fields, key: &str) -> std::result::Result<(), Failure> {
    let Some(Raw::String(s)) = d.get_mut(key) else {
        return Ok(());
    };
    if !s.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        || s.len() > 255
        || s.ends_with('-')
        || s.contains("--")
        || !s.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
    {
        return Err(invalid(format!(
            "{key} must be 1 to 255 letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens."
        )));
    }
    s.make_ascii_lowercase();
    Ok(())
}
fn refuse(d: &Fields, msg: &str, keys: &[&str]) -> std::result::Result<(), Failure> {
    if let Some(key) = keys.iter().find(|&&k| d.contains_key(k)) {
        return Err(fail(
            "validation",
            "InvalidParameterValue",
            format!("{key}: {msg}"),
        ));
    }
    Ok(())
}

pub fn check(op: &str, d: &mut Fields) -> std::result::Result<(), Failure> {
    match op {
        "StopDBInstance" => {
            checks::lower(d, INSTANCE);
            snapshot_name(d, SNAPSHOT)?;
        }
        "StartDBInstance" => checks::lower(d, INSTANCE),
        "DeleteDBInstance" => {
            checks::lower(d, INSTANCE);
            snapshot_name(d, FINAL)?;
            match (d.get("SkipFinalSnapshot"), d.contains_key(FINAL)) {
                (Some(Raw::Bool(true)), true) => {
                    return Err(invalid(
                        "FinalDBSnapshotIdentifier cannot be combined with SkipFinalSnapshot true.",
                    ));
                }
                (Some(Raw::Bool(false)), false) => {
                    return Err(invalid(
                        "SkipFinalSnapshot is false, so FinalDBSnapshotIdentifier is required.",
                    ));
                }
                _ => (),
            }
        }
        "RebootDBInstance" => {
            checks::lower(d, INSTANCE);
            if enabled(d, "ForceFailover") {
                return Err(invalid(
                    "ForceFailover needs a standby in another Availability Zone, which no simulated DB instance has.",
                ));
            }
        }
        "CreateDBSnapshot" => {
            checks::lower(d, INSTANCE);
            snapshot_name(d, SNAPSHOT)?;
            checks::tags(d)?;
        }
        "DeleteDBSnapshot" => checks::lower(d, SNAPSHOT),
        "CopyDBSnapshot" => {
            refuse(
                d,
                "the simulator copies a DB snapshot only within its Region and account, with its encryption and option group.",
                &[
                    "KmsKeyId",
                    "PreSignedUrl",
                    "OptionGroupName",
                    "CopyOptionGroup",
                    "SnapshotTarget",
                    "SnapshotAvailabilityZone",
                    "TargetCustomAvailabilityZone",
                ],
            )?;
            checks::lower(d, "SourceDBSnapshotIdentifier");
            snapshot_name(d, "TargetDBSnapshotIdentifier")?;
            checks::tags(d)?;
        }
        "DescribeDBSnapshots" => {
            checks::describe(d, SNAPSHOT)?;
            checks::lower(d, INSTANCE);
            const TYPES: &[&str] = &["automated", "manual", "shared", "public", "awsbackup"];
            if let Some(Raw::String(s)) = d.get("SnapshotType")
                && !TYPES.contains(&s.as_str())
            {
                return Err(invalid(format!(
                    "SnapshotType must be one of {}.",
                    TYPES.join(", ")
                )));
            }
        }
        "RestoreDBInstanceFromDBSnapshot" => {
            if !d.contains_key(SNAPSHOT) {
                return Err(invalid(
                    "DBSnapshotIdentifier is required: the simulator restores a DB instance only from a DB snapshot.",
                ));
            }
            checks::lower(d, SNAPSHOT);
            refuse(
                d,
                "the simulator restores only a DB instance of its Region from a DB snapshot.",
                &[
                    "DBClusterSnapshotIdentifier",
                    "BackupTarget",
                    "CustomIamInstanceProfile",
                ],
            )?;
            if enabled(d, "MultiAZ") && !matches!(d.get("AvailabilityZone"), None | Some(Raw::Null))
            {
                return Err(invalid(
                    "AvailabilityZone cannot be specified for a Multi-AZ DB instance.",
                ));
            }
            checks::apply("CreateDBInstance", d)?;
        }
        _ => return Err(crate::authorize::internal()),
    }
    Ok(())
}

pub fn named(q: &Call<'_, '_, '_, '_>) -> Vec<String> {
    let targets: &[(&str, &str)] = match q.call.name {
        "StopDBInstance" | "CreateDBSnapshot" => {
            &[("dbInstance", INSTANCE), ("dbSnapshot", SNAPSHOT)]
        }
        "CopyDBSnapshot" => &[
            ("dbSnapshot", "SourceDBSnapshotIdentifier"),
            ("dbSnapshot", "TargetDBSnapshotIdentifier"),
        ],
        "RestoreDBInstanceFromDBSnapshot" => &[
            ("dbInstance", INSTANCE),
            ("dbSnapshot", SNAPSHOT),
            ("dbSubnetGroup", "DBSubnetGroup.DBSubnetGroupName"),
            (
                "dbParameterGroup",
                "DBParameterGroups[].DBParameterGroupName",
            ),
            ("optionGroup", "OptionGroupMemberships[].OptionGroupName"),
        ],
        "RestoreDBClusterFromSnapshot" | "RestoreDBClusterToPointInTime" => &[
            ("dbCluster", "DBClusterIdentifier"),
            if q.call.name == "RestoreDBClusterFromSnapshot" {
                ("dbClusterSnapshot", "SnapshotIdentifier")
            } else {
                ("dbCluster", "SourceDBClusterIdentifier")
            },
            ("dbSubnetGroup", "DBSubnetGroupName"),
            ("dbClusterParameterGroup", "DBClusterParameterGroupName"),
            (
                "optionGroup",
                "DBClusterOptionGroupMemberships[].DBClusterOptionGroupName",
            ),
        ],
        "CopyDBClusterSnapshot" => &[
            ("dbClusterSnapshot", "SourceDBClusterSnapshotIdentifier"),
            ("dbClusterSnapshot", "TargetDBClusterSnapshotIdentifier"),
        ],
        "CreateDBClusterSnapshot" => &[
            ("dbCluster", "DBClusterIdentifier"),
            ("dbClusterSnapshot", "DBClusterSnapshotIdentifier"),
        ],
        _ => return Vec::new(),
    };
    let mut out = Vec::new();
    for &(kind, path) in targets {
        for value in ref_values(q.input, path) {
            out.push(if value.starts_with("arn:") {
                value.into()
            } else {
                arn(q, kind, value)
            });
        }
    }
    out
}
