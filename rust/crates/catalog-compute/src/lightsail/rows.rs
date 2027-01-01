//! The stored disks, static IPs and instances. An attachment is the host
//! column alone: the table itself allows one host for a disk or a static IP,
//! one static IP for an instance and one disk for each path.
use rusqlite::{Connection, Params, Row as Record, Transaction, params};
use serde_json::value::RawValue;
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    attach::text,
    dispatch::Fields,
    raw::{self, Raw},
    store::{Error, Result, write},
};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Kind {
    Disk,
    StaticIp,
    Instance,
}
impl Kind {
    pub fn name(self) -> &'static str {
        match self {
            Self::Disk => "Disk",
            Self::StaticIp => "StaticIp",
            Self::Instance => "Instance",
        }
    }
    pub fn label(self) -> &'static str {
        match self {
            Self::Disk => "disk",
            Self::StaticIp => "static IP",
            Self::Instance => "instance",
        }
    }
    fn parse(name: &str) -> Result<Self> {
        [Self::Disk, Self::StaticIp, Self::Instance]
            .into_iter()
            .find(|kind| kind.name() == name)
            .ok_or(Error::Invalid("invalid stored Lightsail kind"))
    }
}

pub(super) struct Row {
    pub seq: i64,
    pub kind: Kind,
    pub name: String,
    pub id: String,
    pub document: Fields,
    pub tags: Vec<Raw>,
    /// Of an instance.
    pub state: String,
    /// The name of the instance that a disk or a static IP is attached to.
    pub host: String,
    /// Of an attached disk.
    pub path: String,
}
impl Row {
    /// The Availability Zone that the operation records of the row name.
    pub fn zone(&self) -> &str {
        match (self.kind, self.document.get("location")) {
            (Kind::StaticIp, _) => super::ALL_ZONES,
            (_, Some(Raw::Object(location))) => text(location, "availabilityZone"),
            _ => "",
        }
    }
}

const SELECT: &str = "SELECT r.seq,r.kind,r.name,r.id,r.document,r.tags,r.state,h.name,r.path FROM aws_lightsail_resources r LEFT JOIN aws_lightsail_resources h ON h.seq=r.host WHERE ";

fn scan(record: &Record<'_>) -> Result<Row> {
    let document = raw::json_object(record.get::<_, String>(4)?.as_bytes())
        .map_err(|_| Error::Invalid("invalid stored Lightsail document"))?;
    let tags: String = record.get(5)?;
    let tags = serde_json::from_str::<&RawValue>(&tags)
        .ok()
        .and_then(|tags| raw::read(tags, 0).ok());
    let Some(Raw::Array(tags)) = tags else {
        return Err(Error::Invalid("invalid stored Lightsail tags"));
    };
    let text =
        |column| Ok::<_, Error>(record.get::<_, Option<String>>(column)?.unwrap_or_default());
    Ok(Row {
        seq: record.get(0)?,
        kind: Kind::parse(&record.get::<_, String>(1)?)?,
        name: record.get(2)?,
        id: record.get(3)?,
        document,
        tags,
        state: text(6)?,
        host: text(7)?,
        path: text(8)?,
    })
}

fn select(db: &Connection, condition: &str, args: impl Params) -> Result<Vec<Row>> {
    let mut statement = db.prepare(&format!("{SELECT}{condition}"))?;
    let mut records = statement.query(args)?;
    let mut rows = Vec::new();
    while let Some(record) = records.next()? {
        rows.push(scan(record)?);
    }
    Ok(rows)
}

/// The row of a name in a Region, of any kind.
pub(super) fn find(db: &Connection, region: &str, name: &str) -> Result<Option<Row>> {
    Ok(select(db, "r.region=? AND r.name=?", [region, name])?.pop())
}

/// What is attached to an instance, in creation order.
pub(super) fn attached(db: &Connection, host: &Row) -> Result<Vec<Row>> {
    select(db, "r.host=? ORDER BY r.seq", [host.seq])
}

pub(super) fn page(
    db: &Connection,
    region: &str,
    kind: Kind,
    after: i64,
    limit: i64,
) -> Result<Vec<Row>> {
    select(
        db,
        "r.region=? AND r.kind=? AND r.seq>? ORDER BY r.seq LIMIT ?",
        params![region, kind.name(), after, limit],
    )
}

pub(super) fn count(tx: &Transaction<'_>, region: &str, kind: Kind) -> Result<i64> {
    Ok(tx.query_row(
        "SELECT count(*) FROM aws_lightsail_resources WHERE region=? AND kind=?",
        [region, kind.name()],
        |row| row.get(0),
    )?)
}

pub(super) fn taken(tx: &Transaction<'_>, region: &str, name: &str) -> Result<bool> {
    Ok(tx.query_row(
        "SELECT count(*) FROM aws_lightsail_resources WHERE region=? AND name=?",
        [region, name],
        |row| Ok(row.get::<_, i64>(0)? != 0),
    )?)
}

/// The addresses of the static IPs of every Region.
pub(super) fn addresses(tx: &Transaction<'_>) -> Result<BTreeSet<String>> {
    let mut statement = tx.prepare(
        "SELECT json_extract(document,'$.ipAddress') FROM aws_lightsail_resources WHERE kind='StaticIp'",
    )?;
    let mut rows = statement.query([])?;
    let mut used = BTreeSet::new();
    while let Some(row) = rows.next()? {
        used.extend(row.get::<_, Option<String>>(0)?);
    }
    Ok(used)
}

/// The space of the attached disks of a Region, with one more disk.
pub(super) fn attached_gb(tx: &Transaction<'_>, region: &str, disk: &Row) -> Result<i64> {
    Ok(tx.query_row(
        "SELECT coalesce(sum(CASE WHEN json_valid(document) THEN json_extract(document,'$.sizeInGb') END),0)
         FROM aws_lightsail_resources WHERE region=? AND kind='Disk' AND (host IS NOT NULL OR seq=?)",
        params![region, disk.seq],
        |row| row.get(0),
    )?)
}

fn json(value: &Raw) -> Result<String> {
    String::from_utf8(raw::encode(value)?).map_err(|_| Error::Invalid("Lightsail JSON"))
}

/// The sequence number of the row is that of the table.
pub(super) fn insert(tx: &Transaction<'_>, region: &str, row: &Row) -> Result<()> {
    write::exactly_one(tx.execute(
        "INSERT INTO aws_lightsail_resources(region,kind,name,id,document,tags,state) VALUES(?,?,?,?,?,?,nullif(?,''))",
        params![
            region,
            row.kind.name(),
            row.name,
            row.id,
            json(&Raw::Object(row.document.clone()))?,
            json(&Raw::Array(row.tags.clone()))?,
            row.state
        ],
    ))
}

pub(super) fn delete(tx: &Transaction<'_>, region: &str, row: &Row) -> Result<()> {
    write::exactly_one(tx.execute(
        "DELETE FROM aws_lightsail_resources WHERE seq=? AND region=?",
        params![row.seq, region],
    ))
}

pub(super) fn set_state(tx: &Transaction<'_>, row: &Row, state: &str) -> Result<()> {
    write::exactly_one(tx.execute(
        "UPDATE aws_lightsail_resources SET state=? WHERE seq=?",
        params![state, row.seq],
    ))
}

pub(super) fn set_host(
    tx: &Transaction<'_>,
    row: &Row,
    host: Option<&Row>,
    path: Option<&str>,
) -> Result<()> {
    write::exactly_one(tx.execute(
        "UPDATE aws_lightsail_resources SET host=?, path=? WHERE seq=?",
        params![host.map(|host| host.seq), path, row.seq],
    ))
}

pub(super) fn set_tags(tx: &Transaction<'_>, row: &Row, tags: Vec<Raw>) -> Result<()> {
    write::exactly_one(tx.execute(
        "UPDATE aws_lightsail_resources SET tags=? WHERE seq=?",
        params![json(&Raw::Array(tags))?, row.seq],
    ))
}
