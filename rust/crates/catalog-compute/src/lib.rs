//! AWS catalog: compute.
pub use tenka_sim_aws_catalog::sector::COMPUTE as SECTOR;

pub mod apprunner;
pub mod autoscaling;
pub mod batch;
pub mod codebuild;
mod evs;
mod imagebuilder;
mod lightsail;
mod outposts;

use tenka_sim_aws_catalog::attach::Attachment;

/// The functions of a service of this crate, for the sites of its declaration.
pub fn hooks(model: &str) -> &'static [Attachment] {
    match model {
        "apprunner" => apprunner::HOOKS,
        "autoscaling" => autoscaling::HOOKS,
        "batch" => batch::HOOKS,
        "codebuild" => codebuild::HOOKS,
        "evs" => evs::HOOKS,
        "imagebuilder" => imagebuilder::HOOKS,
        "lightsail" => lightsail::HOOKS,
        "outposts" => outposts::HOOKS,
        _ => &[],
    }
}
