//! The versions of a service.
use super::{
    admin::{Call, Members, fields, masked, string},
    deploy,
    store::{self, Application, Service, State, Version},
};
use crate::PROJECT;
use crate::front::{Fault, Result, exhausted, exists, precondition, wrong};
use rusqlite::{Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeMap;
use tenka_sim_rules::gcp::appengine::{
    environment,
    traffic::{Shares, UNITS, hostname, valid_service, valid_version},
};

const MOST_SERVICES: i64 = 10;
const MOST_OF_SERVICE: i64 = 20;
const MOST: i64 = 50;

fn resource(app: &Application, version: &Version, full: bool) -> Result<Value> {
    let Version { service, id, .. } = version;
    let mut out = json!({"name":format!("apps/{PROJECT}/services/{service}/versions/{id}"),
        "id":id,"runtime":version.runtime,"env":"standard","servingStatus":version.serving_status,
        "createTime":version.created,"createdBy":version.created_by,
        "versionUrl":format!("https://{}", hostname(&PROJECT, &app.location, service, id))});
    if full {
        out["deployment"] = serde_json::from_str(&version.deployment)?;
        out["envVariables"] = json!(version.environment);
    }
    Ok(out)
}

fn is_full(call: &Call<'_>) -> Result<bool> {
    match call.parameter("view") {
        "" | "BASIC" => Ok(false),
        "FULL" => Ok(true),
        _ => Err(wrong("view must be BASIC or FULL.")),
    }
}

pub fn list(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    let (full, page) = (is_full(call)?, call.page()?);
    let service = call.id("servicesId");
    let found = state.read(|db| {
        let app = store::application(db)?;
        store::service(db, service)?;
        store::versions(db, service, &page.after(), page.most())?
            .iter()
            .map(|version| Ok((version.id.clone(), resource(&app, version, full)?)))
            .collect::<Result<Vec<_>>>()
    })?;
    Ok(page.reply("versions", found, |v| v.0.clone(), |v| v.1.clone()))
}

pub fn get(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    let full = is_full(call)?;
    state.read(|db| {
        let (app, version) = find(db, call)?;
        resource(&app, &version, full)
    })
}

fn find(db: &rusqlite::Connection, call: &Call<'_>) -> Result<(Application, Version)> {
    let app = store::application(db)?;
    let service = store::service(db, call.id("servicesId"))?;
    let version = store::version(db, &service.id, call.id("versionsId"))?;
    Ok((app, version))
}

fn variables(body: &Members<'_>) -> Result<BTreeMap<String, String>> {
    let Some(raw) = body.get("envVariables") else {
        return Ok(BTreeMap::new());
    };
    let given: BTreeMap<String, Option<String>> = serde_json::from_str(raw.get())
        .map_err(|_| wrong("envVariables must map names to strings."))?;
    let given = given
        .into_iter()
        .map(|(name, value)| (name, value.unwrap_or_default()))
        .collect();
    environment(&given).map_err(wrong)?;
    Ok(given)
}

/// A new version, still without its code, and what it deploys.
fn read<'a>(
    call: &Call<'_>,
    body: Members<'a>,
) -> Result<(Version, &'a serde_json::value::RawValue)> {
    let service = call.id("servicesId");
    if !valid_service(service) {
        return Err(wrong(
            "Service IDs use lowercase letters, digits and inner hyphens, at most 63 characters, without -dot-.",
        ));
    }
    const KNOWN: &[&str] = &[
        "id",
        "runtime",
        "env",
        "servingStatus",
        "deployment",
        "envVariables",
    ];
    let body = fields(body, "Version", KNOWN)?;
    let id = string(&body, "id")?;
    let runtime = string(&body, "runtime")?;
    let env = string(&body, "env")?;
    let mut serving_status = string(&body, "servingStatus")?;
    if !valid_version(&id) {
        return Err(wrong(
            "Version id is required: lowercase letters, digits and inner hyphens, at most 63 characters, without -dot-; default, latest and ah- are reserved.",
        ));
    }
    if runtime != "python312" {
        return Err(wrong(
            "runtime must be python312; the local App Engine simulator runs Python 3.12 standard-environment versions only.",
        ));
    }
    if !matches!(env.as_str(), "" | "standard") {
        return Err(wrong(
            "Only the standard environment is supported; env must be standard.",
        ));
    }
    if serving_status.is_empty() {
        serving_status = "SERVING".into();
    }
    if !is_status(&serving_status) {
        return Err(wrong(STATUS));
    }
    let environment = variables(&body)?;
    let deployment = body.get("deployment").copied().ok_or_else(|| {
        wrong("deployment is required: a zip or files manifest of Cloud Storage objects.")
    })?;
    let version = Version {
        service: service.into(),
        id,
        runtime,
        serving_status,
        environment,
        deployment: String::new(),
        code: Vec::new(),
        created: String::new(),
        created_by: call.subject.into(),
    };
    Ok((version, deployment))
}

const STATUS: &str = "servingStatus must be SERVING or STOPPED.";
fn is_status(status: &str) -> bool {
    matches!(status, "SERVING" | "STOPPED")
}

/// A lookup that may find nothing.
fn optional<T>(found: Result<T>) -> Result<Option<T>> {
    match found {
        Ok(found) => Ok(Some(found)),
        Err(Fault::Refused(_)) => Ok(None),
        Err(e) => Err(e),
    }
}

/// Saves a new service. Its first version gets all of its traffic.
fn add_service(state: State<'_>, tx: &Transaction<'_>, id: &str) -> Result<()> {
    if id != "default" && optional(store::service(tx, "default"))?.is_none() {
        return Err(precondition(
            "The first service of an application must be the default service; deploy a default version first.",
        ));
    }
    let services = "SELECT count(*) FROM gcp_appengine_services WHERE project=?";
    if store::count(tx, services, [PROJECT.get()])? >= MOST_SERVICES {
        return Err(exhausted(
            "The local App Engine simulator keeps at most 10 services per application.",
        ));
    }
    tx.execute(
        "INSERT INTO gcp_appengine_services(project, id, shard_by, created) VALUES(?,?,'',?)",
        params![PROJECT, id, state.now()],
    )?;
    Ok(())
}

pub fn create(state: State<'_>, call: &Call<'_>, body: Members<'_>) -> Result<Value> {
    let (mut version, deployment) = read(call, body)?;
    let deployed = deploy::read(deployment, |bucket, object, most| {
        state.read(|db| store::source(db, bucket, object, most))
    })?;
    (version.code, version.deployment) = (deployed.code, deployed.document);
    state.write(|tx| {
        let app = store::application(tx)?;
        let Version { service, id, .. } = &version;
        let is_new = optional(store::service(tx, service))?.is_none();
        if is_new {
            add_service(state, tx, service)?;
        }
        if optional(store::version(tx, service, id))?.is_some() {
            return Err(exists(format!(
                "Version {id} already exists in service {service}."
            )));
        }
        let versions = "SELECT count(*) FROM gcp_appengine_versions WHERE project=?1";
        let all = store::count(tx, versions, [PROJECT.get()])?;
        let of_service = store::count(
            tx,
            &format!("{versions} AND service=?2"),
            params![PROJECT, service],
        )?;
        if of_service >= MOST_OF_SERVICE || all >= MOST {
            return Err(exhausted(
                "The local App Engine simulator keeps at most 20 versions per service and 50 versions per application.",
            ));
        }
        version.created = state.now();
        store::add_version(tx, &version, deployed.files)?;
        if is_new {
            let service = Service {
                id: version.service.clone(),
                shard_by: String::new(),
                shares: Shares::from([(version.id.clone(), UNITS)]),
            };
            store::split(tx, &service)?;
        }
        let shown = resource(&app, &version, true)?;
        changed(state, tx, call, "CreateVersion", &version, shown)
    })
}

fn changed(
    state: State<'_>,
    tx: &Transaction<'_>,
    call: &Call<'_>,
    rpc: &str,
    version: &Version,
    shown: Value,
) -> Result<Value> {
    let Version { service, id, .. } = version;
    let kind = match shown.get("name") {
        Some(_) => "appengine.v1.Version",
        None => "protobuf.Empty",
    };
    state.operation(
        tx,
        call.subject,
        &format!("Versions.{rpc}"),
        &format!("apps/{PROJECT}/services/{service}/versions/{id}"),
        kind,
        shown,
    )
}

pub fn patch(state: State<'_>, call: &Call<'_>, body: Members<'_>) -> Result<Value> {
    let mask = call.mask(&["servingStatus"])?;
    let status = string(&masked(body, "Version", &mask)?, "servingStatus")?;
    if !is_status(&status) {
        return Err(wrong(STATUS));
    }
    state.write(|tx| {
        let (app, mut version) = find(tx, call)?;
        version.serving_status = status;
        tx.execute(
            "UPDATE gcp_appengine_versions SET serving_status=? WHERE project=? AND service=? AND id=?",
            params![version.serving_status, PROJECT, version.service, version.id],
        )?;
        let shown = resource(&app, &version, false)?;
        changed(state, tx, call, "UpdateVersion", &version, shown)
    })
}

pub fn delete(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    state.write(|tx| {
        let (_, version) = find(tx, call)?;
        let Version { service, id, .. } = &version;
        if store::service(tx, service)?.shares.contains_key(id) {
            return Err(precondition(format!(
                "Version {id} of service {service} receives traffic and cannot be deleted. Move its traffic to another version first, or delete the service."
            )));
        }
        tx.execute(
            "DELETE FROM gcp_appengine_versions WHERE project=? AND service=? AND id=?",
            params![PROJECT, service, id],
        )?;
        changed(state, tx, call, "DeleteVersion", &version, json!({}))
    })
}
