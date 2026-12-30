use super::*;
use regex::Regex;
use std::{collections::BTreeSet, sync::LazyLock};

const ENGINES: &[&str] = &[
    "db2-ae",
    "db2-se",
    "mariadb",
    "mysql",
    "oracle-ee",
    "oracle-ee-cdb",
    "oracle-se2",
    "oracle-se2-cdb",
    "postgres",
    "sqlserver-ee",
    "sqlserver-se",
    "sqlserver-ex",
    "sqlserver-web",
];

pub(in crate::rds) fn name(s: &str, max: usize, extra: &str) -> bool {
    s.len() <= max
        && s.as_bytes().first().is_some_and(u8::is_ascii_alphabetic)
        && s.chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '-' || extra.contains(c))
}
pub(super) fn identifier(s: &str, max: usize) -> bool {
    name(s, max, "") && !s.ends_with('-') && !s.contains("--")
}
pub(super) fn create(op: &str, input: &mut Fields) -> Check {
    let key = match op {
        "CreateOptionGroup" => "OptionGroupName",
        "CreateDBParameterGroup" => "DBParameterGroupName",
        _ => "DBClusterParameterGroupName",
    };
    if key != "DBClusterParameterGroupName"
        && !identifier(text(input, key).unwrap_or_default(), 255)
    {
        return Err(invalid(
            "Group names are 1 to 255 letters, digits or hyphens, start with a letter and contain no trailing or consecutive hyphens.",
        ));
    }
    if key == "OptionGroupName" {
        if !ENGINES.contains(&text(input, "EngineName").unwrap_or_default()) {
            return Err(invalid(format!(
                "EngineName must be one of {}.",
                ENGINES.join(", ")
            )));
        }
    } else {
        lower(input, key);
    }
    tags(input)
}

fn failure(code: &str, msg: &str) -> Failure {
    Failure {
        code: Some(code.into()),
        ..invalid(msg)
    }
}

pub(in crate::rds) fn network_id(value: &Raw, prefix: &str) -> bool {
    let Raw::String(id) = value else { return false };
    id.strip_prefix(prefix).is_some_and(|suffix| {
        matches!(suffix.len(), 8 | 17)
            && suffix.bytes().all(|b| matches!(b,b'0'..=b'9'|b'a'..=b'f'))
    })
}

pub(super) fn subnets(input: &mut Fields, create: bool) -> Check {
    let group = text(input, "DBSubnetGroupName").unwrap_or_default();
    if group.eq_ignore_ascii_case("default") {
        return Err(invalid(
            "The default DB subnet group cannot be created or modified.",
        ));
    }
    if create && !name(group, 255, "._ ") {
        return Err(invalid(
            "DB subnet group names are at most 255 letters, digits, periods, underscores, spaces or hyphens and start with a letter.",
        ));
    }
    lower(input, "DBSubnetGroupName");
    let mut seen = BTreeSet::new();
    let mut values = Vec::new();
    for id in array(input, "SubnetIds") {
        if !network_id(id, "subnet-") {
            return Err(failure(
                "InvalidSubnet",
                "Subnet IDs look like subnet-0123456789abcdef0.",
            ));
        }
        if let Raw::String(s) = id
            && !seen.insert(s)
        {
            return Err(invalid(format!("Subnet {s} is listed twice.")));
        }
        values.push(Raw::Object(Fields::from([(
            "SubnetIdentifier".into(),
            id.clone(),
        )])));
    }
    if values.len() < 2 {
        return Err(failure(
            "DBSubnetGroupDoesNotCoverEnoughAZs",
            "A DB subnet group needs subnets in at least two Availability Zones; the simulator requires two distinct subnet IDs and does not resolve their zones.",
        ));
    }
    if values.len() > 20 {
        return Err(failure(
            "DBSubnetQuotaExceededFault",
            "A DB subnet group holds at most 20 subnets.",
        ));
    }
    input.remove("SubnetIds");
    input.insert("Subnets".into(), Raw::Array(values));
    if create {
        tags(input)?;
    }
    Ok(())
}

fn valid_tag(s: &str, min: usize, max: usize) -> bool {
    static PATTERN: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[\p{L}\p{Z}\p{N}_.:/=+\-@]*$").unwrap());
    (min..=max).contains(&s.chars().count())
        && PATTERN.is_match(s)
        && !s.get(..4).is_some_and(|prefix| {
            prefix.eq_ignore_ascii_case("aws:") || prefix.eq_ignore_ascii_case("rds:")
        })
}

pub fn tags(input: &Fields) -> Check {
    for tag in array(input, "Tags") {
        if !matches!(tag,Raw::Object(pair) if valid_tag(text(pair,"Key").unwrap_or_default(),1,128)&&valid_tag(text(pair,"Value").unwrap_or_default(),0,256))
        {
            return Err(invalid(
                "Tag keys are 1 to 128 and values at most 256 letters, digits, spaces or _.:/=+-@, and neither may start with aws: or rds:.",
            ));
        }
    }
    Ok(())
}
