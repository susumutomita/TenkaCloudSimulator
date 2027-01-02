//! The resources that need work by Tenka.
use super::{
    adapt::{is_omittable, states},
    error::{Result, refuse},
    template::Template,
    types::*,
    value::{Fields, attribute_of, is_absent, string},
    web_acl::WAF_ID,
};
use std::collections::BTreeSet;
use tenka_sim_rules::cfn::{Object, Value};

pub(super) const SOFTWARE_TOKEN: &str = "SOFTWARE_TOKEN_MFA";

const URL_PROPERTIES: [&str; 5] = [
    "AuthType",
    "Cors",
    "InvokeMode",
    "Qualifier",
    "TargetFunctionArn",
];
const LOGGING_PROPERTIES: [&str; 4] = [
    "LogDestinationConfigs",
    "LoggingFilter",
    "RedactedFields",
    "ResourceArn",
];
const PIPELINE_PROPERTIES: [&str; 12] = [
    "ArtifactStore",
    "ArtifactStores",
    "DisableInboundStageTransitions",
    "ExecutionMode",
    "Name",
    "PipelineType",
    "RestartExecutionOnUpdate",
    "RoleArn",
    "Stages",
    "Tags",
    "Triggers",
    "Variables",
];
const RULE_PROPERTIES: [&str; 7] = [
    "DetailType",
    "EventTypeIds",
    "Name",
    "Resource",
    "Status",
    "Tags",
    "Targets",
];

/// A custom resource takes every property, so nobody else tells of a wrong one.
fn check_names(properties: &Object, known: &[&str], what: &str) -> Result {
    match properties
        .keys()
        .find(|name| !known.contains(&name.as_str()))
    {
        Some(name) => refuse(format!(
            "the simulator does not know the property {name} of a {what}"
        )),
        None => Ok(()),
    }
}

fn check_url(properties: &Object) -> Result {
    check_names(properties, &URL_PROPERTIES, "function URL")?;
    if !states(properties, "TargetFunctionArn") || !states(properties, "AuthType") {
        return refuse("a function URL needs TargetFunctionArn and AuthType");
    }
    Ok(())
}

fn check_logging(properties: &Object) -> Result {
    check_names(properties, &LOGGING_PROPERTIES, "logging configuration")?;
    if !states(properties, "ResourceArn") || !states(properties, "LogDestinationConfigs") {
        return refuse("a logging configuration needs ResourceArn and LogDestinationConfigs");
    }
    Ok(())
}

fn check_pipeline(properties: &Object) -> Result {
    check_names(properties, &PIPELINE_PROPERTIES, "pipeline")?;
    if !states(properties, "RoleArn") || !states(properties, "Stages") {
        return refuse("a pipeline needs RoleArn and Stages");
    }
    if !is_absent(properties.at("DisableInboundStageTransitions")) {
        return refuse("the simulator cannot disable the transition into a stage of a pipeline");
    }
    Ok(())
}

fn check_rule(properties: &Object) -> Result {
    check_names(properties, &RULE_PROPERTIES, "notification rule")?;
    for name in ["DetailType", "EventTypeIds", "Name", "Resource", "Targets"] {
        if !states(properties, name) {
            return refuse(format!("a notification rule needs {name}"));
        }
    }
    Ok(())
}

impl Template {
    /// The resources that need work through Tenka's custom resource topic: pools that
    /// ask only for software tokens, scalable targets with tags, API Gateway methods,
    /// function URLs, web ACL logging, pipelines, notification rules, bucket
    /// deployments, distributions whose domain name the template reads and WAF
    /// resources whose ID it reads.
    pub fn custom(&self, selected: &[&str]) -> Result<Vec<String>> {
        let mut ids = self.software_token_pools(selected)?;
        let mut methods = BTreeSet::new();
        self.each(selected, |id, kind, resource| {
            let properties = resource.at("Properties").fields();
            match kind {
                METHOD => {
                    let method = self.method(properties)?;
                    if !methods.insert((method.rest_api_id, method.resource_id, method.http_method))
                    {
                        return refuse(
                            "the template defines this method twice on the same resource",
                        );
                    }
                }
                TARGET_TYPE if states(properties, "Tags") => {
                    self.free(&format!("{id}{TAGS_SUFFIX}"))?;
                }
                DISTRIBUTION if self.reads(id, "DomainName") => {
                    self.free(&format!("{id}{DOMAIN_SUFFIX}"))?;
                }
                URL => check_url(properties)?,
                LOGGING => check_logging(properties)?,
                PIPELINE => check_pipeline(properties)?,
                RULE => check_rule(properties)?,
                DEPLOYMENT_TYPE => {
                    if self.deployment_function(properties).is_empty() {
                        return refuse(
                            "the function of a bucket deployment must be in the same stack",
                        );
                    }
                }
                _ => return Ok(()),
            }
            ids.push(id.to_owned());
            Ok(())
        })?;
        if selected.contains(&WEB_ACL) {
            self.each(&WAF, |id, _, _| {
                if !self.reads(id, WAF_ID) {
                    return Ok(());
                }
                ids.push(id.to_owned());
                self.free(&format!("{id}{WAF_ID_SUFFIX}"))
            })?;
        }
        Ok(ids)
    }

    /// The logical ID of the function that a bucket deployment calls.
    pub(super) fn deployment_function<'a>(&self, properties: &'a Object) -> &'a str {
        let (id, attribute) = attribute_of(properties.at("ServiceToken"));
        if attribute == "Arn" && self.kind(id) == FUNCTION {
            id
        } else {
            ""
        }
    }

    /// The pools that ask only for software tokens. CreateUserPool reads
    /// MfaConfiguration as SMS and needs an SNS role for it.
    fn software_token_pools(&self, selected: &[&str]) -> Result<Vec<String>> {
        let mut pools = Vec::new();
        if !selected.contains(&POOL) {
            return Ok(pools);
        }
        self.each(&[POOL], |id, _, resource| {
            let properties = resource.at("Properties");
            let factors = properties.at("EnabledMfas");
            if is_absent(factors) {
                return Ok(());
            }
            let Value::Array(factors) = factors else {
                return refuse("EnabledMfas must be a list");
            };
            for factor in factors {
                match string(factor) {
                    None => return refuse("EnabledMfas must contain constant names"),
                    Some(SOFTWARE_TOKEN) => {}
                    Some(_) => return Ok(()),
                }
            }
            if factors.is_empty() {
                return Ok(());
            }
            if is_omittable(properties.at("MfaConfiguration")) {
                return refuse("EnabledMfas requires MfaConfiguration under every condition");
            }
            self.free(&format!("{id}{MFA_SUFFIX}"))?;
            pools.push(id.to_owned());
            Ok(())
        })?;
        Ok(pools)
    }
}
