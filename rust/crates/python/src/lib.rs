//! One isolated Python handler. The native interpreter and its assets stay out of browser builds.
use anyhow::Result;
use serde::Deserialize;
use serde_json::Value;
use std::time::Duration;

#[cfg(not(target_family = "wasm"))]
mod exchange;
#[cfg(not(target_family = "wasm"))]
mod native;
#[cfg(not(target_family = "wasm"))]
pub mod package;
#[cfg(not(target_family = "wasm"))]
pub use exchange::Exchange;
#[cfg(not(target_family = "wasm"))]
pub use native::run::{Execution, Invocation, Termination};
#[cfg(not(target_family = "wasm"))]
mod tree;
#[cfg(not(target_family = "wasm"))]
mod wasi;
#[cfg(not(target_family = "wasm"))]
pub use native::Native;

/// A Python exception is a function result. Sandbox failures are Rust errors.
#[derive(Debug, Deserialize)]
pub struct Response {
    pub payload: Value,
    pub error: bool,
}

/// Run index.handler(event, context) with no ambient authority or provider capabilities.
pub trait Python {
    fn invoke(&self, source: &str, event: &Value, timeout: Duration) -> Result<Response>;
}

pub const COMPONENT: &str = "python";
