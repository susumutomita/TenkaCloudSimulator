use super::*;
const INSTANCE_ENGINES: &[&str] = &[
    "aurora-mysql",
    "aurora-postgresql",
    "db2-ae",
    "db2-se",
    "docdb",
    "mariadb",
    "mysql",
    "neptune",
    "oracle-ee",
    "oracle-ee-cdb",
    "oracle-se2",
    "oracle-se2-cdb",
    "postgres",
    "sqlserver-ee",
    "sqlserver-ex",
    "sqlserver-se",
    "sqlserver-web",
];
const CLUSTER_ENGINES: &[&str] = &[
    "aurora-mysql",
    "aurora-postgresql",
    "docdb",
    "mysql",
    "neptune",
    "postgres",
];
const MODES: &[&str] = &[
    "global",
    "multimaster",
    "parallelquery",
    "provisioned",
    "serverless",
];
const CREDENTIALS: &[&str] = &[
    "MasterUserPassword",
    "TdeCredentialPassword",
    "TdeCredentialArn",
    "ManageMasterUserPassword",
    "RotateMasterUserPassword",
    "MasterUserSecretKmsKeyId",
    "DomainAuthSecretArn",
    "PreSignedUrl",
];
const UNSIMULATED: &[&str] = &[
    "Domain",
    "DomainFqdn",
    "DomainOu",
    "DomainDnsIps",
    "DomainIAMRoleName",
    "DisableDomain",
    "DBSecurityGroups",
    "NewDBClusterIdentifier",
    "ReplicationSourceIdentifier",
    "GlobalClusterIdentifier",
    "CloudwatchLogsExportConfiguration",
    "RdsCustomClusterConfiguration",
    "EnableGlobalWriteForwarding",
    "EnableLocalWriteForwarding",
    "EnableLimitlessDatabase",
    "ReplicaMode",
    "AutomationMode",
];
pub fn refuse_members(input: &Fields) -> Check {
    for &key in CREDENTIALS {
        if input.contains_key(key) {
            return Err(invalid(format!(
                "The RDS API never stores caller-supplied passwords, tokens or secrets: omit {key} and create the record without one."
            )));
        }
    }
    for key in ["Port", "DBPortNumber"] {
        if input.contains_key(key) {
            return Err(invalid(format!(
                "{key} configures a network listener. The RDS API exposes no configurable listener, so no port is stored."
            )));
        }
    }
    for &key in UNSIMULATED {
        if input.contains_key(key) {
            return Err(invalid(format!(
                "{key} is not supported by the simulator: it needs a resource or behavior the stored record does not provide."
            )));
        }
    }
    Ok(())
}
pub fn identifier(input: &mut Fields, key: &str) -> Check {
    if !groups::identifier(text(input, key).unwrap_or_default(), 63) {
        return Err(invalid(format!(
            "{key} must be 1 to 63 letters, digits or hyphens, start with a letter and neither end with a hyphen nor contain two consecutive hyphens."
        )));
    }
    lower(input, key);
    Ok(())
}
pub fn settings(input: &mut Fields) -> Check {
    for (key, max) in [("BackupRetentionPeriod", 35), ("PromotionTier", 15)] {
        if number(input, key).is_some_and(|n| !(0..=max).contains(&n)) {
            return Err(invalid(format!("{key} must be from 0 to {max}.")));
        }
    }
    if number(input, "MonitoringInterval")
        .is_some_and(|n| !matches!(n, 0 | 1 | 5 | 10 | 15 | 30 | 60))
    {
        return Err(invalid(
            "MonitoringInterval must be 0, 1, 5, 10, 15, 30 or 60.",
        ));
    }
    if text(input, "EngineMode").is_some_and(|mode| !MODES.contains(&mode)) {
        return Err(invalid(format!(
            "EngineMode must be one of {}.",
            MODES.join(", ")
        )));
    }
    Ok(())
}
pub fn cluster_instance(doc: &Fields) -> bool {
    doc.contains_key("DBClusterIdentifier")
        || matches!(
            text(doc, "Engine"),
            Some("aurora-mysql" | "aurora-postgresql" | "docdb" | "neptune")
        )
}
pub fn cluster_protection() -> Failure {
    invalid(
        "DeletionProtection does not apply to an instance of a DB cluster: set it on the DB cluster.",
    )
}
pub(super) fn check(op: &str, input: &mut Fields) -> Check {
    refuse_members(input)?;
    let instance = op.ends_with("Instance");
    let create = op.starts_with("Create");
    let key = if instance {
        "DBInstanceIdentifier"
    } else {
        "DBClusterIdentifier"
    };
    if create {
        identifier(input, key)?;
        if instance {
            lower(input, "DBClusterIdentifier");
        }
        let engines = if instance {
            INSTANCE_ENGINES
        } else {
            CLUSTER_ENGINES
        };
        if text(input, "Engine").is_some_and(|engine| !engines.contains(&engine)) {
            return Err(invalid(format!(
                "Engine must be one of {}.",
                engines.join(", ")
            )));
        }
    } else {
        lower(input, key);
        if instance && input.contains_key("NewDBInstanceIdentifier") {
            identifier(input, "NewDBInstanceIdentifier")?;
            if input.get("ApplyImmediately") != Some(&Raw::Bool(true)) {
                return Err(invalid(
                    "NewDBInstanceIdentifier needs ApplyImmediately true: AWS otherwise renames the instance in its next maintenance window, and the simulator has none.",
                ));
            }
        }
    }
    settings(input)?;
    if instance {
        if create
            && input.get("DeletionProtection") == Some(&Raw::Bool(true))
            && cluster_instance(input)
        {
            return Err(cluster_protection());
        }
        instance_references(input)?;
        if create {
            omit(input);
        }
    } else {
        cluster_references(input)?;
    }
    if create {
        tags(input)?;
    }
    Ok(())
}
