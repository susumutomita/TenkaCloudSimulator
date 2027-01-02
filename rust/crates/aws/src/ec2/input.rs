use super::{Failure, Input, Result, selection};
use std::collections::BTreeMap;
pub(super) const BODY_ERROR: &str = "Query exceeds local bound or could not be read.";
type Fields = BTreeMap<String, Vec<String>>;
pub(super) enum Operation {
    Block(Box<selection::blocks::Query>),
    Instances,
    Preflight(super::security::rules::Fields),
    Rules(super::security::rules::Fields),
    Acl(Box<super::acl::Query>),
    Security(super::security::Query),
    Association(super::routes::association::Mutation),
    Table(super::routes::mutation::Mutation),
    Gateway(super::gateway::Query),
    Subnet(super::subnet::Mutation),
    Subnets(selection::Selection),
    Routes(super::routes::Query),
    Tags(super::tags::Query),
    Create {
        cidr: String,
        tags: BTreeMap<String, String>,
        ipv6: bool,
        invalid_utf8: bool,
    },
    Delete,
    Attribute(String, Option<bool>),
    Describe(selection::Selection),
}
pub(super) struct Query {
    pub action: String,
    pub id: String,
    pub dry: bool,
    pub op: Operation,
}
fn header<'a>(r: &'a Input, name: &str) -> &'a str {
    r.headers()
        .get(name)
        .map_or("", |s| s.to_str().unwrap_or("\u{fffd}"))
}
fn credential(r: &Input) -> Option<&str> {
    header(r, "authorization")
        .split_once("Credential=")
        .and_then(|(_, v)| v.split(',').next())
}
pub(super) fn matches(r: &Input) -> bool {
    match header(r, "x-simulator-service") {
        "" => credential(r).and_then(|v| v.split('/').nth(3)) == Some("ec2"),
        service => service == "ec2",
    }
}
fn bad(s: &str) -> Failure {
    Failure::invalid("InvalidParameterValue", s)
}
fn unsupported(s: &str) -> Failure {
    Failure::invalid("UnsupportedOperation", s)
}
pub(super) fn region(r: &Input, session: bool) -> Result<&str> {
    for name in [
        "authorization",
        "x-simulator-service",
        "x-simulator-region",
        "x-simulator-principal",
        "x-amz-security-token",
        "x-amz-target",
    ] {
        if r.headers().get_all(name).iter().count() > 1 {
            return Err(bad("Duplicate headers are unsupported."));
        }
    }
    if r.method() != "POST"
        || r.uri().path() != "/"
        || !r.uri().query().unwrap_or_default().is_empty()
        || !header(r, "content-type").starts_with("application/x-www-form-urlencoded")
        || !header(r, "x-amz-target").is_empty()
    {
        return Err(Failure::invalid(
            "InvalidRequest",
            "Use POST Query/XML on /.",
        ));
    }
    if !session && !header(r, "x-amz-security-token").is_empty() {
        return Err(Failure::denied(
            "AuthFailure",
            "The session token belongs to no role session of this simulator.",
        ));
    }
    let mut region = header(r, "x-simulator-region");
    let auth = header(r, "authorization");
    if !auth.is_empty() {
        let p: Vec<_> = credential(r)
            .unwrap_or_default()
            .split('/')
            .take(6)
            .collect();
        if !auth.starts_with("AWS4-HMAC-SHA256 ")
            || p.len() != 5
            || !p[0].starts_with("TCSIM")
            || p[1].is_empty()
            || p[3] != "ec2"
            || p[4] != "aws4_request"
        {
            return Err(Failure::denied(
                "UnauthorizedOperation",
                "Use dummy local EC2 credentials.",
            ));
        }
        if !region.is_empty() && region != p[2] {
            return Err(bad("Region scope mismatch."));
        }
        region = p[2];
    }
    if region.is_empty() {
        region = "us-east-1"
    }
    tenka_sim_rules::aws::REGIONS
        .contains(&region)
        .then_some(region)
        .ok_or_else(|| bad("Unsupported region."))
}
fn boolean(v: &str, message: &str) -> Result<bool> {
    v.parse().map_err(|_| bad(message))
}
pub(super) fn values_with_prefix(raw: &[u8], prefix: &str) -> BTreeMap<String, Vec<u8>> {
    let mut tag_bytes = BTreeMap::new();
    for pair in raw.split(|&b| b == b'&') {
        let Some(pos) = pair.iter().position(|&b| b == b'=') else {
            continue;
        };
        let key = percent_encoding::percent_decode(&pair[..pos]).decode_utf8_lossy();
        if key.starts_with(prefix) {
            let encoded: Vec<u8> = pair[pos + 1..]
                .iter()
                .map(|&b| if b == b'+' { b' ' } else { b })
                .collect();
            tag_bytes.insert(
                key.into_owned(),
                percent_encoding::percent_decode(&encoded).collect::<Vec<_>>(),
            );
        }
    }
    tag_bytes
}
pub(super) fn parse(raw: &[u8]) -> Result<Query> {
    if raw.len() > 64 << 10 {
        return Err(Failure::invalid("InvalidRequest", BODY_ERROR));
    }
    // net/url counts empty sections before dropping them.
    if raw.iter().filter(|&&b| b == b'&').count() >= 10_000 {
        return Err(bad("Malformed Query."));
    }
    for (i, b) in raw.iter().enumerate() {
        if *b == b';'
            || (*b == b'%'
                && !raw
                    .get(i + 1..i + 3)
                    .is_some_and(|s| s.iter().all(u8::is_ascii_hexdigit)))
        {
            return Err(bad("Malformed Query."));
        }
    }
    let mut fields = Fields::new();
    let tag_bytes = values_with_prefix(raw, "TagSpecification.");
    for (k, v) in form_urlencoded::parse(raw) {
        fields
            .entry(k.into_owned())
            .or_default()
            .push(v.into_owned());
    }
    let one = |key: &str| {
        fields
            .get(key)
            .filter(|v| v.len() == 1)
            .map_or("", |v| v[0].as_str())
    };
    let action = one("Action");
    if one("Version") == "2016-11-15" && super::preflight::supported(action) {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Preflight(super::security::rules::fields(raw)),
        });
    }
    if one("Version") == "2016-11-15"
        && let Some(allowed) = selection::blocks::parameters(action)
    {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Block(Box::new(selection::blocks::parse(
                action, allowed, &fields, raw,
            )?)),
        });
    }
    if one("Version") == "2016-11-15"
        && matches!(
            action,
            "AuthorizeSecurityGroupIngress"
                | "AuthorizeSecurityGroupEgress"
                | "RevokeSecurityGroupIngress"
                | "RevokeSecurityGroupEgress"
        )
    {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Rules(super::security::rules::fields(raw)),
        });
    }
    if one("Version") != "2016-11-15"
        || !matches!(
            action,
            "CreateVpc"
                | "DescribeInstances"
                | "CreateNetworkAcl"
                | "DescribeNetworkAcls"
                | "DeleteNetworkAcl"
                | "CreateNetworkAclEntry"
                | "ReplaceNetworkAclEntry"
                | "DeleteNetworkAclEntry"
                | "ReplaceNetworkAclAssociation"
                | "CreateSecurityGroup"
                | "DeleteSecurityGroup"
                | "DescribeSecurityGroups"
                | "AssociateRouteTable"
                | "DisassociateRouteTable"
                | "ReplaceRouteTableAssociation"
                | "CreateRouteTable"
                | "DeleteRouteTable"
                | "CreateRoute"
                | "ReplaceRoute"
                | "DeleteRoute"
                | "CreateInternetGateway"
                | "DescribeInternetGateways"
                | "DeleteInternetGateway"
                | "AttachInternetGateway"
                | "DetachInternetGateway"
                | "DescribeSubnets"
                | "ModifySubnetAttribute"
                | "CreateSubnet"
                | "DeleteSubnet"
                | "DescribeRouteTables"
                | "CreateTags"
                | "DeleteTags"
                | "DeleteVpc"
                | "DescribeVpcAttribute"
                | "ModifyVpcAttribute"
                | "DescribeVpcs"
        )
    {
        return Err(unsupported(
            "Only DescribeInstances, DescribeVpcs, DescribeSubnets, DescribeSecurityGroups, DescribeRouteTables, CreateVpc, DeleteVpc, DescribeVpcAttribute, ModifyVpcAttribute, CreateTags, DeleteTags, CreateSubnet, DeleteSubnet, ModifySubnetAttribute, CreateSecurityGroup, DeleteSecurityGroup, CreateNetworkAcl, DescribeNetworkAcls, DeleteNetworkAcl, CreateNetworkAclEntry, ReplaceNetworkAclEntry, DeleteNetworkAclEntry, ReplaceNetworkAclAssociation, CreateRouteTable, DeleteRouteTable, AssociateRouteTable, DisassociateRouteTable, ReplaceRouteTableAssociation, CreateInternetGateway, DescribeInternetGateways, DeleteInternetGateway, AttachInternetGateway, DetachInternetGateway, CreateRoute, ReplaceRoute, DeleteRoute, CopySnapshot, CreateSnapshot, CreateVolume, DeleteSnapshot, DeleteVolume, DescribeSnapshots, DescribeVolumes, ModifyVolume version 2016-11-15 and the operations of services.catalog ec2 are supported.",
        ));
    }
    if matches!(action, "CreateTags" | "DeleteTags") {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Tags(super::tags::parse(action, &fields, raw)?),
        });
    }
    if action == "DescribeRouteTables" {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Routes(super::routes::parse(&fields)?),
        });
    }
    if matches!(
        action,
        "CreateSubnet" | "DeleteSubnet" | "ModifySubnetAttribute"
    ) {
        let q = super::subnet::parse(action, &fields)?;
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: q.dry_run,
            op: Operation::Subnet(q),
        });
    }
    if action == "DescribeSubnets" {
        let q = selection::parse_subnet(&fields)?;
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: q.dry_run,
            op: Operation::Subnets(q),
        });
    }
    if matches!(
        action,
        "CreateInternetGateway"
            | "DescribeInternetGateways"
            | "DeleteInternetGateway"
            | "AttachInternetGateway"
            | "DetachInternetGateway"
    ) {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Gateway(super::gateway::parse(action, &fields, raw)?),
        });
    }
    if matches!(
        action,
        "CreateRouteTable" | "DeleteRouteTable" | "CreateRoute" | "ReplaceRoute" | "DeleteRoute"
    ) {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Table(super::routes::mutation::parse(action, &fields, raw)?),
        });
    }
    if matches!(
        action,
        "AssociateRouteTable" | "DisassociateRouteTable" | "ReplaceRouteTableAssociation"
    ) {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Association(super::routes::association::parse(action, &fields)?),
        });
    }
    if matches!(
        action,
        "CreateSecurityGroup" | "DeleteSecurityGroup" | "DescribeSecurityGroups"
    ) {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Security(super::security::parse(action, &fields, raw)?),
        });
    }
    if matches!(
        action,
        "CreateNetworkAcl"
            | "DescribeNetworkAcls"
            | "DeleteNetworkAcl"
            | "CreateNetworkAclEntry"
            | "ReplaceNetworkAclEntry"
            | "DeleteNetworkAclEntry"
            | "ReplaceNetworkAclAssociation"
    ) {
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Acl(Box::new(super::acl::parse(action, &fields, raw)?)),
        });
    }
    if action == "DescribeInstances" {
        for (key, values) in &fields {
            if values.len() != 1 {
                return Err(bad(&format!("Parameter {key} must be sent once.")));
            }
            if !matches!(key.as_str(), "Action" | "Version") {
                return Err(unsupported(&format!(
                    "Parameter {key} is not supported by local {action}; IPAM and IPv6 blocks of your own are not implemented."
                )));
            }
        }
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: false,
            op: Operation::Instances,
        });
    }
    if action == "DescribeVpcs" {
        let q = selection::parse(&fields)?;
        return Ok(Query {
            action: action.into(),
            id: String::new(),
            dry: q.dry_run,
            op: Operation::Describe(q),
        });
    }
    let mut dry = false;
    let mut id = String::new();
    let mut attribute = None;
    let mut ipv6 = false;
    let mut cidr = "";
    let mut specs = BTreeMap::new();
    type Members<'a> = BTreeMap<usize, [Option<&'a [u8]>; 2]>;
    let mut tags: BTreeMap<usize, Members<'_>> = BTreeMap::new();
    let create = action == "CreateVpc";
    let dns = action.ends_with("Attribute");
    for (key, values) in &fields {
        let [v] = &values[..] else {
            return Err(bad(&format!("Parameter {key} must be sent once.")));
        };
        let v = v.as_str();
        match key.as_str() {
            "Action" | "Version" => {}
            "VpcId" if !create => id = v.into(),
            "DryRun" if action != "ModifyVpcAttribute" => {
                dry = boolean(v, "DryRun must be true or false.")?
            }
            "Attribute" if action == "DescribeVpcAttribute" => {
                if !matches!(v, "enableDnsSupport" | "enableDnsHostnames") {
                    return Err(unsupported(
                        "Only enableDnsSupport and enableDnsHostnames are supported locally.",
                    ));
                }
                attribute = Some((v.to_string(), None));
            }
            "EnableDnsSupport.Value" | "EnableDnsHostnames.Value"
                if action == "ModifyVpcAttribute" =>
            {
                if attribute.is_some() {
                    return Err(Failure::invalid(
                        "InvalidParameterCombination",
                        "Change only one DNS attribute per request.",
                    ));
                }
                let name = if key == "EnableDnsSupport.Value" {
                    "enableDnsSupport"
                } else {
                    "enableDnsHostnames"
                };
                attribute = Some((
                    name.into(),
                    Some(boolean(
                        v,
                        "The DNS attribute value must be true or false.",
                    )?),
                ));
            }
            _ if dns => {
                return Err(unsupported(&format!(
                    "That parameter is not supported for local {action}."
                )));
            }
            "CidrBlock" if create => cidr = v,
            "InstanceTenancy" if create => {
                if v != "default" {
                    return Err(unsupported(
                        "Only default instance tenancy is supported locally.",
                    ));
                }
            }
            "AmazonProvidedIpv6CidrBlock" if create => {
                ipv6 = boolean(v, "AmazonProvidedIpv6CidrBlock must be true or false.")?
            }
            _ => {
                let error = || {
                    unsupported(&format!(
                        "Parameter {key} is not supported by local {action}; IPAM and IPv6 blocks of your own are not implemented."
                    ))
                };
                if !create {
                    return Err(error());
                }
                let idx = |s: &str| {
                    s.parse::<usize>()
                        .ok()
                        .filter(|n| *n > 0 && *n <= 999 && n.to_string() == s)
                        .ok_or_else(error)
                };
                match key.split('.').collect::<Vec<_>>().as_slice() {
                    ["TagSpecification", n, "ResourceType"] => {
                        specs.insert(idx(n)?, v);
                    }
                    ["TagSpecification", n, "Tag", i, k @ ("Key" | "Value")] => {
                        tags.entry(idx(n)?).or_default().entry(idx(i)?).or_default()
                            [usize::from(*k == "Value")] =
                            Some(tag_bytes.get(key).map_or(&[][..], Vec::as_slice));
                    }
                    _ => return Err(error()),
                }
            }
        }
    }
    let op = if create {
        let cidr = network(cidr)?;
        if tags.keys().any(|k| !specs.contains_key(k)) {
            return Err(bad("Each tag specification requires ResourceType vpc."));
        }
        if specs.len() > 1 {
            return Err(unsupported(
                "Only one tag specification is supported locally.",
            ));
        }
        if !specs.is_empty() && specs.get(&1) != Some(&"vpc") {
            return Err(bad(
                "CreateVpc tag specifications must use TagSpecification.1 with ResourceType vpc.",
            ));
        }
        // Query fields are bytes. JSON storage must round-trip without
        // silently turning malformed bytes into a valid replacement character.
        let mut invalid_utf8 = false;
        let mut seen = std::collections::BTreeSet::new();
        let mut out = BTreeMap::new();
        for (offset, (i, [key, value])) in
            tags.remove(&1).unwrap_or_default().into_iter().enumerate()
        {
            let key = key.filter(|_| i == offset + 1).ok_or_else(|| {
                bad("Tags must be numbered from 1 without gaps and each tag requires a Key.")
            })?;
            let value = value.unwrap_or_default();
            if offset >= 50
                || key.is_empty()
                || key.len() > 128
                || value.len() > 256
                || key.to_ascii_lowercase().starts_with(b"aws:")
                || !seen.insert(key)
            {
                return Err(bad(
                    "Tags allow up to 50 unique keys of 1-128 characters, values up to 256 characters, and no aws: prefix.",
                ));
            }
            match (std::str::from_utf8(key), std::str::from_utf8(value)) {
                (Ok(k), Ok(v)) => {
                    out.insert(k.to_owned(), v.to_owned());
                }
                _ => invalid_utf8 = true,
            }
        }
        Operation::Create {
            cidr,
            tags: out,
            invalid_utf8,
            ipv6,
        }
    } else {
        if dns && (id.is_empty() || attribute.is_none()) {
            return Err(Failure::invalid(
                "MissingParameter",
                "A VPC ID and one DNS attribute are required.",
            ));
        }
        if id.is_empty() {
            return Err(Failure::invalid(
                "MissingParameter",
                "The request must contain the parameter vpcId.",
            ));
        }
        if !id.strip_prefix("vpc-").is_some_and(|s| {
            (8..=17).contains(&s.len())
                && s.bytes()
                    .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
        }) {
            let msg = if dns {
                "Malformed VPC ID.".into()
            } else {
                format!("Invalid id: \"{id}\" (expecting \"vpc-...\").")
            };
            return Err(Failure::invalid("InvalidVpcID.Malformed", &msg));
        }
        attribute.map_or(Operation::Delete, |(name, v)| Operation::Attribute(name, v))
    };
    Ok(Query {
        action: action.into(),
        id,
        dry,
        op,
    })
}
fn network(cidr: &str) -> Result<String> {
    use std::net::Ipv4Addr;
    if cidr.is_empty() {
        return Err(Failure::invalid(
            "MissingParameter",
            "The request must contain the parameter cidrBlock.",
        ));
    }
    let invalid = || {
        bad(&format!(
            "Value ({cidr}) for parameter cidrBlock is invalid. This is not a valid IPv4 CIDR block."
        ))
    };
    let (ip, prefix) = cidr.split_once('/').ok_or_else(invalid)?;
    let ip = ip.parse::<Ipv4Addr>().map_err(|_| invalid())?;
    let n = prefix
        .parse::<u32>()
        .ok()
        .filter(|n| *n <= 32 && n.to_string() == prefix)
        .ok_or_else(invalid)?;
    if !(16..=28).contains(&n) {
        return Err(Failure::invalid(
            "InvalidVpc.Range",
            &format!("The CIDR '{cidr}' is invalid. Use a netmask from /16 to /28."),
        ));
    }
    Ok(format!(
        "{}/{n}",
        Ipv4Addr::from(u32::from(ip) & (u32::MAX << (32 - n)))
    ))
}

#[cfg(test)]
#[test]
fn query_count_includes_empty_sections() {
    let mut body = b"Action=CreateVpc&Version=2016-11-15&CidrBlock=10.1.2.3/16".to_vec();
    body.extend(std::iter::repeat_n(b'&', 9997));
    let Operation::Create { cidr, .. } = parse(&body).unwrap().op else {
        panic!("expected create")
    };
    assert_eq!(cidr, "10.1.0.0/16");
    body.push(b'&');
    assert!(matches!(parse(&body),Err(f) if f.message=="Malformed Query."));
}
