use super::*;
use crate::parameters::wire::Fields;
use serde::Deserialize;
use serde_json::value::RawValue;
use tenka_sim_rules::{aws::REGIONS, logs::matches_media_type};

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(super) struct Form {
    pub table_name: String,
    pub attribute_definitions: Vec<Definition>,
    pub key_schema: Vec<store::KeyElement>,
    pub billing_mode: String,
    pub provisioned_throughput: Option<Capacity>,
    #[serde(deserialize_with = "optional_integer")]
    pub limit: Option<i64>,
    pub exclusive_start_table_name: Option<String>,
    pub item: serde_json::Map<String, Value>,
    pub key: serde_json::Map<String, Value>,
    pub condition_expression: String,
    #[serde(rename = "ConsistentRead")]
    _consistent_read: bool,
}
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Definition {
    pub attribute_name: String,
    pub attribute_type: String,
}
#[derive(Deserialize)]
#[serde(rename_all = "PascalCase")]
pub(super) struct Capacity {
    #[serde(deserialize_with = "integer")]
    pub read_capacity_units: i64,
    #[serde(deserialize_with = "integer")]
    pub write_capacity_units: i64,
}

// Keep the wire spelling so -0 is accepted as an integer but -0.0 and
// exponential notation are rejected, matching encoding/json into int64.
fn integer<'de, D: serde::Deserializer<'de>>(d: D) -> std::result::Result<i64, D::Error> {
    let v = <&serde_json::value::RawValue as Deserialize>::deserialize(d)?;
    v.get().parse().map_err(serde::de::Error::custom)
}
fn optional_integer<'de, D: serde::Deserializer<'de>>(
    d: D,
) -> std::result::Result<Option<i64>, D::Error> {
    integer(d).map(Some)
}

fn region(r: &Input) -> Result<&str> {
    if r.method() != "POST"
        || r.uri().path() != "/"
        || r.uri().query().is_some_and(|q| !q.is_empty())
        || !matches_media_type(field(r, "content-type"), "application/x-amz-json-1.0")
    {
        return Err(invalid(
            "Use JSON 1.0 at the regional root POST endpoint without query parameters.",
        ));
    }
    if !matches!(field(r, "x-simulator-service"), "" | "dynamodb") {
        return Err(invalid("Service selection and DynamoDB target disagree."));
    }
    if !field(r, "x-amz-security-token").is_empty() {
        return Err(invalid("Session tokens are not supported."));
    }
    let mut region = field(r, "x-simulator-region");
    let auth = field(r, "authorization");
    if !auth.is_empty() {
        let scope: Vec<_> = auth
            .split_once("Credential=")
            .and_then(|(_, s)| s.split(',').next())
            .unwrap_or_default()
            .split('/')
            .take(6)
            .collect();
        if !auth.starts_with("AWS4-HMAC-SHA256 ")
            || scope.len() != 5
            || !scope[0].starts_with("TCSIM")
            || scope[3] != "dynamodb"
            || scope[4] != "aws4_request"
        {
            return Err(Error("AccessDeniedException","Use unsigned requests or dummy TCSIM credentials scoped to DynamoDB; signatures are not authentication.".into()));
        }
        if !region.is_empty() && region != scope[2] {
            return Err(invalid("Region header and credential scope disagree."));
        }
        region = scope[2];
    } else if region.is_empty() {
        region = "us-east-1"
    }
    if !REGIONS.contains(&region) {
        return Err(invalid("Unsupported simulator region."));
    }
    Ok(region)
}

// RawValue scans numbers without requiring them to fit in f64. Check
// duplicates and nulls before type decoding, even in unknown fields.
fn structural(root: &RawValue) -> Option<()> {
    let mut pending = vec![(root, 0u16)];
    while let Some((v, depth)) = pending.pop() {
        if depth > 128 {
            return None;
        }
        match v.get().as_bytes().first()? {
            b'n' => return None,
            b'{' => {
                let Fields(entries) = serde_json::from_str(v.get()).ok()?;
                let mut keys = std::collections::BTreeSet::new();
                for (k, child) in entries {
                    if !keys.insert(k) {
                        return None;
                    }
                    pending.push((child, depth + 1));
                }
            }
            b'[' => {
                let children: Vec<&RawValue> = serde_json::from_str(v.get()).ok()?;
                pending.extend(children.into_iter().map(|child| (child, depth + 1)));
            }
            _ => {}
        }
    }
    Some(())
}
fn exact(v: &RawValue, keys: [&str; 2]) -> Result<()> {
    let obj = serde_json::from_str::<Fields>(v.get())
        .ok()
        .filter(|m| m.0.len() == 2)
        .ok_or_else(|| invalid("nested request object must contain exactly its required fields"))?;
    if !obj.0.iter().all(|(k, _)| keys.contains(&k.as_str())) {
        return Err(invalid("unsupported nested request field"));
    }
    Ok(())
}
pub(super) fn name(s: &str) -> bool {
    (3..=255).contains(&s.len())
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b))
}
pub(super) fn parse(r: &Input) -> Result<(&str, &str, Form)> {
    let region = region(r)?;
    let op = field(r, "x-amz-target")
        .strip_prefix(TARGET)
        .unwrap_or_default();
    let fields: &[&str] = match op {
        "CreateTable" => &[
            "TableName",
            "AttributeDefinitions",
            "KeySchema",
            "BillingMode",
            "ProvisionedThroughput",
        ],
        "ListTables" => &["Limit", "ExclusiveStartTableName"],
        "DescribeTable" | "DeleteTable" => &["TableName"],
        "PutItem" => &["TableName", "Item", "ConditionExpression"],
        "GetItem" => &["TableName", "Key", "ConsistentRead"],
        "DeleteItem" => &["TableName", "Key", "ConditionExpression"],
        _ => {
            return Err(Error(
                "UnknownOperationException",
                "This DynamoDB operation is not implemented.".into(),
            ));
        }
    };
    let data = r.body();
    if data.len() > 1 << 20 {
        return Err(invalid("DynamoDB requests are limited to 1 MiB."));
    }
    if std::str::from_utf8(data).is_err() {
        return Err(invalid("Request JSON must be UTF-8."));
    }
    let data = crate::parameters::wire::normalize(data);
    let mut d = serde_json::Deserializer::from_slice(&data);
    let bad = || invalid("Expected non-null JSON with unique fields and bounded nesting.");
    let root = <&RawValue>::deserialize(&mut d).map_err(|_| bad())?;
    structural(root).ok_or_else(bad)?;
    d.end()
        .map_err(|_| invalid("Expected exactly one JSON request object."))?;
    let raw: std::collections::BTreeMap<String, &RawValue> = serde_json::from_str(root.get())
        .map_err(|_| invalid("Expected one JSON request object."))?;
    for k in raw.keys() {
        if !fields.contains(&k.as_str()) {
            return Err(invalid(&format!("Unsupported request field: {k}")));
        }
    }
    for (k, other) in [
        ("KeySchema", "KeyType"),
        ("AttributeDefinitions", "AttributeType"),
    ] {
        if let Some(list) = raw.get(k) {
            for v in serde_json::from_str::<Vec<&RawValue>>(list.get())
                .map_err(|_| invalid("nested request field must be an array of objects"))?
            {
                exact(v, ["AttributeName", other])?;
            }
        }
    }
    if let Some(v) = raw.get("ProvisionedThroughput") {
        exact(v, ["ReadCapacityUnits", "WriteCapacityUnits"])?
    }
    // The iterative structural pass bounded depth from the root at 128.
    // serde's container count would otherwise reject the boundary case.
    let mut decoder = serde_json::Deserializer::from_str(root.get());
    decoder.disable_recursion_limit();
    let f: Form = Deserialize::deserialize(&mut decoder)
        .map_err(|_| invalid("Invalid request field type."))?;
    if raw.contains_key("BillingMode") && f.billing_mode.is_empty() {
        return Err(invalid("BillingMode cannot be empty when supplied."));
    }
    if raw.contains_key("ConditionExpression") && f.condition_expression.trim().is_empty() {
        return Err(invalid(
            "ConditionExpression cannot be empty when supplied.",
        ));
    }
    if op != "ListTables" && !name(&f.table_name) {
        return Err(invalid(
            "TableName must be 3-255 characters of letters, numbers, '_', '-' or '.'.",
        ));
    }
    Ok((region, op, f))
}

#[cfg(test)]
mod tests {
    use super::*;
    fn list(body: &str) -> Result<Form> {
        let r = http::Request::post("/")
            .header("content-type", "application/x-amz-json-1.0")
            .header("x-amz-target", "DynamoDB_20120810.ListTables")
            .body(body.as_bytes().to_vec())
            .unwrap();
        parse(&r).map(|(_, _, q)| q)
    }
    #[test]
    fn wire_integers_and_unicode() {
        assert_eq!(list(r#"{"Limit":-0}"#).unwrap().limit, Some(0));
        assert!(list(r#"{"Limit":-0.0}"#).is_err());
        assert_eq!(
            list(r#"{"Limit":1e999}"#).err().unwrap().1,
            "Invalid request field type."
        );
        assert_eq!(
            list(r#"{"ExclusiveStartTableName":"\ud800"}"#)
                .unwrap()
                .exclusive_start_table_name
                .as_deref(),
            Some("�")
        );
    }
    #[test]
    fn exact_nesting_boundary() {
        for (n, expected) in [
            (128, "Expected one JSON request object."),
            (
                129,
                "Expected non-null JSON with unique fields and bounded nesting.",
            ),
        ] {
            let body = format!("{}0{}", "[".repeat(n), "]".repeat(n));
            assert_eq!(list(&body).err().unwrap().1, expected);
        }
    }
}
