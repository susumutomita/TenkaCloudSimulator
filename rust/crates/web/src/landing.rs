//! Embedded product information and redistribution notices, for native builds.
//! Check Host, Origin and Fetch Metadata before testing the public allowlist.
//! All other paths, including the license directory, require normal access.
#![cfg(not(target_family = "wasm"))]

use crate::console::{error, file, finish, redirect};
use http::{Method, Request, Response, StatusCode, header};
use std::fmt::Write;

type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;

const HTML: &str = "text/html; charset=utf-8";
const JS: &str = "text/javascript; charset=utf-8";
const LICENSES: &str = "/_simulator/licenses/";

// Keep path admission and asset lookup inseparable. In particular,
// /_simulator/landing/index.html is not the product information URL.
fn public_asset(path: &str) -> Option<(&'static str, &'static [u8])> {
    Some(match path {
        "/_simulator/" => (
            HTML,
            include_bytes!("../../../../internal/server/landing/index.html"),
        ),
        "/_simulator/landing/landing.css" => (
            "text/css; charset=utf-8",
            include_bytes!("../../../../internal/server/landing/landing.css"),
        ),
        "/_simulator/landing/landing.mjs" => (
            JS,
            include_bytes!("../../../../internal/server/landing/landing.mjs"),
        ),
        "/_simulator/landing/topology-canvas.mjs" => (
            JS,
            include_bytes!("../../../../internal/server/landing/topology-canvas.mjs"),
        ),
        "/_simulator/landing/topology-data.mjs" => (
            JS,
            include_bytes!("../../../../internal/server/landing/topology-data.mjs"),
        ),
        _ => return None,
    })
}

pub fn is_public(path: &str) -> bool {
    public_asset(path).is_some()
}

pub fn handles(path: &str) -> bool {
    matches!(
        path,
        "/_simulator/" | "/_simulator/landing" | "/_simulator/licenses"
    ) || path.starts_with("/_simulator/landing/")
        || path.starts_with(LICENSES)
}

/// Called after ingress has checked authentication on every non-public path.
pub fn serve(request: &Input) -> Option<Reply> {
    let path = request.uri().path();
    let reply = if let Some((mime, bytes)) = public_asset(path) {
        if matches!(*request.method(), Method::GET | Method::HEAD) {
            let mut reply = file(request, mime, bytes);
            // Go sets the module MIME before ServeContent evaluates If-Match.
            if mime == JS && reply.status() == StatusCode::PRECONDITION_FAILED {
                reply
                    .headers_mut()
                    .insert(header::CONTENT_TYPE, header::HeaderValue::from_static(JS));
            }
            reply
        } else {
            Response::builder()
                .status(StatusCode::METHOD_NOT_ALLOWED)
                .header(header::ALLOW, "GET, HEAD")
                .body(Vec::new())
                .unwrap()
        }
    } else if path == "/_simulator/licenses" {
        directory_redirect(request)
    } else if let Some(name) = path.strip_prefix(LICENSES) {
        license(request, name)
    } else if handles(path) {
        // Go uses http.NotFound here, which preserves Cache-Control.
        let mut reply = error(StatusCode::NOT_FOUND, "404 page not found\n");
        reply.headers_mut().insert(
            header::CACHE_CONTROL,
            header::HeaderValue::from_static("no-store"),
        );
        reply
    } else {
        return None;
    };
    Some(finish(request, reply))
}

// FileServer lists the directory in filename order. Each of these embedded
// names is plain ASCII and requires no HTML or URL escaping.
macro_rules! notices {
    ($($name:literal),+ $(,)?) => {
        &[$(($name, include_bytes!(concat!("../../../../internal/legal/assets/", $name)))),+]
    };
}
const NOTICES: &[(&str, &[u8])] = notices!(
    "AZURE-REST-API-SPECS-NOTICES.txt",
    "BOTOCORE-NOTICES.txt",
    "CONSOLE-NOTICES.txt",
    "GO-NOTICES.txt",
    "GOOGLE-DISCOVERY-NOTICES.txt",
    "GUESTTCP-NOTICES.txt",
    "KUMO-LICENSE.txt",
    "LIBINJECTION-COPYING.txt",
    "LIBINJECTION-PROVENANCE.txt",
    "PYTHON-NOTICES.txt",
    "SCALAR-BUNDLED-NOTICES.txt",
    "SCALAR-LICENSE",
);

fn license(request: &Input, name: &str) -> Reply {
    if name.is_empty() {
        let mut listing = String::from(
            "<!doctype html>\n<meta name=\"viewport\" content=\"width=device-width\">\n<pre>\n",
        );
        for (file, _) in NOTICES {
            writeln!(listing, "<a href=\"{file}\">{file}</a>").unwrap();
        }
        listing.push_str("</pre>\n");
        return Response::builder()
            .header(header::CONTENT_TYPE, HTML)
            .header(header::CONTENT_LENGTH, listing.len())
            .body(listing.into_bytes())
            .unwrap();
    }
    if name == "index.html" || name.ends_with("/index.html") {
        return redirect("./", request);
    }
    match NOTICES
        .iter()
        .find(|(file, _)| *file == name.trim_end_matches('/'))
    {
        Some((name, _)) if request.uri().path().ends_with('/') => {
            redirect(&format!("../{name}"), request)
        }
        Some((_, bytes)) => file(request, "text/plain; charset=utf-8", bytes),
        None => error(StatusCode::NOT_FOUND, "404 page not found\n"),
    }
}

// ServeMux adds a trailing slash before passing the request to FileServer.
fn directory_redirect(request: &Input) -> Reply {
    let mut reply = redirect(LICENSES, request);
    *reply.status_mut() = StatusCode::TEMPORARY_REDIRECT;
    if matches!(*request.method(), Method::GET | Method::HEAD) {
        reply
            .headers_mut()
            .insert(header::CONTENT_TYPE, header::HeaderValue::from_static(HTML));
        if request.method() == Method::GET {
            let target = reply.headers()[header::LOCATION]
                .to_str()
                .unwrap()
                .replace('&', "&amp;")
                .replace('<', "&lt;")
                .replace('>', "&gt;")
                .replace('"', "&#34;")
                .replace('\'', "&#39;");
            *reply.body_mut() =
                format!("<a href=\"{target}\">Temporary Redirect</a>.\n\n").into_bytes();
        }
    }
    reply
}
