//! The commands that the simulator interprets itself. Their whole effect is an
//! exit status or elapsed time, so no shell runs.
use super::source::valid_path;
use crate::policy::quoted_key;
use alloc::{collections::BTreeMap, format, string::String};

/// The files of a source and their sizes.
pub type Files = BTreeMap<String, u64>;

/// What a command does: the seconds it takes, and whether it fails.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub struct Effect {
    pub seconds: i64,
    pub failed: bool,
}

/// `test -f path` or `test -s path`, with an exit status of its own.
struct Test<'a> {
    filled: bool,
    path: &'a str,
    status: Option<&'a str>,
}

fn digits(text: &str) -> bool {
    !text.is_empty() && text.len() <= 3 && text.bytes().all(|b| b.is_ascii_digit())
}
/// A status from 1 that is not written with a leading zero.
fn status(text: &str) -> bool {
    digits(text) && !text.starts_with('0')
}

fn test(command: &str) -> Option<Test<'_>> {
    let rest = command.strip_prefix("test -")?;
    let (flag, rest) = (rest.get(..2)?, rest.get(2..)?);
    let (path, status) = match rest.split_once(" || exit ") {
        Some((path, code)) if status(code) => (path, Some(code)),
        Some(_) => return None,
        None => (rest, None),
    };
    let named = |b: u8| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'/' | b'-');
    (matches!(flag, "f " | "s ") && !path.is_empty() && path.bytes().all(named)).then_some(Test {
        filled: flag == "s ",
        path,
        status,
    })
}

fn exit(command: &str) -> Option<&str> {
    command
        .strip_prefix("exit ")
        .filter(|code| *code == "0" || status(code))
}

fn sleep(command: &str) -> Option<i64> {
    command
        .strip_prefix("sleep ")
        .filter(|n| n.len() <= 6 && n.bytes().all(|b| b.is_ascii_digit()))
        .and_then(|n| n.parse().ok())
}

/// Interpret one command. `files` are those of the source, if it has one: the
/// tests look at their sizes, and never at the files of the host.
pub fn effect(text: &str, files: Option<&Files>) -> Result<Effect, String> {
    // Only ASCII spaces around a command are dropped. Any other white space
    // leaves a command that the simulator does not run.
    let command = text.trim_matches(' ');
    let ends = |failed| {
        Ok(Effect {
            failed,
            ..Effect::default()
        })
    };
    let above = |code: Option<&str>| code.and_then(|n| n.parse::<u16>().ok()).unwrap_or(0) > 255;
    if let Some(files) = files {
        if let Some(test) =
            test(command).filter(|test| test.path.len() <= 1024 && valid_path(test.path))
        {
            if above(test.status) {
                return Err("exit status exceeds 255".into());
            }
            let size = files.get(test.path);
            return ends(size.is_none_or(|size| test.filled && *size == 0));
        }
        if let Some(code) = exit(command) {
            if code == "0" || above(Some(code)) {
                return Err("only terminal nonzero exit statuses 1..255 are supported".into());
            }
            return ends(true);
        }
    }
    match command {
        "true" => return ends(false),
        "false" => return ends(true),
        _ => {}
    }
    if let Some(seconds) = sleep(command) {
        return Ok(Effect {
            seconds,
            failed: false,
        });
    }
    Err(format!(
        "the simulator runs only the commands true, false and sleep <whole seconds up to 999999>, not {}",
        quoted_key(command)
    ))
}

/// The exit status that a failed command is reported with.
pub fn exit_status(command: &str) -> &str {
    exit(command)
        .or_else(|| test(command).and_then(|test| test.status))
        .unwrap_or("1")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_the_known_commands_run() {
        let files = Files::from([("a/b".into(), 3), ("empty".into(), 0)]);
        let with = |text| effect(text, Some(&files)).map(|e| (e.seconds, e.failed));
        assert_eq!(with(" sleep 000012 "), Ok((12, false)));
        assert_eq!(with("test -s a/b"), Ok((0, false)));
        assert_eq!(with("test -f empty"), Ok((0, false)));
        assert_eq!(with("test -s empty || exit 7"), Ok((0, true)));
        assert_eq!(with("exit 42"), Ok((0, true)));
        for bad in [
            "sleep 1000000",
            "sleep 1\t",
            "exit 0",
            "exit 256",
            "exit 07",
            "test -f ../b",
            "test -f a/b || exit 999",
            "test -f a/b && true",
            "echo",
        ] {
            assert!(with(bad).is_err(), "{bad}");
        }
        assert!(effect("exit 1", None).is_err());
        assert_eq!(exit_status("test -f x || exit 9"), "9");
        assert_eq!((exit_status("exit 3"), exit_status("false")), ("3", "1"));
    }
}
