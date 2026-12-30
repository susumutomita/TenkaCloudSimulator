//! DB cluster snapshots and restores. Record selects a source inside the
//! caller's transaction, then stored copies it once the new row has a sequence.
use super::{checks, clusters, events, kms_enabled};
use crate::{
    admit,
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::{Error, Result},
    response::sprint,
    store::{self, Row, read},
    tags,
    value::Failure,
};
use rusqlite::Transaction;
use time::OffsetDateTime;

mod data;
mod input;
#[cfg(test)]
mod tests;
pub use data::{drop_data, stored};
pub use input::check;

const SQL: &str = "SimulatorAuroraData";
const DOCS: &str = "SimulatorDocDBDocuments";
const KIND: &str = "dbClusterSnapshot";
const COPY: &str = "CopyDBClusterSnapshot";
const CREATE: &str = "CreateDBClusterSnapshot";
const RESTORE: &str = "RestoreDBClusterFromSnapshot";
const POINT: &str = "RestoreDBClusterToPointInTime";
const SOURCE: &str = "SourceDBClusterSnapshotIdentifier";
const TARGET: &str = "TargetDBClusterSnapshotIdentifier";
const COMMON: &[&str] = &[
    "Engine",
    "EngineVersion",
    "ClusterCreateTime",
    "MasterUsername",
    "StorageEncrypted",
    "KmsKeyId",
    "StorageType",
    "IAMDatabaseAuthenticationEnabled",
];
const RESTORED: &[&str] = &[
    "EngineVersion",
    "EngineMode",
    "MasterUsername",
    "DatabaseName",
    "BackupRetentionPeriod",
    "StorageEncrypted",
    "KmsKeyId",
    "AllocatedStorage",
    "LicenseModel",
];
const DEFAULTS: &[&str] = &[
    "DBClusterParameterGroup",
    "DeletionProtection",
    "VpcSecurityGroups",
    "StorageType",
    "CopyTagsToSnapshot",
    "IAMDatabaseAuthenticationEnabled",
    "MonitoringInterval",
    "MonitoringRoleArn",
];

fn text<'a>(d: &'a Fields, key: &str) -> &'a str {
    if let Some(Raw::String(s)) = d.get(key) {
        s
    } else {
        ""
    }
}
fn fail(kind: &str, code: &str, message: impl Into<String>) -> Error {
    Failure {
        fault: Fault {
            kind: kind.into(),
            message: message.into(),
        },
        code: Some(code.into()),
        fields: Fields::new(),
    }
    .into()
}
fn conflict(message: String) -> Error {
    fail("conflict", "InvalidDBClusterSnapshotStateFault", message)
}
fn invalid(message: String) -> Error {
    Failure::from(Fault::invalid(message)).into()
}
fn missing(target: &mut Fields, source: &Fields, keep: impl Fn(&str) -> bool) {
    for (k, v) in source {
        if keep(k) {
            target.entry(k.clone()).or_insert_with(|| v.clone());
        }
    }
}

fn fill(
    tx: &Transaction<'_>,
    cluster: &Row,
    snapshot: &mut Row,
    now: OffsetDateTime,
) -> Result<bool> {
    let d = &cluster.document;
    let aurora = clusters::aurora_tracked(d);
    let documents = !aurora && clusters::docdb(d) == "docdb";
    if aurora {
        let status = clusters::aurora_status(d, now)?;
        if status != "available" {
            return Err(fail(
                "conflict",
                "InvalidDBClusterStateFault",
                format!(
                    "The DB cluster {} is {status}; a snapshot needs an available cluster.",
                    cluster.name
                ),
            ));
        }
        snapshot
            .document
            .insert(SQL.into(), data::capture(tx, cluster)?);
        clusters::aurora_mark(&mut snapshot.document, "creating", now);
    } else {
        clusters::mark(&mut snapshot.document, "creating", now);
        if documents {
            snapshot.document.insert(DOCS.into(), Raw::Bool(true));
        }
    }
    for (key, value) in d {
        if COMMON.contains(&key.as_str())
            || (!aurora && key == "AvailabilityZones")
            || ((aurora || documents) && RESTORED.contains(&key.as_str()))
        {
            snapshot.document.insert(key.clone(), value.clone());
        }
    }
    if d.get("CopyTagsToSnapshot") == Some(&Raw::Bool(true)) && snapshot.tags.is_empty() {
        snapshot.tags.clone_from(&cluster.tags);
    }
    Ok(aurora || documents)
}

fn key_usable(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &Row) -> Result<()> {
    let key = text(&row.document, "KmsKeyId");
    let region = &q.call.region;
    if matches!(key, "" | "alias/aws/rds")
        || key == format!("arn:aws:kms:{region}:{}:alias/aws/rds", q.env.account)
        || kms_enabled(tx, region, key)?
    {
        return Ok(());
    }
    Err(fail(
        "validation",
        "KMSKeyNotAccessibleFault",
        format!(
            "The KMS key {key} of {} is not an enabled key of this Region.",
            row.name
        ),
    ))
}
fn spec<'a>(q: &'a Lookup<'_, '_, '_, '_>) -> Result<&'a serde_json::Value> {
    Ok(q.call
        .service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == KIND)
        .ok_or_else(internal)?)
}
fn held(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, member: &str) -> Result<Row> {
    let identifier = text(q.input, member);
    if identifier.starts_with("arn:")
        && !identifier.starts_with(&q.env.arn(
            crate::members::text(spec(q)?, "ARN"),
            &Row::default(),
            None,
            q.input,
        ))
    {
        return Err(invalid(format!(
            "{member} names no DB cluster snapshot of this Region and account, and the simulator uses no other."
        )));
    }
    let row = match read::find(tx, "rds", &q.call.region, KIND, "", identifier) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(fail(
                "notfound",
                "DBClusterSnapshotNotFoundFault",
                format!("DBClusterSnapshot {identifier} not found."),
            ));
        }
        other => other?,
    };
    let d = &row.document;
    let documents = d.contains_key(DOCS);
    if !documents && !d.contains_key(SQL) {
        return Err(conflict(format!(
            "The DB cluster snapshot {} holds only a configuration and no SQL data or documents: its cluster is neither Aurora nor DocumentDB, or an earlier simulator release stored it. The simulator neither copies nor restores it.",
            row.name
        )));
    }
    let status = if documents {
        clusters::status(d, q.env.now)?
    } else {
        clusters::aurora_status(d, q.env.now)?
    };
    if status != "available" {
        return Err(conflict(format!(
            "The DB cluster snapshot {} is {status}, not available.",
            row.name
        )));
    }
    key_usable(q, tx, &row)?;
    if !documents {
        data::verify(tx, &row)?;
    }
    Ok(row)
}

pub fn final_snapshot(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    cluster: &Row,
) -> Result<()> {
    let Some(Raw::String(name)) = q.input.get("FinalDBSnapshotIdentifier") else {
        return Ok(());
    };
    if clusters::docdb(&cluster.document) != "neptune" {
        key_usable(q, tx, cluster)?;
    }
    // Use the same resource defaults and admission path as a manual snapshot.
    let res = spec(q)?.clone();
    let mut row = Row {
        service: "rds".into(),
        region: q.call.region.clone(),
        kind: KIND.into(),
        name: name.clone(),
        id: name.clone(),
        ..Row::default()
    };
    row.arn = q
        .env
        .arn(crate::members::text(&res, "ARN"), &row, None, q.input);
    row.document = Fields::from([
        (
            "DBClusterSnapshotIdentifier".into(),
            Raw::String(name.clone()),
        ),
        (
            "DBClusterIdentifier".into(),
            Raw::String(cluster.name.clone()),
        ),
        ("DBClusterSnapshotArn".into(), Raw::String(row.arn.clone())),
    ]);
    if let Some(Raw::Object(defaults)) = q
        .env
        .generated(&res["Generate"], &row, None)
        .map_err(|_| internal())?
    {
        row.document.extend(defaults);
    }
    let copy = fill(tx, cluster, &mut row, q.env.now)?;
    admit::insert(tx, &res, &mut row, None)?;
    events::record(tx, &row, CREATE, q.env.now)?;
    stored(tx, &row, copy.then_some(cluster))
}

fn point(q: &Lookup<'_, '_, '_, '_>, tx: &Transaction<'_>, row: &mut Row) -> Result<Row> {
    let name = text(q.input, "SourceDBClusterIdentifier");
    let region = &q.call.region;
    if let Some(source) = clusters::cluster(tx, region, name)?
        && clusters::docdb(&source.document) != "docdb"
    {
        let engine = sprint(source.document.get("Engine").unwrap_or(&Raw::Null));
        return Err(invalid(format!(
            "The simulator restores only docdb clusters to a point in time; {name} runs {engine}."
        )));
    }
    let source = clusters::available(tx, region, name, "available", q.env.now)?;
    if text(q.input, "RestoreType") == "copy-on-write"
        && clusters::members(tx, &source, false)?.is_empty()
    {
        return Err(fail(
            "conflict",
            "InvalidDBClusterStateFault",
            format!(
                "The cluster {name} has no instance; only a cluster with at least one can be cloned."
            ),
        ));
    }
    key_usable(q, tx, &source)?;
    clusters::mark(&mut row.document, "creating", q.env.now);
    missing(&mut row.document, &source.document, |key| {
        !DEFAULTS.contains(&key)
    });
    Ok(source)
}

pub fn record(
    q: &mut Lookup<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &mut Row,
) -> Result<Option<Row>> {
    let now = q.env.now;
    match q.call.name {
        CREATE => {
            let name = text(q.input, "DBClusterIdentifier");
            let cluster = match clusters::cluster(tx, &q.call.region, name)? {
                Some(c) if clusters::aurora_tracked(&c.document) => c,
                _ => clusters::available(tx, &q.call.region, name, "available", now)?,
            };
            Ok(fill(tx, &cluster, row, now)?.then_some(cluster))
        }
        "DeleteDBClusterSnapshot" => {
            drop_data(tx, row.seq)?;
            Ok(None)
        }
        "DeleteDBCluster" => {
            final_snapshot(q, tx, row)?;
            Ok(None)
        }
        COPY => {
            let source = held(q, tx, SOURCE)?;
            if let Some(Raw::Object(held)) = source.document.get(SQL) {
                data::hold_room(tx, data::bytes(held))?;
                clusters::aurora_mark(&mut row.document, "creating", now);
            } else {
                clusters::mark(&mut row.document, "creating", now);
            }
            row.document.insert(
                "SourceDBClusterSnapshotArn".into(),
                Raw::String(source.arn.clone()),
            );
            missing(&mut row.document, &source.document, |_| true);
            if q.input.get("CopyTags") == Some(&Raw::Bool(true)) {
                let mut tags = source.tags.clone();
                tags.extend(row.tags.clone());
                tags::check_limit(q.call.service, &tags).map_err(Failure::from)?;
                row.tags = tags;
            }
            Ok(Some(source))
        }
        RESTORE => {
            let source = held(q, tx, "SnapshotIdentifier")?;
            for key in ["Engine", "EngineVersion", "DatabaseName"] {
                if let Some(value) = row.document.get(key)
                    && Some(value) != source.document.get(key)
                {
                    return Err(invalid(format!(
                        "The simulator restores the DB cluster snapshot {} only with its own {key}, which is not {}.",
                        source.name,
                        sprint(value)
                    )));
                }
            }
            missing(&mut row.document, &source.document, |key| {
                RESTORED.contains(&key)
            });
            if !clusters::tracked(&row.document) {
                clusters::aurora_create(&mut row.document, now)?;
            }
            Ok(Some(source))
        }
        POINT => Ok(Some(point(q, tx, row)?)),
        _ => Err(internal().into()),
    }
}
