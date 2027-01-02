//! Local cluster inventory. No task or service lifecycle is registered here.
use crate::{
    attach::{Attachment, Checked, Hook, Input, fault, refuse, text},
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    raw::{Fault, Raw},
    references::Result,
    store::{Row, read},
    value::{Canonical, Failure},
};

pub(super) const HOOKS: &[Attachment] = &[
    ("ecs.CreateCluster.check", Hook::Check(create)),
    ("ecs.DescribeClusters.check", Hook::Check(describe)),
    ("ecs.DescribeClusters.handle", Hook::Handle(counted)),
    (
        "ecs.PutClusterCapacityProviders.check",
        Hook::Check(providers),
    ),
    (
        "ecs.PutClusterCapacityProviders.handle",
        Hook::Handle(counted),
    ),
    ("ecs.DeleteCluster.checkInUse", Hook::Stored(empty)),
];

fn unavailable(message: &str) -> Failure {
    Fault {
        kind: "unimplemented".into(),
        message: message.into(),
    }
    .into()
}

fn create(input: &mut Fields) -> Checked {
    input
        .entry("clusterName".into())
        .or_insert_with(|| Raw::String("default".into()));
    let name = text(input, "clusterName");
    if !(1..=255).contains(&name.len())
        || !name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
    {
        return Err(refuse(
            "InvalidParameterException",
            "Cluster names contain up to 255 letters, numbers, hyphens and underscores.",
        ));
    }
    if input.contains_key("serviceConnectDefaults") {
        return Err(refuse(
            "NamespaceNotFoundException",
            "The simulator has no AWS Cloud Map namespace for Service Connect.",
        ));
    }
    if input.contains_key("configuration") || input.contains_key("settings") {
        return Err(unavailable(
            "Only cluster inventory and capacity provider metadata are supported.",
        ));
    }
    providers(input)
}

fn providers(input: &mut Fields) -> Checked {
    let names = match input.get("capacityProviders") {
        Some(Raw::Array(items)) => items.as_slice(),
        _ => &[],
    };
    let mut associated = std::collections::BTreeSet::new();
    for item in names {
        match item {
            Raw::String(provider) if matches!(provider.as_str(), "FARGATE" | "FARGATE_SPOT") => {
                associated.insert(provider.as_str());
            }
            _ => {
                return Err(refuse(
                    "InvalidParameterException",
                    "Only the FARGATE and FARGATE_SPOT capacity providers exist in the simulator.",
                ));
            }
        }
    }
    if let Some(Raw::Array(strategy)) = input.get("defaultCapacityProviderStrategy") {
        for item in strategy {
            let provider = match item {
                Raw::Object(entry) => text(entry, "capacityProvider"),
                _ => "",
            };
            if !associated.contains(provider) {
                return Err(refuse(
                    "InvalidParameterException",
                    "The default capacity provider strategy may name only capacity providers associated with the cluster.",
                ));
            }
        }
    }
    Ok(())
}

fn describe(input: &mut Fields) -> Checked {
    if !matches!(input.get("clusters"),Some(Raw::Array(names)) if !names.is_empty()) {
        input.insert(
            "clusters".into(),
            Raw::Array(vec![Raw::String("default".into())]),
        );
    }
    Ok(())
}

fn counted(
    q: &mut Lookup<'_, '_, '_, '_>,
    input: &Input,
    out: &mut Projection<'_, '_>,
) -> Result<Fields> {
    // Named selection reads the canonical list, while validation uses stored fields.
    let mut normalized;
    let input = if q.call.name == "DescribeClusters"
        && !matches!(input.get("clusters"), Some(Canonical::Array(names)) if !names.is_empty())
    {
        normalized = input.clone();
        normalized.insert(
            "clusters".into(),
            Canonical::Array(vec![Canonical::String("default".into())]),
        );
        &normalized
    } else {
        input
    };
    let mut response = crate::table::generic(q, input, out)?;
    let rows = match response.get_mut("clusters") {
        Some(Raw::Array(rows)) => rows.as_mut_slice(),
        _ => match response.get_mut("cluster") {
            Some(row) => std::slice::from_mut(row),
            None => return Ok(response),
        },
    };
    for item in rows {
        let Raw::Object(cluster) = item else { continue };
        let name = text(cluster, "clusterName");
        let counts: [i64; 3] = q.db.query_row(
            "SELECT count(*) FILTER (WHERE kind='service' AND json_extract(document,'$.status')='ACTIVE'),
                    count(*) FILTER (WHERE kind='task' AND json_extract(document,'$._status')='RUNNING'),
                    count(*) FILTER (WHERE kind='task' AND json_extract(document,'$._status')='PENDING')
             FROM aws_catalog_resources WHERE service='ecs' AND region=? AND kind IN ('service','task') AND parent=?",
            [q.call.region.as_str(), name],
            |r| Ok([r.get(0)?, r.get(1)?, r.get(2)?]),
        )?;
        for (key, n) in [
            "activeServicesCount",
            "runningTasksCount",
            "pendingTasksCount",
        ]
        .into_iter()
        .zip(counts)
        {
            cluster.insert(key.into(), Raw::Number(n.to_string()));
        }
    }
    Ok(response)
}

fn empty(
    _: &mut Lookup<'_, '_, '_, '_>,
    tx: &rusqlite::Transaction<'_>,
    cluster: &mut Row,
) -> Result<()> {
    let services = read::list(tx, "ecs", &cluster.region, "service", &cluster.name)?;
    if services
        .iter()
        .any(|r| text(&r.document, "status") == "ACTIVE")
    {
        return Err(fault(
            "dependents",
            "ClusterContainsServicesException",
            "The cluster contains one or more active services; delete them first.",
        )
        .into());
    }
    // Never infer task termination or remove a service in an unknown state.
    if services
        .iter()
        .any(|r| text(&r.document, "status") != "INACTIVE")
        || !read::list(tx, "ecs", &cluster.region, "task", &cluster.name)?.is_empty()
    {
        return Err(unavailable(
            "Deleting clusters with tasks or unsupported service states is not implemented.",
        )
        .into());
    }
    for service in &services {
        crate::store::write::delete_row(tx, service)?;
    }
    Ok(())
}
