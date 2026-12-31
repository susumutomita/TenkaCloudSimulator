//! Text-only AWS translation at the local Ollama boundary. No I/O, credentials,
//! retries or storage. The caller owns admission, transport bounds and entropy.
mod input;

use serde::Deserialize;
use serde_json::{Value, json};
use tenka_sim_rules::startup::Bedrock;

#[derive(Clone, Copy)]
pub enum Operation<'a> {
    /// Region-checked public foundation-model ID.
    InvokeModel(&'a str),
    Converse(&'a str),
    /// Anthropic-Version of a workspace-authorized Messages call.
    Claude(&'a str),
}

#[derive(Debug, PartialEq)]
pub enum Error {
    Disabled,
    Configuration,
    MissingModel,
    Invalid(String),
    TooLarge,
    Backend,
    LocalModelMissing,
    Busy,
    Unrepresentable,
}

// Avoid Debug on both sides of generation: text must stay out of logs.
pub struct Call {
    model: String,
    converse: bool,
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
            .ok_or(Error::MissingModel)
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
        model,
        converse,
        payload: input::chat(fields, tag, converse)?,
    })
}

#[derive(Deserialize)]
struct Chat {
    message: Message,
    done: bool,
    done_reason: String,
    prompt_eval_count: Option<i64>,
    eval_count: Option<i64>,
    remote_model: Option<String>,
    remote_host: Option<String>,
    error: Option<String>,
}

#[derive(Deserialize)]
struct Message {
    role: String,
    content: String,
    thinking: Option<String>,
    tool_calls: Option<Vec<serde::de::IgnoredAny>>,
    images: Option<Vec<serde::de::IgnoredAny>>,
}

impl Call {
    /// Body for the operator-selected loopback POST /api/chat only.
    pub fn payload(&self) -> &[u8] {
        &self.payload
    }

    /// Supply the generated public message ID and measured latency. The
    /// gateway supplies service-specific headers and maps typed failures.
    pub fn finish(
        self,
        status: u16,
        media: &str,
        body: &[u8],
        id: &str,
        latency_ms: u64,
    ) -> Result<Value, Error> {
        if body.len() > 1 << 20 {
            return Err(Error::Backend);
        }
        match status {
            404 => return Err(Error::LocalModelMissing),
            429 | 503 => return Err(Error::Busy),
            200..=299 => {}
            _ => return Err(Error::Backend),
        }
        if !media.is_empty() && !media.to_ascii_lowercase().starts_with("application/json") {
            return Err(Error::Backend);
        }
        let result: Chat = serde_json::from_slice(body).map_err(|_| Error::Backend)?;
        let message = result.message;
        let present = |s: Option<String>| s.is_some_and(|v| !v.is_empty());
        if present(result.error) || !result.done || message.role != "assistant" {
            return Err(Error::Backend);
        }
        if present(result.remote_model)
            || present(result.remote_host)
            || present(message.thinking)
            || message.tool_calls.is_some_and(|v| !v.is_empty())
            || message.images.is_some_and(|v| !v.is_empty())
        {
            return Err(Error::Unrepresentable);
        }
        let stop = match result.done_reason.as_str() {
            "stop" => "end_turn",
            "length" => "max_tokens",
            _ => return Err(Error::Backend),
        };
        let input = result.prompt_eval_count.unwrap_or_default().max(0) as u64;
        let output = result.eval_count.unwrap_or_default().max(0) as u64;
        let mut content = Vec::new();
        if !message.content.is_empty() {
            let mut part = json!({"text":message.content});
            if !self.converse {
                part["type"] = "text".into();
            }
            content.push(part);
        }
        if self.converse {
            Ok(
                json!({"output":{"message":{"role":"assistant","content":content}},
                "stopReason":stop,"usage":{"inputTokens":input,"outputTokens":output,"totalTokens":input+output},
                "metrics":{"latencyMs":latency_ms}}),
            )
        } else {
            Ok(
                json!({"id":id,"type":"message","role":"assistant","model":self.model,
                "content":content,"stop_reason":stop,"stop_sequence":null,
                "usage":{"input_tokens":input,"output_tokens":output}}),
            )
        }
    }
}
