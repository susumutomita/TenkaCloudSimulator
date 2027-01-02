//! CDK's BucketDeployment construct. The results follow the function that aws-cdk-lib
//! ships for it, which runs `aws s3 sync` in Lambda.
mod files;
mod filter;
mod headers;
mod markers;
mod path;
mod properties;

use super::error::{Fault, Result, Word, new_fault};

pub use files::{Object, each};
pub use properties::{
    BucketDeployment, DeploymentFunction, MarkersConfig, parse_bucket_deployment,
    parse_old_destination,
};

/// Bounds the sources and the files of one deployment, which stay in memory.
pub const MAX_DEPLOYMENT: u64 = 512 << 20;
/// The limit of Amazon S3 for a key, in bytes. The names in a source have the same limit.
pub const MAX_KEY: usize = 1024;
/// The limit of the function's file system for one part of a name.
const MAX_NAME: usize = 255;

/// Whether the work may go on. A deployment can have millions of files and many thousands
/// of patterns, so every pass over them asks.
pub type Alive<'a> = &'a dyn Fn() -> Result;

fn fault(field: impl Into<Word>, kind: impl Into<Word>) -> Fault {
    new_fault("BucketDeployment", field, kind)
}

fn refuse<T>(field: impl Into<Word>, kind: impl Into<Word>) -> Result<T> {
    Err(fault(field, kind).into())
}
