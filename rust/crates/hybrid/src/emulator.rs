//! The official AWS Emulator, which this simulator can run beside. Only its private
//! directory names it: there is no discovery of proxies, no name lookup, no
//! redirect and no other target.
mod client;
mod keys;

use crate::{
    Input, Reply,
    clock::{self, Ctx},
    failure::{EmulatorFailure, unanswered},
    form::{Form, escape_path},
    gate::Gate,
    provision::Word,
    sign::{Canonical, Signature, Signer, canonical_target, header, header_block, payload_hash},
};
use anyhow::{Context as _, Result, anyhow, bail};
use http::{HeaderMap, HeaderName, HeaderValue, Method, Request, Uri, header::{CONTENT_LENGTH, HOST}};
use serde_json::Value;
use std::path::Path;
use tokio::runtime::Handle;

pub use client::ANSWER_LIMIT;

/// The largest answer that a call of this simulator reads.
pub const OBJECT_LIMIT: usize = 16 << 20;
/// The largest answer that goes on to a caller.
pub const RELAYED_ANSWER: usize = 1 << 30;

/// Headers that describe one connection, not the request.
pub const CONNECTION_HEADERS: [&str; 10] = [
    "connection",
    "expect",
    "keep-alive",
    "proxy-authenticate",
    "proxy-authorization",
    "proxy-connection",
    "te",
    "trailer",
    "transfer-encoding",
    "upgrade",
];

/// Headers that Amazon S3 stores with an object.
const OBJECT_METADATA: [&str; 4] = [
    "cache-control",
    "content-disposition",
    "content-language",
    "expires",
];

pub struct Emulator {
    /// `127.0.0.1:` and the port.
    pub host: String,
    signer: Signer,
    client: client::Client,
    runtime: Handle,
    /// Closed while a sign-in has changed a user pool.
    pub pools: Gate,
}

/// A request that the operator or a role sends. The headers are those to sign,
/// without the host, the time, the token and the hash of the content.
pub struct Call<'a> {
    pub region: &'a str,
    pub service: &'a str,
    pub method: Method,
    /// The plain path. It is escaped here.
    pub path: &'a str,
    pub query: Form,
    pub headers: HeaderMap,
    pub body: Vec<u8>,
}

impl<'a> Call<'a> {
    pub fn new(region: &'a str, service: &'a str, method: Method, path: &'a str) -> Self {
        Self {
            region,
            service,
            method,
            path,
            query: Form::default(),
            headers: HeaderMap::new(),
            body: Vec::new(),
        }
    }

    #[must_use]
    pub fn header(mut self, name: &'static str, value: &str) -> Self {
        if let Ok(value) = HeaderValue::from_str(value) {
            self.headers.insert(HeaderName::from_static(name), value);
        }
        self
    }

    #[must_use]
    pub fn query(mut self, query: Form) -> Self {
        self.query = query;
        self
    }

    #[must_use]
    pub fn body(mut self, body: impl Into<Vec<u8>>) -> Self {
        self.body = body.into();
        self
    }

    /// The signed form for this host.
    pub fn compose(self, host: &str, signer: &Signer) -> Result<Input> {
        let call = self;
        if dot_segment(call.path) {
            bail!("a path with a dot segment is not signed");
        }
        let at = clock::now();
        let stamp = clock::stamp(at);
        let mut signature = Signature::fresh(call.service, call.region, at);
        let payload = payload_hash(&call.body);
        let mut headers = call.headers;
        headers.insert(HOST, host.parse()?);
        headers.insert("x-amz-date", stamp.parse()?);
        headers.insert("x-amz-content-sha256", payload.parse()?);
        if !signer.token.is_empty() {
            headers.insert("x-amz-security-token", signer.token.parse()?);
        }
        let mut names = headers.keys().map(HeaderName::as_str).collect::<Vec<_>>();
        names.sort_unstable();
        signature.headers = names.join(";");
        let query = call.query.canonical();
        let path = escape_path(call.path);
        let target = if query.is_empty() {
            path
        } else {
            format!("{path}?{query}")
        };
        let uri: Uri = target.parse().context("the target of a call")?;
        let (path, query) = canonical_target(call.service, &uri).context("the query of a call")?;
        let authorization = signature.authorization(
            signer,
            &stamp,
            &Canonical {
                method: call.method.as_str(),
                path: &path,
                query: &query,
                headers: &header_block(&signature.headers, &headers, call.body.len()),
                payload: &payload,
            },
        );
        headers.insert("authorization", authorization.parse()?);
        let mut request = Request::new(call.body);
        *request.method_mut() = call.method;
        *request.uri_mut() = uri;
        *request.headers_mut() = headers;
        Ok(request)
    }
}

/// Finds "." and ".." in a path. A server that resolves them applies a signed
/// request to another resource, such as an object in another bucket. Names in a
/// path can come from a function, a template or an archive.
pub fn dot_segment(path: &str) -> bool {
    path.split('/').any(|part| part == "." || part == "..")
}

impl Emulator {
    /// Reads the private directory of an emulator, whose name is its port.
    /// `runtime` carries the connections.
    pub fn open(directory: &Path, runtime: Handle) -> Result<Self> {
        let keys = keys::read(directory)?;
        let host = format!("127.0.0.1:{}", keys.port);
        Ok(Self {
            client: client::Client::new(keys.port, &keys.authority)?,
            host,
            signer: keys.signer,
            runtime,
            pools: Gate::default(),
        })
    }

    pub fn origin(&self) -> String {
        format!("https://{}", self.host)
    }

    pub fn operator(&self) -> &Signer {
        &self.signer
    }

    /// The key that seals what this simulator writes into a template.
    pub fn secret(&self) -> &str {
        &self.signer.secret
    }

    pub fn runtime(&self) -> &Handle {
        &self.runtime
    }

    /// Sends a finished request and reads its answer up to `limit` bytes. A thread
    /// that runs asynchronous work must use `exchange` instead.
    pub fn send(&self, ctx: &Ctx, request: Input, limit: usize) -> Result<Reply> {
        self.runtime.block_on(self.exchange(ctx, request, limit))
    }

    pub async fn exchange(&self, ctx: &Ctx, request: Input, limit: usize) -> Result<Reply> {
        ctx.check()?;
        tokio::select! {
            reply = self.client.exchange(request, limit) => reply,
            ended = ctx.end() => Err(ended.into()),
        }
    }

    pub fn call_as(&self, ctx: &Ctx, signer: &Signer, call: Call<'_>) -> Result<Reply> {
        let request = call.compose(&self.host, signer)?;
        self.send(ctx, request, OBJECT_LIMIT)
    }

    /// A bounded call of the operator: the content and the status of the answer.
    pub fn call(&self, ctx: &Ctx, call: Call<'_>) -> Result<(Vec<u8>, u16)> {
        read(self.call_as(ctx, &self.signer, call))
    }

    /// A Query API operation.
    pub fn query(
        &self,
        ctx: &Ctx,
        region: &str,
        service: &str,
        form: &Form,
    ) -> Result<(Vec<u8>, u16)> {
        let call = Call::new(region, service, Method::POST, "/")
            .header("content-type", "application/x-www-form-urlencoded")
            .body(form.encode());
        self.call(ctx, call)
    }

    /// A REST operation with a JSON body, or with none.
    pub fn rest(
        &self,
        ctx: &Ctx,
        region: &str,
        service: &str,
        method: Method,
        path: &str,
        query: Form,
        body: Option<Vec<u8>>,
    ) -> Result<(Vec<u8>, u16)> {
        read(self.signed(ctx, &self.signer, region, service, method, path, query, body))
    }

    /// Composes a new request for one identity. No header of a caller is copied.
    #[expect(clippy::too_many_arguments, reason = "the parts of one request")]
    pub fn signed(
        &self,
        ctx: &Ctx,
        signer: &Signer,
        region: &str,
        service: &str,
        method: Method,
        path: &str,
        query: Form,
        body: Option<Vec<u8>>,
    ) -> Result<Reply> {
        let mut call = Call::new(region, service, method, path).query(query);
        if let Some(body) = body {
            if service != "s3" {
                call = call.header(
                    "content-type",
                    if service == "cloudformation" {
                        "application/x-www-form-urlencoded; charset=utf-8"
                    } else {
                        "application/json"
                    },
                );
            }
            call = call.body(body);
        }
        self.call_as(ctx, signer, call)
    }

    /// An operation of an AWS JSON API. `target` is the whole X-Amz-Target. An
    /// answer without content is `Null`.
    pub fn json(
        &self,
        ctx: &Ctx,
        region: &str,
        service: &str,
        media: &str,
        target: &str,
        input: &Value,
    ) -> Result<Value> {
        let call = Call::new(region, service, Method::POST, "/")
            .header("content-type", media)
            .header("x-amz-target", target)
            .body(input.to_string());
        let operation = target.rsplit('.').next().unwrap_or_default();
        let name = || Word::received(operation);
        let (data, status) = self
            .call(ctx, call)
            .map_err(|error| error.context(unanswered(name(), "", 0)))?;
        if status != 200 {
            let failure: Value = serde_json::from_slice(&data).unwrap_or_default();
            let text = |name: &str| failure[name].as_str().unwrap_or_default();
            let kind = text("__type");
            return Err(EmulatorFailure {
                operation: operation.into(),
                code: kind.rsplit('#').next().unwrap_or_default().into(),
                message: format!("{}{}", text("message"), text("Message")),
                status,
            }
            .into());
        }
        if data.is_empty() {
            return Ok(Value::Null);
        }
        serde_json::from_slice(&data).map_err(|error| {
            anyhow::Error::from(error).context(unanswered(name(), "", status))
        })
    }

    /// Sends a request of a caller. Without a signer, the caller's own signature
    /// and host stay in place and the emulator verifies them. `payload` is the hash
    /// of the content or one of its literals. Somebody on the way can have added a
    /// header that the caller did not sign. Object metadata would stay with the
    /// object, so only what is signed goes on.
    pub fn relay(
        &self,
        ctx: &Ctx,
        from: &Input,
        signature: &Signature,
        signer: Option<&Signer>,
        payload: &str,
        body: Vec<u8>,
    ) -> Result<Reply> {
        let mut request = Request::new(body);
        *request.method_mut() = from.method().clone();
        *request.uri_mut() = from
            .uri()
            .path_and_query()
            .map_or("/", |target| target.as_str())
            .parse()?;
        for (name, value) in from.headers() {
            let text = name.as_str();
            let metadata = OBJECT_METADATA.contains(&text)
                && (signature.service != "s3" || !signature.signs(text));
            if !metadata && !CONNECTION_HEADERS.contains(&text) && text != "content-length" {
                request.headers_mut().append(name, value.clone());
            }
        }
        if request.body().is_empty()
            && from.headers().contains_key(CONTENT_LENGTH)
            && !matches!(*from.method(), Method::POST | Method::PUT | Method::PATCH)
        {
            // The client leaves this header out, but the caller may have signed it.
            request.headers_mut().insert(CONTENT_LENGTH, 0.into());
        }
        if let Some(signer) = signer {
            self.sign_again(from.uri(), &mut request, signature, signer, payload)?;
        }
        self.send(ctx, request, RELAYED_ANSWER)
    }

    fn sign_again(
        &self,
        target: &Uri,
        request: &mut Input,
        signature: &Signature,
        signer: &Signer,
        payload: &str,
    ) -> Result<()> {
        let length = request.body().len();
        let method = request.method().clone();
        let headers = request.headers_mut();
        headers.insert(HOST, self.host.parse()?);
        headers.insert("x-amz-content-sha256", payload.parse()?);
        if !signer.token.is_empty() {
            headers.insert("x-amz-security-token", signer.token.parse()?);
        }
        let mut names = headers
            .keys()
            .map(HeaderName::as_str)
            .filter(|name| name.starts_with("x-amz-") || *name == "content-type" || *name == "host")
            .collect::<Vec<_>>();
        names.sort_unstable();
        let mut signature = signature.clone();
        signature.headers = names.join(";");
        let (path, query) =
            canonical_target(&signature.service, target).ok_or_else(|| anyhow!("invalid query"))?;
        let block = header_block(&signature.headers, headers, length);
        let stamp = header(headers, "x-amz-date").to_owned();
        let authorization = signature.authorization(
            signer,
            &stamp,
            &Canonical {
                method: method.as_str(),
                path: &path,
                query: &query,
                headers: &block,
                payload,
            },
        );
        headers.insert("authorization", authorization.parse()?);
        Ok(())
    }
}

/// The content and the status of an answer. A redirect is none.
pub fn read(reply: Result<Reply>) -> Result<(Vec<u8>, u16)> {
    let reply = reply.context("the AWS Emulator is unavailable")?;
    if reply.status().is_redirection() {
        bail!("invalid AWS Emulator response");
    }
    let status = reply.status().as_u16();
    Ok((reply.into_body(), status))
}
