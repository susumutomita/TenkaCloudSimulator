pub const COMPONENT: &str = "guest";

#[cfg(unix)]
pub mod bundle;
#[cfg(not(target_family = "wasm"))]
mod channel;
#[cfg(not(target_family = "wasm"))]
pub mod command;
#[cfg(not(target_family = "wasm"))]
pub mod hvf;
#[cfg(not(target_family = "wasm"))]
pub mod lease;
#[cfg(not(target_family = "wasm"))]
pub mod net;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod process;
#[cfg(not(target_family = "wasm"))]
pub mod qga;
#[cfg(not(target_family = "wasm"))]
pub mod qmp;
pub mod seed;
#[cfg(not(target_family = "wasm"))]
pub mod session;
#[cfg(unix)]
pub mod vm;

#[cfg(unix)]
pub mod battle;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod probeclock;

#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod probe;
