//! CodeGuru Profiler group metadata. The agent and profile APIs remain unavailable.
use crate::{
    authorize::internal,
    dispatch::{Context, Fields},
    members::text,
    project::{Hooks, View},
    raw::Raw,
    store::Row,
    value::Failure,
};
use rusqlite::{Connection, OptionalExtension};
use serde_json::Value;

const MODEL: &str = "codeguruprofiler";

impl crate::Service {
    /// Register stored status projection only for the Profiler service.
    pub fn with_profiling_group_status(mut self) -> Self {
        self.profiling_group_status = self.definition().model == MODEL;
        self
    }
}

pub(super) fn list(service: &crate::Service, spec: &Value) -> bool {
    service.profiling_group_status
        && service.definition().model == MODEL
        && spec["Kind"] == "list"
        && spec["Resource"] == "profilingGroup"
        && spec["Name"] == "ListProfilingGroups"
        && spec["ListValue"] == "name"
        && spec["Check"] == "codeguruprofiler.ListProfilingGroups.check"
        && spec.as_object().is_some_and(|m| m.len() == 5)
}

pub(super) fn group(service: &crate::Service, spec: &Value) -> bool {
    service.profiling_group_status
        && service.definition().model == MODEL
        && spec["Resource"] == "profilingGroup"
        && match (text(spec, "Kind"), text(spec, "Name")) {
            ("create", "CreateProfilingGroup") => true,
            ("read", "DescribeProfilingGroup")
            | ("update", "UpdateProfilingGroup")
            | ("delete", "DeleteProfilingGroup") => spec["Lookup"] == "profilingGroupName",
            ("list", _) => list(service, spec),
            _ => false,
        }
}

pub(super) struct Status<'a>(pub &'a Connection);
impl Hooks for Status<'_> {
    fn decorate(
        &mut self,
        view: View,
        call: &Context<'_>,
        _: &Value,
        row: &Row,
        _: &str,
        doc: &mut Fields,
    ) -> Result<(), Failure> {
        if view != View::ProfilingGroup
            || row.service != MODEL
            || row.kind != "profilingGroup"
            || !group(call.service, call.spec)
        {
            return Err(internal());
        }
        // This field is derived only from stored status, never from group input.
        doc.remove("profilingStatus");
        if !matches!(text(call.spec, "Kind"), "read" | "list" | "update") {
            return Ok(());
        }
        let times: Option<(Option<String>, Option<String>)> = self
            .0
            .query_row(
                "SELECT orchestrated, reported FROM aws_codeguru_agent_status WHERE group_arn=?1",
                [&row.arn],
                |r| Ok((r.get(0)?, r.get(1)?)),
            )
            .optional()
            .map_err(|_| internal())?;
        if let Some((orchestrated, reported)) = times {
            let mut status = Fields::new();
            for (key, value) in [
                ("latestAgentOrchestratedAt", orchestrated),
                ("latestAgentProfileReportedAt", reported),
            ] {
                if let Some(stamp) = value {
                    status.insert(key.into(), Raw::String(stamp));
                }
            }
            doc.insert("profilingStatus".into(), Raw::Object(status));
        }
        Ok(())
    }
}

#[cfg(all(
    test,
    any(feature = "all-services", feature = "service-codeguruprofiler")
))]
#[test]
fn only_groups_and_tags_are_enabled() {
    let base = crate::load(MODEL).unwrap();
    assert_eq!(
        crate::describe::advertised(&base).0,
        ["TagResource", "UntagResource", "ListTagsForResource"]
    );
    let service = base.with_profiling_group_status();
    let (enabled, _) = crate::describe::advertised(&service);
    assert_eq!(
        enabled,
        [
            "CreateProfilingGroup",
            "DescribeProfilingGroup",
            "ListProfilingGroups",
            "UpdateProfilingGroup",
            "DeleteProfilingGroup",
            "TagResource",
            "UntagResource",
            "ListTagsForResource"
        ]
    );
}
