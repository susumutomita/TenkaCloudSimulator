//! The entry for the pages of a browser: the APIs, the sign-in domains and the
//! documents of the user pools. A page can send its credentials only to where it got
//! them. No credential of Tenka goes to the emulator here.
use super::{
    below::stated_length,
    inventory::{DISCOVERY, Inventory},
    receipts::{Binding, Receipts},
    site::{Body, Later, Site, Viewer, bare, collect, full, host},
    target,
};
use crate::{
    Input, Reply,
    clock::Ctx,
    emulator::{Emulator, OBJECT_LIMIT},
    form::Form,
};
use http::{
    HeaderMap, HeaderName, HeaderValue, Method, StatusCode,
    header::{AUTHORIZATION, CONTENT_ENCODING, CONTENT_TYPE, COOKIE, HOST, LOCATION, ORIGIN, VARY},
};
use hyper::{Request, Response};
use std::{sync::Arc, time::Duration};
use tokio::time::Instant;

/// One state of the emulator for the requests of pages.
pub struct Pages {
    pub inventory: Inventory,
    pub receipts: Arc<Receipts>,
    pub emulator: Arc<Emulator>,
    /// The origin of Tenka's SAML sign-in. It is empty when the emulator serves every
    /// sign-in itself.
    pub sign_in: String,
}

/// The largest content that a page sends to an API.
const CONTENT: u64 = 1 << 20;
const TOKEN_REQUEST: u64 = 8 << 10;
const TOKEN_ANSWER: usize = 64 << 10;

/// The methods that a page of another site can send to an API only with an Origin.
const WRITES: [Method; 4] = [Method::POST, Method::PUT, Method::PATCH, Method::DELETE];

fn text<'a>(headers: &'a HeaderMap, name: &HeaderName) -> &'a str {
    let value = headers.get(name).and_then(|value| value.to_str().ok());
    value.unwrap_or_default()
}

fn count(headers: &HeaderMap, name: impl http::header::AsHeaderName) -> usize {
    headers.get_all(name).iter().count()
}

/// The host of `https://host/...`, if the address has no user and no fragment.
fn https_host(address: &str) -> Option<&str> {
    let rest = address.strip_prefix("https://")?;
    let host = rest.split(['/', '?']).next()?;
    (!address.contains(['#', '\\']) && !host.contains('@')).then_some(host)
}

/// Whether the one content type is `want`, in UTF-8.
fn is_media(headers: &HeaderMap, want: &str) -> bool {
    let mut parts = text(headers, &CONTENT_TYPE).split(';').map(str::trim);
    let media = parts.next().unwrap_or_default().to_ascii_lowercase();
    let parameters: Vec<_> = parts.filter(|part| !part.is_empty()).collect();
    let utf8 = |part: &str| {
        part.split_once('=').is_some_and(|(name, value)| {
            name.trim().eq_ignore_ascii_case("charset")
                && value.trim().trim_matches('"').eq_ignore_ascii_case("utf-8")
        })
    };
    count(headers, CONTENT_TYPE) == 1
        && media == want
        && match parameters[..] {
            [] => true,
            [one] => utf8(one),
            _ => false,
        }
}

/// Only a public client with a code and PKCE. There are no client secrets, no refresh
/// flows, no repeated fields and no return to another page.
fn exchange_form(request: &Input, origin: &str) -> Option<String> {
    if origin.is_empty()
        || request.uri().query().is_some()
        || !is_media(request.headers(), "application/x-www-form-urlencoded")
        || request.body().is_empty()
        || request.body().len() as u64 > TOKEN_REQUEST
        || !text(request.headers(), &CONTENT_ENCODING).is_empty()
    {
        return None;
    }
    let form = Form::parse(std::str::from_utf8(request.body()).ok()?)?;
    let names = [
        "client_id",
        "redirect_uri",
        "code",
        "grant_type",
        "code_verifier",
    ];
    let whole = names
        .iter()
        .all(|name| form.all(name).len() == 1 && !form.get(name).is_empty());
    let verifier = form.get("code_verifier");
    let good = (43..=128).contains(&verifier.len())
        && verifier
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"._~-".contains(&b));
    let back = https_host(form.get("redirect_uri")).map(|host| format!("https://{host}"));
    (form.len() == names.len()
        && whole
        && good
        && form.get("grant_type") == "authorization_code"
        && back.as_deref() == Some(origin))
    .then(|| form.encode())
}

fn status(code: StatusCode) -> Reply {
    let mut reply = Reply::default();
    *reply.status_mut() = code;
    reply
}

fn put(reply: &mut Reply, name: &'static str, value: &str) {
    if let Ok(value) = HeaderValue::from_str(value) {
        reply.headers_mut().insert(name, value);
    }
}

/// What goes on to the emulator.
#[derive(Default)]
struct Onward {
    path: String,
    query: String,
    body: Vec<u8>,
    exchange: bool,
    bearer: String,
}

impl Pages {
    fn api(&self, host: &str) -> Option<&String> {
        self.inventory.apis.get(host)
    }

    /// Answers a request with its whole content. `length` is the stated one.
    pub fn answer(&self, ctx: &Ctx, request: &Input, length: Option<u64>) -> Reply {
        let (uri, headers) = (request.uri(), request.headers());
        let name = host(request);
        let viewer = request.extensions().get::<Viewer>();
        let path = target::decoded(uri.path()).unwrap_or_default();
        let whole = uri
            .path_and_query()
            .map_or(0, |target| target.as_str().len());
        if viewer.and_then(|viewer| viewer.name.as_deref()) != Some(name)
            || uri.authority().is_some()
            || !target::plain(uri.path(), &path)
            || whole > 8192
            || headers.contains_key(COOKIE)
            || headers.contains_key("x-amz-target")
            || count(headers, ORIGIN) > 1
        {
            return status(StatusCode::BAD_REQUEST);
        }
        let origin = text(headers, &ORIGIN);
        let page = origin
            .strip_prefix("https://")
            .is_some_and(|host| self.inventory.origins.contains_key(host));
        if headers.contains_key(ORIGIN) && !origin.is_empty() && !page {
            return status(StatusCode::FORBIDDEN);
        }
        let (method, api) = (request.method(), self.api(name));
        if headers.contains_key(AUTHORIZATION)
            || length != Some(0)
            || method == Method::POST && path == "/oauth2/token"
            || api.is_some() && WRITES.contains(method)
        {
            return match self.credentials(request, &path, origin, length) {
                Ok(onward) => self.forward(ctx, request, onward),
                Err(code) => {
                    let mut reply = status(code);
                    put(&mut reply, "cache-control", "no-store");
                    reply
                }
            };
        }
        let get = method == Method::GET;
        if !get && method != Method::OPTIONS {
            return status(StatusCode::METHOD_NOT_ALLOWED);
        }
        let domain = self.inventory.domains.get(name);
        let query = uri.query().unwrap_or_default();
        if let Some(api) = api {
            let onward = Onward {
                path: format!("/_aws/execute-api/{api}{}", uri.path()),
                query: query.into(),
                ..Onward::default()
            };
            return self.forward(ctx, request, onward);
        }
        if name == DISCOVERY && self.inventory.discovery.contains_key(&path) {
            if !query.is_empty() || !get {
                return status(StatusCode::NOT_FOUND);
            }
            let onward = Onward {
                path: uri.path().into(),
                ..Onward::default()
            };
            return self.forward(ctx, request, onward);
        }
        let Some(domain) = domain.filter(|_| get) else {
            return status(StatusCode::NOT_FOUND);
        };
        let place = format!("/{domain}{}?{query}", uri.path());
        match path.as_str() {
            "/oauth2/authorize" => {
                let asked = Form::parse(query).unwrap_or_default();
                let back = asked.all("redirect_uri");
                let known = back.len() == 1
                    && https_host(&back[0])
                        .is_some_and(|host| self.inventory.origins.contains_key(host));
                if !known {
                    return status(StatusCode::BAD_REQUEST);
                }
                if !self.sign_in.is_empty() && asked.has("identity_provider") {
                    self.enter_sign_in(&place)
                } else {
                    moved(
                        StatusCode::TEMPORARY_REDIRECT,
                        &format!("https://{}{place}", self.emulator.host),
                    )
                }
            }
            "/logout" if !self.sign_in.is_empty() => self.enter_sign_in(&place),
            _ => status(StatusCode::NOT_FOUND),
        }
    }

    /// Moves the browser to the origin that an identity provider on this computer can
    /// answer. The service provider there checks the request.
    fn enter_sign_in(&self, place: &str) -> Reply {
        moved(StatusCode::FOUND, &format!("{}{place}", self.sign_in))
    }

    fn credentials(
        &self,
        request: &Input,
        path: &str,
        origin: &str,
        length: Option<u64>,
    ) -> Result<Onward, StatusCode> {
        let (method, name) = (request.method(), host(request));
        let tokens = count(request.headers(), AUTHORIZATION);
        let token = text(request.headers(), &AUTHORIZATION);
        let wrong = Err(StatusCode::BAD_REQUEST);
        if let Some(domain) = self.inventory.domains.get(name) {
            let asks = path == "/oauth2/token" && method == Method::POST && tokens == 0;
            let form = exchange_form(request, origin);
            let Some(form) = form.filter(|_| asks && length.is_some()) else {
                return wrong;
            };
            return Ok(Onward {
                path: format!("/{domain}/oauth2/token"),
                body: form.into_bytes(),
                exchange: true,
                ..Onward::default()
            });
        }
        let Some(api) = self.api(name) else {
            return wrong;
        };
        if tokens > 1 || method != Method::GET && !WRITES.contains(method) {
            return wrong;
        }
        // Without a token, the API's own authorizer decides, as for a route that is
        // open to everybody. The caller has matched the origin with a viewer.
        let issued = || {
            let (viewers, pools) = (&self.inventory.origins, &self.inventory.pools);
            self.receipts
                .issued(Instant::now(), origin, token, viewers, pools)
        };
        if tokens == 0 && origin.is_empty() || tokens == 1 && !issued() {
            return Err(StatusCode::FORBIDDEN);
        }
        let brings = matches!(*method, Method::POST | Method::PUT | Method::PATCH)
            && is_media(request.headers(), "application/json")
            && length.is_some_and(|n| n <= CONTENT && n == request.body().len() as u64)
            && text(request.headers(), &CONTENT_ENCODING).is_empty()
            && serde_json::from_slice::<serde::de::IgnoredAny>(request.body()).is_ok();
        if length != Some(0) && !brings {
            return wrong;
        }
        Ok(Onward {
            path: format!("/_aws/execute-api/{api}{}", request.uri().path()),
            query: request.uri().query().unwrap_or_default().into(),
            body: request.body().clone(),
            exchange: false,
            bearer: token.into(),
        })
    }

    fn forward(&self, ctx: &Ctx, request: &Input, onward: Onward) -> Reply {
        let ctx = ctx.within(Duration::from_secs(30));
        let headers = request.headers();
        let origin = text(headers, &ORIGIN);
        let mut sent = Request::new(onward.body.clone());
        *sent.method_mut() = request.method().clone();
        let target = match onward.query.as_str() {
            "" => onward.path.clone(),
            query => format!("{}?{query}", onward.path),
        };
        let (Ok(target), Ok(backend)) = (target.parse(), self.emulator.host.parse()) else {
            return status(StatusCode::BAD_REQUEST);
        };
        *sent.uri_mut() = target;
        sent.headers_mut().insert(HOST, backend);
        for name in [
            "access-control-request-headers",
            "access-control-request-method",
            "accept",
        ] {
            if let Some(value) = headers.get(name).filter(|value| !value.is_empty()) {
                sent.headers_mut().insert(name, value.clone());
            }
        }
        // The emulator refuses a token request that names any origin. The caller has
        // already matched it with a viewer and the return location.
        if let Some(value) = headers
            .get(ORIGIN)
            .filter(|v| !onward.exchange && !v.is_empty())
        {
            sent.headers_mut().insert(ORIGIN, value.clone());
        }
        if let Some(media) = headers
            .get(CONTENT_TYPE)
            .filter(|_| !onward.body.is_empty())
        {
            sent.headers_mut().insert(CONTENT_TYPE, media.clone());
        }
        if !onward.bearer.is_empty()
            && let Ok(bearer) = HeaderValue::from_str(&onward.bearer)
        {
            sent.headers_mut().insert(AUTHORIZATION, bearer);
        }
        let limit = if onward.exchange {
            TOKEN_ANSWER
        } else {
            OBJECT_LIMIT
        };
        // Discovery and the token exchange wait for a turn at the user pools.
        let place = match self.api(host(request)) {
            Some(_) => None,
            None => match self.emulator.pools.read(&ctx) {
                Ok(place) => Some(place),
                Err(_) => return status(StatusCode::SERVICE_UNAVAILABLE),
            },
        };
        let mut answer = self.emulator.send(&ctx, sent.clone(), limit);
        if sent.headers().contains_key(ORIGIN) && answer.as_ref().is_ok_and(refused_site) {
            // The caller has matched the origin with a viewer, and the API has not seen
            // the request. Its own CORS answer still binds the browser.
            sent.headers_mut().remove(ORIGIN);
            answer = self.emulator.send(&ctx, sent, limit);
        }
        drop(place);
        let Ok(answer) = answer else {
            return status(StatusCode::BAD_GATEWAY);
        };
        if answer.status().is_redirection() {
            return status(StatusCode::BAD_GATEWAY);
        }
        if onward.exchange
            && answer.status() == StatusCode::OK
            && !self.keep_tokens(host(request), origin, &answer)
        {
            return status(StatusCode::BAD_GATEWAY);
        }
        let mut reply = status(answer.status());
        for name in [
            "content-type",
            "content-encoding",
            "cache-control",
            "access-control-allow-origin",
            "access-control-allow-headers",
            "access-control-allow-methods",
            "vary",
        ] {
            for value in answer.headers().get_all(name) {
                reply.headers_mut().append(name, value.clone());
            }
        }
        if !onward.bearer.is_empty() || WRITES.contains(request.method()) {
            put(&mut reply, "cache-control", "no-store");
        }
        if onward.exchange {
            put(&mut reply, "access-control-allow-origin", origin);
            let value = HeaderValue::from_static("Origin");
            reply.headers_mut().append(VARY, value);
        }
        put(&mut reply, "x-content-type-options", "nosniff");
        *reply.body_mut() = answer.into_body();
        reply
    }

    fn keep_tokens(&self, host: &str, origin: &str, answer: &Reply) -> bool {
        let inventory = &self.inventory;
        let viewer = inventory
            .origins
            .get(origin.strip_prefix("https://").unwrap_or(origin));
        let binding = Binding {
            origin: origin.into(),
            viewer: viewer.cloned().unwrap_or_default(),
            host: host.into(),
            pool: inventory.pools.get(host).cloned().unwrap_or_default(),
        };
        text(answer.headers(), &CONTENT_TYPE).starts_with("application/json")
            && self
                .receipts
                .record(Instant::now(), &binding, answer.body())
    }
}

fn moved(code: StatusCode, place: &str) -> Reply {
    let mut reply = status(code);
    put(&mut reply, "cache-control", "no-store");
    match HeaderValue::from_str(place) {
        Ok(place) => {
            reply.headers_mut().insert(LOCATION, place);
            reply
        }
        Err(_) => status(StatusCode::BAD_REQUEST),
    }
}

/// Recognizes the emulator's refusal of a REST API request from another site. An
/// answer of the API itself carries an API Gateway request ID.
fn refused_site(reply: &Reply) -> bool {
    let refusal: serde_json::Value = serde_json::from_slice(reply.body()).unwrap_or_default();
    reply.status() == StatusCode::FORBIDDEN
        && reply
            .headers()
            .get("x-amzn-errortype")
            .is_some_and(|kind| kind == "AccessDenied")
        && !reply.headers().contains_key("x-amz-apigw-id")
        && refusal["message"] == "Requests a browser sends from another site are refused"
}

/// The pages of one state as a site, also for the distributions.
pub struct Entry {
    pub pages: Arc<Pages>,
    pub distributions: crate::ports::Sites,
}

impl Site for Entry {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        let name = host(&request);
        let viewer = request.extensions().get::<Viewer>();
        let named = viewer.and_then(|viewer| viewer.name.as_deref()) == Some(name);
        if let Some(site) = self.distributions.get(name).filter(|_| named) {
            return site.handle(request);
        }
        Box::pin(page(self.pages.clone(), request))
    }
}

/// Answers a request of a page on a thread that may wait.
pub async fn page(pages: Arc<Pages>, request: Request<Body>) -> Response<Body> {
    let length = stated_length(&request);
    let (parts, body) = request.into_parts();
    let content = match length {
        // Nobody reads a content that is too large or that has no stated length.
        Some(1..=CONTENT) => {
            let arrival = Duration::from_secs(8);
            let content = tokio::time::timeout(arrival, collect(body, CONTENT as usize));
            match content.await {
                Ok(Ok(content)) => content,
                _ => return bare(StatusCode::BAD_REQUEST),
            }
        }
        _ => Vec::new(),
    };
    let request = Request::from_parts(parts, content);
    let answer = tokio::task::spawn_blocking(move || {
        pages.answer(&Ctx::lasting(Duration::from_secs(35)), &request, length)
    });
    match answer.await {
        Ok(reply) => reply.map(full),
        Err(_) => bare(StatusCode::INTERNAL_SERVER_ERROR),
    }
}
