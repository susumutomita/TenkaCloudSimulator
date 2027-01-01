//! AWS catalog: security.
pub use tenka_sim_aws_catalog::sector::SECURITY as SECTOR;

pub mod cloudhsm;
mod standards;

use tenka_sim_aws_catalog::attach::Attachment;

/// The functions of a service of this crate, for the sites of its declaration.
pub fn hooks(model: &str) -> &'static [Attachment] {
    match model {
        "cloudhsmv2" => cloudhsm::HOOKS,
        "securityhub" => standards::HOOKS,
        _ => &[],
    }
}
