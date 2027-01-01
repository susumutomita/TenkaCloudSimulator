//! Shared validation and bookkeeping for simulated Batch, ECS, EKS and
//! App Runner workloads. No interpreter or worker is started by this module.
mod logs;
mod stored;
#[cfg(test)]
mod tests;
pub use logs::{Delivery, DeliveryError, Log, keep_output, log};
pub use stored::{ChangeError, change_stored, change_stored_while, readable_rows};

use crate::raw::{Fault, Raw};
use regex::Regex;
use std::{collections::BTreeMap, sync::LazyLock, time::Duration};

pub const RUN_LIMIT: Duration = Duration::from_secs(30);
pub const LOG_LINES: usize = 500;
pub const LOG_BYTES: usize = 64 << 10;
pub const LOST: &str = "The simulator stopped during the run or could not record its end.";
pub const VARIABLES: usize = 50;
pub const VARIABLE_BYTES: usize = 7 << 10;
// Keep admission available to builds without the native Python interpreter.
pub const VERSION: &str = "3.12.16";

pub fn refusal(image: &str, args: &[String]) -> String {
    static IMAGE: LazyLock<Regex> = LazyLock::new(|| {
        Regex::new(&format!(
        r"^((docker\.io/)?library/|public\.ecr\.aws/docker/library/)?python:3\.12({})?(-(slim|(slim-)?(bookworm|trixie)|alpine))?$",
        regex::escape(VERSION.trim_start_matches("3.12"))
    )).unwrap()
    });
    static PYTHON: LazyLock<Regex> =
        LazyLock::new(|| Regex::new(r"^(/usr/local/bin/)?python(3(\.12)?)?$").unwrap());
    if !IMAGE.is_match(image) {
        return format!(
            "The simulator has no container runtime and cannot run the image {image}. It runs the official image python:3.12 with its own Python {VERSION}."
        );
    }
    if args.len() < 3 || !PYTHON.is_match(&args[0]) || args[1] != "-c" {
        return r#"The simulator cannot run the command of the container. It runs only ["python3", "-c", "<source>", "<argument>"...]."#.into();
    }
    String::new()
}

/// Validate each pair before replacing earlier values. The quota applies
/// to the resulting map and counts UTF-8 bytes, including those of names.
pub fn environment(variables: &[Raw]) -> Result<BTreeMap<String, String>, Fault> {
    let mut all = BTreeMap::new();
    for item in variables {
        let text = |key: &str| match item {
            Raw::Object(map) => match map.get(key) {
                Some(Raw::String(s)) => s.as_str(),
                _ => "",
            },
            _ => "",
        };
        let name = text("name");
        let value = text("value");
        if name.is_empty() || name.contains(['=', '\0']) || value.contains('\0') {
            return Err(Fault::invalid(
                "An environment variable needs a name without = and no NUL character.",
            ));
        }
        all.insert(name.to_owned(), value.to_owned());
    }
    if all.len() > VARIABLES
        || all.iter().map(|(k, v)| k.len() + v.len()).sum::<usize>() > VARIABLE_BYTES
    {
        return Err(Fault::invalid(format!(
            "The simulator allows at most {VARIABLES} environment variables of {VARIABLE_BYTES} bytes together."
        )));
    }
    Ok(all)
}

#[derive(Clone, Default, Debug, PartialEq, Eq)]
pub struct End {
    pub began: bool,
    pub exit: Option<i32>,
    pub reason: String,
    pub note: String,
    pub status: String,
    pub r#final: bool,
}
impl End {
    pub fn describe(&self, limit: usize) -> String {
        format!("{} {}", self.reason, self.note)
            .trim()
            .chars()
            .take(limit)
            .collect()
    }
}

/// The runner maps interpreter errors here. A command that finishes
/// without producing a function result has the ordinary exit status zero.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Termination {
    Exit(i32),
    MissingResult,
    NotStarted(String),
    Deadline,
    Withdrawn,
    Other,
}

pub fn outcome(cancelled: bool, began: bool, termination: Termination) -> End {
    let mut end = End {
        began,
        ..End::default()
    };
    match termination {
        Termination::Exit(_) | Termination::MissingResult if began => {
            end.exit = Some(match termination {
                Termination::Exit(code) => code & 0xff,
                _ => 0,
            });
            end.status = "Essential container in task exited".into();
            return end;
        }
        Termination::NotStarted(reason) => {
            return End {
                reason: format!("ResourceInitializationError: {reason}"),
                status: "Task failed to start".into(),
                ..End::default()
            };
        }
        Termination::Deadline => {
            end.reason = format!(
                "The program ran over the limit of the simulator, {}s.",
                RUN_LIMIT.as_secs()
            );
            end.r#final = true;
        }
        _ if cancelled || termination == Termination::Withdrawn => {
            end.reason = "The program was stopped by a request or with the simulator.".into();
        }
        _ if !began => {
            end.reason = "The simulator could not start its interpreter for the container.".into();
            end.r#final = true;
        }
        _ => {
            end.reason =
                "The sandbox stopped the program, which has at most 256 KiB of output.".into()
        }
    }
    end.status.clone_from(&end.reason);
    end
}
