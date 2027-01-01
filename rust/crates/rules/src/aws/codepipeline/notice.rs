//! The event types of notification rules, in "Events for notification rules on
//! pipelines".
use alloc::{format, string::String};

const KINDS: [(&str, &[&str]); 4] = [
    (
        "action-execution",
        &["succeeded", "failed", "canceled", "started"],
    ),
    (
        "stage-execution",
        &["started", "succeeded", "resumed", "canceled", "failed"],
    ),
    (
        "pipeline-execution",
        &[
            "failed",
            "canceled",
            "started",
            "resumed",
            "succeeded",
            "superseded",
        ],
    ),
    ("manual-approval", &["failed", "needed", "succeeded"]),
];

/// Whether a rule can name this event type.
pub fn known(id: &str) -> bool {
    let Some(rest) = id.strip_prefix("codepipeline-pipeline-") else {
        return false;
    };
    KINDS.iter().any(|(kind, states)| {
        let state = rest
            .strip_prefix(kind)
            .and_then(|rest| rest.strip_prefix('-'));
        state.is_some_and(|state| states.contains(&state))
    })
}

/// The event type of a change, which can be unknown to AWS. The kind is that
/// of the changed thing, and an approval has states of its own.
pub fn event_type(kind: &str, state: &str, approval: bool) -> String {
    let (kind, state) = (kind.to_ascii_lowercase(), state.to_ascii_lowercase());
    match (approval, state.as_str()) {
        (false, state) => format!("codepipeline-pipeline-{kind}-execution-{state}"),
        (true, "started") => "codepipeline-pipeline-manual-approval-needed".into(),
        (true, state) => format!("codepipeline-pipeline-manual-approval-{state}"),
    }
}

#[cfg(test)]
mod tests {
    use super::{event_type, known};

    #[test]
    fn an_open_approval_is_needed_and_some_changes_have_no_type() {
        for (kind, state, approval, id, can) in [
            (
                "Action",
                "STARTED",
                true,
                "codepipeline-pipeline-manual-approval-needed",
                true,
            ),
            (
                "Action",
                "ABANDONED",
                true,
                "codepipeline-pipeline-manual-approval-abandoned",
                false,
            ),
            (
                "Stage",
                "FAILED",
                false,
                "codepipeline-pipeline-stage-execution-failed",
                true,
            ),
            (
                "Pipeline",
                "STOPPED",
                false,
                "codepipeline-pipeline-pipeline-execution-stopped",
                false,
            ),
        ] {
            assert_eq!(event_type(kind, state, approval), id);
            assert_eq!(known(id), can, "{id}");
        }
        assert!(!known("codecommit-repository-pull-request-created"));
        assert!(!known("codepipeline-pipeline-stage-execution"));
    }
}
