//! The container registries of the AWS Emulator, one in each Region. The host in the
//! URI of a repository exists only where the emulator runs, but its main endpoint
//! also answers the registry's requests. The token of a request names the Region.
//! Contents are as large as images, so they pass as streams.
mod body;
mod image;
mod layers;
mod path;
#[cfg(test)]
mod tests;
mod translate;
mod upload;

pub use path::Place;

use crate::{
    browser::site::{Body, Later, Site, empty, incoming, plain},
    clock::Ctx,
    emulator::Emulator,
    failure::unanswered,
    ports, say,
};
use anyhow::{Result, anyhow, bail};
use http::{
    HeaderMap, HeaderName, HeaderValue, Method, Request, Response, StatusCode,
    header::{AUTHORIZATION, CONNECTION, HOST, WWW_AUTHENTICATE},
};
use layers::LargeLayers;
use path::Admission;
use serde_json::{Value, json};
use std::{pin::Pin, sync::Arc};

const MEDIA: &str = "application/x-amz-json-1.1";
pub(crate) const ECR: &str = "AmazonEC2ContainerRegistry_V20150921.";

/// Sends a request to the main endpoint of the emulator. Its answer is a stream.
type Exchange = Arc<dyn Fn(Request<Body>) -> Answer + Send + Sync>;
type Answer = Pin<Box<dyn Future<Output = Result<Response<Body>>> + Send>>;
/// An operation of Amazon ECR, as the operator.
type Ask = Box<dyn Fn(&Ctx, &str, &str, &Value) -> Result<Value> + Send + Sync>;

/// The registries of all Regions, which share the layers that the emulator cannot
/// take.
pub struct Registries {
    ask: Ask,
    line: Arc<Line>,
    /// The emulator's own address.
    host: String,
    runtime: tokio::runtime::Handle,
}

/// The way of all requests for a registry to the emulator.
struct Line {
    exchange: Exchange,
    layers: LargeLayers,
}

impl Registries {
    pub fn new(emulator: Arc<Emulator>) -> Result<Arc<Self>> {
        let runtime = emulator.runtime().clone();
        let (operator, host) = (emulator.clone(), emulator.host.clone());
        let ask = move |ctx: &Ctx, region: &str, operation: &str, input: &Value| {
            operator.json(
                ctx,
                region,
                "ecr",
                MEDIA,
                &format!("{ECR}{operation}"),
                input,
            )
        };
        let exchange: Exchange = Arc::new(move |request| {
            let emulator = emulator.clone();
            Box::pin(async move {
                let answer = emulator.stream(request).await?;
                Ok(answer.map(incoming))
            })
        });
        Ok(Arc::new(Self {
            ask: Box::new(ask),
            line: Arc::new(Line {
                exchange,
                layers: LargeLayers::new()?,
            }),
            host,
            runtime,
        }))
    }

    /// The registry of a Region, or nothing if it has no repository. This waits for the
    /// emulator, so asynchronous work calls it on a thread that may block.
    pub fn registry(&self, ctx: &Ctx, region: &str) -> Result<Option<Registry>> {
        const LIST: &str = "DescribeRepositories";
        let answer = (self.ask)(ctx, region, LIST, &json!({"maxResults": 1}))?;
        let unusable = || unanswered(LIST, "", 200);
        let first = match &answer["repositories"] {
            Value::Null => None,
            Value::Array(list) => list.first(),
            _ => bail!(unusable()),
        };
        let Some(first) = first else {
            return Ok(None);
        };
        let uri = match &first["repositoryUri"] {
            Value::Null => "",
            uri => uri.as_str().ok_or_else(unusable)?,
        };
        Ok(Some(Registry {
            place: Place::of(uri).map_err(|reason| anyhow!(reason))?,
            line: self.line.clone(),
        }))
    }
}

impl ports::Registries for Registries {
    fn registry(&self, ctx: &Ctx, region: &str) -> Result<Option<ports::Registry>> {
        let found = self.registry(ctx, region)?;
        Ok(found.map(|registry| ports::Registry {
            name: registry.place.name.clone(),
            port: registry.place.port,
            service: Arc::new(registry.at_localhost()),
        }))
    }
}

/// The container registry of one Region.
#[derive(Clone)]
pub struct Registry {
    pub place: Place,
    line: Arc<Line>,
}

impl Registry {
    /// The same one, also for a client on this machine that cannot resolve the name.
    #[must_use]
    fn at_localhost(mut self) -> Self {
        self.place.local = format!("localhost:{}", self.place.port);
        self
    }

    /// Passes the requests of a registry client on.
    pub async fn serve(&self, request: Request<Body>) -> Response<Body> {
        let tokens = request.headers().get_all(AUTHORIZATION);
        let tokens = tokens.iter().map(HeaderValue::as_bytes).collect::<Vec<_>>();
        let (method, uri) = (request.method().as_str(), request.uri());
        let query = uri.query().unwrap_or_default();
        let host = host(&request);
        match self.place.admit(method, host, uri.path(), query, &tokens) {
            Admission::Challenge => {
                let realm = format!(
                    r#"Basic realm="https://{}/",service="ecr.amazonaws.com""#,
                    host.to_lowercase()
                );
                let mut reply = plain(StatusCode::UNAUTHORIZED, "Not Authorized");
                if let Ok(realm) = HeaderValue::from_str(&realm) {
                    reply.headers_mut().insert(WWW_AUTHENTICATE, realm);
                }
                reply
            }
            Admission::Foreign => plain(
                StatusCode::NOT_FOUND,
                "not a request for the container registry",
            ),
            Admission::Upload => upload::upload(self, request).await,
            Admission::Other => self.pass(request).await.unwrap_or_else(|_| {
                let mut reply = Response::new(empty());
                *reply.status_mut() = StatusCode::BAD_GATEWAY;
                reply
            }),
        }
    }

    async fn pass(&self, request: Request<Body>) -> Result<Response<Body>> {
        let host = HeaderValue::from_str(&self.place.known(host(&request)))?;
        let (mut parts, content) = request.into_parts();
        // A Connection header can name other headers, and those are dropped.
        let token = parts.headers.remove(AUTHORIZATION);
        drop_connection(&mut parts.headers);
        let signed = |name: &&HeaderName| name.as_str().starts_with("x-amz-");
        for name in parts
            .headers
            .keys()
            .filter(signed)
            .cloned()
            .collect::<Vec<_>>()
        {
            parts.headers.remove(name);
        }
        for name in [
            "forwarded",
            "x-forwarded-for",
            "x-forwarded-host",
            "x-forwarded-proto",
        ] {
            parts.headers.remove(name);
        }
        parts.headers.remove("content-length");
        parts.headers.insert(HOST, host);
        if let Some(token) = token {
            parts.headers.insert(AUTHORIZATION, token);
        }
        let target = parts.uri.path_and_query();
        let mut out = Request::new(content);
        *out.uri_mut() = target.map_or("/", |target| target.as_str()).parse()?;
        *out.method_mut() = parts.method;
        *out.headers_mut() = parts.headers;
        let mut reply = self.line.send(out).await?;
        drop_connection(reply.headers_mut());
        Ok(reply)
    }
}

impl Site for Registry {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        Box::pin(self.serve(request))
    }
}

/// The host of a request, as its client wrote it.
fn host<T>(request: &Request<T>) -> &str {
    let stated = request.headers().get(HOST);
    stated
        .and_then(|host| host.to_str().ok())
        .or_else(|| request.uri().authority().map(|one| one.as_str()))
        .unwrap_or_default()
}

/// Removes what describes one connection.
fn drop_connection(headers: &mut HeaderMap) {
    let named = headers
        .get_all(CONNECTION)
        .iter()
        .filter_map(|value| value.to_str().ok())
        .flat_map(|names| names.split(','))
        .filter_map(|name| name.trim().parse::<HeaderName>().ok())
        .collect::<Vec<_>>();
    for name in named {
        headers.remove(name);
    }
    for name in crate::emulator::CONNECTION_HEADERS {
        if name != "expect" {
            headers.remove(name);
        }
    }
}

/// A GET request of this simulator itself. The caller adds the headers.
fn get(host: &str, path: &str) -> Result<Request<Body>> {
    Ok(Request::builder()
        .method(Method::GET)
        .uri(path)
        .header(HOST, host)
        .body(empty())?)
}

fn cannot_keep(error: &std::io::Error) {
    say(format_args!(
        "cannot keep a layer of a container image: {error}"
    ));
}
