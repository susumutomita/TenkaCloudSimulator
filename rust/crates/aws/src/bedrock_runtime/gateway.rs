//! Local text routes. Only the operator-supplied handler may admit a call.
use super::{Error, Operation, Stream};
use crate::shared::wire::local_region;
use http::{Request, Response, StatusCode};
use serde_json::Value;
use tenka_sim_core::{Host, id};

type Input = Request<Vec<u8>>;

fn field<'a>(request: &'a Input, name: &str) -> &'a str {
    request
        .headers()
        .get(name)
        .and_then(|v| v.to_str().ok())
        .unwrap_or_default()
}

/// Match only the text APIs. An unrelated POST (including a bare S3 path)
/// must remain available to the next service.
/// The handler must resolve the Region and IAM or workspace grant before
/// calling prepare_after_admission. An unconfigured host returns Error::Disabled.
pub fn handle(
    host: &dyn Host,
    request: &Input,
    ordinary: bool,
    admit_and_invoke: impl FnOnce(Operation<'_>, &[u8]) -> Result<Response<Value>, Error>,
) -> Result<Option<Response<Vec<u8>>>, String> {
    if request.method() != http::Method::POST {
        return Ok(None);
    }
    let path = request.uri().path();
    let hint = field(request, "x-simulator-service");
    let version = field(request, "anthropic-version");
    let workspace = field(request, "anthropic-workspace-id");
    let claude = path == "/v1/messages"
        && (hint == "aws-external-anthropic" || (hint.is_empty() && !version.is_empty()));
    let dispatch = |operation: Operation<'_>, request_id: &str| match admit_and_invoke(
        operation,
        request.body(),
    ) {
        Ok(response) => Ok(response),
        Err(error) => error
            .response(operation, request_id)
            .ok_or_else(|| "Invalid local inference configuration".to_string()),
    };
    let mut reply = if claude {
        let text = id::random_text(host)?;
        let request_id = format!("req_01{}", &text[..22]);
        let valid_workspace = workspace.strip_prefix("wrkspc_").is_some_and(|s| {
            (1..=64).contains(&s.len()) && s.bytes().all(|b| b.is_ascii_alphanumeric())
        });
        let operation = Operation::Claude(version);
        let mut result = if !ordinary {
            super::failure::response(
                StatusCode::UNAUTHORIZED,
                serde_json::json!({
                    "type":"error", "request_id":request_id,
                    "error":{"type":"authentication_error","message":"An ordinary authenticated local exercise identity is required."}
                }),
            )
        } else if !matches!(version, "2026-10-21" | "2023-06-01") {
            Error::Invalid("anthropic-version must be one of 2026-10-21, 2023-06-01.".into())
                .response(operation, &request_id)
                .unwrap()
        } else if !valid_workspace {
            Error::Invalid("The anthropic-workspace-id header must select a workspace, such as wrkspc_01AbCdEf23GhIj.".into())
                .response(operation, &request_id).unwrap()
        } else {
            let mut result = dispatch(operation, &request_id)?;
            result.headers_mut().insert(
                "anthropic-workspace-id",
                request.headers()["anthropic-workspace-id"].clone(),
            );
            result
        };
        result
            .headers_mut()
            .insert("request-id", request_id.parse().unwrap());
        result
    } else {
        // An SDK names the service only in its signature.
        let named = matches!(hint, "bedrock-runtime" | "bedrock")
            || (hint.is_empty()
                && local_region(field(request, "authorization"), "bedrock").is_some());
        if !named {
            return Ok(None);
        }
        let Some((model, op)) = path
            .strip_prefix("/model/")
            .and_then(|s| s.split_once('/'))
            .filter(|(m, _)| !m.is_empty())
        else {
            return Ok(None);
        };
        // Go splits the escaped path first and unescapes only the model label.
        let model = percent_encoding::percent_decode_str(model).decode_utf8_lossy();
        match op {
            "invoke" => dispatch(Operation::InvokeModel(&model), "")?,
            "converse" => dispatch(Operation::Converse(&model), "")?,
            "invoke-with-response-stream" => Stream::InvokeResponse.refusal(),
            "converse-stream" => Stream::Converse.refusal(),
            "invoke-with-bidirectional-stream" => Stream::InvokeBidirectional.refusal(),
            _ => return Ok(None),
        }
    };
    let mut uuid = id::random_hex::<16>(host)?;
    for index in [20, 16, 12, 8] {
        uuid.insert(index, '-');
    }
    reply
        .headers_mut()
        .insert("x-amzn-requestid", uuid.parse().unwrap());
    let mut reply = reply.map(|value| {
        let mut body = value
            .to_string()
            .replace('\u{2028}', "\\u2028")
            .replace('\u{2029}', "\\u2029")
            .into_bytes();
        body.push(b'\n');
        body
    });
    let length = reply.body().len();
    reply
        .headers_mut()
        .insert(http::header::CONTENT_LENGTH, length.into());
    Ok(Some(reply))
}
