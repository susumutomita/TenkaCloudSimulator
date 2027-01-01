//! Isolated Python handlers. Only native builds embed interpreter assets.
use anyhow::Result;
use serde::Deserialize;
use serde_json::Value;
use std::time::Duration;

#[cfg(any(not(target_family = "wasm"), feature = "browser-host"))]
mod exchange;
#[cfg(not(target_family = "wasm"))]
mod native;
#[cfg(any(not(target_family = "wasm"), feature = "browser-package"))]
pub mod package;
#[cfg(not(target_family = "wasm"))]
pub use exchange::Exchange;
#[cfg(any(not(target_family = "wasm"), feature = "browser-package"))]
pub use execution::{Execution, Termination};
#[cfg(not(target_family = "wasm"))]
pub use native::run::{Invocation, Waited};
#[cfg(all(target_family = "wasm", feature = "browser-host"))]
mod browser;
#[cfg(any(
    not(target_family = "wasm"),
    feature = "browser-host",
    feature = "browser-package"
))]
mod execution;
#[cfg(any(not(target_family = "wasm"), feature = "browser-host"))]
mod tree;
#[cfg(any(not(target_family = "wasm"), feature = "browser-host"))]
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

#[cfg(any(
    all(not(target_family = "wasm"), test),
    all(target_family = "wasm", feature = "browser-host")
))]
mod frame;
#[cfg(any(
    not(target_family = "wasm"),
    feature = "browser-host",
    feature = "browser-package"
))]
mod names;
#[cfg(any(
    all(not(target_family = "wasm"), test),
    all(target_family = "wasm", feature = "browser-host")
))]
mod pinned;
