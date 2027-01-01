//! AWS CodePipeline: declarations, executions, actions, approvals, sources.
//!
//! `check` and `plan` decide over JSON alone. `job` and its parts change the
//! state inside one transaction. `serve` answers the requests, and `work`
//! holds what happens beside them: reads of repositories and the delivery
//! of events.
mod action;
mod advance;
mod build;
mod check;
pub mod events;
mod execution;
mod job;
mod json;
mod lists;
pub mod notices;
mod plan;
mod serve;
mod source;
#[cfg(test)]
mod tests;
mod watch;
mod work;

use serde_json::{Value, json};
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Hook},
    raw::{Raw, encode},
    references::{Error, Result},
    store::{self, digest},
    value::Failure,
};

pub use job::{Job, Scene};
pub use serve::StackTags;
pub use watch::{Desk, send, watch, work};
pub use work::{Sources, Task};

pub const HOOKS: &[Attachment] = &[
    (
        "codepipeline.CreatePipeline.check",
        Hook::Check(check::create),
    ),
    (
        "codepipeline.CreatePipeline.handle",
        Hook::Handle(serve::create),
    ),
    (
        "codepipeline.UpdatePipeline.check",
        Hook::Check(check::update),
    ),
    (
        "codepipeline.UpdatePipeline.handle",
        Hook::Handle(serve::update),
    ),
    ("codepipeline.GetPipeline.handle", Hook::Handle(serve::get)),
    (
        "codepipeline.StartPipelineExecution.check",
        Hook::Check(check::start),
    ),
    (
        "codepipeline.StartPipelineExecution.handle",
        Hook::Handle(serve::start),
    ),
    (
        "codepipeline.StopPipelineExecution.check",
        Hook::Check(check::stop),
    ),
    (
        "codepipeline.StopPipelineExecution.handle",
        Hook::Handle(serve::stop),
    ),
    (
        "codepipeline.GetPipelineExecution.handle",
        Hook::Handle(lists::execution),
    ),
    (
        "codepipeline.ListPipelineExecutions.handle",
        Hook::Handle(lists::executions),
    ),
    (
        "codepipeline.GetPipelineState.handle",
        Hook::Handle(lists::state),
    ),
    (
        "codepipeline.ListActionExecutions.check",
        Hook::Check(check::actions),
    ),
    (
        "codepipeline.ListActionExecutions.handle",
        Hook::Handle(lists::actions),
    ),
    (
        "codepipeline.PutApprovalResult.check",
        Hook::Check(check::approve),
    ),
    (
        "codepipeline.PutApprovalResult.handle",
        Hook::Handle(serve::approve),
    ),
    ("codepipeline.TagResource.check", Hook::Check(check::tag)),
    (
        "codepipeline.UntagResource.check",
        Hook::Check(check::untag),
    ),
];

const SERVICE: &str = "codepipeline";

/// A stored object that is not what this service wrote.
fn broken(what: &'static str) -> Error {
    store::Error::Invalid(what).into()
}

/// The JSON text of the state, in the encoding of the reference.
fn stored(value: &Value) -> Result<String> {
    let fields = attach::document(value)?;
    let text = encode(&Raw::Object(fields)).map_err(Failure::from)?;
    String::from_utf8(text).map_err(|_| broken("JSON is UTF-8"))
}

/// Tells whether the refs that were seen belong to the repository and the
/// filters that a source action has now.
fn source_key(declaration: &Value, action: &str) -> String {
    json::list(&declaration["stages"][0], "actions")
        .iter()
        .find(|declared| declared["name"] == action)
        .and_then(|declared| {
            let source = json!({
                "configuration": declared["configuration"],
                "triggers": declaration["triggers"],
            });
            digest(&Raw::Object(attach::document(&source).ok()?)).ok()
        })
        .unwrap_or_default()
}
