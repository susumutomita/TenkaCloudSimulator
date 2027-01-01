//! Private Ethernet observations; the NIC owner retains authorization.
pub mod arp;
#[cfg(not(target_family = "wasm"))]
pub mod frame;
pub mod packet;
pub mod routes;
#[cfg(not(target_family = "wasm"))]
pub mod sessions;

const MAX_FRAME_BYTES: usize = 1514;
pub mod tcp;
