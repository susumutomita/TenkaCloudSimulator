//! CloudFront VPC origin declarations reference a local application load balancer.
use super::{Object, Result, Value};
use alloc::{collections::BTreeSet, format, string::String, vec::Vec};
use serde::{Deserialize, Serialize};

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Config {
    pub name: String,
    #[serde(rename = "ARN")]
    pub arn: String,
    #[serde(rename = "HTTPPort")]
    pub http_port: i64,
    #[serde(rename = "HTTPSPort")]
    pub https_port: i64,
    pub origin_protocol_policy: String,
    pub origin_ssl_protocols: Option<Protocols>,
}

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Protocols {
    pub quantity: i64,
    pub items: Vec<String>,
}

#[derive(Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "PascalCase")]
pub struct Tag {
    pub key: String,
    pub value: String,
}

fn valid_text(s: &str) -> bool {
    s.chars()
        .all(|c| c >= ' ' && c != '\u{fffe}' && c != '\u{ffff}')
}

fn tags(value: Option<&Value>) -> Result<Option<Vec<Tag>>> {
    let Some(value) = value else { return Ok(None) };
    let entries = value.array().ok_or("VPC origin Tags must be an array")?;
    let mut tags = Vec::new();
    let invalid = "each VPC origin tag requires Key and Value strings";
    for entry in entries {
        let tag = entry.object().filter(|t| t.len() == 2).ok_or(invalid)?;
        let (Some(Value::String(key)), Some(Value::String(value))) =
            (tag.get("Key"), tag.get("Value"))
        else {
            return Err(invalid.into());
        };
        tags.push(Tag {
            key: key.clone(),
            value: value.clone(),
        });
    }
    if tags.len() > 50 {
        return Err("A VPC origin supports up to 50 tags.".into());
    }
    let mut seen = BTreeSet::new();
    for tag in &tags {
        if !valid_text(&tag.key)
            || !valid_text(&tag.value)
            || tag.key.is_empty()
            || tag.key.chars().count() > 128
            || tag.value.chars().count() > 256
            || tag.key.to_lowercase().starts_with("aws:")
            || !seen.insert(&tag.key)
        {
            return Err("Tag keys must be unique, nonempty and within tag limits.".into());
        }
    }
    Ok((!tags.is_empty()).then_some(tags))
}

pub fn config(
    properties: &Object,
    is_alb: impl Fn(&str) -> bool,
) -> Result<(Config, Option<Vec<Tag>>)> {
    for k in properties.keys() {
        if !matches!(k.as_str(), "VpcOriginEndpointConfig" | "Tags") {
            return Err(format!("unsupported VPC origin property {k}"));
        }
    }
    let mut c = Config {
        http_port: 80,
        https_port: 443,
        ..Default::default()
    };
    if let Some(raw) = properties
        .get("VpcOriginEndpointConfig")
        .and_then(Value::object)
    {
        for (k, v) in raw {
            match k.as_str() {
                "Name" => c.name = v.text().into(),
                "Arn" => c.arn = v.text().into(),
                "OriginProtocolPolicy" => c.origin_protocol_policy = v.text().into(),
                "HTTPPort" | "HTTPSPort" => {
                    let port = v
                        .text()
                        .parse()
                        .map_err(|_| format!("{k} must be a TCP port"))?;
                    if k == "HTTPPort" {
                        c.http_port = port
                    } else {
                        c.https_port = port
                    }
                }
                "OriginSSLProtocols" => {
                    let items = v.array().ok_or_else(|| format!("{k} must be an array"))?;
                    c.origin_ssl_protocols = Some(Protocols {
                        quantity: items.len() as i64,
                        items: items.iter().map(|v| v.text().into()).collect(),
                    });
                }
                _ => return Err(format!("unsupported VPC origin endpoint property {k}")),
            }
        }
    }
    if c.name.trim().is_empty() || c.name.len() > 128 || !valid_text(&c.name) {
        return Err("Use a VPC origin name of 1–128 bytes.".into());
    }
    if !is_alb(&c.arn) {
        return Err("Use a local Application Load Balancer ARN.".into());
    }
    if c.origin_protocol_policy != "http-only" {
        return Err(
            "Only HTTP origins on internal Application Load Balancers are supported.".into(),
        );
    }
    if !(1..=65535).contains(&c.http_port) || !(1..=65535).contains(&c.https_port) {
        return Err("HTTPPort and HTTPSPort must be between 1 and 65535.".into());
    }
    if c.origin_ssl_protocols
        .as_ref()
        .is_some_and(|p| p.items != ["TLSv1.2"])
    {
        return Err("Only TLSv1.2 is accepted in the optional OriginSslProtocols setting.".into());
    }
    Ok((c, tags(properties.get("Tags"))?))
}
