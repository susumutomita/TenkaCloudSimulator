pub const COMPONENT: &str = "aws";
#[cfg(all(
    feature = "python",
    any(not(target_family = "wasm"), feature = "browser-stack")
))]
pub mod apigateway;
pub mod cloudformation;
pub mod cloudfront;
pub mod codecatalyst;
#[path = "codestar-notifications/mod.rs"]
pub mod codestar_notifications;
#[cfg(feature = "dynamodb")]
pub mod dynamodb;
pub mod ec2;
pub mod elb;
pub mod iam;
pub mod kms;
#[cfg(feature = "python")]
pub mod lambda;
pub mod logs;
pub mod route53;
pub mod s3;
pub mod secretsmanager;
pub mod shared;
pub mod simpledb;
pub mod sns;
pub mod sqs;
pub mod ssm;
pub mod sts;
pub mod support;

// Keep the original module paths available to embedders.
pub use cloudformation as cfn;
pub use iam::{identity, roles};
pub use s3 as buckets;
pub(crate) use shared::unique;
pub use shared::{schema, sdk};
#[cfg(not(target_family = "wasm"))]
pub use ssm::keys;
pub use ssm::{documents, inventory, parameters};
pub use sts as query;
