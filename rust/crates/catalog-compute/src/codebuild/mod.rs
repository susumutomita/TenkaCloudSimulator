//! AWS CodeBuild. A project is a generic row of the catalog. A build is a row
//! of its own that keeps what was decided when it started: a plan that every
//! read evaluates at its own time, or the course of its container.
//!
//! CodePipeline starts a build with `admit::admit` in its own transaction and
//! calls `Admission::launch` after the commit. An admission that is dropped
//! gives its place back.
pub mod admit;
mod build;
mod buildspec;
pub mod container;
pub mod plan;
pub mod ports;
pub mod settings;

pub use build::{Build, Identity, Steps, active, find};

use http::Extensions;
use tenka_sim_aws_catalog::{
    attach::{self, Platform},
    generate::Entropy,
    lookup::Lookup,
    value::Failure,
};
use time::OffsetDateTime;

pub const MODEL: &str = "codebuild";

/// Where and when a build is worked on, and with what.
pub struct Scope<'a> {
    pub region: &'a str,
    pub account: &'a str,
    pub now: OffsetDateTime,
    pub entropy: &'a mut dyn Entropy,
    pub platform: &'a dyn Platform,
    pub extensions: &'a Extensions,
}

impl<'a> Scope<'a> {
    pub fn of(q: &'a mut Lookup<'_, '_, '_, '_>) -> Self {
        Self {
            region: &q.call.region,
            account: q.env.account,
            now: q.env.now,
            platform: q.rds.platform.unwrap_or(&attach::Alone),
            extensions: q.call.request.extensions(),
            entropy: &mut *q.env.entropy,
        }
    }
    pub fn config(&self) -> &'a ports::Config {
        ports::Config::of(self.extensions)
    }
    pub fn caller(&self) -> ports::Caller<'a> {
        ports::Caller {
            region: self.region,
            platform: self.platform,
            extensions: self.extensions,
        }
    }
    /// The time in the milliseconds that the rows of builds keep.
    pub fn millis(&self) -> i64 {
        millis(self.now)
    }
    fn arn(&self, kind: &str, name: &str) -> String {
        arn(self.region, self.account, kind, name)
    }
}

pub(crate) fn millis(now: OffsetDateTime) -> i64 {
    i64::try_from(now.unix_timestamp_nanos().div_euclid(1_000_000)).unwrap_or(i64::MAX)
}

pub(crate) fn arn(region: &str, account: &str, kind: &str, name: &str) -> String {
    format!("arn:aws:codebuild:{region}:{account}:{kind}/{name}")
}

pub fn invalid(message: impl Into<String>) -> Failure {
    attach::fault("validation", "InvalidInputException", message)
}
pub fn not_found(message: impl Into<String>) -> Failure {
    attach::fault("notfound", "ResourceNotFoundException", message)
}
pub fn limited(message: impl Into<String>) -> Failure {
    attach::fault("limit", "AccountLimitExceededException", message)
}
