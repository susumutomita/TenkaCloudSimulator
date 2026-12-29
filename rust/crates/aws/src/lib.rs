pub const COMPONENT: &str = "aws";
pub mod iam;
pub mod schema;

#[cfg(not(target_family = "wasm"))]
pub mod keys;

pub mod buckets;
pub mod identity;
pub mod query;
pub mod sdk;
