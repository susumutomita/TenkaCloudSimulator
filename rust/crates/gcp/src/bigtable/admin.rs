//! The methods of the Bigtable Admin API.
use super::store::{
    self, Page, Resource, Stored, children, find, finish, full, insert, list_page, remove, stamp,
    times, update,
};
use super::{Call, data::drop_cells, wire};
use crate::PROJECT;
use crate::front::{Result, empty, wrong};
use regex::Regex;
use serde_json::{Map, Value, json};
use std::sync::OnceLock;
use tenka_sim_core::id::random_text;
use tenka_sim_rules::gcp::{
    bigtable::{
        admin::{AppProfile, Cluster, Instance},
        choose, precondition, same,
        table::{Modification, Table},
    },
    catalog::zones,
};

/// The Unicode categories of the letters in a label.
fn is_label_letter(c: char) -> bool {
    static LETTER: OnceLock<Option<Regex>> = OnceLock::new();
    LETTER
        .get_or_init(|| Regex::new(r"^[\p{Ll}\p{Lo}]$").ok())
        .as_ref()
        .is_some_and(|letter| letter.is_match(c.encode_utf8(&mut [0; 4])))
}

fn places() -> String {
    full("locations/")
}

/// The JSON value of a body that was checked.
fn original(call: &Call<'_>) -> Result<Value> {
    if call.body.is_empty() {
        return Ok(empty());
    }
    Ok(serde_json::from_slice(call.body)?)
}

fn get<T: Resource>(call: &Call<'_>) -> Result<Value> {
    find::<T>(call.tx, &call.name)?.shown()
}

/// The instance of a cluster, app profile or table.
fn parent(call: &Call<'_>) -> Result<Stored<Instance>> {
    let parts: Vec<&str> = call.name.split('/').take(2).collect();
    find(call.tx, &parts.join("/"))
}

/// The ID of a resource.
fn id(name: &str) -> &str {
    name.rsplit_once('/').map_or(name, |(_, id)| id)
}

/// Changes a stored resource and records the operation. Every update request
/// holds its message beside updateMask.
fn patch<T: Resource>(
    call: &Call<'_>,
    kind: &str,
    metadata_kind: &str,
    metadata: impl FnOnce() -> Result<Value>,
    work: impl FnOnce(T) -> Result<T>,
) -> Result<Value> {
    let stored = find::<T>(call.tx, &call.name)?;
    let changed = Stored {
        spec: work(stored.spec)?,
        ..stored
    };
    update(call.tx, &changed)?;
    finish(call, changed, kind, metadata_kind, metadata()?)
}

fn update_request(call: &Call<'_>, member: &str) -> Result<Value> {
    let request = json!({member: original(call)?, "updateMask": call.parameter("updateMask")});
    Ok(times(call, request))
}

pub fn create_instance(call: &Call<'_>) -> Result<Value> {
    let mut message = wire::request(call.body, wire::CREATE_INSTANCE)?;
    let project = format!("projects/{PROJECT}");
    same("parent", wire::string(&message, "parent"), &project)?;
    let name = format!("instances/{}", wire::string(&message, "instanceId"));
    let clusters = match message.remove("clusters") {
        Some(Value::Object(clusters)) => clusters,
        _ => Map::new(),
    };
    let instance: Instance = match message.remove("instance") {
        Some(Value::Object(instance)) => wire::typed(instance)?,
        _ => Instance::default(),
    };
    let now = stamp(call);
    let instance = instance.create(&full(&name), clusters.len(), &now, is_label_letter)?;
    let metadata = times(call, original(call)?);
    let created = insert(call.tx, 0, name, instance)?;
    for (id, cluster) in &clusters {
        add_cluster(call, &created, id, serde_json::from_value(cluster.clone())?)?;
    }
    let ids: Vec<&str> = clusters.keys().map(String::as_str).collect();
    let first =
        AppProfile::first(&ids).accept(&full(&created.name), &ids, random_text(call.host)?)?;
    let profile = format!("{}/appProfiles/default", created.name);
    insert(call.tx, created.seq, profile, first)?;
    finish(
        call,
        created,
        "Instance",
        "CreateInstanceMetadata",
        metadata,
    )
}

pub fn list_instances(call: &Call<'_>) -> Result<Value> {
    list_page::<Instance>(call, &Page::whole(), Stored::shown)
}

pub fn get_instance(call: &Call<'_>) -> Result<Value> {
    get::<Instance>(call)
}

pub fn patch_instance(call: &Call<'_>) -> Result<Value> {
    let given: Instance = wire::typed(wire::request(call.body, wire::INSTANCE)?)?;
    patch::<Instance>(
        call,
        "Instance",
        "UpdateInstanceMetadata",
        || update_request(call, "instance"),
        |stored| Ok(stored.patch(call.parameter("updateMask"), &given, is_label_letter)?),
    )
}

pub fn delete_instance(call: &Call<'_>) -> Result<Value> {
    let stored = find::<Instance>(call.tx, &call.name)?;
    for table in children::<Table>(call.tx, stored.seq)? {
        table.spec.deletable(&full(&table.name))?;
    }
    remove(call.tx, stored.seq)
}

/// Stores a cluster of an instance.
fn add_cluster(
    call: &Call<'_>,
    parent: &Stored<Instance>,
    id: &str,
    cluster: Cluster,
) -> Result<Stored<Cluster>> {
    let name = format!("{}/clusters/{id}", parent.name);
    let others = children::<Cluster>(call.tx, parent.seq)?;
    let others: Vec<_> = others.iter().map(|c| (full(&c.name), &c.spec)).collect();
    let cluster = cluster.create(
        &full(&name),
        &places(),
        &zones().collect::<Vec<_>>(),
        others.iter().map(|(name, spec)| (name.as_str(), *spec)),
    )?;
    insert(call.tx, parent.seq, name, cluster)
}

pub fn create_cluster(call: &Call<'_>) -> Result<Value> {
    let given: Cluster = wire::typed(wire::request(call.body, wire::CLUSTER)?)?;
    let id = call.parameter("clusterId");
    let request = json!({"parent": full(&call.name), "clusterId": id, "cluster": original(call)?});
    let created = add_cluster(call, &find(call.tx, &call.name)?, id, given)?;
    let metadata = times(call, request);
    finish(call, created, "Cluster", "CreateClusterMetadata", metadata)
}

pub fn list_clusters(call: &Call<'_>) -> Result<Value> {
    list_page::<Cluster>(call, &Page::whole(), Stored::shown)
}

pub fn get_cluster(call: &Call<'_>) -> Result<Value> {
    get::<Cluster>(call)
}

pub fn patch_cluster(call: &Call<'_>) -> Result<Value> {
    let given: Cluster = wire::typed(wire::request(call.body, wire::CLUSTER)?)?;
    let zones: Vec<String> = zones().collect();
    patch::<Cluster>(
        call,
        "Cluster",
        "PartialUpdateClusterMetadata",
        || update_request(call, "cluster"),
        |stored| Ok(stored.patch(call.parameter("updateMask"), &given, &places(), &zones)?),
    )
}

pub fn delete_cluster(call: &Call<'_>) -> Result<Value> {
    let stored = find::<Cluster>(call.tx, &call.name)?;
    let parent = parent(call)?;
    if children::<Cluster>(call.tx, parent.seq)?.len() == 1 {
        let why = "The last cluster of an instance cannot be deleted.";
        return Err(precondition(why).into());
    }
    for profile in children::<AppProfile>(call.tx, parent.seq)? {
        if profile.spec.routes_to(id(&call.name)) {
            return Err(precondition(format!(
                "App profile {} routes to the cluster. Change or delete the app profile first.",
                full(&profile.name)
            ))
            .into());
        }
    }
    remove(call.tx, stored.seq)
}

/// Checks a profile of an instance and gives it a new etag.
fn accept_profile(
    call: &Call<'_>,
    parent: &Stored<Instance>,
    profile: AppProfile,
) -> Result<AppProfile> {
    let clusters = children::<Cluster>(call.tx, parent.seq)?;
    let clusters: Vec<&str> = clusters.iter().map(|c| id(&c.name)).collect();
    let etag = random_text(call.host)?;
    Ok(profile.accept(&full(&parent.name), &clusters, etag)?)
}

pub fn create_app_profile(call: &Call<'_>) -> Result<Value> {
    let given: AppProfile = wire::typed(wire::request(call.body, wire::APP_PROFILE)?)?;
    let id = call.parameter("appProfileId");
    AppProfile::check_id(id)?;
    let name = format!("{}/appProfiles/{id}", call.name);
    same("appProfile.name", &given.name, &full(&name))?;
    let parent = find(call.tx, &call.name)?;
    let profile = accept_profile(call, &parent, given)?;
    insert(call.tx, parent.seq, name, profile)?.shown()
}

pub fn list_app_profiles(call: &Call<'_>) -> Result<Value> {
    list_page::<AppProfile>(call, &Page::of(call, AppProfile::KIND)?, Stored::shown)
}

pub fn get_app_profile(call: &Call<'_>) -> Result<Value> {
    get::<AppProfile>(call)
}

pub fn patch_app_profile(call: &Call<'_>) -> Result<Value> {
    let given: AppProfile = wire::typed(wire::request(call.body, wire::APP_PROFILE)?)?;
    patch::<AppProfile>(
        call,
        "AppProfile",
        "UpdateAppProfileMetadata",
        || Ok(empty()), // The message has no members.
        |stored| {
            let changed = stored.patch(call.parameter("updateMask"), &given)?;
            accept_profile(call, &parent(call)?, changed)
        },
    )
}

pub fn delete_app_profile(call: &Call<'_>) -> Result<Value> {
    let stored = find::<AppProfile>(call.tx, &call.name)?;
    if id(&call.name) == "default" {
        return Err(precondition("The default app profile cannot be deleted.").into());
    }
    remove(call.tx, stored.seq)
}

pub fn create_table(call: &Call<'_>) -> Result<Value> {
    let mut message = wire::request(call.body, wire::CREATE_TABLE)?;
    same(
        "parent",
        wire::string(&message, "parent"),
        &full(&call.name),
    )?;
    let name = format!("{}/tables/{}", call.name, wire::string(&message, "tableId"));
    let given: Table = match message.remove("table") {
        Some(Value::Object(table)) => wire::typed(table)?,
        _ => Table::default(),
    };
    let table = given.create(&full(&name))?;
    let parent = find::<Instance>(call.tx, &call.name)?;
    insert(call.tx, parent.seq, name, table)?.shown()
}

/// A table in the view NAME_ONLY.
fn name_only(table: Stored<Table>) -> Result<Value> {
    Ok(json!({"name": full(&table.name)}))
}

pub fn list_tables(call: &Call<'_>) -> Result<Value> {
    choose("view", call.parameter("view"), &["NAME_ONLY"])?;
    list_page::<Table>(call, &Page::of(call, Table::KIND)?, name_only)
}

pub fn get_table(call: &Call<'_>) -> Result<Value> {
    let views = &["SCHEMA_VIEW", "NAME_ONLY"];
    let view = choose("view", call.parameter("view"), views)?;
    let table = find::<Table>(call.tx, &call.name)?;
    match view {
        "NAME_ONLY" => name_only(table),
        _ => table.shown(),
    }
}

pub fn patch_table(call: &Call<'_>) -> Result<Value> {
    let given: Table = wire::typed(wire::request(call.body, wire::TABLE)?)?;
    let now = stamp(call);
    patch::<Table>(
        call,
        "Table",
        "UpdateTableMetadata",
        || {
            Ok(json!({
                "name": full(&call.name), "requestTime": now, "finishTime": now,
                "startTime": now, "endTime": now,
            }))
        },
        |stored| Ok(stored.patch(call.parameter("updateMask"), &given)?),
    )
}

pub fn delete_table(call: &Call<'_>) -> Result<Value> {
    let stored = find::<Table>(call.tx, &call.name)?;
    stored.spec.deletable(&full(&call.name))?;
    remove(call.tx, stored.seq)
}

pub fn modify_column_families(call: &Call<'_>) -> Result<Value> {
    let message = wire::request(call.body, wire::MODIFY_FAMILIES)?;
    let name = full(&call.name);
    same("name", wire::string(&message, "name"), &name)?;
    let changes = wire::list(&message, "modifications");
    Table::check_modifications(changes.len())?;
    let changes: Vec<Modification> = serde_json::from_value(changes.into())?;
    let stored = find::<Table>(call.tx, &call.name)?;
    let (spec, dropped) = stored.spec.modify(&name, changes)?;
    if !dropped.is_empty() {
        let condition = "family IN (SELECT value FROM json_each(?2))";
        drop_cells(
            call.tx,
            stored.seq,
            condition,
            &[&json!(dropped).to_string()],
        )?;
    }
    let changed = Stored { spec, ..stored };
    store::update(call.tx, &changed)?;
    changed.shown()
}

pub fn drop_row_range(call: &Call<'_>) -> Result<Value> {
    let message = wire::request(call.body, wire::DROP_ROW_RANGE)?;
    same("name", wire::string(&message, "name"), &full(&call.name))?;
    let prefix = wire::blob_of(&message, "rowKeyPrefix");
    let all = message.get("deleteAllDataFromTable");
    if message.contains_key("rowKeyPrefix") == all.is_some() || all.is_none() && prefix.is_empty() {
        return Err(wrong(
            "Set either rowKeyPrefix, which cannot be empty, or deleteAllDataFromTable.",
        ));
    }
    let table = find::<Table>(call.tx, &call.name)?;
    match all.map(|all| *all == true) {
        None => {
            let condition = "substr(key, 1, length(?2))=?2";
            drop_cells(call.tx, table.seq, condition, &[&prefix])?;
        }
        Some(true) => drop_cells(call.tx, table.seq, "1", &[])?,
        Some(false) => {} // The reference calls false a no-op.
    }
    Ok(empty())
}
