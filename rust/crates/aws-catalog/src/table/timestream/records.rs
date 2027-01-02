//! Single-measure records. Every lookup uses the authorized table generation.
use super::{Failure, Fault, Fields, Raw, prune, store};
use crate::{lookup::Lookup, mutation, references::Result};
use rusqlite::{OptionalExtension, Transaction};

struct Record<'a> {
    measure: &'a str,
    kind: &'a str,
    value: String,
    dims: String,
    stamp: i64,
    version: i64,
}

fn text(v: Option<&Raw>) -> Option<&str> {
    match v {
        Some(Raw::String(s)) => Some(s),
        _ => None,
    }
}

fn dimensions(
    common: &Fields,
    item: &Fields,
    mut size: usize,
) -> std::result::Result<String, &'static str> {
    let mut dims = Fields::new();
    for source in [common, item] {
        let Some(Raw::Array(list)) = source.get("Dimensions") else {
            continue;
        };
        for d in list {
            let Raw::Object(d) = d else {
                return Err("Invalid dimension count or size");
            };
            let name = text(d.get("Name")).unwrap_or_default();
            let value = text(d.get("Value")).unwrap_or_default();
            if name.is_empty()
                || name.len() > 60
                || value.is_empty()
                || value.len() > 256
                || dims.len() >= 128
            {
                return Err("Invalid dimension count or size");
            }
            if dims.contains_key(name) {
                return Err("Dimension names must be unique across common and record attributes");
            }
            let lower = name.to_lowercase();
            if lower.starts_with("measure_value")
                || matches!(lower.as_str(), "time" | "measure_name")
            {
                return Err("Reserved dimension name");
            }
            size += name.len() + value.len();
            dims.insert(name.into(), Raw::String(value.into()));
        }
    }
    if size > 2048 {
        return Err("The record exceeds the 2 KiB record-size limit");
    }
    let bytes = crate::raw::encode(&Raw::Object(dims)).map_err(|_| "Invalid dimensions")?;
    String::from_utf8(bytes).map_err(|_| "Invalid dimensions")
}

fn parse<'a>(
    common: &'a Fields,
    item: &'a Fields,
) -> std::result::Result<Record<'a>, &'static str> {
    let field = |k: &str| item.get(k).or_else(|| common.get(k));
    let measure = text(field("MeasureName"))
        .filter(|s| !s.is_empty() && s.len() <= 256)
        .ok_or("Provide a single measure name of up to 256 bytes")?;
    let kind = text(field("MeasureValueType"))
        .filter(|s| !s.is_empty())
        .unwrap_or("DOUBLE");
    if field("MeasureValues").is_some() {
        return Err("Multi-measure records are unavailable");
    }
    let value = text(field("MeasureValue"))
        .filter(|s| !s.is_empty())
        .ok_or("MeasureValue is required")?;
    let value = match kind {
        "DOUBLE" => value
            .parse::<f64>()
            .ok()
            .filter(|v| v.is_finite())
            .map(crate::xml::float)
            .ok_or("Specify a finite DOUBLE")?,
        "BIGINT" => value
            .parse::<i64>()
            .map_err(|_| "Specify a BIGINT")?
            .to_string(),
        "BOOLEAN" => value
            .to_ascii_lowercase()
            .parse::<bool>()
            .map_err(|_| "Specify true or false")?
            .to_string(),
        "VARCHAR" => value.to_owned(),
        _ => return Err("Use a scalar DOUBLE, BIGINT, BOOLEAN or VARCHAR"),
    };
    let factor = match text(field("TimeUnit")).unwrap_or_default() {
        "" | "MILLISECONDS" => 1_000_000,
        "SECONDS" => 1_000_000_000,
        "MICROSECONDS" => 1000,
        "NANOSECONDS" => 1,
        _ => return Err("Unsupported TimeUnit"),
    };
    let stamp = text(field("Time"))
        .and_then(|s| s.parse::<i64>().ok())
        .filter(|n| *n >= 0)
        .and_then(|n| n.checked_mul(factor))
        .ok_or("Time must be a representable nonnegative epoch value")?;
    let version = match field("Version") {
        None => 1,
        Some(Raw::Number(n)) => n.parse::<i64>().unwrap_or_default(),
        _ => 0,
    };
    if version < 1 {
        return Err("Version must be positive");
    }
    let dims = dimensions(common, item, measure.len() + value.len() + 8)?;
    Ok(Record {
        measure,
        kind,
        value,
        dims,
        stamp,
        version,
    })
}

struct Batch<'a> {
    tx: &'a Transaction<'a>,
    seq: i64,
    now: i64,
    window: i64,
    global: i64,
    local: i64,
}

impl Batch<'_> {
    fn save(&mut self, r: Record<'_>) -> store::Result<Option<(&'static str, i64)>> {
        if r.stamp <= self.now - self.window || r.stamp > self.now.saturating_add(900_000_000_000) {
            return Ok(Some((
                "Timestamp lies outside the current memory-store window.",
                0,
            )));
        }
        let prior=self.tx.query_row("SELECT version,kind FROM aws_timestream_records WHERE table_seq=? AND stamp=? AND dims=? AND measure=?",(self.seq,r.stamp,&r.dims,r.measure),|row|Ok((row.get::<_,i64>(0)?,row.get::<_,String>(1)?))).optional()?;
        if let Some((version, kind)) = prior {
            if r.version <= version || kind != r.kind {
                return Ok(Some((
                    "Specify a greater version and preserve the stored measure type.",
                    version,
                )));
            }
        } else {
            let kind=self.tx.query_row("SELECT kind FROM aws_timestream_records WHERE table_seq=? AND measure=? LIMIT 1",(self.seq,r.measure),|row|row.get::<_,String>(0)).optional()?;
            if kind.is_some_and(|v| v != r.kind) {
                return Ok(Some(("Use the existing measure's scalar type.", 0)));
            }
            if self.local >= 128 || self.global >= 1024 {
                return Ok(Some(("Local table or team record limit reached.", 0)));
            }
            self.local += 1;
            self.global += 1;
        }
        let expires = r
            .stamp
            .checked_add(self.window)
            .ok_or(store::Error::Invalid("invalid Timestream expiry"))?;
        self.tx.execute("INSERT INTO aws_timestream_records(table_seq,stamp,dims,measure,kind,value,version,expires) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(table_seq,stamp,dims,measure) DO UPDATE SET value=excluded.value,version=excluded.version,expires=excluded.expires",(self.seq,r.stamp,r.dims,r.measure,r.kind,r.value,r.version,expires))?;
        Ok(None)
    }
}

/// The ARN of a table, from the names that a request or a statement has.
pub fn table_arn(q: &Lookup<'_, '_, '_, '_>, db: &str, table: &str) -> Result<String> {
    let named = |name: &str| {
        (1..=256).contains(&name.len())
            && name
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b))
    };
    if !named(db) || !named(table) {
        return Err(Failure::from(Fault::invalid(
            "Use a local Timestream database and table name.",
        ))
        .into());
    }
    Ok(format!(
        "arn:aws:timestream:{}:{}:database/{db}/table/{table}",
        q.call.region, q.env.account
    ))
}

type Rejected = (usize, &'static str, i64);

/// Apply records to the memory store of a table. Each that it does not store
/// comes back with its position, the reason and the version that stands.
pub(crate) fn store(
    tx: &Transaction<'_>,
    table: &store::Row,
    clock: time::OffsetDateTime,
    common: &Fields,
    records: &[Raw],
) -> Result<(usize, Vec<Rejected>)> {
    let (now, window) = prune(tx, table, clock)?;
    let seq = table.seq;
    let (global, local) = tx
        .query_row(
            "SELECT COUNT(*),COUNT(CASE WHEN table_seq=? THEN 1 END) FROM aws_timestream_records",
            [seq],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .map_err(store::Error::from)?;
    let mut batch = Batch {
        tx,
        seq,
        now,
        window,
        global,
        local,
    };
    let mut rejected = Vec::new();
    for (index, item) in records.iter().enumerate() {
        let Raw::Object(item) = item else {
            return Err(store::Error::Invalid("invalid Timestream record").into());
        };
        let reason = match parse(common, item) {
            Ok(record) => batch.save(record)?,
            Err(msg) => Some((msg, 0)),
        };
        if let Some((reason, version)) = reason {
            rejected.push((index, reason, version));
        }
    }
    Ok((records.len() - rejected.len(), rejected))
}

pub(in crate::table) fn write(q: &mut Lookup<'_, '_, '_, '_>) -> Result<Fields> {
    let name = |member: &str| text(q.input.get(member)).unwrap_or_default();
    let arn = table_arn(q, name("DatabaseName"), name("TableName"))?;
    q.auth.authorize(&arn)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let table = store::read::find_arn(&tx, "timestream-write", &arn).map_err(|err| match err {
        store::Error::Database(rusqlite::Error::QueryReturnedNoRows) => store::Error::Modeled(
            Fault {
                kind: "missing".into(),
                message: "The named Timestream table does not exist.".into(),
            },
            "ResourceNotFoundException",
        ),
        other => other,
    })?;
    let records = match q.input.get("Records") {
        Some(Raw::Array(a)) if (1..=100).contains(&a.len()) => a,
        _ => {
            return Err(Failure::from(Fault::invalid(
                "A batch contains between 1 and 100 records.",
            ))
            .into());
        }
    };
    let empty = Fields::new();
    let common = match q.input.get("CommonAttributes") {
        Some(Raw::Object(v)) => v,
        _ => &empty,
    };
    let (_, rejected) = store(&tx, &table, q.env.now, common, records)?;
    mutation::commit(q.call.request, tx)?;
    if !rejected.is_empty() {
        let rejected = rejected.into_iter().map(|(index, reason, version)| {
            let mut fields = Fields::from([
                ("RecordIndex".into(), Raw::Number(index.to_string())),
                ("Reason".into(), Raw::String(reason.into())),
            ]);
            if version > 0 {
                fields.insert("ExistingVersion".into(), Raw::Number(version.to_string()));
            }
            Raw::Object(fields)
        });
        return Err(Failure {
            fault: Fault::invalid("One or more records were rejected."),
            code: Some("RejectedRecordsException".into()),
            fields: Fields::from([("RejectedRecords".into(), Raw::Array(rejected.collect()))]),
        }
        .into());
    }
    let count = Raw::Number(records.len().to_string());
    let totals = Fields::from([
        ("MemoryStore".into(), count.clone()),
        ("MagneticStore".into(), Raw::Number("0".into())),
        ("Total".into(), count),
    ]);
    Ok(Fields::from([(
        "RecordsIngested".into(),
        Raw::Object(totals),
    )]))
}
