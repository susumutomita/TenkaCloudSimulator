//! The services and the split of their traffic.
use super::{
    admin::{Call, Members, masked, object, text},
    store::{self, Service, State},
};
use crate::PROJECT;
use crate::front::{Result, precondition, wrong};
use rusqlite::params;
use serde_json::{Map, Value, json, value::RawValue};
use std::collections::BTreeMap;
use tenka_sim_rules::gcp::appengine::traffic::{self, Shares, UNITS};

fn resource(service: &Service) -> Value {
    let shares: Map<String, Value> = service
        .shares
        .iter()
        .map(|(version, share)| (version.clone(), fraction(*share)))
        .collect();
    let mut split = json!({"allocations":shares});
    if !service.shard_by.is_empty() {
        split["shardBy"] = service.shard_by.as_str().into();
    }
    json!({"name":format!("apps/{PROJECT}/services/{}", service.id),"id":service.id,"split":split})
}

/// A share as a part of 1, without decimals when it is all.
fn fraction(share: i64) -> Value {
    if share % UNITS == 0 {
        (share / UNITS).into()
    } else {
        (share as f64 / UNITS as f64).into()
    }
}

pub fn list(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    let page = call.page()?;
    let mut found = state.read(|db| {
        store::application(db)?;
        store::services(db)
    })?;
    found.retain(|service| page.wants(&service.id));
    Ok(page.reply("services", found, |s| s.id.clone(), resource))
}

pub fn get(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    state.read(|db| {
        store::application(db)?;
        Ok(resource(&store::service(db, call.id("servicesId"))?))
    })
}

fn read_split(raw: &RawValue) -> Result<(String, Shares)> {
    let split: Members<'_> =
        object(raw.get()).ok_or_else(|| wrong("split must be a TrafficSplit object."))?;
    let (mut by, mut fractions) = (String::new(), BTreeMap::new());
    for (name, value) in split {
        match name.as_str() {
            "shardBy" => {
                by = text(value).ok_or_else(|| wrong("split.shardBy must be a string."))?;
            }
            "allocations" => {
                let given: Option<BTreeMap<String, Option<f64>>> =
                    serde_json::from_str(value.get())
                        .map_err(|_| wrong("split.allocations must map version IDs to numbers."))?;
                fractions = given
                    .unwrap_or_default()
                    .into_iter()
                    .map(|(version, fraction)| (version, fraction.unwrap_or_default()))
                    .collect();
            }
            _ => return Err(wrong(format!("Unknown field split.{name}."))),
        }
    }
    let by = traffic::sharding(&by).map_err(wrong)?;
    let shares = traffic::shares(by, &fractions).map_err(wrong)?;
    Ok((by.into(), shares))
}

pub fn patch(state: State<'_>, call: &Call<'_>, body: Members<'_>) -> Result<Value> {
    if call.parameter("migrateTraffic") == "true" {
        return Err(wrong(
            "Gradual traffic migration (migrateTraffic=true) is not supported by the local App Engine simulator; traffic moves immediately.",
        ));
    }
    let mask = call.mask(&["split"])?;
    let body = masked(body, "Service", &mask)?;
    let raw = body
        .get("split")
        .ok_or_else(|| wrong("The update mask names split, but the request has no split."))?;
    let (shard_by, shares) = read_split(raw)?;
    let id = call.id("servicesId");
    state.write(|tx| {
        store::application(tx)?;
        let mut service = store::service(tx, id)?;
        for version in shares.keys() {
            let found = store::count(
                tx,
                "SELECT count(*) FROM gcp_appengine_versions WHERE project=? AND service=? AND id=?",
                params![PROJECT, id, version],
            )?;
            if found == 0 {
                return Err(wrong(format!(
                    "Version {version} does not exist in service {id}."
                )));
            }
        }
        (service.shard_by, service.shares) = (shard_by, shares);
        store::split(tx, &service)?;
        state.operation(
            tx,
            call.subject,
            "Services.UpdateService",
            &format!("apps/{PROJECT}/services/{id}"),
            "appengine.v1.Service",
            resource(&service),
        )
    })
}

pub fn delete(state: State<'_>, call: &Call<'_>) -> Result<Value> {
    let id = call.id("servicesId");
    state.write(|tx| {
        store::application(tx)?;
        store::service(tx, id)?;
        if id == "default" {
            return Err(precondition(
                "The default service cannot be deleted. Delete other services, or deploy a new default version instead.",
            ));
        }
        for sql in [
            "DELETE FROM gcp_appengine_allocations WHERE project=? AND service=?",
            "DELETE FROM gcp_appengine_versions WHERE project=? AND service=?",
            "DELETE FROM gcp_appengine_services WHERE project=? AND id=?",
        ] {
            tx.execute(sql, params![PROJECT, id])?;
        }
        state.operation(
            tx,
            call.subject,
            "Services.DeleteService",
            &format!("apps/{PROJECT}/services/{id}"),
            "protobuf.Empty",
            json!({}),
        )
    })
}
