//! Single-region MemoryDB clusters. Dependencies and node counts are read
//! inside the transaction that writes the new configuration.
use super::*;
use crate::mutation;
mod document;
#[cfg(all(test, any(feature = "all-services", feature = "service-memorydb")))]
mod tests;
mod validate;
pub use document::{Cluster, of};
type Call<'a, 'c, 'e, 'p> = Lookup<'a, 'c, 'e, 'p>;

pub fn run(q: &mut Call<'_, '_, '_, '_>) -> Result<Fields> {
    match q.call.name {
        "CreateCluster" => create(q),
        "DescribeClusters" => describe(q),
        "UpdateCluster" => update(q),
        "DeleteCluster" => delete(q),
        _ => Err(store::Error::Invalid("unbound MemoryDB cluster operation").into()),
    }
}

fn integer(v: &Raw) -> Option<i64> {
    if let Raw::Number(s) = v {
        s.parse().ok()
    } else {
        None
    }
}
fn name(q: &Call<'_, '_, '_, '_>) -> String {
    text(q.input, "ClusterName")
        .chars()
        .map(|c| c.to_lowercase().next().unwrap_or(c))
        .collect()
}
fn refuse(input: &Fields, keys: &[&str]) -> Result<()> {
    for &member in keys {
        if input.contains_key(member) {
            return Err(unsupported(member));
        }
    }
    if input
        .get("SnapshotRetentionLimit")
        .and_then(integer)
        .is_some_and(|n| n != 0)
    {
        return Err(fault(
            "unsupported",
            "InvalidParameterValueException",
            "Automatic snapshots are not supported: SnapshotRetentionLimit must be 0.",
        ));
    }
    Ok(())
}
fn get(db: &Connection, q: &Call<'_, '_, '_, '_>, name: &str) -> Result<Row> {
    row(db, q, "cluster", name)?.ok_or_else(|| {
        fault(
            "notfound",
            "ClusterNotFoundFault",
            format!("Cluster {name} was not found."),
        )
    })
}

fn references(
    db: &Connection,
    q: &Call<'_, '_, '_, '_>,
    c: &Cluster,
    check_acl: bool,
) -> Result<()> {
    let acl = &c.acl_name;
    if check_acl && acl != "open-access" {
        let r = row(db, q, "acl", acl)?.ok_or_else(|| {
            fault(
                "notfound",
                "ACLNotFoundFault",
                format!("ACL {acl} was not found."),
            )
        })?;
        let state = acl::status(&r, now(q))?;
        if state != "active" {
            return Err(fault(
                "conflict",
                "InvalidACLStateFault",
                format!("ACL {acl} is {state}; it must be active."),
            ));
        }
    }
    let group = &c.parameter_group_name;
    if !group.is_empty() {
        let r = row(db, q, "parameterGroup", group)?.ok_or_else(|| {
            fault(
                "notfound",
                "ParameterGroupNotFoundFault",
                format!("Parameter group {group} was not found."),
            )
        })?;
        let family = text(&r.document, "Family");
        let expected = match (c.engine.as_str(), c.engine_version.as_str()) {
            ("redis", "6.2") => "memorydb_redis6",
            ("valkey", "7.2") => "memorydb_valkey7",
            _ => return Ok(()),
        };
        if family != expected {
            return Err(combination(format!(
                "Parameter group {group} has family {family}; {} {} requires {expected}.",
                c.engine, c.engine_version
            )));
        }
    }
    Ok(())
}
fn quota(db: &Connection, region: &str, c: &Cluster, skip: &str) -> Result<()> {
    let mut used = 0_i64;
    for r in read::list(db, "memorydb", region, "cluster", "")? {
        if r.name != skip {
            used = used.wrapping_add(of(&r)?.nodes());
        }
    }
    if used.wrapping_add(c.nodes()) > 300 {
        return Err(fault(
            "limit",
            "NodeQuotaForCustomerExceededFault",
            format!("A Region has at most 300 nodes; {used} are in use."),
        ));
    }
    Ok(())
}

fn permit(q: &mut Call<'_, '_, '_, '_>, kind: &str, id: &str) -> Result<()> {
    let target = arn(q, kind, id);
    q.auth.authorize(&target)?;
    Ok(())
}
fn create(q: &mut Call<'_, '_, '_, '_>) -> Result<Fields> {
    refuse(
        q.input,
        &[
            "MultiRegionClusterName",
            "SnapshotArns",
            "SnapshotName",
            "SnapshotWindow",
            "SnsTopicArn",
            "KmsKeyId",
            "Port",
        ],
    )?;
    valid_name("ClusterName", text(q.input, "ClusterName"))?;
    let id = name(q);
    let mut c = Cluster::create(q.input)?;
    let labels = tags(q)?;
    permit(q, "acl", &c.acl_name)?;
    if !c.parameter_group_name.is_empty() {
        permit(q, "parametergroup", &c.parameter_group_name)?;
    }
    if !c.subnet_group_name.is_empty() {
        permit(q, "subnetgroup", &c.subnet_group_name)?;
    }
    let target = arn(q, "cluster", &id);
    tag_on_create(q, &target, &labels)?;
    c.phase = "creating".into();
    c.since = now(q);
    let tx = mutation::begin(q.call.request, q.db)?;
    if read::name_taken(&tx, "memorydb", &q.call.region, "cluster", "", &id)? {
        return Err(fault(
            "conflict",
            "ClusterAlreadyExistsFault",
            format!("Cluster {id} already exists."),
        ));
    }
    references(&tx, q, &c, true)?;
    let group = &c.subnet_group_name;
    if !group.is_empty() && row(&tx, q, "subnetGroup", group)?.is_none() {
        return Err(fault(
            "notfound",
            "SubnetGroupNotFoundFault",
            format!("Subnet group {group} was not found."),
        ));
    }
    quota(&tx, &q.call.region, &c, "")?;
    let r = Row {
        service: "memorydb".into(),
        region: q.call.region.clone(),
        kind: "cluster".into(),
        name: id.clone(),
        id,
        arn: target,
        tags: labels,
        document: c.stored(),
        seq: write::next_seq(&tx)?,
        ..Row::default()
    };
    write::insert_row(&tx, &r)?;
    mutation::commit(q.call.request, tx)?;
    project(
        q,
        Fields::from([("Cluster".into(), c.view(q, &r, "creating"))]),
    )
}

fn describe(q: &mut Call<'_, '_, '_, '_>) -> Result<Fields> {
    if q.input.get("ShowShardDetails") == Some(&Raw::Bool(true)) {
        return Err(fault(
            "unsupported",
            "InvalidParameterValueException",
            "Shard details are not supported: the simulator creates no shards or nodes.",
        ));
    }
    let named = matches!(q.input.get("ClusterName"), Some(Raw::String(_)));
    let id = name(q);
    let (limit, after, _) = page(q, "cluster")?;
    permit(q, "cluster", if named { &id } else { "*" })?;
    let mut fields = Fields::new();
    let mut items = Vec::new();
    let view = |r: &Row| -> Result<Raw> {
        let c = of(r)?;
        Ok(c.view(q, r, c.status(now(q))))
    };
    if named {
        items.push(view(&get(q.db, q, &id)?)?);
    } else {
        let mut last = after;
        for r in read::list(q.db, "memorydb", &q.call.region, "cluster", "")? {
            if r.seq <= after {
                continue;
            }
            if items.len() == limit {
                fields.insert("NextToken".into(), Raw::String(token(q, "cluster", last)));
                break;
            }
            items.push(view(&r)?);
            last = r.seq;
        }
    }
    fields.insert("Clusters".into(), Raw::Array(items));
    project(q, fields)
}
fn update(q: &mut Call<'_, '_, '_, '_>) -> Result<Fields> {
    refuse(
        q.input,
        &["SnsTopicArn", "SnsTopicStatus", "SnapshotWindow"],
    )?;
    let id = name(q);
    permit(q, "cluster", &id)?;
    for (key, kind) in [("ACLName", "acl"), ("ParameterGroupName", "parametergroup")] {
        if let Some(Raw::String(value)) = q.input.get(key) {
            let target = arn(q, kind, value);
            q.auth.authorize(&target)?;
        }
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut r = get(&tx, q, &id)?;
    let old = of(&r)?;
    let state = old.status(now(q));
    if state != "available" {
        return Err(fault(
            "conflict",
            "InvalidClusterStateFault",
            format!("Cluster {id} is {state}; it must be available."),
        ));
    }
    let mut c = old.updated(q.input)?;
    references(&tx, q, &c, c.acl_name != old.acl_name)?;
    if c.nodes() > old.nodes() {
        quota(&tx, &q.call.region, &c, &id)?;
    }
    let status = if c != old {
        c.phase = "updating".into();
        c.since = now(q);
        r.document = c.stored();
        write::update_row(&tx, &r)?;
        "updating"
    } else {
        "available"
    };
    let view = c.view(q, &r, status);
    mutation::commit(q.call.request, tx)?;
    project(q, Fields::from([("Cluster".into(), view)]))
}

fn delete(q: &mut Call<'_, '_, '_, '_>) -> Result<Fields> {
    refuse(q.input, &["MultiRegionClusterName", "FinalSnapshotName"])?;
    let id = name(q);
    permit(q, "cluster", &id)?;
    let tx = mutation::begin(q.call.request, q.db)?;
    let r = get(&tx, q, &id)?;
    let view = of(&r)?.view(q, &r, "deleting");
    write::delete_row(&tx, &r)?;
    mutation::commit(q.call.request, tx)?;
    project(q, Fields::from([("Cluster".into(), view)]))
}
