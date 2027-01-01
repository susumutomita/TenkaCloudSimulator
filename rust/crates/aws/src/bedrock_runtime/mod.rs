//! Text-only Bedrock Runtime and Claude messages through one backend that the
//! operator selected on this machine.
#[cfg(unix)]
mod apple;
mod failure;
mod gateway;
mod input;
pub mod ollama;
mod runtime;
pub use failure::{Error, Kind, Reason};
pub use gateway::{capabilities, handle, selected};
pub(crate) use input::members;
pub use runtime::{Backend, Inference, Limit, Prompt, Stop, Text, Turn};

use http::{Response, StatusCode};
use serde::Serialize;
use serde_json::{Value, json};
use tenka_sim_rules::aws::bedrock_runtime::REQUEST_LIMIT;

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

/// A decoded request for a mapped model. It has no Debug on purpose: text
/// stays out of logs.
pub struct Call {
    /// The model ID that the caller used.
    model: String,
    /// The operator's model behind it.
    pub local: String,
    pub prompt: Prompt,
    protocol: Protocol,
}

/// Decodes an admitted request. Bedrock names the model in the path, so its
/// mapping comes before the body. Claude names it in the body, and its mapping
/// comes before the conversation turns.
pub fn prepare(
    inference: &Inference,
    operation: Operation<'_>,
    body: &[u8],
) -> Result<Call, Error> {
    let claude = matches!(operation, Operation::Claude(_));
    let enabled = if claude {
        !inference.claude_model_ids().is_empty()
    } else {
        !inference.model_ids().is_empty()
    };
    if !enabled {
        return Err(Error::Disabled);
    }
    if body.len() > REQUEST_LIMIT {
        return Err(Error::TooLarge);
    }
    let lookup = |id: &str| {
        inference
            .local(claude, id)
            .map(str::to_owned)
            .ok_or_else(|| Error::MissingModel(id.to_owned()))
    };
    // Go replaces an unpaired surrogate escape.
    let normal;
    let (model, fields, local) = match operation {
        Operation::InvokeModel(id) | Operation::Converse(id) => {
            let local = lookup(id)?;
            normal = input::normal(body)?;
            let (model, fields) = input::decode(operation, &normal)?;
            (model, fields, local)
        }
        Operation::Claude(_) => {
            normal = input::normal(body)?;
            let (model, fields) = input::decode(operation, &normal)?;
            let local = lookup(&model)?;
            (model, fields, local)
        }
    };
    let (protocol, converse) = match operation {
        Operation::InvokeModel(_) => (Protocol::InvokeModel, false),
        Operation::Converse(_) => (Protocol::Converse, true),
        Operation::Claude(_) => (Protocol::Claude, false),
    };
    Ok(Call {
        prompt: input::prompt(&fields, converse)?,
        model,
        local,
        protocol,
    })
}

impl Call {
    /// The public answer. The caller supplies the message ID and the latency.
    pub fn reply(self, text: Text, id: &str, latency_ms: u64, backend: &str) -> Response<Value> {
        let stop = match text.stop {
            Stop::End => "end_turn",
            Stop::Length => "max_tokens",
        };
        let (input, output) = (text.input_tokens, text.output_tokens);
        let converse = matches!(self.protocol, Protocol::Converse);
        let mut content = Vec::new();
        if !text.text.is_empty() {
            let mut part = json!({"text": text.text});
            if !converse {
                part["type"] = "text".into();
            }
            content.push(part);
        }
        let body = if converse {
            json!({"output":{"message":{"role":"assistant","content":content}},
                "stopReason":stop,"usage":{"inputTokens":input,"outputTokens":output,"totalTokens":input.saturating_add(output)},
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
                if let Ok(notice) = format!("a local {backend} model answers, not Claude").parse() {
                    headers.insert("x-simulator-inference", notice);
                }
            }
            Protocol::Converse => {}
        }
        reply
    }
}

fn role(turn: &Turn) -> &'static str {
    if turn.assistant { "assistant" } else { "user" }
}

/// Go reads no JSON value that is nested more than 10,000 levels deep.
pub(crate) fn too_deep(json: &str) -> bool {
    let (mut depth, mut inside, mut escaped) = (0_u32, false, false);
    json.bytes().any(|b| {
        match b {
            _ if escaped => escaped = false,
            b'\\' => escaped = inside,
            b'"' => inside = !inside,
            b'[' | b'{' if !inside => depth += 1,
            b']' | b'}' if !inside => depth = depth.saturating_sub(1),
            _ => {}
        }
        depth > 10_000
    })
}

/// One JSON line as Go's encoder writes it without HTML escaping: the line and
/// paragraph separators are still escaped.
fn encode(value: &impl Serialize) -> Option<Vec<u8>> {
    let mut text = serde_json::to_string(value).ok()?;
    if text.contains(['\u{2028}', '\u{2029}']) {
        text = text
            .replace('\u{2028}', r"\u2028")
            .replace('\u{2029}', r"\u2029");
    }
    text.push('\n');
    Some(text.into_bytes())
}

/// Runs one exchange with a local engine under its limit. The exchange ends
/// with this call: its tasks, its sockets and its process do not outlive it.
#[cfg(not(target_family = "wasm"))]
fn bounded<T>(
    limit: &Limit<'_>,
    exchange: impl Future<Output = Result<T, Error>>,
) -> Result<T, Error> {
    use std::time::Duration;
    let runtime = tokio::runtime::Builder::new_current_thread()
        .enable_all()
        .build()
        .map_err(|_| Error::Unavailable)?;
    let canceled = async {
        let mut tick = tokio::time::interval(Duration::from_millis(20));
        while !limit.canceled() {
            tick.tick().await;
        }
    };
    let result = runtime.block_on(async {
        tokio::select! {
            biased;
            () = canceled => Err(Error::Canceled),
            result = tokio::time::timeout(limit.timeout, exchange) => {
                result.unwrap_or(Err(Error::Timeout(limit.timeout)))
            }
        }
    });
    runtime.shutdown_background();
    result
}
