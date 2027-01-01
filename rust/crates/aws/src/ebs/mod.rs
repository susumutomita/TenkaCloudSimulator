//! EBS volumes and snapshots share block content. Caller owns the transaction.
use crate::parameters::wire::encode;
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};
mod protection;
mod volume;
pub(crate) use protection::{change_tags, delete};
pub(crate) use volume::{Change, create_volume, modify_volume};
#[cfg(test)]
mod tests;
pub(crate) const BLOCK_BYTES: i64 = 512 << 10;
const ZERO: &str = "0001-01-01T00:00:00Z";
type Tags = BTreeMap<String, String>;
#[derive(Debug)]
pub(crate) struct Error(pub &'static str, pub String);
pub(crate) type Result<T> = std::result::Result<T, Error>;
fn internal() -> Error {
    Error("InternalError", "EBS state unavailable.".into())
}
impl From<rusqlite::Error> for Error {
    fn from(_: rusqlite::Error) -> Self {
        internal()
    }
}
pub(crate) fn stamp(now: i64) -> Result<String> {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(now) * 1_000_000)
        .map_err(|_| internal())?
        .format(&Rfc3339)
        .map_err(|_| internal())
}
fn parse(s: &str) -> Result<OffsetDateTime> {
    OffsetDateTime::parse(if s.is_empty() { ZERO } else { s }, &Rfc3339).map_err(|_| internal())
}
pub(crate) fn ec2_time(s: &str) -> Result<String> {
    parse(s)?
        .to_offset(time::UtcOffset::UTC)
        .format(time::macros::format_description!(
            "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]Z"
        ))
        .map_err(|_| internal())
}
fn timestamp<S: serde::Serializer>(s: &str, serializer: S) -> std::result::Result<S::Ok, S::Error> {
    serializer.serialize_str(if s.is_empty() { ZERO } else { s })
}
fn tags<'de, D: serde::Deserializer<'de>>(d: D) -> std::result::Result<Tags, D::Error> {
    Ok(Option::<Tags>::deserialize(d)?.unwrap_or_default())
}
fn zero(n: &i64) -> bool {
    *n == 0
}
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Volume {
    #[serde(skip)]
    pub seq: i64,
    #[serde(skip)]
    pub id: String,
    #[serde(skip)]
    pub region: String,
    pub zone: String,
    #[serde(rename = "Type")]
    pub kind: String,
    #[serde(rename = "SizeGiB")]
    pub size_gib: i64,
    #[serde(rename = "IOPS", skip_serializing_if = "zero")]
    pub iops: i64,
    #[serde(skip_serializing_if = "zero")]
    pub throughput: i64,
    #[serde(rename = "SnapshotID", skip_serializing_if = "String::is_empty")]
    pub snapshot_id: String,
    #[serde(rename = "SourceVolumeID", skip_serializing_if = "String::is_empty")]
    pub source_volume_id: String,
    pub lineage: String,
    #[serde(serialize_with = "timestamp")]
    pub created: String,
    #[serde(deserialize_with = "tags")]
    pub tags: Tags,
    #[serde(rename = "AutoEnableIO", skip_serializing_if = "std::ops::Not::not")]
    pub auto_enable_io: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub modified: Option<Modification>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub bin: Option<Bin>,
}
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Modification {
    pub at: String,
    #[serde(rename = "Type")]
    pub kind: String,
    #[serde(rename = "SizeGiB")]
    pub size_gib: i64,
    #[serde(rename = "IOPS")]
    pub iops: i64,
    pub throughput: i64,
}
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Bin {
    pub entered: i64,
    pub exit: i64,
}
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(crate) struct Snapshot {
    #[serde(skip)]
    pub seq: i64,
    #[serde(skip)]
    pub id: String,
    #[serde(skip)]
    pub region: String,
    #[serde(rename = "VolumeID")]
    pub volume_id: String,
    #[serde(rename = "ParentID", skip_serializing_if = "String::is_empty")]
    pub parent_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(rename = "SizeGiB")]
    pub size_gib: i64,
    pub state: String,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub copied: bool,
    pub lineage: String,
    #[serde(serialize_with = "timestamp")]
    pub started: String,
    #[serde(serialize_with = "timestamp")]
    pub completed: String,
    #[serde(serialize_with = "timestamp")]
    pub deadline: String,
    #[serde(skip_serializing_if = "zero")]
    pub timeout: i64,
    #[serde(deserialize_with = "tags")]
    pub tags: Tags,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub shared: Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lock: Option<protection::Lock>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub tiering: Option<protection::Tiering>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub bin: Option<Bin>,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub released: bool,
    #[serde(skip)]
    pub blocks: i64,
    #[serde(skip)]
    pub lock_state: String,
    #[serde(skip)]
    pub storage_tier: String,
    #[serde(skip)]
    pub restore_expiry: String,
}
pub(crate) fn new_id(host: &dyn Host, kind: &str) -> Result<String> {
    let prefix = match kind {
        "snapshot" => "snap",
        "volume" => "vol",
        _ => return Err(internal()),
    };
    let digits = id::random_hex::<9>(host).map_err(|_| internal())?;
    Ok(format!("{prefix}-{}", &digits[..17]))
}

struct Row {
    seq: i64,
    id: String,
    raw: String,
}
impl Row {
    fn scan(r: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            seq: r.get(0)?,
            id: r.get(1)?,
            raw: r.get(2)?,
        })
    }
    fn volume(self, region: &str) -> Result<Volume> {
        let mut v: Volume = serde_json::from_str(&self.raw).map_err(|_| internal())?;
        v.seq = self.seq;
        v.id = self.id;
        v.region = region.into();
        parse(&v.created)?;
        if let Some(m) = &v.modified {
            parse(&m.at)?;
        }
        Ok(v)
    }
    fn snapshot(self, region: &str, now: i64) -> Result<Snapshot> {
        let mut s: Snapshot = serde_json::from_str(&self.raw).map_err(|_| internal())?;
        s.seq = self.seq;
        s.id = self.id;
        s.region = region.into();
        s.project(now)?;
        Ok(s)
    }
}
fn find(db: &Connection, kind: &str, region: &str, id: &str, bin_at: Option<i64>) -> Result<Row> {
    db.query_row("SELECT seq,id,document FROM aws_ebs_resources WHERE id=? AND kind=? AND region=? AND (json_extract(document,'$.Bin') IS NULL OR json_extract(document,'$.Bin.Exit')>?)",
 params![id,kind,region,bin_at],Row::scan).optional()?.ok_or_else(||Error(if kind=="volume"{"InvalidVolume.NotFound"}else{"InvalidSnapshot.NotFound"},format!("The {kind} '{id}' does not exist.")))
}
fn list<T>(
    db: &Connection,
    kind: &str,
    region: &str,
    mut read: impl FnMut(Row) -> Result<T>,
) -> Result<Vec<T>> {
    let mut stmt=db.prepare("SELECT seq,id,document FROM aws_ebs_resources WHERE kind=? AND region=? AND json_extract(document,'$.Bin') IS NULL ORDER BY seq")?;
    stmt.query_map([kind, region], Row::scan)?
        .map(|row| read(row?))
        .collect()
}
pub(crate) fn volumes(db: &Connection, region: &str) -> Result<Vec<Volume>> {
    list(db, "volume", region, |row| row.volume(region))
}
pub(crate) fn snapshots(db: &Connection, region: &str, now: i64) -> Result<Vec<Snapshot>> {
    list(db, "snapshot", region, |row| {
        let mut s = row.snapshot(region, now)?;
        s.blocks = count_blocks(db, &s.id)?;
        Ok(s)
    })
}
fn count_blocks(db: &Connection, id: &str) -> Result<i64> {
    Ok(db.query_row(
        "SELECT count(*) FROM aws_ebs_block_map WHERE owner=?",
        [id],
        |r| r.get(0),
    )?)
}
fn usable(db: &Connection, region: &str, id: &str, now: i64) -> Result<Snapshot> {
    let s = find(db, "snapshot", region, id, None)?.snapshot(region, now)?;
    if s.state != "completed" {
        return Err(Error(
            "IncorrectState",
            format!("The snapshot '{id}' is {}, not completed.", s.state),
        ));
    }
    if s.storage_tier == "archive" {
        return Err(Error(
            "IncorrectState",
            format!("The snapshot '{id}' is archived; restore it with RestoreSnapshotTier first."),
        ));
    }
    Ok(s)
}

fn sweep(tx: &Transaction<'_>, now: i64) -> Result<()> {
    tx.execute(
        "DELETE FROM aws_ebs_resources WHERE json_extract(document,'$.Bin.Exit')<=?",
        [now],
    )?;
    tx.execute("DELETE FROM aws_ebs_blocks WHERE NOT EXISTS(SELECT 1 FROM aws_ebs_block_map m WHERE m.checksum=aws_ebs_blocks.checksum)",[])?;
    Ok(())
}
fn one(n: usize) -> Result<()> {
    if n == 1 { Ok(()) } else { Err(internal()) }
}
fn update(tx: &Transaction<'_>, id: &str, doc: &impl Serialize) -> Result<()> {
    one(tx.execute(
        "UPDATE aws_ebs_resources SET document=? WHERE id=?",
        params![encode(doc), id],
    )?)
}
struct Insert<'a> {
    kind: &'static str,
    region: &'a str,
    id: &'a str,
    token: &'a str,
    digest: String,
    from: &'a str,
}
fn insert(tx: &Transaction<'_>, now: i64, row: Insert<'_>, doc: &impl Serialize) -> Result<()> {
    sweep(tx, now)?;
    let kind = row.kind;
    let (limit, code) = if kind == "snapshot" {
        (500, "SnapshotLimitExceeded")
    } else {
        (100, "VolumeLimitExceeded")
    };
    let held: i64 = tx.query_row(
        "SELECT count(*) FROM aws_ebs_resources WHERE kind=?",
        [kind],
        |r| r.get(0),
    )?;
    if held >= limit {
        return Err(Error(
            code,
            format!(
                "The simulator holds at most {limit} EBS {kind}s per team, with those in the Recycle Bin."
            ),
        ));
    }
    tx.execute(
        "INSERT INTO aws_ebs_resources(id,kind,region,token,request,document) VALUES(?,?,?,?,?,?)",
        params![
            row.id,
            kind,
            row.region,
            (!row.token.is_empty()).then_some(row.token),
            row.digest,
            encode(doc)
        ],
    )?;
    tx.execute("INSERT INTO aws_ebs_block_map(owner,block,checksum,changed) SELECT ?,block,checksum,0 FROM aws_ebs_block_map WHERE owner=?",[row.id,row.from])?;
    Ok(())
}
pub(crate) fn snapshot_volume(tx: &Transaction<'_>, now: i64, mut s: Snapshot) -> Result<Snapshot> {
    let v = find(tx, "volume", &s.region, &s.volume_id, None)?.volume(&s.region)?;
    s.size_gib = v.size_gib;
    s.lineage = v.lineage;
    complete(tx, now, s, &v.id)
}
pub(crate) fn copy_snapshot(
    tx: &Transaction<'_>,
    now: i64,
    mut s: Snapshot,
    source_region: &str,
    source_id: &str,
) -> Result<Snapshot> {
    let source = usable(tx, source_region, source_id, now)?;
    s.volume_id = "vol-ffffffff".into();
    s.copied = true;
    s.size_gib = source.size_gib;
    s.lineage = if source_region == s.region {
        source.lineage
    } else {
        s.id.clone()
    };
    complete(tx, now, s, source_id)
}
fn complete(tx: &Transaction<'_>, now: i64, mut s: Snapshot, from: &str) -> Result<Snapshot> {
    s.state = "completed".into();
    s.started = stamp(now)?;
    s.completed = s.started.clone();
    s.storage_tier = "standard".into();
    insert(
        tx,
        now,
        Insert {
            kind: "snapshot",
            region: &s.region,
            id: &s.id,
            token: "",
            digest: crate::sdk::digest_text(&[]),
            from,
        },
        &s,
    )?;
    s.blocks = count_blocks(tx, &s.id)?;
    Ok(s)
}
