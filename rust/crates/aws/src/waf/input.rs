use super::{Error, Result, fields, invalid};
use crate::{parameters::wire::normalize, unique::Unique};
use serde::{
    Deserialize,
    de::{DeserializeOwned, DeserializeSeed},
};
use tenka_sim_rules::waf::{Action, Rule, Tag, Visibility, WebAcl, name, uuid};

#[derive(Debug, Default, Deserialize)]
#[serde(default, deny_unknown_fields, rename_all = "PascalCase")]
pub(crate) struct Request {
    pub tags: Vec<Tag>,
    #[serde(rename = "ResourceARN")]
    pub tag_arn: String,
    pub name: String,
    pub id: String,
    pub scope: String,
    pub description: String,
    pub default_action: Action,
    pub rules: Vec<Rule>,
    pub visibility_config: Visibility,
    pub lock_token: String,
    pub next_marker: String,
    pub limit: i64,
    pub resource_arn: String,
    #[serde(rename = "WebACLArn")]
    pub web_acl_arn: String,
    pub resource_type: String,
    #[serde(rename = "WebACLName")]
    pub web_acl_name: String,
    #[serde(rename = "WebACLId")]
    pub web_acl_id: String,
    pub rule_name: String,
}
impl Request {
    pub(super) fn acl(self) -> WebAcl {
        WebAcl {
            tags: self.tags,
            name: self.name,
            id: self.id,
            description: self.description,
            default_action: self.default_action,
            rules: self.rules,
            visibility_config: self.visibility_config,
            ..Default::default()
        }
    }
}
fn message(e: serde_json::Error) -> Error {
    let text = e.to_string();
    let detail = text
        .rsplit_once(" at line ")
        .map_or(text.as_str(), |(m, _)| m);
    for prefix in ["unknown field ", "missing field "] {
        if let Some(field) = detail
            .strip_prefix(prefix)
            .and_then(|s| s.strip_prefix('`'))
            .and_then(|s| s.split_once('`'))
        {
            return invalid(&format!("{prefix}{}", field.0));
        }
    }
    if detail.contains("expected struct") {
        return invalid("expected object");
    }
    if detail.contains("expected a sequence") {
        return invalid("expected array");
    }
    if e.is_eof() {
        return invalid("EOF");
    }
    invalid(detail)
}
// Serde accepts a positional sequence for a derived struct. WAF requires
// objects at every level, including the payload of an empty action.
fn shape(value: &serde_json::Value) -> Result<()> {
    let fields = value
        .as_object()
        .ok_or_else(|| invalid("expected object"))?;
    for (key, v) in fields {
        match key.as_str() {
            "Tags" | "Rules" | "TextTransformations" | "Statements" => {
                for child in v.as_array().ok_or_else(|| invalid("expected array"))? {
                    shape(child)?
                }
            }
            "Allow" | "Block" | "Count" | "UriPath" | "Body" | "DefaultAction" | "Action"
            | "VisibilityConfig" | "Statement" | "ScopeDownStatement" | "FieldToMatch"
            | "AndStatement" | "ByteMatchStatement" | "RateBasedStatement"
            | "SqliMatchStatement" => shape(v)?,
            _ => {}
        }
    }
    Ok(())
}
pub(crate) fn decode<T: DeserializeOwned>(body: &[u8]) -> Result<T> {
    let data = normalize(body);
    let mut d = serde_json::Deserializer::from_slice(&data);
    Unique(0).deserialize(&mut d).map_err(message)?;
    d.end().map_err(|_| invalid("trailing JSON content"))?;
    let value: serde_json::Value = serde_json::from_slice(&data).map_err(message)?;
    shape(&value)?;
    serde_json::from_slice(&data).map_err(message)
}

pub(super) fn parse(op: &str, body: &[u8]) -> Result<Request> {
    let Some((allowed, required)) = fields::keys(op) else {
        return Err(Error(
            "UnknownOperationException",
            "Unsupported WAFv2 operation.".into(),
        ));
    };
    if body.len() > 262144 {
        return Err(invalid(
            "Invalid or excessive request body (maximum 256KiB).",
        ));
    }
    let mut q: Request =
        decode(body).map_err(|e| invalid(&format!("Invalid WAF JSON: {}", e.1)))?;
    let raw: serde_json::Value = serde_json::from_slice(&normalize(body)).map_err(message)?;
    for k in raw.as_object().ok_or_else(super::internal)?.keys() {
        if !allowed.contains(&k.as_str()) {
            return Err(invalid(&format!(
                "Unsupported field for this operation: {k}"
            )));
        }
    }
    for key in required {
        if raw.get(*key).is_none() {
            return Err(invalid(&format!("Missing required field: {key}")));
        }
    }
    if allowed.contains(&"Scope") && q.scope != "REGIONAL" {
        return Err(invalid("Only REGIONAL scope is supported."));
    }
    if allowed.contains(&"Id") && (!uuid(&q.id) || !name(&q.name)) {
        return Err(invalid("Specify a valid Web ACL Id and Name."));
    }
    if allowed.contains(&"WebACLId")
        && (!uuid(&q.web_acl_id) || !name(&q.web_acl_name) || !name(&q.rule_name))
    {
        return Err(invalid(
            "Specify a valid WebACLId, WebACLName and RuleName.",
        ));
    }
    if allowed.contains(&"LockToken") && !uuid(&q.lock_token) {
        return Err(invalid("Specify a valid LockToken."));
    }
    if !q.next_marker.is_empty() && !uuid(&q.next_marker) {
        return Err(invalid("Invalid NextMarker."));
    }
    if raw.get("Limit").is_none() {
        q.limit = 100
    }
    if !(1..=100).contains(&q.limit) {
        return Err(invalid("Limit must be 1–100."));
    }
    Ok(q)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn strict_shape_and_exact_names() {
        for (body, why) in [
            (
                r#"{"Scope":"REGIONAL","Scope":"REGIONAL"}"#,
                "duplicate field Scope",
            ),
            (r#"{"scope":"REGIONAL"}"#, "unknown field scope"),
            (r#"{"DefaultAction":{"Allow":[]}}"#, "expected object"),
            (
                r#"{"VisibilityConfig":{"SampledRequestsEnabled":false,"CloudWatchMetricsEnabled":false}}"#,
                "missing field MetricName",
            ),
            (r#"{"Rules":[null]}"#, "null values are unsupported"),
            (r#"{"Rules":{}}"#, "expected array"),
            ("{}{}", "trailing JSON content"),
        ] {
            assert_eq!(
                decode::<Request>(body.as_bytes()).unwrap_err().1,
                why,
                "{body}"
            );
        }
    }
    #[test]
    fn optional_properties_are_admitted_before_limit_validation() {
        let q = parse("ListWebACLs", br#"{"Scope":"REGIONAL","Limit":1}"#).unwrap();
        assert_eq!(q.limit, 1);
        let q=parse("CreateWebACL",br#"{"Scope":"REGIONAL","Name":"case","DefaultAction":{"Allow":{}},"VisibilityConfig":{"SampledRequestsEnabled":false,"CloudWatchMetricsEnabled":false,"MetricName":"demo"},"Tags":[{"Key":"owner","Value":"team"}],"Description":"test","Rules":[]}"#).unwrap();
        assert_eq!(q.tags[0].key, "owner");
        assert_eq!(
            parse("ListWebACLs", br#"{"Scope":"REGIONAL","Limit":0}"#)
                .unwrap_err()
                .1,
            "Limit must be 1–100."
        );
    }
}
