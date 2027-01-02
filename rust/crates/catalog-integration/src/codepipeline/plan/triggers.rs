//! What starts a pipeline on its own.
use super::{
    super::{
        json::{list, set, text},
        source_key,
    },
    Action, CLONE_FORMAT, CONNECTION_SOURCE, Plan,
};
use serde_json::Value;
use std::collections::BTreeSet;
use tenka_sim_rules::aws::codepipeline::refs::{Filter, Pattern, Watched};

/// What a source with a connection declares and no local source honours.
pub(super) fn source(action: &Action) -> Result<(), String> {
    for option in ["ConnectionArn", "FullRepositoryId", "BranchName"] {
        if action.option(option).is_empty() {
            return Err(format!("{option} is required"));
        }
    }
    let format = action.option("OutputArtifactFormat");
    if !matches!(format, "" | "CODE_ZIP" | CLONE_FORMAT) {
        return Err(format!(
            "OutputArtifactFormat is CODE_ZIP or {CLONE_FORMAT}"
        ));
    }
    if !matches!(action.option("DetectChanges"), "" | "true" | "false") {
        return Err("DetectChanges is true or false".into());
    }
    Ok(())
}

/// Git triggers replace the change detection of their source action.
pub(super) fn read(plan: &mut Plan, declaration: &Value) -> Result<(), String> {
    let declared: Vec<_> = plan.stages[0]
        .actions
        .iter()
        .filter(|action| action.kind() == CONNECTION_SOURCE)
        .cloned()
        .collect();
    for action in &declared {
        let key = source_key(declaration, &action.name);
        plan.sources.insert(action.name.clone(), key);
        if action.option("DetectChanges") != "false" {
            plan.watched.insert(action.name.clone(), branch(action));
        }
    }
    let triggers = list(declaration, "triggers");
    if !triggers.is_empty() && declaration["pipelineType"] != "V2" {
        return Err("triggers need the pipeline type V2.".into());
    }
    let mut seen = BTreeSet::new();
    for trigger in triggers {
        let git = &trigger["gitConfiguration"];
        let name = text(git, "sourceActionName");
        let action = declared
            .iter()
            .find(|action| action.name == name)
            .filter(|_| trigger["providerType"] == "CodeStarSourceConnection" && seen.insert(name))
            .ok_or("each trigger must name another source action with a connection.")?;
        if set(git, "pullRequest") {
            return Err("triggers for pull requests are not simulated.".into());
        }
        let pushes = list(git, "push");
        let mut watched = if pushes.is_empty() {
            branch(action)
        } else {
            Watched::default()
        };
        for push in pushes {
            if set(push, "filePaths") {
                return Err("triggers with filePaths are not simulated.".into());
            }
            match (set(push, "branches"), set(push, "tags")) {
                (true, false) => watched.branches.push(filter(&push["branches"])?),
                (false, true) => watched.tags.push(filter(&push["tags"])?),
                _ => return Err("each push filter needs either branches or tags.".into()),
            }
        }
        plan.watched.insert(name.into(), watched);
    }
    Ok(())
}

fn branch(action: &Action) -> Watched {
    Watched {
        branch: action.option("BranchName").into(),
        ..Watched::default()
    }
}

fn filter(sides: &Value) -> Result<Filter, String> {
    let patterns = |side| {
        list(sides, side)
            .iter()
            .map(|text| Pattern::parse(text.as_str().unwrap_or_default()))
            .collect::<Option<Vec<_>>>()
            .ok_or("a trigger has a pattern that is not simulated; use *, **, ? and {a,b}.")
    };
    Ok(Filter {
        includes: patterns("includes")?,
        excludes: patterns("excludes")?,
    })
}
