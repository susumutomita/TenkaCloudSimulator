//! What is refused before the state is read.
use super::json::{list, object, set, text};
use regex::Regex;
use serde_json::Value;
use std::{collections::BTreeSet, sync::LazyLock};
use tenka_sim_aws_catalog::{
    attach::{self, Checked, fault, internal},
    dispatch::Fields,
    raw::Fault,
};
use tenka_sim_rules::aws::codepipeline::{config_value, object_key, printable};

// Documented quotas, "Quotas in AWS CodePipeline".
const MAX_STAGES: usize = 50;
const MAX_STAGE_ACTIONS: usize = 50;

fn plain(fields: &Fields) -> Result<Value, tenka_sim_aws_catalog::value::Failure> {
    attach::plain(fields).map_err(|_| internal())
}

fn refuse(code: &str, message: &str) -> Checked {
    Err(fault("validation", code, message))
}

fn require(valid: bool, message: &str) -> Checked {
    if valid {
        return Ok(());
    }
    Err(Fault::invalid(message).into())
}

pub fn create(fields: &mut Fields) -> Checked {
    let input = plain(fields)?;
    structure(&input["pipeline"])?;
    tags(&input)
}

pub fn update(fields: &mut Fields) -> Checked {
    structure(&plain(fields)?["pipeline"])
}

/// The documented structure of a pipeline, without the action owners that
/// need external job workers or OAuth.
fn structure(pipeline: &Value) -> Checked {
    let sent = |member| pipeline.get(member).is_some();
    if sent("artifactStore") == sent("artifactStores") {
        return refuse(
            "InvalidStructureException",
            "Specify exactly one of artifactStore or artifactStores.",
        );
    }
    let stages = list(pipeline, "stages");
    if !(2..=MAX_STAGES).contains(&stages.len()) {
        return refuse(
            "InvalidStructureException",
            "A pipeline must contain at least two and at most 50 stages.",
        );
    }
    let mut names = BTreeSet::new();
    for (place, stage) in stages.iter().enumerate() {
        let actions = list(stage, "actions");
        if !names.insert(text(stage, "name")) || !(1..=MAX_STAGE_ACTIONS).contains(&actions.len()) {
            return refuse(
                "InvalidStageDeclarationException",
                "Stage names must be unique and each stage needs 1 to 50 actions.",
            );
        }
        let mut names = BTreeSet::new();
        for one in actions {
            let kind = &one["actionTypeId"];
            if kind["owner"] != "AWS" {
                return refuse(
                    "InvalidActionDeclarationException",
                    "Only AWS-owned actions are supported; third-party and custom actions need external OAuth or job workers.",
                );
            }
            if (kind["category"] == "Source") != (place == 0) {
                return refuse(
                    "InvalidStructureException",
                    "Only the first stage contains source actions, and it contains only source actions.",
                );
            }
            if !names.insert(text(one, "name")) {
                return refuse(
                    "InvalidActionDeclarationException",
                    "Action names must be unique within a stage.",
                );
            }
            configuration(kind["provider"] == "S3", &one["configuration"])?;
        }
    }
    Ok(())
}

fn configuration(s3: bool, configuration: &Value) -> Checked {
    for (key, value) in object(configuration) {
        let value = value.as_str().unwrap_or_default();
        if !printable(key) || !config_value(value) {
            return refuse(
                "InvalidActionDeclarationException",
                "Action configuration keys must not contain characters below U+0020, U+FFFE or U+FFFF, and values none of them but tab, line feed and carriage return.",
            );
        }
        if s3 && matches!(key.as_str(), "S3ObjectKey" | "ObjectKey") && !object_key(value) {
            return refuse(
                "InvalidActionDeclarationException",
                "An S3 object key is printable UTF-8 of at most 1024 bytes.",
            );
        }
    }
    Ok(())
}

fn of_aws(key: &str) -> bool {
    key.get(..4)
        .is_some_and(|start| start.eq_ignore_ascii_case("aws:"))
}

/// Unicode letters, numbers, spaces and + - = . _ : / @, without the prefix
/// of AWS and without a space at the end.
fn tag_text(text: &str) -> bool {
    static LETTERS: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^[\p{L}\p{N} +\-=._:/@]*$").expect("constant pattern"));
    !of_aws(text) && !text.ends_with(' ') && LETTERS.is_match(text)
}

pub fn tag(fields: &mut Fields) -> Checked {
    tags(&plain(fields)?)
}

fn tags(input: &Value) -> Checked {
    let mut seen = BTreeSet::new();
    for one in list(input, "tags") {
        if !seen.insert(text(one, "key")) {
            return refuse(
                "InvalidTagsException",
                "Tag keys must be unique within a request.",
            );
        }
        if !tag_text(text(one, "key")) || !tag_text(text(one, "value")) {
            return refuse(
                "InvalidTagsException",
                "Tag keys and values hold letters, numbers, spaces and + - = . _ : / @, do not begin with aws: and do not end with a space.",
            );
        }
    }
    Ok(())
}

/// The tags that only AWS itself sets stay.
pub fn untag(fields: &mut Fields) -> Checked {
    let input = plain(fields)?;
    if list(&input, "tagKeys")
        .iter()
        .any(|key| of_aws(key.as_str().unwrap_or_default()))
    {
        return refuse(
            "InvalidTagsException",
            "Tag keys that begin with aws: cannot be removed.",
        );
    }
    Ok(())
}

/// The members that would change what runs and that no execution applies.
pub fn start(fields: &mut Fields) -> Checked {
    let input = plain(fields)?;
    require(
        !set(&input, "variables") && !set(&input, "sourceRevisions"),
        "The simulator starts the declared source only; variables and sourceRevisions are not simulated.",
    )
}

pub fn stop(fields: &mut Fields) -> Checked {
    require(
        printable(text(&plain(fields)?, "reason")),
        "reason must not contain control characters.",
    )
}

pub fn approve(fields: &mut Fields) -> Checked {
    require(
        printable(text(&plain(fields)?["result"], "summary")),
        "result.summary must not contain control characters.",
    )
}

pub fn actions(fields: &mut Fields) -> Checked {
    require(
        plain(fields)?["filter"]
            .get("latestInPipelineExecution")
            .is_none(),
        "The latestInPipelineExecution filter is not simulated; filter by pipelineExecutionId.",
    )
}

#[test]
fn tags_follow_the_documented_rule() {
    for good in ["", "team", "équipe 1", "+-=._:/@", "aw", "aws"] {
        assert!(tag_text(good), "{good}");
    }
    for bad in ["aws:x", "AWS:", "a ", " ", "a\n", "a*"] {
        assert!(!tag_text(bad), "{bad}");
    }
}
