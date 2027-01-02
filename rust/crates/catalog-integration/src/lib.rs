//! AWS catalog: integration.
pub use tenka_sim_aws_catalog::sector::INTEGRATION as SECTOR;

pub mod codeconnections;
pub mod ecr;
mod pinpoint;
mod social_tags;

pub fn hooks(model: &str) -> &'static [tenka_sim_aws_catalog::attach::Attachment] {
    match model {
        "ecr" => ecr::HOOKS,
        "pinpoint" => pinpoint::HOOKS,
        "socialmessaging" => social_tags::HOOKS,
        _ => &[],
    }
}
