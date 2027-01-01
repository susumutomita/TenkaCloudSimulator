//! Text-only AWS translation at the local Ollama boundary. No I/O, credentials,
//! retries or storage. The caller owns admission, transport bounds and entropy.
mod failure;
mod gateway;
mod input;
pub use failure::{Error, Reason, Stream};
pub use gateway::handle;

use http::{Response, StatusCode};
use serde::Deserialize;
use serde_json::{Value, json};
use std::time::Duration;
use tenka_sim_rules::startup::Bedrock;

#[derive(Clone, Copy)]
pub enum Operation<'a> {
    /// Region-checked public foundation-model ID.
    InvokeModel(&'a str),
    Converse(&'a str),
    /// Anthropic-Version of a workspace-authorized Messages call.
    Claude(&'a str),
}

enum Protocol {
    InvokeModel,
    Converse,
    Claude,
}

// Avoid Debug on both sides of generation: text must stay out of logs.
pub struct Call {
    /// The transport shares these operator limits across both APIs.
    pub timeout: Duration,
    pub concurrency: u8,
    model: String,
    protocol: Protocol,
    payload: Vec<u8>,
}

/// Invoke only after IAM or workspace admission. The URL never comes from the
/// request. An Apple configuration cannot fall through to Ollama.
pub fn prepare_after_admission(
    config: &Bedrock<'_>,
    operation: Operation<'_>,
    body: &[u8],
) -> Result<Call, Error> {
    config.validate().map_err(|_| Error::Configuration)?;
    let claude = matches!(operation, Operation::Claude(_));
    let mappings = if claude { config.claude } else { config.models };
    if config.backend != Some("ollama") || mappings.is_empty() {
        return Err(Error::Disabled);
    }
    if body.len() > 1 << 20 {
        return Err(Error::TooLarge);
    }
    let lookup = |id: &str| {
        mappings
            .iter()
            .filter_map(|s| s.split_once('='))
            .find_map(|(name, tag)| (name == id).then_some(tag))
            .ok_or_else(|| Error::MissingModel(id.to_owned()))
    };
    // Bedrock resolves the path before decoding. Claude resolves the body
    // model after envelope validation but before parsing conversation turns.
    let (model, fields, tag) = match operation {
        Operation::InvokeModel(id) | Operation::Converse(id) => {
            let tag = lookup(id)?;
            let (model, fields) = input::decode(operation, body)?;
            (model, fields, tag)
        }
        Operation::Claude(_) => {
            let (model, fields) = input::decode(operation, body)?;
            let tag = lookup(&model)?;
            (model, fields, tag)
        }
    };
    let converse = matches!(operation, Operation::Converse(_));
    Ok(Call {
        timeout: Duration::from_nanos(config.timeout_ns.unwrap_or(60_000_000_000) as u64),
        concurrency: config.concurrency.unwrap_or(2) as u8,
        model,
        protocol: match operation {
            Operation::InvokeModel(_) => Protocol::InvokeModel,
            Operation::Converse(_) => Protocol::Converse,
            Operation::Claude(_) => Protocol::Claude,
        },
        payload: input::chat(fields, tag, converse)?,
    })
}

#[derive(Deserialize)]
struct Chat {
    message: Option<Message>,
    done: Option<bool>,
    done_reason: Option<String>,
    prompt_eval_count: Option<i64>,
    eval_count: Option<i64>,
    remote_model: Option<String>,
    remote_host: Option<String>,
    error: Option<String>,
}

#[derive(Deserialize)]
struct Message {
    role: Option<String>,
    content: Option<String>,
    thinking: Option<String>,
    tool_calls: Option<Vec<serde::de::IgnoredAny>>,
    images: Option<Vec<serde::de::IgnoredAny>>,
}

/// Text that the local backend really generated, with its own token counts.
pub struct Answer {
    pub text: String,
    /// Whether the model ended by itself and was not cut.
    pub complete: bool,
    pub input: u64,
    pub output: u64,
}

/// Read what the backend returned.
pub fn answer(status: u16, media: &str, body: &[u8]) -> Result<Answer, Error> {
    let failure = |reason| Error::Backend(status, reason);
    if body.len() > 1 << 20 {
        return Err(failure(Reason::Oversize));
    }
    match status {
        404 => return Err(Error::LocalModelMissing),
        429 | 503 => return Err(Error::Busy),
        200..=299 => {}
        _ => return Err(failure(Reason::Http)),
    }
    if !media.is_empty() && !media.to_ascii_lowercase().starts_with("application/json") {
        return Err(failure(Reason::Media));
    }
    let result: Chat = serde_json::from_slice(body).map_err(|_| failure(Reason::Malformed))?;
    let present = |s: Option<String>| s.is_some_and(|v| !v.is_empty());
    if present(result.error) {
        return Err(failure(Reason::Reported));
    }
    if present(result.remote_model) || present(result.remote_host) {
        return Err(failure(Reason::Remote));
    }
    let message = result
        .message
        .filter(|m| result.done == Some(true) && m.role.as_deref() == Some("assistant"))
        .ok_or_else(|| failure(Reason::Incomplete))?;
    let text = message.content.ok_or_else(|| failure(Reason::Incomplete))?;
    if present(message.thinking)
        || message.tool_calls.is_some_and(|v| !v.is_empty())
        || message.images.is_some_and(|v| !v.is_empty())
    {
        return Err(failure(Reason::NonText));
    }
    let complete = match result.done_reason.as_deref() {
        Some("stop") => true,
        Some("length") => false,
        _ => return Err(failure(Reason::Completion)),
    };
    Ok(Answer {
        text,
        complete,
        input: result.prompt_eval_count.unwrap_or_default().max(0) as u64,
        output: result.eval_count.unwrap_or_default().max(0) as u64,
    })
}

/// The body of one question without an earlier conversation, for a service
/// whose API names no model and no options.
pub fn question(model: &str, system: &str, text: &str, limit: u32) -> Result<Vec<u8>, Error> {
    let turns = json!([
        {"role":"system","content":system},
        {"role":"user","content":text},
    ]);
    input::encode(model, turns, json!({"num_predict":limit}))
}

impl Call {
    /// Body for the operator-selected loopback POST /api/chat only.
    pub fn payload(&self) -> &[u8] {
        &self.payload
    }

    /// Supply the generated public message ID and measured latency. The
    /// gateway supplies the request ID headers and calls Error::response on failure.
    pub fn finish(
        self,
        status: u16,
        media: &str,
        body: &[u8],
        id: &str,
        latency_ms: u64,
    ) -> Result<Response<Value>, Error> {
        let answer = answer(status, media, body)?;
        let (text, input, output) = (answer.text, answer.input, answer.output);
        let stop = if answer.complete {
            "end_turn"
        } else {
            "max_tokens"
        };
        let mut content = Vec::new();
        if !text.is_empty() {
            let mut part = json!({"text":text});
            if !matches!(self.protocol, Protocol::Converse) {
                part["type"] = "text".into();
            }
            content.push(part);
        }
        let body = if matches!(self.protocol, Protocol::Converse) {
            json!({"output":{"message":{"role":"assistant","content":content}},
                "stopReason":stop,"usage":{"inputTokens":input,"outputTokens":output,"totalTokens":input+output},
                "metrics":{"latencyMs":latency_ms}})
        } else {
            json!({"id":id,"type":"message","role":"assistant","model":self.model,
                "content":content,"stop_reason":stop,"stop_sequence":null,
                "usage":{"input_tokens":input,"output_tokens":output}})
        };
        // Only InvokeModel publishes usage as HTTP headers. The Claude
        // endpoint shares the message body but must identify local inference.
        let mut reply = failure::response(StatusCode::OK, body);
        let headers = reply.headers_mut();
        match self.protocol {
            Protocol::InvokeModel => {
                headers.insert("x-amzn-bedrock-input-token-count", input.into());
                headers.insert("x-amzn-bedrock-output-token-count", output.into());
                headers.insert("x-amzn-bedrock-invocation-latency", latency_ms.into());
            }
            Protocol::Claude => {
                headers.insert(
                    "x-simulator-inference",
                    http::HeaderValue::from_static("a local ollama model answers, not Claude"),
                );
            }
            Protocol::Converse => {}
        }
        Ok(reply)
    }
}
