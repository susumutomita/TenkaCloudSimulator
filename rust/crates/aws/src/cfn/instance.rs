//! The instance owns its implicit interface and disk. Compilation does not
//! reserve or launch either of them. Placement reads the stack transaction.
use super::{
    Error, Result, iam, internal,
    records::{Record, Resource},
    store::{authorize, namespace},
    vpc,
};
use crate::ec2::store::{Network, read};
use base64::{Engine as _, engine::general_purpose::STANDARD};
use rusqlite::{Transaction, params};
use serde_json::Value;
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_core::policy::Snapshot;

#[cfg(test)]
mod offline;
#[cfg(test)]
mod tests;

pub(super) const KIND: &str = "AWS::EC2::Instance";
const SUBNET: &str = "AWS::EC2::Subnet";
const PUBLIC: &str = "AssociatePublicIpAddress";

fn memory(kind: &str) -> Result<u32> {
    match kind {
        "t3.micro" => Ok(1024),
        "t3.small" => Ok(2048),
        "t3.medium" => Ok(4096),
        _ => Err(Error::validation(
            "a local instance supports InstanceType t3.micro, t3.small and t3.medium",
        )),
    }
}

fn metadata_hops(p: &Value) -> Result<u8> {
    let Some(options) = p.get("MetadataOptions") else {
        return Ok(2);
    };
    let fields = options
        .as_object()
        .ok_or_else(|| Error::validation("MetadataOptions must be an object"))?;
    let mut hops = 2;
    for (key, value) in fields {
        match (key.as_str(), value.as_str()) {
            ("HttpTokens", Some("required"))
            | ("HttpEndpoint", Some("enabled"))
            | ("HttpProtocolIpv6" | "InstanceMetadataTags", Some("disabled")) => {}
            ("HttpPutResponseHopLimit", _) => {
                let text = match value {
                    Value::Number(n) => n.to_string(),
                    _ => value.as_str().unwrap_or_default().to_owned(),
                };
                hops = text
                    .parse::<u8>()
                    .ok()
                    .filter(|n| !text.starts_with('+') && (1..=64).contains(n))
                    .ok_or_else(|| {
                        Error::validation(
                            "HttpPutResponseHopLimit must be a whole number from 1 to 64",
                        )
                    })?;
            }
            _ => {
                return Err(Error::validation(format!(
                    "a local instance does not support this value of MetadataOptions.{key}: metadata is served on IPv4, with a token and without tags"
                )));
            }
        }
    }
    Ok(hops)
}

fn interface(p: &mut Value) -> Result<()> {
    let Some(raw) = p.get("NetworkInterfaces") else {
        return Ok(());
    };
    for key in ["SubnetId", "SecurityGroupIds"] {
        if p.get(key).is_some() {
            return Err(Error::validation(format!(
                "an instance has either NetworkInterfaces or {key}"
            )));
        }
    }
    let fields = raw
        .as_array()
        .filter(|a| a.len() == 1)
        .and_then(|a| a[0].as_object())
        .ok_or_else(|| Error::validation("a local instance has one entry in NetworkInterfaces"))?;
    let mut rest = serde_json::json!({});
    let mut props = serde_json::Map::new();
    for (key, value) in fields {
        match key.as_str() {
            "SubnetId" => {
                props.insert("SubnetId".into(), value.clone());
            }
            "GroupSet" => {
                props.insert("SecurityGroupIds".into(), value.clone());
            }
            PUBLIC => rest[PUBLIC] = value.clone(),
            "DeviceIndex" if value == "0" || value.as_u64() == Some(0) => {}
            "DeleteOnTermination" if value == "true" || value.as_bool() == Some(true) => {}
            _ => {
                return Err(Error::validation(format!(
                    "a local instance does not support this value of NetworkInterfaces.{key}: it has a new interface with DeviceIndex 0"
                )));
            }
        }
    }
    if !fields.contains_key("DeviceIndex") {
        return Err(Error::validation("NetworkInterfaces requires DeviceIndex"));
    }
    vpc::flag(&rest, PUBLIC, false)?;
    p.as_object_mut().ok_or_else(internal)?.extend(props);
    p["NetworkInterfaces"] = Value::Array(vec![rest]);
    Ok(())
}

fn user_data(encoded: &str) -> Result<Vec<u8>> {
    // Go StdEncoding.Strict ignores CR/LF and rejects non-zero padding bits.
    STANDARD
        .decode(encoded.replace(['\r', '\n'], ""))
        .ok()
        .filter(|data| data.len() <= 16384)
        .ok_or_else(|| Error::validation("invalid bounded instance UserData"))
}

fn check_properties(p: &Value) -> Result<()> {
    for key in p.as_object().into_iter().flat_map(|m| m.keys()) {
        if !matches!(
            key.as_str(),
            "ImageId"
                | "InstanceType"
                | "IamInstanceProfile"
                | "SubnetId"
                | "SecurityGroupIds"
                | "Tags"
                | "UserData"
                | "MetadataOptions"
                | "NetworkInterfaces"
        ) {
            return Err(Error::validation(format!(
                "unsupported EC2 instance property {key}"
            )));
        }
    }
    Ok(())
}

pub(super) fn compile(
    record: &Record,
    key: &str,
    properties: &mut Value,
    attrs: &mut BTreeMap<String, String>,
) -> Result<String> {
    interface(properties)?;
    check_properties(properties)?;
    for name in [
        "ImageId",
        "InstanceType",
        "IamInstanceProfile",
        "SubnetId",
        "UserData",
    ] {
        if properties[name].as_str().is_none_or(str::is_empty) {
            return Err(Error::validation(format!("instance requires {name}")));
        }
    }
    memory(properties["InstanceType"].as_str().unwrap_or_default())?;
    metadata_hops(properties)?;
    vpc::tags(&properties["Tags"])?;
    user_data(properties["UserData"].as_str().unwrap_or_default())?;
    let groups = properties["SecurityGroupIds"]
        .as_array()
        .filter(|a| (1..=5).contains(&a.len()))
        .ok_or_else(|| Error::validation("invalid instance security groups"))?;
    let mut seen = BTreeSet::new();
    for group in groups {
        if !group
            .as_str()
            .is_some_and(|s| !s.is_empty() && seen.insert(s))
        {
            return Err(Error::validation("invalid instance security group"));
        }
    }
    let digest = crate::sdk::digest_text(format!("{}\0{key}", record.id).as_bytes());
    let id = format!("i-{}", &digest[..17]);
    attrs.insert(
        format!("{key}.PublicDnsName"),
        format!("{id}.simulator.invalid"),
    );
    Ok(id)
}

fn role<'a>(record: &'a Record, r: &Resource) -> Result<&'a str> {
    let name = r.properties["IamInstanceProfile"]
        .as_str()
        .unwrap_or_default();
    record
        .resources
        .iter()
        .filter(|p| p.kind == iam::PROFILE && p.physical_id == name)
        .filter_map(|p| p.native_iam.as_ref()?.get("RoleName")?.as_str())
        .find(|v| !v.is_empty())
        .ok_or_else(|| {
            Error::validation("local instance requires a native same-stack instance profile")
        })
}

pub(super) fn permissions(
    policy: &Snapshot,
    record: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    let region = &record.region;
    let arn = |kind: &str, id: &str| format!("arn:aws:ec2:{region}:000000000000:{kind}/{id}");
    let instance = arn("instance", &r.physical_id);
    if deleting {
        return authorize(policy, "ec2:TerminateInstances", &instance);
    }
    // Go returns an ordinary error for a missing native role here, so
    // cfnError sends its generic InternalFailure to the client.
    let role = role(record, r).map_err(|_| internal())?;
    authorize(policy, "iam:PassRole", &iam::attribute(iam::ROLE, role).1)?;
    let suffix = r.physical_id.strip_prefix("i-").unwrap_or(&r.physical_id);
    let p = &r.properties;
    let run = |resource: &str| authorize(policy, "ec2:RunInstances", resource);
    run(&instance)?;
    run(&format!(
        "arn:aws:ec2:{region}::image/{}",
        p["ImageId"].as_str().unwrap_or_default()
    ))?;
    run(&arn("subnet", p["SubnetId"].as_str().unwrap_or_default()))?;
    run(&arn("network-interface", &format!("eni-{suffix}")))?;
    run(&arn("volume", &format!("vol-{suffix}")))?;
    for group in p["SecurityGroupIds"].as_array().into_iter().flatten() {
        run(&arn("security-group", group.as_str().unwrap_or_default()))?;
    }
    if p["Tags"].as_array().is_some_and(|a| !a.is_empty()) {
        authorize(policy, "ec2:CreateTags", &instance)?;
    }
    Ok(())
}

fn invalid() -> Error {
    Error::validation(
        "Instance requires a subnet and security groups in the same VPC owned by this stack.",
    )
}

fn owned(tx: &Transaction<'_>, record: &Record, kind: &str, id: &str) -> Result<Network> {
    let mut declared = record
        .resources
        .iter()
        .filter(|r| r.kind == kind && r.physical_id == id);
    let r = declared.next().ok_or_else(invalid)?;
    if id.is_empty() || declared.next().is_some() {
        return Err(invalid());
    }
    let state = read(tx, &record.region, id)
        .map_err(|_| internal())?
        .ok_or_else(invalid)?;
    if state.kind != kind
        || state.stack_id != record.id
        || state.vpc_id != r.properties["VpcId"].as_str().unwrap_or_default()
    {
        return Err(invalid());
    }
    let claimed:bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM aws_cfn_ownership WHERE namespace=? AND kind=? AND physical_id=? AND stack_id=?)",
        params![namespace(record,r),kind,id,record.id], |row| row.get(0))?;
    if !claimed {
        return Err(invalid());
    }
    Ok(state)
}

pub(super) fn placement(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<()> {
    let p = &r.properties;
    let subnet = owned(
        tx,
        record,
        SUBNET,
        p["SubnetId"].as_str().unwrap_or_default(),
    )?;
    owned(tx, record, vpc::KIND, &subnet.vpc_id)?;
    if let Some(list) = p["NetworkInterfaces"].as_array()
        && list.len() == 1
        && !vpc::flag(&list[0], PUBLIC, subnet.public_ip).is_ok_and(|b| b == subnet.public_ip)
    {
        return Err(Error::validation(
            "AssociatePublicIpAddress of a local instance must be the same as MapPublicIpOnLaunch of its subnet.",
        ));
    }
    let groups = p["SecurityGroupIds"]
        .as_array()
        .filter(|a| (1..=5).contains(&a.len()))
        .ok_or_else(invalid)?;
    let mut seen = BTreeSet::new();
    for group in groups {
        let id = group.as_str().unwrap_or_default();
        if !seen.insert(id) || owned(tx, record, vpc::security::KIND, id)?.vpc_id != subnet.vpc_id {
            return Err(invalid());
        }
    }
    Ok(())
}
