use super::verify;
use std::{
    ffi::{OsStr, OsString},
    io::Write,
    os::unix::ffi::OsStrExt,
    path::PathBuf,
};

const USAGE: &str = "Usage of guesthvf-preflight:\n  -original string\n    \tcanonical pinned original image\n  -scratch string\n    \toperator-owned scratch parent\n";

fn usage(err: &mut dyn Write, problem: Option<(&[u8], &[u8])>) -> u8 {
    if let Some((prefix, value)) = problem {
        let _ = err.write_all(prefix);
        let _ = err.write_all(value);
        let _ = err.write_all(b"\n");
    }
    let _ = err.write_all(USAGE.as_bytes());
    if problem.is_some() { 2 } else { 0 }
}

fn diagnostic(err: &mut dyn Write, error: std::io::Error) -> u8 {
    if let Some(code) = error.raw_os_error() {
        // syscall.Open failures in the Go CLI use the Unix errno wording
        // without Rust's parenthesized error number.
        let description = nix::errno::Errno::from_raw(code).desc();
        let _ = writeln!(err, "{}", description.to_ascii_lowercase());
    } else {
        let _ = writeln!(err, "{error}");
    }
    1
}

pub(super) fn run(
    mut args: impl Iterator<Item = OsString>,
    out: &mut dyn Write,
    err: &mut dyn Write,
) -> u8 {
    let (mut original, mut scratch) = (PathBuf::new(), PathBuf::new());
    while let Some(arg) = args.next() {
        if arg == "--" && args.next().is_none() {
            break;
        }
        let raw = arg.as_bytes();
        if raw.len() < 2 || raw[0] != b'-' || raw == b"--" {
            let _ = writeln!(err, "unexpected positional arguments");
            return 2;
        }
        let flag = raw.strip_prefix(b"--").unwrap_or(&raw[1..]);
        if flag.starts_with(b"-") || flag.starts_with(b"=") {
            return usage(err, Some((b"bad flag syntax: ", raw)));
        }
        let mut parts = flag.splitn(2, |&b| b == b'=');
        let name = parts.next().unwrap();
        let target = match name {
            b"h" | b"help" => return usage(err, None),
            b"original" => &mut original,
            b"scratch" => &mut scratch,
            _ => return usage(err, Some((b"flag provided but not defined: -", name))),
        };
        let Some(value) = parts
            .next()
            .map(|v| OsStr::from_bytes(v).to_owned())
            .or_else(|| args.next())
        else {
            return usage(err, Some((b"flag needs an argument: -", name)));
        };
        *target = PathBuf::from(value);
    }
    match verify::official(&original, &scratch) {
        Ok(receipt) => write_result(out, err, &receipt),
        Err(e) => diagnostic(err, e),
    }
}

pub(super) fn write_result(
    out: &mut dyn Write,
    err: &mut dyn Write,
    receipt: &verify::Receipt,
) -> u8 {
    if let Err(e) = out.write_all(receipt.json().as_bytes()) {
        return diagnostic(err, e);
    }
    0
}
