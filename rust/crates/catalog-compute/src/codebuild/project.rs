//! The limit of a project that StartBuild counts against. The model gives the
//! member no range, and UpdateProject documents -1 as "remove this limit".
use super::{invalid, settings::number};
use tenka_sim_aws_catalog::{attach::Checked, dispatch::Fields};
use tenka_sim_rules::aws::codebuild::project_limit;

const LIMIT: &str = "concurrentBuildLimit";

fn check(input: &Fields, update: bool) -> Checked {
    let Some(limit) = input.get(LIMIT) else {
        return Ok(());
    };
    match project_limit(number(Some(limit)).unwrap_or(0.), update) {
        Some(refusal) => Err(invalid(refusal)),
        None => Ok(()),
    }
}
pub fn created(input: &mut Fields) -> Checked {
    check(input, false)
}
pub fn updated(input: &mut Fields) -> Checked {
    check(input, true)
}

/// Remove the limit that an update set to -1.
pub fn merged(document: &mut Fields, supplied: &Fields) -> Checked {
    if number(supplied.get(LIMIT)) == Some(-1.) {
        document.remove(LIMIT);
    }
    Ok(())
}
