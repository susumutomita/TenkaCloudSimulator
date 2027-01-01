//! The projects that the emulator keeps.
use super::{Delegated, JSON, documents::unique};
use crate::emulator::Call;
use http::Method;
use serde_json::json;
use std::time::Duration;
use tenka_sim_aws_catalog::{
    authorize::internal,
    dispatch::Fields,
    raw::{Raw, json_object},
    value::Failure,
};
use tenka_sim_catalog_compute::codebuild::ports::{Caller, Projects};

const WAIT: Duration = Duration::from_secs(3);

/// The one project of an answer of BatchGetProjects, or none if the answer says that
/// it does not exist. Any other answer has no meaning.
fn project(data: &[u8], name: &str) -> Option<Option<Fields>> {
    unique(std::str::from_utf8(data).ok()?)?;
    let mut answer = json_object(data).ok()?;
    let mut list = |name: &str| match answer.remove(name) {
        None | Some(Raw::Null) => Some(Vec::new()),
        Some(Raw::Array(items)) => Some(items),
        _ => None,
    };
    let (mut found, missing) = (list("projects")?, list("projectsNotFound")?);
    match (found.pop(), missing.as_slice()) {
        (None, [Raw::String(one)]) if one == name => Some(None),
        (Some(Raw::Object(project)), []) if found.is_empty() => Some(Some(project)),
        _ => None,
    }
}

impl Projects for Delegated {
    fn project(&self, caller: Caller<'_>, name: &str) -> Result<Option<Fields>, Failure> {
        if !(self.natives.operator)(caller.extensions, caller.region) {
            return Err(internal());
        }
        let call = Call::new(caller.region, "codebuild", Method::POST, "/")
            .header("content-type", JSON)
            .header("x-amz-target", "CodeBuild_20161006.BatchGetProjects")
            .body(json!({"names": [name]}).to_string());
        let data = self.lookup(&self.ctx(WAIT), call).ok_or_else(internal)?;
        project(&data, name).ok_or_else(internal)
    }
}

#[test]
fn an_answer_names_exactly_the_wanted_project() {
    let found = project(
        br#"{"projects":[{"name":"app"}],"projectsNotFound":[]}"#,
        "app",
    );
    assert!(matches!(found, Some(Some(fields)) if fields.contains_key("name")));
    let gone = project(br#"{"projects":[],"projectsNotFound":["app"]}"#, "app");
    assert!(matches!(gone, Some(None)));
    for other in [
        &br#"{"projects":[],"projectsNotFound":["api"]}"#[..],
        br#"{"projects":[{"name":"app"},{"name":"app"}]}"#,
        br#"{"projects":[{"name":"app"}],"projectsNotFound":["app"]}"#,
        br#"{"projects":[{"name":"app","name":"api"}]}"#,
        b"{}",
    ] {
        assert!(project(other, "app").is_none());
    }
}
