// SPDX-License-Identifier: MIT
// Historical notice retained for earlier, replaced Kumo adaptations:
// Copyright (c) 2025 sivchari
// Original permission and historical provenance: third_party/KUMO-LICENSE.txt
// and the corresponding third_party/kumo-*.json record.
use super::*;

fn validate(kind: &str, p: &Value) -> Result<()> {
    let allowed: &[&str] = match kind {
        REST => &["Name", "Description", "EndpointConfiguration", "Tags"],
        RESOURCE => &["RestApiId", "ParentId", "PathPart"],
        METHOD => &[
            "RestApiId",
            "ResourceId",
            "HttpMethod",
            "AuthorizationType",
            "ApiKeyRequired",
            "RequestParameters",
            "Integration",
        ],
        DEPLOYMENT => &["RestApiId", "Description"],
        STAGE => &["RestApiId", "DeploymentId", "StageName", "Variables"],
        PERMISSION => &[
            "FunctionName",
            "Action",
            "Principal",
            "SourceArn",
            "FunctionUrlAuthType",
            "InvokedViaFunctionUrl",
        ],
        URL => &["TargetFunctionArn", "AuthType", "InvokeMode"],
        _ => {
            return Err(Error::validation(format!(
                "unsupported resource type {kind}"
            )));
        }
    };
    for key in p.as_object().into_iter().flat_map(|m| m.keys()) {
        if !allowed.contains(&key.as_str()) {
            return Err(Error::validation(format!(
                "unsupported {kind} property {key}"
            )));
        }
    }
    if p.get("Description").is_some_and(|v| !v.is_string()) {
        return Err(Error::validation("Description must be a string"));
    }
    Ok(())
}

fn method(p: &Value) -> Result<String> {
    let verb = field(p, "HttpMethod");
    if p["AuthorizationType"] != "NONE" || !gateway::http_method(verb) {
        return Err(Error::validation("only NONE API methods are supported"));
    }
    if p.get("ApiKeyRequired")
        .is_some_and(|v| v != false && v != "false")
    {
        return Err(Error::validation("API keys unsupported"));
    }
    let i = &p["Integration"];
    for key in i.as_object().into_iter().flat_map(|m| m.keys()) {
        if !matches!(
            key.as_str(),
            "Type" | "IntegrationHttpMethod" | "Uri" | "RequestParameters"
        ) {
            return Err(Error::validation(format!(
                "unsupported integration property {key}"
            )));
        }
    }
    if let Some(raw) = i.get("RequestParameters") {
        if raw != &serde_json::json!({"integration.request.path.proxy":"method.request.path.proxy"})
        {
            return Err(Error::validation("unsupported integration request binding"));
        }
        let binding = &p["RequestParameters"]["method.request.path.proxy"];
        if binding != true && binding != "true" {
            return Err(Error::validation(
                "integration proxy binding requires declared method parameter",
            ));
        }
    }
    if i["Type"] != "AWS_PROXY" || i["IntegrationHttpMethod"] != "POST" {
        return Err(Error::validation(
            "only POST AWS_PROXY integration supported",
        ));
    }
    Ok(format!(
        "{}/{}/{verb}",
        field(p, "RestApiId"),
        field(p, "ResourceId")
    ))
}

pub(super) fn grant(p: &Value) -> Result<policy::Grant> {
    let mut grant = policy::Grant {
        principal: field(p, "Principal").into(),
        action: field(p, "Action").into(),
        source_arn: field(p, "SourceArn").into(),
        function_url_auth_type: field(p, "FunctionUrlAuthType").into(),
        ..Default::default()
    };
    for (key, value) in p.as_object().into_iter().flatten() {
        if key == "InvokedViaFunctionUrl" {
            grant.invoked_via_function_url = value == true || value == "true";
            if !grant.invoked_via_function_url && value != false && value != "false" {
                return Err(internal());
            }
        } else if !value.is_string() {
            return Err(internal());
        }
    }
    Ok(grant)
}

pub(in crate::cloudformation) fn compile(
    record: &Record,
    key: &str,
    kind: &str,
    p: &Value,
    attrs: &mut BTreeMap<String, String>,
) -> Result<String> {
    validate(kind, p)?;
    let region = &record.region;
    let stack = &record.id;
    let id = generated(stack, key, 10);
    match kind {
        REST => {
            if p["EndpointConfiguration"] != serde_json::json!({"Types":["REGIONAL"]}) {
                return Err(Error::validation(
                    "only explicit REGIONAL REST APIs are supported",
                ));
            }
            attrs.insert(format!("{key}.RootResourceId"), root(stack, key));
        }
        RESOURCE => {
            if field(p, "RestApiId").is_empty()
                || field(p, "ParentId").is_empty()
                || !gateway::path_part(field(p, "PathPart"))
            {
                return Err(Error::validation("invalid API resource properties"));
            }
        }
        METHOD => return method(p),
        STAGE => {
            let stage = field(p, "StageName");
            if !gateway::stage_name(stage) {
                return Err(Error::validation("invalid stage name"));
            }
            return Ok(format!("{}/{stage}", field(p, "RestApiId")));
        }
        PERMISSION => {
            let name = function(region, field(p, "FunctionName"));
            if !tenka_sim_rules::lambda::name(name)
                || !grant(p).is_ok_and(|g| g.statement(region, name, &id).is_ok())
            {
                return Err(Error::validation("unsupported Lambda permission"));
            }
        }
        URL => {
            let name = function(region, field(p, "TargetFunctionArn"));
            if !tenka_sim_rules::lambda::name(name)
                || !(p["InvokeMode"].is_null() || p["InvokeMode"].is_string())
            {
                return Err(Error::validation(
                    "a function URL needs the unqualified name or ARN of a local function, and text properties",
                ));
            }
            url::check(field(p, "AuthType"), field(p, "InvokeMode"))
                .map_err(|e| Error::validation(e.1))?;
            let arn = arn(region, name);
            attrs.insert(format!("{key}.FunctionArn"), arn.clone());
            attrs.insert(
                format!("{key}.FunctionUrl"),
                format!("https://{}.lambda-url.{region}.on.aws/", url_id(stack, key)),
            );
            return Ok(arn);
        }
        _ => {}
    }
    Ok(id)
}
