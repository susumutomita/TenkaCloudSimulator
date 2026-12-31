#[derive(Clone, Debug)]
pub struct CommandClock {
    pub domain: String,
    pub valid_from_ms: i64,
    pub valid_until_ms: i64,
}
