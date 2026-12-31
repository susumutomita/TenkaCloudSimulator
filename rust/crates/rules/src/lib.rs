//! Deterministic decisions over values supplied by transaction and wire adapters.
//! Keep all clocks, entropy, storage, host callbacks and wire codecs outside.
#![no_std]
#![forbid(unsafe_code)]

extern crate alloc;

pub mod access;
#[cfg(feature = "aws")]
pub mod apigateway;
#[cfg(feature = "aws")]
pub mod aws;
#[cfg(feature = "azure")]
pub mod azure;
#[cfg(feature = "hybrid")]
pub mod delegation;
#[cfg(feature = "dynamodb")]
pub mod dynamodb;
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
pub mod buckets;
#[cfg(feature = "aws")]
pub mod cfn;
#[cfg(feature = "aws")]
pub mod documents;
#[cfg(feature = "aws")]
pub mod identity;
#[cfg(feature = "aws")]
pub mod identity_api;
#[cfg(feature = "aws")]
pub mod inventory;
#[cfg(feature = "aws")]
pub mod lambda;
#[cfg(feature = "aws")]
pub mod logs;
pub mod management;
#[cfg(feature = "aws")]
pub mod parameters;
#[cfg(feature = "aws")]
pub mod roles;
#[cfg(feature = "aws")]
pub mod sdk;
#[cfg(feature = "aws")]
pub mod simpledb;
#[cfg(feature = "aws")]
pub mod sns;
#[cfg(feature = "aws")]
pub mod sqs;
#[cfg(feature = "aws")]
pub mod ssm;
pub mod terminal;
