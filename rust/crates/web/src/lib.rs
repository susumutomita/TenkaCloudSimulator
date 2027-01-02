pub const COMPONENT: &str = "web";

#[cfg(not(target_family = "wasm"))]
pub mod console;

#[cfg(not(target_family = "wasm"))]
pub mod docs;
#[cfg(not(target_family = "wasm"))]
pub mod landing;

#[cfg(not(target_family = "wasm"))]
mod reference;
