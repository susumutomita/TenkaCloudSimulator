//! MSK stores broker settings and a single immutable configuration revision.
//! No brokers or network interfaces are provisioned.
use super::{Failure, Fault, Fields, Row, Validator, Value, text};
use crate::raw::Raw;
use regex::Regex;
use std::{collections::BTreeSet, sync::LazyLock};

static CONFIG: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(
        r"\Aarn:aws:kafka:[a-z0-9-]+:[0-9]{12}:configuration/[0-9A-Za-z][0-9A-Za-z-]*/[0-9A-Za-z-]+\z"
    ).unwrap()
});

fn invalid(message: &str) -> Failure {
    Failure {
        fault: Fault::invalid(message),
        code: Some("BadRequestException".into()),
        fields: Fields::new(),
    }
}

fn string<'a>(fields: &'a Fields, key: &str) -> &'a str {
    match fields.get(key) {
        Some(Raw::String(v)) => v,
        _ => "",
    }
}

pub(crate) fn validator(spec: &Value) -> Option<Validator> {
    let name = text(spec, "Name");
    if text(spec, "Check") != format!("kafka.{name}.check") {
        return None;
    }
    match (name, text(spec, "Kind"), text(spec, "Resource")) {
        ("CreateCluster", "create", "cluster") => Some(cluster),
        ("DescribeCluster", "read", "cluster") => Some(cluster_arn),
        ("DeleteCluster", "delete", "cluster") => Some(delete_cluster),
        ("CreateConfiguration", "create", "configuration") => Some(configuration_name),
        ("DescribeConfiguration" | "DescribeConfigurationRevision", "read", "configuration")
        | ("DeleteConfiguration", "delete", "configuration") => Some(configuration_arn),
        ("TagResource", "tag", "")
        | ("UntagResource", "untag", "")
        | ("ListTagsForResource", "list-tags", "") => Some(tag_target),
        _ => None,
    }
}

pub(crate) fn resource_hook(res: &Value, key: &str) -> bool {
    matches!(
        (text(res, "Kind"), key, text(res, key)),
        (
            "configuration",
            "InitDocument",
            "kafka.Resources.configuration.initDocument"
        ) | ("cluster", "CheckRef", "kafka.Resources.cluster.checkRef")
    )
}

fn configuration_name(input: &Fields) -> Result<(), Failure> {
    let name = string(input, "Name");
    if !name
        .as_bytes()
        .first()
        .is_some_and(u8::is_ascii_alphanumeric)
        || !name.bytes().all(|c| c.is_ascii_alphanumeric() || c == b'-')
    {
        return Err(invalid(
            "Use a configuration name beginning with a letter or digit and containing only letters, digits or hyphens.",
        ));
    }
    Ok(())
}

fn configuration_arn(input: &Fields) -> Result<(), Failure> {
    if !CONFIG.is_match(string(input, "Arn")) {
        return Err(invalid("Supply an MSK configuration ARN."));
    }
    Ok(())
}

fn tag_target(input: &Fields) -> Result<(), Failure> {
    if CONFIG.is_match(string(input, "ResourceArn")) {
        return Err(invalid(
            "MSK configurations do not support this tag operation.",
        ));
    }
    Ok(())
}

fn cluster_arn(input: &Fields) -> Result<(), Failure> {
    static ARN: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(r"\Aarn:aws:kafka:[a-z0-9-]+:[0-9]{12}:cluster/(?s:.+)/[0-9A-Za-z-]+\z").unwrap()
    });
    if !ARN.is_match(string(input, "ClusterArn")) {
        return Err(invalid("Supply an MSK cluster ARN."));
    }
    Ok(())
}

fn delete_cluster(input: &Fields) -> Result<(), Failure> {
    cluster_arn(input)?;
    if input.contains_key("CurrentVersion") && string(input, "CurrentVersion") != "K1" {
        return Err(invalid(
            "CurrentVersion does not match the cluster's current version.",
        ));
    }
    Ok(())
}

fn cluster(input: &Fields) -> Result<(), Failure> {
    let subnets = match input.get("BrokerNodeGroupInfo") {
        Some(Raw::Object(g)) => g.get("ClientSubnets"),
        _ => None,
    };
    let Some(Raw::Array(ids)) =
        subnets.filter(|v| matches!(v, Raw::Array(a) if (2..=3).contains(&a.len())))
    else {
        return Err(invalid("Specify two or three client subnets."));
    };
    let mut seen = BTreeSet::new();
    for id in ids {
        if !matches!(id, Raw::String(v) if !v.trim().is_empty() && seen.insert(v)) {
            return Err(invalid(
                "Client subnet identifiers must be nonempty and distinct.",
            ));
        }
    }
    if string(input, "ClusterName").contains('/') {
        return Err(invalid(
            "A local cluster name must fit in one cluster ARN path segment.",
        ));
    }
    if !matches!(input.get("NumberOfBrokerNodes"), Some(Raw::Number(n))
        if n.parse::<usize>().is_ok_and(|n| n.is_multiple_of(ids.len())))
    {
        return Err(invalid(
            "NumberOfBrokerNodes must be a multiple of the number of client subnets.",
        ));
    }
    if let Some(Raw::Object(info)) = input.get("ConfigurationInfo") {
        configuration_arn(info)?;
        if !matches!(info.get("Revision"), Some(Raw::Number(n)) if n == "1") {
            return Err(invalid("Only configuration revision 1 is available."));
        }
    }
    Ok(())
}

pub(crate) fn project(input: &mut Fields) -> Result<(), Failure> {
    let mut software = Fields::new();
    let version = input
        .remove("KafkaVersion")
        .ok_or_else(crate::authorize::internal)?;
    software.insert("KafkaVersion".into(), version);
    if let Some(Raw::Object(mut info)) = input.remove("ConfigurationInfo") {
        for (src, dst) in [
            ("Arn", "ConfigurationArn"),
            ("Revision", "ConfigurationRevision"),
        ] {
            software.insert(
                dst.into(),
                info.remove(src).ok_or_else(crate::authorize::internal)?,
            );
        }
    }
    input.insert("CurrentBrokerSoftwareInfo".into(), Raw::Object(software));
    let mut fields = input;
    for key in ["EncryptionInfo", "EncryptionInTransit"] {
        let Raw::Object(child) = fields
            .entry(key.into())
            .or_insert_with(|| Raw::Object(Fields::new()))
        else {
            return Err(crate::authorize::internal());
        };
        fields = child;
    }
    fields
        .entry("ClientBroker".into())
        .or_insert_with(|| Raw::String("TLS".into()));
    fields.entry("InCluster".into()).or_insert(Raw::Bool(true));
    Ok(())
}

pub(crate) fn initialize(doc: &mut Fields) {
    let latest = ["Revision", "CreationTime", "Description"]
        .into_iter()
        .filter_map(|k| doc.get(k).map(|v| (k.into(), v.clone())))
        .collect();
    doc.insert("LatestRevision".into(), Raw::Object(latest));
}

pub(super) fn check_configuration(
    account: &str,
    cluster: &Row,
    config: &Row,
) -> Result<(), Failure> {
    if config.region != cluster.region
        || !config.arn.starts_with(&format!(
            "arn:aws:kafka:{}:{account}:configuration/",
            cluster.region
        ))
    {
        return Err(invalid(
            "Supply a configuration from this account and Region.",
        ));
    }
    if !matches!(config.document.get("Revision"), Some(Raw::Number(n)) if n == "1") {
        return Err(invalid(
            "The selected configuration revision is unavailable.",
        ));
    }
    let Some(Raw::Object(info)) = cluster.document.get("CurrentBrokerSoftwareInfo") else {
        return Err(crate::authorize::internal());
    };
    if let Some(versions) = config.document.get("KafkaVersions")
        && !matches!(versions, Raw::Array(v) if info.get("KafkaVersion").is_some_and(|k| v.contains(k)))
    {
        return Err(invalid(
            "The configuration does not support the requested Kafka version.",
        ));
    }
    Ok(())
}

#[cfg(all(test, any(feature = "all-services", feature = "service-kafka")))]
#[test]
fn only_the_twelve_modeled_msk_operations_are_available() {
    let service = crate::load("kafka").unwrap();
    assert_eq!(service.model().operations.len(), 12);
    for name in service.model().routes.keys() {
        assert_eq!(
            super::supported(&service, name),
            service.model().operations.contains_key(name),
            "{name}"
        );
    }
}
