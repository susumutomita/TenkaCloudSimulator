//! The options of the operator for builds in local containers.
use super::companion::{self, Chosen};
use anyhow::{Error, Result, ensure};
use std::{net::SocketAddr, path::Path, sync::Arc};
use tenka_simulator::containers::{self, Prepare, Routes, Setup};
use tenkacloud_simulator::Options;

fn text(opts: &Options, name: &str) -> String {
    opts.get(name).unwrap_or_default().to_owned()
}

/// Check the engine and its images before the simulator opens its listener.
/// `routes` reach the IAM, the STS and the sessions of roles that give a build its service
/// role.
pub async fn setup(
    opts: &Options,
    chosen: &Chosen,
    routes: Option<Arc<dyn Routes>>,
) -> Result<Option<Arc<Setup>>> {
    let builds = &chosen.choice.builds;
    let when = if builds.later {
        Prepare::Later
    } else {
        Prepare::Now
    };
    // A start whose output is closed still gets its images.
    let progress = |line: &str| drop(companion::tell(line));
    let options = containers::Options {
        engine: builds.engine.clone(),
        settings: builds.settings.clone(),
        images: opts.values("build-image").to_vec(),
        network: builds.network.clone(),
        hosts: opts.values("build-host").to_vec(),
        privileged: builds.privileged,
        prepare: chosen
            .support
            .as_ref()
            .map(|_| (when, Arc::new(progress) as _)),
    };
    let setup = containers::setup(options, routes)
        .await
        .map_err(Error::msg)?;
    ensure!(
        setup.is_none()
            || opts.get("codebuild-worker-fd").is_none_or(|fd| fd == "0")
                && !text(opts, "aws-sdk-dir").is_empty(),
        "--build-engine requires --aws-sdk-dir and replaces --codebuild-worker-fd"
    );
    Ok(setup)
}

/// Give the containers the endpoint and the CA of the SDK profile.
pub fn attach(opts: &Options, setup: Option<&Setup>, address: SocketAddr) -> Result<()> {
    let Some(setup) = setup else {
        return Ok(());
    };
    let ca = authority(opts)?;
    setup.attach(&address.to_string(), &ca).map_err(Error::msg)
}

#[expect(clippy::disallowed_methods, reason = "CA file of the SDK profile")]
pub fn authority(opts: &Options) -> Result<String> {
    let profile = text(opts, "aws-sdk-dir");
    std::fs::read_to_string(Path::new(&profile).join("ca.pem"))
        .map_err(|_| Error::msg("containers cannot use the CA of the SDK profile"))
}
