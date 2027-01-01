//! One numeric loopback Ollama daemon over plain HTTP. No proxy, redirect,
//! name lookup, model download or other address.
use super::{Error, Prompt, Reason, Stop, Text};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

const REQUEST_LIMIT: usize = 2 << 20;
const REPLY_LIMIT: usize = 1 << 20;

/// The body of POST /api/chat.
pub fn encode(model: &str, prompt: &Prompt) -> Result<Vec<u8>, Error> {
    #[derive(Serialize)]
    struct Message<'a> {
        role: &'a str,
        content: &'a str,
    }
    #[derive(Serialize)]
    struct Chat<'a> {
        model: &'a str,
        messages: Vec<Message<'a>>,
        stream: bool,
        options: Value,
    }
    let system = (!prompt.system.is_empty()).then_some(Message {
        role: "system",
        content: &prompt.system,
    });
    let turns = prompt.turns.iter().map(|turn| Message {
        role: super::role(turn),
        content: &turn.text,
    });
    let mut options = json!({"num_predict": prompt.max_tokens});
    for (name, value) in [
        ("temperature", prompt.temperature.map(Value::from)),
        ("top_p", prompt.top_p.map(Value::from)),
        ("top_k", prompt.top_k.map(Value::from)),
    ] {
        if let Some(value) = value {
            options[name] = value;
        }
    }
    let bytes = super::encode(&Chat {
        model,
        messages: system.into_iter().chain(turns).collect(),
        stream: false,
        options,
    })
    .ok_or(Error::Backend(0, Reason::Encoding))?;
    if bytes.len() > REQUEST_LIMIT {
        return Err(Error::TranslatedTooLarge);
    }
    Ok(bytes)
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

/// The text of a complete reply. Error bodies are not echoed, because they
/// may quote the prompt.
pub fn decode(status: u16, media: &str, body: &[u8]) -> Result<Text, Error> {
    let failure = |reason| Error::Backend(status, reason);
    if body.len() > REPLY_LIMIT {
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
    let result: Chat = serde_json::from_slice(&crate::shared::wire::normalize(body))
        .map_err(|_| failure(Reason::Malformed))?;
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
    let count = |n: Option<i64>| n.unwrap_or_default().max(0) as u64;
    Ok(Text {
        text,
        stop: match result.done_reason.as_deref() {
            Some("stop") => Stop::End,
            Some("length") => Stop::Length,
            _ => return Err(failure(Reason::Completion)),
        },
        input_tokens: count(result.prompt_eval_count),
        output_tokens: count(result.eval_count),
    })
}

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub use native::Ollama;

#[cfg(any(target_os = "linux", target_os = "macos"))]
mod native {
    use super::*;
    use crate::bedrock_runtime::{Backend, Limit, bounded};
    use http::{Request, header};
    use http_body_util::{BodyExt, Full};
    use hyper::{body::Bytes, client::conn::http1};
    use hyper_util::rt::TokioIo;
    use std::{net::SocketAddr, time::Duration};
    use tokio::net::TcpStream;

    const DEFAULT_URL: &str = "http://127.0.0.1:11434";
    const HEADER_LIMIT: usize = 16 << 10;
    const DIAL_TIMEOUT: Duration = Duration::from_secs(5);

    pub struct Ollama(SocketAddr);

    impl Ollama {
        /// The startup rule has admitted the URL. Only its address is kept.
        pub fn new(url: Option<&str>) -> Result<Self, String> {
            let url = url.unwrap_or(DEFAULT_URL);
            let address = url
                .split_once("://")
                .map(|(_, rest)| rest.trim_end_matches(['#', '/']))
                .and_then(|rest| rest.parse::<SocketAddr>().ok())
                .filter(|address| address.ip().to_canonical().is_loopback())
                .ok_or("--bedrock-ollama-url: the Ollama URL needs a numeric loopback address")?;
            Ok(Self(address))
        }
    }

    impl Backend for Ollama {
        fn name(&self) -> &'static str {
            "ollama"
        }
        fn generate(&self, model: &str, prompt: &Prompt, limit: &Limit<'_>) -> Result<Text, Error> {
            let body = encode(model, prompt)?;
            let (status, media, body) = bounded(limit, post(self.0, body))?;
            decode(status, &media, &body)
        }
    }

    async fn post(address: SocketAddr, body: Vec<u8>) -> Result<(u16, String, Vec<u8>), Error> {
        let socket = tokio::time::timeout(DIAL_TIMEOUT, TcpStream::connect(address))
            .await
            .ok()
            .and_then(Result::ok)
            .ok_or(Error::Unavailable)?;
        let (mut sender, connection) = http1::Builder::new()
            .max_buf_size(HEADER_LIMIT)
            .max_headers(HEADER_LIMIT / 4)
            .handshake(TokioIo::new(socket))
            .await
            .map_err(|_| Error::Unavailable)?;
        // The runtime of this call ends the connection with the call.
        tokio::spawn(connection);
        let request = Request::post("/api/chat")
            .header(header::HOST, address.to_string())
            .header(header::CONTENT_TYPE, "application/json")
            .header(header::ACCEPT, "application/json")
            .body(Full::new(Bytes::from(body)))
            .map_err(|_| Error::Unavailable)?;
        let reply = sender
            .send_request(request)
            .await
            .map_err(|_| Error::Unavailable)?;
        let (head, mut stream) = reply.into_parts();
        let status = head.status.as_u16();
        let media = head.headers.get(header::CONTENT_TYPE).map_or("".into(), |v| {
            String::from_utf8_lossy(v.as_bytes()).into_owned()
        });
        let mut bytes = Vec::new();
        while let Some(frame) = stream.frame().await {
            let frame = frame.map_err(|_| Error::Backend(status, Reason::Unread))?;
            if let Ok(data) = frame.into_data() {
                let room = REPLY_LIMIT + 1 - bytes.len();
                bytes.extend_from_slice(&data[..data.len().min(room)]);
            }
            if bytes.len() > REPLY_LIMIT {
                break;
            }
        }
        Ok((status, media, bytes))
    }
}
