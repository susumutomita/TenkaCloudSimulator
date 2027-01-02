use super::*;
fn index(s: &str, len: usize) -> Option<usize> {
    if s.len() > len || s.starts_with('0') || !s.bytes().all(|c| c.is_ascii_digit()) {
        return None;
    }
    s.parse().ok()
}
fn indexed(
    items: BTreeMap<usize, &str>,
    prefix: &str,
    name: &str,
    code: &str,
) -> Result<BTreeSet<String>> {
    if items.len() > 50 {
        return Err(bad(&format!("{name} allows at most 50 values.")));
    }
    let mut out = BTreeSet::new();
    for (i, (n, v)) in items.into_iter().enumerate() {
        if n != i + 1 || !out.insert(v.into()) {
            return Err(bad(&format!(
                "{name} must be numbered from 1 without gaps or duplicate values."
            )));
        }
        if !valid(v, prefix) {
            return Err(Failure::invalid(
                code,
                &format!("{name} contains a malformed ID."),
            ));
        }
    }
    Ok(out)
}
fn member(key: &str) -> Option<(usize, usize)> {
    let (n, k) = key
        .strip_prefix("TagSpecification.1.Tag.")?
        .split_once('.')?;
    Some((
        index(n, 3)?,
        match k {
            "Key" => 0,
            "Value" => 1,
            _ => return None,
        },
    ))
}
pub(in crate::ec2) fn parse(action: &str, fields: &Fields, raw: &[u8]) -> Result<Query> {
    let mut q = Query {
        action: action.into(),
        ..Default::default()
    };
    let mut ids = BTreeMap::new();
    let mut filters = BTreeMap::new();
    let mut name = "";
    let mut members: BTreeMap<usize, [Option<&str>; 2]> = BTreeMap::new();
    let mut spec = false;
    let bytes = crate::ec2::input::values_with_prefix(raw, "TagSpecification.");
    for (k, vs) in fields {
        let [v] = vs.as_slice() else {
            if action == LINK {
                return Err(bad(
                    "Each network ACL association parameter must be sent once.",
                ));
            }
            return Err(bad(&format!("Parameter {k} must be sent once.")));
        };
        let value = v.as_str();
        match k.as_str() {
            "Action" | "Version" => continue,
            "DryRun" if v == "false" => continue,
            "DryRun" => {
                return Err(unsupported(if action == LINK {
                    "Only DryRun=false is supported for local network ACL association changes."
                } else {
                    "Only DryRun=false is supported by local network ACLs."
                }));
            }
            _ => {}
        }
        match (action, k.as_str()) {
            (LINK, "AssociationId") => q.association.clone_from(v),
            (LINK | DELETE | ADD | CHANGE | REMOVE, "NetworkAclId") => q.id.clone_from(v),
            (LINK, _) => {
                return Err(unsupported(
                    "Unsupported network ACL association parameter.",
                ));
            }
            (CREATE, "VpcId") => q.vpc.clone_from(v),
            (CREATE, "ClientToken") => {
                if !(1..=64).contains(&v.len()) || !v.bytes().all(|b| (b' '..=b'~').contains(&b)) {
                    return Err(bad("ClientToken must be 1–64 printable ASCII characters."));
                }
                q.token.clone_from(v);
            }
            (CREATE, "TagSpecification.1.ResourceType") => {
                if v != "network-acl" {
                    return Err(bad("TagSpecification.1.ResourceType must be network-acl."));
                }
                spec = true;
            }
            (LIST, "Filter.1.Name") => {
                if !matches!(value, "vpc-id" | "association.subnet-id") {
                    return Err(unsupported(
                        "Only the vpc-id and association.subnet-id network ACL filters are supported.",
                    ));
                }
                name = value;
            }
            (ADD | CHANGE | REMOVE, "RuleNumber" | "Egress") => {}
            (
                ADD | CHANGE,
                "Protocol" | "RuleAction" | "CidrBlock" | "Ipv6CidrBlock" | "Icmp.Type"
                | "Icmp.Code" | "PortRange.From" | "PortRange.To",
            ) => {}
            _ => {
                if action == CREATE
                    && let Some((n, i)) = member(k)
                {
                    if !tags::xml(v)
                        || bytes
                            .get(k)
                            .is_some_and(|b| std::str::from_utf8(b).is_err())
                    {
                        return Err(bad("Tags must be valid XML text."));
                    }
                    members.entry(n).or_default()[i] = Some(value);
                    continue;
                }
                if action == LIST {
                    if let Some(i) = k.strip_prefix("NetworkAclId.").and_then(|s| index(s, 2)) {
                        ids.insert(i, value);
                        continue;
                    }
                    if let Some(i) = k.strip_prefix("Filter.1.Value.").and_then(|s| index(s, 2)) {
                        filters.insert(i, value);
                        continue;
                    }
                }
                return Err(unsupported(&format!(
                    "Parameter {k} is not supported by local {action}."
                )));
            }
        }
    }
    match action {
        CREATE => {
            if q.vpc.is_empty() {
                return Err(missing("VpcId is required."));
            }
            if !valid(&q.vpc, "vpc-") {
                return Err(Failure::invalid(
                    "InvalidVpcID.Malformed",
                    "VpcId must be a local vpc- ID.",
                ));
            }
            if !spec && !members.is_empty() {
                return Err(bad(
                    "Tags require TagSpecification.1.ResourceType=network-acl.",
                ));
            }
            let count = members.len();
            for (i, (n, [key, value])) in members.into_iter().enumerate() {
                let k = key.filter(|_| i + 1 == n).ok_or_else(|| {
                    bad("Tags must be numbered from 1 without gaps and each requires a Key.")
                })?;
                q.tags.insert(k.into(), value.unwrap_or_default().into());
            }
            if count > 50 || q.tags.len() != count || q.tags.iter().any(|(k, v)| !tags::pair(k, v))
            {
                return Err(bad(
                    "Expected at most 50 unique non-reserved tags within local size limits.",
                ));
            }
        }
        LIST => {
            q.ids = indexed(ids, "acl-", "NetworkAclId", "InvalidNetworkAclId.Malformed")?;
            if name.is_empty() != filters.is_empty() {
                return Err(bad(
                    "A network ACL filter requires a name and at least one value.",
                ));
            }
            if name == "association.subnet-id" {
                let s = filters.get(&1).copied().unwrap_or_default();
                if filters.len() != 1 || !valid(s, "subnet-") {
                    return Err(bad(
                        "The association.subnet-id filter requires one native subnet ID.",
                    ));
                }
                q.subnet = s.into();
            } else {
                q.vpcs = indexed(filters, "vpc-", "vpc-id", "InvalidVpcID.Malformed")?;
            }
        }
        LINK | DELETE | ADD | CHANGE | REMOVE => {
            if action == LINK {
                if q.association.is_empty() || q.id.is_empty() {
                    return Err(missing("AssociationId and NetworkAclId are required."));
                }
                if !valid(&q.association, "aclassoc-") {
                    return Err(bad("AssociationId must be an aclassoc- ID."));
                }
            }
            if q.id.is_empty() {
                return Err(missing("NetworkAclId is required."));
            }
            if !valid(&q.id, "acl-") {
                return Err(Failure::invalid(
                    "InvalidNetworkAclId.Malformed",
                    "NetworkAclId must be an acl- ID.",
                ));
            }
            if action != LINK && action != DELETE {
                q.entry = entry::parse(action, fields)?;
            }
        }
        _ => {
            return Err(unsupported(
                "Only detached network ACL and entry configuration is supported.",
            ));
        }
    }
    Ok(q)
}
