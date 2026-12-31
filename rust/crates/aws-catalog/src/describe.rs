//! Advertise only complete, executable catalog declarations. The authenticated
//! console still serves the full SDK reference at the descriptor path.
use crate::{Service, members::text};

mod capabilities;
pub use capabilities::capabilities;
#[cfg(all(test, feature = "all-services"))]
mod tests;

pub const DESCRIPTORS_PATH: &str = "/_simulator/v1/catalog/aws";

pub(super) fn advertised(service: &Service) -> bool {
    let ops = &service.definition().ops;
    !ops.is_empty()
        && ops
            .iter()
            .all(|op| crate::table::supported(service, text(op, "Name")))
}
