use super::{Host, access::Access, handle_public, schema};
use http::{
    Request, Response, StatusCode,
    header::{self, HeaderValue},
};
use std::sync::Mutex;
use tenka_sim_rules::access::{self, Admission, Rejection};

type Reply = Response<Vec<u8>>;
pub struct Simulator<H> {
    host: H,
    access: Access,
    persistent: bool,
    _state: Mutex<schema::Database>,
}

fn error(status: StatusCode, message: &str) -> Reply {
    let mut reply = Response::new(format!("{message}\n").into_bytes());
    *reply.status_mut() = status;
    reply.headers_mut().insert(
        header::CONTENT_TYPE,
        HeaderValue::from_static("text/plain; charset=utf-8"),
    );
    reply
}

fn validate(request: &Request<Vec<u8>>) -> Result<(), (StatusCode, &'static str)> {
    let h = request.headers();
    let host = h
        .get(header::HOST)
        .and_then(|s| s.to_str().ok())
        .or_else(|| request.uri().authority().map(|a| a.as_str()))
        .unwrap_or_default();
    let forbidden = StatusCode::FORBIDDEN;
    let authority = host
        .parse::<http::uri::Authority>()
        .map_err(|_| (forbidden, "Unrecognized simulator host"))?;
    let name = authority
        .host()
        .trim_start_matches('[')
        .trim_end_matches(']');
    let scheme = request.uri().scheme_str().unwrap_or("http");
    let path = request.uri().path();
    access::admit(&Admission {
        hostname: name,
        userinfo: host.contains('@'),
        same_origin: h.get(header::ORIGIN).is_none_or(|o| {
            o.is_empty() || o.as_bytes() == format!("{scheme}://{host}").as_bytes()
        }),
        path,
        decoded: &percent_encoding::percent_decode_str(path).decode_utf8_lossy(),
        get: request.method() == "GET",
        query: !request.uri().query().unwrap_or_default().is_empty(),
        document_navigation: h.get("sec-fetch-mode").is_some_and(|v| v == "navigate")
            && h.get("sec-fetch-dest").is_some_and(|v| v == "document"),
        cross_site: h.get("sec-fetch-site").is_some_and(|v| v == "cross-site"),
    })
    .map_err(|reason| match reason {
        Rejection::Host => (forbidden, "Unrecognized simulator host"),
        Rejection::Origin => (forbidden, "Cross-origin request rejected"),
        Rejection::EncodedPath => (StatusCode::BAD_REQUEST, "Encoded simulator path rejected"),
        Rejection::CrossSite => (forbidden, "Cross-site request rejected"),
    })
}

impl<H: Host> Simulator<H> {
    pub fn new(host: H, operator: &str, state: schema::Database) -> Result<Self, &'static str> {
        Ok(Self {
            host,
            access: Access::new(operator)?,
            persistent: state.path().is_some_and(|path| !path.is_empty()),
            _state: Mutex::new(state),
        })
    }
    pub fn handle(&self, request: Request<Vec<u8>>) -> Reply {
        let auth_header = matches!(
            request.uri().path(),
            "/_simulator/login" | "/_simulator/v1/capabilities"
        );
        #[cfg(not(target_family = "wasm"))]
        let mut reply =
            std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| self.route(request)))
                .unwrap_or_else(|_| {
                    error(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error")
                });
        #[cfg(target_family = "wasm")]
        let mut reply = self.route(request);
        let cache = !matches!(reply.status().as_u16(), 404 | 416);
        let headers = reply.headers_mut();
        if cache {
            headers
                .entry(header::CACHE_CONTROL)
                .or_insert(HeaderValue::from_static("no-store"));
        }
        if auth_header {
            headers.insert(
                "x-simulator-authentication",
                HeaderValue::from_static("required"),
            );
        }
        headers.insert(
            header::X_CONTENT_TYPE_OPTIONS,
            HeaderValue::from_static("nosniff"),
        );
        headers
            .entry(header::CONTENT_SECURITY_POLICY)
            .or_insert(HeaderValue::from_static(
                "default-src 'self'; frame-ancestors 'none'; form-action 'self'",
            ));
        reply
    }
    fn route(&self, mut request: Request<Vec<u8>>) -> Reply {
        if let Err((status, msg)) = validate(&request) {
            return error(status, msg);
        }
        let path = request.uri().path();
        let login = request.method() == "GET" && path == "/_simulator/login";
        let asset = request.method() == "GET"
            && path.starts_with("/_simulator/console/")
            && (path.ends_with(".js") || path.ends_with(".css"));
        #[cfg(all(feature = "console", not(target_family = "wasm")))]
        let asset = asset || tenka_sim_web::landing::is_public(path);
        if !login && !asset {
            match self.access.handle(&self.host, &request) {
                Ok(principal) => {
                    #[cfg(all(feature = "console", not(target_family = "wasm")))]
                    if let Some(reply) = tenka_sim_web::docs::catalog(&request) {
                        return Self::service_headers(reply);
                    }
                    #[cfg(all(
                        feature = "azure",
                        feature = "console",
                        not(target_family = "wasm")
                    ))]
                    if request.uri().path() == "/_simulator/docs/azure-queue/openapi.json" {
                        return tenka_sim_web::docs::queue_reference(
                            &request,
                            access::queue_owner(
                                &principal.selected,
                                principal.console_scope.is_some(),
                            ),
                        );
                    }
                    if request.uri().path() == "/_simulator/v1/capabilities" {
                        if request.method() != "GET" {
                            return Self::service_headers(
                                http::Response::builder()
                                    .status(StatusCode::METHOD_NOT_ALLOWED)
                                    .body(Vec::new())
                                    .unwrap(),
                            );
                        }
                        // Operators may choose an exercise identity. An empty
                        // selection tells the console to show the operator.
                        let selected = if principal.is_operator()
                            && request
                                .headers()
                                .get("x-simulator-principal")
                                .is_none_or(|s| s.is_empty())
                        {
                            ""
                        } else {
                            &principal.selected
                        };
                        // Only register services once they can handle requests.
                        // Compiled components alone do not imply support.
                        let mut capabilities = serde_json::json!({
                            "protocolVersion": "2026-11-03",
                            "simulatorVersion": env!("CARGO_PKG_VERSION"),
                            "principal": selected,
                            "identitySelection": principal.is_operator(),
                            "persistence": if self.persistent { "file" } else { "memory" },
                            "providers": [],
                            "services": {},
                            "cloudStorage": {}
                        });
                        if let Some(scope) = principal.console_scope {
                            capabilities["consoleScope"] = serde_json::json!(scope);
                        }
                        let mut body = capabilities.to_string().into_bytes();
                        body.push(b'\n');
                        return Self::service_headers(
                            http::Response::builder()
                                .header(header::CONTENT_TYPE, "application/json")
                                .body(body)
                                .unwrap(),
                        );
                    }
                    request
                        .extensions_mut()
                        .insert(std::sync::Arc::new(principal));
                }
                Err(reply) => return reply,
            }
        }
        #[cfg(all(feature = "console", not(target_family = "wasm")))]
        {
            if login {
                *request.uri_mut() = http::Uri::from_static("/_simulator/console/");
                request.headers_mut().remove("sec-fetch-site");
            }
            if request.uri().path() == "/_simulator/console"
                || request.uri().path().starts_with("/_simulator/console/")
                || request.uri().path() == "/_simulator/docs"
                || request.uri().path().starts_with("/_simulator/docs/")
                || tenka_sim_web::landing::handles(request.uri().path())
            {
                let mut bytes = [0; 30];
                if self.host.random(&mut bytes).is_err() {
                    return error(StatusCode::INTERNAL_SERVER_ERROR, "Internal Server Error");
                }
                request
                    .extensions_mut()
                    .insert(tenka_sim_web::console::StyleNonce(bytes));
                if let Some(response) = tenka_sim_web::console::serve(&request)
                    .or_else(|| tenka_sim_web::docs::serve(&request))
                    .or_else(|| tenka_sim_web::landing::serve(&request))
                {
                    return response;
                }
            }
        }
        Self::service_headers(handle_public(&request))
    }

    fn service_headers(mut reply: Reply) -> Reply {
        let headers = reply.headers_mut();
        headers.insert("x-tenkacloud-simulator", HeaderValue::from_static("true"));
        headers.insert(
            header::REFERRER_POLICY,
            HeaderValue::from_static("no-referrer"),
        );
        headers.insert(header::CONTENT_SECURITY_POLICY,HeaderValue::from_static("default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; font-src 'self' data:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'; sandbox allow-scripts allow-same-origin allow-downloads allow-forms"));
        reply
    }
}
