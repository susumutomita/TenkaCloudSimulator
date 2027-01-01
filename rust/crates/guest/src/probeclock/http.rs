//! Authenticate all local probe replies, including handler errors.
use super::{Clock, valid_nonce};
use ::http::{Request, Response, header::CONTENT_TYPE};
use sha2_mac::{Digest, Sha256};
use std::{borrow::Cow, fmt::Write};

const NONCE: &str = "x-simulator-clock-nonce";
const PLAIN: &str = "text/plain; charset=utf-8";

fn error(code: u16, message: &str) -> Response<Vec<u8>> {
    Response::builder()
        .status(code)
        .header(CONTENT_TYPE, PLAIN)
        .header("x-content-type-options", "nosniff")
        .body(format!("{message}\n").into_bytes())
        .expect("fixed error headers")
}

// Like URL.EscapedPath, retain legal wire escapes, including their case.
// Re-escape the decoded path only if Go cannot use the raw spelling.
fn escaped(path: &str) -> Option<Cow<'_, str>> {
    fn plain(byte: u8) -> bool {
        byte.is_ascii_alphanumeric() || b"$&+,-./:;=@_~".contains(&byte)
    }
    let keep = path.bytes().all(|b| plain(b) || b"!'()*[]%".contains(&b));
    let mut out = String::new();
    let mut bytes = path.bytes();
    while let Some(mut b) = bytes.next() {
        if b == b'%' {
            let hi = (bytes.next()? as char).to_digit(16)?;
            let lo = (bytes.next()? as char).to_digit(16)?;
            b = (hi * 16 + lo) as u8;
        }
        if !keep {
            if plain(b) {
                out.push(b as char);
            } else {
                write!(out, "%{b:02X}").ok()?;
            }
        }
    }
    Some(if keep {
        Cow::Borrowed(path)
    } else {
        Cow::Owned(out)
    })
}

impl Clock {
    /// For transports that already limit incoming requests.
    /// Only the exact JSON media type survives. A signed error is plain text.
    pub fn signed_handler(
        &self,
        request: Request<Vec<u8>>,
        next: impl FnOnce(Request<Vec<u8>>) -> Response<Vec<u8>>,
    ) -> Response<Vec<u8>> {
        self.signed_reader(request.map(std::io::Cursor::new), next)
    }

    /// Authenticate the nonce shape before reading any input. The extra byte
    /// distinguishes exactly-at-limit requests from overlong streams.
    pub fn signed_reader(
        &self,
        request: Request<impl std::io::Read>,
        next: impl FnOnce(Request<Vec<u8>>) -> Response<Vec<u8>>,
    ) -> Response<Vec<u8>> {
        match self.begin(request) {
            Ok((header, req)) => self.finish(header, next(req)),
            Err(reason) => error(400, reason),
        }
    }

    /// Share request validation and reply authentication with the synchronous
    /// entry point, allowing owner cleanup to be awaited without blocking.
    pub async fn signed_handler_async<F: Future<Output = Response<Vec<u8>>>>(
        &self,
        request: Request<Vec<u8>>,
        next: impl FnOnce(Request<Vec<u8>>) -> F,
    ) -> Response<Vec<u8>> {
        match self.begin(request.map(std::io::Cursor::new)) {
            Ok((header, req)) => self.finish(header, next(req).await),
            Err(reason) => error(400, reason),
        }
    }

    fn begin(
        &self,
        request: Request<impl std::io::Read>,
    ) -> Result<(String, Request<Vec<u8>>), &'static str> {
        use std::io::Read;
        let (parts, stream) = request.into_parts();
        let Some(nonce) = parts
            .headers
            .get(NONCE)
            .and_then(|v| v.to_str().ok())
            .filter(|v| valid_nonce(v))
        else {
            return Err("Clock nonce required");
        };
        let mut raw = Vec::new();
        if stream.take(8193).read_to_end(&mut raw).is_err() || raw.len() > 8192 {
            return Err("Clock request exceeds bound");
        }
        let Some(path) = escaped(parts.uri.path()) else {
            return Err("Bad Request");
        };
        let digest = super::hex(&Sha256::digest(&raw));
        let header = format!(
            "TCS-RESPONSE-3\n{}\n{nonce}\n{}\n{path}\n{digest}\n",
            self.domain, parts.method
        );
        Ok((header, Request::from_parts(parts, raw)))
    }

    fn finish(&self, mut header: String, mut reply: Response<Vec<u8>>) -> Response<Vec<u8>> {
        let body = reply.body();
        if body.len() > 65536 {
            return error(500, "Clock reply exceeds bound");
        }
        write!(header, "{}\n{}\n", reply.status().as_u16(), body.len()).expect("writing to string");
        let mac = self.authenticate(&header, body);
        let headers = reply.headers_mut();
        let content = if headers
            .get(CONTENT_TYPE)
            .is_some_and(|v| v == "application/json")
        {
            "application/json"
        } else {
            PLAIN
        };
        headers.insert(CONTENT_TYPE, ::http::HeaderValue::from_static(content));
        headers.insert(
            "x-content-type-options",
            ::http::HeaderValue::from_static("nosniff"),
        );
        headers.insert(
            "x-simulator-clock-domain",
            self.domain.parse().expect("hex domain"),
        );
        headers.insert("x-simulator-clock-mac", mac.parse().expect("hex MAC"));
        reply
    }
}
