//! The HTTP gateway of Bedrock Runtime. It names the operation, checks the
//! request and IAM in the order of Go, and only then starts a generation.
use super::{
    Error, Inference, Operation,
    failure::{bedrock, response},
};
use http::{HeaderValue, Request, Response, StatusCode, header};
use serde_json::{Value, json};
use std::sync::{Arc, atomic::AtomicBool};
use tenka_sim_core::{Host, id};
use tenka_sim_rules::{
    aws::bedrock_runtime::{ACTION, REQUEST_LIMIT, Refusal, Target, arn, region, resolve, route},
    logs::matches_media_type,
    policy::{ADMINISTRATOR, Decision},
};

type Input = Request<Vec<u8>>;

fn field<'a>(request: &'a Input, name: &str) -> &'a str {
    request
        .headers()
        .get(name)
        .and_then(|v| v.to_str().ok())
        .unwrap_or_default()
}

/// Whether the request is for Bedrock Runtime and not for another service.
pub fn selected(request: &http::HeaderMap, path: &str) -> bool {
    let header = |name: &str| {
        request
            .get(name)
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default()
    };
    tenka_sim_rules::aws::bedrock_runtime::selected(
        header("x-simulator-service"),
        header("authorization"),
        path,
    )
}

fn invalid(message: &str) -> Response<Value> {
    bedrock(StatusCode::BAD_REQUEST, "ValidationException", message)
}

// The spelling that Go gives a header name in its own messages.
fn canonical(name: &str) -> String {
    let mut upper = true;
    name.chars()
        .map(|c| {
            let c = if upper { c.to_ascii_uppercase() } else { c };
            upper = c == '-';
            c
        })
        .collect()
}

fn json_type(value: &str) -> bool {
    value.is_empty() || matches_media_type(value, "application/json")
}

/// The checks before the body, in the order of Go. The operation has a model
/// that the caller may use.
fn admit(
    inference: Option<&Inference>,
    principal: &str,
    request: &Input,
    decide: impl FnOnce(&str, &str) -> Result<Decision, ()>,
    decision: &mut Option<Decision>,
) -> Result<(bool, String), Response<Value>> {
    let headers = request.headers();
    for name in [
        "Authorization",
        "X-Simulator-Service",
        "X-Simulator-Region",
        "X-Simulator-Principal",
        "X-Amz-Target",
        "X-Amz-Security-Token",
        "Content-Type",
        "Accept",
    ] {
        if headers.get_all(name).iter().nth(1).is_some() {
            return Err(invalid(&format!(
                "Duplicate {name} headers are unsupported."
            )));
        }
    }
    let unknown =
        |status, message: &str| Err(bedrock(status, "UnknownOperationException", message));
    let (converse, label) = match route(request.method().as_str(), request.uri().path()) {
        Some(Target::InvokeModel(label)) => (false, label),
        Some(Target::Converse(label)) => (true, label),
        Some(Target::Unsupported(name)) => {
            return unknown(
                StatusCode::NOT_IMPLEMENTED,
                &format!(
                    "The simulator does not implement Amazon Bedrock Runtime {name}; only non-streaming text InvokeModel and Converse are available."
                ),
            );
        }
        None => {
            return unknown(
                StatusCode::NOT_FOUND,
                "No official Amazon Bedrock Runtime operation matches this method and path.",
            );
        }
    };
    if inference.is_none_or(|i| i.model_ids().is_empty()) {
        return Err(Error::Disabled.bedrock(""));
    }
    if !field(request, "x-amz-target").is_empty() {
        return Err(invalid(
            "Amazon Bedrock Runtime REST/JSON does not accept a JSON protocol target.",
        ));
    }
    let region = region(
        field(request, "x-simulator-region"),
        field(request, "x-amz-security-token"),
        field(request, "authorization"),
    )
    .map_err(|refusal| match refusal {
        Refusal::SessionToken => invalid("Session tokens are not supported."),
        Refusal::Credentials => bedrock(
            StatusCode::FORBIDDEN,
            "AccessDeniedException",
            "Use unsigned requests or dummy TCSIM SigV4 credentials with the bedrock signing name; Bedrock API keys are not supported.",
        ),
        Refusal::Disagree => invalid("Region header and credential scope disagree."),
        Refusal::Region => invalid("Unsupported simulator region."),
    })?;
    if request.uri().query().is_some() {
        let name = if converse { "Converse" } else { "InvokeModel" };
        return Err(invalid(&format!(
            "Query parameters are not supported for {name}."
        )));
    }
    if let Some(name) = headers
        .keys()
        .find(|name| name.as_str().starts_with("x-amzn-bedrock-"))
    {
        return Err(invalid(&format!(
            "Unsupported option header {}: trace, guardrail, latency and service-tier options are not implemented.",
            canonical(name.as_str())
        )));
    }
    let media = field(request, "content-type");
    if !json_type(media) || converse && media.is_empty() {
        return Err(invalid("Content-Type must be application/json."));
    }
    let accept = field(request, "accept");
    if accept != "*/*" && !json_type(accept) {
        return Err(invalid("Accept must be application/json."));
    }
    // The path is split before the label is decoded, so a label may hold "/".
    let label = percent_encoding::percent_decode_str(label).decode_utf8_lossy();
    let Some(model) = resolve(&label, region) else {
        return Err(invalid(
            "The provided model identifier is invalid. Use an operator-mapped model ID or its foundation-model ARN in the request Region.",
        ));
    };
    let resource = arn(region, model);
    let verdict = if principal == ADMINISTRATOR {
        Decision::Allowed
    } else {
        decide(ACTION, &resource).map_err(|()| {
            bedrock(
                StatusCode::INTERNAL_SERVER_ERROR,
                "InternalServerException",
                "Identity state could not be read.",
            )
        })?
    };
    *decision = Some(verdict);
    if verdict != Decision::Allowed {
        return Err(bedrock(
            StatusCode::FORBIDDEN,
            "AccessDeniedException",
            &format!(
                "IAM evaluation: {} for {principal} ({ACTION} on {resource}).",
                verdict.as_str()
            ),
        ));
    }
    Ok((converse, model.to_owned()))
}

/// Serves one request that `selected` recognized. `decide` reads the saved
/// policies of the caller and keeps no lock after its answer.
pub fn handle(
    host: &dyn Host,
    inference: Option<&Inference>,
    principal: &str,
    request: &Input,
    decide: impl FnOnce(&str, &str) -> Result<Decision, ()>,
) -> Result<Response<Vec<u8>>, String> {
    let mut decision = None;
    let admitted = admit(inference, principal, request, decide, &mut decision);
    let mut reply = match (admitted, inference) {
        (Ok((converse, model)), Some(inference)) => {
            let operation = if converse {
                Operation::Converse(&model)
            } else {
                Operation::InvokeModel(&model)
            };
            let gone = request.extensions().get::<Arc<AtomicBool>>();
            match inference.answer(host, operation, request.body(), gone.map(|flag| &**flag)) {
                Ok(reply) => reply,
                Err(Error::Configuration) => return Err("No request ID is available".into()),
                Err(error) => error.bedrock(&model),
            }
        }
        (Err(reply), _) => reply,
        (Ok(_), None) => Error::Disabled.bedrock(""),
    };
    if let Some(decision) = decision {
        reply.headers_mut().insert(
            "x-simulator-iam-decision",
            HeaderValue::from_static(decision.as_str()),
        );
    }
    // Go stops reading an oversized body and then ends the connection.
    if decision == Some(Decision::Allowed) && request.body().len() > REQUEST_LIMIT {
        reply
            .headers_mut()
            .insert(header::CONNECTION, HeaderValue::from_static("close"));
    }
    wire(host, reply)
}

/// Claude Platform on AWS before its workspaces: only the messages route.
pub fn claude(
    host: &dyn Host,
    request: &Input,
    ordinary: bool,
    answer: impl FnOnce(Operation<'_>, &[u8]) -> Result<Response<Value>, Error>,
) -> Result<Option<Response<Vec<u8>>>, String> {
    let version = field(request, "anthropic-version");
    let workspace = field(request, "anthropic-workspace-id");
    let hint = field(request, "x-simulator-service");
    if request.method() != http::Method::POST
        || request.uri().path() != "/v1/messages"
        || !(hint == "aws-external-anthropic" || (hint.is_empty() && !version.is_empty()))
    {
        return Ok(None);
    }
    let text = id::random_text(host)?;
    let request_id = format!("req_01{}", &text[..22]);
    let valid_workspace = workspace.strip_prefix("wrkspc_").is_some_and(|s| {
        (1..=64).contains(&s.len()) && s.bytes().all(|b| b.is_ascii_alphanumeric())
    });
    let refuse = |error: Error| {
        error
            .claude(&request_id)
            .ok_or_else(|| "Invalid local inference configuration".to_string())
    };
    let mut reply = if !ordinary {
        response(
            StatusCode::UNAUTHORIZED,
            json!({
                "type":"error", "request_id":request_id,
                "error":{"type":"authentication_error","message":"An ordinary authenticated local exercise identity is required."}
            }),
        )
    } else if !matches!(version, "2026-10-21" | "2023-06-01") {
        refuse(Error::Invalid(
            "anthropic-version must be one of 2026-10-21, 2023-06-01.".into(),
        ))?
    } else if !valid_workspace {
        refuse(Error::Invalid("The anthropic-workspace-id header must select a workspace, such as wrkspc_01AbCdEf23GhIj.".into()))?
    } else {
        let mut reply = match answer(Operation::Claude(version), request.body()) {
            Ok(reply) => reply,
            Err(error) => refuse(error)?,
        };
        reply.headers_mut().insert(
            "anthropic-workspace-id",
            request.headers()["anthropic-workspace-id"].clone(),
        );
        reply
    };
    reply
        .headers_mut()
        .insert("request-id", request_id.parse().map_err(|_| "request ID")?);
    wire(host, reply).map(Some)
}

// Every reply has its own request ID, its length and one line of JSON.
fn wire(host: &dyn Host, mut reply: Response<Value>) -> Result<Response<Vec<u8>>, String> {
    let mut uuid = id::random_hex::<16>(host)?;
    for index in [20, 16, 12, 8] {
        uuid.insert(index, '-');
    }
    reply
        .headers_mut()
        .insert("x-amzn-requestid", uuid.parse().map_err(|_| "request ID")?);
    let (mut head, value) = reply.into_parts();
    let body = super::encode(&value).ok_or("The reply could not be encoded")?;
    head.headers
        .insert(header::CONTENT_LENGTH, body.len().into());
    Ok(Response::from_parts(head, body))
}

/// The opt-in contract. It names model IDs and the kind of the backend, never
/// its address, its own model names or any text.
pub fn capabilities(inference: Option<&Inference>) -> Value {
    let enabled = inference.filter(|i| !i.model_ids().is_empty());
    let mut out = json!({
        "enabled": enabled.is_some(),
        "protocol": "REST/JSON 2023-09-30, signing name bedrock",
        "operations": ["InvokeModel", "Converse"],
        "iamAction": "bedrock:InvokeModel on arn:aws:bedrock:{region}::foundation-model/{modelId}",
        "invokeModelBody": "Anthropic Claude Messages (anthropic_version bedrock-2023-05-31), text only",
        "content": "text only",
        "streaming": false,
        "tools": false,
        "fallback": "none: disabled, unmapped or unavailable backends return errors",
        "modelDownload": false,
        "persistence": "none: prompts and responses are not stored or logged",
        "requestBytes": REQUEST_LIMIT,
        "maxOutputTokens": 8192,
        "defaultConverseMaxTokens": 1024,
        "console": false,
        "apiReference": false,
        "unsupported": [
            "InvokeModelWithResponseStream", "ConverseStream", "InvokeModelWithBidirectionalStream",
            "CountTokens", "ApplyGuardrail", "async invocation",
            "images, documents, video, tool use, reasoning, citations and cache points",
            "stop sequences", "assistant prefill", "guardrails, trace, latency and service-tier options",
            "inference profile and non-foundation-model ARNs",
            "Apple Foundation Models backend in this build", "Claude Code compatibility",
        ],
    });
    if let Some(inference) = enabled {
        out["backend"] = inference.backend_name().into();
        out["models"] = inference.model_ids().into();
        out["timeoutSeconds"] = inference.timeout().as_secs().into();
        out["concurrency"] = inference.concurrency().into();
    }
    out
}
