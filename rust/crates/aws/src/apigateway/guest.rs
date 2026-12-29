//! The CPython HTTP transport talks only to this team's deployed stages.
//! It never opens a socket or carries the caller's execution role forward.
use super::*;
use crate::cfn::callback::guest::{Call, read};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde_json::{Value, json};
use tenka_sim_rules::aws::REGIONS;
fn failure(code: &str, message: &str) -> Vec<u8> {
    crate::parameters::wire::encode(&json!({"error":{"code":code,"message":message}})).into_bytes()
}
fn refused(msg: &str) -> Vec<u8> {
    failure("Refused", msg)
}
fn invalid() -> Vec<u8> {
    failure(
        "Failed",
        "The local HTTP capability takes one valid HTTP/1.1 request at a time.",
    )
}
fn answer(method: &str, reply: Output) -> Vec<u8> {
    let status = reply.status();
    let mut data = format!("HTTP/1.1 {status}\r\nConnection: close\r\n").into_bytes();
    for (k, v) in reply.headers() {
        if k == "content-length" || k == "transfer-encoding" || k == "connection" {
            continue;
        }
        data.extend_from_slice(k.as_str().as_bytes());
        data.extend_from_slice(b": ");
        data.extend_from_slice(v.as_bytes());
        data.extend_from_slice(b"\r\n");
    }
    if !matches!(status.as_u16(), 204 | 304) && !status.is_informational() {
        data.extend_from_slice(format!("Content-Length: {}\r\n", reply.body().len()).as_bytes());
    }
    data.extend_from_slice(b"\r\n");
    if method != "HEAD" {
        data.extend_from_slice(reply.body());
    }
    if data.len() > 40 << 10 {
        return failure(
            "Failed",
            "An HTTP response to a local function may have at most 40 KiB.",
        );
    }
    json!({"result":{"response":STANDARD.encode(data)}})
        .to_string()
        .into_bytes()
}
pub(crate) fn exchange(
    ctx: &Context<'_>,
    body: &[u8],
    count: &mut usize,
    allowed: bool,
) -> Option<Vec<u8>> {
    let data: Value = serde_json::from_slice(body).ok()?;
    if data["service"] != "http" {
        return None;
    }
    Some(send(ctx, body, &data, count, allowed))
}
fn send(ctx: &Context<'_>, body: &[u8], data: &Value, count: &mut usize, allowed: bool) -> Vec<u8> {
    let host = data["host"].as_str().unwrap_or_default();
    let fields: Vec<_> = host.split('.').collect();
    let denied =
        || refused("A local function reaches only the https execute-api URLs of this simulator.");
    if !matches!(data["scheme"].as_str(), Some("http" | "https")) {
        return invalid();
    }
    if data["scheme"] != "https" || data["port"] != 443 {
        return denied();
    }
    let Some(call) = read(body, host) else {
        return invalid();
    };
    let [api, "execute-api", region, "amazonaws", "com"] = fields.as_slice() else {
        return denied();
    };
    if !allowed || !rules::id(api) || !REGIONS.contains(region) {
        return denied();
    }
    if !ctx
        .state
        .lock()
        .is_ok_and(|db| store::api(&db, region, api).is_ok())
    {
        return refused("This simulator has no such REST API.");
    }
    let Call::Send {
        method,
        uri,
        body,
        headers,
    } = call
    else {
        return br#"{"result":{}}"#.to_vec();
    };
    *count += 1;
    if *count > 32 {
        return refused("One local invocation may send at most 32 HTTP requests.");
    }
    let Ok(mut r) = Request::builder()
        .method(method.as_str())
        .uri(uri)
        .body(body)
    else {
        return invalid();
    };
    *r.headers_mut() = headers;
    let decoded = percent_encoding::percent_decode_str(r.uri().path()).decode_utf8_lossy();
    let path = decoded.strip_prefix('/').unwrap_or(&decoded);
    let (stage, rest) = path.split_once('/').unwrap_or((path, ""));
    let t = Target {
        region: (*region).into(),
        api: (*api).into(),
        stage: stage.into(),
        path: format!("/{rest}"),
    };
    let timeout = data["timeout"]
        .as_f64()
        .filter(|v| *v > 0.0 && *v < 3600.0)
        .unwrap_or_default();
    let result = serve(ctx, &r, &t, Some(Duration::from_secs_f64(timeout)));
    let reply = match result {
        Ok(reply) => reply,
        Err(e) if e.0 == "Timeout" => return failure("Timeout", &e.1),
        Err(e) => control::error(e),
    };
    answer(&method, reply)
}
