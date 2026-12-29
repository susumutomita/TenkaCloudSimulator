//! Deterministic decisions over values supplied by transaction and wire adapters.
//! Keep all clocks, entropy, storage, host callbacks and wire codecs outside.
#![no_std]
#![forbid(unsafe_code)]

extern crate alloc;

pub mod access;
#[cfg(feature = "aws")]
pub mod aws;
#[cfg(feature = "azure")]
pub mod azure;
#[cfg(feature = "hybrid")]
pub mod delegation;
#[cfg(feature = "gcp")]
pub mod gcp;
pub mod handoff;
pub mod keys;
pub mod local;
pub mod policy;
pub mod scope;
pub mod state;
pub mod store;

pub mod registry;
pub mod startup;

#[cfg(feature = "aws")]
pub mod identity;
#[cfg(feature = "aws")]
pub mod identity_api;
pub mod management;
