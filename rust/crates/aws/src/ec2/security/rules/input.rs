//! The catalog checks ID shapes and tags before IAM. Source semantics and
//! unsupported legacy arguments are evaluated only after the group grant.
pub(in crate::ec2) mod form;
#[cfg(test)]
mod tests;

use super::{BTreeMap, Fields, Permission, Query, Result, err, invalid};
use serde_json::Value;
use std::net::IpAddr;

pub(in crate::ec2) fn clip(s: &str) -> String {
    if s.len() > 256 {
        format!("{}...", String::from_utf8_lossy(&s.as_bytes()[..256]))
    } else {
        s.into()
    }
}
fn text(v: &Value) -> &str {
    v.as_str().unwrap_or_default()
}
fn items(v: &Value) -> &[Value] {
    v.as_array().map_or(&[], Vec::as_slice)
}
fn id(v: &Value, prefix: &str, code: &'static str) -> Result<()> {
    if let Some(s) = v.as_str()
        && !s.strip_prefix(prefix).is_some_and(|tail| {
            matches!(tail.len(), 8 | 17)
                && tail.bytes().all(|b| matches!(b,b'a'..=b'f'|b'0'..=b'9'))
        })
    {
        return Err(err(code, format!("Invalid id: \"{}\"", clip(s))));
    }
    Ok(())
}
/// The IDs that a listing names. The code of a malformed one is the kind's own.
pub(in crate::ec2) fn listed(input: &Value) -> Result<()> {
    for (member, prefix, code) in [
        ("PrefixListIds", "pl-", "InvalidPrefixListId.Malformed"),
        (
            "SecurityGroupRuleIds",
            "sgr-",
            "InvalidSecurityGroupRuleId.Malformed",
        ),
        (
            "NetworkInterfaceIds",
            "eni-",
            "InvalidNetworkInterfaceId.Malformed",
        ),
    ] {
        for value in items(&input[member]) {
            id(value, prefix, code)?;
        }
    }
    for address in items(&input["PublicIps"]) {
        let parts = text(address).split('.').collect::<Vec<_>>();
        if parts.len() != 4
            || !parts
                .iter()
                .all(|p| matches!(p.len(), 1..=3) && p.bytes().all(|b| b.is_ascii_digit()))
        {
            return Err(err(
                "InvalidAddress.Malformed",
                format!("Invalid id: \"{}\"", clip(text(address))),
            ));
        }
    }
    for options in items(&input["DhcpOptionsIds"]) {
        if options != "default" {
            id(options, "dopt-", "InvalidDhcpOptionsId.Malformed")?;
        }
    }
    Ok(())
}
fn identifiers(input: &Value) -> Result<()> {
    let rules = items(&input["IpPermissions"]);
    for r in rules {
        for source in items(&r["PrefixListIds"]) {
            id(
                &source["PrefixListId"],
                "pl-",
                "InvalidPrefixListId.Malformed",
            )?;
        }
    }
    id(&input["GroupId"], "sg-", "InvalidGroupId.Malformed")?;
    for r in rules {
        for source in items(&r["UserIdGroupPairs"]) {
            id(&source["GroupId"], "sg-", "InvalidGroupId.Malformed")?;
        }
    }
    for rule in items(&input["SecurityGroupRuleIds"]) {
        id(rule, "sgr-", "InvalidSecurityGroupRuleId.Malformed")?;
    }
    Ok(())
}

fn tags(input: &Value) -> Result<BTreeMap<String, String>> {
    let mut out = BTreeMap::new();
    for spec in items(&input["TagSpecifications"]) {
        let kind = text(&spec["ResourceType"]);
        if kind != "security-group-rule" {
            return Err(invalid(format!(
                "'{}' is not a valid taggable resource type for this operation.",
                clip(kind)
            )));
        }
        for tag in items(&spec["Tags"]) {
            let key = text(&tag["Key"]);
            let value = text(&tag["Value"]);
            if !(1..=128).contains(&key.chars().count())
                || value.chars().count() > 256
                || key.to_lowercase().starts_with("aws:")
            {
                return Err(invalid(
                    "Tag keys have 1 to 128 characters and do not start with aws:, and tag values have at most 256 characters.",
                ));
            }
            if out.insert(key.to_owned(), value.to_owned()).is_some() {
                return Err(invalid(format!(
                    "Tag key {key:?} is specified more than once."
                )));
            }
        }
    }
    Ok(out)
}
fn start(action: &str, fields: &Fields) -> Result<(Value, Query)> {
    let raw = form::decode(action, fields)?;
    identifiers(&raw)?;
    let tags = tags(&raw)?;
    if raw.get("GroupName").is_some() {
        return Err(invalid(
            "GroupName names a group of a default VPC, which the simulator does not have; use GroupId.",
        ));
    }
    let group = raw["GroupId"]
        .as_str()
        .filter(|g| !g.is_empty())
        .ok_or_else(|| {
            err(
                "MissingParameter",
                "The request must contain the parameter GroupId.",
            )
        })?;
    let query = Query {
        action: action.into(),
        group: group.into(),
        dry: raw["DryRun"] == true,
        tags,
        ..Default::default()
    };
    Ok((raw, query))
}

pub(super) fn target(action: &str, fields: &Fields) -> Result<String> {
    Ok(start(action, fields)?.1.group)
}

fn allowed(input: &Value, operation: &str, members: &[&str]) -> Result<()> {
    for key in input.as_object().into_iter().flat_map(|m| m.keys()) {
        if !members.contains(&key.as_str()) {
            return Err(err(
                "UnsupportedOperation",
                format!("{key} of {operation} is not supported by the simulator."),
            ));
        }
    }
    Ok(())
}
fn protocol(input: &Value, egress: bool) -> Result<Permission> {
    let raw = text(&input["IpProtocol"]).to_lowercase();
    let proto = match raw.as_str() {
        "6" => "tcp",
        "17" => "udp",
        "1" => "icmp",
        "58" => "icmpv6",
        other => other,
    };
    let mut from = input["FromPort"].as_i64();
    let mut to = input["ToPort"].as_i64();
    let bounds = match proto {
        "" => {
            return Err(err(
                "MissingParameter",
                "Each rule must contain the parameter IpProtocol.",
            ));
        }
        "tcp" | "udp" => 0..=65535,
        "icmp" => -1..=255,
        "icmpv6" => {
            if from.is_none() && to.is_none() {
                from = Some(-1);
                to = Some(-1);
            }
            -1..=255
        }
        _ => {
            if !proto
                .parse::<i64>()
                .is_ok_and(|n| (-1..=255).contains(&n) && n.to_string() == proto)
            {
                return Err(invalid(format!(
                    "Invalid value '{}' for IP protocol. Unknown protocol.",
                    clip(proto)
                )));
            }
            from = Some(-1);
            to = Some(-1);
            -1..=255
        }
    };
    let (Some(from), Some(to)) = (from, to) else {
        return Err(invalid(format!(
            "Must specify both from and to ports, or an ICMP type and code, with {proto}."
        )));
    };
    if !bounds.contains(&from)
        || !bounds.contains(&to)
        || (*bounds.end() > 255 && from > to)
        || (from == -1 && to != -1)
    {
        return Err(invalid(format!(
            "Invalid port range or ICMP type and code {from} to {to} for {proto}."
        )));
    }
    Ok(Permission {
        egress,
        protocol: proto.into(),
        from,
        to,
        ..Default::default()
    })
}
fn network(s: &str, v4: bool) -> Option<String> {
    let (address, bits) = s.split_once('/')?;
    let n = bits.parse::<u32>().ok()?;
    if bits != n.to_string() {
        return None;
    }
    let ip = address.parse::<IpAddr>().ok()?;
    match ip {
        IpAddr::V4(a) if v4 && n <= 32 && a.to_bits().trailing_zeros() >= 32 - n => {}
        IpAddr::V6(a)
            if !v4
                && n <= 128
                && a.to_ipv4_mapped().is_none()
                && a.to_bits().trailing_zeros() >= 128 - n => {}
        _ => return None,
    }
    Some(format!("{ip}/{n}"))
}
fn source(
    rule: &Permission,
    item: &Value,
    list: &str,
    key: &str,
    revoke: bool,
) -> Result<Permission> {
    if let Some(user) = item.get("UserId")
        && user != "000000000000"
    {
        return Err(err(
            "InvalidGroup.NotFound",
            format!(
                "The simulator has no security group of the account {}.",
                clip(text(user))
            ),
        ));
    }
    allowed(item, list, &[key, "Description", "UserId"])?;
    let raw = text(&item[key]);
    if raw.is_empty() {
        return Err(err(
            "MissingParameter",
            "Each source of a rule must have a CIDR block or an ID.",
        ));
    }
    let source = if key.starts_with("Cidr") {
        network(raw, key == "CidrIp").ok_or_else(|| {
            invalid(format!(
                "CIDR block {} is malformed or has host bits.",
                clip(raw)
            ))
        })?
    } else {
        raw.to_owned()
    };
    let description = if revoke {
        ""
    } else {
        text(&item["Description"])
    };
    if description.len() > 255
        || !description
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b" ._:/()#,@[]+=&;{}!$*-".contains(&b))
    {
        return Err(invalid(
            "The description of a rule has at most 255 characters: letters, digits, spaces and ._-:/()#,@[]+=&;{}!$*",
        ));
    }
    Ok(Permission {
        source,
        description: description.into(),
        ..rule.clone()
    })
}

pub(super) fn parse(action: &str, fields: &Fields) -> Result<Query> {
    let (input, mut q) = start(action, fields)?;
    let revoke = action.starts_with("Revoke");
    allowed(
        &input,
        action,
        &[
            "GroupId",
            "DryRun",
            "IpPermissions",
            if revoke {
                "SecurityGroupRuleIds"
            } else {
                "TagSpecifications"
            },
        ],
    )?;
    for permission in items(&input["IpPermissions"]) {
        let rule = protocol(permission, action.ends_with("Egress"))?;
        let before = q.rules.len();
        for (list, key) in [
            ("IpRanges", "CidrIp"),
            ("Ipv6Ranges", "CidrIpv6"),
            ("PrefixListIds", "PrefixListId"),
            ("UserIdGroupPairs", "GroupId"),
        ] {
            for item in items(&permission[list]) {
                q.rules.push(source(&rule, item, list, key, revoke)?);
            }
        }
        if q.rules.len() == before {
            return Err(err(
                "MissingParameter",
                "Each permission must name a CIDR block, a prefix list or a security group.",
            ));
        }
    }
    if revoke {
        q.ids = items(&input["SecurityGroupRuleIds"])
            .iter()
            .map(|v| text(v).to_owned())
            .collect();
        if q.rules.is_empty() == q.ids.is_empty() {
            return Err(err(
                "InvalidParameterCombination",
                "Name the rules either by IpPermissions or by SecurityGroupRuleIds.",
            ));
        }
    } else {
        if q.rules.is_empty() {
            return Err(err(
                "MissingParameter",
                "The request must contain the parameter IpPermissions.",
            ));
        }
        if q.tags.len() > 50 {
            return Err(err(
                "TagLimitExceeded",
                "At most 50 tags are supported per resource.",
            ));
        }
    }
    Ok(q)
}
