//! Project the stored document through the SDK output model. Element names
//! must always come from the model, never from the persisted values.
use super::{Failure, Result, Row, Value, form};
use crate::ec2::xml::escape;
use std::fmt::Write;
use time::{OffsetDateTime, format_description::well_known::Rfc3339, macros::format_description};

fn timestamp(value: &Value) -> Option<String> {
    OffsetDateTime::parse(value.as_str()?, &Rfc3339)
        .ok()?
        .to_offset(time::UtcOffset::UTC)
        .format(format_description!(
            "[year]-[month]-[day]T[hour]:[minute]:[second].[subsecond digits:3]Z"
        ))
        .ok()
}

fn member(out: &mut String, shapes: &Value, key: &str, reference: &Value, v: &Value) {
    let tag = reference["locationName"].as_str().unwrap_or(key);
    let shape = &shapes[reference["shape"].as_str().expect("EC2 shape")];
    let start = out.len();
    let _ = write!(out, "<{tag}>");
    match shape["type"].as_str() {
        Some("structure") if v.is_object() => {
            for (name, field) in shape["members"].as_object().expect("EC2 members") {
                if let Some(value) = v.get(name) {
                    member(out, shapes, name, field, value)
                }
            }
        }
        Some("list") if v.is_array() => {
            for item in v.as_array().into_iter().flatten() {
                member(out, shapes, "member", &shape["member"], item);
            }
        }
        Some("timestamp") => {
            if let Some(t) = timestamp(v) {
                out.push_str(&t)
            } else {
                return out.truncate(start);
            }
        }
        Some("boolean") if v.is_boolean() => out.push_str(&v.to_string()),
        Some("integer" | "long") if v.is_i64() => out.push_str(&v.to_string()),
        Some("string") if v.is_string() => out.push_str(&escape(v.as_str().unwrap_or_default())),
        _ => return out.truncate(start),
    }
    let _ = write!(out, "</{tag}>");
}

pub(super) fn render(action: &str, rows: &[&Row], next: Option<String>) -> Result<String> {
    let model = form::model();
    let shapes = &model["shapes"];
    let output = model["operations"][action]["output"]
        .as_str()
        .ok_or_else(Failure::internal)?;
    let members = shapes[output]["members"]
        .as_object()
        .ok_or_else(Failure::internal)?;
    let mut out = String::new();
    for (name, field) in members {
        if name == "NextToken" {
            if let Some(s) = &next {
                member(&mut out, shapes, name, field, &Value::String(s.clone()))
            }
            continue;
        }
        let tag = field["locationName"]
            .as_str()
            .ok_or_else(Failure::internal)?;
        let list = field["shape"].as_str().ok_or_else(Failure::internal)?;
        let _ = write!(out, "<{tag}>");
        for row in rows {
            let mut doc = row.doc.clone();
            doc[if action == "DescribeNetworkInterfaces" {
                "TagSet"
            } else {
                "Tags"
            }] = Value::Array(
                row.tags
                    .iter()
                    .map(|(key, value)| serde_json::json!({"Key":key,"Value":value}))
                    .collect(),
            );
            member(&mut out, shapes, "member", &shapes[list]["member"], &doc);
        }
        let _ = write!(out, "</{tag}>");
    }
    Ok(out)
}
