//! The connections whose handshake the operator completed. Startup reads the
//! access tokens, but never launches git or contacts a provider.
use std::{
    collections::BTreeMap,
    ffi::OsStr,
    net::{IpAddr, Ipv6Addr},
    path::{Path, PathBuf},
};
use tenka_simulator::repositories::{Git, Provider};

const NO_GIT: &str = "--code-connection needs the git command";
const INVALID: &str = "--code-connection needs <connection name>=https://<host>[,<token file>]; http is for a loopback address only";

/// The names of the connections and the reader of their repositories.
pub type Connections = (std::collections::BTreeSet<String>, Option<Git>);

pub fn connections(options: &[String]) -> Result<Connections, String> {
    if options.is_empty() {
        return Ok(Default::default());
    }
    let path = std::env::var_os("PATH").unwrap_or_default();
    let git = git_on_path(&path).ok_or(NO_GIT)?;
    let providers = validate(options)?;
    let names = providers.keys().cloned().collect();
    Ok((names, Some(Git::new(git, providers))))
}

#[expect(
    clippy::disallowed_methods,
    reason = "the file that the operator names"
)]
fn token(file: &str) -> Option<String> {
    let text = std::fs::read(file).ok()?;
    let token = std::str::from_utf8(&text).ok()?.trim();
    let valid = !token.is_empty() && token.bytes().all(|b| b.is_ascii_graphic());
    valid.then(|| token.to_owned())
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

fn git_on_path(path: &OsStr) -> Option<PathBuf> {
    if path.is_empty() {
        return None;
    }
    // Go LookPath rejects a relative first hit, even when a later
    // absolute entry also contains an executable.
    std::env::split_paths(path)
        .map(|dir| dir.join("git"))
        .find(|p| executable(p))
        .filter(|p| p.is_absolute())
}

fn validate(options: &[String]) -> Result<BTreeMap<String, Provider>, String> {
    let mut providers = BTreeMap::new();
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
        if providers.contains_key(name) {
            return Err(format!(
                "--code-connection names the connection {name} twice"
            ));
        }
        let token = match file {
            Some(file) => Some(token(file).ok_or_else(|| {
                format!("--code-connection cannot read an access token for the connection {name}")
            })?),
            None => None,
        };
        let base = base.trim_end_matches('/').to_owned();
        providers.insert(name.to_owned(), Provider { base, token });
    }
    Ok(providers)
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
    fn refusal(options: &[&str]) -> String {
        let options: Vec<_> = options.iter().map(|option| (*option).to_owned()).collect();
        validate(&options).err().unwrap_or_default()
    }
    #[test]
    fn names_and_precedence() {
        assert!(connections(&[]).unwrap().1.is_none());
        for bad in [
            "",
            "tides",
            "tides=",
            "=https://git.example.test",
            "bad name=https://repo",
            "123456789012345678901234567890123=https://repo",
        ] {
            assert_eq!(refusal(&[bad]), INVALID);
        }
        assert_eq!(
            refusal(&["a=https://repo", "a=http://[::1],"]),
            "--code-connection names the connection a twice"
        );
        let found = validate(&["a=https://repo//".into(), "A_.-1=https://repo".into()]).unwrap();
        let bases: Vec<_> = found
            .iter()
            .map(|(k, v)| (k.as_str(), v.base.as_str()))
            .collect();
        assert_eq!(bases, [("A_.-1", "https://repo"), ("a", "https://repo")]);
    }
    #[test]
    fn a_token_is_one_line_of_its_file() -> anyhow::Result<()> {
        use std::io::Write;
        let missing = "--code-connection cannot read an access token for the connection tides";
        assert_eq!(refusal(&["tides=https://repo,"]), missing);
        for (text, token) in [
            ("synthetic\n", Some("synthetic")),
            ("\n", None),
            ("a\nb", None),
        ] {
            let mut file = tempfile::NamedTempFile::new()?;
            file.write_all(text.as_bytes())?;
            let option = format!("tides=https://repo,{}", file.path().display());
            match token {
                None => assert_eq!(refusal(&[&option]), missing),
                Some(_) => {
                    let found = validate(&[option]).map_err(anyhow::Error::msg)?;
                    assert_eq!(found["tides"].token.as_deref(), token);
                }
            }
        }
        Ok(())
    }
    #[cfg(unix)]
    #[test]
    fn executable_must_be_available_without_launching_it() -> anyhow::Result<()> {
        let root = tempfile::tempdir()?;
        let path = root.path();
        assert!(git_on_path(path.as_os_str()).is_none());
        let file = tempfile::Builder::new()
            .prefix("git")
            .rand_bytes(0)
            .tempfile_in(path)?;
        assert!(git_on_path(path.as_os_str()).is_none());
        rustix::fs::fchmod(file.as_file(), rustix::fs::Mode::RWXU)?;
        assert!(git_on_path(path.as_os_str()).is_some());
        Ok(())
    }
}
