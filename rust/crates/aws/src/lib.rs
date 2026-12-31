pub const COMPONENT: &str = "aws";
pub mod iam;
pub mod schema;

#[cfg(not(target_family = "wasm"))]
pub mod keys;

#[cfg(all(
    feature = "python",
    any(not(target_family = "wasm"), feature = "browser-stack")
))]
pub mod apigateway;
pub mod buckets;
pub mod cfn;
pub mod documents;
#[cfg(feature = "dynamodb")]
pub mod dynamodb;
pub mod identity;
pub mod inventory;
#[cfg(feature = "python")]
pub mod lambda;
pub mod logs;
pub mod parameters;
pub mod query;
pub mod roles;
pub mod sdk;
pub mod simpledb;
pub mod sns;
pub mod sqs;
pub mod ssm;
mod unique;
