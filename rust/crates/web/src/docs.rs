//! Static API reference. Catalog providers supply their generated documents separately.
use super::console::{error, file, finish, redirect, root_redirect};
use http::{Request, Response, StatusCode, header};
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
        return Some(root_redirect(request, "/_simulator/docs/"));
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
    } else if let Some(entries) = super::reference::files(clean) {
        listing(entries)
    } else if let Some(data) = super::reference::render(clean) {
        if name.ends_with('/') {
            redirect(&format!("../{base}"), request)
        } else {
            file(request, "application/json", &data)
        }
    } else if let Some(entries) = directory(clean) {
        listing(entries)
    } else if (dynamic && super::reference::files(clean.split('/').next()?).is_none())
        || name == "azure-queue/openapi.json"
    {
        // The service owns these routes. Do not simulate a generated document
        // with a static file or report a missing document for an unported API.
        return None;
    } else {
        error(StatusCode::NOT_FOUND, "404 page not found\n")
    };
    reply
        .headers_mut()
        .insert(header::CONTENT_SECURITY_POLICY, POLICY.parse().unwrap());
    // FileServer sets an explicit length for regular files. For a directory
    // listing net/http infers it only while the body fits its write buffer.
    if request.method() == "HEAD"
        && reply.body().len() > 2048
        && !reply.headers().contains_key(header::CONTENT_LENGTH)
    {
        reply.body_mut().clear();
    }
    Some(finish(request, reply))
}

#[cfg(feature = "azure")]
pub fn queue_reference(request: &Input, owner: bool) -> Reply {
    let mut reply = queue_reply(request, owner);
    reply
        .headers_mut()
        .insert(header::CONTENT_SECURITY_POLICY, POLICY.parse().unwrap());
    finish(request, reply)
}

#[cfg(feature = "azure")]
fn queue_reply(request: &Input, owner: bool) -> Reply {
    if request.method() != "GET" {
        return Response::builder()
            .status(StatusCode::METHOD_NOT_ALLOWED)
            .header(header::ALLOW, "GET")
            .body(vec![])
            .unwrap();
    }
    if !owner {
        return error(
            StatusCode::FORBIDDEN,
            "Local Azure storage account owner required\n",
        );
    }
    let doc = super::reference::document("azure-queue/openapi.json").unwrap();
    Response::builder()
        .header(header::CONTENT_TYPE, "application/json")
        .body(super::reference::encode(&doc, false))
        .unwrap()
}

#[cfg(all(test, feature = "gcp"))]
mod tests {
    use super::*;

    #[test]
    fn generated_files_follow_file_server_semantics() {
        let request = |method: &str, path: &str| {
            serve(
                &Request::builder()
                    .method(method)
                    .uri(format!("/_simulator/docs/gcp-catalog/{path}"))
                    .body(vec![])
                    .unwrap(),
            )
            .unwrap()
        };
        let missing = request("GET", "missing.json");
        assert_eq!(missing.status(), StatusCode::NOT_FOUND);
        assert_eq!(missing.body(), b"404 page not found\n");
        assert!(!missing.headers().contains_key(header::CACHE_CONTROL));
        let head = request("HEAD", "");
        assert_eq!(head.status(), StatusCode::OK);
        assert!(head.body().is_empty());
        assert!(!head.headers().contains_key(header::CONTENT_LENGTH));
        let index = request("HEAD", "index.json");
        assert_eq!(
            index.headers()[header::CONTENT_LENGTH],
            request("GET", "index.json").body().len().to_string()
        );
    }
}

/// Console metadata requires a valid session even when the reference is public.
pub fn catalog(request: &Input) -> Option<Reply> {
    let render = super::reference::catalog(request.uri().path())?;
    let response = Response::builder();
    Some(if request.method() == "GET" {
        response
            .header(header::CONTENT_TYPE, "application/json")
            .body(render())
            .unwrap()
    } else {
        response
            .status(StatusCode::METHOD_NOT_ALLOWED)
            .body(Vec::new())
            .unwrap()
    })
}
