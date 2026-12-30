// SPDX-License-Identifier: MIT
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.
//! REST API management. The caller authenticates the connection and checks
//! the region. Each operation checks IAM against its own management ARN.
mod input;
#[cfg(test)]
mod tests;
use super::{Error, Result, store};
use crate::{parameters::wire::encode, sdk::Verified};
use http::{HeaderValue, Request, Response};
use rusqlite::{Connection, Transaction};
use serde::Serialize;
use std::collections::BTreeMap;
use tenka_sim_core::{
    Host,
    policy::{ADMINISTRATOR, Decision, Identities},
};
type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;

fn bad(message: &str) -> Error {
    Error("BadRequestException", message.into())
}
fn internal() -> Error {
    Error(
        "InternalServerErrorException",
        "Local REST API operation failed.".into(),
    )
}
fn json(status: u16, value: &impl Serialize) -> Reply {
    let mut body = encode(value).into_bytes();
    body.push(b'\n');
    Response::builder()
        .status(status)
        .header("content-type", "application/json")
        .body(body)
        .expect("static REST status and header")
}
fn deleted() -> Reply {
    Response::builder()
        .status(202)
        .header("content-type", "application/json")
        .body(vec![])
        .expect("static REST status and header")
}
pub(super) fn error(Error(code, message): Error) -> Reply {
    let status = match code {
        "BadRequestException" => 400,
        "NotFoundException" => 404,
        "ConflictException" => 409,
        "LimitExceededException" => 429,
        "AccessDeniedException" | "MissingAuthenticationTokenException" => 403,
        "BadGatewayException" => 502,
        "NotImplementedException" => 501,
        _ => 500,
    };
    let mut response = json(status, &serde_json::json!({"message":message}));
    response
        .headers_mut()
        .insert("x-amzn-errortype", HeaderValue::from_static(code));
    response
}

pub(super) fn handle(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    bound: bool,
    region: &str,
    r: &Input,
) -> Reply {
    let mut decision = None;
    let mut response = authorized(db, host, principal, bound, region, r, &mut decision)
        .unwrap_or_else(|e| {
            let oversized = e.0 == "BadRequestException" && e.1 == input::OVERSIZED;
            let mut reply = error(e);
            if oversized && r.version() == http::Version::HTTP_11 {
                reply
                    .headers_mut()
                    .insert("connection", HeaderValue::from_static("close"));
            }
            reply
        });
    if let Some(decision) = decision {
        response.headers_mut().insert(
            "x-simulator-iam-decision",
            HeaderValue::from_static(decision),
        );
    }
    response
}

fn authorized(
    db: &mut Connection,
    host: &dyn Host,
    principal: &str,
    bound: bool,
    region: &str,
    r: &Input,
    header: &mut Option<&'static str>,
) -> Result<Reply> {
    let tx = db.transaction()?;
    let verified = r.extensions().get::<Verified>();
    let snapshot = if let Some(role) = verified.and_then(Verified::role) {
        role.snapshot(&tx)
            .filter(|_| role.name() == principal && role.expires() > host.unix_millis())
            .ok_or_else(internal)?
    } else {
        Identities::snapshot_in(
            &tx,
            if principal.is_empty() {
                ADMINISTRATOR
            } else {
                principal
            },
        )
        .map_err(|_| internal())?
    };
    let path = percent_encoding::percent_decode_str(r.uri().path()).decode_utf8_lossy();
    let Some(rest) = path
        .strip_prefix("/restapis")
        .filter(|v| v.is_empty() || v.starts_with('/'))
    else {
        return Err(Error(
            "NotImplementedException",
            "Unsupported REST API management path.".into(),
        ));
    };
    let action = format!("apigateway:{}", r.method());
    let resource = format!("arn:aws:apigateway:{region}::{path}");
    let decision = if bound {
        Decision::ImplicitDeny
    } else if let Some(session) = verified.and_then(Verified::role) {
        let values = BTreeMap::from([("aws:userid".into(), session.user_id().into())]);
        snapshot.decision_known(&action, &resource, &values, &[])
    } else {
        snapshot.decision(&action, &resource)
    };
    *header = Some(decision.as_str());
    if decision != Decision::Allowed {
        return Err(Error(
            "AccessDeniedException",
            "Management action is denied.".into(),
        ));
    }
    let parts: Vec<_> = rest.split('/').skip(1).take(7).collect();
    let reply = dispatch(&tx, host, region, r, &parts)?;
    tx.commit()?;
    Ok(reply)
}

#[derive(Serialize)]
struct Page<'a, T> {
    item: &'a [T],
    #[serde(skip_serializing_if = "Option::is_none")]
    position: Option<&'a str>,
}
fn page<T: Serialize>(items: &[T], limit: usize, id: impl Fn(&T) -> &str) -> Reply {
    let position = (items.len() > limit).then(|| id(&items[limit - 1]));
    json(
        200,
        &Page {
            item: &items[..items.len().min(limit)],
            position,
        },
    )
}

fn dispatch(
    tx: &Transaction<'_>,
    host: &dyn Host,
    region: &str,
    r: &Input,
    parts: &[&str],
) -> Result<Reply> {
    let method = r.method().as_str();
    let list = method == "GET" && matches!(parts, [] | [_, "resources"]);
    let (limit, position) = input::query(r.uri().query().unwrap_or_default(), list)?;
    let body = |allowed: &[&str]| input::decode(r.body(), allowed);
    match (method, parts) {
        ("POST", []) => {
            let form = body(&["name", "description", "tags", "endpointConfiguration"])?;
            if form.types != ["REGIONAL"] {
                return Err(bad("Only explicit REGIONAL APIs are supported."));
            }
            let api = store::create_api(
                tx,
                host,
                region,
                form.get("name"),
                form.get("description"),
                &form.strings,
                "",
                "",
            )?;
            Ok(json(201, &api))
        }
        ("GET", []) => Ok(page(
            &store::apis(tx, region, &position, limit + 1)?,
            limit,
            |api| &api.id,
        )),
        ("GET", [api]) => Ok(json(200, &store::api(tx, region, api)?)),
        ("DELETE", [api]) => {
            store::delete_api(tx, region, api)?;
            Ok(deleted())
        }
        ("GET", [api, "resources"]) => Ok(page(
            &store::resources(tx, region, api, &position, limit + 1)?,
            limit,
            |resource| &resource.id,
        )),
        ("POST", [api, "resources", id]) => {
            let form = body(&["pathPart"])?;
            Ok(json(
                201,
                &store::create_resource(tx, host, region, api, id, form.get("pathPart"), "")?,
            ))
        }
        ("GET", [api, "resources", id]) => Ok(json(200, &store::resource(tx, region, api, id)?)),
        ("DELETE", [api, "resources", id]) => {
            store::delete_resource(tx, region, api, id)?;
            Ok(deleted())
        }
        ("PUT", [api, "resources", id, "methods", verb]) => {
            let form = body(&["authorizationType", "apiKeyRequired", "requestParameters"])?;
            if form.get("authorizationType") != "NONE" || form.key_required {
                return Err(bad("Only NONE methods without API keys are supported."));
            }
            Ok(json(
                201,
                &store::put_method(tx, region, api, id, verb, &form.parameters)?,
            ))
        }
        ("GET", [api, "resources", id, "methods", verb]) => {
            let resource = store::resource(tx, region, api, id)?;
            let method = resource
                .resource_methods
                .get(*verb)
                .ok_or_else(|| Error("NotFoundException", "Method does not exist.".into()))?;
            Ok(json(200, method))
        }
        ("PUT", [api, "resources", id, "methods", verb, "integration"]) => {
            let form = body(&["type", "httpMethod", "uri"])?;
            if form.get("type") != "AWS_PROXY" || form.get("httpMethod") != "POST" {
                return Err(bad(
                    "Only Lambda AWS_PROXY POST integrations are supported.",
                ));
            }
            Ok(json(
                201,
                &store::put_integration(tx, region, api, id, verb, form.get("uri"))?,
            ))
        }
        ("POST", [api, "deployments"]) => {
            let form = body(&["description"])?;
            Ok(json(
                201,
                &store::create_deployment(tx, host, region, api, form.get("description"), "")?,
            ))
        }
        ("GET", [api, "deployments", id]) => {
            Ok(json(200, &store::deployment(tx, region, api, id)?.0))
        }
        ("POST", [api, "stages"]) => {
            let form = body(&["stageName", "deploymentId", "variables"])?;
            Ok(json(
                201,
                &store::create_stage(
                    tx,
                    host,
                    region,
                    api,
                    form.get("stageName"),
                    form.get("deploymentId"),
                    &form.strings,
                )?,
            ))
        }
        ("GET", [api, "stages", name]) => Ok(json(200, &store::stage(tx, region, api, name)?)),
        ("DELETE", [api, "stages", name]) => {
            store::delete_stage(tx, region, api, name)?;
            Ok(deleted())
        }
        _ => Err(Error(
            "NotImplementedException",
            "This REST API operation is not implemented.".into(),
        )),
    }
}
