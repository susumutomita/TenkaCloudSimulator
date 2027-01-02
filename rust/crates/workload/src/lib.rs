//! Containers of a local engine that run the work of AWS services: the builds
//! of CodeBuild. Only a program that starts processes has this.
#![cfg(not(target_family = "wasm"))]

pub const COMPONENT: &str = "workload";

pub mod access;
pub mod agent;
pub mod browser;
pub mod builds;
pub mod certificate;
pub mod codebuild;
pub mod engine;
pub mod failure;
pub mod front;
pub mod host;
pub mod images;
pub mod log;
pub mod names;
pub mod proxy;
pub mod routes;
pub mod run;
pub mod service;
pub mod sign;
pub mod tasks;
#[cfg(all(test, unix))]
#[expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "files, processes and the clock of the tests"
)]
mod tests;
