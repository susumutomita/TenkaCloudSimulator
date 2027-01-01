//! Amazon Bedrock AgentCore Runtime. An agent runtime has immutable versions,
//! and endpoints that point at them. The Python code of a version is kept with
//! it, and an invocation runs that code in the sandbox of Lambda functions.
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, text},
    dispatch::Fields,
    lookup::{Lookup, lookup_path},
    raw::Raw,
    value::Failure,
};

mod code;
mod config;
mod endpoints;
mod invoke;
mod runtimes;
mod sessions;
mod state;
mod tags;
#[cfg(test)]
mod tests;
mod tokens;

pub const HOOKS: &[Attachment] = &[
    (
        "bedrock-agentcore-control.GetTokenVault.check",
        Hook::Check(default_vault),
    ),
    (
        "bedrock-agentcore-control.SetTokenVaultCMK.check",
        Hook::Check(vault_key),
    ),
    (
        "bedrock-agentcore-control.CreateAgentRuntime.handle",
        Hook::Handle(runtimes::create),
    ),
    (
        "bedrock-agentcore-control.GetAgentRuntime.handle",
        Hook::Handle(runtimes::get),
    ),
    (
        "bedrock-agentcore-control.UpdateAgentRuntime.handle",
        Hook::Handle(runtimes::update),
    ),
    (
        "bedrock-agentcore-control.DeleteAgentRuntime.handle",
        Hook::Handle(runtimes::delete),
    ),
    (
        "bedrock-agentcore-control.ListAgentRuntimes.handle",
        Hook::Handle(runtimes::list),
    ),
    (
        "bedrock-agentcore-control.ListAgentRuntimeVersions.handle",
        Hook::Handle(runtimes::list),
    ),
    (
        "bedrock-agentcore-control.CreateAgentRuntimeEndpoint.handle",
        Hook::Handle(endpoints::create),
    ),
    (
        "bedrock-agentcore-control.GetAgentRuntimeEndpoint.handle",
        Hook::Handle(endpoints::get),
    ),
    (
        "bedrock-agentcore-control.UpdateAgentRuntimeEndpoint.handle",
        Hook::Handle(endpoints::update),
    ),
    (
        "bedrock-agentcore-control.DeleteAgentRuntimeEndpoint.handle",
        Hook::Handle(endpoints::delete),
    ),
    (
        "bedrock-agentcore-control.ListAgentRuntimeEndpoints.handle",
        Hook::Handle(endpoints::list),
    ),
    (
        "bedrock-agentcore-control.TagResource.handle",
        Hook::Handle(tags::change),
    ),
    (
        "bedrock-agentcore-control.UntagResource.handle",
        Hook::Handle(tags::change),
    ),
    (
        "bedrock-agentcore-control.ListTagsForResource.handle",
        Hook::Handle(tags::list),
    ),
];

/// The data plane, which is a service of its own.
pub const DATA: &[Attachment] = &[
    (
        "bedrock-agentcore.InvokeAgentRuntime.handle",
        Hook::Handle(invoke::invoke),
    ),
    (
        "bedrock-agentcore.StopRuntimeSession.handle",
        Hook::Handle(invoke::stop),
    ),
];

/// The endpoint that every agent runtime has.
const DEFAULT: &str = "DEFAULT";

/// Quotas of an account that AWS documents.
const RUNTIMES: i64 = 1000;
const VERSIONS: i64 = 1000;
const ENDPOINTS: i64 = 10;

fn invalid(message: impl Into<String>) -> Failure {
    tenka_sim_aws_catalog::raw::Fault::invalid(message).into()
}

fn not_found(message: impl Into<String>) -> Failure {
    attach::fault("notfound", "ResourceNotFoundException", message)
}

fn conflict(message: impl Into<String>) -> Failure {
    attach::fault("conflict", "ConflictException", message)
}

fn quota(message: impl Into<String>) -> Failure {
    attach::fault("limit", "ServiceQuotaExceededException", message)
}

fn runtime_arn(q: &Lookup<'_, '_, '_, '_>, id: &str) -> String {
    format!(
        "arn:aws:bedrock-agentcore:{}:{}:runtime/{id}",
        q.call.region, q.env.account
    )
}

fn endpoint_arn(q: &Lookup<'_, '_, '_, '_>, runtime: &str, name: &str) -> String {
    format!("{}/runtime-endpoint/{name}", runtime_arn(q, runtime))
}

fn string(value: impl Into<String>) -> Raw {
    Raw::String(value.into())
}

fn default_vault(input: &mut Fields) -> Checked {
    match input.get("tokenVaultId") {
        Some(Raw::String(id)) if id != "default" => Err(attach::refuse(
            "ResourceNotFoundException",
            "Only the default token vault exists in the simulator.",
        )),
        _ => Ok(()),
    }
}

/// A key is named exactly for the key type of the customer.
fn vault_key(input: &mut Fields) -> Checked {
    default_vault(input)?;
    let named = lookup_path(input, "kmsConfiguration.kmsKeyArn").is_some();
    let kind = match input.get("kmsConfiguration") {
        Some(Raw::Object(config)) => text(config, "keyType"),
        _ => "",
    };
    if named == (kind == "CustomerManagedKey") {
        return Ok(());
    }
    Err(attach::refuse(
        "ValidationException",
        "kmsKeyArn is required for CustomerManagedKey and not allowed for ServiceManagedKey.",
    ))
}
