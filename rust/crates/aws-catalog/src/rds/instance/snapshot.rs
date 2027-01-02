use super::*;
use crate::dispatch::Context;
const SOURCE_TAGS: &str = "SimulatorSourceTags";
const RESTORED: &[&str] = &[
    "AllocatedStorage",
    "BackupRetentionPeriod",
    "CharacterSetName",
    "DBInstanceClass",
    "DBName",
    "DedicatedLogVolume",
    "Engine",
    "EngineVersion",
    "Iops",
    "KmsKeyId",
    "LicenseModel",
    "MasterUsername",
    "MultiTenant",
    "NcharCharacterSetName",
    "ProcessorFeatures",
    "StorageEncrypted",
    "StorageThroughput",
    "StorageType",
    "Timezone",
];
fn member(name: &str) -> &str {
    if name == "StorageEncrypted" {
        "Encrypted"
    } else {
        name
    }
}
pub(super) fn fill(source: &Row, target: &mut Row) {
    for name in RESTORED.iter().copied().chain([
        "AvailabilityZone",
        "DbiResourceId",
        "IAMDatabaseAuthenticationEnabled",
        "InstanceCreateTime",
    ]) {
        if let Some(value) = source.document.get(name) {
            target.document.insert(member(name).into(), value.clone());
        }
    }
    for option in ref_values(&source.document, "OptionGroupMemberships[].OptionGroupName") {
        target
            .document
            .insert("OptionGroupName".into(), Raw::String(option.into()));
    }
    let tags = source
        .tags
        .iter()
        .map(|(k, v)| (k.clone(), Raw::String(v.clone())))
        .collect();
    target
        .document
        .insert(SOURCE_TAGS.into(), Raw::Object(tags));
    if enabled(&source.document, "CopyTagsToSnapshot") && target.tags.is_empty() {
        target.tags.clone_from(&source.tags);
    }
}

pub(super) fn final_snapshot(
    q: &mut Call<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    instance: &Row,
    key: &str,
) -> Result<()> {
    let Some(Raw::String(name)) = q.input.get(key) else {
        return Ok(());
    };
    let spec =
        serde_json::json!({"Name":"CreateDBSnapshot","Kind":"create","Resource":"dbSnapshot"});
    let original = q.call;
    let call = Context {
        service: original.service,
        name: "CreateDBSnapshot",
        spec: &spec,
        request: original.request,
        principal: original.principal,
        endpoint: original.endpoint,
        region: original.region.clone(),
        caller_region: original.caller_region.clone(),
        request_id: original.request_id,
    };
    let fields = Fields::from([
        (SNAPSHOT.into(), Raw::String(name.clone())),
        (INSTANCE.into(), Raw::String(instance.name.clone())),
    ]);
    let res = resource(q, "dbSnapshot").clone();
    let mut child = Lookup {
        rds: q.rds,
        db: tx,
        call: &call,
        input: &fields,
        env: q.env,
        auth: q.auth,
        owner: None,
        ancestor: None,
    };
    let (mut target, _) = crate::prepare::create(&mut child, &res, 0)?;
    fill(instance, &mut target);
    admit::insert(tx, &res, &mut target, None)?;
    events::record(tx, &target, call.name, q.env.now)
}

pub(super) fn create(
    q: &Call<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    snapshot: &mut Row,
) -> Result<()> {
    let name = text(q.input, INSTANCE);
    let instance = match read::find_by(tx, "rds", &q.call.region, "dbInstance", "", name, "name") {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(fail(
                "notfound",
                "DBInstanceNotFoundFault",
                format!("DBInstance {name} not found."),
            )
            .into());
        }
        other => other?,
    };
    protection::snapshottable(q, &instance)?;
    fill(&instance, snapshot);
    Ok(())
}

pub(super) fn available(r: &Row) -> Result<()> {
    if text(&r.document, "Status") != "available" {
        let status = sprint(r.document.get("Status").unwrap_or(&Raw::Null));
        return Err(fail(
            "conflict",
            "InvalidDBSnapshotStateFault",
            format!("The DB snapshot {} is {status}, not available.", r.name),
        )
        .into());
    }
    Ok(())
}
fn source(q: &Call<'_, '_, '_, '_>, tx: &Transaction<'_>, key: &str) -> Result<Row> {
    let id = text(q.input, key);
    if id.starts_with("arn:") && !id.starts_with(&arn(q, "dbSnapshot", "")) {
        return Err(invalid(format!("{key} names no DB snapshot of this Region and account, and the simulator uses no other.")).into());
    }
    let mut r = match read::find(tx, "rds", &q.call.region, "dbSnapshot", "", id) {
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => {
            return Err(fail(
                "notfound",
                "DBSnapshotNotFoundFault",
                format!("DBSnapshot {id} not found."),
            )
            .into());
        }
        other => other?,
    };
    advance(&mut r, q.env.now);
    available(&r)?;
    Ok(r)
}
pub(super) fn copy(q: &Call<'_, '_, '_, '_>, tx: &Transaction<'_>, target: &mut Row) -> Result<()> {
    let source = source(q, tx, "SourceDBSnapshotIdentifier")?;
    target.document.remove("OriginalSnapshotCreateTime");
    for (k, v) in source.document {
        target.document.entry(k).or_insert(v);
    }
    if enabled(q.input, "CopyTags") {
        let mut tags = source.tags;
        tags.extend(target.tags.clone());
        crate::tags::check_limit(q.call.service, &tags).map_err(Failure::from)?;
        target.tags = tags;
    }
    Ok(())
}
fn size(v: &Raw) -> i64 {
    match v {
        Raw::Number(s) => s.parse().unwrap_or_default(),
        _ => 0,
    }
}
pub(super) fn restore_fields(snapshot: &Row, instance: &mut Row) -> Result<()> {
    let engine = text(&snapshot.document, "Engine");
    let dest = &mut instance.document;
    if let Some(given) = dest.get("Engine")
        && given != &Raw::String(engine.into())
    {
        return Err(invalid(format!("The DB snapshot {} is of engine {engine}; the simulator restores it only to the same engine.",snapshot.name)).into());
    }
    let sql = engine.starts_with("sqlserver-");
    if dest.contains_key("DBName") && !sql && !engine.starts_with("oracle-") {
        return Err(
            invalid("DBName applies only to a restored Oracle or SQL Server DB instance.").into(),
        );
    }
    if let Some(storage) = dest.get("AllocatedStorage") {
        if sql {
            return Err(invalid(
                "AllocatedStorage isn't valid when a SQL Server DB instance is restored.",
            )
            .into());
        }
        if let Some(saved) = snapshot.document.get("AllocatedStorage")
            && size(storage) < size(saved)
        {
            return Err(invalid(format!(
                "AllocatedStorage cannot be less than the {} GiB of the DB snapshot.",
                sprint(saved)
            ))
            .into());
        }
    }
    for &key in RESTORED {
        if let Some(value) = snapshot.document.get(member(key)) {
            dest.entry(key.into()).or_insert_with(|| value.clone());
        }
    }
    if instance.tags.is_empty()
        && let Some(Raw::Object(tags)) = snapshot.document.get(SOURCE_TAGS)
    {
        for k in tags.keys() {
            instance.tags.insert(k.clone(), text(tags, k).into());
        }
    }
    checks::omit(dest);
    Ok(())
}
pub(super) fn restore(
    q: &mut Call<'_, '_, '_, '_>,
    tx: &Transaction<'_>,
    instance: &mut Row,
) -> Result<()> {
    let snapshot = source(q, tx, SNAPSHOT)?;
    restore_fields(&snapshot, instance)?;
    events::restored(tx, &snapshot, 0, &snapshot.name, q.env.now)?;
    super::super::private_topology(q, tx, instance)
}
