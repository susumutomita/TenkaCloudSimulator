//! Static API reference. Catalog providers supply their generated documents separately.
use super::console::{error, file, finish, redirect};
use http::{Method, Request, Response, StatusCode, header};
use std::fmt::Write;

const POLICY: &str = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self'; connect-src 'self'; worker-src blob:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'";

fn asset(name: &str) -> Option<(&'static str, &'static [u8])> {
    include!(concat!(env!("OUT_DIR"), "/docs.rs"))
}

fn directory(name: &str) -> Option<&'static [&'static str]> {
    include!(concat!(env!("OUT_DIR"), "/directories.rs"))
}

type Input = Request<Vec<u8>>;
type Reply = Response<Vec<u8>>;
const HTML: &str = "text/html; charset=utf-8";

// Go's ServeMux canonicalizes the directory before StripPrefix and FileServer.
fn root_redirect(request: &Input) -> Reply {
    let mut reply = redirect("/_simulator/docs/", request);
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
    finish(request, reply)
}

fn listing(entries: &[&str]) -> Reply {
    let mut text = String::from(
        "<!doctype html>\n<meta name=\"viewport\" content=\"width=device-width\">\n<pre>\n",
    );
    for name in entries {
        writeln!(text, "<a href=\"{name}\">{name}</a>").unwrap();
    }
    text.push_str("</pre>\n");
    Response::builder()
        .header(header::CONTENT_TYPE, HTML)
        .body(text.into_bytes())
        .unwrap()
}

pub fn serve(request: &Input) -> Option<Reply> {
    let path = request.uri().path();
    if path == "/_simulator/docs" {
        return Some(root_redirect(request));
    }
    let name = path.strip_prefix("/_simulator/docs/")?;
    let clean = name.trim_end_matches('/');
    let base = clean.rsplit('/').next().unwrap();
    let dynamic = matches!(
        clean.split('/').next(),
        Some("catalog" | "gcp-catalog" | "azure-catalog" | "azure-data" | "vmware-cloud" | "rosa")
    );
    let mut reply = if name == "index.html" || name.ends_with("/index.html") {
        redirect("./", request)
    } else if let Some((mime, bytes)) = asset(if name.is_empty() { "index.html" } else { clean }) {
        if name.ends_with('/') {
            redirect(&format!("../{base}"), request)
        } else {
            file(request, mime, bytes)
        }
    } else if !name.is_empty()
        && !name.ends_with('/')
        && (directory(name).is_some()
            || (dynamic && !name.contains('/') && asset(&format!("{name}.html")).is_some()))
    {
        redirect(&format!("{base}/"), request)
    } else if let Some(entries) = directory(clean) {
        listing(entries)
    } else if dynamic || name == "azure-queue/openapi.json" {
        // The service owns these routes. Do not simulate a generated document
        // with a static file or report a missing document for an unported API.
        return None;
    } else {
        error(StatusCode::NOT_FOUND, "404 page not found\n")
    };
    reply
        .headers_mut()
        .insert(header::CONTENT_SECURITY_POLICY, POLICY.parse().unwrap());
    Some(finish(request, reply))
}
