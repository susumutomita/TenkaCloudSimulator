//! AWS catalog: integration.
pub use tenka_sim_aws_catalog::sector::INTEGRATION as SECTOR;

pub mod codeconnections;
mod ecr;
mod pinpoint;

pub fn hooks(model: &str) -> &'static [tenka_sim_aws_catalog::attach::Attachment] {
    match model {
        "ecr" => ecr::HOOKS,
        "pinpoint" => pinpoint::HOOKS,
        _ => &[],
    }
}
