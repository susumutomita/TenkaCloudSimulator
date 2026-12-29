//! Offline CodeConnections startup validation. Neither the repository
//! address nor the contents of a private file are retained in the name set.
use std::{
    collections::BTreeSet,
    ffi::OsStr,
    net::{IpAddr, Ipv6Addr},
    path::Path,
};

const NO_GIT: &str = "--code-connection needs the git command";
const INVALID: &str = "--code-connection needs <connection name>=https://<host>[,<token file>]; http is for a loopback address only";

pub fn connections(options: &[String]) -> Result<BTreeSet<String>, String> {
    if options.is_empty() {
        return Ok(BTreeSet::new());
    }
    let path = std::env::var_os("PATH").unwrap_or_default();
    validate(options, git_on_path(&path))
}

#[cfg(unix)]
fn executable(path: &Path) -> bool {
    use rustix::fs::{Access, AtFlags, CWD, FileType, accessat, statat};
    let Ok(stat) = statat(CWD, path, AtFlags::empty()) else {
        return false;
    };
    if FileType::from_raw_mode(stat.st_mode) == FileType::Directory {
        return false;
    }
    match accessat(CWD, path, Access::EXEC_OK, AtFlags::EACCESS) {
        Ok(()) => true,
        Err(rustix::io::Errno::NOSYS | rustix::io::Errno::PERM) => stat.st_mode & 0o111 != 0,
        Err(_) => false,
    }
}

#[cfg(not(unix))]
#[expect(clippy::disallowed_methods, reason = "native executable lookup")]
fn executable(path: &Path) -> bool {
    ["exe", "com", "bat", "cmd"]
        .iter()
        .any(|ext| path.with_extension(ext).is_file())
}

fn git_on_path(path: &OsStr) -> bool {
    // Go LookPath rejects a relative first hit, even when a later
    // absolute entry also contains an executable.
    !path.is_empty()
        && std::env::split_paths(path)
            .map(|dir| dir.join("git"))
            .find(|p| executable(p))
            .is_some_and(|p| p.is_absolute())
}

#[expect(
    clippy::disallowed_methods,
    reason = "read only the operator-supplied local connection file"
)]
fn valid_file(file: &str) -> bool {
    std::fs::read_to_string(file).is_ok_and(|contents| {
        let value = contents.trim();
        !value.is_empty() && value.bytes().all(|b| b.is_ascii_graphic())
    })
}

fn validate(options: &[String], git: bool) -> Result<BTreeSet<String>, String> {
    if !git {
        return Err(NO_GIT.into());
    }
    let mut names = BTreeSet::new();
    for option in options {
        let (name, target) = option.split_once('=').ok_or(INVALID)?;
        let (base, file) = target
            .split_once(',')
            .map_or((target, None), |(base, file)| (base, Some(file)));
        if !(1..=32).contains(&name.len())
            || !name
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b))
            || !provider(base)
        {
            return Err(INVALID.into());
        }
        if !names.insert(name.to_owned()) {
            return Err(format!(
                "--code-connection names the connection {name} twice"
            ));
        }
        if file.is_some_and(|file| !valid_file(file)) {
            return Err(format!(
                "--code-connection cannot read an access token for the connection {name}"
            ));
        }
    }
    Ok(names)
}

fn host_byte(b: u8) -> bool {
    b.is_ascii_alphanumeric() || b"!\"$&'()*+,-.:;<=>[]_~".contains(&b)
}

// Go net/url treats escapes differently in a path, host, and IPv6 zone.
#[derive(Clone, Copy)]
enum Part {
    Path,
    Host,
    Zone,
}
fn valid_bytes(text: &str, part: Part) -> bool {
    let mut bytes = text.bytes();
    while let Some(b) = bytes.next() {
        if b == b'%' {
            let mut digit = || char::from(bytes.next()?).to_digit(16);
            let (Some(high), Some(low)) = (digit(), digit()) else {
                return false;
            };
            let escaped = (high * 16 + low) as u8;
            if escaped != b'%'
                && match part {
                    Part::Host => escaped.is_ascii(),
                    Part::Zone => escaped != b' ' && !host_byte(escaped),
                    Part::Path => false,
                }
            {
                return false;
            }
        } else if !matches!(part, Part::Path) && b.is_ascii() && !host_byte(b) {
            return false;
        }
    }
    true
}

fn port(text: &str) -> bool {
    text.bytes().all(|b| b.is_ascii_digit())
}

fn provider(base: &str) -> bool {
    if base.bytes().any(|b| b.is_ascii_control()) {
        return false;
    }
    // A trailing empty fragment or query leaves Go's Fragment/RawQuery empty.
    let base = base.strip_suffix('#').unwrap_or(base);
    let base = base.strip_suffix('?').unwrap_or(base);
    if base.contains(['?', '#']) {
        return false;
    }
    let Some((scheme, rest)) = base.split_once("://") else {
        return false;
    };
    let secure = scheme.eq_ignore_ascii_case("https");
    if !secure && !scheme.eq_ignore_ascii_case("http") {
        return false;
    }
    let (authority, path) = rest.split_once('/').unwrap_or((rest, ""));
    if authority.is_empty() || authority.contains('@') || !valid_bytes(path, Part::Path) {
        return false;
    }
    if let Some(literal) = authority.strip_prefix('[') {
        let Some((address, tail)) = literal.split_once(']') else {
            return false;
        };
        if !tail.is_empty() && !tail.strip_prefix(':').is_some_and(port) {
            return false;
        }
        let ip = if let Some((ip, zone)) = address.split_once("%25") {
            if !secure || zone.is_empty() || !valid_bytes(zone, Part::Zone) {
                return false;
            }
            ip
        } else {
            address
        };
        return ip
            .parse::<Ipv6Addr>()
            .is_ok_and(|addr| secure || IpAddr::V6(addr).to_canonical().is_loopback());
    }
    let (host, number) = authority.split_once(':').unwrap_or((authority, ""));
    port(number)
        && !host.contains('[')
        && valid_bytes(host, Part::Host)
        && (secure
            || host
                .parse::<std::net::Ipv4Addr>()
                .is_ok_and(|ip| ip.is_loopback()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Write;
    #[test]
    fn provider_urls() {
        for base in [
            "https://git.example.test",
            "HTTPS://git.example.test/a%20b?#",
            "http://127.0.0.2:8888",
            "http://[::1]/",
            "http://[::ffff:127.0.0.1]",
            "https://[fe80::1%25en0]:443",
        ] {
            assert!(provider(base), "{base}");
        }
        for base in [
            "",
            "http://localhost",
            "http://git.example.test",
            "http://127.1",
            "http://[fe80::1]",
            "http://[::1%25local]",
            "https://",
            "https:///path",
            "ssh://repo",
            "https://a:b@git.example.test",
            "https://git.example.test?a=b",
            "https://git.example.test#x",
            "https://bad space",
            "https://repo:port",
            "https://repo:1:2",
            "https://[bad]",
            "https://git.example.test/%GG",
            "https://%41.example.test",
        ] {
            assert!(!provider(base), "{base}");
        }
    }
    #[test]
    fn names_and_precedence() {
        assert!(connections(&[]).unwrap().is_empty());
        assert_eq!(validate(&["".into()], false).unwrap_err(), NO_GIT);
        for bad in [
            "",
            "tides",
            "tides=",
            "=https://git.example.test",
            "bad name=https://repo",
            "123456789012345678901234567890123=https://repo",
        ] {
            assert_eq!(validate(&[bad.into()], true).unwrap_err(), INVALID);
        }
        assert_eq!(
            validate(&["a=https://repo".into(), "a=http://[::1],".into()], true).unwrap_err(),
            "--code-connection names the connection a twice"
        );
        assert_eq!(
            validate(
                &["a=https://repo".into(), "A_.-1=https://repo".into()],
                true
            )
            .unwrap(),
            BTreeSet::from(["a".into(), "A_.-1".into()])
        );
    }
    #[test]
    fn optional_file() -> std::io::Result<()> {
        let mut file = tempfile::NamedTempFile::new()?;
        let arg = format!("tides=https://repo,{}", file.path().display());
        let check = || validate(std::slice::from_ref(&arg), true);
        let expected = "--code-connection cannot read an access token for the connection tides";
        assert_eq!(check().unwrap_err(), expected);
        file.write_all(b"\t example!~\n")?;
        assert!(check().is_ok());
        file.write_all(b"another")?;
        assert_eq!(check().unwrap_err(), expected);
        file.close()?;
        assert_eq!(check().unwrap_err(), expected);
        Ok(())
    }
    #[cfg(unix)]
    #[test]
    fn executable_must_be_available_without_launching_it() -> anyhow::Result<()> {
        let root = tempfile::tempdir()?;
        let path = root.path();
        assert!(!git_on_path(path.as_os_str()));
        let file = tempfile::Builder::new()
            .prefix("git")
            .rand_bytes(0)
            .tempfile_in(path)?;
        assert!(!git_on_path(path.as_os_str()));
        rustix::fs::fchmod(file.as_file(), rustix::fs::Mode::RWXU)?;
        assert!(git_on_path(path.as_os_str()));
        Ok(())
    }
}
