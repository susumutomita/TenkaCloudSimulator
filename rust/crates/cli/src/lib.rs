//! The standalone flag boundary. Parsing opens no files or listeners and
//! retains explicit empty values separately from omitted options.
pub mod ports;
pub mod startup;

use std::collections::BTreeMap;
use std::fmt::Write;

#[derive(Clone, Copy)]
enum Kind {
    Bool,
    String,
    Int,
    Value,
}

struct Flag(&'static str, Kind, &'static str, &'static str);

struct Command {
    name: &'static str,
    usage: &'static str,
    flags: &'static [Flag],
}

include!("declarations.rs");

impl Command {
    fn flag(&self, name: &str) -> Option<&Flag> {
        self.flags.iter().find(|f| f.0 == name)
    }

    fn usage(&self) -> String {
        if !self.usage.is_empty() {
            return self.usage.to_owned();
        }
        let name = if self.name.is_empty() {
            "simulator"
        } else {
            self.name
        };
        let mut text = format!("Usage of {name}:\n");
        for &Flag(name, kind, default, description) in self.flags {
            let suffix = match kind {
                Kind::Bool => "",
                Kind::String => " string",
                Kind::Int => " int",
                Kind::Value => " value",
            };
            write!(text, "  -{name}{suffix}\n    \t{description}").unwrap();
            if matches!(kind, Kind::String) && !default.is_empty() {
                write!(text, " (default {default:?})").unwrap();
            }
            text.push('\n');
        }
        text
    }

    // The Go subcommands that discard flag output use fixed diagnostics
    // to keep private operator arguments out of error messages.
    fn diagnostic(&self) -> Option<&'static str> {
        Some(match self.name {
            "entra-saml" => "invalid entra-saml arguments",
            "local-saml-setup" => "invalid local SAML setup arguments",
            "github-app" | "github-app serve" => "use github-app --help for options",
            "entra-graph" | "entra-graph serve" => {
                "use entra-graph --help for the disposable directory options"
            }
            "entra-graph register-application" => {
                "expected a display name, an explicit supported application permission and absolute directory and output paths"
            }
            name if name.starts_with("entra-graph ") => {
                "invalid directory operation, see entra-graph --help"
            }
            _ => return None,
        })
    }
}

pub struct Options {
    command: &'static Command,
    flags: BTreeMap<&'static str, Vec<String>>,
}

impl Options {
    fn disabled_by_default(&self, name: &str) -> bool {
        matches!(
            self.command.flag(name),
            Some(Flag(_, Kind::Bool, "false", _))
        ) && self.get(name) == Some("false")
    }
    pub fn supplied_names(&self) -> impl Iterator<Item = &str> {
        self.flags.keys().copied()
    }
    pub fn command(&self) -> &'static str {
        self.command.name
    }

    pub fn supplied(&self, name: &str) -> bool {
        self.flags.contains_key(name)
    }

    /// Return the effective value of a scalar flag, including its Go default.
    pub fn get(&self, name: &str) -> Option<&str> {
        self.values(name)
            .last()
            .map(String::as_str)
            .or_else(|| self.command.flag(name).map(|f| f.2))
    }

    /// Explicit values, in command-line order.
    pub fn values(&self, name: &str) -> &[String] {
        self.flags.get(name).map(Vec::as_slice).unwrap_or_default()
    }

    fn push(&mut self, flag: &'static Flag, value: &str) -> Result<(), String> {
        let Flag(name, kind, _, _) = *flag;
        let values = self.flags.entry(name).or_default();
        if self.command.name == "entra-graph register-application"
            && !values.is_empty()
            && (name != "user-permission" || values.iter().any(|v| v == value))
        {
            return Err("duplicate option".into());
        }
        let value = match kind {
            Kind::Bool => match value {
                "1" | "t" | "T" | "true" | "TRUE" | "True" => "true".into(),
                "0" | "f" | "F" | "false" | "FALSE" | "False" => "false".into(),
                _ => {
                    return Err(format!(
                        "invalid boolean value {value:?} for -{name}: parse error"
                    ));
                }
            },
            Kind::Int => integer(value)
                .map_err(|e| format!("invalid value {value:?} for flag -{name}: {e}"))?
                .to_string(),
            Kind::Value | Kind::String => {
                validate(name, values, value)
                    .map_err(|e| format!("invalid value {value:?} for flag -{name}: {e}"))?;
                value.to_owned()
            }
        };
        values.push(value);
        Ok(())
    }
}

// Go's flag.Int uses base 0, including legacy octal and digit separators.
fn integer(value: &str) -> Result<i64, &'static str> {
    let unsigned = value.strip_prefix(['-', '+']).unwrap_or(value);
    let (base, digits) = match unsigned.as_bytes() {
        [b'0', b'x' | b'X', ..] => (16, &unsigned[2..]),
        [b'0', b'b' | b'B', ..] => (2, &unsigned[2..]),
        [b'0', b'o' | b'O', ..] => (8, &unsigned[2..]),
        [b'0', _, ..] => (8, &unsigned[1..]),
        _ => (10, unsigned),
    };
    if (base == 10 && digits.starts_with('_')) || digits.ends_with('_') || digits.contains("__") {
        return Err("parse error");
    }
    let sign = if value.starts_with('-') { "-" } else { "" };
    let digits = digits.replace('_', "");
    if digits.is_empty() || !digits.chars().all(|c| c.is_digit(base)) {
        return Err("parse error");
    }
    i64::from_str_radix(&format!("{sign}{digits}"), base).map_err(|_| "value out of range")
}

fn build_variable(value: &str) -> bool {
    (1..=128).contains(&value.len())
        && !value.as_bytes()[0].is_ascii_digit()
        && value
            .bytes()
            .all(|b| b == b'_' || b.is_ascii_alphanumeric())
        && !["AWS_", "CODEBUILD_", "LD_"]
            .iter()
            .any(|p| value.starts_with(p))
        && !matches!(
            value,
            "PATH" | "HOME" | "TMPDIR" | "SHELL" | "ENV" | "BASH_ENV" | "NODE_OPTIONS" | "IFS"
        )
}

// Bedrock's timeout uses Go's time.ParseDuration grammar. A component's
// fractional nanoseconds are dropped before adding the next component.
fn duration_nanos(input: &str) -> Option<i64> {
    let mut rest = input.strip_prefix(['-', '+']).unwrap_or(input);
    if rest == "0" {
        return Some(0);
    }
    if rest.is_empty() {
        return None;
    }
    let mut total = 0_i128;
    while !rest.is_empty() {
        let whole = rest.len() - rest.trim_start_matches(|c: char| c.is_ascii_digit()).len();
        let n = if whole == 0 {
            0
        } else {
            rest[..whole].parse::<i128>().ok()?
        };
        rest = &rest[whole..];
        let mut fraction = 0_u64;
        let mut scale = 1.0;
        if let Some(tail) = rest.strip_prefix('.') {
            rest = tail.trim_start_matches(|c: char| c.is_ascii_digit());
            let count = tail.len() - rest.len();
            if count == 0 && whole == 0 {
                return None;
            }
            for digit in tail[..count].bytes() {
                if fraction > i64::MAX as u64 / 10 {
                    break;
                }
                let next = 10 * fraction + u64::from(digit - b'0');
                if next > 1 << 63 {
                    break;
                }
                fraction = next;
                scale *= 10.0;
            }
        } else if whole == 0 {
            return None;
        }
        let (suffix, unit) = [
            ("ns", 1_i128),
            ("us", 1_000),
            ("µs", 1_000),
            ("μs", 1_000),
            ("ms", 1_000_000),
            ("s", 1_000_000_000),
            ("m", 60_000_000_000),
            ("h", 3_600_000_000_000),
        ]
        .into_iter()
        .find(|(suffix, _)| rest.starts_with(suffix))?;
        rest = &rest[suffix.len()..];
        total = total
            .checked_add(n.checked_mul(unit)?)?
            .checked_add((fraction as f64 * (unit as f64 / scale)) as i128)?;
    }
    if input.starts_with('-') {
        total = -total;
    }
    total.try_into().ok()
}

fn local_scopes(value: &str) -> bool {
    let mut seen = std::collections::BTreeSet::new();
    let identifier = |s: &str| {
        (1..=48).contains(&s.len())
            && s.as_bytes()[0].is_ascii_alphabetic()
            && s.bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b))
    };
    for scope in value.split(' ') {
        if !seen.insert(scope) || seen.len() > 16 {
            return false;
        }
        if !matches!(scope, "openid" | "profile" | "email")
            && !scope
                .split_once('/')
                .is_some_and(|(a, b)| identifier(a) && identifier(b))
        {
            return false;
        }
    }
    seen.contains("openid") && seen.contains("email")
}

fn validate(name: &str, previous: &[String], value: &str) -> Result<(), String> {
    let duplicate = previous.iter().any(|v| v == value);
    let repeated = !previous.is_empty();
    let error = match name {
        "client-scopes" if !local_scopes(value) => "invalid local SAML client scopes",
        "bedrock-runtime-timeout" if duration_nanos(value).is_none() => {
            "use a Go duration such as 90s"
        }
        "aws-delegation-policy" if repeated || value.is_empty() => "expected one policy file",
        "discovery-cloud-map-service" if repeated || value.is_empty() => {
            "expected one Cloud Map service ID"
        }
        "codebuild-history-env" if duplicate || previous.len() >= 16 || !build_variable(value) => {
            "expected up to 16 distinct non-reserved CodeBuild identifier names"
        }
        "codebuild-allow-action" if duplicate => {
            return Err(format!("duplicate CodeBuild action {value:?}"));
        }
        "codebuild-allow-action" if !BUILD_ACTIONS.contains(&value) => {
            return Err(format!("unsupported CodeBuild action {value:?}"));
        }
        "bedrock-runtime-concurrency" if value.parse::<i64>().is_err() => "use an integer",
        "bedrock-runtime-backend"
        | "bedrock-ollama-url"
        | "bedrock-apple-helper"
        | "bedrock-runtime-timeout"
        | "bedrock-runtime-concurrency"
            if repeated =>
        {
            "may be given only once"
        }
        _ => return Ok(()),
    };
    Err(error.into())
}

#[derive(Debug)]
pub struct Failure {
    pub stdout: String,
    pub message: String,
}

impl Failure {
    fn plain(message: &str) -> Self {
        Self {
            message: message.into(),
            stdout: String::new(),
        }
    }
}

pub enum Invocation {
    Help(String),
    Run(Options),
}

pub fn parse(args: &[String]) -> Result<Invocation, Failure> {
    let (command, mut args) = COMMANDS
        .iter()
        .filter_map(|cmd| {
            let mut rest = args;
            for word in cmd.name.split_ascii_whitespace() {
                if rest.first()? != word {
                    return None;
                }
                rest = &rest[1..];
            }
            Some((cmd, rest))
        })
        .min_by_key(|(_, rest)| rest.len())
        .expect("the main command has no prefix");
    if matches!(command.name, "github-app" | "entra-graph") {
        if args == ["--help"] {
            return Ok(Invocation::Help(command.usage()));
        }
        return Err(Failure::plain(command.diagnostic().unwrap()));
    }
    if command.name.is_empty()
        && args
            .first()
            .is_some_and(|s| s == "repair-ec2-native-main-route")
    {
        return Err(Failure::plain(
            "repair-ec2-native-main-route requires plan or apply",
        ));
    }
    let invalid = |message: String| match command.diagnostic() {
        Some(generic) => Failure::plain(generic),
        None => Failure {
            stdout: format!("{message}\n{}", command.usage()),
            message,
        },
    };
    let mut options = Options {
        command,
        flags: BTreeMap::new(),
    };
    while let Some((arg, rest)) = args.split_first() {
        if arg == "--" {
            args = rest;
            break;
        }
        if arg == "-" || !arg.starts_with('-') {
            break;
        }
        args = rest;
        let raw = arg.strip_prefix("--").unwrap_or(&arg[1..]);
        if raw.starts_with(['-', '=']) {
            return Err(invalid(format!("bad flag syntax: {arg}")));
        }
        let (name, inline) = raw
            .split_once('=')
            .map_or((raw, None), |(key, v)| (key, Some(v)));
        if matches!(name, "h" | "help") {
            if command.usage.is_empty()
                && (command.name.starts_with("entra-graph ")
                    || command.name.starts_with("github-app "))
            {
                return Err(Failure::plain(command.diagnostic().unwrap()));
            }
            return Ok(Invocation::Help(command.usage()));
        }
        let flag = command
            .flag(name)
            .ok_or_else(|| invalid(format!("flag provided but not defined: -{name}")))?;
        let value = match inline {
            Some(v) => v,
            None if matches!(flag.1, Kind::Bool) => "true",
            None => {
                let (v, rest) = args
                    .split_first()
                    .ok_or_else(|| invalid(format!("flag needs an argument: -{name}")))?;
                args = rest;
                v
            }
        };
        options.push(flag, value).map_err(invalid)?;
    }
    if !args.is_empty() {
        let message = match command.name {
            "local-sso" => "local-sso takes no arguments",
            "entra-verification-fixture" => "unexpected verification fixture arguments",
            name if name.starts_with("repair-") => "unexpected repair arguments",
            _ => command
                .diagnostic()
                .unwrap_or("unexpected positional arguments"),
        };
        return Err(Failure::plain(message));
    }
    Ok(Invocation::Run(options))
}
