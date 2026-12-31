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
    // Match net/http.Response.Write as observed by Python's getheaders().
    let reason = match status.as_u16() {
        203 => "Non-Authoritative Information".into(),
        413 => "Request Entity Too Large".into(),
        414 => "Request URI Too Long".into(),
        416 => "Requested Range Not Satisfiable".into(),
        _ => status
            .canonical_reason()
            .map(str::to_owned)
            .unwrap_or_else(|| format!("status code {status}", status = status.as_u16())),
    };
    let mut data = format!(
        "HTTP/1.1 {} {reason}\r\nConnection: close\r\n",
        status.as_u16()
    )
    .into_bytes();
    let initial_length = !reply.body().is_empty() || matches!(method, "POST" | "PUT" | "PATCH");
    if initial_length {
        data.extend_from_slice(format!("Content-Length: {}\r\n", reply.body().len()).as_bytes());
    }
    let mut fields = Vec::new();
    for (k, v) in reply.headers() {
        if matches!(
            k.as_str(),
            "content-length" | "transfer-encoding" | "connection"
        ) {
            continue;
        }
        let mut name = k.as_str().as_bytes().to_vec();
        for part in name.split_mut(|b| *b == b'-') {
            if let Some(first) = part.first_mut() {
                first.make_ascii_uppercase()
            }
        }
        fields.push((name, v.as_bytes().trim_ascii()));
    }
    fields.sort_by(|a, b| a.0.cmp(&b.0));
    for (name, value) in fields {
        data.extend_from_slice(&name);
        data.extend_from_slice(b": ");
        data.extend_from_slice(value);
        data.extend_from_slice(b"\r\n");
    }
    if !initial_length && !matches!(status.as_u16(), 204 | 304) && !status.is_informational() {
        data.extend_from_slice(b"Content-Length: 0\r\n");
    }
    data.extend_from_slice(b"\r\n");
    if method != "HEAD" {
        data.extend_from_slice(reply.body());
    }
    if reply.body().len() > 40 << 10 || data.len() > 40 << 10 {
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
    deadline: Instant,
    stop: &dyn Fn() -> bool,
) -> Option<Result<Vec<u8>>> {
    let data: Value = serde_json::from_slice(body).ok()?;
    if data["service"] != "http" {
        return None;
    }
    Some(send(ctx, body, &data, count, allowed, deadline, stop))
}
fn send(
    ctx: &Context<'_>,
    body: &[u8],
    data: &Value,
    count: &mut usize,
    allowed: bool,
    deadline: Instant,
    stop: &dyn Fn() -> bool,
) -> Result<Vec<u8>> {
    let host = data["host"].as_str().unwrap_or_default();
    let fields: Vec<_> = host.split('.').collect();
    let denied =
        || refused("A local function reaches only the https execute-api URLs of this simulator.");
    if !matches!(data["scheme"].as_str(), Some("http" | "https")) {
        return Ok(invalid());
    }
    if data["scheme"] != "https" || data["port"] != 443 {
        return Ok(denied());
    }
    let Some(call) = read(body, host) else {
        return Ok(invalid());
    };
    let [api, "execute-api", region, "amazonaws", "com"] = fields.as_slice() else {
        return Ok(denied());
    };
    if !allowed || !rules::id(api) || !REGIONS.contains(region) {
        return Ok(denied());
    }
    if stop() {
        return Err(internal());
    }
    // Only absence is a routing refusal. A failed read must reach the
    // capability transport as an error, including a damaged API record.
    let lookup = {
        let db = ctx.state.lock().map_err(|_| internal())?;
        store::api(&db, region, api)
    };
    match lookup {
        Ok(_) => (),
        Err(Error("NotFoundException", _)) => {
            return Ok(refused("This simulator has no such REST API."));
        }
        Err(e) => return Err(e),
    }
    let Call::Send {
        method,
        uri,
        body,
        headers,
    } = call
    else {
        return Ok(br#"{"result":{}}"#.to_vec());
    };
    *count += 1;
    if *count > 32 {
        return Ok(refused(
            "One local invocation may send at most 32 HTTP requests.",
        ));
    }
    let Ok(mut r) = Request::builder()
        .method(method.as_str())
        .uri(uri)
        .body(body)
    else {
        return Ok(invalid());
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
    let result = serve(
        ctx,
        &r,
        &t,
        Some(Caller {
            answer: Duration::from_secs_f64(timeout),
            deadline,
            stop,
        }),
    );
    let reply = match result {
        Ok(reply) => reply,
        Err(e) if e.0 == "Timeout" => return Ok(failure("Timeout", &e.1)),
        Err(e) => control::error(e),
    };
    Ok(answer(&method, reply))
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn python_observes_go_header_order_and_status() {
        let r = Response::builder()
            .status(299)
            .header("x-kind", " app ")
            .header("content-type", "text/plain")
            .body(b"ok".to_vec())
            .unwrap();
        let v: Value = serde_json::from_slice(&answer("HEAD", r)).unwrap();
        let wire = STANDARD
            .decode(v["result"]["response"].as_str().unwrap())
            .unwrap();
        assert_eq!(wire,b"HTTP/1.1 299 status code 299\r\nConnection: close\r\nContent-Length: 2\r\nContent-Type: text/plain\r\nX-Kind: app\r\n\r\n");
        let v: Value =
            serde_json::from_slice(&answer("HEAD", Response::new(vec![0; 40961]))).unwrap();
        assert_eq!(v["error"]["code"], "Failed");
    }
    #[test]
    fn empty_post_length_precedes_application_headers() {
        let r = Response::builder()
            .status(203)
            .header("x-kind", "app")
            .body(Vec::new())
            .unwrap();
        let v: Value = serde_json::from_slice(&answer("POST", r)).unwrap();
        let wire = STANDARD
            .decode(v["result"]["response"].as_str().unwrap())
            .unwrap();
        assert_eq!(wire,b"HTTP/1.1 203 Non-Authoritative Information\r\nConnection: close\r\nContent-Length: 0\r\nX-Kind: app\r\n\r\n");
    }
}
