use super::{BTreeMap, Failure, Query, Result, Tags};
use crate::ec2::input::values_with_prefix;
use crate::ec2::tags::{pair as valid_tag, xml as xml_text};
fn invalid(msg: &str) -> Failure {
    Failure::invalid("InvalidParameterValue", msg)
}
pub(super) fn valid_text(s: &str) -> bool {
    (1..=255).contains(&s.len())
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || b" ._-:/()#,@[]+=&;{}!$*".contains(&b))
}
pub(super) fn check_name(name: &str) -> Result<()> {
    if name.eq_ignore_ascii_case("default") {
        return Err(Failure::invalid(
            "InvalidGroup.Reserved",
            "The default security group name is reserved.",
        ));
    }
    if !valid_text(name) || name.to_ascii_lowercase().starts_with("sg-") {
        return Err(invalid(
            "GroupName must be a valid nonempty EC2 group name, at most 255 characters and not starting with sg-.",
        ));
    }
    Ok(())
}
pub(super) fn valid_id(s: &str, group: bool) -> bool {
    s.strip_prefix(if group { "sg-" } else { "vpc-" })
        .is_some_and(|id| {
            (if group {
                matches!(id.len(), 8 | 17)
            } else {
                (8..=17).contains(&id.len())
            }) && id
                .bytes()
                .all(|b| b.is_ascii_hexdigit() && !b.is_ascii_uppercase())
        })
}
fn index(s: &str, max: usize) -> Option<usize> {
    (!s.starts_with('0') && s.len() <= max && s.bytes().all(|b| b.is_ascii_digit()))
        .then(|| s.parse().ok())
        .flatten()
}
fn tag_member(k: &str) -> Option<(usize, bool)> {
    let (n, key) = k.strip_prefix("TagSpecification.1.Tag.")?.split_once('.')?;
    Some((
        index(n, 3)?,
        match key {
            "Key" => true,
            "Value" => false,
            _ => return None,
        },
    ))
}
fn indexed(input: BTreeMap<usize, String>, group: bool) -> Result<Vec<String>> {
    let (member, malformed) = if group {
        ("GroupId", "InvalidGroupId.Malformed")
    } else {
        ("vpc-id", "InvalidVpcID.Malformed")
    };
    if input.len() > 50 {
        return Err(invalid(&format!("{member} accepts at most 50 values.")));
    }
    let mut values = Vec::new();
    for (n, v) in input {
        if n != values.len() + 1 || values.contains(&v) {
            return Err(invalid(&format!(
                "{member} indices must be dense without duplicate values."
            )));
        }
        if !valid_id(&v, group) {
            return Err(Failure::invalid(
                malformed,
                &format!("{member} contains a malformed ID."),
            ));
        }
        values.push(v);
    }
    values.sort();
    Ok(values)
}
#[derive(Default)]
struct Create {
    name: String,
    description: String,
    vpc: String,
    spec: bool,
    members: BTreeMap<usize, (Option<String>, String)>,
}
impl Create {
    fn finish(self) -> Result<Query> {
        let Self {
            name,
            description,
            vpc,
            spec,
            members,
        } = self;
        if name.is_empty() || description.is_empty() || vpc.is_empty() {
            return Err(Failure::invalid(
                "MissingParameter",
                "GroupName, GroupDescription and an explicit VpcId are required.",
            ));
        }
        check_name(&name)?;
        if !valid_text(&description) {
            return Err(invalid(
                "GroupDescription must be valid EC2 text of 1–255 characters.",
            ));
        }
        if !valid_id(&vpc, false) {
            return Err(Failure::invalid(
                "InvalidVpcID.Malformed",
                "VpcId must be a local vpc- ID.",
            ));
        }
        if !spec && !members.is_empty() {
            return Err(invalid(
                "Tags require TagSpecification.1.ResourceType=security-group.",
            ));
        }
        let mut tags = Tags::new();
        let mut bad = members.len() > 50;
        for (i, (n, (key, value))) in members.into_iter().enumerate() {
            let key = key.filter(|_| n == i + 1).ok_or_else(|| {
                invalid("Tags must be numbered from 1 without gaps and each requires a Key.")
            })?;
            bad |= !valid_tag(&key, &value) || tags.insert(key, value).is_some();
        }
        if bad {
            return Err(invalid(
                "Expected at most 50 unique non-reserved tags within local size limits.",
            ));
        }
        Ok(Query::Create {
            name,
            description,
            vpc,
            tags,
        })
    }
}
pub(in crate::ec2) fn parse(
    action: &str,
    fields: &BTreeMap<String, Vec<String>>,
    raw: &[u8],
) -> Result<Query> {
    let mut create = Create::default();
    let mut id = String::new();
    let mut filter = false;
    let (mut ids, mut vpcs) = (BTreeMap::new(), BTreeMap::new());
    let bytes = values_with_prefix(raw, "TagSpecification.");
    for (key, values) in fields {
        let [v] = values.as_slice() else {
            return Err(invalid(&format!("Parameter {key} must be sent once.")));
        };
        match (action, key.as_str()) {
            (_, "Action" | "Version") => continue,
            (_, "DryRun") => {
                if v != "false" {
                    return Err(Failure::invalid(
                        "UnsupportedOperation",
                        "Only DryRun=false is supported for local security group operations.",
                    ));
                }
            }
            ("CreateSecurityGroup", "GroupName") => {
                if v.len() > 255 {
                    return Err(invalid("GroupName cannot exceed 255 characters."));
                }
                create.name = v.trim_end_matches(' ').into();
            }
            ("CreateSecurityGroup", "GroupDescription") => create.description.clone_from(v),
            ("CreateSecurityGroup", "VpcId") => create.vpc.clone_from(v),
            ("CreateSecurityGroup", "TagSpecification.1.ResourceType") => {
                if v != "security-group" {
                    return Err(invalid(
                        "TagSpecification.1.ResourceType must be security-group.",
                    ));
                }
                create.spec = true;
            }
            ("DeleteSecurityGroup", "GroupId") => id.clone_from(v),
            ("DescribeSecurityGroups", "Filter.1.Name") => {
                if v != "vpc-id" {
                    return Err(Failure::invalid(
                        "UnsupportedOperation",
                        "Only the vpc-id security group filter is supported.",
                    ));
                }
                filter = true;
            }
            _ => {
                if action == "CreateSecurityGroup"
                    && let Some((n, is_key)) = tag_member(key)
                {
                    if !xml_text(v)
                        || bytes
                            .get(key)
                            .is_some_and(|s| std::str::from_utf8(s).is_err())
                    {
                        return Err(invalid("Tags must be valid XML text."));
                    }
                    let pair = create.members.entry(n).or_default();
                    if is_key {
                        pair.0 = Some(v.clone());
                    } else {
                        pair.1.clone_from(v);
                    }
                    continue;
                }
                if action == "DescribeSecurityGroups" {
                    if let Some(i) = key.strip_prefix("GroupId.").and_then(|s| index(s, 2)) {
                        ids.insert(i, v.clone());
                        continue;
                    }
                    if let Some(i) = key
                        .strip_prefix("Filter.1.Value.")
                        .and_then(|s| index(s, 2))
                    {
                        vpcs.insert(i, v.clone());
                        continue;
                    }
                }
                return Err(Failure::invalid(
                    "UnsupportedOperation",
                    &format!("Parameter {key} is not supported by local {action}."),
                ));
            }
        }
    }
    match action {
        "CreateSecurityGroup" => create.finish(),
        "DeleteSecurityGroup" => {
            if id.is_empty() {
                return Err(Failure::invalid(
                    "MissingParameter",
                    "GroupId is required; deletion by name is unsupported.",
                ));
            }
            if !valid_id(&id, true) {
                return Err(Failure::invalid(
                    "InvalidGroupId.Malformed",
                    "GroupId must be an sg- ID.",
                ));
            }
            Ok(Query::Delete(id))
        }
        "DescribeSecurityGroups" => {
            let ids = indexed(ids, true)?;
            if filter == vpcs.is_empty() {
                return Err(invalid(
                    "The vpc-id filter requires a name and at least one value.",
                ));
            }
            Ok(Query::Describe {
                ids,
                vpcs: indexed(vpcs, false)?,
            })
        }
        _ => Err(Failure::invalid(
            "UnsupportedOperation",
            "Only bounded security group create, describe and delete are supported.",
        )),
    }
}
