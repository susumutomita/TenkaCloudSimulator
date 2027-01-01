//! AWS catalog: network.
pub use tenka_sim_aws_catalog::sector::NETWORK as SECTOR;
mod devicefarm;
mod location;

pub fn hooks(model: &str) -> &'static [tenka_sim_aws_catalog::attach::Attachment] {
    match model {
        "devicefarm" => devicefarm::HOOKS,
        "location" => location::HOOKS,
        _ => &[],
    }
}
