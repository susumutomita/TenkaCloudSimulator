//! Cloud Scheduler uses the standalone regional inventory, excluding global.
pub const REGIONS: [&str; 5] = [
    "us-central1",
    "us-east1",
    "us-west1",
    "europe-west1",
    "asia-northeast1",
];
const LIMIT: usize = 500;

pub fn page_size(text: &str) -> Result<usize, &'static str> {
    if text.is_empty() {
        return Ok(LIMIT);
    }
    match text.parse::<i32>() {
        Ok(0) => Ok(LIMIT),
        Ok(n) if n > 0 => Ok((n as usize).min(LIMIT)),
        _ => Err("pageSize must be a whole number that is not negative."),
    }
}
