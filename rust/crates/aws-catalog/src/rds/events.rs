//! RDS events are written in the resource's transaction. Future events
//! remain invisible until the simulator clock reaches the transition.
use super::checks;
use crate::{
    dispatch::Fields,
    lookup::Lookup,
    raw::{Fault, Raw},
    references::Result,
    store::{self, Row, page},
    value::{Canonical, Failure},
};
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};
mod history;
pub(super) use history::{instance_created, parameter};
pub use history::{record, restored};
#[cfg(test)]
mod tests;

const WINDOW: i64 = 14 * 24 * 60 * 60 * 1000;
const OP: &str = "DescribeEvents";

fn millis(time: OffsetDateTime) -> i64 {
    time.unix_timestamp_nanos().div_euclid(1_000_000) as i64
}
fn timestamp(v: &Fields, key: &str) -> std::result::Result<Option<OffsetDateTime>, Failure> {
    let Some(Raw::String(s)) = v.get(key) else {
        return Ok(None);
    };
    // A four-digit input may have crossed a UTC year boundary in storage.
    let t = if let Some(s) = s.strip_prefix("10000-") {
        OffsetDateTime::parse(&format!("2000-{s}"), &Rfc3339)
            .ok()
            .and_then(|t| t.replace_year(10000).ok())
    } else if let Some(s) = s.strip_prefix("-0001-") {
        OffsetDateTime::parse(&format!("1999-{s}"), &Rfc3339)
            .ok()
            .and_then(|t| t.replace_year(-1).ok())
    } else {
        OffsetDateTime::parse(s, &Rfc3339).ok()
    };
    t.map(Some).ok_or_else(crate::authorize::internal)
}
fn integer(input: &Fields, key: &str) -> Option<i64> {
    if let Some(Raw::Number(n)) = input.get(key) {
        n.parse().ok()
    } else {
        None
    }
}
pub fn check(op: &str, v: &mut Fields) -> std::result::Result<(), Failure> {
    if op != OP {
        return Err(crate::authorize::internal());
    }
    checks::no_filters(v)?;
    if v.contains_key("Filters") {
        return Err(Fault::invalid("Filters is not supported: the API reference states that DescribeEvents does not support it currently.").into());
    }
    checks::lower(v, "SourceIdentifier");
    if v.contains_key("SourceIdentifier") && !v.contains_key("SourceType") {
        return Err(Fault::invalid("SourceType is required with SourceIdentifier.").into());
    }
    let start = timestamp(v, "StartTime")?;
    if let (Some(start), Some(end)) = (start, timestamp(v, "EndTime")?)
        && end < start
    {
        return Err(Fault::invalid("EndTime must not be before StartTime.").into());
    }
    if let Some(n) = integer(v, "Duration")
        && (start.is_some() || !(1..=20160).contains(&n))
    {
        return Err(Fault::invalid(
            "Duration is 1 to 20160 minutes and cannot be combined with StartTime.",
        )
        .into());
    }
    checks::max_records(v)
}

pub(super) fn token(message: &str) -> Failure {
    Fault {
        kind: "token".into(),
        message: message.into(),
    }
    .into()
}
pub(super) fn invalid_token() -> Failure {
    token("Invalid pagination token for this request.")
}
pub(super) struct Paging<'a> {
    op: &'a str,
    region: &'a str,
    scope: String,
    pub after: Option<i64>,
    pub limit: usize,
}
impl<'a> Paging<'a> {
    pub fn new(op: &'a str, region: &'a str, input: &Fields, group: Option<&Row>) -> Result<Self> {
        let stored = input
            .iter()
            .filter(|(k, _)| !matches!(k.as_str(), "Marker" | "MaxRecords"))
            .map(|(k, v)| (k.clone(), Canonical::Document(v.clone())))
            .collect();
        let mut scope = store::fingerprint(&stored, &[]).map_err(Failure::from)?;
        if let Some(row) = group {
            // fmt.Sprint inserts a space only between the adjacent integers.
            scope = format!("{scope}{} {}", row.seq, row.generation);
        }
        let after = match input.get("Marker") {
            Some(Raw::String(s)) if !s.is_empty() => {
                Some(page::page_after(s, op, region, &scope).ok_or_else(invalid_token)?)
            }
            _ => None,
        };
        Ok(Self {
            scope,
            op,
            region,
            after,
            limit: integer(input, "MaxRecords").unwrap_or(100) as usize,
        })
    }
    pub fn mark(&self, out: &mut Fields, last: i64) {
        out.insert(
            "Marker".into(),
            Raw::String(page::page_token(self.op, self.region, &self.scope, last)),
        );
    }
}

pub fn run(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    if q.call.name != OP {
        return Err(crate::authorize::internal().into());
    }
    q.auth.authorize("*")?;
    describe(q.db, &q.call.region, q.input, q.env.now)
}

fn describe(db: &Connection, region: &str, input: &Fields, now: OffsetDateTime) -> Result<Fields> {
    let page = Paging::new(OP, region, input, None)?;
    let end = millis(timestamp(input, "EndTime")?.unwrap_or(now).min(now));
    let start = timestamp(input, "StartTime")?
        .map(millis)
        .unwrap_or_else(|| end - integer(input, "Duration").unwrap_or(60) * 60_000);
    let boundary = if let Some(seq) = page.after {
        db.query_row("SELECT at_ms FROM aws_rds_events WHERE seq=?", [seq], |r| {
            r.get::<_, i64>(0)
        })
        .optional()
        .map_err(store::Error::from)?
        .ok_or_else(|| {
            token("The event that this pagination token continues after is no longer stored.")
        })?
    } else {
        i64::MIN
    };
    let filter = |key: &str| match input.get(key) {
        Some(Raw::String(s)) => Some(s.as_str()),
        _ => None,
    };
    let mut stmt = db
        .prepare(
            "SELECT seq,at_ms,arn,source_type,source,category,message FROM aws_rds_events
        WHERE region=?1 AND at_ms>=?2 AND at_ms<=?3 AND (?4 IS NULL OR source_type=?4)
        AND (?5 IS NULL OR source=?5) AND (at_ms,seq)>(?6,?7) ORDER BY at_ms,seq",
        )
        .map_err(store::Error::from)?;
    let rows = stmt
        .query_map(
            params![
                region,
                start.max(millis(now) - WINDOW),
                end,
                filter("SourceType"),
                filter("SourceIdentifier"),
                boundary,
                page.after.unwrap_or_default()
            ],
            |r| {
                Ok((
                    r.get::<_, i64>(0)?,
                    r.get::<_, i64>(1)?,
                    r.get::<_, String>(2)?,
                    r.get::<_, String>(3)?,
                    r.get::<_, String>(4)?,
                    r.get::<_, String>(5)?,
                    r.get::<_, String>(6)?,
                ))
            },
        )
        .map_err(store::Error::from)?;
    let mut out = Fields::new();
    let mut items = Vec::new();
    let mut last = 0;
    for row in rows {
        let (seq, at, arn, kind, name, category, message) = row.map_err(store::Error::from)?;
        let category = Raw::String(category);
        if let Some(Raw::Array(cats)) = input.get("EventCategories")
            && !cats.is_empty()
            && !cats.contains(&category)
        {
            continue;
        }
        if items.len() == page.limit {
            page.mark(&mut out, last);
            break;
        }
        let t = OffsetDateTime::from_unix_timestamp_nanos(i128::from(at) * 1_000_000)
            .map_err(|_| crate::authorize::internal())?;
        let date = format!(
            "{:04}-{:02}-{:02}T{:02}:{:02}:{:02}.{:03}Z",
            t.year(),
            u8::from(t.month()),
            t.day(),
            t.hour(),
            t.minute(),
            t.second(),
            t.millisecond()
        );
        items.push(Raw::Object(Fields::from([
            ("SourceIdentifier".into(), Raw::String(name)),
            ("SourceType".into(), Raw::String(kind)),
            ("SourceArn".into(), Raw::String(arn)),
            ("Message".into(), Raw::String(message)),
            ("EventCategories".into(), Raw::Array(vec![category])),
            ("Date".into(), Raw::String(date)),
        ])));
        last = seq;
    }
    out.insert("Events".into(), Raw::Array(items));
    Ok(out)
}
