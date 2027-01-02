//! Pure App Runner configuration and operation rules. Times are in milliseconds.
use alloc::{collections::BTreeSet, string::String};

pub const WINDOW_MS: i64 = 3000;

pub fn valid_tags<'a>(keys: impl IntoIterator<Item = &'a str>) -> bool {
    let mut seen = BTreeSet::new();
    keys.into_iter()
        .all(|key| !key.is_empty() && !key.starts_with("aws:") && seen.insert(key))
}

pub fn valid_scaling(min: Option<i64>, max: Option<i64>) -> bool {
    min.unwrap_or(1) <= max.unwrap_or(25)
}

pub fn supported_size(cpu: &str, memory: &str) -> bool {
    match cpu {
        "256" | "0.25 vCPU" => matches!(memory, "512" | "0.5 GB" | "1024" | "1 GB"),
        "512" | "0.5 vCPU" => matches!(memory, "1024" | "1 GB"),
        "1024" | "1 vCPU" => matches!(memory, "2048" | "2 GB" | "3072" | "3 GB" | "4096" | "4 GB"),
        "2048" | "2 vCPU" => matches!(memory, "4096" | "4 GB" | "6144" | "6 GB"),
        "4096" | "4 vCPU" => matches!(
            memory,
            "8192" | "8 GB" | "10240" | "10 GB" | "12288" | "12 GB"
        ),
        _ => false,
    }
}
#[derive(Debug)]
pub struct TimeOverflow;

pub struct Operation {
    pub kind: String,
    pub started: i64,
    pub deployment: bool,
    pub ended: Option<i64>,
    pub failed: bool,
}
impl Operation {
    pub fn end(&self, now: i64) -> Result<Option<i64>, TimeOverflow> {
        if self.deployment {
            return Ok(self.ended);
        }
        let until = self.started.checked_add(WINDOW_MS).ok_or(TimeOverflow)?;
        Ok((now >= until).then_some(until))
    }
    pub fn state(&self, live: bool, now: i64) -> Result<(&'static str, i64), TimeOverflow> {
        let Some(at) = self.end(now)? else {
            return Ok(("OPERATION_IN_PROGRESS", self.started));
        };
        let status = match self.kind.as_str() {
            "PAUSE_SERVICE" => "PAUSED",
            "RESUME_SERVICE" if self.failed => "PAUSED",
            "DELETE_SERVICE" => "DELETED",
            "RESUME_SERVICE" if self.ended.is_some() => "RUNNING",
            "RESUME_SERVICE" => "CREATE_FAILED",
            _ if live => "RUNNING",
            _ => "CREATE_FAILED",
        };
        Ok((status, at))
    }
}

pub fn transition_allowed(action: &str, status: &str) -> bool {
    match action {
        "DeleteService" => matches!(status, "RUNNING" | "PAUSED" | "CREATE_FAILED"),
        "ResumeService" => status == "PAUSED",
        _ => status == "RUNNING",
    }
}
