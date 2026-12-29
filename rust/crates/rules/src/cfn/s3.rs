//! Native stack bucket properties and their corresponding IAM actions.
use super::{Object, Result, Value};
use crate::buckets::{
    Failure,
    config::{self, Tag},
    lifecycle::{self, Expiration, Filter, Rule},
    public_access::FIELDS,
    valid_name,
};
use alloc::{format, string::String, vec, vec::Vec};

#[derive(Default)]
pub struct Settings {
    pub status: String,
    pub access: Option<[bool; 4]>,
    pub tags: Vec<Tag>,
    pub lifecycle: Option<Vec<Rule>>,
}

pub fn actions(has: impl Fn(&str) -> bool, deleting: bool) -> Vec<&'static str> {
    if deleting {
        return vec!["s3:DeleteBucket"];
    }
    let mut actions = vec!["s3:CreateBucket"];
    for (field, action) in [
        ("VersioningConfiguration", "s3:PutBucketVersioning"),
        (
            "PublicAccessBlockConfiguration",
            "s3:PutBucketPublicAccessBlock",
        ),
        ("Tags", "s3:PutBucketTagging"),
        ("BucketEncryption", "s3:PutEncryptionConfiguration"),
        ("LifecycleConfiguration", "s3:PutLifecycleConfiguration"),
    ] {
        if has(field) {
            actions.push(action);
        }
    }
    actions
}

pub fn name(stack: &str, logical: &str, props: &Object, suffix: &str) -> Result<String> {
    if let Some(raw) = props.get("BucketName") {
        return if valid_name(raw.text()) {
            Ok(raw.text().into())
        } else {
            Err("Invalid explicit S3 BucketName.".into())
        };
    }
    let base = format!("{stack}-{logical}").to_lowercase();
    let base = base
        .get(..base.len().min(46))
        .unwrap_or_default()
        .trim_matches('-');
    let name = format!("{base}-{suffix}");
    if !valid_name(&name) {
        return Err("Cannot generate a DNS-compatible S3 bucket name.".into());
    }
    Ok(name)
}

fn encryption(raw: &Value) -> Option<bool> {
    let conf = raw.object()?;
    let [rule] = conf.get("ServerSideEncryptionConfiguration")?.array()? else {
        return None;
    };
    let rule = rule.object()?;
    let standard = rule.get("ServerSideEncryptionByDefault")?.object()?;
    Some(
        conf.len() == 1
            && standard.len() == 1
            && standard.get("SSEAlgorithm")?.text() == "AES256"
            && (rule.len() == 1
                || rule.len() == 2 && rule.get("BucketKeyEnabled") == Some(&Value::Bool(false))),
    )
}

fn lifecycle(
    raw: &Value,
    next_id: impl FnMut() -> core::result::Result<String, Failure>,
) -> Result<Vec<Rule>> {
    let list = raw
        .object()
        .filter(|c| c.len() == 1)
        .and_then(|c| c.get("Rules"))
        .and_then(Value::array)
        .ok_or("only a list of Rules is supported.")?;
    let mut rules = Vec::new();
    for item in list {
        let fields = item.object().ok_or("a rule must be an object.")?;
        let mut rule = Rule::default();
        let mut prefix = String::new();
        for (key, value) in fields {
            match key.as_str() {
                "Id" | "Status" | "Prefix" => {
                    let Value::String(v) = value else {
                        return Err(format!("{key} must be a string."));
                    };
                    match key.as_str() {
                        "Id" => rule.id = v.clone(),
                        "Status" => rule.status = v.clone(),
                        _ => prefix = v.clone(),
                    }
                }
                "ExpirationInDays" => {
                    let days = value
                        .scalar_text()
                        .and_then(|v| v.parse().ok())
                        .ok_or("ExpirationInDays must be a whole number.")?;
                    rule.expiration = Some(Expiration { days, other: None });
                }
                _ => {
                    return Err(format!(
                        "a rule supports Id, Status, Prefix and ExpirationInDays, not {key}."
                    ));
                }
            }
        }
        rule.filter = Some(Filter {
            prefix: Some(prefix),
            other: None,
        });
        rules.push(rule);
    }
    lifecycle::validate(&mut rules, next_id).map_err(|e| e.message.into_owned())?;
    Ok(rules)
}

pub fn settings(
    props: &Object,
    mut next_id: impl FnMut() -> core::result::Result<String, Failure>,
) -> Result<Settings> {
    let mut out = Settings::default();
    for (key, value) in props {
        match key.as_str() {
            "BucketName"
            | "VersioningConfiguration"
            | "PublicAccessBlockConfiguration"
            | "Tags" => {}
            "BucketEncryption" => {
                if encryption(value) != Some(true) {
                    return Err("BucketEncryption supports one rule with the SSEAlgorithm AES256, the encryption that every bucket has.".into());
                }
            }
            "LifecycleConfiguration" => {
                out.lifecycle = Some(
                    lifecycle(value, &mut next_id)
                        .map_err(|e| format!("LifecycleConfiguration: {e}"))?,
                )
            }
            _ => return Err(format!("Unsupported S3 bucket property: {key}")),
        }
    }
    if let Some(raw) = props.get("VersioningConfiguration") {
        let conf = raw
            .object()
            .filter(|c| c.len() == 1)
            .ok_or("VersioningConfiguration requires only Status.")?;
        let status = conf.get("Status").map(Value::text).unwrap_or_default();
        if !matches!(status, "Enabled" | "Suspended") {
            return Err("S3 versioning Status must be Enabled or Suspended.".into());
        }
        out.status = status.into();
    }
    if let Some(raw) = props.get("PublicAccessBlockConfiguration") {
        let mut access = [false; 4];
        for (key, value) in raw
            .object()
            .ok_or("PublicAccessBlockConfiguration must be an object.")?
        {
            let (Some(index), Value::Bool(flag)) = (FIELDS.iter().position(|&f| f == key), value)
            else {
                return Err("Public access block requires supported boolean fields.".into());
            };
            access[index] = *flag;
        }
        out.access = Some(access);
    }
    if let Some(raw) = props.get("Tags") {
        for item in raw.array().ok_or("S3 Tags must be an array.")? {
            let tag = item
                .object()
                .filter(|c| c.len() == 2)
                .ok_or("Each S3 tag requires Key and Value.")?;
            let (Some(Value::String(key)), Some(Value::String(value))) =
                (tag.get("Key"), tag.get("Value"))
            else {
                return Err("S3 tag Key and Value must be strings.".into());
            };
            out.tags.push(Tag {
                key: key.clone(),
                value: value.clone(),
            });
        }
        config::validate(&out.tags).map_err(|e| e.message.into_owned())?;
    }
    Ok(out)
}
