//! Native DescribeAutoScalingGroups. Its token format differs from the
//! generic catalog page. The shared Query encoder projects the result.
use super::{Error, Result, describe, invalid};
use base64::{Engine, engine::general_purpose::URL_SAFE_NO_PAD};
use rusqlite::Connection;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use std::fmt::Write;

pub(super) fn scope(operation: &str, region: &str, input: &Value) -> Result<String> {
    let mut bound = json!({"Operation":operation,"Region":region});
    for (key, v) in input.as_object().ok_or(Error::Corrupt)? {
        if !matches!(key.as_str(), "MaxRecords" | "NextToken") {
            bound[format!("Input.{key}")] = v.clone();
        }
    }
    bound.sort_all_objects();
    let encoded = bound
        .to_string()
        .replace('&', r"\u0026")
        .replace('<', r"\u003c")
        .replace('>', r"\u003e")
        .replace('\u{2028}', r"\u2028")
        .replace('\u{2029}', r"\u2029");
    let mut text = String::with_capacity(32);
    for byte in &Sha256::digest(encoded)[..16] {
        write!(text, "{byte:02x}").unwrap();
    }
    Ok(text)
}

pub(super) fn position(input: &Value, scope: &str) -> Result<i64> {
    let Some(token) = input.get("NextToken") else {
        return Ok(0);
    };
    let bytes = URL_SAFE_NO_PAD
        .decode(
            token
                .as_str()
                .ok_or(Error::InvalidNextToken)?
                .replace(['\r', '\n'], ""),
        )
        .map_err(|_| Error::InvalidNextToken)?;
    let (prefix, seq) = std::str::from_utf8(&bytes)
        .ok()
        .and_then(|s| s.split_once(':'))
        .ok_or(Error::InvalidNextToken)?;
    seq.parse::<i64>()
        .ok()
        .filter(|n| *n > 0 && prefix == scope)
        .ok_or(Error::InvalidNextToken)
}

fn matches_tags(tags: &serde_json::Map<String, Value>, filter: &Value) -> bool {
    let name = filter["Name"].as_str().unwrap_or_default();
    tags.iter().any(|(key, value)| {
        let target = match name {
            "tag-key" => key.as_str(),
            "tag-value" => value.as_str().unwrap_or_default(),
            _ if name.strip_prefix("tag:") == Some(key.as_str()) => {
                value.as_str().unwrap_or_default()
            }
            _ => return false,
        };
        filter["Values"]
            .as_array()
            .is_some_and(|items| items.iter().any(|v| v == target))
    })
}

pub fn groups(
    db: &Connection,
    region: &str,
    input: &Value,
    authorize: impl FnOnce(&str, &str) -> bool,
) -> Result<Value> {
    let limit = input
        .get("MaxRecords")
        .map_or(Some(50), Value::as_u64)
        .filter(|n| (1..=100).contains(n))
        .ok_or_else(|| invalid("MaxRecords must be from 1 to 100."))? as usize;
    let names = input["AutoScalingGroupNames"]
        .as_array()
        .map_or(&[][..], Vec::as_slice);
    if names.len() > limit {
        return Err(invalid(format!(
            "At most {limit} Auto Scaling group names may be specified with this MaxRecords."
        )));
    }
    let filters = input["Filters"].as_array().map_or(&[][..], Vec::as_slice);
    for f in filters {
        let name = f["Name"].as_str().unwrap_or_default();
        if !matches!(name, "tag-key" | "tag-value")
            && !name.strip_prefix("tag:").is_some_and(|k| !k.is_empty())
        {
            return Err(invalid(
                "Filter names are tag-key, tag-value and tag:<key>.",
            ));
        }
        if f["Values"].as_array().is_none_or(Vec::is_empty) {
            return Err(invalid(format!("Filter {name} needs at least one value.")));
        }
    }
    if !authorize("autoscaling:DescribeAutoScalingGroups", "*") {
        return Err(Error::Denied);
    }
    let scope = scope("DescribeAutoScalingGroups", region, input)?;
    let after = position(input, &scope)?;
    let include = input["IncludeInstances"].as_bool().unwrap_or(true);
    let mut query = db.prepare(
        "SELECT name,seq,document,tags FROM aws_catalog_resources
      WHERE service='autoscaling' AND kind='autoScalingGroup' AND region=? AND parent=''
      ORDER BY seq",
    )?;
    let mut rows = query.query([region])?;
    let mut out = json!({});
    let mut page = Vec::new();
    let mut last = 0;
    // Validate all stored rows, even those outside this page, as in Go list().
    while let Some(row) = rows.next()? {
        let name: String = row.get(0)?;
        let seq: i64 = row.get(1)?;
        let doc: Value =
            serde_json::from_str(&row.get::<_, String>(2)?).map_err(|_| Error::Corrupt)?;
        let tags: Value =
            serde_json::from_str(&row.get::<_, String>(3)?).map_err(|_| Error::Corrupt)?;
        let tags = tags.as_object().ok_or(Error::Corrupt)?;
        if !doc.is_object() || !tags.values().all(Value::is_string) {
            return Err(Error::Corrupt);
        }
        if seq <= after
            || (!names.is_empty() && !names.iter().any(|n| n == &name))
            || !filters.iter().all(|f| matches_tags(tags, f))
        {
            continue;
        }
        if page.len() == limit {
            if out.get("NextToken").is_none() {
                out["NextToken"] = URL_SAFE_NO_PAD.encode(format!("{scope}:{last}")).into();
            }
            continue;
        }
        page.push(describe(&doc, include)?);
        last = seq;
    }
    out["AutoScalingGroups"] = Value::Array(page);
    Ok(out)
}
