//! AWS catalog: network.
pub use tenka_sim_aws_catalog::sector::NETWORK as SECTOR;
mod iot;
mod location;

/// What the operator can supply to these services.
pub const CONTROLS: &[tenka_sim_aws_catalog::control::Control] = &[iot::detect::CONTROL];

pub fn hooks(model: &str) -> &'static [tenka_sim_aws_catalog::attach::Attachment] {
    match model {
        "iot" => &iot::HOOKS,
        "iot-jobs-data" => iot::jobs::DEVICE,
        "location" => location::HOOKS,
        _ => &[],
    }
}
