//! Static API reference. Catalog providers supply their generated documents separately.
use super::console::{file, finish, redirect};
use http::{Request, Response, header};

const POLICY: &str = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; font-src 'self'; connect-src 'self'; worker-src blob:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'";

fn asset(name: &str) -> Option<(&'static str, &'static [u8])> {
    include!(concat!(env!("OUT_DIR"), "/docs.rs"))
}

pub fn serve(request: &Request<Vec<u8>>) -> Option<Response<Vec<u8>>> {
    let name = request.uri().path().strip_prefix("/_simulator/docs/")?;
    let mut reply = if name == "index.html" || name.ends_with("/index.html") {
        redirect("./", request)
    } else {
        let (mime, bytes) = asset(if name.is_empty() { "index.html" } else { name })?;
        file(request, mime, bytes)
    };
    reply
        .headers_mut()
        .insert(header::CONTENT_SECURITY_POLICY, POLICY.parse().unwrap());
    Some(finish(request, reply))
}
