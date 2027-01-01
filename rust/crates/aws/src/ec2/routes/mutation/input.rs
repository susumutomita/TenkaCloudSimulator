use super::{BTreeMap, Create, Failure, Mutation, Result, id, invalid, unsupported};

pub(super) fn xml(s: &str) -> bool {
    s.chars().all(|c| {
        matches!(c, '\t' | '\n' | '\r') || c >= ' ' && !matches!(c, '\u{fffe}' | '\u{ffff}')
    })
}

fn member(k: &str) -> Option<(usize, usize)> {
    let (n, part) = k.strip_prefix("TagSpecification.1.Tag.")?.split_once('.')?;
    if n.len() > 3 || n.starts_with('0') || !n.bytes().all(|c| c.is_ascii_digit()) {
        return None;
    }
    let field = match part {
        "Key" => 0,
        "Value" => 1,
        _ => return None,
    };
    Some((n.parse().ok()?, field))
}

pub(in crate::ec2) fn parse(
    action: &str,
    fields: &BTreeMap<String, Vec<String>>,
    raw: &[u8],
) -> Result<Mutation> {
    let create = match action {
        "CreateRoute" | "ReplaceRoute" | "DeleteRoute" => {
            return super::ipv4::parse(action, fields).map(Mutation::Route);
        }
        "CreateRouteTable" => true,
        "DeleteRouteTable" => false,
        _ => {
            return Err(unsupported(
                "Only detached native route table create and delete are supported here.",
            ));
        }
    };
    let raw_tags = crate::ec2::input::values_with_prefix(raw, "TagSpecification.");
    let mut q = Create::default();
    let mut table = String::new();
    let mut spec = false;
    let mut members: BTreeMap<usize, [Option<&str>; 2]> = BTreeMap::new();
    for (key, values) in fields {
        let [v] = values.as_slice() else {
            return Err(invalid(&format!("Parameter {key} must be sent once.")));
        };
        match key.as_str() {
            "Action" | "Version" => {}
            "DryRun" => {
                if v != "false" {
                    return Err(unsupported(
                        "Only DryRun=false is supported for local route table mutations.",
                    ));
                }
            }
            "RouteTableId" if !create => table.clone_from(v),
            "VpcId" if create => q.vpc.clone_from(v),
            "ClientToken" if create => {
                if !(1..=64).contains(&v.len()) || !v.bytes().all(|c| (b' '..=b'~').contains(&c)) {
                    return Err(invalid(
                        "ClientToken must be 1–64 printable ASCII characters.",
                    ));
                }
                q.token.clone_from(v);
            }
            "TagSpecification.1.ResourceType" if create => {
                if v != "route-table" {
                    return Err(invalid(
                        "TagSpecification.1.ResourceType must be route-table.",
                    ));
                }
                spec = true;
            }
            _ => {
                let Some((n, field)) = member(key).filter(|_| create) else {
                    return Err(unsupported(&format!(
                        "Parameter {key} is not supported by local {action}."
                    )));
                };
                if !xml(v)
                    || raw_tags
                        .get(key)
                        .is_some_and(|bytes| std::str::from_utf8(bytes).is_err())
                {
                    return Err(invalid("Tags must be valid XML text."));
                }
                members.entry(n).or_default()[field] = Some(v);
            }
        }
    }
    if !create {
        if table.is_empty() {
            return Err(Failure::invalid(
                "MissingParameter",
                "RouteTableId is required.",
            ));
        }
        if !id(&table, "rtb-") {
            return Err(Failure::invalid(
                "InvalidRouteTableID.Malformed",
                "RouteTableId must be an rtb- ID.",
            ));
        }
        return Ok(Mutation::Delete(table));
    }
    if q.vpc.is_empty() {
        return Err(Failure::invalid("MissingParameter", "VpcId is required."));
    }
    if !q.vpc.strip_prefix("vpc-").is_some_and(|s| {
        (8..=17).contains(&s.len()) && s.bytes().all(|c| matches!(c,b'0'..=b'9'|b'a'..=b'f'))
    }) {
        return Err(Failure::invalid(
            "InvalidVpcID.Malformed",
            "VpcId must be a local vpc- ID.",
        ));
    }
    if !members.is_empty() && !spec {
        return Err(invalid(
            "Tags require TagSpecification.1.ResourceType=route-table.",
        ));
    }
    let count = members.len();
    for (offset, (n, [key, value])) in members.into_iter().enumerate() {
        let k = key.filter(|_| offset + 1 == n).ok_or_else(|| {
            invalid("Tags must be numbered from 1 without gaps and each requires a Key.")
        })?;
        q.tags.insert(k.into(), value.unwrap_or_default().into());
    }
    if count > 50
        || q.tags.len() != count
        || q.tags.iter().any(|(k, v)| {
            k.is_empty()
                || k.len() > 128
                || v.len() > 256
                || k.to_ascii_lowercase().starts_with("aws:")
        })
    {
        return Err(invalid(
            "Expected at most 50 unique non-reserved tags within local size limits.",
        ));
    }
    Ok(Mutation::Create(q))
}
