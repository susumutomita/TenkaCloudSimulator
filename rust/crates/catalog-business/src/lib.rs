//! AWS catalog: business.
pub use tenka_sim_aws_catalog::sector::BUSINESS as SECTOR;

mod chime_identity;
mod qbusiness;
mod quicksight;
mod supplychain;
mod wickr;
mod workmail;

pub use qbusiness::MAPPING as CHAT_MODEL;
use tenka_sim_aws_catalog::attach::Attachment;

/// The functions of a service of this crate, for the sites of its declaration.
pub fn hooks(model: &str) -> &'static [Attachment] {
    match model {
        "chime-sdk-identity" => chime_identity::HOOKS,
        "qbusiness" => qbusiness::HOOKS,
        "quicksight" => quicksight::HOOKS,
        "supplychain" => supplychain::HOOKS,
        "wickr" => wickr::HOOKS,
        "workmail" => workmail::HOOKS,
        _ => &[],
    }
}
