//! AWS service rules and shared admission decisions.
pub mod apigateway;
pub mod apprunner;
pub mod autoscaling;
#[path = "autoscaling-plans/mod.rs"]
pub mod autoscaling_plans;
pub mod cloudformation;
pub mod cloudfront;
pub mod cloudwatch;
pub mod codebuild;
pub mod codecatalyst;
pub mod codeconnections;
pub mod codepipeline;
#[path = "codestar-notifications/mod.rs"]
pub mod codestar_notifications;
pub mod config;
#[cfg(feature = "dynamodb")]
pub mod dynamodb;
pub mod ec2;
pub mod iam;
pub mod kms;
pub mod lambda;
pub mod logs;
pub mod redshift_data;
pub mod repostspace;
pub mod s3;
pub mod shared;
pub mod simpledb;
pub mod sns;
pub mod sqs;
pub mod ssm;
pub mod sts;
pub mod support;
pub mod wafv2;
pub mod wellarchitected;

pub use repostspace as repost;
pub use shared::*;
