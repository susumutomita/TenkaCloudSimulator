use super::*;
use crate::documents::strict;
use serde_json::Map;
use time::{PrimitiveDateTime, macros::format_description};

fn object<'a>(input: &'a Value, allowed: &[&str]) -> Result<&'a Map<String, Value>> {
    let map = input.as_object().ok_or_else(invalid_object)?;
    if map.keys().any(|k| !allowed.contains(&k.as_str())) {
        return Err(Failure::invalid(
            "Unsupported field in the bounded inventory request.",
        ));
    }
    Ok(map)
}
fn invalid_object() -> Failure {
    Failure::invalid("Expected one inventory JSON object with no null or repeated fields.")
}
pub(super) fn valid_second(value: &str) -> bool {
    value.len() == 20
        && value.starts_with("20")
        && PrimitiveDateTime::parse(
            value,
            format_description!("[year]-[month]-[day]T[hour]:[minute]:[second]Z"),
        )
        .is_ok()
}
pub(super) fn decode(put: bool, data: &[u8]) -> Result<(String, Operation)> {
    let input = strict::parse(data).map_err(|_| invalid_object())?;
    let fields = object(
        &input,
        if put {
            &["InstanceId", "Items"]
        } else {
            &[
                "InstanceId",
                "TypeName",
                "MaxResults",
                "NextToken",
                "Filters",
            ]
        },
    )?;
    let id = input["InstanceId"].as_str().unwrap_or_default();
    rules::instance(id)?;
    let op = if put {
        let items = input["Items"]
            .as_array()
            .filter(|items| items.len() == 1)
            .ok_or_else(|| {
                Failure::invalid("Submit exactly one custom inventory type per request.")
            })?;
        object(
            &items[0],
            &["TypeName", "SchemaVersion", "CaptureTime", "Content"],
        )?;
        let item: Item =
            serde_json::from_value(items[0].clone()).map_err(|_| rules::content_error())?;
        item.validate(valid_second(&item.capture_time))?;
        Operation::Put(item)
    } else {
        if fields.contains_key("Filters") {
            return Err(Failure::new(
                "InvalidFilter",
                "Inventory filters are unavailable for this operation.",
            ));
        }
        let name = input["TypeName"].as_str().ok_or_else(|| {
            Failure::new(
                "InvalidTypeNameException",
                "A custom type name is required.",
            )
        })?;
        let max = match fields.get("MaxResults") {
            None => 50,
            Some(n) => n
                .as_u64()
                .filter(|v| (1..=50).contains(v))
                .ok_or_else(|| Failure::invalid("MaxResults must be 1 through 50."))?
                as usize,
        };
        let token = match fields.get("NextToken") {
            None => "",
            Some(t) => t
                .as_str()
                .filter(|s| (1..=128).contains(&s.len()))
                .ok_or_else(rules::invalid_token)?,
        };
        rules::type_name(name)?;
        Operation::List {
            name: name.into(),
            max,
            token: token.into(),
        }
    };
    Ok((id.into(), op))
}
