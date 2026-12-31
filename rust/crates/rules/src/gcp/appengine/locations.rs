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

pub fn page_size(raw: &str) -> Result<usize, &'static str> {
    if raw.is_empty() {
        return Ok(50);
    }
    match raw.parse::<i64>() {
        Ok(0) => Ok(50),
        Ok(n) if n > 0 => Ok(n.min(1000) as usize),
        _ => Err("pageSize must be a non-negative integer."),
    }
}
