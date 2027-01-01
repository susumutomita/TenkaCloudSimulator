//! Assets and S3 jobs of AWS Data Exchange. Data sets and revisions are
//! generic catalog rows. An asset and a job belong to a revision by a foreign
//! key, so they go with it in one transaction.
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use tenka_sim_aws_catalog::{
    attach::{Attachment, Hook, fault, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::{Error, Result},
    store::{self, Row, read},
    value::{Failure, stamp},
};
use time::OffsetDateTime;

mod assets;
mod jobs;
mod request;
mod transfer;

pub(crate) const HOOKS: &[Attachment] = &[
    ("dataexchange.CreateJob.check", Hook::Check(request::check)),
    ("dataexchange.CreateJob.handle", Hook::Handle(jobs::create)),
    ("dataexchange.GetJob.handle", Hook::Handle(jobs::get)),
    ("dataexchange.ListJobs.handle", Hook::Handle(jobs::list)),
    (
        "dataexchange.StartJob.handle",
        Hook::Handle(transfer::start),
    ),
    ("dataexchange.CancelJob.handle", Hook::Handle(jobs::cancel)),
    ("dataexchange.GetAsset.handle", Hook::Handle(assets::get)),
    (
        "dataexchange.ListRevisionAssets.handle",
        Hook::Handle(assets::list),
    ),
    (
        "dataexchange.UpdateAsset.handle",
        Hook::Handle(assets::update),
    ),
    (
        "dataexchange.DeleteAsset.handle",
        Hook::Handle(assets::delete),
    ),
];

// Limits of the simulator. The AWS quotas are larger.
const ASSET_BYTES: usize = 1 << 20;
const REVISION_ASSETS: i64 = 32;
const TEXT_BYTES: usize = 1024;
/// A Region holds at most this many bytes of assets and job records.
const REGION_BYTES: i64 = 32 << 20;
/// What a job that can still record errors counts for them.
const ERROR_RESERVE: usize = 16 << 10;

const SERVICE: &str = "dataexchange";

/// Refuse bytes beyond what a Region holds in assets and job records.
fn room(tx: &Transaction<'_>, region: &str, more: usize) -> Result<()> {
    let used: i64 = tx.query_row(
        "SELECT
 coalesce((SELECT sum(a.size) FROM aws_dx_assets a JOIN aws_catalog_resources r ON r.arn=a.revision WHERE r.region=?1),0)
 +coalesce((SELECT sum(length(CAST(details AS BLOB))+CASE WHEN state='WAITING' THEN ?2 ELSE length(CAST(errors AS BLOB)) END) FROM aws_dx_jobs WHERE region=?1),0)",
        params![region, ERROR_RESERVE as i64],
        |row| row.get(0),
    )?;
    if used.saturating_add(more as i64) > REGION_BYTES {
        return Err(fault(
            "limit",
            "",
            "The simulator stores at most 32 MiB of assets and job records per Region.",
        )
        .into());
    }
    Ok(())
}

/// Text that a name, a bucket or a key may hold.
fn printable(text: &str, limit: usize) -> bool {
    (1..=limit).contains(&text.len())
        && text
            .chars()
            .all(|c| c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}'))
}

fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}

fn named(kind: &str, id: &str) -> Fields {
    Fields::from([
        ("ResourceType".into(), Raw::String(kind.into())),
        ("ResourceId".into(), Raw::String(id.into())),
    ])
}

fn absent(kind: &str, id: &str, what: &str) -> Error {
    Failure {
        fields: named(kind, id),
        ..fault(
            "notfound",
            "ResourceNotFoundException",
            format!("The {what} does not exist in this Region."),
        )
    }
    .into()
}

fn conflict(kind: &str, id: &str, message: impl Into<String>) -> Error {
    Failure {
        fields: named(kind, id),
        ..fault("conflict", "ConflictException", message)
    }
    .into()
}

fn arn(q: &Lookup<'_, '_, '_, '_>, path: &str) -> String {
    format!(
        "arn:aws:dataexchange:{}:{}:{path}",
        q.call.region, q.env.account
    )
}

fn revision_path(data_set: &str, revision: &str) -> String {
    format!("data-sets/{data_set}/revisions/{revision}")
}

fn millis(q: &Lookup<'_, '_, '_, '_>) -> i64 {
    q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}

fn timestamp(ms: i64) -> Result<String> {
    let second =
        OffsetDateTime::from_unix_timestamp(ms.div_euclid(1000)).map_err(|_| internal())?;
    let text = stamp::format(second);
    Ok(format!(
        "{}.{:03}Z",
        text.trim_end_matches('Z'),
        ms.rem_euclid(1000)
    ))
}

/// A data set and its revision, by their documented identifiers.
fn revision(db: &Connection, region: &str, data_set: &str, revision: &str) -> Result<(Row, Row)> {
    let find = |kind: &str, parent: &str, id: &str| match read::find_by(
        db, SERVICE, region, kind, parent, id, "id",
    ) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        found => found.map(Some),
    };
    let owner =
        find("dataSet", "", data_set)?.ok_or_else(|| absent("DATA_SET", data_set, "data set"))?;
    let found = find("revision", data_set, revision)?
        .ok_or_else(|| absent("REVISION", revision, "revision"))?;
    Ok((owner, found))
}

fn finalized(revision: &Row) -> bool {
    revision.document.get("Finalized") == Some(&Raw::Bool(true))
}

fn read_only(revision: &str) -> Error {
    conflict(
        "REVISION",
        revision,
        "The revision is finalized and its assets are read-only.",
    )
}

/// The model bounds the page size and documents no default. This one is the
/// choice of the simulator.
fn page_size(input: &Fields) -> usize {
    match input.get("MaxResults") {
        Some(Raw::Number(digits)) => digits.parse().unwrap_or(100),
        _ => 100,
    }
}

fn bad_token() -> Failure {
    fault(
        "token",
        "",
        "The pagination token is not valid for this request.",
    )
}

/// The identifiers of an asset in the path of a request.
struct Place {
    data_set: String,
    revision: String,
    asset: String,
}
impl Place {
    fn read(input: &Fields) -> Self {
        Self {
            data_set: text(input, "DataSetId").into(),
            revision: text(input, "RevisionId").into(),
            asset: text(input, "AssetId").into(),
        }
    }
    fn path(&self) -> String {
        revision_path(&self.data_set, &self.revision)
    }
}

struct Asset {
    seq: i64,
    id: String,
    name: String,
    size: i64,
    created: i64,
    updated: i64,
}
const ASSET: &str = "seq,id,name,size,created_ms,updated_ms";
impl Asset {
    fn scan(row: &rusqlite::Row<'_>) -> rusqlite::Result<Self> {
        Ok(Self {
            seq: row.get(0)?,
            id: row.get(1)?,
            name: row.get(2)?,
            size: row.get(3)?,
            created: row.get(4)?,
            updated: row.get(5)?,
        })
    }
    fn load(db: &Connection, revision: &str, id: &str) -> Result<Self> {
        db.query_row(
            &format!("SELECT {ASSET} FROM aws_dx_assets WHERE revision=? AND id=?"),
            [revision, id],
            Self::scan,
        )
        .optional()?
        .ok_or_else(|| absent("ASSET", id, "asset"))
    }
}
