//! Reads the YAML of a template the way the Go version does. Another reader takes
//! other texts, gives a plain value another type, or names another line in a
//! refusal, so this one follows go.yaml.in/yaml/v3.
mod comments;
mod node;
mod parser;
mod reader;
mod resolve;
mod scalars;
mod scanner;
mod tags;

pub use node::{Alias, Kind, Node};
pub(super) use node::{MAX_DEPTH, document};
pub use scanner::Style;

/// A step failed. The scanner keeps the reason, because Go sometimes goes on and
/// fails again with another one.
#[derive(Debug)]
struct Failed;

type Res<T = ()> = Result<T, Failed>;

#[derive(Clone, Copy, Default)]
struct Mark {
    index: isize,
    line: isize,
    column: isize,
}

#[derive(Clone, Copy, Default, PartialEq)]
enum Source {
    #[default]
    None,
    Reader,
    Scanner,
    Parser,
}

/// The last failure. Lines count from zero.
#[derive(Default)]
struct Problem {
    source: Source,
    /// Where the part began that the scanner or the parser was in.
    context: isize,
    line: isize,
    text: String,
}

impl Problem {
    /// The text of Go. It adds one only to the line of the scanner, and has no line
    /// for the first one or for a byte that is no character.
    fn message(&self) -> String {
        let mut line = if self.context == 0 {
            self.line
        } else {
            self.context
        };
        if line == 0 {
            return format!("yaml: {}", self.text);
        }
        if self.source == Source::Scanner {
            line += 1;
        }
        format!("yaml: line {line}: {}", self.text)
    }
}
