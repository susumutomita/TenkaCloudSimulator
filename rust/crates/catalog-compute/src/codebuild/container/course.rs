//! The stored course of a container build, in the column that holds the plan
//! of an interpreted one. Its status is empty while the build runs, and the
//! end of the row is then the timeout of the build, or of its wait in the
//! queue.
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;

/// The longest queuedTimeoutInMinutes, from the model.
pub const MAX_QUEUED_MINUTES: i64 = 480;
const MINUTE: i64 = 60_000;

pub const IN_PROGRESS: &str = "IN_PROGRESS";
pub const SUCCEEDED: &str = "SUCCEEDED";
pub const FAILED: &str = "FAILED";
pub const TIMED_OUT: &str = "TIMED_OUT";
pub const STOPPED: &str = "STOPPED";
pub const FAULT: &str = "FAULT";

fn zero(n: &i64) -> bool {
    *n == 0
}

/// Times are milliseconds since 1970.
#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct Phase {
    pub kind: String,
    pub status: String,
    pub start: i64,
    #[serde(default, skip_serializing_if = "zero")]
    pub end: i64,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub code: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub message: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct Exported {
    pub name: String,
    pub value: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct Course {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub status: String,
    pub phases: Vec<Phase>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub exported: Vec<Exported>,
    /// The location of the artifacts and the digests of an archive.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub artifacts: BTreeMap<String, String>,
}

/// A build as it reads at one instant.
#[derive(Clone, Debug, PartialEq)]
pub struct View {
    pub status: String,
    pub complete: bool,
    /// When the build ended. It has a meaning only for a complete one.
    pub end: i64,
    pub current: String,
    pub phases: Vec<Phase>,
}

impl Course {
    /// A build that was admitted now, and waits for its turn or does not.
    pub fn admitted(now: i64, waits: bool) -> Self {
        let phase = |kind: &str, waits: bool| Phase {
            kind: kind.into(),
            status: if waits { IN_PROGRESS } else { SUCCEEDED }.into(),
            start: now,
            end: if waits { 0 } else { now },
            ..Phase::default()
        };
        Self {
            phases: vec![phase("SUBMITTED", false), phase("QUEUED", waits)],
            ..Self::default()
        }
    }

    /// Read a stored plan. An interpreted build stores a list instead.
    pub fn read(plan: &str) -> serde_json::Result<Self> {
        serde_json::from_str(plan)
    }

    /// The text that encoding/json gives the same course.
    pub fn text(&self) -> String {
        let text = serde_json::to_string(self).unwrap_or_default();
        let mut out = String::with_capacity(text.len());
        for c in text.chars() {
            match c {
                '<' => out.push_str(r"\u003c"),
                '>' => out.push_str(r"\u003e"),
                '&' => out.push_str(r"\u0026"),
                '\u{2028}' => out.push_str(r"\u2028"),
                '\u{2029}' => out.push_str(r"\u2029"),
                c => out.push(c),
            }
        }
        out
    }

    /// The latest possible end of a build. Its timeout begins when it leaves
    /// the queue.
    pub fn latest(&self, mut start: i64, timeout_minutes: i64) -> i64 {
        for phase in self.phases.iter().filter(|p| p.kind == "QUEUED") {
            if phase.status == IN_PROGRESS {
                return start + MAX_QUEUED_MINUTES * MINUTE;
            }
            start = start.max(phase.end);
        }
        start + timeout_minutes * MINUTE
    }

    /// Read the build at `now`. A build that reached its timeout is over even
    /// before its container reports the end.
    pub fn view(&self, mut end: i64, stop: Option<i64>, now: i64) -> View {
        let last = match stop {
            Some(at) => {
                end = at;
                STOPPED
            }
            None if self.status.is_empty() && now >= end => TIMED_OUT,
            None => &self.status,
        };
        let complete = !last.is_empty();
        let mut phases = self.phases.clone();
        if complete {
            for phase in phases.iter_mut().filter(|p| p.status == IN_PROGRESS) {
                phase.status = last.into();
                phase.end = end.max(phase.start);
            }
        }
        View {
            status: if complete { last } else { IN_PROGRESS }.into(),
            complete,
            end: if complete { end } else { 0 },
            current: match phases.last() {
                _ if complete => "COMPLETED".into(),
                Some(phase) => phase.kind.clone(),
                None => String::new(),
            },
            phases,
        }
    }
}
