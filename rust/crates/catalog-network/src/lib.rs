//! AWS catalog: network.
pub use tenka_sim_aws_catalog::sector::NETWORK as SECTOR;
mod iot;
mod iotfleetwise;
mod iottwinmaker;
mod location;

/// What the operator can supply to these services.
pub const CONTROLS: &[tenka_sim_aws_catalog::control::Control] = &[
    iot::detect::CONTROL,
    iot::rules::queue::ACTIONS,
    iotfleetwise::CONTROL,
];

/// The engine of AWS IoT rules, which the simulator drives.
pub mod rules {
    pub use crate::iot::rules::run::{Broken, EVENTS, Outcome, Process, Ran, count_start, oldest};
}

pub fn hooks(model: &str) -> &'static [tenka_sim_aws_catalog::attach::Attachment] {
    match model {
        "iot" => &iot::HOOKS,
        "iot-jobs-data" => iot::jobs::DEVICE,
        "iotfleetwise" => iotfleetwise::HOOKS,
        "iottwinmaker" => iottwinmaker::HOOKS,
        "location" => location::HOOKS,
        _ => &[],
    }
}
