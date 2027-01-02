//! Amazon Lightsail: disks, static IPs and instances as stored records. A
//! disk is a size and a location, a static IP a reserved documentation
//! address, an instance a blueprint and a bundle. No machine, volume or
//! network exists, so an instance is only ever pending or stopped.
mod offers;
mod rows;
mod rules;
#[cfg(test)]
mod tests;
mod view;

use rows::{Kind, Row};
use rules::{failed, invalid, missing};
use rusqlite::{Connection, Transaction};
use sha2::{Digest, Sha256};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, internal, text},
    dispatch::Fields,
    lookup::Lookup,
    mutation,
    project::Projection,
    raw::Raw,
    references::Result,
    store,
    value::project,
};
use view::{Scope, string};

type Call<'a, 'c, 'e, 'p> = Lookup<'a, 'c, 'e, 'p>;

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "lightsail.Resources.blueprint.supplied",
        Hook::Supplied(offers::blueprints),
    ),
    (
        "lightsail.Resources.bundle.supplied",
        Hook::Supplied(offers::bundles),
    ),
    (
        "lightsail.CreateInstances.handle",
        Hook::Handle(create_instances),
    ),
    ("lightsail.GetInstance.handle", Hook::Handle(get)),
    ("lightsail.GetInstances.handle", Hook::Handle(list)),
    ("lightsail.GetInstanceState.handle", Hook::Handle(get_state)),
    ("lightsail.StartInstance.handle", Hook::Handle(switch)),
    ("lightsail.StopInstance.handle", Hook::Handle(switch)),
    ("lightsail.DeleteInstance.handle", Hook::Handle(delete)),
    ("lightsail.CreateDisk.handle", Hook::Handle(create_disk)),
    ("lightsail.GetDisk.handle", Hook::Handle(get)),
    ("lightsail.GetDisks.handle", Hook::Handle(list)),
    ("lightsail.AttachDisk.handle", Hook::Handle(attach)),
    ("lightsail.DetachDisk.handle", Hook::Handle(detach)),
    ("lightsail.DeleteDisk.handle", Hook::Handle(delete)),
    ("lightsail.AllocateStaticIp.handle", Hook::Handle(allocate)),
    ("lightsail.GetStaticIp.handle", Hook::Handle(get)),
    ("lightsail.GetStaticIps.handle", Hook::Handle(list)),
    ("lightsail.AttachStaticIp.handle", Hook::Handle(attach)),
    ("lightsail.DetachStaticIp.handle", Hook::Handle(detach)),
    ("lightsail.ReleaseStaticIp.handle", Hook::Handle(delete)),
    ("lightsail.TagResource.handle", Hook::Handle(tag)),
    ("lightsail.UntagResource.handle", Hook::Handle(tag)),
];

/// The zone that the AWS CLI examples show for a static IP.
const ALL_ZONES: &str = "all";
/// The simulator's choice.
const PAGE: usize = 25;

/// The kind that an operation is about, and the member that names it.
fn subject(operation: &str) -> (Kind, &'static str) {
    if operation.contains("Disk") {
        (Kind::Disk, "diskName")
    } else if operation.contains("StaticIp") {
        (Kind::StaticIp, "staticIpName")
    } else {
        (Kind::Instance, "instanceName")
    }
}

fn scope<'q>(q: &'q Call<'_, '_, '_, '_>) -> Scope<'q> {
    Scope {
        region: &q.call.region,
        account: q.env.account,
    }
}

/// The time of the request as it is stored.
fn now(q: &mut Call<'_, '_, '_, '_>) -> Result<Raw> {
    let now = q
        .env
        .generated(&"$now".into(), &store::Row::default(), None);
    Ok(now.ok().flatten().ok_or_else(internal)?)
}

/// The answer in the official shape of the operation.
fn projected(q: &Call<'_, '_, '_, '_>, out: Fields) -> Result<Fields> {
    let model = q.call.service.model();
    let shape = model.operations[q.call.name]
        .output
        .as_deref()
        .unwrap_or_default();
    match project(model, shape, &Raw::Object(out), 0) {
        Some(Raw::Object(out)) => Ok(out),
        _ => Err(internal().into()),
    }
}

/// The row of a name, which must be of this kind.
fn named(q: &Call<'_, '_, '_, '_>, db: &Connection, kind: Kind, name: &str) -> Result<Row> {
    rows::find(db, &q.call.region, name)?
        .filter(|row| row.kind == kind)
        .ok_or_else(|| missing(Some(kind), name).into())
}

/// A resolved row again, in the transaction that changes it. A resource that
/// took the name of the authorized one is another resource.
fn current(q: &Call<'_, '_, '_, '_>, tx: &Transaction<'_>, resolved: &Row) -> Result<Row> {
    let row = named(q, tx, resolved.kind, &resolved.name)?;
    if row.id != resolved.id {
        return Err(missing(Some(row.kind), &row.name).into());
    }
    Ok(row)
}

/// Authorize the action on the resource of a name. A name without one is
/// authorized on every resource of the kind, so a caller who is denied
/// learns nothing about existence.
fn target(q: &mut Call<'_, '_, '_, '_>, name: &str, kinds: &[Kind]) -> Result<Row> {
    let found = rows::find(q.db, &q.call.region, name)?.filter(|row| kinds.contains(&row.kind));
    let (kind, id) = match &found {
        Some(row) => (row.kind, row.id.as_str()),
        None => (kinds[0], "*"),
    };
    let arn = scope(q).arn(kind, id);
    q.auth.authorize(&arn)?;
    let kind = (kinds.len() == 1).then_some(kinds[0]);
    found.ok_or_else(|| missing(kind, name).into())
}

/// Commit a change and answer with its operation records.
fn change(
    q: &mut Call<'_, '_, '_, '_>,
    run: impl FnOnce(&mut Call<'_, '_, '_, '_>, &Transaction<'_>) -> Result<Vec<Fields>>,
) -> Result<Fields> {
    let tx = mutation::begin(q.call.request, q.db)?;
    let operations = run(q, &tx)?;
    mutation::commit(q.call.request, tx)?;
    let operations = operations.into_iter().map(Raw::Object).collect();
    projected(
        q,
        Fields::from([("operations".into(), Raw::Array(operations))]),
    )
}

fn operation(q: &mut Call<'_, '_, '_, '_>, row: &Row, name: &str, details: &str) -> Result<Fields> {
    let id = Raw::String(attach::issue(q, "uuid")?);
    let identity = [id, now(q)?];
    Ok(view::operation(
        &q.call.region,
        identity,
        row,
        name,
        details,
    ))
}

/// Store a new row under a free name.
fn insert(
    q: &mut Call<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    mut row: Row,
    name: &str,
) -> Result<Fields> {
    rules::short_name(&row.name)?;
    if rows::taken(tx, &q.call.region, &row.name)? {
        return Err(invalid(format!(
            "The name {} is already in use by another Lightsail resource in this Region.",
            row.name
        ))
        .into());
    }
    row.id = attach::issue(q, "uuid")?;
    rows::insert(tx, &q.call.region, &row)?;
    operation(q, &row, name, "")
}

fn new(kind: Kind, name: &str, document: Fields, tags: Vec<Raw>) -> Row {
    Row {
        seq: 0,
        kind,
        name: name.into(),
        id: String::new(),
        document,
        tags,
        state: String::new(),
        host: String::new(),
        path: String::new(),
    }
}

fn create_disk(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let zone = rules::placement(q.input, &q.call.region)?;
    let size = rules::disk_size(q.input)?;
    let tags = rules::tagged(q.input.get("tags"), Vec::new())?;
    let document = Fields::from([
        ("createdAt".into(), now(q)?),
        ("location".into(), view::location(&q.call.region, zone)),
        ("sizeInGb".into(), Raw::Number(size.to_string())),
        ("isSystemDisk".into(), Raw::Bool(false)),
        ("addOns".into(), Raw::Array(Vec::new())),
    ]);
    let row = new(Kind::Disk, text(q.input, "diskName"), document, tags);
    change(q, |q, tx| {
        if rows::count(tx, &q.call.region, Kind::Disk)? >= rules::DISKS {
            let limit = rules::DISKS;
            return Err(invalid(format!(
                "The Region already holds {limit} disks, the local limit of this simulator."
            ))
            .into());
        }
        Ok(vec![insert(q, tx, row, "CreateDisk")?])
    })
}

fn allocate(q: &mut Call<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    q.auth.authorize("*")?;
    change(q, |q, tx| {
        if rows::count(tx, &q.call.region, Kind::StaticIp)? >= rules::STATIC_IPS {
            let limit = rules::STATIC_IPS;
            return Err(invalid(format!(
                "The Region already holds {limit} static IPs, the default quota."
            ))
            .into());
        }
        let address = rules::free_address(&rows::addresses(tx)?);
        let document = Fields::from([
            ("createdAt".into(), now(q)?),
            ("location".into(), view::location(&q.call.region, ALL_ZONES)),
            ("ipAddress".into(), string(address)),
        ]);
        let name = text(q.input, "staticIpName");
        let row = new(Kind::StaticIp, name, document, Vec::new());
        Ok(vec![insert(q, tx, row, "AllocateStaticIp")?])
    })
}

/// The document of the instances of one request.
fn launched(q: &mut Call<'_, '_, '_, '_>) -> Result<Fields> {
    let zone = rules::placement(q.input, &q.call.region)?;
    for member in ["customImageName", "keyPairName", "userData"] {
        if !text(q.input, member).is_empty() {
            return Err(invalid(format!("{member} is not supported by this simulator: no instance boots, no key pair is stored and custom images are discontinued.")).into());
        }
    }
    let addresses = match text(q.input, "ipAddressType") {
        "" => "dualstack",
        "ipv6" => {
            return Err(invalid(
                "ipAddressType ipv6 needs an IPv6-only bundle, and this simulator lists none.",
            )
            .into());
        }
        addresses => addresses,
    };
    let operator = attach::operator(q);
    let named = |records, member| offers::named(records, member, text(q.input, member));
    let blueprint = named(offers::blueprints(operator)?, "blueprintId")?;
    let bundle = named(offers::bundles(operator)?, "bundleId")?;
    let part = |record: &Fields, member| record.get(member).cloned().ok_or_else(internal);
    let object = |members: Vec<(&str, Raw)>| {
        Raw::Object(members.into_iter().map(|(k, v)| (k.into(), v)).collect())
    };
    let transfer = part(&bundle, "transferPerMonthInGb")?;
    let transfer = object(vec![("gbPerMonthAllocated", transfer)]);
    let hardware = vec![
        ("cpuCount", part(&bundle, "cpuCount")?),
        ("ramSizeInGb", part(&bundle, "ramSizeInGb")?),
    ];
    Ok(Fields::from([
        ("createdAt".into(), now(q)?),
        ("location".into(), view::location(&q.call.region, zone)),
        ("addOns".into(), Raw::Array(Vec::new())),
        ("ipAddressType".into(), string(addresses)),
        ("blueprintId".into(), part(&blueprint, "blueprintId")?),
        ("blueprintName".into(), part(&blueprint, "name")?),
        ("bundleId".into(), part(&bundle, "bundleId")?),
        ("hardware".into(), object(hardware)),
        (
            "networking".into(),
            object(vec![("monthlyTransfer", transfer)]),
        ),
    ]))
}

fn create_instances(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let document = launched(q)?;
    let tags = rules::tagged(q.input.get("tags"), Vec::new())?;
    let names = match q.input.get("instanceNames") {
        Some(Raw::Array(names)) if !names.is_empty() => names,
        _ => return Err(invalid("instanceNames needs at least one name.").into()),
    };
    change(q, |q, tx| {
        let count = rows::count(tx, &q.call.region, Kind::Instance)?;
        if count.saturating_add_unsigned(names.len() as u64) > rules::INSTANCES {
            let limit = rules::INSTANCES;
            return Err(invalid(format!(
                "The Region holds at most {limit} instances of 2 vCPUs, the default quota of 20 vCPUs."
            ))
            .into());
        }
        let mut operations = Vec::new();
        for name in names {
            let name = match name {
                Raw::String(name) => name.as_str(),
                _ => "",
            };
            rules::instance_name(name)?;
            let mut row = new(Kind::Instance, name, document.clone(), tags.clone());
            row.state = "pending".into();
            operations.push(view::launch(insert(q, tx, row, "CreateInstance")?));
        }
        Ok(operations)
    })
}

fn shown(q: &Call<'_, '_, '_, '_>, row: &Row) -> Result<Raw> {
    let scope = scope(q);
    Ok(Raw::Object(if row.kind == Kind::Instance {
        view::instance(&scope, row, &rows::attached(q.db, row)?)
    } else {
        view::row(&scope, row)
    }))
}

/// The member of an answer that holds one resource of a kind.
fn member(kind: Kind) -> &'static str {
    match kind {
        Kind::Disk => "disk",
        Kind::StaticIp => "staticIp",
        Kind::Instance => "instance",
    }
}

fn get(q: &mut Call<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    q.auth.authorize("*")?;
    let (kind, key) = subject(q.call.name);
    let row = named(q, q.db, kind, text(q.input, key))?;
    let shown = shown(q, &row)?;
    projected(q, Fields::from([(member(kind).into(), shown)]))
}

fn get_state(
    q: &mut Call<'_, '_, '_, '_>,
    _: &Input,
    _: &mut Projection<'_, '_>,
) -> Result<Fields> {
    q.auth.authorize("*")?;
    let row = named(q, q.db, Kind::Instance, text(q.input, "instanceName"))?;
    projected(q, Fields::from([("state".into(), view::state(&row.state))]))
}

/// A page token is bound to the listing and the caller that it continues.
fn page_token(q: &Call<'_, '_, '_, '_>, kind: Kind, last: i64) -> String {
    let (operation, kind, region) = (q.call.name, kind.name(), &q.call.region);
    let principal = q.call.principal;
    let digest = Sha256::digest(format!(
        "lightsail|{operation}|{kind}|{region}|{principal}|{last}"
    ));
    let digest = digest[..8].iter().map(|byte| format!("{byte:02x}"));
    format!("{last}.{}", digest.collect::<String>())
}

fn list(q: &mut Call<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    q.auth.authorize("*")?;
    let (kind, _) = subject(q.call.name);
    let after = match q.input.get("pageToken") {
        Some(Raw::String(token)) => token
            .split('.')
            .next()
            .and_then(|last| last.parse::<i64>().ok())
            .filter(|last| *last > 0 && *token == page_token(q, kind, *last))
            .ok_or_else(|| invalid("The page token does not belong to this request."))?,
        _ => 0,
    };
    let mut rows = rows::page(q.db, &q.call.region, kind, after, PAGE as i64 + 1)?;
    let more = rows.len() > PAGE;
    rows.truncate(PAGE);
    let mut out = Fields::new();
    if let Some(last) = rows.last().filter(|_| more) {
        let token = page_token(q, kind, last.seq);
        out.insert("nextPageToken".into(), Raw::String(token));
    }
    let items = rows.iter().map(|row| shown(q, row));
    let items = items.collect::<Result<Vec<_>>>()?;
    out.insert(format!("{}s", member(kind)), Raw::Array(items));
    projected(q, out)
}

/// AWS stops a running instance. Here a pending one, whose start was
/// requested, takes that place. `force` also stops a stopped instance.
fn switch(q: &mut Call<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let state = match q.call.name {
        "StopInstance" => "stopped",
        _ => "pending",
    };
    let authorized = target(q, text(q.input, "instanceName"), &[Kind::Instance])?;
    let force = q.input.get("force") == Some(&Raw::Bool(true));
    change(q, |q, tx| {
        let row = current(q, tx, &authorized)?;
        if row.state == state && !force {
            return Err(failed(format!("The instance {} is already {state}.", row.name)).into());
        }
        rows::set_state(tx, &row, state)?;
        let done = operation(q, &row, q.call.name, "")?;
        Ok(vec![if state == "pending" {
            view::launch(done)
        } else {
            done
        }])
    })
}

/// Attach a row to an instance at a path, or detach it, and report the change
/// for both.
fn set_host(
    q: &mut Call<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    row: &Row,
    host: &Row,
    attach: bool,
) -> Result<[Fields; 2]> {
    let path = match q.input.get("diskPath") {
        Some(Raw::String(path)) if attach => Some(path.as_str()),
        _ => None,
    };
    rows::set_host(tx, row, attach.then_some(host), path)?;
    let verb = if attach { "Attach" } else { "Detach" };
    let name = format!("{verb}{}", row.kind.name());
    Ok([
        operation(q, row, &name, &host.name)?,
        operation(q, host, &name, &row.name)?,
    ])
}

/// The service authorization reference lists the instance as a resource of
/// AttachStaticIp, and only the disk as one of AttachDisk.
fn attach(q: &mut Call<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let (kind, key) = subject(q.call.name);
    let authorized = target(q, text(q.input, key), &[kind])?;
    let name = text(q.input, "instanceName");
    let instance = if kind == Kind::StaticIp {
        target(q, name, &[Kind::Instance])?
    } else {
        named(q, q.db, Kind::Instance, name)?
    };
    if q.input.get("autoMounting") == Some(&Raw::Bool(true)) {
        return Err(invalid("autoMounting applies to Lightsail for Research only, which this simulator does not serve.").into());
    }
    change(q, |q, tx| {
        let row = current(q, tx, &authorized)?;
        let host = current(q, tx, &instance)?;
        if !row.host.is_empty() {
            return Err(failed(format!(
                "The {} {} is already attached to the instance {}.",
                kind.label(),
                row.name,
                row.host
            ))
            .into());
        }
        let attached = rows::attached(tx, &host)?;
        rules::room(&row, &host, &attached, text(q.input, "diskPath"))?;
        if kind == Kind::Disk {
            rules::attached_space(rows::attached_gb(tx, &q.call.region, &row)?)?;
        }
        Ok(set_host(q, tx, &row, &host, true)?.into())
    })
}

/// A disk leaves only a stopped instance, a static IP one in any state.
fn detach(q: &mut Call<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let (kind, key) = subject(q.call.name);
    let authorized = target(q, text(q.input, key), &[kind])?;
    change(q, |q, tx| {
        let row = current(q, tx, &authorized)?;
        if row.host.is_empty() {
            let (label, name) = (kind.label(), &row.name);
            return Err(failed(format!("The {label} {name} is not attached.")).into());
        }
        let host = named(q, tx, Kind::Instance, &row.host)?;
        if kind == Kind::Disk && host.state != "stopped" {
            return Err(failed(format!(
                "The instance {} is {}; stop it before you detach the disk {}.",
                host.name, host.state, row.name
            ))
            .into());
        }
        Ok(set_host(q, tx, &row, &host, false)?.into())
    })
}

/// What is attached to an instance is detached first and stays, as the
/// Lightsail user guide documents. An attached disk is not deleted.
fn delete(q: &mut Call<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let (kind, key) = subject(q.call.name);
    let authorized = target(q, text(q.input, key), &[kind])?;
    change(q, |q, tx| {
        let row = current(q, tx, &authorized)?;
        if kind == Kind::Disk && !row.host.is_empty() {
            return Err(failed(format!(
                "The disk {} is attached to the instance {}; detach it first.",
                row.name, row.host
            ))
            .into());
        }
        let mut operations = Vec::new();
        for other in rows::attached(tx, &row)? {
            operations.extend(set_host(q, tx, &other, &row, false)?);
        }
        rows::delete(tx, &q.call.region, &row)?;
        operations.push(operation(q, &row, q.call.name, "")?);
        Ok(operations)
    })
}

/// Add or remove the tags of a disk or an instance.
fn tag(q: &mut Call<'_, '_, '_, '_>, _: &Input, _: &mut Projection<'_, '_>) -> Result<Fields> {
    let name = text(q.input, "resourceName");
    let authorized = target(q, name, &[Kind::Disk, Kind::Instance])?;
    if let Some(Raw::String(arn)) = q.input.get("resourceArn")
        && *arn != scope(q).arn(authorized.kind, &authorized.id)
    {
        return Err(
            invalid("resourceArn does not identify the resource named by resourceName.").into(),
        );
    }
    let tx = mutation::begin(q.call.request, q.db)?;
    let mut row = current(q, &tx, &authorized)?;
    let mut tags = std::mem::take(&mut row.tags);
    if q.call.name == "UntagResource" {
        if let Some(Raw::Array(keys)) = q.input.get("tagKeys") {
            tags.retain(|tag| {
                !keys
                    .iter()
                    .any(|key| matches!(key, Raw::String(key) if key == rules::tag_key(tag)))
            });
        }
    } else {
        tags = rules::tagged(q.input.get("tags"), tags)?;
    }
    rows::set_tags(&tx, &row, tags)?;
    mutation::commit(q.call.request, tx)?;
    Ok(Fields::new())
}
