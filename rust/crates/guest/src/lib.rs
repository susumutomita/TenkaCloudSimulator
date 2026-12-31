pub const COMPONENT: &str = "guest";

#[cfg(not(target_family = "wasm"))]
pub mod lease;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod process;
