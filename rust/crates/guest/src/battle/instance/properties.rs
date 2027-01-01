use super::*;
use std::collections::BTreeSet;

pub(super) fn field<'a>(p: &'a Value, k: &str) -> Result<&'a str> {
    p.get(k)
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .with_context(|| format!("invalid EC2 instance {k}"))
}
pub(super) fn validate(p: &Value) -> Result<()> {
    for k in p.as_object().context(LEASE)?.keys() {
        ensure!(
            matches!(
                k.as_str(),
                "ImageId"
                    | "InstanceType"
                    | "IamInstanceProfile"
                    | "SubnetId"
                    | "SecurityGroupIds"
                    | "Tags"
                    | "UserData"
                    | "MetadataOptions"
                    | "NetworkInterfaces"
            ),
            "unsupported EC2 instance property {k}"
        );
    }
    Ok(())
}
pub(super) fn user_data(p: &Value, kind: &str) -> Result<Vec<u8>> {
    let raw = field(p, "UserData")?;
    let bad = || format!("invalid bounded {kind} UserData");
    let encoded = raw.replace(['\r', '\n'], "");
    ensure!(
        encoded.len() <= crate::seed::MAX_USER_DATA_BYTES.div_ceil(3) * 4,
        "{}",
        bad()
    );
    let decoded = STANDARD.decode(encoded).with_context(bad)?;
    ensure!(
        decoded.len() <= crate::seed::MAX_USER_DATA_BYTES,
        "{}",
        bad()
    );
    Ok(decoded)
}
pub(super) fn groups(p: &Value, prefix: &str) -> Result<Vec<String>> {
    let items = p["SecurityGroupIds"]
        .as_array()
        .filter(|v| (1..=5).contains(&v.len()))
        .with_context(|| format!("invalid {prefix}security groups"))?;
    let mut seen = BTreeSet::new();
    items
        .iter()
        .map(|v| {
            v.as_str()
                .filter(|s| !s.is_empty() && seen.insert(*s))
                .map(str::to_owned)
                .with_context(|| format!("invalid {prefix}security group"))
        })
        .collect()
}
pub(super) fn metadata_hops(p: &Value) -> Result<u8> {
    let Some(options) = p.get("MetadataOptions") else {
        return Ok(2);
    };
    let mut hops = 2;
    for (k, v) in options
        .as_object()
        .context("MetadataOptions must be an object")?
    {
        match k.as_str() {
            "HttpTokens" if v == "required" => (),
            "HttpEndpoint" if v == "enabled" => (),
            "HttpProtocolIpv6" | "InstanceMetadataTags" if v == "disabled" => (),
            "HttpPutResponseHopLimit" => {
                let s = match v {
                    Value::String(s) => s.clone(),
                    Value::Number(n) => n.to_string(),
                    _ => String::new(),
                };
                hops = s
                    .bytes()
                    .all(|b| b.is_ascii_digit())
                    .then(|| s.parse::<u8>().ok())
                    .flatten()
                    .filter(|n| (1..=64).contains(n))
                    .context("HttpPutResponseHopLimit must be a whole number from 1 to 64")?;
            }
            _ => anyhow::bail!(
                "a local instance does not support this value of MetadataOptions.{k}: metadata is served on IPv4, with a token and without tags"
            ),
        }
    }
    Ok(hops)
}

pub(super) fn tags(v: &Value) -> Result<()> {
    if v.is_null() {
        return Ok(());
    }
    let items = v
        .as_array()
        .filter(|v| v.len() <= 50)
        .context("invalid network tags")?;
    let mut seen = BTreeSet::new();
    for item in items {
        const BAD: &str = "invalid network tag";
        let pair = item.as_object().filter(|v| v.len() == 2).context(BAD)?;
        let key = pair.get("Key").and_then(Value::as_str).context(BAD)?;
        let value = pair.get("Value").and_then(Value::as_str).context(BAD)?;
        ensure!(
            (1..=128).contains(&key.len())
                && value.len() <= 256
                && !key.to_ascii_lowercase().starts_with("aws:"),
            BAD
        );
        ensure!(seen.insert(key), "duplicate tag");
    }
    Ok(())
}
pub(super) fn interface(p: &mut Value) -> Result<()> {
    let Some(raw) = p.get("NetworkInterfaces").cloned() else {
        return Ok(());
    };
    for k in ["SubnetId", "SecurityGroupIds"] {
        ensure!(
            p.get(k).is_none(),
            "an instance has either NetworkInterfaces or {k}"
        )
    }
    let nic = raw
        .as_array()
        .filter(|v| v.len() == 1)
        .and_then(|v| v[0].as_object())
        .context("a local instance has one entry in NetworkInterfaces")?;
    let mut rest = serde_json::Map::new();
    for (k, v) in nic {
        match k.as_str() {
            "SubnetId" => p["SubnetId"] = v.clone(),
            "GroupSet" => p["SecurityGroupIds"] = v.clone(),
            "AssociatePublicIpAddress" => {
                rest.insert(k.clone(), v.clone());
            }
            "DeviceIndex" if v == "0" || v.as_u64() == Some(0) => (),
            "DeleteOnTermination" if v == true || v == "true" => (),
            _ => anyhow::bail!(
                "a local instance does not support this value of NetworkInterfaces.{k}: it has a new interface with DeviceIndex 0"
            ),
        }
    }
    ensure!(
        nic.contains_key("DeviceIndex"),
        "NetworkInterfaces requires DeviceIndex"
    );
    if let Some(v) = rest.get("AssociatePublicIpAddress") {
        ensure!(
            v.is_boolean() || v == "false" || v == "true",
            "AssociatePublicIpAddress must be Boolean"
        );
    }
    p["NetworkInterfaces"] = Value::Array(vec![Value::Object(rest)]);
    Ok(())
}
