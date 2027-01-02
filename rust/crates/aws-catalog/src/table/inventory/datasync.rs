//! Local location summaries and ordered resource tags. Task and execution
//! views are deliberately absent because the reference advances transfers.
use super::{Attachment, Fields, Hook, Input, Lookup, Projection, Raw, Result, attach, page};
use crate::{
    raw::{self, Fault},
    store,
    value::{Canonical, Failure},
};
use rusqlite::OptionalExtension;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
pub(crate) const HOOKS: &[Attachment] = &[
    ("datasync.ListLocations.handle", Hook::Handle(locations)),
    ("datasync.ListTagsForResource.handle", Hook::Handle(tags)),
    ("datasync.TagResource.handle", Hook::Handle(tags)),
    ("datasync.UntagResource.handle", Hook::Handle(tags)),
];

fn invalid(message: impl Into<String>) -> Failure {
    Fault::invalid(message).into()
}
fn token_error() -> Failure {
    attach::fault("token", "", "The NextToken is not valid for this request.")
}
fn cursor(q: &Lookup, input: &Input, scope: &str) -> Result<(usize, i64)> {
    let limit = match input.get("MaxResults") {
        Some(Canonical::Integer(n)) if *n < 1 => {
            return Err(invalid("MaxResults must be between 1 and 100.").into());
        }
        Some(Canonical::Integer(n)) => *n as usize,
        _ => 100,
    };
    let after = match q.input.get("NextToken") {
        Some(Raw::String(v)) => {
            page::page_after(v, q.call.name, &q.call.region, scope).ok_or_else(token_error)?
        }
        _ => 0,
    };
    Ok((limit, after))
}
struct Filter<'a> {
    field: &'a str,
    op: &'a str,
    values: Vec<&'a str>,
}
impl<'a> Filter<'a> {
    fn new(item: &'a Raw) -> Result<Self> {
        let Raw::Object(doc) = item else {
            return Err(attach::internal().into());
        };
        let field = attach::text(doc, "Name");
        let op = attach::text(doc, "Operator");
        if !matches!(field, "LocationType" | "LocationUri") {
            return Err(
                invalid(format!("Filter {field} is not supported by the simulator.")).into(),
            );
        }
        if !(matches!(op, "Equals" | "NotEquals" | "In")
            || field == "LocationUri" && matches!(op, "Contains" | "NotContains" | "BeginsWith"))
        {
            return Err(invalid(format!(
                "Operator {op} is not supported for filter {field}."
            ))
            .into());
        }
        let Some(Raw::Array(items)) = doc.get("Values") else {
            return Err(attach::internal().into());
        };
        if items.is_empty() || op != "In" && items.len() != 1 {
            return Err(invalid(format!(
                "Filter {field} with operator {op} needs exactly one value (In needs at least one)."
            ))
            .into());
        }
        let values = items
            .iter()
            .filter_map(|r| {
                if let Raw::String(v) = r {
                    Some(v.as_str())
                } else {
                    None
                }
            })
            .collect();
        Ok(Self { field, op, values })
    }
    fn matches(&self, uri: &str) -> bool {
        let candidate = if self.field == "LocationType" {
            "S3"
        } else {
            uri
        };
        self.values.iter().any(|&v| match self.op {
            "Equals" | "In" => candidate == v,
            "NotEquals" => candidate != v,
            "Contains" => candidate.contains(v),
            "NotContains" => !candidate.contains(v),
            "BeginsWith" => candidate.starts_with(v),
            _ => false,
        })
    }
}

fn locations(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let filters = match q.input.get("Filters") {
        Some(Raw::Array(items)) => items.iter().map(Filter::new).collect::<Result<Vec<_>>>()?,
        _ => vec![],
    };
    q.auth.authorize("*")?;
    let source = Raw::Object(Fields::from([(
        "f".into(),
        q.input.get("Filters").cloned().unwrap_or(Raw::Null),
    )]));
    let scope: String = Sha256::digest(raw::encode(&source).map_err(Failure::from)?)
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    let (limit, after) = cursor(q, input, &scope)?;
    let mut stmt=q.db.prepare("SELECT seq,arn,bucket,subdirectory FROM aws_datasync_locations WHERE region=? AND seq>? ORDER BY seq")?;
    let mut rows = stmt.query(rusqlite::params![q.call.region, after])?;
    let mut out = json!({});
    let mut items = Vec::new();
    let mut last = 0;
    while let Some(row) = rows.next()? {
        let path = row.get::<_, String>(3)?;
        let prefix = path.strip_prefix('/').unwrap_or(&path);
        let mut uri = format!("s3://{}/{prefix}", row.get::<_, String>(2)?);
        if !uri.ends_with('/') {
            uri.push('/');
        }
        if !filters.iter().all(|f| f.matches(&uri)) {
            continue;
        }
        if items.len() == limit {
            out["NextToken"] = json!(page::page_token(q.call.name, &q.call.region, &scope, last));
            break;
        }
        items.push(json!({"LocationArn":row.get::<_,String>(1)?,"LocationUri":uri}));
        last = row.get(0)?;
    }
    out["Locations"] = Value::Array(items);
    attach::reply(q, &out)
}

fn tags(q: &mut Lookup, input: &Input, _: &mut Projection) -> Result<Fields> {
    let arn = attach::text(q.input, "ResourceArn");
    let region = &q.call.region;
    let (limit, after) = cursor(q, input, arn)?;
    if after > 50 {
        return Err(token_error().into());
    }
    let mut additions = Vec::new();
    if let Some(Raw::Array(tags)) = q.input.get("Tags") {
        let mut keys = std::collections::BTreeSet::new();
        for item in tags {
            let Raw::Object(fields) = item else {
                return Err(attach::internal().into());
            };
            let key = attach::text(fields, "Key");
            if !keys.insert(key) {
                return Err(invalid(format!("Tag key {key} is supplied more than once.")).into());
            }
            additions.push(json!({"Key":key,"Value":attach::text(fields,"Value")}));
        }
    }
    q.auth.authorize(arn)?;
    let missing =
        |what: &str| attach::missing(format!("The {what} {arn} does not exist in this Region."));
    let rest = arn
        .strip_prefix(&format!("arn:aws:datasync:{region}:{}:", q.env.account))
        .ok_or_else(|| missing("resource"))?;
    let (table, label) = match rest.split('/').next() {
        Some("location") => ("aws_datasync_locations", "location"),
        Some("task") if rest.contains("/execution/") => {
            ("aws_datasync_executions", "task execution")
        }
        Some("task") => ("aws_datasync_tasks", "task"),
        _ => return Err(missing("resource").into()),
    };
    let list = q.call.name == "ListTagsForResource";
    let tx = if list {
        None
    } else {
        Some(crate::mutation::begin(q.call.request, q.db)?)
    };
    let db = tx.as_deref().unwrap_or(q.db);
    let mut query = format!("SELECT tags FROM {table} WHERE arn=? AND region=?");
    if label == "task execution" {
        let cutoff = (q.env.now - time::Duration::days(30))
            .unix_timestamp_nanos()
            .div_euclid(1_000_000);
        query.push_str(&format!(" AND (end_ms IS NULL OR end_ms>{cutoff})"));
    }
    let raw = db
        .query_row(&query, rusqlite::params![arn, region], |r| {
            r.get::<_, String>(0)
        })
        .optional()?
        .ok_or_else(|| missing(label))?;
    let mut items: Vec<Value> = serde_json::from_str(&raw).map_err(|_| attach::internal())?;
    let Some(tx) = tx else {
        let end = after as usize + limit;
        let mut out = json!({});
        if end < items.len() {
            out["NextToken"] = json!(page::page_token(q.call.name, region, arn, end as i64));
        }
        out["Tags"] = Value::Array(items.into_iter().skip(after as usize).take(limit).collect());
        return attach::reply(q, &out);
    };
    for item in additions {
        if let Some(tag) = items.iter_mut().find(|v| v["Key"] == item["Key"]) {
            *tag = item;
        } else {
            items.push(item);
        }
    }
    if let Some(Raw::Array(keys)) = q.input.get("Keys") {
        items.retain(|tag| {
            !keys
                .iter()
                .any(|k| matches!(k,Raw::String(key) if tag["Key"]==*key))
        });
    }
    if items.len() > 50 {
        return Err(
            attach::fault("tags", "", "At most 50 tags are supported per resource.").into(),
        );
    }
    let updated = serde_json::to_string(&items).map_err(|_| attach::internal())?;
    store::write::exactly_one(tx.execute(
        &format!("UPDATE {table} SET tags=? WHERE arn=? AND region=?"),
        rusqlite::params![updated, arn, region],
    ))?;
    crate::mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
