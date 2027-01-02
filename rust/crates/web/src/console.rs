//! Native console assets. The caller checks access and remaps the login GET
//! before dispatch. The browser build loads these assets from its host.
#![cfg(not(target_family = "wasm"))]

use base64::{Engine as _, engine::general_purpose::STANDARD_NO_PAD};
use http::{Method, Request, Response, StatusCode, header};
use std::io::Write;
use std::ops::Range;

const INDEX: &str = include_str!("../../../../internal/server/web/index.html");
const CSP: &str = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; font-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; sandbox allow-scripts allow-same-origin allow-downloads allow-forms";
const HTML: &str = "text/html; charset=utf-8";
const TEXT: &str = "text/plain; charset=utf-8";

/// Fresh entropy supplied by Host::random for this request only.
#[derive(Clone)]
pub struct StyleNonce(pub [u8; 30]);

type Reply = Response<Vec<u8>>;
type Input = Request<Vec<u8>>;

// Go's ServeMux canonicalizes the directory before StripPrefix and FileServer.
pub(crate) fn root_redirect(request: &Input, location: &str) -> Reply {
    let mut reply = redirect(location, request);
    *reply.status_mut() = StatusCode::TEMPORARY_REDIRECT;
    if matches!(*request.method(), Method::GET | Method::HEAD) {
        reply
            .headers_mut()
            .insert(header::CONTENT_TYPE, header::HeaderValue::from_static(HTML));
        if request.method() == Method::GET {
            let target = reply.headers()[header::LOCATION]
                .to_str()
                .unwrap()
                .replace('&', "&amp;")
                .replace('<', "&lt;")
                .replace('>', "&gt;")
                .replace('"', "&#34;")
                .replace('\'', "&#39;");
            *reply.body_mut() =
                format!("<a href=\"{target}\">Temporary Redirect</a>.\n\n").into_bytes();
        }
    }
    finish(request, reply)
}

pub fn serve(request: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
    if request.uri().path() == "/_simulator/console" {
        return Some(root_redirect(request, "/_simulator/console/"));
    }
    let path = request.uri().path().strip_prefix("/_simulator/console/")?;
    let reply = match path {
        "" if read_method(request) => page(request),
        "index.html" => redirect("./", request),
        name if name.ends_with("/index.html") => redirect("./", request),
        name => match asset(name.trim_end_matches('/')) {
            Some(_) if name.ends_with('/') => {
                redirect(&format!("../{}", name.trim_end_matches('/')), request)
            }
            Some((mime, data)) => file(request, mime, data),
            None => error(StatusCode::NOT_FOUND, "404 page not found\n"),
        },
    };
    Some(finish(request, reply))
}

pub(crate) fn finish(request: &Input, mut reply: Reply) -> Reply {
    // net/http removes Cache-Control on FileServer errors.
    let cache = !matches!(
        reply.status(),
        StatusCode::NOT_FOUND | StatusCode::RANGE_NOT_SATISFIABLE
    );
    let headers = reply.headers_mut();
    headers.insert("x-tenkacloud-simulator", "true".parse().unwrap());
    headers.insert(header::X_CONTENT_TYPE_OPTIONS, "nosniff".parse().unwrap());
    headers.insert(header::REFERRER_POLICY, "no-referrer".parse().unwrap());
    headers
        .entry(header::CONTENT_SECURITY_POLICY)
        .or_insert(CSP.parse().unwrap());
    if cache {
        headers.insert(header::CACHE_CONTROL, "no-store".parse().unwrap());
    }
    if request.method() == Method::HEAD {
        if !reply.body().is_empty() {
            let length = reply.body().len();
            reply
                .headers_mut()
                .entry(header::CONTENT_LENGTH)
                .or_insert(length.into());
        }
        reply.body_mut().clear();
    }
    reply
}

fn asset(name: &str) -> Option<(&'static str, &'static [u8])> {
    Some(match name {
        "" => (HTML, INDEX.as_bytes()),
        "app.js" => (
            "text/javascript; charset=utf-8",
            include_bytes!("../../../../internal/server/web/app.js"),
        ),
        "app.css" => (
            "text/css; charset=utf-8",
            include_bytes!("../../../../internal/server/web/app.css"),
        ),
        "app.js.LEGAL.txt" => (
            TEXT,
            include_bytes!("../../../../internal/server/web/app.js.LEGAL.txt"),
        ),
        "app.css.LEGAL.txt" => (
            TEXT,
            include_bytes!("../../../../internal/server/web/app.css.LEGAL.txt"),
        ),
        _ => return None,
    })
}

pub(crate) fn redirect(location: &str, request: &Input) -> Reply {
    let mut location = location.to_owned();
    if let Some(query) = request.uri().query().filter(|q| !q.is_empty()) {
        location.push('?');
        location.push_str(query);
    }
    Response::builder()
        .status(StatusCode::MOVED_PERMANENTLY)
        .header(header::LOCATION, location)
        .body(Vec::new())
        .unwrap()
}

pub(crate) fn error(status: StatusCode, message: &str) -> Reply {
    Response::builder()
        .status(status)
        .header(header::CONTENT_TYPE, TEXT)
        .body(message.as_bytes().to_vec())
        .unwrap()
}

fn read_method(request: &Input) -> bool {
    matches!(*request.method(), Method::GET | Method::HEAD)
}

fn page(request: &Input) -> Reply {
    let Some(bytes) = request.extensions().get::<StyleNonce>() else {
        return error(
            StatusCode::INTERNAL_SERVER_ERROR,
            "Console policy unavailable\n",
        );
    };
    let nonce = STANDARD_NO_PAD.encode(&bytes.0[..24]);
    let csp = CSP.replacen(
        "style-src 'self';",
        &format!("style-src 'self' 'nonce-{nonce}';"),
        1,
    );
    let body = if request.method() == Method::GET {
        INDEX
            .replacen(
                "<head>",
                &format!("<head><meta name=\"editor-style-nonce\" content=\"{nonce}\">"),
                1,
            )
            .into_bytes()
    } else {
        Vec::new()
    };
    Response::builder()
        .header(header::CONTENT_TYPE, HTML)
        .header(header::CONTENT_SECURITY_POLICY, csp)
        .body(body)
        .unwrap()
}

pub(crate) fn file(request: &Input, mime: &str, data: &[u8]) -> Reply {
    // Embedded files have neither an ETag nor a modification time.
    let get = |name| {
        request
            .headers()
            .get(name)
            .and_then(|v| v.to_str().ok())
            .unwrap_or("")
    };
    let wildcard = |value: &str| value.trim_start_matches([',', ' ', '\t']).starts_with('*');
    if !get(header::IF_MATCH).is_empty() && !wildcard(get(header::IF_MATCH)) {
        return Response::builder()
            .status(StatusCode::PRECONDITION_FAILED)
            .body(Vec::new())
            .unwrap();
    }
    if wildcard(get(header::IF_NONE_MATCH)) {
        return Response::builder()
            .status(if read_method(request) {
                StatusCode::NOT_MODIFIED
            } else {
                StatusCode::PRECONDITION_FAILED
            })
            .body(Vec::new())
            .unwrap();
    }
    let range = if read_method(request) && !get(header::IF_RANGE).is_empty() {
        ""
    } else {
        get(header::RANGE)
    };
    let ranges = match parse_ranges(range, data.len()) {
        Ok(ranges) => ranges,
        Err(message) => {
            let mut reply = error(StatusCode::RANGE_NOT_SATISFIABLE, message);
            if message == NO_OVERLAP {
                reply.headers_mut().insert(
                    header::CONTENT_RANGE,
                    format!("bytes */{}", data.len()).parse().unwrap(),
                );
            }
            return reply;
        }
    };
    let mut response = Response::builder().header(header::ACCEPT_RANGES, "bytes");
    let body = match ranges.as_slice() {
        [] => data,
        [part] => {
            response = response
                .status(StatusCode::PARTIAL_CONTENT)
                .header(header::CONTENT_RANGE, content_range(part, data.len()));
            &data[part.clone()]
        }
        _ => return multipart(request, mime, data, &ranges),
    };
    response
        .header(header::CONTENT_TYPE, mime)
        .header(header::CONTENT_LENGTH, body.len())
        .body(if request.method() == Method::HEAD {
            Vec::new()
        } else {
            body.to_vec()
        })
        .unwrap()
}

fn content_range(r: &Range<usize>, size: usize) -> String {
    format!("bytes {}-{}/{size}", r.start, r.end - 1)
}

fn multipart(request: &Input, mime: &str, data: &[u8], ranges: &[Range<usize>]) -> Reply {
    let Some(bytes) = request.extensions().get::<StyleNonce>() else {
        return error(StatusCode::INTERNAL_SERVER_ERROR, "Console unavailable\n");
    };
    // Go's multipart writer uses a 60-character lowercase hex boundary.
    let mut boundary = String::with_capacity(60);
    for octet in bytes.0 {
        use std::fmt::Write as _;
        write!(boundary, "{octet:02x}").unwrap();
    }
    let mut body = Vec::new();
    for part in ranges {
        write!(
            body,
            "--{boundary}\r\nContent-Range: {}\r\nContent-Type: {mime}\r\n\r\n",
            content_range(part, data.len())
        )
        .unwrap();
        body.extend_from_slice(&data[part.clone()]);
        body.extend_from_slice(b"\r\n");
    }
    write!(body, "--{boundary}--\r\n").unwrap();
    Response::builder()
        .status(StatusCode::PARTIAL_CONTENT)
        .header(header::ACCEPT_RANGES, "bytes")
        .header(
            header::CONTENT_TYPE,
            format!("multipart/byteranges; boundary={boundary}"),
        )
        .header(header::CONTENT_LENGTH, body.len())
        .body(body)
        .unwrap()
}

const INVALID: &str = "invalid range\n";
const NO_OVERLAP: &str = "invalid range: failed to overlap\n";

// Match Go's default 200-range bound and fallback for oversized responses.
fn parse_ranges(value: &str, size: usize) -> Result<Vec<Range<usize>>, &'static str> {
    if value.is_empty() {
        return Ok(Vec::new());
    }
    let list = value.strip_prefix("bytes=").ok_or(INVALID)?;
    if list.split(',').count() > 200 {
        return Ok(Vec::new());
    }
    let number = |s: &str| {
        s.parse::<i64>()
            .ok()
            .and_then(|n| usize::try_from(n).ok())
            .ok_or(INVALID)
    };
    let mut parts = Vec::new();
    let mut missed = false;
    for spec in list.split(',').map(str::trim).filter(|s| !s.is_empty()) {
        let (a, b) = spec.split_once('-').ok_or(INVALID)?;
        let (a, b) = (a.trim(), b.trim());
        if a.is_empty() {
            parts.push(size.saturating_sub(number(b)?)..size);
        } else {
            let start = number(a)?;
            if start >= size {
                missed = true;
                continue;
            }
            let end = if b.is_empty() {
                size
            } else {
                number(b)?.min(size - 1) + 1
            };
            if end <= start {
                return Err(INVALID);
            }
            parts.push(start..end);
        }
    }
    if missed && parts.is_empty() {
        return Err(NO_OVERLAP);
    }
    if parts.iter().map(Range::len).sum::<usize>() > size {
        parts.clear();
    }
    Ok(parts)
}
