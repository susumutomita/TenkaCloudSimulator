// SPDX-License-Identifier: MIT
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.
//! CloudFormation-managed API Gateway resources and Lambda URL grants.
use super::{
    Error, Result, internal,
    records::{Record, Resource},
    store::authorize,
};
use crate::{
    apigateway::store as gateway,
    lambda::{policy, store::arn, url},
    parameters::wire::encode,
    sdk::digest_text,
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::Value;
use std::collections::BTreeMap;
use tenka_sim_core::{Host, policy::Snapshot};

mod compile;
mod fingerprint;
mod native;
#[cfg(test)]
mod tests;
pub(super) use compile::compile;
pub(super) use fingerprint::{check, save};
pub(super) use native::{create, remove};

const REST: &str = "AWS::ApiGateway::RestApi";
const RESOURCE: &str = "AWS::ApiGateway::Resource";
const METHOD: &str = "AWS::ApiGateway::Method";
const DEPLOYMENT: &str = "AWS::ApiGateway::Deployment";
const STAGE: &str = "AWS::ApiGateway::Stage";
const PERMISSION: &str = "AWS::Lambda::Permission";
const URL: &str = "AWS::Lambda::Url";

pub(super) fn kind(name: &str) -> bool {
    name.starts_with("AWS::ApiGateway::") || matches!(name, PERMISSION | URL)
}
fn field<'a>(p: &'a Value, k: &str) -> &'a str {
    p[k].as_str().unwrap_or_default()
}
fn function<'a>(region: &str, name: &'a str) -> &'a str {
    name.strip_prefix(&arn(region, "")).unwrap_or(name)
}
fn generated(stack: &str, logical: &str, len: usize) -> String {
    digest_text(format!("{stack}\0{logical}").as_bytes())[..len].into()
}
fn root(stack: &str, key: &str) -> String {
    generated(stack, &format!("{key}/root"), 10)
}
fn url_id(stack: &str, key: &str) -> String {
    generated(stack, &format!("{key}/url"), 32)
}

pub(super) fn permissions(
    policy: &Snapshot,
    record: &Record,
    r: &Resource,
    deleting: bool,
) -> Result<()> {
    let region = &record.region;
    let p = &r.properties;
    let api = field(p, "RestApiId");
    let id = r.physical_id.as_str();
    let path = match r.kind.as_str() {
        PERMISSION => {
            return authorize(
                policy,
                if deleting {
                    "lambda:RemovePermission"
                } else {
                    "lambda:AddPermission"
                },
                &arn(region, function(region, field(p, "FunctionName"))),
            );
        }
        URL => {
            return authorize(
                policy,
                if deleting {
                    "lambda:DeleteFunctionUrlConfig"
                } else {
                    "lambda:CreateFunctionUrlConfig"
                },
                id,
            );
        }
        REST if deleting => format!("/{id}"),
        REST => String::new(),
        RESOURCE => format!(
            "/{api}/resources/{}",
            if deleting { id } else { field(p, "ParentId") }
        ),
        METHOD => format!(
            "/{api}/resources/{}/methods/{}",
            field(p, "ResourceId"),
            field(p, "HttpMethod")
        ),
        DEPLOYMENT if deleting => format!("/{api}/deployments/{id}"),
        DEPLOYMENT => format!("/{api}/deployments"),
        STAGE if deleting => format!("/{api}/stages/{}", field(p, "StageName")),
        STAGE => format!("/{api}/stages"),
        _ => return Err(Error::validation("Unsupported stored stack resource type.")),
    };
    let arn = format!("arn:aws:apigateway:{region}::/restapis{path}");
    let action = if deleting {
        "apigateway:DELETE"
    } else if r.kind == METHOD {
        authorize(policy, "apigateway:PUT", &format!("{arn}/integration"))?;
        "apigateway:PUT"
    } else {
        "apigateway:POST"
    };
    authorize(policy, action, &arn)
}

fn service(code: &'static str, message: String) -> Error {
    if matches!(code, "ServiceException" | "InternalServerErrorException") {
        internal()
    } else {
        Error(code, message)
    }
}
fn missing(code: &str) -> bool {
    matches!(code, "NotFoundException" | "ResourceNotFoundException")
}
