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

#[cfg(not(target_family = "wasm"))]
pub mod websocket;

pub mod google_azure_json;
pub mod local;
