//! Serves a distribution under its address. The emulator applies its behaviors,
//! functions and origin access, and it evaluates and logs the web ACL. It does not
//! have every rule of the AWS managed rule groups, and it knows a request only at its
//! own address. Tenka refuses what the missing rules would block, and gives each
//! request the ID and the host name that a viewer sees.
use super::{
    below::{Below, stays},
    names::{Distributions, bindings, named},
    site::{Body, Later, Site, Viewer, collect, first, full, host, plain, set},
    waf,
};
use crate::{
    clock::{self, Ctx},
    emulator::Emulator,
    form::Form,
    ports::{Naming, Sites},
    stacks::{text_at, xml},
};
use http::{
    Extensions, HeaderMap, HeaderValue, Method, StatusCode, Uri,
    header::{CONTENT_LENGTH, TRANSFER_ENCODING},
};
use http_body_util::BodyExt;
use hyper::{Request, Response, body::Bytes};
use regex::Regex;
use serde_json::{Value, json};
use std::{
    sync::{Arc, LazyLock},
    time::Duration,
};

/// The only management operation that the service for viewers performs. A stack
/// output, an alias or a request cannot name a port.
pub const LIST: &str = "/2020-05-31/distribution";
/// The region of every request to CloudFront.
const REGION: &str = "us-east-1";
const MEDIA: &str = "application/x-amz-json-1.1";
const REQUEST_ID: &str = "x-amz-cf-id";
/// CloudFront passes the first 16 KB to WAF.
const INSPECTED: usize = 16 << 10;

static WEB_ACL: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^arn:aws:wafv2:[a-z0-9-]+:[0-9]{12}:(global|regional)/webacl/([\w-]{1,128})/([0-9a-f-]{36})$")
        .expect("a pattern of this program")
});

/// The distributions that exist now.
pub fn inventory(ctx: &Ctx, emulator: &Emulator, naming: Naming) -> Option<Distributions> {
    let ctx = ctx.within(Duration::from_secs(3));
    let call = emulator.rest(
        &ctx,
        REGION,
        "cloudfront",
        Method::GET,
        LIST,
        Form::default(),
        None,
    );
    let (list, status) = call.ok()?;
    (status == 200 && list.len() <= 2 << 20)
        .then(|| bindings(&list, naming))
        .flatten()
}

/// The sites of these distributions.
pub fn sites(emulator: &Arc<Emulator>, distributions: Distributions) -> Sites {
    let sites = distributions.into_iter();
    sites
        .map(|(address, id)| {
            let site = Distribution::new(emulator.clone(), &address, id);
            (address, Arc::new(site) as Arc<dyn Site>)
        })
        .collect()
}

pub struct Distribution {
    emulator: Arc<Emulator>,
    id: String,
    pages: Below,
}

impl Distribution {
    /// The emulator knows a distribution without a domain name of Tenka by the Host
    /// header, and then takes the whole path for the one of the viewer.
    pub fn new(emulator: Arc<Emulator>, address: &str, id: String) -> Self {
        let root = if named(address) {
            format!("/_aws/cloudfront/{id}")
        } else {
            String::new()
        };
        let pages = Below::new(emulator.clone(), root);
        Self {
            emulator,
            id,
            pages,
        }
    }

    async fn answer(&self, mut request: Request<Body>) -> Response<Body> {
        let mut random = [0; 16];
        if openssl::rand::rand_bytes(&mut random).is_err() {
            return plain(StatusCode::INTERNAL_SERVER_ERROR, "No random number");
        }
        let id: String = random.iter().map(|byte| format!("{byte:02x}")).collect();
        request.headers_mut().remove(REQUEST_ID); // CloudFront sets it.
        let mut start = Vec::new();
        if request.headers().contains_key(TRANSFER_ENCODING)
            || request
                .headers()
                .get(CONTENT_LENGTH)
                .is_some_and(|n| n != "0")
        {
            let (parts, body) = request.into_parts();
            let Ok((data, rest)) = first(body, INSPECTED).await else {
                return plain(StatusCode::BAD_REQUEST, "Invalid viewer request");
            };
            let whole = Bytes::from(data);
            start = whole[..whole.len().min(INSPECTED)].to_vec();
            request = Request::from_parts(parts, joined(whole, rest));
        }
        let found = waf::matches(request.uri(), request.headers(), &start);
        if !found.is_empty() && stays(&request) {
            let asked = Asked {
                emulator: self.emulator.clone(),
                method: request.method().clone(),
                uri: request.uri().clone(),
                headers: request.headers().clone(),
                viewer: viewer(request.extensions()),
                distribution: self.id.clone(),
                id: id.clone(),
            };
            let refused = tokio::task::spawn_blocking(move || asked.refused(&found));
            if refused.await.unwrap_or(false) {
                return refusal(&id);
            }
        }
        if let Ok(value) = HeaderValue::from_str(&id) {
            request.headers_mut().insert(REQUEST_ID, value);
        }
        with_id(self.pages.handle(request).await, &id).await
    }
}

impl Site for Distribution {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        Box::pin(self.answer(request))
    }
}

fn viewer(extensions: &Extensions) -> String {
    let viewer = extensions.get::<Viewer>();
    viewer.map_or_else(String::new, |viewer| viewer.address.ip().to_string())
}

/// A content whose first part was read already.
fn joined(start: Bytes, rest: Option<Body>) -> Body {
    match rest {
        None => full(start),
        Some(rest) => Chained {
            start: Some(start),
            rest,
        }
        .boxed_unsync(),
    }
}

struct Chained {
    start: Option<Bytes>,
    rest: Body,
}

impl hyper::body::Body for Chained {
    type Data = Bytes;
    type Error = super::site::Error;

    fn poll_frame(
        mut self: std::pin::Pin<&mut Self>,
        context: &mut std::task::Context<'_>,
    ) -> std::task::Poll<Option<Result<hyper::body::Frame<Bytes>, Self::Error>>> {
        match self.start.take() {
            Some(start) => std::task::Poll::Ready(Some(Ok(hyper::body::Frame::data(start)))),
            None => std::pin::Pin::new(&mut self.rest).poll_frame(context),
        }
    }
}

/// A request that matches a rule that the emulator does not have.
struct Asked {
    emulator: Arc<Emulator>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
    viewer: String,
    distribution: String,
    id: String,
}

impl Asked {
    fn call(&self, ctx: &Ctx, service: &str, target: &str, input: &Value) -> Option<Value> {
        let sent = self
            .emulator
            .json(ctx, REGION, service, MEDIA, target, input);
        sent.ok()
    }

    /// Whether the web ACL of the distribution blocks the request. This writes the
    /// record of it to the log of the web ACL.
    fn refused(&self, found: &[waf::Match]) -> bool {
        let ctx = Ctx::lasting(Duration::from_secs(10));
        self.decide(&ctx, found).is_some()
    }

    fn decide(&self, ctx: &Ctx, found: &[waf::Match]) -> Option<()> {
        let path = format!("{LIST}/{}", self.distribution);
        let call = self.emulator.rest(
            ctx,
            REGION,
            "cloudfront",
            Method::GET,
            &path,
            Form::default(),
            None,
        );
        let (answer, status) = call.ok()?;
        let arn = xml(&answer, |root| text_at(root, "DistributionConfig>WebACLId")).ok()?;
        let parts = WEB_ACL.captures(&arn).filter(|_| status == 200)?;
        let scope = if &parts[1] == "global" {
            "CLOUDFRONT"
        } else {
            "REGIONAL"
        };
        let stated = self.call(
            ctx,
            "wafv2",
            "AWSWAF_20190729.GetWebACL",
            &json!({"Name": parts[2], "Id": parts[3], "Scope": scope}),
        )?;
        let acl = &stated["WebACL"];
        let (rule, found) = waf::blocks(acl, found)?;
        let configured = self.call(
            ctx,
            "wafv2",
            "AWSWAF_20190729.GetLoggingConfiguration",
            &json!({"ResourceArn": arn}),
        );
        // Without a configuration, there is no log.
        let Some(configured) = configured else {
            return Some(());
        };
        let logging = &configured["LoggingConfiguration"];
        let at = i64::try_from(clock::now().unix_timestamp_nanos() / 1_000_000).unwrap_or(0);
        let refused = waf::Refused {
            method: self.method.as_str(),
            uri: &self.uri,
            headers: &self.headers,
            viewer: self.viewer.clone(),
            distribution: &self.distribution,
            id: &self.id,
            at,
        };
        let groups = logging["LogDestinationConfigs"].as_array();
        for destination in groups.into_iter().flatten().filter_map(Value::as_str) {
            let Some((_, group)) = destination.split_once(":log-group:") else {
                continue;
            };
            if !waf::keeps(logging, &found.label) {
                continue;
            }
            let group = group.strip_suffix(":*").unwrap_or(group);
            let record = waf::record(&refused, &arn, acl, logging, &rule, &found);
            // The emulator names its stream so. An error can mean that it is there.
            let stream = format!("Global_{}_{}", &parts[2], &parts[3]);
            let place = json!({"logGroupName": group, "logStreamName": stream});
            let _ = self.call(ctx, "logs", "Logs_20140328.CreateLogStream", &place);
            let events = json!({
                "logGroupName": group, "logStreamName": stream,
                "logEvents": [{"timestamp": at, "message": record.to_string()}],
            });
            let written = self.call(ctx, "logs", "Logs_20140328.PutLogEvents", &events);
            if written.is_none() {
                crate::say(format_args!(
                    "The record of a request that a web ACL refused is missing in the log group {group}"
                ));
            }
        }
        Some(())
    }
}

/// The page of CloudFront for a request that WAF blocks.
const REFUSAL: &str = r#"<!DOCTYPE HTML PUBLIC "-//W3C//DTD HTML 4.01 Transitional//EN" "http://www.w3.org/TR/html4/loose.dtd">
<HTML><HEAD><META HTTP-EQUIV="Content-Type" CONTENT="text/html; charset=iso-8859-1">
<TITLE>ERROR: The request could not be satisfied</TITLE>
</HEAD><BODY>
<H1>403 ERROR</H1>
<H2>The request could not be satisfied.</H2>
<HR noshade size="1px">
Request blocked.
<BR clear="all">
<HR noshade size="1px">
<PRE>
Generated by cloudfront (CloudFront)
Request ID: "#;

fn refusal(id: &str) -> Response<Body> {
    let mut reply = Response::new(full(format!("{REFUSAL}{id}\n</PRE>\n</BODY></HTML>\n")));
    *reply.status_mut() = StatusCode::FORBIDDEN;
    set(&mut reply, "content-type", "text/html");
    set(&mut reply, "server", "CloudFront");
    set(&mut reply, "x-cache", "Error from cloudfront");
    set(&mut reply, REQUEST_ID, id);
    reply
}

/// Gives an answer the ID that the log of the web ACL has. The page for a refused
/// request states it too.
async fn with_id(mut reply: Response<Body>, id: &str) -> Response<Body> {
    let header = |reply: &Response<Body>, name: &str| {
        let value = reply.headers().get(name).and_then(|v| v.to_str().ok());
        value.unwrap_or_default().to_owned()
    };
    let present = header(&reply, REQUEST_ID);
    if present.is_empty() {
        return reply;
    }
    set(&mut reply, REQUEST_ID, id);
    let length: usize = header(&reply, "content-length").parse().unwrap_or(0);
    if reply.status().as_u16() < 400
        || present.len() != id.len()
        || header(&reply, "x-cache") != "Error from cloudfront"
        || !(1..=4 << 10).contains(&length)
    {
        return reply;
    }
    let (parts, body) = reply.into_parts();
    match collect(body, length).await {
        // The ID has the same length, and the page is text.
        Ok(page) => {
            let page = match String::from_utf8(page) {
                Ok(text) => text.replace(&present, id).into_bytes(),
                Err(error) => error.into_bytes(),
            };
            Response::from_parts(parts, full(page))
        }
        Err(_) => super::site::bare(StatusCode::BAD_GATEWAY),
    }
}

/// Mirrors a port of the emulator for one distribution with static content, when the
/// listener of the emulator is in another network namespace. It reads only, and the
/// emulator enforces the origin access.
pub struct Mirror {
    emulator: Arc<Emulator>,
    address: String,
    id: String,
}

const PASSED: [&str; 17] = [
    "content-type",
    "content-encoding",
    "content-length",
    "content-range",
    "content-security-policy",
    "content-disposition",
    "cache-control",
    "etag",
    "last-modified",
    "vary",
    "referrer-policy",
    "permissions-policy",
    "x-content-type-options",
    "x-frame-options",
    "cross-origin-opener-policy",
    "cross-origin-resource-policy",
    "cross-origin-embedder-policy",
];

impl Mirror {
    pub fn new(emulator: Arc<Emulator>, address: String, id: String) -> Self {
        Self {
            emulator,
            address,
            id,
        }
    }

    async fn answer(&self, request: Request<Body>) -> Response<Body> {
        use super::{site::bare, target};
        if !matches!(*request.method(), Method::GET | Method::HEAD) {
            let mut reply = bare(StatusCode::METHOD_NOT_ALLOWED);
            set(&mut reply, "allow", "GET, HEAD");
            return reply;
        }
        let (uri, headers) = (request.uri(), request.headers());
        let stated = |name: &str| headers.get(name).is_some_and(|value| !value.is_empty());
        let path = target::decoded(uri.path());
        let whole = uri
            .path_and_query()
            .map_or(0, |target| target.as_str().len());
        let good = host(&request) == self.address
            && super::below::stated_length(&request) == Some(0)
            && uri.authority().is_none()
            && whole <= 8192
            && path.is_some_and(|path| target::plain(uri.path(), &path))
            && !stated("authorization")
            && !stated("x-amz-target");
        if !good {
            return plain(StatusCode::BAD_REQUEST, "Invalid viewer request");
        }
        let query = uri.query().map_or_else(String::new, |q| format!("?{q}"));
        let root = format!("/_aws/cloudfront/{}", self.id);
        let mut call = Request::new(Vec::new());
        *call.method_mut() = request.method().clone();
        let Ok(target) = format!("{root}{}{query}", uri.path()).parse() else {
            return bare(StatusCode::BAD_REQUEST);
        };
        *call.uri_mut() = target;
        for name in [
            "accept",
            "accept-encoding",
            "if-none-match",
            "if-modified-since",
            "range",
        ] {
            for value in headers.get_all(name) {
                call.headers_mut().append(name, value.clone());
            }
        }
        if let Ok(host) = HeaderValue::from_str(&self.emulator.host) {
            call.headers_mut().insert("host", host);
        }
        let ctx = Ctx::lasting(Duration::from_secs(15));
        let limit = crate::emulator::OBJECT_LIMIT;
        let Ok(reply) = self.emulator.exchange(&ctx, call, limit).await else {
            return bare(StatusCode::BAD_GATEWAY);
        };
        let moved = reply.status().is_redirection() && reply.status() != StatusCode::NOT_MODIFIED;
        if moved {
            return bare(StatusCode::BAD_GATEWAY);
        }
        let (parts, data) = reply.into_parts();
        let mut reply = Response::new(full(data));
        *reply.status_mut() = parts.status;
        for name in PASSED {
            for value in parts.headers.get_all(name) {
                reply.headers_mut().append(name, value.clone());
            }
        }
        reply
    }
}

impl Site for Mirror {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        Box::pin(self.answer(request))
    }
}
