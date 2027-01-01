//! Which requests Amazon Bedrock Runtime owns, what they ask for and where.
use super::REGIONS;
use crate::startup::bedrock_id;
use alloc::{format, string::String, vec::Vec};

pub const REQUEST_LIMIT: usize = 1 << 20;
pub const ACTION: &str = "bedrock:InvokeModel";
const NAME: &str = "bedrock";
const LABEL_LIMIT: usize = 2048;

/// The service that a signature names, however wrong the rest of it is.
fn signed_service(authorization: &str) -> &str {
    authorization
        .split_once("Credential=")
        .and_then(|(_, scope)| scope.split('/').nth(3))
        .unwrap_or_default()
}

/// The control plane shares the signing name `bedrock` and has other paths.
/// The name `bedrock-runtime` never falls through to another service. A
/// Bedrock API key is a bearer token without a scope. It is recognized here
/// so that it gets a refusal of Bedrock.
pub fn selected(service: &str, authorization: &str, path: &str) -> bool {
    if service == "bedrock-runtime" {
        return true;
    }
    let signed = signed_service(authorization);
    let known = |name: &str| name.is_empty() || name == NAME;
    let unnamed = service.is_empty() && signed.is_empty();
    known(service)
        && known(signed)
        && (!unnamed || authorization.starts_with("Bearer "))
        && (path == "/async-invoke"
            || ["/model/", "/async-invoke/", "/guardrail/"]
                .iter()
                .any(|prefix| path.starts_with(prefix)))
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Target<'a> {
    /// The escaped label of the model in the path.
    InvokeModel(&'a str),
    Converse(&'a str),
    /// An official operation that the simulator refuses by name.
    Unsupported(&'static str),
}

/// The official operation of a method and an escaped path.
pub fn route<'a>(method: &str, path: &'a str) -> Option<Target<'a>> {
    let segments = path
        .strip_prefix('/')
        .unwrap_or(path)
        .split('/')
        .collect::<Vec<_>>();
    Some(match (method, segments.as_slice()) {
        ("POST", ["model", label, operation]) if !label.is_empty() => match *operation {
            "invoke" => Target::InvokeModel(label),
            "converse" => Target::Converse(label),
            "invoke-with-response-stream" => Target::Unsupported("InvokeModelWithResponseStream"),
            "converse-stream" => Target::Unsupported("ConverseStream"),
            "invoke-with-bidirectional-stream" => {
                Target::Unsupported("InvokeModelWithBidirectionalStream")
            }
            "count-tokens" => Target::Unsupported("CountTokens"),
            _ => return None,
        },
        ("POST", ["async-invoke"]) => Target::Unsupported("StartAsyncInvoke"),
        ("GET", ["async-invoke"]) => Target::Unsupported("ListAsyncInvokes"),
        ("GET", ["async-invoke", id]) if !id.is_empty() => Target::Unsupported("GetAsyncInvoke"),
        ("POST", ["guardrail", id, "version", version, "apply"])
            if !id.is_empty() && !version.is_empty() =>
        {
            Target::Unsupported("ApplyGuardrail")
        }
        _ => return None,
    })
}

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Refusal {
    SessionToken,
    Credentials,
    Disagree,
    Region,
}

/// The Region of a request that is unsigned or has a dummy signature.
pub fn region(header: &str, token: &str, authorization: &str) -> Result<&'static str, Refusal> {
    if !token.is_empty() {
        return Err(Refusal::SessionToken);
    }
    let mut name = header;
    if !authorization.is_empty() {
        let scope = authorization
            .split_once("Credential=")
            .map_or("", |(_, rest)| rest.split(',').next().unwrap_or_default());
        let parts = scope.trim().split('/').collect::<Vec<_>>();
        let [key, _, region, NAME, "aws4_request"] = parts[..] else {
            return Err(Refusal::Credentials);
        };
        if !authorization.starts_with("AWS4-HMAC-SHA256 ") || !key.starts_with("TCSIM") {
            return Err(Refusal::Credentials);
        }
        if !header.is_empty() && header != region {
            return Err(Refusal::Disagree);
        }
        name = region;
    }
    if name.is_empty() {
        name = "us-east-1";
    }
    REGIONS
        .iter()
        .find(|region| **region == name)
        .copied()
        .ok_or(Refusal::Region)
}

/// The model ID behind a decoded label: the ID itself or the ARN of its
/// foundation model in the Region of the request.
pub fn resolve<'a>(label: &'a str, region: &str) -> Option<&'a str> {
    if label.len() > LABEL_LIMIT {
        return None;
    }
    let id = if label.starts_with("arn:") {
        label.strip_prefix(&arn(region, ""))?
    } else {
        label
    };
    bedrock_id(id).then_some(id)
}

pub fn arn(region: &str, model: &str) -> String {
    format!("arn:aws:bedrock:{region}::foundation-model/{model}")
}
