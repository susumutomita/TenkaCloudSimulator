//! Advertise only executable catalog operations. The authenticated
//! console still serves the full SDK reference at the descriptor path.
use crate::{Service, members::text};

mod capabilities;
pub use capabilities::capabilities;
#[cfg(all(test, feature = "all-services"))]
mod tests;

pub const DESCRIPTORS_PATH: &str = "/_simulator/v1/catalog/aws";

pub(super) fn advertised(service: &Service) -> (Vec<&str>, Vec<&str>) {
    service
        .definition()
        .ops
        .iter()
        .map(|op| text(op, "Name"))
        .partition(|name| crate::table::supported(service, name))
}
