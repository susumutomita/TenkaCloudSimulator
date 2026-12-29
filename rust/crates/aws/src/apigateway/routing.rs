// SPDX-License-Identifier: MIT
// Historical notice for the replaced Kumo adaptations: Copyright (c) 2025 sivchari.
// See third_party/KUMO-LICENSE.txt and third_party/kumo-apigateway.json.
//! Select a deployed REST method and project the call into a Lambda proxy event.
use super::{
    Error, Result,
    store::{self, Api, Method, Resource, Stage},
};
use http::Request;
use percent_encoding::percent_decode_str;
use rusqlite::Connection;
use tenka_sim_rules::{
    apigateway::{self as rules, path},
    aws::MAX_QUERY_FIELDS,
};
mod event;
mod response;
pub(crate) use event::event;
pub(crate) use response::response;
#[cfg(test)]
mod tests;

type Input = Request<Vec<u8>>;

#[derive(Debug)]
pub(crate) enum Endpoint {
    Control(String),
    Invoke(Target),
}

#[derive(Debug)]
pub(crate) struct Target {
    pub region: String,
    pub api: String,
    pub stage: String,
    pub path: String,
}

pub(crate) struct Route {
    pub api: Api,
    pub stage: Stage,
    pub resource: Resource,
    pub method: Method,
    pub path_parameters: path::Parameters,
}

fn failure(e: rules::Failure) -> Error {
    Error(e.0, e.1.into())
}
fn field<'a>(request: &'a Input, name: &str) -> &'a str {
    request.headers().get(name).map_or("", |v| {
        std::str::from_utf8(v.as_bytes()).unwrap_or("\u{fffd}")
    })
}
pub(crate) fn matches(request: &Input) -> bool {
    rules::matches(
        field(request, "x-simulator-service"),
        &percent_decode_str(request.uri().path()).decode_utf8_lossy(),
        field(request, "authorization"),
    )
}

fn query_pair(s: &str) -> Option<(&str, &str)> {
    if s.contains(';')
        || s.match_indices('%').any(|(i, _)| {
            !s.as_bytes()
                .get(i + 1..i + 3)
                .is_some_and(|v| v.iter().all(u8::is_ascii_hexdigit))
        })
    {
        return None;
    }
    Some(s.split_once('=').unwrap_or((s, "")))
}
fn too_many(raw: &str) -> bool {
    raw.match_indices('&').nth(MAX_QUERY_FIELDS - 1).is_some()
}

// URL.Query ignores malformed fields. The Lambda event builder below
// checks the full query and rejects any malformed pair.
fn presigned(raw: &str) -> bool {
    !too_many(raw)
        && raw.split('&').filter_map(query_pair).any(|(key, _)| {
            matches!(
                percent_decode_str(key).decode_utf8_lossy().as_ref(),
                "X-Amz-Credential" | "X-Amz-Algorithm" | "X-Amz-Security-Token"
            )
        })
}
pub(crate) fn endpoint(r: &Input) -> Result<Endpoint> {
    let scope = rules::Scope {
        region: field(r, "x-simulator-region"),
        service: field(r, "x-simulator-service"),
        authorization: field(r, "authorization"),
        presigned: presigned(r.uri().query().unwrap_or_default()),
        session_or_target: !field(r, "x-amz-security-token").is_empty()
            || !field(r, "x-amz-target").is_empty(),
    };
    let decoded = percent_decode_str(r.uri().path()).decode_utf8_lossy();
    let Some(rest) = decoded.strip_prefix(rules::PREFIX) else {
        return Ok(Endpoint::Control(
            scope.region("apigateway", "").map_err(failure)?.into(),
        ));
    };
    let selected =
        rules::invocation(&scope, rest, r.method().as_str(), r.body().len()).map_err(failure)?;
    Ok(Endpoint::Invoke(Target {
        region: selected.region.into(),
        api: selected.api.into(),
        stage: selected.stage.into(),
        path: format!("/{}", selected.suffix),
    }))
}

pub(crate) fn resolve(db: &Connection, t: &Target, method: &str) -> Result<Route> {
    if !rules::http_method(method) || method == "ANY" || !rules::stage_name(&t.stage) {
        return Err(failure(rules::bad(
            "Unsupported local REST invocation method or stage.",
        )));
    }
    let api = store::api(db, &t.region, &t.api)?;
    let stage = store::stage(db, &t.region, &t.api, &t.stage)?;
    let (_, snapshot) = store::deployment(db, &t.region, &t.api, &stage.deployment_id)?;
    selected(api, stage, &snapshot, &t.path, method)
}

fn selected(
    api: Api,
    stage: Stage,
    snapshot: &[Resource],
    request: &str,
    method: &str,
) -> Result<Route> {
    let (resource, path_parameters) =
        path::select(request, snapshot.iter().map(|r| (r.path.as_str(), r))).map_err(failure)?;
    let method = path::method(&resource.resource_methods, method, |m| {
        m.method_integration.is_some()
    })
    .map_err(failure)?;
    Ok(Route {
        api,
        stage,
        resource: resource.clone(),
        method: method.clone(),
        path_parameters,
    })
}
