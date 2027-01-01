//! The options of the operator for builds in local containers.
use anyhow::{Error, Result, ensure};
use std::{net::SocketAddr, path::Path, sync::Arc};
use tenka_simulator::containers::{self, Routes, Setup};
use tenkacloud_simulator::Options;

fn text(opts: &Options, name: &str) -> String {
    opts.get(name).unwrap_or_default().to_owned()
}

/// Check the engine and its images before the simulator opens its listener.
/// `routes` reach the IAM, the STS and the sessions of roles that give a build its service
/// role.
pub async fn setup(opts: &Options, routes: Option<Arc<dyn Routes>>) -> Result<Option<Arc<Setup>>> {
    let options = containers::Options {
        engine: text(opts, "build-engine"),
        images: opts.values("build-image").to_vec(),
        network: text(opts, "build-network"),
        hosts: opts.values("build-host").to_vec(),
        privileged: opts.get("build-privileged") == Some("true"),
        prepare: None,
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
#[expect(clippy::disallowed_methods, reason = "CA file of the SDK profile")]
pub fn attach(opts: &Options, setup: Option<&Setup>, address: SocketAddr) -> Result<()> {
    let Some(setup) = setup else {
        return Ok(());
    };
    let profile = text(opts, "aws-sdk-dir");
    let ca = std::fs::read_to_string(Path::new(&profile).join("ca.pem"))
        .map_err(|_| Error::msg("containers cannot use the CA of the SDK profile"))?;
    setup.attach(&address.to_string(), &ca).map_err(Error::msg)
}
