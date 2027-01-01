//! Databases, storage, backups and API Gateway.
use super::{given, list, no_tags, object, refuse, refuse_value, text};
use crate::catalog::{Map, Result, invalid};
use base64::{
    Engine,
    engine::general_purpose::{STANDARD, URL_SAFE},
};
use regex::Regex;
use serde::Deserialize;
use std::{collections::BTreeMap, sync::LazyLock};
use tenka_sim_rules::gcp::PROJECT;

/// Passwords are refused. The network comes from `networkConfig` or from the
/// older field at the top.
fn cluster(body: &Map) -> Result<()> {
    if let Some(user) = object(body, "initialUser") {
        no_password(user)?;
    }
    let inner = object(body, "networkConfig").map_or("", |config| text(config, "network"));
    if text(body, "network").is_empty() && inner.is_empty() {
        return Err(invalid("Field 'networkConfig.network' is required."));
    }
    Ok(())
}

fn no_password(body: &Map) -> Result<()> {
    if body.contains_key("password") {
        return Err(invalid("Passwords are not stored by the simulator."));
    }
    Ok(())
}

/// A mask may clear the reference, so check it once it is resolved.
pub(super) fn gateway(document: &Map) -> Result<()> {
    let own = format!("projects/{PROJECT}/locations/global/apis/");
    if !text(document, "apiConfig").starts_with(&own) {
        return Err(invalid(
            "A gateway requires an apiConfig from this project.",
        ));
    }
    Ok(())
}

/// The envelope of an API definition. Nothing loads the files it names and
/// nothing compiles it.
fn definition(body: &Map) -> Result<()> {
    #[derive(Deserialize)]
    struct Info {
        #[serde(default)]
        title: String,
        #[serde(default)]
        version: String,
    }
    #[derive(Deserialize)]
    struct Swagger {
        swagger: String,
        info: Info,
        #[serde(rename = "paths")]
        _paths: BTreeMap<String, serde::de::IgnoredAny>,
    }
    let [entry] = list(body, "openapiDocuments") else {
        return Err(invalid("Supply one OpenAPI document."));
    };
    let empty = Map::new();
    let file = entry["document"].as_object().unwrap_or(&empty);
    let path = text(file, "path");
    if path.trim().is_empty() || path.len() > 1024 || path.contains(['\0', '\r', '\n']) {
        return Err(invalid("Supply a document path of up to 1024 bytes."));
    }
    let contents = text(file, "contents");
    let valid = STANDARD
        .decode(contents)
        .or_else(|_| URL_SAFE.decode(contents))
        .ok()
        .and_then(|data| serde_json::from_slice::<Swagger>(&data).ok())
        .is_some_and(|spec| {
            spec.swagger == "2.0"
                && !spec.info.title.trim().is_empty()
                && !spec.info.version.trim().is_empty()
        });
    if !valid {
        return Err(invalid(
            "Supply a base64-encoded Swagger 2.0 JSON document with info.title, info.version and paths.",
        ));
    }
    Ok(())
}

/// A GKE cluster in one of its two documented name forms, when it is given.
fn gke_cluster(body: &Map) -> Result<()> {
    let Some(name) = body.get("cluster").and_then(|v| v.as_str()) else {
        return Ok(());
    };
    let parts: Vec<&str> = name.split('/').collect();
    let named = matches!(
        parts.as_slice(),
        ["projects", _, "locations" | "zones", _, "clusters", _]
    );
    if !named || parts.contains(&"") {
        return Err(invalid(
            "Field 'cluster' must be projects/*/locations/*/clusters/* or projects/*/zones/*/clusters/*.",
        ));
    }
    Ok(())
}

pub(super) fn check(service: &str, method: &str, body: &Map) -> Result<bool> {
    match (service, method) {
        ("alloydb", "clusters.create") => cluster(body)?,
        ("alloydb", "clusters.users.create" | "clusters.users.patch") => no_password(body)?,
        ("apigateway", "apis.configs.create") => definition(body)?,
        ("lustre", "instances.create") => {
            refuse(body, "it has no Cloud KMS key to find.", &["kmsKey"])?;
            refuse(
                body,
                "it has no Compute Engine resource policy to find.",
                &["placementPolicy"],
            )?;
            refuse(
                body,
                "no Lustre version runs that could be upgraded.",
                &["targetVersion"],
            )?;
        }
        ("file", "instances.create" | "instances.patch") => {
            no_tags(body)?;
            refuse(
                body,
                "no file data exists to restore or replicate.",
                &[
                    "fileShares.sourceBackup",
                    "fileShares.sourceBackupdrBackup",
                    "replication",
                ],
            )?;
        }
        ("file", "backups.create") => {
            no_tags(body)?;
            for field in ["sourceInstance", "sourceFileShare"] {
                if text(body, field).is_empty() {
                    return Err(invalid(format!("Field '{field}' is required.")));
                }
            }
        }
        ("file", "instances.snapshots.create")
        | ("redis", "instances.create")
        | ("firestore", "databases.create") => no_tags(body)?,
        ("netapp", "storagePools.create" | "storagePools.patch") => refuse(
            body,
            "Active Directory and KMS configurations are not implemented by the simulator.",
            &["activeDirectory", "kmsConfig"],
        )?,
        ("netapp", "volumes.create" | "volumes.patch") => refuse(
            body,
            "no volume data, backup, replica, cache peer or host group exists.",
            &[
                "restoreParameters",
                "backupConfig",
                "hybridReplicationParameters",
                "cacheParameters",
                "blockDevices",
            ],
        )?,
        ("netapp", "backupVaults.create" | "backupVaults.patch") => {
            refuse(
                body,
                "KMS configurations and cross-region vault pairs are not implemented by the simulator.",
                &["kmsConfig", "backupRegion"],
            )?;
            refuse_value(
                body,
                "backupVaultType",
                &"CROSS_REGION".into(),
                "cross-region vault pairs are not created.",
            )?;
        }
        ("redis", "clusters.create" | "clusters.patch") => {
            refuse(
                body,
                "no backup, replica, ACL policy or CA pool exists.",
                &[
                    "gcsSource",
                    "managedBackupSource",
                    "crossClusterReplicationConfig",
                    "aclPolicy",
                    "serverCaPool",
                ],
            )?;
            refuse(
                body,
                "maintenance and certificate actions are not simulated.",
                &[
                    "rotateServerCertificate",
                    "simulateMaintenanceEvent",
                    "ondemandMaintenance",
                ],
            )?;
        }
        ("backupdr", "backupVaults.create" | "backupVaults.patch") => {
            refuse(body, "vault locks are not enforced.", &["effectiveTime"])?;
        }
        ("gkebackup", "backupPlans.create" | "backupPlans.patch") => {
            gke_cluster(body)?;
            let on = true.into();
            refuse_value(
                body,
                "deactivated",
                &on,
                "the deactivation lock is not enforced.",
            )?;
            refuse_value(
                body,
                "retentionPolicy.locked",
                &on,
                "the retention lock is not enforced.",
            )?;
        }
        ("gkebackup", "restorePlans.create") => gke_cluster(body)?,
        ("firestore", "databases.backupSchedules.create") => {
            if given(body, &["dailyRecurrence", "weeklyRecurrence"]) != 1 {
                return Err(invalid(
                    "Exactly one of 'dailyRecurrence' and 'weeklyRecurrence' is required.",
                ));
            }
        }
        // Indexes of one field belong to the fields methods, which are not
        // served.
        ("firestore", "databases.collectionGroups.indexes.create") => {
            if !(2..=100).contains(&list(body, "fields").len()) {
                return Err(invalid("Field 'fields' must list 2 to 100 index fields."));
            }
        }
        (
            "spanner",
            "instances.databases.backupSchedules.create"
            | "instances.databases.backupSchedules.patch",
        ) => {
            if given(body, &["fullBackupSpec", "incrementalBackupSpec"]) > 1 {
                return Err(invalid(
                    "At most one of 'fullBackupSpec' and 'incrementalBackupSpec' may be set.",
                ));
            }
        }
        _ => return Ok(false),
    }
    Ok(true)
}

/// Spanner's CreateInstanceRequest, with the nested fields it requires.
pub(super) fn instance(body: &Map) -> Result<(Map, String)> {
    let id = text(body, "instanceId");
    let instance = object(body, "instance")
        .filter(|_| !id.is_empty())
        .ok_or_else(|| invalid("Fields 'instance' and 'instanceId' are required."))?;
    if instance.contains_key("name")
        && !text(instance, "name").ends_with(&format!("/instances/{id}"))
    {
        return Err(invalid(format!(
            "Field 'instance.name' must end with /instances/{id}."
        )));
    }
    let config: Vec<&str> = text(instance, "config").split('/').collect();
    let named = match config.as_slice() {
        ["projects", project, "instanceConfigs", config] => {
            !project.is_empty()
                && !config.is_empty()
                && config
                    .bytes()
                    .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        }
        _ => false,
    };
    if !named {
        return Err(invalid(
            "Field 'instance.config' must be projects/{project}/instanceConfigs/{config}.",
        ));
    }
    if !(4..=30).contains(&text(instance, "displayName").len()) {
        return Err(invalid(
            "Field 'instance.displayName' must be 4 to 30 characters.",
        ));
    }
    size(instance)?;
    Ok((instance.clone(), id.to_owned()))
}

pub(super) fn instance_update(body: &Map) -> Result<(Map, String)> {
    let mask = text(body, "fieldMask");
    let instance = object(body, "instance")
        .filter(|_| !mask.is_empty())
        .ok_or_else(|| invalid("Fields 'instance' and 'fieldMask' are required."))?;
    size(instance)?;
    Ok((instance.clone(), mask.to_owned()))
}

fn size(instance: &Map) -> Result<()> {
    if given(
        instance,
        &["nodeCount", "processingUnits", "autoscalingConfig"],
    ) > 1
    {
        return Err(invalid(
            "At most one of 'nodeCount', 'processingUnits' and 'autoscalingConfig' may be set.",
        ));
    }
    Ok(())
}

/// The ID of a database stands in its CREATE DATABASE statement, in backticks
/// for GoogleSQL or in double quotes for PostgreSQL. No other DDL runs.
pub(super) fn database(body: &Map) -> Result<(Map, String)> {
    static CREATE: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r#"(?is)^\s*CREATE\s+DATABASE\s+(`[^`]*`|"[^"]*"|[a-z0-9_-]+)\s*;?\s*$"#)
            .expect("fixed pattern")
    });
    let name = CREATE
        .captures(text(body, "createStatement"))
        .and_then(|found| found.get(1))
        .ok_or_else(|| invalid("Field 'createStatement' must be one CREATE DATABASE statement."))?
        .as_str();
    let postgres = text(body, "databaseDialect") == "POSTGRESQL";
    if name.starts_with('`') && postgres || name.starts_with('"') && !postgres {
        return Err(invalid(
            "The database ID quoting in 'createStatement' does not match the database dialect.",
        ));
    }
    let extra = !list(body, "extraStatements").is_empty();
    for (field, present) in [
        ("extraStatements", extra),
        ("protoDescriptors", body.contains_key("protoDescriptors")),
    ] {
        if present {
            return Err(invalid(format!(
                "Field '{field}' is not supported by the simulator: DDL is not executed."
            )));
        }
    }
    let database = ["databaseDialect", "encryptionConfig"]
        .iter()
        .filter_map(|field| Some(((*field).to_owned(), body.get(*field)?.clone())))
        .collect();
    Ok((database, name.trim_matches(['`', '"']).to_owned()))
}
