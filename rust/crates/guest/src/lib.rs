#[cfg(not(target_family = "wasm"))]
mod channel;
#[cfg(not(target_family = "wasm"))]
pub mod command;
#[cfg(not(target_family = "wasm"))]
pub mod qga;
#[cfg(not(target_family = "wasm"))]
pub mod qmp;
#[cfg(not(target_family = "wasm"))]
pub mod session;

pub const COMPONENT: &str = "guest";

pub mod net;
