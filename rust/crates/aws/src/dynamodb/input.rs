use super::*;
use crate::unique::Unique;
use serde::{Deserialize, de::DeserializeSeed};
use tenka_sim_rules::{aws::REGIONS, logs::matches_media_type};

#[derive(Default, Deserialize)]
#[serde(default, rename_all = "PascalCase")]
pub(super) struct Form {
    pub table_name: String,
    pub attribute_definitions: Vec<Definition>,
    pub key_schema: Vec<store::KeyElement>,
    pub billing_mode: String,
    pub provisioned_throughput: Option<Capacity>,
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
    pub read_capacity_units: i64,
    pub write_capacity_units: i64,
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

fn exact(v: &Value, keys: [&str; 2]) -> Result<()> {
    let obj = v
        .as_object()
        .filter(|m| m.len() == 2)
        .ok_or_else(|| invalid("nested request object must contain exactly its required fields"))?;
    if !keys.iter().all(|k| obj.contains_key(*k)) {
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
    let mut d = serde_json::Deserializer::from_slice(data);
    Unique::<128>(0)
        .deserialize(&mut d)
        .map_err(|_| invalid("Expected non-null JSON with unique fields and bounded nesting."))?;
    d.end()
        .map_err(|_| invalid("Expected exactly one JSON request object."))?;
    let raw: serde_json::Map<String, Value> =
        serde_json::from_slice(data).map_err(|_| invalid("Expected one JSON request object."))?;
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
            for v in list
                .as_array()
                .ok_or_else(|| invalid("nested request field must be an array of objects"))?
            {
                exact(v, ["AttributeName", other])?;
            }
        }
    }
    if let Some(v) = raw.get("ProvisionedThroughput") {
        exact(v, ["ReadCapacityUnits", "WriteCapacityUnits"])?
    }
    let f: Form =
        serde_json::from_slice(data).map_err(|_| invalid("Invalid request field type."))?;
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
