pub const COMPONENT: &str = "aws";
#[cfg(all(
    feature = "python",
    any(not(target_family = "wasm"), feature = "browser-stack")
))]
pub mod apigateway;
// Plans scale tables, so they need the table state.
#[cfg(feature = "dynamodb")]
#[path = "autoscaling-plans/mod.rs"]
pub mod autoscaling_plans;
pub mod bedrock_runtime;
pub mod claudeplatform;
pub mod cloudformation;
pub mod cloudfront;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod cloudshell;
pub mod cloudwatch;
pub mod codecatalyst;
#[path = "codestar-notifications/mod.rs"]
pub mod codestar_notifications;
#[cfg(feature = "dynamodb")]
pub mod dynamodb;
mod ebs;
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
pub mod wafv2;

// Keep the original module paths available to embedders.
#[cfg(feature = "dynamodb")]
pub use autoscaling_plans as plans;
pub use cloudformation as cfn;
pub use cloudwatch as monitoring;
pub use iam::{identity, roles};
pub use s3 as buckets;
pub(crate) use shared::unique;
pub use shared::{schema, sdk, worker};
#[cfg(not(target_family = "wasm"))]
pub use ssm::keys;
pub use ssm::{documents, inventory, parameters};
pub use sts as query;
pub use wafv2 as waf;
