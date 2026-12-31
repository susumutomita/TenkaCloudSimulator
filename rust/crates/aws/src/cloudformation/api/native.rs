// SPDX-License-Identifier: MIT
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.
use super::*;

impl From<crate::apigateway::Error> for Error {
    fn from(e: crate::apigateway::Error) -> Self {
        service(e.0, e.1)
    }
}
impl From<crate::lambda::Error> for Error {
    fn from(e: crate::lambda::Error) -> Self {
        service(e.0, e.1)
    }
}

// Go returns ordinary errors for malformed tags, variables and method bindings
// at mutation time. These become InternalFailure at the CFN Query boundary.
fn tags(value: &Value) -> Result<BTreeMap<String, String>> {
    let mut result = BTreeMap::new();
    if !value.is_null() {
        for raw in value.as_array().ok_or_else(internal)? {
            let key = field(raw, "Key");
            let value = raw["Value"].as_str().ok_or_else(internal)?;
            if key.is_empty()
                || raw.as_object().is_none_or(|m| m.len() != 2)
                || result.insert(key.into(), value.into()).is_some()
            {
                return Err(internal());
            }
        }
    }
    Ok(result)
}
fn variables(value: &Value) -> Result<BTreeMap<String, String>> {
    if value.is_null() {
        return Ok(BTreeMap::new());
    }
    value
        .as_object()
        .ok_or_else(internal)?
        .iter()
        .map(|(key, v)| Ok((key.clone(), v.as_str().ok_or_else(internal)?.into())))
        .collect()
}
fn bindings(p: &Value) -> Result<BTreeMap<String, bool>> {
    let mut result = BTreeMap::new();
    if let Some(v) = p.get("RequestParameters") {
        for (key, b) in v.as_object().ok_or_else(internal)? {
            if b != true && b != "true" {
                return Err(internal());
            }
            result.insert(key.clone(), true);
        }
    }
    Ok(result)
}

fn claim(tx: &Transaction<'_>, record: &Record, r: &Resource) -> Result<()> {
    if !matches!(r.kind.as_str(), REST | PERMISSION | URL)
        && !record.resources.iter().any(|parent| {
            parent.kind == REST && parent.physical_id == field(&r.properties, "RestApiId")
        })
    {
        return Err(internal());
    }
    tx.execute(
        "INSERT INTO aws_cfn_ownership VALUES(?,?,?,?)",
        params![record.region, r.kind, r.physical_id, record.id],
    )
    .map_err(|e| {
        if e.sqlite_error_code() == Some(rusqlite::ErrorCode::ConstraintViolation) {
            Error(
                "AlreadyExistsException",
                "Resource belongs to an existing stack, including drifted resources.".into(),
            )
        } else {
            internal()
        }
    })?;
    Ok(())
}

pub(in crate::cloudformation) fn create(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &Record,
    r: &Resource,
) -> Result<()> {
    claim(tx, record, r)?;
    let region = &record.region;
    let p = &r.properties;
    let id = &r.physical_id;
    let api = field(p, "RestApiId");
    match r.kind.as_str() {
        REST => {
            gateway::create_api(
                tx,
                host,
                region,
                field(p, "Name"),
                field(p, "Description"),
                &tags(&p["Tags"])?,
                id,
                &root(&record.id, &r.logical_id),
            )?;
        }
        RESOURCE => {
            gateway::create_resource(
                tx,
                host,
                region,
                api,
                field(p, "ParentId"),
                field(p, "PathPart"),
                id,
            )?;
        }
        METHOD => {
            let resource = field(p, "ResourceId");
            let verb = field(p, "HttpMethod");
            gateway::put_method(tx, region, api, resource, verb, &bindings(p)?)?;
            gateway::put_integration(
                tx,
                region,
                api,
                resource,
                verb,
                field(&p["Integration"], "Uri"),
            )?;
        }
        DEPLOYMENT => {
            gateway::create_deployment(tx, host, region, api, field(p, "Description"), id)?;
        }
        STAGE => {
            gateway::create_stage(
                tx,
                host,
                region,
                api,
                field(p, "StageName"),
                field(p, "DeploymentId"),
                &variables(&p["Variables"])?,
            )?;
        }
        PERMISSION => {
            policy::add_tx(
                tx,
                host,
                region,
                function(region, field(p, "FunctionName")),
                id,
                &compile::grant(p)?,
                "",
            )?;
        }
        URL => {
            url::create(
                tx,
                host,
                region,
                function(region, id),
                &url_id(&record.id, &r.logical_id),
            )?;
        }
        _ => return Err(internal()),
    }
    Ok(())
}

pub(in crate::cloudformation) fn remove(
    tx: &Transaction<'_>,
    host: &dyn Host,
    record: &Record,
    r: &Resource,
) -> Result<()> {
    let region = &record.region;
    let p = &r.properties;
    let id = &r.physical_id;
    let api = field(p, "RestApiId");
    if !matches!(r.kind.as_str(), PERMISSION | URL) {
        let parent = if r.kind == REST { id } else { api };
        if let Err(e) = gateway::api(tx, region, parent) {
            return if missing(e.0) { Ok(()) } else { Err(e.into()) };
        }
    }
    match r.kind.as_str() {
        REST => gateway::delete_api(tx, region, id)?,
        STAGE => {
            tx.execute(
                "DELETE FROM aws_apigateway_stages WHERE region=? AND api_id=? AND name=?",
                params![region, api, field(p, "StageName")],
            )?;
        }
        DEPLOYMENT => {
            tx.execute(
                "DELETE FROM aws_apigateway_deployments WHERE region=? AND api_id=? AND id=?",
                params![region, api, id],
            )?;
        }
        RESOURCE => {
            tx.execute(
                "DELETE FROM aws_apigateway_resources WHERE region=? AND api_id=? AND id=?",
                params![region, api, id],
            )?;
        }
        METHOD => {
            let mut resource = match gateway::resource(tx, region, api, field(p, "ResourceId")) {
                Ok(item) => item,
                Err(e) if missing(e.0) => return Ok(()),
                Err(e) => return Err(e.into()),
            };
            resource.resource_methods.remove(field(p, "HttpMethod"));
            tx.execute("UPDATE aws_apigateway_resources SET document=? WHERE region=? AND api_id=? AND id=?",params![encode(&resource),region,api,resource.id])?;
        }
        PERMISSION => {
            if let Err(e) = policy::remove_tx(
                tx,
                host,
                region,
                function(region, field(p, "FunctionName")),
                id,
                "",
            ) && !missing(e.0)
            {
                return Err(e.into());
            }
        }
        URL => {
            tx.execute(
                "DELETE FROM aws_lambda_urls WHERE region=? AND function_name=?",
                params![region, function(region, id)],
            )?;
        }
        _ => return Err(internal()),
    }
    Ok(())
}
