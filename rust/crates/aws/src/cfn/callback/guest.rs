//! Decode the local Python http.client bridge for one callback host. There
//! is no network transport; other frames belong to the enclosing exchange.
use crate::parameters::wire::{Fields, normalize};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde_json::json;

pub(crate) enum Call {
    Connect,
    Send {
        headers: http::HeaderMap,
        method: String,
        uri: String,
        body: Vec<u8>,
    },
}

pub(crate) fn read(body: &[u8], host: &str) -> Option<Call> {
    let data = normalize(body);
    let Fields(fields) = serde_json::from_slice(&data).ok()?;
    let (mut scheme, mut target, mut operation) = (String::new(), String::new(), String::new());
    let mut port = 0i64;
    let mut request = Vec::new();
    for (key, value) in fields {
        let raw = value.get();
        let key = key.to_ascii_lowercase();
        match key.as_str() {
            "operation" | "host" | "scheme" | "service" | "timeout" | "port" if raw == "null" => {
                continue;
            }
            "service" => continue,
            "operation" => operation = serde_json::from_str(raw).ok()?,
            "host" => target = serde_json::from_str(raw).ok()?,
            "scheme" => scheme = serde_json::from_str(raw).ok()?,
            "port" => port = raw.parse().ok()?,
            "timeout" => {
                serde_json::from_str::<f64>(raw).ok()?;
            }
            "request" => {
                request = if raw.starts_with('"') {
                    let text = serde_json::from_str::<String>(raw).ok()?;
                    STANDARD.decode(text.replace(['\r', '\n'], "")).ok()?
                } else {
                    serde_json::from_str::<Option<Vec<u8>>>(raw)
                        .ok()?
                        .unwrap_or_default()
                };
            }
            _ => return None,
        }
    }
    if target != host || scheme != "https" || port != 443 {
        return None;
    }
    match operation.as_str() {
        "Connect" => Some(Call::Connect),
        "Send" if request.len() <= 40 << 10 => parse(&request, host),
        _ => None,
    }
}

fn line<'a>(raw: &mut &'a [u8]) -> Option<&'a [u8]> {
    let i = raw.iter().position(|b| *b == b'\n')?;
    let head = &raw[..i];
    *raw = &raw[i + 1..];
    Some(head.strip_suffix(b"\r").unwrap_or(head))
}

fn parse(mut raw: &[u8], host: &str) -> Option<Call> {
    let start = std::str::from_utf8(line(&mut raw)?).ok()?;
    let (method, rest) = start.split_once(' ')?;
    let (uri, version) = rest.split_once(' ')?;
    http::Method::from_bytes(method.as_bytes()).ok()?;
    if !matches!(version, "HTTP/1.1" | "HTTP/1.0")
        || !(uri.starts_with('/') || uri == "*")
        || uri.bytes().any(|b| b.is_ascii_control() || b == b' ')
    {
        return None;
    }
    let mut headers = http::HeaderMap::new();
    loop {
        let field = line(&mut raw)?;
        if field.is_empty() {
            break;
        }
        let i = field.iter().position(|b| *b == b':')?;
        let name = http::HeaderName::from_bytes(&field[..i]).ok()?;
        let value = http::HeaderValue::from_bytes(field[i + 1..].trim_ascii()).ok()?;
        headers.append(name, value);
    }
    if headers.get_all("host").iter().count() != 1 {
        return None;
    }
    let authority = headers.get("host")?.to_str().ok()?.to_ascii_lowercase();
    if authority.strip_suffix(":443").unwrap_or(&authority) != host {
        return None;
    }
    let mut lengths = headers.get_all("content-length").iter();
    let length = if let Some(first) = lengths.next() {
        if lengths.any(|v| v != first) || !first.as_bytes().iter().all(u8::is_ascii_digit) {
            return None;
        }
        first.to_str().ok()?.parse::<usize>().ok()?
    } else {
        0
    };
    let mut encodings = headers.get_all("transfer-encoding").iter();
    let body = if let Some(encoding) = encodings.next() {
        if version != "HTTP/1.1"
            || encodings.next().is_some()
            || !encoding.as_bytes().eq_ignore_ascii_case(b"chunked")
        {
            return None;
        }
        chunks(raw)?
    } else {
        if raw.len() != length {
            return None;
        }
        raw.to_vec()
    };
    Some(Call::Send {
        headers,
        method: method.into(),
        uri: uri.into(),
        body,
    })
}

fn chunks(mut raw: &[u8]) -> Option<Vec<u8>> {
    let mut body = Vec::new();
    loop {
        let head = line(&mut raw)?;
        let size = head.split(|b| *b == b';').next()?;
        if size.len() > 16 || !size.iter().all(u8::is_ascii_hexdigit) {
            return None;
        }
        let n = usize::from_str_radix(std::str::from_utf8(size).ok()?, 16).ok()?;
        if n == 0 {
            break;
        }
        body.extend_from_slice(raw.get(..n)?);
        raw = raw[n..].strip_prefix(b"\r\n")?;
    }
    loop {
        let trailer = line(&mut raw)?;
        if trailer.is_empty() {
            break;
        }
        let i = trailer.iter().position(|b| *b == b':')?;
        http::HeaderName::from_bytes(&trailer[..i]).ok()?;
        http::HeaderValue::from_bytes(&trailer[i + 1..]).ok()?;
    }
    raw.is_empty().then_some(body)
}

pub(super) fn answer(method: &str, status: u16, text: &str) -> Vec<u8> {
    let status = http::StatusCode::from_u16(status).expect("callback status");
    let mut raw = format!(
        "HTTP/1.1 {status}\r\nConnection: close\r\nContent-Length: {}\r\nContent-Type: text/plain\r\n\r\n",
        text.len()
    );
    if method != "HEAD" {
        raw.push_str(text);
    }
    json!({"result":{"response":STANDARD.encode(raw)}})
        .to_string()
        .into_bytes()
}
