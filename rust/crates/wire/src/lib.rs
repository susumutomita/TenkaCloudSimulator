//! Shared HTTP response encoding.
use http::{Response, StatusCode, header};

pub fn json(status: StatusCode, body: &'static [u8]) -> Response<Vec<u8>> {
    let mut response = Response::new(body.to_vec());
    *response.status_mut() = status;
    response.headers_mut().insert(
        header::CONTENT_TYPE,
        header::HeaderValue::from_static("application/json"),
    );
    response
}

/// The scheme of the accepted connection, for a link to this simulator. The
/// listener writes it into the address. A forwarded header never does.
pub fn scheme<B>(request: &http::Request<B>) -> &'static str {
    if request.uri().scheme_str() == Some("https") {
        "https"
    } else {
        "http"
    }
}

#[cfg(not(target_family = "wasm"))]
pub mod outbound;
#[cfg(not(target_family = "wasm"))]
pub mod private;
#[cfg(not(target_family = "wasm"))]
pub mod websocket;

pub mod google_azure_json;
pub mod local;
