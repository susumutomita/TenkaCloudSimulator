//! The ports of its own machine that the emulator names: one for each function URL
//! and one for its container registry. That machine can be a container, which
//! publishes no such port. Tenka then serves the same address on this machine. It
//! learns the address from an answer of the emulator, as every caller does.
use super::{
    below::Below,
    site::{self, Body, Ending, Later, Site, host, plain},
    target::decoded,
};
use crate::{
    clock::Ctx,
    emulator::Emulator,
    ports::{Registries, Registry},
};
use http::{HeaderValue, StatusCode, header::HOST};
use hyper::Request;
use openssl::ssl::SslAcceptor;
use regex::bytes::Regex;
use std::{
    collections::{BTreeMap, BTreeSet},
    net::{Ipv4Addr, SocketAddr},
    sync::{Arc, LazyLock, Mutex, PoisonError},
    time::Duration,
};
use tokio::{net::TcpStream, sync::watch};

const LIMIT: usize = 256;

#[derive(Default)]
struct Known {
    ports: BTreeSet<u16>,
    regions: BTreeSet<String>,
}

pub struct Ports {
    emulator: Arc<Emulator>,
    tls: SslAcceptor,
    stop: watch::Receiver<bool>,
    known: Mutex<Known>,
    registries: Arc<Shared>,
}

static FUNCTION_URL: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#""FunctionUrl"\s*:\s*"https://127\.0\.0\.1:([1-9][0-9]{3,4})/"#)
        .expect("a pattern of this program")
});

impl Ports {
    pub fn new(emulator: Arc<Emulator>, tls: SslAcceptor, stop: watch::Receiver<bool>) -> Self {
        Self {
            emulator,
            tls,
            stop,
            known: Mutex::default(),
            registries: Arc::default(),
        }
    }

    /// Serves a port. One that is in use stays with its owner, for example with an
    /// emulator on this machine.
    fn serve(&self, port: u16, site: Arc<dyn Site>) {
        let mut known = self.known.lock().unwrap_or_else(PoisonError::into_inner);
        if *self.stop.borrow() || known.ports.contains(&port) || known.ports.len() >= LIMIT {
            return;
        }
        let runtime = self.emulator.runtime();
        // Some systems let a second program listen on one of the addresses that the
        // first one has.
        let address = SocketAddr::from((Ipv4Addr::LOCALHOST, port));
        let other = runtime.block_on(async {
            tokio::time::timeout(Duration::from_secs(1), TcpStream::connect(address)).await
        });
        if matches!(other, Ok(Ok(_))) {
            return;
        }
        if let Ok(listener) = site::bind(runtime, port) {
            let (tls, stop) = (Some(self.tls.clone()), self.stop.clone());
            runtime.spawn(site::serve(listener, tls, site, stop, Ending::AtOnce));
            known.ports.insert(port);
        }
    }

    /// Serves the function URLs in an answer of the Lambda API.
    pub fn function_urls(&self, answer: &[u8]) {
        for found in FUNCTION_URL.captures_iter(answer) {
            let port = std::str::from_utf8(&found[1]).ok();
            if let Some(port) = port.and_then(|port| port.parse().ok()) {
                let site = FunctionUrl {
                    address: format!("127.0.0.1:{port}"),
                    pages: Below::new(self.emulator.clone(), ""),
                };
                self.serve(port, Arc::new(site));
            }
        }
    }

    /// Serves the container registry of a region, whose name in the URI of a
    /// repository belongs to this machine. The registries of all regions share one
    /// port. As localhost, a client reaches the first one.
    pub fn registry(&self, ctx: &Ctx, region: &str, registries: &dyn Registries) {
        let lock = || self.known.lock().unwrap_or_else(PoisonError::into_inner);
        if *self.stop.borrow() || lock().regions.contains(region) {
            return;
        }
        let Ok(Some(registry)) = registries.registry(ctx, region) else {
            return;
        };
        if !registry.name.ends_with(".localhost") {
            return;
        }
        lock().regions.insert(region.into());
        let port = registry.port;
        self.registries.add(registry);
        self.serve(port, self.registries.clone());
    }
}

/// The emulator finds the function by the Host header. No other part of the emulator
/// can be reached here.
struct FunctionUrl {
    address: String,
    pages: Below,
}

impl Site for FunctionUrl {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        let path = decoded(request.uri().path());
        let other = path.is_none_or(|path| {
            path.starts_with("/_aws/") && !path.starts_with("/_aws/lambda-url/")
        });
        if host(&request) != self.address || other {
            let message = "Invalid function URL request";
            return Box::pin(async move { plain(StatusCode::BAD_REQUEST, message) });
        }
        self.pages.handle(request)
    }
}

/// The registries of all regions by the host in a request.
#[derive(Default)]
struct Shared(Mutex<BTreeMap<String, Named>>);

/// A registry with the host by which the emulator knows it.
type Named = (String, Arc<dyn Site>);

impl Shared {
    fn add(&self, registry: Registry) {
        let authority = match registry.port {
            443 => registry.name.clone(),
            port => format!("{}:{port}", registry.name),
        };
        let mut all = self.0.lock().unwrap_or_else(PoisonError::into_inner);
        let entry = (authority.clone(), registry.service);
        all.entry(format!("localhost:{}", registry.port))
            .or_insert_with(|| entry.clone());
        all.insert(authority.to_lowercase(), entry);
    }
}

impl Site for Shared {
    fn handle<'a>(&'a self, mut request: Request<Body>) -> Later<'a> {
        let all = self.0.lock().unwrap_or_else(PoisonError::into_inner);
        let found = all.get(&host(&request).to_lowercase()).cloned();
        drop(all);
        Box::pin(async move {
            let Some((authority, service)) = found else {
                let message = "not a request for the container registry";
                return plain(StatusCode::NOT_FOUND, message);
            };
            // The emulator knows the registry only by its own name.
            if let Ok(authority) = HeaderValue::from_str(&authority) {
                request.headers_mut().insert(HOST, authority);
            }
            service.handle(request).await
        })
    }
}
