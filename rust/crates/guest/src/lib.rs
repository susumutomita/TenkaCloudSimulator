pub const COMPONENT: &str = "guest";

#[cfg(unix)]
pub mod bundle;
#[cfg(not(target_family = "wasm"))]
pub mod qmp;
pub mod seed;
