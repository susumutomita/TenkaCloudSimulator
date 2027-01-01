//! Data and analytics services.
use super::{given, no_secrets, number, yes};
use crate::catalog::{Map, Result, invalid};
use serde_json::Value;

fn unsupported(body: &Map, fields: &[&str]) -> Result<()> {
    match fields.iter().find(|f| body.contains_key(**f)) {
        Some(field) => Err(invalid(format!(
            "Field '{field}' is not supported by the simulator."
        ))),
        None => Ok(()),
    }
}

/// Nested fields that the official schema marks as required. A segment with
/// `?` is optional, and the rest counts only below it; `[]` goes through
/// every item of a list, which may not be empty.
fn required(body: &Map, paths: &[&str]) -> Result<()> {
    for path in paths {
        if !present(body, path) {
            return Err(invalid(format!(
                "Field '{}' is required.",
                path.replace(['?', '[', ']'], "")
            )));
        }
    }
    Ok(())
}

fn present(object: &Map, path: &str) -> bool {
    let (segment, rest) = path.split_once('.').unwrap_or((path, ""));
    let (segment, optional) = match segment.strip_suffix('?') {
        Some(segment) => (segment, true),
        None => (segment, false),
    };
    let (field, list) = match segment.strip_suffix("[]") {
        Some(field) => (field, true),
        None => (segment, false),
    };
    let below = |value: &Value| {
        if rest.is_empty() {
            return !value.is_null() && value != "";
        }
        match value.as_object() {
            Some(object) => present(object, rest),
            None => present(&Map::new(), rest),
        }
    };
    match object.get(field) {
        None => optional,
        Some(Value::Array(items)) if list => {
            if items.is_empty() {
                optional
            } else {
                items.iter().all(below)
            }
        }
        Some(_) if list => optional,
        Some(value) => below(value),
    }
}

/// The vCPUs and the memory of a Kafka cluster.
fn capacity(body: &Map) -> Result<()> {
    const GIB: i64 = 1 << 30;
    let Some(config) = body.get("capacityConfig") else {
        return Ok(());
    };
    let value = |field| config.as_object().and_then(|config| number(config, field));
    let (Some(vcpus), Some(memory)) = (value("vcpuCount"), value("memoryBytes")) else {
        return Err(invalid(
            "Fields 'capacityConfig.vcpuCount' and 'capacityConfig.memoryBytes' are required.",
        ));
    };
    let per_vcpu = vcpus.saturating_mul(GIB);
    if vcpus < 3 || memory < 3 * GIB || memory < per_vcpu || memory > per_vcpu.saturating_mul(8) {
        return Err(invalid(
            "Capacity needs at least 3 vCPUs and 3 GiB with 1 to 8 GiB of memory per vCPU.",
        ));
    }
    Ok(())
}

fn topic(body: &Map) -> Result<()> {
    for field in ["partitionCount", "replicationFactor"] {
        if number(body, field).unwrap_or_default() < 1 {
            return Err(invalid(format!("Field '{field}' must be positive.")));
        }
    }
    Ok(())
}

fn connectivity(body: &Map) -> Result<()> {
    if given(body, &["vpcPeeringConfig", "pscInterfaceConfig"]) != 1 {
        return Err(invalid(
            "Exactly one of 'vpcPeeringConfig' and 'pscInterfaceConfig' is required.",
        ));
    }
    required(
        body,
        &[
            "vpcPeeringConfig?.vpc",
            "vpcPeeringConfig?.subnet",
            "pscInterfaceConfig?.networkAttachment",
        ],
    )
}

fn stream(body: &Map) -> Result<()> {
    if body
        .get("state")
        .is_some_and(|state| state != "NOT_STARTED")
    {
        return Err(invalid(
            "The simulator never starts streams; state must be NOT_STARTED.",
        ));
    }
    Ok(())
}

fn metastore(body: &Map) -> Result<()> {
    if yes(body, "deletionProtection") {
        return Err(invalid(
            "Deletion protection is not enforced by the simulator.",
        ));
    }
    unsupported(body, &["tags"])
}

/// A term or a category belongs to a glossary or to one of its categories.
fn glossary(body: &Map) -> Result<()> {
    let parent: Vec<&str> = super::text(body, "parent").split('/').collect();
    let named = match parent.as_slice() {
        ["projects", p, "locations", l, "glossaries", g] => [p, l, g].iter().all(|s| !s.is_empty()),
        [
            "projects",
            p,
            "locations",
            l,
            "glossaries",
            g,
            "categories",
            c,
        ] => [p, l, g, c].iter().all(|s| !s.is_empty()),
        _ => false,
    };
    if !named {
        return Err(invalid(
            "Field 'parent' must name a glossary or glossary category.",
        ));
    }
    Ok(())
}

const DATASTREAM_SECRETS: [&str; 6] = [
    "password",
    "privateKey",
    "clientKey",
    "clientSecret",
    "securityToken",
    "rawValue",
];

pub(super) fn check(service: &str, method: &str, body: &Map) -> Result<bool> {
    match (service, method) {
        ("managedkafka", "clusters.create") => {
            capacity(body)?;
            required(body, &["gcpConfig.accessConfig.networkConfigs[].subnet"])?;
        }
        ("managedkafka", "clusters.patch") => capacity(body)?,
        ("managedkafka", "clusters.topics.create") => topic(body)?,
        ("managedkafka", "connectClusters.create") => {
            capacity(body)?;
            unsupported(body, &["config"])?;
            required(
                body,
                &["gcpConfig.accessConfig.networkConfigs[].primarySubnet"],
            )?;
        }
        ("managedkafka", "connectClusters.patch") => {
            capacity(body)?;
            unsupported(body, &["config"])?;
        }
        ("datastream", "connectionProfiles.create" | "connectionProfiles.patch") => {
            no_secrets(body, &DATASTREAM_SECRETS)?;
        }
        ("datastream", "privateConnections.create") => connectivity(body)?,
        ("datastream", "streams.create") => {
            stream(body)?;
            required(
                body,
                &[
                    "sourceConfig.sourceConnectionProfile",
                    "destinationConfig.destinationConnectionProfile",
                ],
            )?;
        }
        ("datastream", "streams.patch") => stream(body)?,
        ("metastore", "services.create" | "services.patch") => metastore(body)?,
        ("metastore", "federations.create") | ("datafusion", "instances.create") => {
            unsupported(body, &["tags"])?;
        }
        ("dataform", "repositories.create") => {
            unsupported(body, &["setAuthenticatedUserAdmin", "containingFolder"])?;
        }
        ("dataform", "repositories.releaseConfigs.create") => {
            unsupported(body, &["releaseCompilationResult"])?;
        }
        ("looker", "instances.create" | "instances.patch") => {
            no_secrets(body, &["clientSecret"])?;
        }
        ("composer", "environments.create") => unsupported(body, &["state"])?,
        ("dataplex", "lakes.zones.create") => required(
            body,
            &["resourceSpec.locationType", "discoverySpec?.enabled"],
        )?,
        ("dataplex", "lakes.zones.patch") => required(body, &["discoverySpec?.enabled"])?,
        ("dataplex", "lakes.zones.assets.create") => required(body, &["resourceSpec.type"])?,
        ("dataplex", "entryTypes.create" | "entryTypes.patch") => {
            required(body, &["requiredAspects[]?.type"])?;
        }
        ("dataplex", "aspectTypes.create") => {
            required(body, &["metadataTemplate.name", "metadataTemplate.type"])?;
        }
        ("dataplex", "aspectTypes.patch") => {
            required(body, &["metadataTemplate?.name", "metadataTemplate?.type"])?;
        }
        ("dataplex", "glossaries.categories.create" | "glossaries.terms.create") => {
            glossary(body)?;
        }
        ("dataproc", "autoscalingPolicies.create" | "autoscalingPolicies.update") => required(
            body,
            &[
                "workerConfig.maxInstances",
                "secondaryWorkerConfig?.maxInstances",
                "basicAlgorithm?.yarnConfig?.gracefulDecommissionTimeout",
                "basicAlgorithm?.yarnConfig?.scaleUpFactor",
                "basicAlgorithm?.yarnConfig?.scaleDownFactor",
                "basicAlgorithm?.sparkStandaloneConfig?.gracefulDecommissionTimeout",
                "basicAlgorithm?.sparkStandaloneConfig?.scaleUpFactor",
                "basicAlgorithm?.sparkStandaloneConfig?.scaleDownFactor",
            ],
        )?,
        _ => return Ok(false),
    }
    Ok(true)
}
