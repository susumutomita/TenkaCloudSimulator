use super::{Host, access::Access, handle_public, schema};
use http::{
    Request, Response, StatusCode,
    header::{self, HeaderValue},
};
use std::{net::IpAddr, sync::Mutex};

type Reply = Response<Vec<u8>>;
pub struct Simulator<H> {
    host: H,
    access: Access,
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
    if host.contains('@')
        || (name != "localhost"
            && !name
                .parse::<IpAddr>()
                .is_ok_and(|ip| ip.to_canonical().is_loopback()))
    {
        return Err((forbidden, "Unrecognized simulator host"));
    }
    if let Some(origin) = h.get(header::ORIGIN).filter(|o| !o.is_empty()) {
        let scheme = request.uri().scheme_str().unwrap_or("http");
        if origin.as_bytes() != format!("{scheme}://{host}").as_bytes() {
            return Err((forbidden, "Cross-origin request rejected"));
        }
    }
    let path = request.uri().path();
    if !path.starts_with("/_simulator/")
        && percent_encoding::percent_decode_str(path)
            .decode_utf8_lossy()
            .starts_with("/_simulator/")
    {
        return Err((StatusCode::BAD_REQUEST, "Encoded simulator path rejected"));
    }
    let navigation = request.method() == "GET"
        && matches!(path, "/_simulator/login" | "/_simulator/terminal")
        && request.uri().query().unwrap_or_default().is_empty()
        && h.get("sec-fetch-mode").is_some_and(|v| v == "navigate")
        && h.get("sec-fetch-dest").is_some_and(|v| v == "document");
    if !navigation && h.get("sec-fetch-site").is_some_and(|v| v == "cross-site") {
        return Err((forbidden, "Cross-site request rejected"));
    }
    Ok(())
}

impl<H: Host> Simulator<H> {
    pub fn new(host: H, operator: &str, mut state: schema::Database) -> Result<Self, String> {
        let access = Access::new(operator)?;
        schema::bind_providers(&mut state, &host).map_err(|e| e.to_string())?;
        Ok(Self {
            host,
            access,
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
        let mut reply = handle_public(&request);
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
