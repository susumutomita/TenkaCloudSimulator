//! App Engine location IDs differ from Cloud region labels.
pub struct Location {
    pub id: &'static str,
    pub region: &'static str,
    pub region_id: &'static str,
    pub display: &'static str,
}

// Sorted by location ID for the cursor used by apps.locations.list.
pub const LOCATIONS: &[Location] = &[
    Location {
        id: "asia-northeast1",
        region: "asia-northeast1",
        region_id: "an",
        display: "Tokyo",
    },
    Location {
        id: "europe-west",
        region: "europe-west1",
        region_id: "ew",
        display: "Belgium",
    },
    Location {
        id: "us-central",
        region: "us-central1",
        region_id: "uc",
        display: "Iowa",
    },
    Location {
        id: "us-east1",
        region: "us-east1",
        region_id: "ue",
        display: "South Carolina",
    },
];
