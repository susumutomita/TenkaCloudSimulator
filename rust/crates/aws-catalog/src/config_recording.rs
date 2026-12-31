//! Local Config recording pass. Call in the same transaction as evaluation
//! and the requested operation. Roll back the transaction on every error.
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, value::RawValue};
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, BTreeSet};
#[path = "config_management.rs"]
pub mod management;
#[path = "config_queries.rs"]
pub mod queries;
#[path = "config_rules.rs"]
pub mod rules;

#[derive(Debug, PartialEq)]
pub enum Fault {
    Invalid,
    Denied,
    InvalidToken,
    InvalidTimeRange,
    NotDiscovered,
    NoSuchRule,
    NoRecorder,
    NoSuchRetentionConfiguration,
    NoSuchRecorder,
    InvalidRecorderName,
    InvalidRole,
    InvalidRecordingGroup,
    UnmodifiableEntity,
    RecorderQuota,
    NoSuchBucket,
    NoChannel,
    NoSuchChannel,
    ChannelQuota,
    ChannelInUse,
    RuleQuota,
    MetadataLimit,
    LimitExceeded,
    Unsupported,
    Storage,
}
impl From<rusqlite::Error> for Fault {
    fn from(_: rusqlite::Error) -> Self {
        Self::Storage
    }
}
impl From<serde_json::Error> for Fault {
    fn from(_: serde_json::Error) -> Self {
        Self::Storage
    }
}
pub type Result<T> = std::result::Result<T, Fault>;
pub struct Context<'a> {
    pub region: &'a str,
    pub account: &'a str,
    pub now_ms: i64,
}

const TYPES: [(&str, &str, &str); 8] = [
    ("acm", "certificate", "AWS::ACM::Certificate"),
    ("athena", "workGroup", "AWS::Athena::WorkGroup"),
    ("cloudtrail", "trail", "AWS::CloudTrail::Trail"),
    ("codebuild", "project", "AWS::CodeBuild::Project"),
    ("events", "eventBus", "AWS::Events::EventBus"),
    ("rds", "dbSubnetGroup", "AWS::RDS::DBSubnetGroup"),
    (
        "redshift",
        "clusterParameterGroup",
        "AWS::Redshift::ClusterParameterGroup",
    ),
    (
        "redshift",
        "clusterSubnetGroup",
        "AWS::Redshift::ClusterSubnetGroup",
    ),
];
fn scope(recorder: &Value) -> Result<BTreeSet<&'static str>> {
    let group = &recorder["recordingGroup"];
    let mut types: BTreeSet<_> = TYPES.iter().map(|t| t.2).collect();
    let (list, include) = match group["recordingStrategy"]["useOnly"].as_str() {
        Some("ALL_SUPPORTED_RESOURCE_TYPES") | None => return Ok(types),
        Some("INCLUSION_BY_RESOURCE_TYPES") => (&group["resourceTypes"], true),
        Some("EXCLUSION_BY_RESOURCE_TYPES") => {
            (&group["exclusionByResourceTypes"]["resourceTypes"], false)
        }
        _ => return Err(Fault::Storage),
    };
    let entries = list.as_array().ok_or(Fault::Storage)?;
    types.retain(|t| entries.iter().any(|v| v.as_str() == Some(*t)) == include);
    Ok(types)
}
type Key = (String, String);
struct Resource {
    name: String,
    arn: String,
    seq: i64,
    digest: String,
    document: String,
    tags: String,
}
struct Tracked {
    resource: Resource,
    deleted: bool,
    latest: i64,
}

// Keep the original encoding (including number spellings) in history.
// Never publish catalog-only CloudFormation ownership metadata.
fn configuration(text: String) -> Result<String> {
    let mut obj: BTreeMap<String, &RawValue> = serde_json::from_str(&text)?;
    if !text.contains("\"SimulatorStack\"") && !obj.contains_key("SimulatorStack") {
        return Ok(text);
    }
    obj.remove("SimulatorStack");
    Ok(serde_json::to_string(&obj)?)
}

fn current(
    tx: &Transaction<'_>,
    region: &str,
    types: &BTreeSet<&str>,
) -> Result<BTreeMap<Key, Resource>> {
    let mut live = BTreeMap::new();
    let mut stmt = tx.prepare(
        "SELECT name,arn,seq,document,tags FROM aws_catalog_resources
 WHERE service=? AND kind=? AND region=? ORDER BY seq",
    )?;
    for (service, kind, ty) in TYPES {
        if !types.contains(ty) {
            continue;
        }
        let mut rows = stmt.query([service, kind, region])?;
        while let Some(r) = rows.next()? {
            let mut name: String = r.get(0)?;
            let arn: String = r.get(1)?;
            let id = if service == "acm" {
                name.clear();
                arn.clone()
            } else {
                name.clone()
            };
            let document = configuration(r.get(3)?)?;
            let tags: String = r.get(4)?;
            serde_json::from_str::<BTreeMap<String, String>>(&tags)?;
            let digest = hex(&Sha256::digest(format!("{document}\0{tags}")));
            live.insert(
                (ty.to_owned(), id),
                Resource {
                    name,
                    arn,
                    seq: r.get(2)?,
                    document,
                    tags,
                    digest,
                },
            );
        }
    }
    Ok(live)
}
fn tracked(tx: &Transaction<'_>, region: &str) -> Result<BTreeMap<Key, Tracked>> {
    let mut stmt = tx.prepare(
        "SELECT resource_type,resource_id,resource_name,arn,row_seq,digest,
 deleted_ms IS NOT NULL,latest_state FROM aws_config_resources WHERE region=?",
    )?;
    let mut rows = stmt.query([region])?;
    let mut known = BTreeMap::new();
    while let Some(r) = rows.next()? {
        let resource = Resource {
            name: r.get(2)?,
            arn: r.get(3)?,
            seq: r.get(4)?,
            digest: r.get(5)?,
            document: String::new(),
            tags: "{}".into(),
        };
        known.insert(
            (r.get(0)?, r.get(1)?),
            Tracked {
                resource,
                deleted: r.get(6)?,
                latest: r.get(7)?,
            },
        );
    }
    Ok(known)
}
fn item(
    tx: &Transaction<'_>,
    ctx: &Context<'_>,
    key: &Key,
    row: &Resource,
    status: &str,
) -> Result<i64> {
    if tx.execute(
 "INSERT INTO aws_config_items(region,resource_type,resource_id,resource_name,arn,capture_ms,status,configuration,tags)
 VALUES(?,?,?,?,?,?,?,?,?)",params![ctx.region,key.0,key.1,row.name,row.arn,ctx.now_ms,status,row.document,row.tags],
 )?!=1{return Err(Fault::Storage)}
    Ok(tx.last_insert_rowid())
}
fn retain(tx: &Transaction<'_>, region: &str) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_config_items WHERE state_id IN (
 SELECT i.state_id FROM aws_config_items i JOIN aws_config_resources r
 ON r.region=i.region AND r.resource_type=i.resource_type AND r.resource_id=i.resource_id
 WHERE i.region=? AND (r.deleted_ms IS NOT NULL OR r.latest_state<>i.state_id)
 ORDER BY i.state_id DESC LIMIT -1 OFFSET 1000)",
        [region],
    )?;
    tx.execute("DELETE FROM aws_config_resources WHERE region=? AND deleted_ms IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM aws_config_items i WHERE i.region=aws_config_resources.region
 AND i.resource_type=aws_config_resources.resource_type AND i.resource_id=aws_config_resources.resource_id)",[region])?;
    Ok(())
}
/// Capture only the configured kinds of the current Region while running.
pub fn capture(tx: &Transaction<'_>, ctx: &Context<'_>) -> Result<()> {
    let region = ctx.region;
    let document:Option<String>=tx.query_row(
 "SELECT r.document FROM aws_catalog_resources r JOIN aws_config_recorder_status s ON s.region=r.region
 WHERE r.service='config' AND r.kind='configurationRecorder' AND r.parent='' AND r.region=? AND s.recording=1
 ORDER BY r.seq LIMIT 1",[region],|r|r.get(0),
 ).optional()?;
    let Some(document) = document else {
        return Ok(());
    };
    let types = scope(&serde_json::from_str(&document)?)?;
    let live = current(tx, region, &types)?;
    let mut known = tracked(tx, region)?;
    // A same-name replacement records the old deletion before discovery.
    let mut gone: Vec<_> = known
        .iter_mut()
        .filter(|(key, t)| {
            types.contains(key.0.as_str())
                && !t.deleted
                && live.get(*key).is_none_or(|v| v.seq != t.resource.seq)
        })
        .collect();
    gone.sort_by_key(|(_, t)| t.latest);
    for (key, t) in gone {
        let state = item(tx, ctx, key, &t.resource, "ResourceDeleted")?;
        if tx.execute(
            "UPDATE aws_config_resources SET deleted_ms=?,latest_state=?
 WHERE region=? AND resource_type=? AND resource_id=?",
            params![ctx.now_ms, state, region, key.0, key.1],
        )? != 1
        {
            return Err(Fault::Storage);
        }
        tx.execute("DELETE FROM aws_config_evaluations WHERE region=? AND resource_type=? AND resource_id=?",
 params![region,key.0,key.1])?;
        t.deleted = true;
    }
    let mut ordered: Vec<_> = live.into_iter().collect();
    ordered.sort_by_key(|(_, r)| r.seq);
    for (key, r) in ordered {
        let status = match known.get(&key) {
            Some(t) if !t.deleted && t.resource.digest == r.digest => continue,
            Some(t) if !t.deleted => "OK",
            _ => "ResourceDiscovered",
        };
        let state = item(tx, ctx, &key, &r, status)?;
        if tx.execute("INSERT INTO aws_config_resources
 (region,resource_type,resource_id,resource_name,arn,row_seq,digest,deleted_ms,latest_state)
 VALUES(?,?,?,?,?,?,?,NULL,?) ON CONFLICT(region,resource_type,resource_id) DO UPDATE SET
 resource_name=excluded.resource_name,arn=excluded.arn,row_seq=excluded.row_seq,digest=excluded.digest,
 deleted_ms=NULL,latest_state=excluded.latest_state",
 params![region,key.0,key.1,r.name,r.arn,r.seq,r.digest,state])?!=1{return Err(Fault::Storage)}
    }
    retain(tx, region)?;
    if tx.execute(
        "UPDATE aws_config_recorder_status SET
 last_change_ms=CASE WHEN last_status='Success' THEN last_change_ms ELSE ? END,last_status='Success'
 WHERE region=?",
        params![ctx.now_ms, region],
    )? != 1
    {
        return Err(Fault::Storage);
    }
    Ok(())
}
fn hex(bytes: &[u8]) -> String {
    const DIGITS: &[u8] = b"0123456789abcdef";
    bytes
        .iter()
        .flat_map(|&v| {
            [
                DIGITS[(v >> 4) as usize] as char,
                DIGITS[(v & 15) as usize] as char,
            ]
        })
        .collect()
}
