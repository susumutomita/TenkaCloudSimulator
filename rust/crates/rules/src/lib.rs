//! Deterministic decisions over values supplied by transaction and wire adapters.
//! Keep all clocks, entropy, storage, host callbacks and wire codecs outside.
#![no_std]
#![forbid(unsafe_code)]

extern crate alloc;

pub mod access;
pub mod handoff;
pub mod policy;
pub mod store;
