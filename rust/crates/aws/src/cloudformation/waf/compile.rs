use super::*;
use base64::{Engine, engine::general_purpose::STANDARD};
use tenka_sim_rules::waf::{WebAcl, arn};

// Templates preserve scalar numbers as strings and permit an unencoded
// SearchString. Convert to the native request shape before validation.
fn convert(key: &str, value: &mut Value) -> Result<()> {
    match value {
        Value::Array(items) => {
            for item in items {
                convert("", item)?;
            }
        }
        Value::Object(fields) => {
            if key == "ByteMatchStatement" {
                let invalid =
                    || Error::validation("provide one string search value per ByteMatchStatement");
                if let Some(raw) = fields.remove("SearchStringBase64") {
                    if fields.contains_key("SearchString") || !raw.is_string() {
                        return Err(invalid());
                    }
                    fields.insert("SearchString".into(), raw);
                } else if let Some(raw) = fields.get_mut("SearchString") {
                    *raw = Value::String(STANDARD.encode(raw.as_str().ok_or_else(invalid)?));
                }
            }
            for (name, item) in fields {
                convert(name, item)?
            }
        }
        Value::String(s) if matches!(key, "Priority" | "Limit" | "EvaluationWindowSec") => {
            let n = s
                .parse::<i32>()
                .ok()
                .filter(|n| *n >= 0)
                .ok_or_else(|| Error::validation(format!("invalid WAF {key}")))?;
            *value = n.into();
        }
        _ => {}
    }
    Ok(())
}

pub(super) fn acl(region: &str, name: &str, p: &Value) -> Result<WebAcl> {
    for k in p.as_object().into_iter().flat_map(|m| m.keys()) {
        if !matches!(
            k.as_str(),
            "Name"
                | "Scope"
                | "Description"
                | "DefaultAction"
                | "Rules"
                | "VisibilityConfig"
                | "Tags"
        ) {
            return Err(Error::validation(format!(
                "unsupported WebACL property {k}"
            )));
        }
    }
    if p["Scope"] != "REGIONAL" {
        return Err(Error::validation("WebACL requires REGIONAL scope"));
    }
    let mut fields = p.clone();
    convert("", &mut fields)?;
    let data = serde_json::to_vec(&fields).map_err(|_| internal())?;
    let q: waf::Request = waf::decode(&data).map_err(|e| Error::validation(e.1))?;
    let mut acl = WebAcl {
        name: name.into(),
        tags: q.tags,
        description: q.description,
        default_action: q.default_action,
        rules: q.rules,
        visibility_config: q.visibility_config,
        ..Default::default()
    };
    acl.validate(region)
        .map_err(|(_, message)| Error::validation(message))?;
    Ok(acl)
}

pub(in crate::cloudformation) fn compile(
    host: &dyn Host,
    record: &Record,
    key: &str,
    kind: &str,
    p: &Value,
    attrs: &mut BTreeMap<String, String>,
) -> Result<(String, String)> {
    let region = &record.region;
    if kind == ACL {
        let name = if p.get("Name").is_some() {
            field(p, "Name").to_owned()
        } else {
            let hash = crate::sdk::digest_text(format!("{}\0{key}", record.id).as_bytes());
            // Logical IDs have already passed the ASCII identifier check.
            format!(
                "{}-{}",
                key.chars().take(117).collect::<String>(),
                &hash[..10]
            )
        };
        let acl = acl(region, &name, p)?;
        let id = store::new_id(host).map_err(native)?;
        let physical = arn(region, &name, &id);
        attrs.insert(format!("{key}.Arn"), physical.clone());
        attrs.insert(format!("{key}.Id"), id.clone());
        attrs.insert(format!("{key}.Capacity"), acl.capacity.to_string());
        attrs.insert(
            format!("{key}.LabelNamespace"),
            format!("awswaf:000000000000:webacl:{name}:"),
        );
        return Ok((physical, format!("{name}|{id}|REGIONAL")));
    }
    if p.as_object().is_none_or(|m| m.len() != 2) {
        return Err(Error::validation(
            "WebACLAssociation requires only ResourceArn and WebACLArn",
        ));
    }
    let physical = field(p, "ResourceArn");
    store::resource_of(region, physical).map_err(validation)?;
    let (id, name) = store::acl_parts(region, field(p, "WebACLArn")).map_err(validation)?;
    Ok((physical.into(), format!("{name}|{id}|REGIONAL")))
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    #[test]
    fn native_fields_from_template_scalars() -> Result<()> {
        let mut data = json!({"Rules":[{"Priority":"07","Limit":"+50","EvaluationWindowSec":"60","ByteMatchStatement":{"SearchString":"/config"}}]});
        convert("", &mut data)?;
        assert_eq!(
            data,
            json!({"Rules":[{"Priority":7,"Limit":50,"EvaluationWindowSec":60,"ByteMatchStatement":{"SearchString":"L2NvbmZpZw=="}}]})
        );
        let mut encoded = json!({"ByteMatchStatement":{"SearchStringBase64":"L2NvbmZpZw=="}});
        convert("", &mut encoded)?;
        assert_eq!(
            encoded["ByteMatchStatement"],
            data["Rules"][0]["ByteMatchStatement"]
        );
        for mut invalid in [
            json!({"Priority":"2147483648"}),
            json!({"Priority":"-1"}),
            json!({"ByteMatchStatement":{"SearchString":"","SearchStringBase64":""}}),
            json!({"ByteMatchStatement":{"SearchString":123}}),
        ] {
            assert_eq!(convert("", &mut invalid).unwrap_err().0, "ValidationError");
        }
        Ok(())
    }
}
