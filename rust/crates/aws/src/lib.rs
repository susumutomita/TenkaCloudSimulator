pub const COMPONENT: &str = "aws";
pub mod iam;
pub mod schema;

#[cfg(not(target_family = "wasm"))]
pub mod keys;

#[cfg(all(not(target_family = "wasm"), feature = "python"))]
pub mod apigateway;
pub mod buckets;
pub mod cfn;
#[cfg(any(target_os = "linux", target_os = "macos"))]
pub mod cloudshell;
pub mod documents;
pub mod dynamodb;
mod ebs;
pub mod ec2;
pub mod elb;
pub mod identity;
pub mod inventory;
pub mod kms;
#[cfg(feature = "python")]
pub mod lambda;
pub mod logs;
pub mod monitoring;
pub mod parameters;
pub mod plans;
pub mod query;
pub mod roles;
pub mod route53;
pub mod sdk;
pub mod simpledb;
pub mod sns;
pub mod sqs;
pub mod ssm;
mod unique;
pub mod waf;
