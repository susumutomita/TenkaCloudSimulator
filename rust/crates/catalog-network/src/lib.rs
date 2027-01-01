//! AWS catalog: network.
pub use tenka_sim_aws_catalog::sector::NETWORK as SECTOR;
mod iot;
mod iotfleetwise;
mod location;

/// What the operator can supply to these services.
pub const CONTROLS: &[tenka_sim_aws_catalog::control::Control] = &[iotfleetwise::CONTROL];

pub fn hooks(model: &str) -> &'static [tenka_sim_aws_catalog::attach::Attachment] {
    match model {
        "iot" => &iot::HOOKS,
        "iotfleetwise" => iotfleetwise::HOOKS,
        "location" => location::HOOKS,
        _ => &[],
    }
}
