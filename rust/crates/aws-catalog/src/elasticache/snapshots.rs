//! ElastiCache manual and final snapshots capture selected configuration
//! fields only. Redis keys belong to the original cache sequence. The
//! existing owner trigger removes them atomically when a cache is deleted.
use super::lifecycle::{self, SINCE, TRANSITION};
use crate::{
    admit,
    dispatch::Fields,
    lookup::Lookup,
    members::text,
    mutation,
    project::Projection,
    raw::{Fault, Raw},
    references::{Error, Result},
    store::{self, Row, read, write},
    tags::tags_from,
    value::{Canonical, Failure},
};
use rusqlite::Transaction;
use serde_json::Value;
use std::collections::BTreeMap;
#[cfg(all(test, any(feature = "all-services", feature = "service-elasticache")))]
mod tests;

type Call<'a, 'b, 'c, 'd> = Lookup<'a, 'b, 'c, 'd>;
fn invalid() -> store::Error {
    store::Error::Invalid("incomplete ElastiCache declaration")
}
fn string(s: &str) -> Raw {
    Raw::String(s.into())
}
fn parameter<'a>(input: &'a Fields, key: &str) -> Result<&'a str> {
    match input.get(key) {
        Some(Raw::String(name)) => Ok(name),
        _ => Err(invalid().into()),
    }
}
fn refusal(kind: &str, code: &str, message: impl Into<String>) -> Error {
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
fn resource<'a>(q: &'a Call<'_, '_, '_, '_>, kind: &str) -> Result<&'a Value> {
    q.call
        .service
        .definition()
        .resources
        .iter()
        .find(|r| r["Kind"] == kind)
        .ok_or_else(|| invalid().into())
}
fn arn(q: &Call<'_, '_, '_, '_>, kind: &str, name: &str) -> Result<String> {
    let template = text(resource(q, kind)?, "ARN");
    Ok(q.env.arn(
        template,
        &Row {
            id: name.into(),
            name: name.into(),
            ..Row::default()
        },
        None,
        q.input,
    ))
}
fn source(tx: &Transaction<'_>, q: &Call<'_, '_, '_, '_>, kind: &str, id: &str) -> Result<Row> {
    match read::find_by(
        tx,
        &q.call.service.definition().model,
        &q.call.region,
        kind,
        "",
        id,
        "name",
    ) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Err(refusal(
            "notfound",
            lifecycle::missing(kind),
            format!("The {kind} {id} does not exist."),
        )),
        row => Ok(row?),
    }
}

fn configuration(source: &Row, name: &str, arn: &str, since: Raw) -> Fields {
    let mut document = Fields::from([
        ("SnapshotName".into(), string(name)),
        ("SnapshotSource".into(), string("manual")),
        (TRANSITION.into(), string("creating")),
        (SINCE.into(), since),
        ("ARN".into(), string(arn)),
    ]);
    let common = [
        "CacheNodeType",
        "Engine",
        "AutoMinorVersionUpgrade",
        "SnapshotRetentionLimit",
        "SnapshotWindow",
    ];
    let selected: &[&str] = if source.kind == "cacheCluster" {
        document.insert("CacheClusterId".into(), string(&source.name));
        for (group, key) in [
            ("CacheParameterGroup", "CacheParameterGroupName"),
            ("NotificationConfiguration", "TopicArn"),
        ] {
            if let Some(Raw::Object(fields)) = source.document.get(group) {
                document.insert(key.into(), fields.get(key).cloned().unwrap_or(Raw::Null));
            }
        }
        &[
            "EngineVersion",
            "NumCacheNodes",
            "PreferredAvailabilityZone",
            "CacheClusterCreateTime",
            "PreferredMaintenanceWindow",
            "CacheSubnetGroupName",
        ]
    } else {
        document.insert("ReplicationGroupId".into(), string(&source.name));
        if let Some(value) = source.document.get("Description") {
            document.insert("ReplicationGroupDescription".into(), value.clone());
        }
        &["AutomaticFailover", "DataTiering"]
    };
    for key in common.into_iter().chain(selected.iter().copied()) {
        if let Some(value) = source.document.get(key) {
            document.insert(key.into(), value.clone());
        }
    }
    document
}

fn stamp(q: &Call<'_, '_, '_, '_>) -> Result<Raw> {
    Ok(Canonical::Timestamp(q.env.now)
        .stored()
        .map_err(Failure::from)?)
}

fn take(
    tx: &Transaction<'_>,
    q: &Call<'_, '_, '_, '_>,
    source: &Row,
    name: &str,
    target: String,
    tags: BTreeMap<String, String>,
) -> Result<Row> {
    lifecycle::require_available(&source.kind, &source.document, q.env.now)?;
    let engine = match source.document.get("Engine") {
        Some(Raw::String(engine)) => engine.as_str(),
        _ => "",
    };
    if engine == "memcached"
        || source.document.get("CacheNodeType") == Some(&string("cache.t1.micro"))
    {
        return Err(refusal(
            "unsupported",
            "SnapshotFeatureNotSupportedFault",
            "Snapshots are not supported for Memcached clusters or cache.t1.micro nodes.",
        ));
    }
    if source.kind == "cacheCluster" && engine.is_empty() {
        return Err(refusal(
            "validation",
            "InvalidParameterValueException",
            "The cluster names no engine, so the simulator cannot tell that it runs Valkey or Redis OSS.",
        ));
    }
    let mut row = Row {
        service: q.call.service.definition().model.clone(),
        region: q.call.region.clone(),
        kind: "snapshot".into(),
        name: name.into(),
        id: name.into(),
        document: configuration(source, name, &target, stamp(q)?),
        arn: target,
        tags,
        ..Row::default()
    };
    admit::insert(tx, resource(q, "snapshot")?, &mut row, None)?;
    Ok(row)
}

pub fn create(q: &mut Call<'_, '_, '_, '_>, projection: &mut Projection<'_, '_>) -> Result<Fields> {
    let (kind, id) = match q.input.get("CacheClusterId") {
        Some(Raw::String(id)) => ("cacheCluster", id.as_str()),
        _ => (
            "replicationGroup",
            parameter(q.input, "ReplicationGroupId")?,
        ),
    };
    let name = parameter(q.input, "SnapshotName")?;
    let tags = if let Some(raw) = q.input.get("Tags") {
        let model = q.call.service.model();
        let member = model
            .operations
            .get(q.call.name)
            .and_then(|op| op.input.as_ref())
            .and_then(|shape| model.shapes.get(shape))
            .and_then(|shape| shape.members.get("Tags"))
            .ok_or_else(invalid)?;
        tags_from(model, &member.shape, raw)
    } else {
        BTreeMap::new()
    };
    let target = arn(q, "snapshot", name)?;
    let origin = arn(q, kind, id)?;
    q.auth.authorize(&origin)?;
    q.auth.authorize(&target)?;
    if !tags.is_empty() {
        q.auth.action(
            &format!(
                "{}:AddTagsToResource",
                q.call.service.definition().iam_prefix
            ),
            &target,
        )?;
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut original = source(&tx, q, kind, id)?;
    let snapshot = take(&tx, q, &original, name, target, tags)?;
    original
        .document
        .insert(TRANSITION.into(), string("snapshotting"));
    original.document.insert(SINCE.into(), stamp(q)?);
    write::update_row(&tx, &original)?;
    mutation::commit(q.call.request, tx)?;
    Ok(projection.output(&snapshot)?)
}

/// DeleteCacheCluster and DeleteReplicationGroup. DeleteSnapshot itself
/// uses the generic delete path with the lifecycle availability guard.
pub fn delete(q: &mut Call<'_, '_, '_, '_>, projection: &mut Projection<'_, '_>) -> Result<Fields> {
    let (kind, member) = match q.call.name {
        "DeleteCacheCluster" => ("cacheCluster", "CacheClusterId"),
        "DeleteReplicationGroup" => ("replicationGroup", "ReplicationGroupId"),
        _ => return Err(invalid().into()),
    };
    let id = parameter(q.input, member)?;
    let origin = arn(q, kind, id)?;
    q.auth.authorize(&origin)?;
    let snapshot = if let Some(Raw::String(name)) = q.input.get("FinalSnapshotIdentifier") {
        let target = arn(q, "snapshot", name)?;
        q.auth.authorize(&target)?;
        let action = format!("{}:CreateSnapshot", q.call.service.definition().iam_prefix);
        for resource in [&origin, &target] {
            q.auth.action(&action, resource)?;
        }
        Some((name, target))
    } else {
        None
    };
    let tx = mutation::begin(q.call.request, q.db)?;
    let original = source(&tx, q, kind, id)?;
    lifecycle::require_available(kind, &original.document, q.env.now)?;
    if let Some((name, target)) = snapshot {
        take(&tx, q, &original, name, target, BTreeMap::new())?;
    }
    write::delete_row(&tx, &original)?;
    mutation::commit(q.call.request, tx)?;
    Ok(projection.output(&original)?)
}
