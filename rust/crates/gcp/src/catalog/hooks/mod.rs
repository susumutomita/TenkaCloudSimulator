//! What the official schema cannot say about single methods. The definitions
//! name a hook wherever the review needed one; a hook that is missing here
//! refuses its method, so nothing passes unchecked.
use super::{Failure, Map, Result, call::Call, failure, invalid, store::Row};
use rusqlite::Transaction;
use serde_json::Value;
use std::net::IpAddr;
use tenka_sim_rules::gcp::catalog::network::Range;

mod analytics;
mod compute;
mod developer;
mod directory;
mod lustre;
mod netops;
mod private_connect;
mod storage;

/// A hook answers false for a method that it does not know.
fn known(found: bool, service: &str, method: &str) -> Result<()> {
    if found {
        return Ok(());
    }
    Err(unported(service, method))
}

fn unported(service: &str, method: &str) -> Failure {
    failure(
        "UNIMPLEMENTED",
        format!("Method {service}.{method} is not implemented by the simulator."),
    )
}

/// The constraints of a request body. Some of them fill in an output field.
pub(super) fn check(service: &str, method: &str, body: &mut Map) -> Result<()> {
    let name = method
        .strip_prefix("projects.locations.")
        .or_else(|| method.strip_prefix("projects."))
        .unwrap_or(method);
    let found = match service {
        "compute" => compute::check(name, body)?,
        "managedkafka" | "datastream" | "metastore" | "dataform" | "datafusion" | "looker"
        | "composer" | "dataplex" | "dataproc" => analytics::check(service, name, body)?,
        "alloydb" | "apigateway" | "backupdr" | "file" | "firestore" | "gkebackup" | "lustre"
        | "netapp" | "redis" | "spanner" => storage::check(service, name, body)?,
        "artifactregistry"
        | "cloudbuild"
        | "developerconnect"
        | "osconfig"
        | "securesourcemanager"
        | "vmwareengine" => developer::check(service, name, body)?,
        _ => netops::check(service, name, body)?,
    };
    known(found, service, method)
}

/// The constraints of query parameters: request IDs have to be UUIDs.
pub(super) fn query(service: &str, method: &str, params: &Map) -> Result<()> {
    known(matches!(service, "compute" | "lustre"), service, method)?;
    let Some(id) = params.get("requestId").and_then(Value::as_str) else {
        return Ok(());
    };
    let uuid = id.len() == 36
        && id.bytes().enumerate().all(|(i, b)| match i {
            8 | 13 | 18 | 23 => b == b'-',
            _ => b.is_ascii_hexdigit(),
        });
    if !uuid || id.bytes().all(|b| matches!(b, b'0' | b'-')) {
        return Err(invalid("requestId must be a nonzero UUID."));
    }
    Ok(())
}

/// Whether the stored resource may change as the body wants it.
pub(super) fn transition(call: &Call<'_>, current: &Map) -> Result<()> {
    let found = compute::transition(call.id, current, &call.body)?;
    known(found, call.service.name(), call.id)
}

/// A read-only directory that is not stored.
pub(super) fn read(call: &Call<'_>) -> Result<Value> {
    match (call.service.name(), call.bound.collection.as_str()) {
        ("cloudlocationfinder", "cloudLocations") => directory::cloud_locations(call),
        ("compute", "interconnectLocations" | "interconnectRemoteLocations") => {
            directory::interconnect(call)
        }
        ("lustre", "") => directory::zones(call),
        (service, _) => Err(unported(service, call.id)),
    }
}

/// The resource in a request that wraps it, with its ID or its update mask.
pub(super) fn unwrap(call: &Call<'_>) -> Result<(Map, String)> {
    match (call.service.name(), call.id) {
        ("spanner", "projects.instances.create") => storage::instance(&call.body),
        ("spanner", "projects.instances.patch") => storage::instance_update(&call.body),
        ("spanner", "projects.instances.databases.create") => storage::database(&call.body),
        (service, _) => Err(unported(service, call.id)),
    }
}

/// Check a resource as it is about to be stored against the resources that
/// it names, and fill in the output fields that depend on them.
pub(super) fn fit(
    call: &Call<'_>,
    tx: &Transaction<'_>,
    previous: Option<&Map>,
    document: &mut Map,
) -> Result<()> {
    match (call.service.name(), call.bound.collection.as_str()) {
        ("apigateway", "gateways") => storage::gateway(document),
        ("lustre", "instances") => lustre::fit(tx, previous, document),
        ("compute", "forwardingRules") => private_connect::fit_rule(call, tx, previous, document),
        ("compute", "serviceAttachments") => {
            private_connect::fit_attachment(call, tx, previous, document)
        }
        (service, _) => Err(unported(service, call.id)),
    }
}

/// Refuse a resource that clashes with another one of its collection.
pub(super) fn conflict(call: &Call<'_>, document: &Map, other: &Map) -> Result<()> {
    match (call.service.name(), call.bound.collection.as_str()) {
        ("compute", "subnetworks") => compute::subnetworks_apart(document, other),
        ("compute", "forwardingRules") => private_connect::addresses_apart(document, other),
        ("compute", "serviceAttachments") => private_connect::subnetworks_apart(document, other),
        (service, _) => Err(unported(service, call.id)),
    }
}

/// Bring dependent resources up to date with a stored change. The row of a
/// deleted resource is already gone.
pub(super) fn settle(
    call: &Call<'_>,
    tx: &Transaction<'_>,
    name: &str,
    document: &Map,
) -> Result<()> {
    match (call.service.name(), call.bound.collection.as_str()) {
        ("compute", "forwardingRules") => private_connect::settle_rule(call, tx, document),
        ("compute", "serviceAttachments") => private_connect::settle(call, tx, name),
        (service, _) => Err(unported(service, call.id)),
    }
}

/// Fill in the output fields that other resources hold. A fact is stored
/// once, so its two views cannot differ.
pub(super) fn derive(call: &Call<'_>, tx: &Transaction<'_>, row: &mut Row) -> Result<()> {
    match (call.service.name(), call.bound.collection.as_str()) {
        ("compute", "serviceAttachments") => private_connect::connected(call, tx, row),
        (service, _) => Err(unported(service, call.id)),
    }
}

// The parts that several checks share.

fn text<'a>(body: &'a Map, field: &str) -> &'a str {
    body.get(field).and_then(Value::as_str).unwrap_or_default()
}

fn list<'a>(body: &'a Map, field: &str) -> &'a [Value] {
    body.get(field)
        .and_then(Value::as_array)
        .map(Vec::as_slice)
        .unwrap_or_default()
}

fn object<'a>(body: &'a Map, field: &str) -> Option<&'a Map> {
    body.get(field).and_then(Value::as_object)
}

fn yes(body: &Map, field: &str) -> bool {
    body.get(field) == Some(&Value::Bool(true))
}

/// A number, or a 64-bit one in its text form.
fn number(body: &Map, field: &str) -> Option<i64> {
    match body.get(field)? {
        Value::String(text) => text.parse().ok(),
        other => other.as_i64(),
    }
}

/// The objects of a list with their places. Other items count as empty.
fn objects<'a>(body: &'a Map, field: &str) -> impl Iterator<Item = (usize, &'a Map)> {
    static EMPTY: std::sync::LazyLock<Map> = std::sync::LazyLock::new(Map::new);
    list(body, field)
        .iter()
        .map(|item| item.as_object().unwrap_or_else(|| &*EMPTY))
        .enumerate()
}

fn given(body: &Map, fields: &[&str]) -> usize {
    fields.iter().filter(|f| body.contains_key(**f)).count()
}

fn needs(body: &Map, fields: &[&str]) -> Result<()> {
    for field in fields {
        if body.get(*field).is_none_or(|value| value == "") {
            return Err(invalid(format!("Field '{field}' is required.")));
        }
    }
    Ok(())
}

/// A field whose only other value is its `_UNSPECIFIED` one.
fn specified(body: &Map, field: &str) -> Result<()> {
    let value = text(body, field);
    if value.is_empty() || value.ends_with("_UNSPECIFIED") {
        return Err(invalid(format!("Field '{field}' is required.")));
    }
    Ok(())
}

/// Whether a dotted path leads to a value that passes, inside of lists too.
fn leads(value: &Value, path: &str, test: &dyn Fn(&Value) -> bool) -> bool {
    match value {
        Value::Array(items) => items.iter().any(|item| leads(item, path, test)),
        Value::Object(object) => inside(object, path, test),
        _ => false,
    }
}

fn inside(object: &Map, path: &str, test: &dyn Fn(&Value) -> bool) -> bool {
    match path.split_once('.') {
        None => object.get(path).is_some_and(test),
        Some((head, rest)) => object
            .get(head)
            .is_some_and(|child| leads(child, rest, test)),
    }
}

/// Fields whose effect the simulator does not have.
fn refuse(body: &Map, reason: &str, paths: &[&str]) -> Result<()> {
    for path in paths {
        if inside(body, path, &|_| true) {
            return Err(invalid(format!(
                "Field '{path}' is not supported by the simulator: {reason}"
            )));
        }
    }
    Ok(())
}

/// One value of a field, such as a flag for a lock.
fn refuse_value(body: &Map, path: &str, value: &Value, reason: &str) -> Result<()> {
    if inside(body, path, &|found| found == value) {
        let shown = value
            .as_str()
            .map_or_else(|| value.to_string(), str::to_owned);
        return Err(invalid(format!(
            "Field '{path}' = {shown} is not supported by the simulator: {reason}"
        )));
    }
    Ok(())
}

fn no_tags(body: &Map) -> Result<()> {
    refuse(
        body,
        "Resource Manager tag bindings are not simulated.",
        &["tags"],
    )
}

/// Visit every member of every object with its path and its key.
fn walk(
    value: &Value,
    at: &str,
    visit: &mut dyn FnMut(&str, &str, &Value) -> Result<()>,
) -> Result<()> {
    match value {
        Value::Object(object) => members(object, at, visit),
        Value::Array(items) => {
            for (i, item) in items.iter().enumerate() {
                walk(item, &format!("{at}[{i}]"), visit)?;
            }
            Ok(())
        }
        _ => Ok(()),
    }
}

fn members(
    object: &Map,
    at: &str,
    visit: &mut dyn FnMut(&str, &str, &Value) -> Result<()>,
) -> Result<()> {
    for (key, value) in object {
        let path = if at.is_empty() {
            key.clone()
        } else {
            format!("{at}.{key}")
        };
        visit(&path, key, value)?;
        walk(value, &path, visit)?;
    }
    Ok(())
}

/// Texts in fields that hold credentials. Nothing stores them.
fn no_secrets(body: &Map, names: &[&str]) -> Result<()> {
    members(body, "", &mut |path, key, value| {
        if value.is_string() && names.contains(&key) {
            return Err(invalid(format!(
                "Field '{path}' carries a secret; the simulator never stores credentials."
            )));
        }
        Ok(())
    })
}

/// A CIDR range without bits behind its prefix; with `bare`, also an address.
fn range(field: &str, value: &str, bare: bool) -> Result<Range> {
    if bare && let Ok(address) = value.parse::<IpAddr>() {
        return Ok(Range::host(address));
    }
    Range::parse(value).filter(|r| r.masked()).ok_or_else(|| {
        invalid(format!(
            "Invalid value for field '{field}': '{value}'. Expected a CIDR range such as 10.0.0.0/24."
        ))
    })
}

/// Every hook that the definitions name has its counterpart here.
#[test]
fn no_hook_is_left_out() {
    use super::spec::SERVICES;
    let ported = |result: Result<()>| {
        !matches!(
            result,
            Err(Failure {
                code: "UNIMPLEMENTED",
                ..
            })
        )
    };
    let mut counts = [0; 2];
    for service in SERVICES.values() {
        for (id, bound) in &service.api.bindings {
            if bound.hooks.check.is_some() {
                counts[0] += 1;
                let result = check(service.name(), id, &mut Map::new());
                assert!(ported(result), "{}.{id} has no check", service.name());
            }
            if bound.hooks.transition.is_some() {
                counts[1] += 1;
                let result = compute::transition(id, &Map::new(), &Map::new());
                assert!(!matches!(result, Ok(false)), "{id} has no transition");
            }
        }
    }
    assert_eq!(counts, [139, 10]);
}
