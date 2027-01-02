//! Read-only regional Marketplace Catalog views over already stored records.
//! Never apply, cancel or expire a change set to produce a response.
use crate::{
    attach::{Attachment, Hook, Input, fault, internal, plain, reply},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw,
    references::Result,
    store::page::{page_after, page_token},
    value::Failure,
};
use rusqlite::{OptionalExtension, params};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, BTreeSet};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "marketplace-catalog.BatchDescribeEntities",
        Hook::Handle(batch),
    ),
    ("marketplace-catalog.ListEntities", Hook::Handle(entities)),
    ("marketplace-catalog.ListChangeSets", Hook::Handle(changes)),
];
const CATALOG: &str = "AWSMarketplace";

fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "ValidationException", message)
}
fn base(q: &Lookup<'_, '_, '_, '_>) -> String {
    format!(
        "arn:aws:aws-marketplace:{}:{}:{CATALOG}",
        q.call.region, q.env.account
    )
}
fn catalog(input: &Value) -> Result<()> {
    if input["Catalog"] != CATALOG {
        return Err(invalid("Catalog must be AWSMarketplace.").into());
    }
    Ok(())
}
fn timestamp(ms: i64) -> Result<String> {
    Ok(OffsetDateTime::from_unix_timestamp(ms.div_euclid(1000))
        .map_err(|_| internal())?
        .format(&Rfc3339)
        .map_err(|_| internal())?)
}
fn parse_time(value: &str) -> Option<i64> {
    let t = OffsetDateTime::parse(value, &Rfc3339).ok()?;
    let ms = t.unix_timestamp() * 1000;
    (timestamp(ms).ok()? == value).then_some(ms)
}
fn snapshot<'a>(q: &Lookup<'a, '_, '_, '_>) -> Result<rusqlite::Transaction<'a>> {
    let tx = q.db.unchecked_transaction()?;
    let now = q.env.now.unix_timestamp_nanos().div_euclid(1_000_000) as i64;
    let pending: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_mpc_change_sets WHERE region=? AND
        ((status='PREPARING' AND due_ms<=?) OR end_ms<?))",
        params![q.call.region, now, now - 90 * 86_400_000_i64],
        |r| r.get(0),
    )?;
    if pending {
        return Err(fault(
            "unimplemented",
            "",
            "Reading this catalog would require settlement or history expiry.",
        )
        .into());
    }
    Ok(tx)
}

fn product(encoded: &str) -> Result<Value> {
    let doc: Value = serde_json::from_str(encoded).map_err(|_| internal())?;
    if !doc["Description"].is_object() {
        return Err(internal().into());
    }
    Ok(doc)
}

fn batch(q: &mut Lookup<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let input = plain(q.input)?;
    let prefix = format!("{}/SaaSProduct", base(q));
    let mut seen = BTreeSet::new();
    let mut allowed = Vec::new();
    let mut out = json!({"EntityDetails":{},"Errors":{}});
    for item in input["EntityRequestList"].as_array().ok_or_else(internal)? {
        let id = item["EntityId"].as_str().ok_or_else(internal)?;
        if !seen.insert(id) {
            continue;
        }
        if item["Catalog"] != CATALOG {
            out["Errors"][id] = json!({"ErrorCode":"ValidationException","ErrorMessage":"Catalog must be AWSMarketplace."});
            continue;
        }
        let arn = format!("{prefix}/{id}");
        match q.auth.action("aws-marketplace:DescribeEntity", &arn) {
            Ok(()) => allowed.push((id, arn)),
            Err(e) if e.fault.kind == "denied" => {
                out["Errors"][id] =
                    json!({"ErrorCode":"AccessDeniedException","ErrorMessage":"Access is denied."})
            }
            Err(e) => return Err(e.into()),
        }
    }
    if !allowed.is_empty() {
        let tx = snapshot(q)?;
        let mut stmt = tx.prepare(
            "SELECT revision,modified_ms,details FROM aws_mpc_entities WHERE region=? AND id=?",
        )?;
        for (id, arn) in allowed {
            let row: Option<(i64, i64, String)> = stmt
                .query_row(params![q.call.region, id], |r| {
                    Ok((r.get(0)?, r.get(1)?, r.get(2)?))
                })
                .optional()?;
            if let Some((revision, modified, encoded)) = row {
                out["EntityDetails"][id] = json!({"EntityType":"SaaSProduct@1.0","EntityIdentifier":format!("{id}@{revision}"),"EntityArn":arn,"LastModifiedDate":timestamp(modified)?,"DetailsDocument":product(&encoded)?});
            } else {
                out["Errors"][id] = json!({"ErrorCode":"ResourceNotFoundException","ErrorMessage":format!("The entity {id} does not exist.")});
            }
        }
    }
    reply(q, &out)
}

type Filters<'a> = BTreeMap<&'a str, &'a [Value]>;
fn filters(input: &Value) -> Result<Filters<'_>> {
    let mut result = Filters::new();
    if let Some(items) = input["FilterList"].as_array() {
        for item in items {
            let bad = || invalid("Each filter needs Name and ValueList.");
            let name = item["Name"]
                .as_str()
                .filter(|s| !s.is_empty())
                .ok_or_else(bad)?;
            let values = item["ValueList"].as_array().ok_or_else(bad)?;
            if result.contains_key(name) {
                return Err(invalid(format!("The filter {name} is given twice.")).into());
            }
            if !values.is_empty() {
                result.insert(name, values);
            }
        }
    }
    Ok(result)
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}
type Entry = ((String, i64), Value);
fn page(
    q: &Lookup<'_, '_, '_, '_>,
    input: &Value,
    mut entries: Vec<Entry>,
    descending: bool,
    member: &str,
) -> Result<Fields> {
    let op = q.call.name;
    let region = &q.call.region;
    let limit = input["MaxResults"].as_u64().unwrap_or(20) as usize;
    let scope: BTreeMap<_, _> = input
        .as_object()
        .ok_or_else(internal)?
        .iter()
        .filter(|(k, _)| !matches!(k.as_str(), "Catalog" | "NextToken"))
        .collect();
    let bytes = raw::escape(&serde_json::to_string(&scope).map_err(|_| internal())?);
    let scope = hex(&Sha256::digest(bytes.as_bytes()));
    entries.sort_by(|a, b| a.0.cmp(&b.0));
    if descending {
        entries.reverse()
    }
    if let Some(token) = input["NextToken"].as_str().filter(|t| !t.is_empty()) {
        let bad = || {
            fault(
                "token",
                "ValidationException",
                "The NextToken is not valid for this request.",
            )
        };
        let (prefix, suffix) = token.split_at_checked(32).ok_or_else(bad)?;
        let seq = page_after(prefix, op, region, &scope).ok_or_else(bad)?;
        if !suffix.len().is_multiple_of(2)
            || !suffix
                .bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
        {
            return Err(bad().into());
        }
        let key = (0..suffix.len())
            .step_by(2)
            .map(|i| u8::from_str_radix(&suffix[i..i + 2], 16))
            .collect::<std::result::Result<Vec<_>, _>>()
            .map_err(|_| bad())?;
        let cursor = (String::from_utf8(key).map_err(|_| bad())?, seq);
        entries.retain(|(key, _)| {
            if descending {
                key < &cursor
            } else {
                key > &cursor
            }
        });
    }
    let mut out = json!({});
    if entries.len() > limit {
        entries.truncate(limit);
        let ((key, seq), _) = entries.last().ok_or_else(internal)?;
        out["NextToken"] = format!(
            "{}{}",
            page_token(op, region, &scope, *seq),
            hex(key.as_bytes())
        )
        .into();
    }
    out[member] = Value::Array(entries.into_iter().map(|(_, v)| v).collect());
    reply(q, &out)
}

fn only_variant<'a>(input: &'a Value, field: &str, variant: &str) -> Result<&'a Value> {
    if input[field]
        .as_object()
        .is_some_and(|map| map.keys().any(|k| k != variant))
    {
        return Err(invalid(format!("{field} supports only {variant} in the simulator.")).into());
    }
    Ok(&input[field][variant])
}
fn matches_product(filter: &Value, id: &str, title: &str, visibility: &str) -> bool {
    for (field, actual) in [
        ("EntityId", id),
        ("ProductTitle", title),
        ("Visibility", visibility),
    ] {
        let values = filter[field]["ValueList"]
            .as_array()
            .map(Vec::as_slice)
            .unwrap_or_default();
        if (!values.is_empty() || (field == "EntityId" && filter[field].is_object()))
            && !values.iter().any(|v| v == actual)
        {
            return false;
        }
    }
    title.contains(
        filter["ProductTitle"]["WildCardValue"]
            .as_str()
            .unwrap_or_default(),
    )
}
fn entities(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    catalog(&input)?;
    if input["EntityType"] != "SaaSProduct" {
        return Err(invalid("The simulator lists only the SaaSProduct entity type.").into());
    }
    if input["OwnershipType"] == "SHARED" {
        return Err(invalid(
            "OwnershipType SHARED is not supported: the simulator has no AWS RAM shares.",
        )
        .into());
    }
    let values = filters(&input)?;
    if values.keys().any(|k| *k != "EntityId") {
        return Err(
            invalid("ListEntities supports only the EntityId filter in FilterList.").into(),
        );
    }
    let filter = only_variant(&input, "EntityTypeFilters", "SaaSProductFilters")?;
    let range = &filter["LastModifiedDate"]["DateRange"];
    let bound = |key: &str| {
        range[key].as_str().map(|v|parse_time(v).ok_or_else(||invalid(format!("LastModifiedDate.DateRange.{key} must be a time in the form 2018-02-27T13:45:22Z.")))).transpose()
    };
    let after = bound("AfterValue")?;
    let before = bound("BeforeValue")?;
    let mut by = "LastModifiedDate";
    let mut desc = true;
    for sort in [
        &input["Sort"],
        only_variant(&input, "EntityTypeSort", "SaaSProductSort")?,
    ] {
        if let Some(key) = sort["SortBy"].as_str() {
            if !matches!(
                key,
                "EntityId" | "ProductTitle" | "Visibility" | "LastModifiedDate"
            ) {
                return Err(invalid("The simulator sorts SaaS products only by EntityId, ProductTitle, Visibility or LastModifiedDate.").into());
            }
            by = key;
        }
        if let Some(order) = sort["SortOrder"].as_str() {
            desc = order != "ASCENDING"
        }
    }
    let prefix = format!("{}/SaaSProduct", base(q));
    q.auth.action("aws-marketplace:ListEntities", "*")?;
    q.auth
        .action("aws-marketplace:DescribeEntity", &format!("{prefix}/*"))?;
    let tx = snapshot(q)?;
    let mut stmt =
        tx.prepare("SELECT seq,id,modified_ms,details FROM aws_mpc_entities WHERE region=?")?;
    let mut rows = stmt.query([&q.call.region])?;
    let mut entries = Vec::new();
    while let Some(row) = rows.next()? {
        let seq = row.get(0)?;
        let id: String = row.get(1)?;
        let modified: i64 = row.get(2)?;
        let doc = product(&row.get::<_, String>(3)?)?;
        let title = doc["Description"]["ProductTitle"]
            .as_str()
            .unwrap_or_default();
        let visibility = doc["Description"]["Visibility"]
            .as_str()
            .unwrap_or_default();
        let at = modified / 1000 * 1000;
        if values
            .get("EntityId")
            .is_some_and(|ids| !ids.iter().any(|v| v == &id))
            || !matches_product(filter, &id, title, visibility)
            || after.is_some_and(|t| at < t)
            || before.is_some_and(|t| at > t)
        {
            continue;
        }
        let key = match by {
            "EntityId" => id.clone(),
            "ProductTitle" => title.into(),
            "Visibility" => visibility.into(),
            _ => format!("{modified:020}"),
        };
        let mut summary = json!({"EntityType":"SaaSProduct","EntityId":id,"EntityArn":format!("{prefix}/{id}"),"LastModifiedDate":timestamp(modified)?,"Visibility":visibility,"SaaSProductSummary":{"Visibility":visibility}});
        if !title.is_empty() {
            summary["Name"] = json!(title);
            summary["SaaSProductSummary"]["ProductTitle"] = json!(title);
        }
        entries.push(((key, seq), summary));
    }
    page(q, &input, entries, desc, "EntitySummaryList")
}

fn entity_ids(encoded: &str, status: &str) -> Result<Vec<String>> {
    let items: Vec<Value> = serde_json::from_str(encoded).map_err(|_| internal())?;
    if items.is_empty() {
        return Err(internal().into());
    }
    let mut ids = Vec::new();
    for item in items {
        let id = item["EntityId"].as_str().ok_or_else(internal)?;
        if id.len() != 18
            || !id.strip_prefix("prod-").is_some_and(|s| {
                s.bytes()
                    .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit())
            })
        {
            return Err(internal().into());
        }
        match item["ChangeType"].as_str() {
            Some("CreateProduct") if status != "SUCCEEDED" => continue,
            Some("CreateProduct" | "UpdateInformation") => {}
            _ => return Err(internal().into()),
        }
        if !ids.iter().any(|s| s == id) {
            ids.push(id.to_owned())
        }
    }
    Ok(ids)
}

fn changes(
    q: &mut Lookup<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    let input = plain(q.input)?;
    catalog(&input)?;
    let filters = filters(&input)?;
    let mut bounds = BTreeMap::new();
    for (&key, values) in &filters {
        match key {
            "BeforeStartTime" | "AfterStartTime" | "BeforeEndTime" | "AfterEndTime" => {
                if values.len() != 1 {
                    return Err(invalid(format!(
                        "The filter {key} takes exactly one time in the simulator."
                    ))
                    .into());
                }
                let t = values[0].as_str().and_then(parse_time).ok_or_else(|| {
                    invalid(format!(
                        "The filter {key} needs a time in the form 2018-02-27T13:45:22Z."
                    ))
                })?;
                bounds.insert(key, t);
            }
            "Status" => {
                for status in *values {
                    let value = status.as_str().ok_or_else(internal)?;
                    if !matches!(
                        value,
                        "PREPARING" | "APPLYING" | "SUCCEEDED" | "CANCELLED" | "FAILED"
                    ) {
                        return Err(invalid(format!(
                            "The Status filter value {value} is not a change set status."
                        ))
                        .into());
                    }
                }
            }
            "ChangeSetName" | "EntityId" => {}
            _ => {
                return Err(
                    invalid(format!("ListChangeSets does not support the filter {key}.")).into(),
                );
            }
        }
    }
    let by = input["Sort"]["SortBy"].as_str().unwrap_or("StartTime");
    if !matches!(by, "StartTime" | "EndTime") {
        return Err(invalid("ListChangeSets sorts only by StartTime or EndTime.").into());
    }
    let desc = input["Sort"]["SortOrder"] != "ASCENDING";
    q.auth.action("aws-marketplace:ListChangeSets", "*")?;
    let tx = snapshot(q)?;
    let mut stmt = tx.prepare(
        "SELECT seq,id,name,status,changes,start_ms,end_ms FROM aws_mpc_change_sets WHERE region=?",
    )?;
    let mut rows = stmt.query([&q.call.region])?;
    let mut entries = Vec::new();
    let prefix = base(q);
    let matches = |key: &str, s: &str| {
        filters
            .get(key)
            .is_none_or(|values| values.iter().any(|v| v == s))
    };
    while let Some(row) = rows.next()? {
        let seq = row.get(0)?;
        let id: String = row.get(1)?;
        let name: String = row.get(2)?;
        let status: String = row.get(3)?;
        let ids = entity_ids(&row.get::<_, String>(4)?, &status)?;
        let start: i64 = row.get(5)?;
        let end: Option<i64> = row.get(6)?;
        if !matches("ChangeSetName", &name)
            || !matches("Status", &status)
            || (filters.contains_key("EntityId") && !ids.iter().any(|id| matches("EntityId", id)))
            || bounds.get("BeforeStartTime").is_some_and(|t| start >= *t)
            || bounds.get("AfterStartTime").is_some_and(|t| start <= *t)
            || bounds
                .get("BeforeEndTime")
                .is_some_and(|t| end.is_none_or(|v| v >= *t))
            || bounds
                .get("AfterEndTime")
                .is_some_and(|t| end.is_none_or(|v| v <= *t))
        {
            continue;
        }
        let key = if by == "StartTime" {
            start
        } else {
            end.unwrap_or(i64::MAX)
        };
        let mut summary = json!({"ChangeSetId":id,"ChangeSetArn":format!("{prefix}/ChangeSet/{id}"),"ChangeSetName":name,"StartTime":timestamp(start)?,"Status":status,"EntityIdList":ids});
        if let Some(end) = end {
            summary["EndTime"] = timestamp(end)?.into()
        }
        if status == "FAILED" {
            summary["FailureCode"] = "CLIENT_ERROR".into()
        }
        entries.push(((format!("{key:020}"), seq), summary));
    }
    page(q, &input, entries, desc, "ChangeSetSummaryList")
}
