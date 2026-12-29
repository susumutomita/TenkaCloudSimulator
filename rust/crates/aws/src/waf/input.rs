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
// Check every object before decoding values. In particular, serde normally
// accepts positional arrays for derived structs while WAF requires objects.
pub(crate) trait Document: DeserializeOwned {
    const KIND: &'static str;
}
impl Document for Request {
    const KIND: &'static str = "wafRequest";
}
impl Document for WebAcl {
    const KIND: &'static str = "WAFWebACL";
}
fn shape(
    kind: &str,
    bytes: &[u8],
    prefix: &str,
    scalar_error: &mut Option<Error>,
    zeros: &mut Vec<usize>,
) -> Result<()> {
    use crate::parameters::wire::Fields;
    let Fields(items) = serde_json::from_slice(bytes).map_err(|_| invalid("expected object"))?;
    let schema = fields::schema(kind);
    for &(name, _, required) in schema {
        if required && !items.iter().any(|(k, _)| k == name) {
            return Err(invalid(&format!("missing field {name}")));
        }
    }
    for (key, raw) in items {
        let Some(&(_, ty, _)) = schema.iter().find(|(k, _, _)| *k == key) else {
            return Err(invalid(&format!("unknown field {key}")));
        };
        let path = format!("{prefix}.{key}");
        let value = raw.get();
        if let Some(child) = ty.strip_prefix("[]") {
            let rows: Vec<&serde_json::value::RawValue> =
                serde_json::from_str(value).map_err(|_| invalid("expected array"))?;
            for row in rows {
                shape(child, row.get().as_bytes(), &path, scalar_error, zeros)?
            }
        } else if ty.starts_with("WAF") {
            shape(ty, value.as_bytes(), &path, scalar_error, zeros)?
        } else {
            let actual = match value.as_bytes()[0] {
                b'"' => "string",
                b't' | b'f' => "bool",
                b'[' => "array",
                b'{' => "object",
                _ => "number",
            };
            if matches!(ty, "int" | "int64") && actual == "number" && value.parse::<i64>().is_ok() {
                if value == "-0" {
                    zeros.push(value.as_ptr() as usize)
                }
                continue;
            }
            if actual != ty && scalar_error.is_none() {
                let detail = if actual == "number" && matches!(ty, "int" | "int64") {
                    format!("number {value}")
                } else {
                    actual.to_owned()
                };
                *scalar_error = Some(invalid(&format!(
                    "json: cannot unmarshal {detail} into Go struct field {kind}{path} of type {ty}"
                )));
            }
        }
    }
    Ok(())
}
pub(crate) fn decode<T: Document>(body: &[u8]) -> Result<T> {
    let mut data = normalize(body);
    let mut d = serde_json::Deserializer::from_slice(&data);
    Unique::<32>(0).deserialize(&mut d).map_err(message)?;
    d.end().map_err(|_| invalid("trailing JSON content"))?;
    let mut scalar = None;
    let mut zeros = Vec::new();
    shape(T::KIND, &data, "", &mut scalar, &mut zeros)?;
    if let Some(e) = scalar {
        return Err(e);
    }
    // RawValue borrows the original token. Normalize integral -0 only there.
    let start = data.as_ptr() as usize;
    for offset in zeros {
        data.to_mut()[offset - start] = b' ';
    }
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
        assert_eq!(decode::<Request>(br#"{"Limit":-0}"#).unwrap().limit, 0);
        assert_eq!(
            decode::<Request>(br#"{"Limit":"1"}"#).unwrap_err().1,
            "json: cannot unmarshal string into Go struct field wafRequest.Limit of type int"
        );
        assert_eq!(
            decode::<Request>(br#"{"Tags":[{"Key":[],"Value":"x"}]}"#)
                .unwrap_err()
                .1,
            "json: cannot unmarshal array into Go struct field WAFTag.Tags.Key of type string"
        );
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
