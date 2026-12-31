//! Private Ethernet observations; the NIC owner retains authorization.
pub mod arp;
pub mod packet;
pub mod routes;

const MAX_FRAME_BYTES: usize = 1514;
pub mod tcp;
