//! Operator-provided records and operator-only catalog controls.
//! Loading files is a startup host responsibility. Service hooks receive
//! only the validated records and the simulator clock.
mod files;
pub use files::{FILE_LIMIT, FileInfo, FileSource, document, read_document, read_file, records};
#[cfg(test)]
mod tests;

use crate::{
    Service,
    dispatch::Fields,
    generate::Environment,
    lookup::Lookup,
    members::text,
    raw::Raw,
    references::Error,
    route::Index,
    store::{self, Row},
};
use http::StatusCode;
use serde_json::Value;
use time::OffsetDateTime;

pub const SUPPLIED_REGION: &str = "$region";

/// Resolve the exact function sites named by the declaration. An unknown
/// site is a configuration error, distinct from an empty operator file.
pub trait Hooks {
    fn supplied(&self, site: &str) -> store::Result<&[Fields]>;
    fn advance(&self, site: &str, document: &mut Fields, now: OffsetDateTime) -> store::Result<()>;
}

fn site<'a>(res: &'a Value, key: &str) -> store::Result<Option<&'a str>> {
    match &res[key] {
        Value::Null => Ok(None),
        Value::String(name) if !name.is_empty() => Ok(Some(name)),
        _ => Err(store::Error::Invalid("invalid operator hook declaration")),
    }
}

pub fn advance(
    res: &Value,
    row: &mut Row,
    now: OffsetDateTime,
    hooks: &dyn Hooks,
) -> store::Result<()> {
    if let Some(name) = site(res, "At")? {
        let now = now
            .to_offset(time::UtcOffset::UTC)
            .replace_millisecond(now.millisecond())
            .expect("millisecond from a valid timestamp");
        hooks.advance(name, &mut row.document, now)?;
    }
    Ok(())
}

pub fn current(
    q: &Lookup<'_, '_, '_, '_>,
    res: &Value,
    rows: Vec<Row>,
    hooks: &dyn Hooks,
) -> store::Result<Vec<Row>> {
    materialize(
        &q.call.service.definition().model,
        q.env,
        q.input,
        res,
        rows,
        hooks,
    )
}

fn materialize(
    model: &str,
    env: &Environment<'_>,
    input: &Fields,
    res: &Value,
    mut rows: Vec<Row>,
    hooks: &dyn Hooks,
) -> store::Result<Vec<Row>> {
    if let Some(name) = site(res, "Supplied")? {
        rows.clear();
        for (index, record) in hooks.supplied(name)?.iter().enumerate() {
            if let Some(region) = record.get(SUPPLIED_REGION)
                && !matches!(region,Raw::String(r) if r==env.region)
            {
                continue;
            }
            let member = |key| match record.get(text(res, key)) {
                Some(Raw::String(s)) => s.clone(),
                _ => String::new(),
            };
            let mut row = Row {
                service: model.into(),
                region: env.region.into(),
                kind: text(res, "Kind").into(),
                id: member("IDMember"),
                name: member("NameMember"),
                document: record.clone(),
                seq: (index + 1) as i64,
                ..Row::default()
            };
            row.document.remove(SUPPLIED_REGION);
            if row.name.is_empty() {
                row.name.clone_from(&row.id);
            }
            row.arn = env.arn(text(res, "ARN"), &row, None, input);
            let key = text(res, "ARNMember");
            if !key.is_empty() {
                row.document
                    .insert(key.into(), Raw::String(row.arn.clone()));
            }
            rows.push(row);
        }
    }
    for row in &mut rows {
        advance(res, row, env.now, hooks)?;
    }
    Ok(rows)
}

pub fn supplied_row(rows: Vec<Row>, matches: impl FnMut(&Row) -> bool) -> store::Result<Row> {
    rows.into_iter()
        .find(matches)
        .ok_or_else(|| rusqlite::Error::QueryReturnedNoRows.into())
}

/// Only the operator's authenticated server route may use this binding.
/// It intentionally has no SDK operation, principal or IAM authority.
pub struct Request<'a> {
    pub service: &'a Service,
    pub region: &'a str,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Refusal {
    pub status: StatusCode,
    pub message: String,
}

pub fn request<'a>(
    index: &'a Index,
    regions: &[String],
    model: &str,
    region: &'a str,
) -> Result<Request<'a>, Refusal> {
    let service = index
        .services()
        .iter()
        .find(|s| s.definition().model == model);
    match service {
        Some(service) if regions.iter().any(|r| r == region) => Ok(Request { service, region }),
        _ => Err(Refusal {
            status: StatusCode::BAD_REQUEST,
            message: format!("Region {} is not served.", quote(region)),
        }),
    }
}

/// Keep database and internal errors for the server's own error handler.
pub fn refusal(error: Error) -> Result<Refusal, Error> {
    let fault = match error {
        Error::Modeled(f) => f.fault,
        Error::Store(store::Error::Fault(f) | store::Error::Modeled(f, _)) => f,
        other => return Err(other),
    };
    let status = match fault.kind.as_str() {
        "notfound" => StatusCode::NOT_FOUND,
        "limit" => StatusCode::CONFLICT,
        _ => StatusCode::BAD_REQUEST,
    };
    Ok(Refusal {
        status,
        message: fault.message,
    })
}

// Unlike clipped Query parameter names, an operator region is quoted in full.
pub(crate) fn quote(region: &str) -> String {
    use std::fmt::Write;
    static PRINTABLE: std::sync::LazyLock<regex::Regex> =
        std::sync::LazyLock::new(|| regex::Regex::new(r"[\pL\pM\pN\pP\pS]").unwrap());
    let mut out = String::from("\"");
    for c in region.chars() {
        match c {
            '\x07' => out.push_str("\\a"),
            '\x08' => out.push_str("\\b"),
            '\t' => out.push_str("\\t"),
            '\n' => out.push_str("\\n"),
            '\x0b' => out.push_str("\\v"),
            '\x0c' => out.push_str("\\f"),
            '\r' => out.push_str("\\r"),
            '"' | '\\' => {
                out.push('\\');
                out.push(c);
            }
            c if c.is_ascii_control() => write!(out, "\\x{:02x}", c as u32).unwrap(),
            c if !c.is_ascii() && !PRINTABLE.is_match(c.encode_utf8(&mut [0; 4])) => {
                if c as u32 <= 0xffff {
                    write!(out, "\\u{:04x}", c as u32).unwrap()
                } else {
                    write!(out, "\\U{:08x}", c as u32).unwrap()
                }
            }
            c => out.push(c),
        }
    }
    out.push('"');
    out
}
