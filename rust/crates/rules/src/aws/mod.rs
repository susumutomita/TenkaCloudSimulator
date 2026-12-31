//! AWS service rules and shared admission decisions.
pub mod apigateway;
pub mod cloudformation;
pub mod cloudfront;
pub mod codeconnections;
#[cfg(feature = "dynamodb")]
pub mod dynamodb;
pub mod iam;
pub mod lambda;
pub mod logs;
pub mod repostspace;
pub mod s3;
pub mod shared;
pub mod simpledb;
pub mod sns;
pub mod sqs;
pub mod ssm;
pub mod sts;

pub use repostspace as repost;
pub use shared::*;
