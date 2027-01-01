//! The language of Workflows: what a source means and what a run of it does.
//! It knows no database and no clock. A run asks its driver for the time.
use std::collections::BTreeMap;

mod expression;
mod functions;
mod ground;
mod hash;
mod json;
mod machine;
mod number;
mod regex;
mod source;
#[cfg(test)]
mod tests;
mod value;
mod yaml;
mod zone;

use value::{Fail, Fault, Place, Value};

pub use source::{Program, build};

/// Whether a run can take the text as its argument.
pub fn check_json(text: &str) -> Result<(), String> {
    match json::decode(text.as_bytes()) {
        Ok(_) => Ok(()),
        Err(Fail::Raised(fault)) => Err(fault.text.clone()),
        Err(_) => Err("The text cannot be read".into()),
    }
}

/// A step in the history. Times are nanoseconds since 1970.
#[derive(Debug)]
pub struct Entry {
    pub id: i64,
    pub parent: i64,
    pub previous: i64,
    pub routine: String,
    pub step: String,
    pub kind: String,
    pub state: String,
    pub created: i128,
    pub updated: i128,
    /// Of an iteration or a branch.
    pub thread: String,
    pub progress: String,
    pub number: i64,
    pub exception: String,
    /// Since the last time that the history was stored.
    pub changed: bool,
}

/// An error of a workflow that nothing caught.
#[derive(Debug)]
pub struct Raised {
    payload: Value,
    text: String,
    pub trace: Vec<Frame>,
    /// No workflow can catch it.
    last: bool,
}
/// An element of a stack trace.
#[derive(Clone, Debug)]
pub struct Frame {
    pub step: String,
    pub routine: String,
    pub line: i64,
    pub column: i64,
    pub length: i64,
}
impl Raised {
    /// The error and its stack trace as a text.
    pub fn context(&self) -> String {
        value::context(&self.text, &self.trace)
    }
    pub fn payload_json(&self) -> String {
        json::encode(&self.payload, "", "").unwrap_or_else(|_| json::text(&self.text))
    }
}
/// An error that ends the execution, with a tag such as ResourceLimitError.
pub fn limit_error(tag: &str, text: String) -> Raised {
    let Fault { payload, text, .. } = Fault::tagged(&[tag], text, true);
    Raised {
        payload,
        text,
        trace: Vec::new(),
        last: true,
    }
}

/// Why a run ends without a result.
#[derive(Debug)]
pub enum Stop {
    Raised(Box<Raised>),
    /// The run was stopped or cancelled.
    Halted,
    /// The store failed.
    Broken(String),
}
impl From<Stop> for Fail {
    fn from(stop: Stop) -> Self {
        match stop {
            Stop::Raised(raised) => {
                let fault = Fault::new(raised.payload, raised.text, Place::default(), raised.last);
                fault.trace.replace(raised.trace);
                Self::Raised(fault.into())
            }
            Stop::Halted => Self::Halted,
            Stop::Broken(why) => Self::Broken(why.into()),
        }
    }
}
impl From<Fail> for Stop {
    fn from(fail: Fail) -> Self {
        match fail {
            Fail::Raised(fault) => Self::Raised(Box::new(Raised {
                payload: fault.payload.clone(),
                text: fault.text.clone(),
                trace: fault.trace.borrow().clone(),
                last: fault.last,
            })),
            Fail::Halted => Self::Halted,
            Fail::Broken(why) => Self::Broken(why.as_ref().into()),
        }
    }
}

/// What a run needs from outside.
pub trait Driver {
    fn now(&self) -> i128;
    /// Why the run must end now.
    fn interrupted(&mut self) -> Option<Stop>;
    /// Returns when until has come, with the time that it is then. current is the
    /// routine and the name of the last step that began, which the history may
    /// have no room for.
    fn wait(
        &mut self,
        until: i128,
        entries: &mut [Entry],
        current: (&str, &str),
    ) -> Result<i128, Stop>;
}

pub struct Input<'a> {
    pub program: &'a Program,
    pub environment: BTreeMap<String, String>,
    pub seed: Vec<u8>,
    pub began: i128,
    /// JSON text, or empty for none.
    pub argument: &'a str,
}

#[derive(Debug)]
pub struct Ended {
    pub entries: Vec<Entry>,
    /// The routine and the name of the last step that began.
    pub current: (String, String),
    /// JSON text.
    pub result: Result<String, Stop>,
}

/// Runs a program to its end. All that it does follows from the program, the
/// argument, the seed and the times at which waits ended. So a run that starts
/// again after a stop repeats what it did, without an effect, and goes on where
/// it was.
pub fn run(input: Input<'_>, driver: &mut dyn Driver) -> Ended {
    let (entries, (routine, step), result) = machine::run(input, driver);
    let text = result.and_then(|v| json::encode(&v, "", ""));
    Ended {
        entries,
        current: (routine.into(), step.into()),
        result: text.map_err(Stop::from),
    }
}
