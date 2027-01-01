//! Deterministic decisions over values supplied by transaction and wire adapters.
//! Keep all clocks, entropy, storage, host callbacks and wire codecs outside.
#![no_std]
#![forbid(unsafe_code)]

extern crate alloc;

pub mod access;
#[cfg(feature = "aws")]
pub use aws::apigateway;
#[cfg(feature = "aws")]
pub mod aws;
#[cfg(feature = "azure")]
pub mod azure;
#[cfg(feature = "aws")]
pub mod deflate;
#[cfg(feature = "hybrid")]
pub mod delegation;
#[cfg(feature = "dynamodb")]
pub use aws::dynamodb;
#[cfg(feature = "entra")]
pub mod entra;
#[cfg(feature = "gcp")]
pub mod gcp;
pub mod handoff;
pub mod keys;
pub mod local;
#[cfg(feature = "partners")]
pub mod partners;
pub mod policy;
#[cfg(feature = "sakura")]
pub mod sakura {
    pub mod directory;
}
pub mod scope;
pub mod state;
pub mod store;

pub mod registry;
pub mod startup;

#[cfg(feature = "aws")]
pub use aws::autoscaling_plans as plans;
#[cfg(feature = "aws")]
pub use aws::cloudformation as cfn;
#[cfg(feature = "aws")]
pub use aws::cloudwatch as monitoring;
#[cfg(feature = "aws")]
pub use aws::iam::identity;
#[cfg(feature = "aws")]
pub use aws::iam::identity_api;
#[cfg(feature = "aws")]
pub use aws::lambda;
#[cfg(feature = "aws")]
pub use aws::logs;
#[cfg(feature = "aws")]
pub use aws::s3 as buckets;
#[cfg(feature = "aws")]
pub use aws::ssm::documents;
#[cfg(feature = "aws")]
pub use aws::ssm::inventory;
pub mod management;
#[cfg(feature = "aws")]
pub use aws::iam::roles;
#[cfg(feature = "aws")]
pub use aws::shared::sdk;
#[cfg(feature = "aws")]
pub use aws::simpledb;
#[cfg(feature = "aws")]
pub use aws::sns;
#[cfg(feature = "aws")]
pub use aws::sqs;
#[cfg(feature = "aws")]
pub use aws::ssm;
#[cfg(feature = "aws")]
pub use aws::ssm::parameters;
#[cfg(feature = "aws")]
pub use aws::wafv2 as waf;
pub mod terminal;
