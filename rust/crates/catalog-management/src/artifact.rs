//! Report metadata only. No agreements, documents, downloads or term tokens.
use std::collections::BTreeSet;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    operator::{FILE_LIMIT, document},
    project::Projection,
    raw::Raw,
    references::Result,
    store::page::{page_after, page_token},
    value::{Canonical, decode},
};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(super) const HOOKS: &[Attachment] = &[
    ("artifact.ListReports.handle", Hook::Handle(reports)),
    ("artifact.GetReportMetadata.handle", Hook::Handle(reports)),
];
const FILE: &str = "artifact-documents-file";
const LIMIT: usize = 300;

fn arn(id: &str, version: &str) -> String {
    format!("arn:aws:artifact:us-east-1::report/{id}:{version}")
}

// The embedding application supplies the complete immutable metadata file.
// Reject the whole fixture if any row cannot be served.
fn supplied(q: &Lookup<'_, '_, '_, '_>, data: &[u8]) -> Result<Vec<Fields>> {
    if data.len() > FILE_LIMIT as usize {
        return Err(internal().into());
    }
    let mut root = document("Artifact report metadata", data).map_err(|_| internal())?;
    let items = match root.remove("reports") {
        Some(Raw::Array(items)) if items.len() <= LIMIT && root.is_empty() => items,
        _ => return Err(internal().into()),
    };
    let mut records = Vec::with_capacity(items.len());
    let mut ids = BTreeSet::new();
    for item in items {
        let Raw::Object(fields) = &item else {
            return Err(internal().into());
        };
        if ["arn", "deletedAt", "termDocument", "reportDocument"]
            .iter()
            .any(|k| fields.contains_key(*k))
            || fields.contains_key("state") && text(fields, "state") != "PUBLISHED"
        {
            return Err(internal().into());
        }
        for field in ["periodStart", "periodEnd", "createdAt", "lastModifiedAt"] {
            if fields.contains_key(field) {
                let time =
                    OffsetDateTime::parse(text(fields, field), &Rfc3339).map_err(|_| internal())?;
                if !time.nanosecond().is_multiple_of(1_000_000)
                    || !(1..=9999).contains(&time.to_offset(time::UtcOffset::UTC).year())
                {
                    return Err(internal().into());
                }
            }
        }
        let decoded = decode(
            q.call.service.model(),
            "ReportDetail",
            &item,
            "reports",
            &Default::default(),
        )
        .map_err(|_| internal())?;
        let Raw::Object(mut row) = decoded.stored().map_err(|_| internal())? else {
            return Err(internal().into());
        };
        let id = text(&row, "id");
        let Some(Raw::Number(version)) = row.get("version") else {
            return Err(internal().into());
        };
        if id.is_empty() || !ids.insert(id.to_owned()) {
            return Err(internal().into());
        }
        row.insert("arn".into(), Raw::String(arn(id, version)));
        row.insert("state".into(), Raw::String("PUBLISHED".into()));
        records.push(row);
    }
    Ok(records)
}

fn reports(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let list = q.call.name == "ListReports";
    let id = text(q.input, "reportId");
    let version = match input.get("reportVersion") {
        Some(Canonical::Integer(n)) => Some(n.to_string()),
        _ => None,
    };
    if list {
        q.auth.authorize("*")?;
    } else if let Some(v) = &version {
        q.auth.authorize(&arn(id, v))?;
    }
    let data = attach::operator(q).files.get(FILE);
    let rows = match data {
        Some(data) => supplied(q, data)?,
        None => vec![],
    };
    if list {
        let scope = std::str::from_utf8(data.map_or(&[], Vec::as_slice)).map_err(|_| internal())?;
        return page(q, input, scope, rows);
    }
    if let Some(row) = rows.into_iter().find(|r| text(r, "id") == id) {
        let held = text(&row, "arn");
        let visible = match &version {
            Some(v) => held == arn(id, v),
            None => match q.auth.authorize(held) {
                Ok(()) => true,
                Err(e) if e.fault.kind == "denied" => false,
                Err(e) => return Err(e.into()),
            },
        };
        if visible {
            return attach::output(
                q,
                Fields::from([("reportDetails".into(), Raw::Object(row))]),
            );
        }
    }
    if version.is_none() {
        q.auth.authorize(&arn(id, "*"))?;
    }
    Err(attach::fault(
        "notfound",
        "ResourceNotFoundException",
        "The requested report was not found.",
    )
    .into())
}

fn page(
    q: &Lookup<'_, '_, '_, '_>,
    input: &Input,
    scope: &str,
    rows: Vec<Fields>,
) -> Result<Fields> {
    let start = match input.get("nextToken") {
        Some(Canonical::String(token)) => page_after(token, q.call.name, "", scope)
            .and_then(|n| usize::try_from(n).ok())
            .filter(|n| *n > 0 && *n < rows.len())
            .ok_or_else(|| {
                attach::fault("validation", "ValidationException", "Invalid nextToken.")
            })?,
        _ => 0,
    };
    let size = match input.get("maxResults") {
        Some(Canonical::Integer(n)) => usize::try_from(*n).map_err(|_| internal())?,
        _ => LIMIT,
    };
    let mut answer = Fields::new();
    let end = start.saturating_add(size);
    if end < rows.len() {
        answer.insert(
            "nextToken".into(),
            Raw::String(page_token(q.call.name, "", scope, end as i64)),
        );
    }
    answer.insert(
        "reports".into(),
        Raw::Array(
            rows.into_iter()
                .skip(start)
                .take(size)
                .map(Raw::Object)
                .collect(),
        ),
    );
    attach::output(q, answer)
}
