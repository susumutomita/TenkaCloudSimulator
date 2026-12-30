// SPDX-License-Identifier: MIT
// Provider-owned REST state and independently authored AWS JSON projections.
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.

//! Writes run in the caller's transaction so that the API, root and any
//! CloudFormation ownership changes commit together.
use super::{Error, Result};
use crate::parameters::wire::encode;
use rusqlite::{Connection, OptionalExtension, Transaction, params};
use serde::{Deserialize, Serialize, de::DeserializeOwned};
use std::collections::BTreeMap;
use tenka_sim_core::{Host, id::random_hex};
pub(crate) use tenka_sim_rules::apigateway::{http_method, path_part, stage_name};
use tenka_sim_rules::{apigateway::id, aws::REGIONS};

mod deployments;
mod resources;
pub(crate) use deployments::*;
pub(crate) use resources::*;
#[cfg(test)]
mod tests;

// AWS-facing projections below are also the ordered SQLite documents.
// Go writes whole seconds without a fractional part.
fn seconds<S: serde::Serializer>(time: &f64, s: S) -> std::result::Result<S::Ok, S::Error> {
    if time.fract() == 0.0 && time.abs() < 1e21 {
        s.serialize_i128(*time as i128)
    } else {
        s.serialize_f64(*time)
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(crate) struct Api {
    pub id: String,
    pub name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    #[serde(serialize_with = "seconds")]
    pub created_date: f64,
    pub root_resource_id: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub tags: BTreeMap<String, String>,
    pub endpoint_configuration: Endpoint,
}
#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default)]
pub(crate) struct Endpoint {
    pub types: Vec<String>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(crate) struct Resource {
    pub id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub parent_id: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub path_part: String,
    pub path: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub resource_methods: BTreeMap<String, Method>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(crate) struct Method {
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub request_parameters: BTreeMap<String, bool>,
    pub http_method: String,
    pub authorization_type: String,
    pub api_key_required: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub method_integration: Option<Integration>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(crate) struct Integration {
    pub r#type: String,
    pub http_method: String,
    pub uri: String,
    pub timeout_in_millis: i64,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(crate) struct Deployment {
    pub id: String,
    #[serde(serialize_with = "seconds")]
    pub created_date: f64,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
#[serde(default, rename_all = "camelCase")]
pub(crate) struct Stage {
    pub stage_name: String,
    pub deployment_id: String,
    #[serde(serialize_with = "seconds")]
    pub created_date: f64,
    #[serde(serialize_with = "seconds")]
    pub last_updated_date: f64,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub variables: BTreeMap<String, String>,
}

fn internal() -> Error {
    Error(
        "InternalServerErrorException",
        "Local REST API operation failed.".into(),
    )
}
fn bad(msg: &str) -> Error {
    Error("BadRequestException", msg.into())
}
fn missing(msg: &str) -> Error {
    Error("NotFoundException", msg.into())
}
fn conflict(msg: &str) -> Error {
    Error("ConflictException", msg.into())
}
fn limit(msg: &str) -> Error {
    Error("LimitExceededException", msg.into())
}
fn decode<T: DeserializeOwned>(data: &str) -> Result<T> {
    serde_json::from_str(data).map_err(|_| internal())
}

fn one<T: DeserializeOwned>(
    db: &Connection,
    sql: &str,
    args: impl rusqlite::Params,
    absent: &str,
) -> Result<T> {
    let data = db
        .query_row(sql, args, |r| r.get::<_, String>(0))
        .optional()?
        .ok_or_else(|| missing(absent))?;
    decode(&data)
}
fn many<T: DeserializeOwned>(
    db: &Connection,
    sql: &str,
    args: impl rusqlite::Params,
) -> Result<Vec<T>> {
    db.prepare(sql)?
        .query_map(args, |r| r.get::<_, String>(0))?
        .map(|row| decode(&row?))
        .collect()
}

fn random(host: &dyn Host) -> Result<String> {
    random_hex::<16>(host).map_err(|_| internal())
}
fn provisioned(generated: &str, requested: &str, root: bool) -> Result<String> {
    if requested.is_empty() {
        return Ok(generated[..10].into());
    }
    if !id(requested) {
        return Err(bad(if root {
            "Invalid provisioned root identifier."
        } else {
            "Invalid provisioned API identifier."
        }));
    }
    Ok(requested.into())
}
fn timestamp(host: &dyn Host) -> f64 {
    host.unix_millis() as f64 / 1000.0
}

pub(crate) fn api(db: &Connection, region: &str, id: &str) -> Result<Api> {
    let a: Api = one(
        db,
        "SELECT document FROM aws_apigateway_apis WHERE region=? AND id=?",
        [region, id],
        "REST API does not exist in this region.",
    )?;
    if a.id != id || a.root_resource_id.is_empty() || a.endpoint_configuration.types != ["REGIONAL"]
    {
        return Err(internal());
    }
    Ok(a)
}

pub(crate) fn apis(db: &Connection, region: &str, after: &str, limit: usize) -> Result<Vec<Api>> {
    many(
        db,
        "SELECT document FROM aws_apigateway_apis WHERE region=? AND id>? ORDER BY id LIMIT ?",
        params![region, after, limit as i64],
    )
}

#[expect(
    clippy::too_many_arguments,
    reason = "The API and root are allocated together, with separate CloudFormation identifiers."
)]
pub(crate) fn create_api(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    name: &str,
    description: &str,
    tags: &BTreeMap<String, String>,
    id_override: &str,
    root_override: &str,
) -> Result<Api> {
    if !REGIONS.contains(&region)
        || name.trim().is_empty()
        || name.len() > 128
        || description.len() > 1024
        || tags.len() > 50
    {
        return Err(bad(
            "Use the documented regional REST API name, description and tag limits.",
        ));
    }
    for (key, value) in tags {
        if key.is_empty()
            || key.len() > 128
            || value.len() > 256
            || key.get(..4).is_some_and(|k| k.eq_ignore_ascii_case("aws:"))
        {
            return Err(bad("Invalid or reserved API tag."));
        }
    }
    let (generated, root) = (random(host)?, random(host)?);
    let a = Api {
        id: provisioned(&generated, id_override, false)?,
        name: name.into(),
        description: description.into(),
        created_date: timestamp(host),
        root_resource_id: provisioned(&root, root_override, true)?,
        tags: tags.clone(),
        endpoint_configuration: Endpoint {
            types: vec!["REGIONAL".into()],
        },
    };
    let root = Resource {
        id: a.root_resource_id.clone(),
        path: "/".into(),
        ..Default::default()
    };
    let count: i64 = tx.query_row("SELECT count(*) FROM aws_apigateway_apis", [], |r| r.get(0))?;
    if count >= 100 {
        return Err(limit("The local REST API limit is100."));
    }
    tx.execute(
        "INSERT INTO aws_apigateway_apis(region,id,document) VALUES(?,?,?)",
        params![region, a.id, encode(&a)],
    )?;
    tx.execute(
        "INSERT INTO aws_apigateway_resources(region,api_id,id,parent_id,path,document)
        VALUES(?,?,?,NULL,'/',?)",
        params![region, a.id, root.id, encode(&root)],
    )?;
    Ok(a)
}

fn waf_error(err: rusqlite::Error) -> Error {
    if let rusqlite::Error::SqliteFailure(code, message) = &err
        && (code.extended_code.get() == rusqlite::ffi::SQLITE_CONSTRAINT_FOREIGNKEY
            || code.extended_code.get() == rusqlite::ffi::SQLITE_CONSTRAINT_TRIGGER
                && message
                    .as_ref()
                    .is_some_and(|m| m.contains("FOREIGN KEY constraint failed")))
    {
        return conflict("Remove WAF associations before deleting the API or stage.");
    }
    err.into()
}
pub(crate) fn delete_api(tx: &Transaction<'_>, region: &str, id: &str) -> Result<()> {
    api(tx, region, id)?;
    tx.execute(
        "DELETE FROM aws_apigateway_stages WHERE region=? AND api_id=?",
        [region, id],
    )
    .map_err(waf_error)?;
    tx.execute(
        "DELETE FROM aws_apigateway_apis WHERE region=? AND id=?",
        [region, id],
    )?;
    Ok(())
}
