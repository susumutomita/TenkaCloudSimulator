//! Dataflow jobs. The transport supplies decoded query values and a cursor
//! already bound to this location, filter and name.
use alloc::{format, string::String};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub enum Filter {
    Unknown,
    All,
    Terminated,
    Active,
}

#[derive(Debug)]
pub struct List<'a> {
    pub location: &'a str,
    pub name: &'a str,
    pub filter: Filter,
    pub size: usize,
}

/// Only jobs.get can include the job configuration. Lists always use summaries.
pub fn include_config(view: &str) -> Result<bool, &'static str> {
    match view {
        "" | "JOB_VIEW_UNKNOWN" | "JOB_VIEW_ALL" | "JOB_VIEW_DESCRIPTION" => Ok(true),
        "JOB_VIEW_SUMMARY" => Ok(false),
        _ => Err(
            "view must be one of JOB_VIEW_UNKNOWN, JOB_VIEW_SUMMARY, JOB_VIEW_ALL, JOB_VIEW_DESCRIPTION.",
        ),
    }
}

pub fn list<'a>(
    location: &'a str,
    name: &'a str,
    filter: &str,
    view: &str,
    page_size: &str,
) -> Result<List<'a>, &'static str> {
    let filter = match filter {
        "" | "UNKNOWN" => Filter::Unknown,
        "ALL" => Filter::All,
        "TERMINATED" => Filter::Terminated,
        "ACTIVE" => Filter::Active,
        _ => return Err("filter must be one of UNKNOWN, ALL, TERMINATED, ACTIVE."),
    };
    include_config(view)?;
    if location.is_empty() && !name.is_empty() {
        return Err("jobs:aggregated does not filter by name.");
    }
    let size = match page_size {
        "" => 100,
        text => match text.parse::<i64>() {
            Ok(0) => 100,
            Ok(n) if n > 0 => n.min(100) as usize,
            _ => return Err("pageSize must be a whole number that is not negative."),
        },
    };
    Ok(List {
        location,
        name,
        filter,
        size,
    })
}

pub fn requested_state(state: &str) -> Result<(), &'static str> {
    if state != "JOB_STATE_CANCELLED" {
        return Err(
            "requestedState must be JOB_STATE_CANCELLED. Only a streaming job can be drained, and Word_Count is a batch template.",
        );
    }
    Ok(())
}

pub struct Change {
    pub state: &'static str,
    pub message: &'static str,
    pub finished: bool,
}

/// A repeated request while cancellation is pending appends no message.
pub fn cancel(state: &str) -> Result<Option<Change>, String> {
    match state {
        "QUEUED" => Ok(Some(Change {
            state: "CANCELLED",
            message: "The job was cancelled before it started.",
            finished: true,
        })),
        "RUNNING" => Ok(Some(Change {
            state: "CANCELLING",
            message: "The cancellation of the job was requested.",
            finished: false,
        })),
        "CANCELLING" => Ok(None),
        _ => Err(format!("The job has already ended in JOB_STATE_{state}.")),
    }
}
