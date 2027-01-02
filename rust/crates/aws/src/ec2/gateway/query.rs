use super::{BTreeMap, BTreeSet, Failure, Query, Result, input, page, tags};

fn invalid(msg: &str) -> Failure {
    Failure::invalid("InvalidParameterValue", msg)
}
fn malformed() -> Failure {
    Failure::invalid(
        "InvalidInternetGatewayId.Malformed",
        "InternetGatewayId must be an igw- ID.",
    )
}
pub(super) fn id(value: &str, prefix: &str) -> bool {
    value.strip_prefix(prefix).is_some_and(|s| {
        matches!(s.len(), 8 | 17) && s.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
    })
}
fn number(s: &str, digits: usize) -> Option<usize> {
    if s.len() > digits || s.starts_with('0') || !s.bytes().all(|c| c.is_ascii_digit()) {
        return None;
    }
    s.parse().ok()
}
fn member(s: &str) -> Option<(usize, usize)> {
    let (index, field) = s.strip_prefix("TagSpecification.1.Tag.")?.split_once('.')?;
    Some((
        number(index, 3)?,
        match field {
            "Key" => 0,
            "Value" => 1,
            _ => return None,
        },
    ))
}

pub(in crate::ec2) fn parse(
    action: &str,
    fields: &BTreeMap<String, Vec<String>>,
    raw: &[u8],
) -> Result<Query> {
    let mut spec = false;
    let mut entries: BTreeMap<usize, [Option<&str>; 2]> = BTreeMap::new();
    let mut ids = BTreeMap::new();
    let mut gateway = "";
    let mut vpc = "";
    let mut dry_run = false;
    let attachment = matches!(action, "AttachInternetGateway" | "DetachInternetGateway");
    let mut size = None;
    let mut token = None;
    let bytes = input::values_with_prefix(raw, "TagSpecification.");
    for (key, values) in fields {
        let [value] = values.as_slice() else {
            return Err(invalid(&format!("Parameter {key} must be sent once.")));
        };
        match key.as_str() {
            "Action" | "Version" => continue,
            "DryRun" if value == "false" => continue,
            "DryRun" if attachment => {
                if value != "true" {
                    return Err(invalid("DryRun must be true or false."));
                }
                dry_run = true;
                continue;
            }
            "DryRun" => {
                return Err(Failure::invalid(
                    "UnsupportedOperation",
                    "DryRun=true is supported only by native attachment operations.",
                ));
            }
            _ => {}
        }
        match action {
            "CreateInternetGateway" => {
                if key == "TagSpecification.1.ResourceType" {
                    if value != "internet-gateway" {
                        return Err(invalid(
                            "TagSpecification.1.ResourceType must be internet-gateway.",
                        ));
                    }
                    spec = true;
                    continue;
                }
                if let Some((n, i)) = member(key) {
                    if !tags::xml(value)
                        || bytes
                            .get(key)
                            .is_some_and(|v| std::str::from_utf8(v).is_err())
                    {
                        return Err(invalid("Tags must be valid XML text."));
                    }
                    entries.entry(n).or_default()[i] = Some(value);
                    continue;
                }
            }
            "DescribeInternetGateways" => {
                if key == "MaxResults" {
                    size = Some(
                        number(value, 4)
                            .filter(|n| (5..=1000).contains(n))
                            .ok_or_else(|| {
                                Failure::invalid(
                                    "InvalidMaxResults",
                                    "MaxResults must be an integer from 5 to 1000.",
                                )
                            })?,
                    );
                    continue;
                }
                if key == "NextToken" {
                    if input::values_with_prefix(raw, "NextToken")
                        .get(key)
                        .map_or(value.len(), Vec::len)
                        != 48
                    {
                        return Err(page::invalid());
                    }
                    token = Some(value.clone());
                    continue;
                }
                if let Some(n) = key
                    .strip_prefix("InternetGatewayId.")
                    .and_then(|s| number(s, 2))
                {
                    ids.insert(n, value);
                    continue;
                }
            }
            _ if attachment && key == "VpcId" => {
                vpc = value;
                continue;
            }
            _ if (attachment || action == "DeleteInternetGateway")
                && key == "InternetGatewayId" =>
            {
                gateway = value;
                continue;
            }
            _ => {}
        }
        return Err(Failure::invalid(
            "UnsupportedOperation",
            &format!("Parameter {key} is not supported by local {action}."),
        ));
    }
    match action {
        "CreateInternetGateway" => {
            if entries.len() > 50 || !entries.is_empty() && !spec {
                return Err(invalid(
                    "At most 50 tags with ResourceType=internet-gateway are supported.",
                ));
            }
            if entries
                .iter()
                .enumerate()
                .any(|(i, (n, pair))| i + 1 != *n || pair[0].is_none())
            {
                return Err(invalid(
                    "Tags must be numbered from 1 without gaps and each requires a Key.",
                ));
            }
            let mut tags = BTreeMap::new();
            for [k, v] in entries.into_values() {
                let (k, v) = (k.unwrap_or_default(), v.unwrap_or_default());
                if !tags::pair(k, v) || tags.insert(k.into(), v.into()).is_some() {
                    return Err(invalid(
                        "Expected unique non-reserved tags within local size limits.",
                    ));
                }
            }
            Ok(Query::Create(tags))
        }
        "DescribeInternetGateways" => {
            if !ids.is_empty() && (size.is_some() || token.is_some()) {
                return Err(Failure::invalid(
                    "InvalidParameterCombination",
                    "InternetGatewayId cannot be combined with MaxResults or NextToken.",
                ));
            }
            if ids.len() > 8 {
                return Err(invalid("At most eight internet gateway IDs are supported."));
            }
            let mut found = BTreeSet::new();
            for (i, (n, value)) in ids.into_iter().enumerate() {
                if i + 1 != n || !found.insert(value.clone()) {
                    return Err(invalid(
                        "InternetGatewayId must be numbered from 1 without gaps or duplicate IDs.",
                    ));
                }
                if !id(value, "igw-") {
                    return Err(malformed());
                }
            }
            Ok(Query::Describe {
                ids: found,
                size,
                token,
            })
        }
        "DeleteInternetGateway" | "AttachInternetGateway" | "DetachInternetGateway" => {
            if gateway.is_empty() {
                return Err(Failure::invalid(
                    "MissingParameter",
                    "InternetGatewayId is required.",
                ));
            }
            if !id(gateway, "igw-") {
                return Err(malformed());
            }
            if !attachment {
                return Ok(Query::Delete(gateway.into()));
            }
            if vpc.is_empty() {
                return Err(Failure::invalid("MissingParameter", "VpcId is required."));
            }
            if !id(vpc, "vpc-") {
                return Err(Failure::invalid(
                    "InvalidVpcID.Malformed",
                    "VpcId must be an exact vpc- ID.",
                ));
            }
            Ok(Query::Attachment {
                gateway: gateway.into(),
                vpc: vpc.into(),
                attach: action == "AttachInternetGateway",
                dry_run,
            })
        }
        _ => Err(Failure::invalid(
            "UnsupportedOperation",
            "Unsupported native internet gateway operation.",
        )),
    }
}
