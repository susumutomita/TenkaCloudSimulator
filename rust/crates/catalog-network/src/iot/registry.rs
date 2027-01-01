//! What every part of AWS IoT shares: the names of its resources, the rows of
//! the registry and the refusals.
use rusqlite::{Connection, OptionalExtension};
use tenka_sim_aws_catalog::{
    attach::fault,
    lookup::Lookup,
    references::{Error, Result},
    store::{self, Row, read},
    value::{Failure, stamp},
};
use time::OffsetDateTime;

pub(super) fn sql(error: rusqlite::Error) -> Error {
    store::Error::from(error).into()
}

pub(super) fn request(message: impl Into<String>) -> Failure {
    fault("validation", "InvalidRequestException", message)
}

pub(super) fn missing(message: impl Into<String>) -> Failure {
    fault("notfound", "ResourceNotFoundException", message)
}

pub(super) fn arn(q: &Lookup<'_, '_, '_, '_>, kind: &str, name: &str) -> String {
    named(&q.call.region, q.env.account, kind, name)
}

pub(super) fn named(region: &str, account: &str, kind: &str, name: &str) -> String {
    format!("arn:aws:iot:{region}:{account}:{kind}/{name}")
}

pub(super) fn millis(now: OffsetDateTime) -> i64 {
    now.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}

/// A stored moment in the text form that the output projection reads.
pub(super) fn stamped(ms: i64) -> String {
    OffsetDateTime::from_unix_timestamp_nanos(i128::from(ms) * 1_000_000)
        .map(stamp::format)
        .unwrap_or_default()
}

pub(super) struct Target<'a> {
    region: &'a str,
    account: &'a str,
    pub kind: &'a str,
    name: &'a str,
}

/// Split the ARN of a thing or a thing group of this partition.
pub(super) fn target(arn: &str) -> Option<Target<'_>> {
    let rest = arn.strip_prefix("arn:aws:iot:")?;
    let mut parts = rest.splitn(3, ':');
    let (region, account) = (parts.next()?, parts.next()?);
    let (kind, name) = parts.next()?.split_once('/')?;
    let plain = |b: u8| b.is_ascii_alphanumeric() || matches!(b, b':' | b'_' | b'-');
    (matches!(kind, "thing" | "thinggroup")
        && (1..=128).contains(&name.len())
        && name.bytes().all(plain))
    .then_some(Target {
        region,
        account,
        kind,
        name,
    })
}

/// The live row of a thing or a thing group that an ARN of this Region and
/// account names.
pub(super) fn row(
    db: &Connection,
    region: &str,
    account: &str,
    arn: &str,
    kind: &str,
) -> Result<Row> {
    let label = if kind == "thing" {
        "Thing"
    } else {
        "Thing group"
    };
    let found = target(arn).filter(|t| {
        t.region == region && t.account == account && t.kind.eq_ignore_ascii_case(kind)
    });
    let Some(found) = found else {
        return Err(missing(format!("{label} {arn} does not exist.")).into());
    };
    match read::find_by(db, "iot", region, kind, "", found.name, "name") {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            Err(missing(format!("{label} {} does not exist.", found.name)).into())
        }
        other => Ok(other?),
    }
}

/// The name of the live thing group with this identifier.
pub(super) fn group_name(db: &Connection, region: &str, id: &str) -> Result<Option<String>> {
    db.query_row(
        "SELECT name FROM aws_catalog_resources WHERE service='iot' AND region=? AND kind='thingGroup' AND parent='' AND id=?",
        [region, id],
        |row| row.get(0),
    )
    .optional()
    .map_err(sql)
}
