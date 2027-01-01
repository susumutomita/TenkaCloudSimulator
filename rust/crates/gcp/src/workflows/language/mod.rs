//! The language of Workflows: what a source means and what a run of it does.
//! It knows no database and no clock. A run asks its driver for the time.
use std::collections::BTreeMap;

/// A workflow that can run.
pub struct Program;

/// Reads a source. The text of an error is for its author.
pub fn build(_source: &str) -> Result<Program, String> {
    Err("not there yet".into())
}

/// Whether a run can take the text as its argument.
pub fn check_json(_text: &str) -> Result<(), String> {
    Err("not there yet".into())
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

/// An error that a workflow can catch.
#[derive(Debug)]
pub struct Raised {
    pub trace: Vec<Frame>,
}
#[derive(Debug)]
pub struct Frame {
    pub step: String,
    pub routine: String,
    pub line: i64,
    pub column: i64,
    pub length: i64,
}
impl Raised {
    pub fn context(&self) -> String {
        String::new()
    }
    pub fn payload_json(&self) -> String {
        String::new()
    }
}
/// An error that ends the execution, with a tag such as ResourceLimitError.
pub fn limit_error(_tag: &str, _text: String) -> Raised {
    Raised { trace: Vec::new() }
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

/// What a run needs from outside.
pub trait Driver {
    fn now(&self) -> i128;
    /// Why the run must end now.
    fn interrupted(&mut self) -> Option<Stop>;
    /// Returns when until has come, with the time that it is then.
    fn wait(&mut self, until: i128, entries: &mut [Entry]) -> Result<i128, Stop>;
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
    /// JSON text.
    pub result: Result<String, Stop>,
}

pub fn run(_input: Input<'_>, _driver: &mut dyn Driver) -> Ended {
    Ended {
        entries: Vec::new(),
        result: Err(Stop::Broken("not there yet".into())),
    }
}
