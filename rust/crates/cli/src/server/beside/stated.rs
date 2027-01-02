//! What the operator states about the use beside the AWS Emulator.
use crate::server::companion::{Choice, Containers, tell};
use anyhow::{Error, Result, ensure};
use std::{path::Path, sync::Arc};
use tenka_simulator::{
    builds,
    hybrid::{
        browser::{
            self,
            entra::{Directory, HOSTS},
        },
        functions::{self, engine},
        routes::{Assignments, Plan},
    },
};
use tenkacloud_simulator::{Options, startup::SIGNING_NAMES};

/// The owners of the AWS services, if the operator gave any to the emulator.
pub fn plan(opts: &Options) -> Result<Option<Plan>> {
    let plan = owners(opts)?;
    if plan.is_none() {
        // Nobody prepares functions then.
        let authority = opts.get("aws-lambda-host-ca").unwrap_or_default();
        functions::hosts::admissible(opts.values("aws-lambda-host"), !authority.is_empty(), false)
            .map_err(Error::msg)?;
        engine::admissible(&runners(opts, &Choice::of(opts), false), false)?;
    }
    Ok(plan)
}

fn owners(opts: &Options) -> Result<Option<Plan>> {
    let routes = opts.values("aws-route");
    let directory = opts.get("aws-emulator-dir").unwrap_or_default();
    if routes.is_empty() && directory.is_empty() {
        return Ok(None);
    }
    let sdk = opts.get("aws-sdk-dir").is_some_and(|dir| !dir.is_empty());
    let browser = sdk && opts.get("state") == Some(":memory:");
    let plan = Plan::of(routes, browser, SIGNING_NAMES).map_err(Error::msg)?;
    let leaves = Assignments::of(&plan.routes, SIGNING_NAMES).map_err(Error::msg)?;
    Ok(leaves.leaves().then_some(plan))
}

/// The operator's choice to run functions with a container image. `entra` tells that
/// there is a local Entra, to which such a container has no way.
pub fn runners(opts: &Options, choice: &Choice, entra: bool) -> engine::Options {
    let Containers {
        engine,
        settings,
        network,
        later,
        ..
    } = choice.functions.clone();
    // A start whose output is closed still gets its image.
    let progress = |line: &str| drop(tell(line));
    engine::Options {
        engine,
        settings,
        agent: opts
            .get("aws-lambda-agent-image")
            .unwrap_or_default()
            .into(),
        build: (!choice.support.is_empty()).then(|| Arc::new(progress) as _),
        later,
        network,
        nowhere: HOSTS
            .iter()
            .filter(|_| entra)
            .map(|host| (*host).into())
            .collect(),
    }
}

/// The local Entra that the operator names. A completed start finds the ones in the
/// private directory that also holds the SDK profile. Others can write to a directory
/// that is not private.
pub fn entra(opts: &Options, plan: &Plan) -> Option<Directory> {
    let text = |name: &str| opts.get(name).filter(|text| !text.is_empty());
    if let Some(named) = text("entra-directory") {
        return Some(Directory::named(Path::new(named)));
    }
    let parent = Path::new(text("aws-sdk-dir").filter(|_| plan.completed)?).parent()?;
    let private = parent.is_absolute() && browser::files::is_private(parent);
    private.then(|| Directory::neighbours(parent))
}

/// The actions of builds need an owner who serves them.
pub fn build_actions(opts: &Options, routes: &Assignments) -> Result<()> {
    for action in opts.values("codebuild-allow-action") {
        let service = action.split_once(':').unwrap_or_default().0;
        let external = builds::external_action(action);
        ensure!(
            routes.enabled(service) && routes.delegated(service) == external,
            "no compatible route for {action}"
        );
    }
    Ok(())
}
