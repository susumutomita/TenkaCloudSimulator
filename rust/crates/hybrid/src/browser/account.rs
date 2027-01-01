//! The public addresses of the account as a build in AWS reaches them: distributions,
//! APIs and the sign-in pages of user pools. Here they exist on this computer only,
//! so the host of a build serves them on the loopback of the container.
use super::{
    Browser,
    below::Below,
    distribution::{self, inventory},
    inventory::{APIS, DISCOVERY, Inventory, SIGN_IN},
    names::ZONE,
    route::{Entry, page},
    site::{Body, Later, Site, Unread, Viewer, collect, full, host, plain},
};
use crate::{
    clock::Ctx,
    emulator::{Emulator, OBJECT_LIMIT},
    form::Form,
    ports::{Addresses, Naming, Sites},
};
use http::{Method, StatusCode, header::ORIGIN};
use hyper::{Request, Response};
use std::{sync::Arc, time::Duration};

/// The host of the services that have no name.
const LOOPBACK: &str = "127.0.0.1";
/// Bytes of a request to a sign-in domain.
const SIGN_IN_FORM: usize = 64 << 10;
/// For one call to the emulator.
const CALL: Duration = Duration::from_secs(25);

impl Addresses for Browser {
    fn zones(&self) -> Vec<String> {
        let mut zones = Vec::new();
        if self.naming != Naming::None {
            zones.push(format!("*.{ZONE}"));
        }
        if self.endpoints {
            zones.extend([
                format!("*{APIS}"),
                format!("*{SIGN_IN}"),
                DISCOVERY.to_owned(),
            ]);
        }
        if !zones.is_empty() {
            zones.push(LOOPBACK.into());
        }
        zones
    }

    fn distributions(&self, ctx: &Ctx) -> Option<Sites> {
        // Without the names of Tenka, the API returns the loopback addresses.
        if self.naming == Naming::None && !self.viewers {
            return None;
        }
        let present = inventory(ctx, &self.emulator, self.naming)?;
        Some(distribution::sites(&self.emulator, present))
    }

    fn entries(&self, ctx: &Ctx) -> Option<Sites> {
        if !self.endpoints {
            return None;
        }
        let inventory = Inventory::read(ctx, &self.emulator, self.naming)?;
        let entry = Arc::new(self.entry(inventory.clone()));
        let mut sites = Sites::new();
        let mut add = |name: &str, program: Box<dyn Site>| {
            let site = ForPages {
                entry: entry.clone(),
                program,
            };
            sites.insert(name.into(), Arc::new(site));
        };
        let below = |root: String| Below::new(self.emulator.clone(), root);
        for (name, id) in &inventory.apis {
            add(name, Box::new(below(format!("/_aws/execute-api/{id}"))));
        }
        for (name, domain) in &inventory.domains {
            let pages = SignInDomain {
                emulator: self.emulator.clone(),
                pages: below(format!("/{domain}")),
            };
            add(name, Box::new(pages));
        }
        if !inventory.discovery.is_empty() {
            let documents = Documents {
                inventory: inventory.clone(),
                documents: below(String::new()),
            };
            add(DISCOVERY, Box::new(documents));
        }
        if let Some(sign_in) = &self.options.sign_in
            && let Some(address) = sign_in.origin().strip_prefix("https://")
        {
            sites.insert(address.into(), sign_in.site());
        }
        if let Some(entra) = &self.options.entra
            && let Ok(address) = entra.address()
        {
            sites.insert(address.to_string(), Arc::new(entra.clone()));
        }
        Some(sites)
    }

    fn entra(&self) -> Option<Arc<dyn Site>> {
        let entra = self.options.entra.clone()?;
        Some(Arc::new(entra))
    }
}

/// Serves the two documents that a user pool publishes under the host of the Cognito
/// API. A program reads them to check a token, without credentials.
struct Documents {
    inventory: Inventory,
    documents: Below,
}

impl Site for Documents {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        let path = request.uri().path();
        let pool = match path.strip_suffix("/.well-known/jwks.json") {
            Some(pool) => format!("{pool}/.well-known/openid-configuration"),
            None => path.to_owned(),
        };
        if request.method() != Method::GET || !self.inventory.discovery.contains_key(&pool) {
            let message = "This address has only the documents of user pools that exist. AWS_ENDPOINT_URL names the endpoint of the API";
            return Box::pin(async move { plain(StatusCode::NOT_FOUND, message) });
        }
        self.documents.handle(request)
    }
}

/// Serves the pages and the token endpoint of a user pool. A request waits like every
/// other one to the pools: while a SAML sign-in has lifted the MFA requirement, a user
/// without a second factor would need only a password.
struct SignInDomain {
    emulator: Arc<Emulator>,
    pages: Below,
}

impl SignInDomain {
    async fn answer(&self, request: Request<Body>) -> Response<Body> {
        let (parts, body) = request.into_parts();
        let form = match collect(body, SIGN_IN_FORM).await {
            Ok(form) => form,
            Err(Unread::Large) => {
                let message = "The sign-in request is too large";
                return plain(StatusCode::PAYLOAD_TOO_LARGE, message);
            }
            Err(Unread::Broken) => {
                return plain(StatusCode::BAD_REQUEST, "Invalid sign-in request");
            }
        };
        let gate = self.emulator.pools.clone();
        let turn = tokio::task::spawn_blocking(move || gate.read(&Ctx::lasting(CALL)));
        let Ok(Ok(place)) = turn.await else {
            let message = "A sign-in still changes a user pool. Retry later.";
            return plain(StatusCode::SERVICE_UNAVAILABLE, message);
        };
        // The emulator can go on with a request whose caller is gone, and a code works
        // once. So the call has its own time and does not end with the caller.
        let pages = Below::new(self.emulator.clone(), self.pages.root());
        let call = tokio::spawn(async move {
            let _place = place;
            let reply = pages.handle(Request::from_parts(parts, full(form))).await;
            let (parts, body) = reply.into_parts();
            let content = collect(body, OBJECT_LIMIT).await.ok()?;
            Some(Response::from_parts(parts, full(content)))
        });
        match tokio::time::timeout(CALL, call).await {
            Ok(Ok(Some(reply))) => reply,
            _ => super::site::bare(StatusCode::BAD_GATEWAY),
        }
    }
}

impl Site for SignInDomain {
    fn handle<'a>(&'a self, request: Request<Body>) -> Later<'a> {
        Box::pin(self.answer(request))
    }
}

/// Gives the requests of a page to the entry for browsers. The emulator refuses a page
/// of another origin, and it completes no SAML sign-in. Every other request brings its
/// own credentials, as in AWS, and the API or the user pool decides about them.
struct ForPages {
    entry: Arc<Entry>,
    program: Box<dyn Site>,
}

impl Site for ForPages {
    fn handle<'a>(&'a self, mut request: Request<Body>) -> Later<'a> {
        let pages = &self.entry.pages;
        let mut origins = request.headers().get_all(ORIGIN).iter();
        let origin = origins.next().and_then(|origin| origin.to_str().ok());
        let of_page = origins.next().is_none()
            && origin
                .and_then(|origin| origin.strip_prefix("https://"))
                .is_some_and(|host| pages.inventory.origins.contains_key(host));
        let name = host(&request).to_owned();
        let asks_provider = || {
            let query = request.uri().query().unwrap_or_default();
            Form::parse(query).is_some_and(|form| form.has("identity_provider"))
        };
        let path = request.uri().path();
        let sign_in = !pages.sign_in.is_empty()
            && pages.inventory.domains.contains_key(&name)
            && request.method() == Method::GET
            && (path == "/logout" || path == "/oauth2/authorize" && asks_provider());
        if !of_page && !sign_in {
            return self.program.handle(request);
        }
        // The host of a build has found this site by the name, and it opens the
        // connection with the certificate of the name.
        let address = request.extensions().get::<Viewer>();
        let address = address.map_or(([127, 0, 0, 1], 1).into(), |viewer| viewer.address);
        request.extensions_mut().insert(Viewer {
            address,
            name: Some(name),
        });
        Box::pin(page(pages.clone(), request))
    }
}
