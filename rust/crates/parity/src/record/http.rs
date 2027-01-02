//! Forward in both directions independently, including 100-continue, connection
//! reuse and upgrades. Framing is decoded off the wire, never used to forward.
use std::io::{self, Read, Write};
use std::net::{Shutdown, SocketAddr, TcpStream};
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::thread;
use std::time::Duration;

use anyhow::{Context, Result, bail, ensure};
use httparse::{EMPTY_HEADER, Header, Request, Response, Status};
use serde::Serialize;

use super::redact::{self, Bytes};

#[derive(Default)]
pub(super) struct Budget {
    bytes: AtomicUsize,
}

#[derive(Default)]
pub(super) struct Stream {
    pub exchanges: Vec<Exchange>,
    pub skipped: Vec<&'static str>,
}

#[derive(serde::Deserialize, Serialize)]
pub(super) struct Exchange {
    pub order: u64,
    pub(super) method: String,
    pub(super) target: String,
    pub(super) request: Message,
    pub(super) status: u16,
    pub(super) response: Message,
}

#[derive(serde::Deserialize, Serialize)]
pub(super) struct Message {
    // Negative transport fixtures half-close after sending fewer bytes than
    // declared. Preserve that distinction from a complete short request.
    pub(super) missing_bytes: usize,
    // Before redaction. This lets replay check the framing even if the
    // original field (e.g. an encrypted export) is intentionally absent.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub(super) body_bytes: Option<usize>,
    pub(super) headers: Vec<(String, Bytes)>,
    pub(super) body: Bytes,
    pub(super) trailers: Vec<(String, Bytes)>,
}

#[derive(Default)]
struct Wire {
    data: Vec<u8>,
    // (exclusive end offset, arrival order) for each request-side read.
    arrivals: Vec<(usize, u64)>,
}

fn copy(mut from: &TcpStream, mut to: &TcpStream, budget: &Budget, requests: bool) -> Result<Wire> {
    let mut wire = Wire::default();
    let mut buf = [0; 16384];
    loop {
        let n = match from.read(&mut buf) {
            Ok(0) => break,
            Ok(n) => n,
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(e) if e.kind() == io::ErrorKind::ConnectionReset => break,
            Err(e) => return Err(e.into()),
        };
        ensure!(
            budget.bytes.fetch_add(n, Ordering::Relaxed) + n <= 128 * 1024 * 1024,
            "recording exceeds 128 MiB per simulator launch"
        );
        if requests {
            wire.arrivals.push((wire.data.len() + n, super::now()));
        }
        wire.data.extend_from_slice(&buf[..n]);
        to.write_all(&buf[..n])?;
    }
    Ok(wire)
}

pub(super) fn relay(
    client: TcpStream,
    endpoint: SocketAddr,
    budget: Arc<Budget>,
) -> Result<Stream> {
    let server = TcpStream::connect_timeout(&endpoint, Duration::from_secs(2))?;
    for socket in [&client, &server] {
        socket.set_nodelay(true)?;
        socket.set_write_timeout(Some(Duration::from_secs(30)))?;
    }
    let (requests, responses) = thread::scope(|scope| -> Result<_> {
        let input = scope.spawn(|| {
            let result = copy(&client, &server, &budget, true);
            let _ = server.shutdown(Shutdown::Write);
            result
        });
        let output = copy(&server, &client, &budget, false);
        // Wake an idle keep-alive reader when the owned simulator shuts down.
        let _ = client.shutdown(Shutdown::Both);
        let input = input
            .join()
            .map_err(|_| anyhow::anyhow!("request relay panicked"))?;
        Ok((input?, output?))
    })?;
    parse(&requests, &responses.data)
}

fn complete<T>(status: Status<T>) -> Result<T> {
    match status {
        Status::Complete(t) => Ok(t),
        Status::Partial => bail!("incomplete HTTP recording"),
    }
}

fn parse(requests: &Wire, mut responses: &[u8]) -> Result<Stream> {
    let mut stream = Stream::default();
    let mut input = requests.data.as_slice();
    if input.starts_with(&[0x16, 0x03]) {
        stream.skipped.push("TLS");
        return Ok(stream);
    }
    let mut arrivals = requests.arrivals.iter().peekable();
    while !input.is_empty() {
        let offset = requests.data.len() - input.len();
        while arrivals.peek().is_some_and(|(end, _)| *end <= offset) {
            arrivals.next();
        }
        let order = arrivals.peek().context("missing request order")?.1;
        let mut req_headers = [EMPTY_HEADER; 128];
        let mut req = Request::new(&mut req_headers);
        let n = complete(req.parse(input)?)?;
        input = &input[n..];
        let method = req.method.context("missing method")?;
        let target = redact::target(req.path.context("missing path")?);
        let operation = req
            .headers
            .iter()
            .find(|h| h.name.eq_ignore_ascii_case("x-amz-target"))
            .map(|h| h.value);
        let policy = redact::Payload::for_target(method, &target, operation);
        let request = message(req.headers, &mut input, false, false, policy)?;
        loop {
            let mut res_headers = [EMPTY_HEADER; 128];
            let mut res = Response::new(&mut res_headers);
            let n = complete(res.parse(responses)?)?;
            responses = &responses[n..];
            let status = res.code.context("missing status")?;
            if status == 101 {
                stream.skipped.push("HTTP upgrade");
                return Ok(stream);
            }
            if status < 200 {
                continue;
            }
            let empty = method == "HEAD" || matches!(status, 204 | 304);
            let response = message(res.headers, &mut responses, empty, true, policy)?;
            stream.exchanges.push(Exchange {
                order,
                method: method.into(),
                target,
                request,
                status,
                response,
            });
            break;
        }
    }
    ensure!(responses.is_empty(), "response without a request");
    Ok(stream)
}

fn fields(headers: &[Header]) -> Vec<(String, Bytes)> {
    headers
        .iter()
        .map(|h| (h.name.into(), redact::header(h.name, h.value)))
        .collect()
}

fn take<'a>(data: &mut &'a [u8], n: usize) -> Result<&'a [u8]> {
    let (part, tail) = data.split_at_checked(n).context("incomplete HTTP body")?;
    *data = tail;
    Ok(part)
}

fn message(
    headers: &[Header],
    data: &mut &[u8],
    empty: bool,
    response: bool,
    policy: redact::Payload,
) -> Result<Message> {
    let raw = payload(headers, data, empty, response)?;
    Ok(Message {
        missing_bytes: raw.missing_bytes,
        body_bytes: Some(raw.body.len()),
        headers: fields(headers),
        body: policy.clean(&raw.body)?,
        trailers: raw.trailers,
    })
}

pub(super) struct Reply {
    pub status: u16,
    pub headers: Vec<(String, Bytes)>,
    pub raw: Body,
}

pub(super) struct Body {
    missing_bytes: usize,
    pub body: Vec<u8>,
    pub trailers: Vec<(String, Bytes)>,
}

// Only the caller holding the fresh child can use unredacted response data.
// Reply deliberately has no Serialize or Debug implementation.
pub(super) fn reply(method: &str, mut data: &[u8]) -> Result<Reply> {
    loop {
        let mut buf = [EMPTY_HEADER; 128];
        let mut res = Response::new(&mut buf);
        let n = complete(res.parse(data)?)?;
        data = &data[n..];
        let status = res.code.context("missing status")?;
        if status < 200 {
            continue;
        }
        let empty = method == "HEAD" || matches!(status, 204 | 304);
        let raw = payload(res.headers, &mut data, empty, true)?;
        ensure!(data.is_empty(), "unexpected extra response");
        return Ok(Reply {
            status,
            headers: fields(res.headers),
            raw,
        });
    }
}

fn payload(headers: &[Header], data: &mut &[u8], empty: bool, response: bool) -> Result<Body> {
    let header = |key: &str| {
        headers
            .iter()
            .find(|h| h.name.eq_ignore_ascii_case(key))
            .map(|h| h.value)
    };
    let mut missing_bytes = 0;
    let mut trailers = Vec::new();
    let mut chunks = Vec::new();
    let body = if empty {
        &[][..]
    } else if let Some(encoding) = header("transfer-encoding") {
        ensure!(
            encoding.eq_ignore_ascii_case(b"chunked"),
            "unsupported transfer encoding"
        );
        loop {
            let (n, size) = complete(
                httparse::parse_chunk_size(data)
                    .map_err(|_| anyhow::anyhow!("invalid chunk size"))?,
            )?;
            take(data, n)?;
            if size == 0 {
                let mut buf = [EMPTY_HEADER; 128];
                let (n, end) = complete(httparse::parse_headers(data, &mut buf)?)?;
                trailers = fields(end);
                take(data, n)?;
                break;
            }
            chunks.extend_from_slice(take(data, size.try_into()?)?);
            ensure!(take(data, 2)? == b"\r\n", "invalid chunk terminator");
        }
        chunks.as_slice()
    } else if let Some(length) = header("content-length") {
        let size: usize = std::str::from_utf8(length)?.parse()?;
        if !response && data.len() < size {
            missing_bytes = size - data.len();
            std::mem::take(data)
        } else {
            take(data, size)?
        }
    } else if response {
        std::mem::take(data)
    } else {
        &[][..]
    };
    ensure!(
        body.is_empty()
            || header("content-encoding").is_none_or(|s| s.eq_ignore_ascii_case(b"identity")),
        "encoded message requires redaction before recording"
    );
    Ok(Body {
        missing_bytes,
        body: body.to_vec(),
        trailers,
    })
}

#[test]
fn pairs_keepalive_messages_without_treating_head_length_as_body() -> Result<()> {
    let data =
        b"HEAD / HTTP/1.1\r\n\r\nPUT /b/k HTTP/1.1\r\nContent-Length: 2\r\n\r\n\xff\x00".to_vec();
    let wire = Wire {
        arrivals: vec![(4, 1), (data.len(), 3)],
        data,
    };
    let response = b"HTTP/1.1 200 OK\r\nContent-Length: 12\r\n\r\nHTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 400 Bad Request\r\nTransfer-Encoding: chunked\r\nSet-Cookie: a\r\nSet-Cookie: b\r\n\r\n1\r\nx\r\n2\r\nyz\r\n0\r\nFinal: end\r\n\r\n";
    let stream = parse(&wire, response)?;
    assert_eq!(stream.exchanges.len(), 2);
    let item = &stream.exchanges[1];
    assert_eq!((item.order, item.status), (3, 400));
    assert_eq!(item.response.headers.len(), 3);
    assert_eq!(item.response.trailers.len(), 1);
    assert_eq!(serde_json::to_value(&item.response.body)?, "xyz");
    assert_eq!(serde_json::to_value(&item.request.body)?["base64"], "/wA=");
    assert!(parse(&wire, &response[..response.len() - 1]).is_err());
    Ok(())
}

#[test]
fn protects_both_directions_only_for_the_matching_service() -> Result<()> {
    for (path, field, mask) in [
        (
            "/_simulator/providers/azure-keyvault/lab/Secrets/pw?api-version=7.6",
            "value",
            true,
        ),
        (
            "/_simulator/providers/azure-keyvault/lab/keys/upload/import",
            "d",
            true,
        ),
        (
            "/_simulator/providers/gcp/secretmanager/v1/projects/p/secrets/s:addVersion",
            "data",
            true,
        ),
        (
            "/_simulator/providers/gcp/parametermanager/v1/items:render",
            "renderedPayload",
            true,
        ),
        ("/_simulator/providers/gcp/storage/v1", "data", false),
        ("/model/local/converse", "text", true),
        ("/applications/app/conversations?sync", "userMessage", true),
        (
            "/_simulator/providers/aws/applications/app/conversations?sync",
            "systemMessage",
            true,
        ),
        ("/applications/app/indices", "displayName", false),
        ("/_simulator/providers/aws/bucket/secrets", "value", false),
    ] {
        let body = format!(r#"{{"{field}":"fixture"}}"#);
        let suffix = format!("Content-Length: {}\r\n\r\n{body}", body.len());
        let data = format!("POST {path} HTTP/1.1\r\n{suffix}").into_bytes();
        let wire = Wire {
            arrivals: vec![(data.len(), 1)],
            data,
        };
        let response = format!("HTTP/1.1 200 OK\r\n{suffix}");
        let stream = parse(&wire, response.as_bytes())?;
        let item = &stream.exchanges[0];
        for msg in [&item.request, &item.response] {
            assert_eq!(
                serde_json::to_string(&msg.body)?.contains("fixture"),
                !mask,
                "{path}"
            );
        }
    }
    Ok(())
}

#[test]
fn records_short_requests_with_their_response_but_rejects_missing_responses() -> Result<()> {
    let data = b"POST / HTTP/1.1\r\nContent-Length: 22\r\n\r\n{}".to_vec();
    let wire = Wire {
        arrivals: vec![(data.len(), 1)],
        data,
    };
    let stream = parse(
        &wire,
        b"HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n",
    )?;
    let item = &stream.exchanges[0];
    assert_eq!(item.status, 400);
    assert_eq!(item.request.missing_bytes, 20);
    assert_eq!(serde_json::to_value(&item.request.body)?, "{}");
    assert!(parse(&wire, b"").is_err());
    assert!(
        parse(
            &wire,
            b"HTTP/1.1 400 Bad Request\r\nContent-Length: 8\r\n\r\nbad"
        )
        .is_err()
    );
    Ok(())
}

#[test]
fn protects_secure_ssm_parameters_in_requests_and_mixed_batches() -> Result<()> {
    for (op, body, reply) in [
        (
            "AmazonSSM.PutParameter",
            r#"{"Name":"x","Value":"private","Type":"SecureString"}"#,
            r#"{"Version":1}"#,
        ),
        (
            "AmazonSSM.PutParameter",
            r#"{"Overwrite":true,"Value":"private"}"#,
            r#"{"Version":2}"#,
        ),
        (
            "AmazonSSM.PutParameter",
            r#"{"Type":"String","Value":"public"}"#,
            r#"{"Version":3}"#,
        ),
        (
            "AmazonSSM.GetParameter",
            r#"{"WithDecryption":true}"#,
            r#"{"Parameter":{"Type":"SecureString","Value":"private"}}"#,
        ),
        (
            "AmazonSSM.GetParameters",
            r#"{}"#,
            r#"{"Parameters":[{"Type":"SecureString","Value":"private"},{"Value":"public","Type":"StringList"}]}"#,
        ),
        (
            "Example.Put",
            r#"{"Type":"SecureString","Value":"public"}"#,
            r#"{}"#,
        ),
    ] {
        let data = format!(
            "POST / HTTP/1.1\r\nx-amz-target: {op}\r\nContent-Length: {}\r\n\r\n{body}",
            body.len()
        )
        .into_bytes();
        let wire = Wire {
            arrivals: vec![(data.len(), 1)],
            data,
        };
        let response = format!(
            "HTTP/1.1 200 OK\r\nContent-Length: {}\r\n\r\n{reply}",
            reply.len()
        );
        let stream = parse(&wire, response.as_bytes())?;
        let saved = serde_json::to_string(&stream.exchanges)?;
        assert!(!saved.contains("private"), "{op}");
        assert_eq!(
            saved.contains("public"),
            body.contains("public") || reply.contains("public"),
            "{op}"
        );
    }
    Ok(())
}
