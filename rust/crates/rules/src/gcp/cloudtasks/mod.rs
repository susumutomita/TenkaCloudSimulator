//! Local limits from internal/gcp/cloudtasks/http.go.
pub const MAX_NAMES: i64 = 1000;
pub const NAME_WINDOW_MS: i64 = 3_600_000;
pub const MAX_QUEUES: i64 = 50;

#[derive(Debug, Clone, Copy)]
pub enum Limit {
    Queue,
    Project,
}

impl Limit {
    pub fn bounds(self) -> (i64, i64) {
        match self {
            Self::Queue => (1000, 8 << 20),
            Self::Project => (5000, 32 << 20),
        }
    }

    pub fn fits(self, count: i64, bytes: i64, extra: i64) -> bool {
        let (max_count, max_bytes) = self.bounds();
        count < max_count && bytes <= max_bytes - extra
    }
}
