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
mod change;
pub mod container;
mod download;
mod finish;
mod logs;
pub mod plan;
pub mod ports;
mod project;
mod read;
pub mod settings;
pub mod source;
pub mod start;
mod tar;
mod worker;

pub use build::{Build, Identity, Steps, active, find};

use http::Extensions;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook, Input, Platform, internal},
    dispatch::Fields,
    generate::Entropy,
    lookup::Lookup,
    raw::Raw,
    references::Result,
    value::{self, Failure},
};
use time::OffsetDateTime;

pub const MODEL: &str = "codebuild";

pub(crate) const HOOKS: &[Attachment] = &[
    (
        "codebuild.CreateProject.check",
        Hook::Check(project::created),
    ),
    (
        "codebuild.UpdateProject.check",
        Hook::Check(project::updated),
    ),
    (
        "codebuild.UpdateProject.merged",
        Hook::Merged(project::merged),
    ),
    ("codebuild.StartBuild.check", Hook::Check(start::check)),
    ("codebuild.StartBuild.handle", Hook::Handle(start::start)),
    (
        "codebuild.BatchGetBuilds.check",
        Hook::Check(read::check_ids),
    ),
    (
        "codebuild.BatchGetBuilds.handle",
        Hook::Handle(read::batch_get),
    ),
    ("codebuild.StopBuild.check", Hook::Check(read::check_ids)),
    ("codebuild.StopBuild.handle", Hook::Handle(change::stop)),
    (
        "codebuild.BatchDeleteBuilds.check",
        Hook::Check(read::check_ids),
    ),
    (
        "codebuild.BatchDeleteBuilds.handle",
        Hook::Handle(change::delete),
    ),
    ("codebuild.ListBuilds.handle", Hook::Handle(read::list)),
    (
        "codebuild.ListBuildsForProject.handle",
        Hook::Handle(read::list_for_project),
    ),
];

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

/// The members of a request as a row keeps them.
fn stored(input: &Input) -> Result<Fields> {
    input
        .iter()
        .map(|(name, value)| Ok((name.clone(), value.stored().map_err(Failure::from)?)))
        .collect()
}

/// The answer in the official output shape of the operation.
fn answer(q: &Lookup<'_, '_, '_, '_>, out: Vec<(&str, Raw)>) -> Result<Fields> {
    let model = q.call.service.model();
    let shape = model
        .operations
        .get(q.call.name)
        .and_then(|operation| operation.output.as_deref())
        .ok_or_else(internal)?;
    let out = out.into_iter().map(|(name, item)| (name.into(), item));
    match value::project(model, shape, &Raw::Object(out.collect()), 0) {
        Some(Raw::Object(fields)) => Ok(fields),
        _ => Err(internal().into()),
    }
}
