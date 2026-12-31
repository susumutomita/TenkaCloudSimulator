//! Project-global Error Reporting decisions from model.go and store.go.
//! The adapter checks wire shape and parses timestamps before supplying values.

use alloc::format;

#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    Invalid(&'static str),
    Exhausted(&'static str),
}

pub struct Event<'a> {
    pub message: &'a str,
    pub service: &'a str,
    pub version: &'a str,
    pub function: &'a str,
    pub file: &'a str,
    pub line: i32,
    pub user: &'a str,
}

fn scalar(value: &str, limit: usize, required: bool) -> bool {
    value.len() <= limit
        && (!required || !value.trim().is_empty())
        && !value.chars().any(char::is_control)
}

impl Event<'_> {
    /// Return the chosen UTC timestamp in Unix nanoseconds. An absent or
    /// empty eventTime means now. Parsing must enforce UTC years 1..=9999.
    pub fn validate(&self, now: i128, event_time: Option<i128>) -> Result<i128, Error> {
        if !scalar(self.message, 8192, true)
            || !scalar(self.service, 128, true)
            || !scalar(self.version, 128, false)
            || !scalar(self.function, 256, true)
            || !scalar(self.file, 512, false)
            || self.line < 0
            || !scalar(self.user, 256, false)
        {
            return Err(Error::Invalid(
                "Supply a single-line message, a service, and an explicit reportLocation with functionName.",
            ));
        }
        const DAY: i128 = 86_400_000_000_000;
        let stamp = event_time.unwrap_or(now);
        if !(-30 * DAY..=DAY).contains(&stamp.saturating_sub(now)) {
            return Err(Error::Invalid(
                "Invalid event timestamp or time outside the local ingestion window.",
            ));
        }
        Ok(stamp)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Resolution {
    Open,
    Acknowledged,
    Resolved,
    Muted,
}

impl Resolution {
    /// Check the selected resource before status, then let the adapter
    /// validate tracking issues in request order.
    pub fn update(
        project: &str,
        id: &str,
        name: &str,
        group_id: &str,
        status: &str,
    ) -> Result<Self, Error> {
        if name != format!("projects/{project}/groups/{id}")
            || (!group_id.is_empty() && group_id != id)
        {
            return Err(Error::Invalid(
                "Group name must match the selected resource.",
            ));
        }
        match status {
            "" | "RESOLUTION_STATUS_UNSPECIFIED" | "OPEN" => Ok(Self::Open),
            "ACKNOWLEDGED" => Ok(Self::Acknowledged),
            "RESOLVED" => Ok(Self::Resolved),
            "MUTED" => Ok(Self::Muted),
            _ => Err(Error::Invalid("Unknown resolution status.")),
        }
    }

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Open => "OPEN",
            Self::Acknowledged => "ACKNOWLEDGED",
            Self::Resolved => "RESOLVED",
            Self::Muted => "MUTED",
        }
    }

    /// Both reporting and clearing occurrences reopen resolved groups.
    pub fn reopen(self) -> Self {
        match self {
            Self::Resolved => Self::Open,
            other => other,
        }
    }
}

#[derive(Debug, PartialEq, Eq)]
pub struct Report {
    pub resolution: Resolution,
    pub link_occurrence: bool,
}

/// Counts and the group's current resolution come from the same transaction.
/// Every accepted report adds a source record, even for a muted group.
pub fn report(logs: usize, groups: usize, current: Option<Resolution>) -> Result<Report, Error> {
    if logs >= 1024 || (current.is_none() && groups >= 256) {
        return Err(Error::Exhausted(
            "The local project has reached its Error Reporting storage limit.",
        ));
    }
    let resolution = current.unwrap_or(Resolution::Open).reopen();
    Ok(Report {
        resolution,
        link_occurrence: resolution != Resolution::Muted,
    })
}
