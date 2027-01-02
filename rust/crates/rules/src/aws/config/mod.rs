//! Config recording scope and local delivery channel configuration.
pub const ALL: &str = "ALL_SUPPORTED_RESOURCE_TYPES";
pub const INCLUDE: &str = "INCLUSION_BY_RESOURCE_TYPES";
pub const EXCLUDE: &str = "EXCLUSION_BY_RESOURCE_TYPES";

pub const TYPES: [(&str, &str, &str); 8] = [
    ("acm", "certificate", "AWS::ACM::Certificate"),
    ("athena", "workGroup", "AWS::Athena::WorkGroup"),
    ("cloudtrail", "trail", "AWS::CloudTrail::Trail"),
    ("codebuild", "project", "AWS::CodeBuild::Project"),
    ("events", "eventBus", "AWS::Events::EventBus"),
    ("rds", "dbSubnetGroup", "AWS::RDS::DBSubnetGroup"),
    (
        "redshift",
        "clusterParameterGroup",
        "AWS::Redshift::ClusterParameterGroup",
    ),
    (
        "redshift",
        "clusterSubnetGroup",
        "AWS::Redshift::ClusterSubnetGroup",
    ),
];

pub fn strategy(
    requested: &str,
    all: bool,
    global: bool,
    included: &[&str],
    excluded: &[&str],
) -> Option<&'static str> {
    let selected = match requested {
        "" if all => ALL,
        "" => INCLUDE,
        other => other,
    };
    match selected {
        ALL if all && included.is_empty() && excluded.is_empty() => Some(ALL),
        INCLUDE if !all && !global && !included.is_empty() && excluded.is_empty() => Some(INCLUDE),
        EXCLUDE if !all && !global && included.is_empty() && !excluded.is_empty() => Some(EXCLUDE),
        _ => None,
    }
}

pub enum ChannelError {
    NoRecorder,
    Quota,
}

pub fn check_channel(
    has_recorder: bool,
    stored: Option<&str>,
    requested: &str,
) -> Result<(), ChannelError> {
    if !has_recorder {
        return Err(ChannelError::NoRecorder);
    }
    if stored.is_some_and(|name| name != requested) {
        return Err(ChannelError::Quota);
    }
    Ok(())
}
