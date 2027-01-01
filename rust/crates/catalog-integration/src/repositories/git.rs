//! Repositories read with the git command of the operator, without the
//! configuration of the operator.
#![expect(
    clippy::disallowed_methods,
    reason = "a native adapter that runs git in a directory of its own"
)]
use super::{Commit, Repositories, Result, Unread};
use base64::{Engine, engine::general_purpose::STANDARD};
use regex::Regex;
use std::{
    collections::BTreeMap,
    ffi::OsString,
    fs,
    io::{Read, Seek},
    path::{Path, PathBuf},
    process::{Command, Stdio},
    sync::{
        LazyLock,
        atomic::{AtomicBool, Ordering},
    },
    thread,
    time::{Duration, Instant},
};
use tempfile::TempDir;
use tenka_sim_catalog_compute::codebuild::ports::{self, File};
use time::{OffsetDateTime, format_description::well_known::Rfc3339};

// Simulator limits of one repository, in bytes.
const MAX_ARCHIVE: u64 = 256 << 20;
const MAX_CLONE: u64 = 1 << 30;
const MAX_OUTPUT: u64 = 16 << 20;
const MAX_REASON: u64 = 4 << 10;
const LIST: Duration = Duration::from_secs(60);
const WORK: Duration = Duration::from_secs(5 * 60);

#[cfg(unix)]
const NOWHERE: &str = "/dev/null";
#[cfg(not(unix))]
const NOWHERE: &str = "NUL";

/// A provider, and the access token for it when its repositories need one.
pub struct Provider {
    /// Without a slash at its end.
    pub base: String,
    pub token: Option<String>,
}

pub struct Git {
    program: PathBuf,
    connections: BTreeMap<String, Provider>,
    stopped: AtomicBool,
}

fn refused<T>(reason: impl Into<String>) -> Result<T> {
    Err(Unread::Refused(reason.into()))
}

fn failed(error: impl std::fmt::Display) -> Unread {
    Unread::Failed(error.to_string())
}

fn late<T>() -> Result<T> {
    refused("The repository did not answer in time.")
}

fn commit_id(text: &str) -> bool {
    text.len() == 40 && text.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

/// The last line that git wrote about a failure.
fn reason(text: &str) -> String {
    text.lines()
        .rev()
        .map(str::trim)
        .find(|line| {
            ["fatal: ", "error: ", "remote: "]
                .iter()
                .any(|start| line.starts_with(start))
        })
        .map_or_else(
            || "git gave no reason".into(),
            |line| line.replace(|c: char| c < ' ', " "),
        )
}

fn beginning(mut file: impl Read + Seek, limit: u64) -> Result<Vec<u8>> {
    let mut text = Vec::new();
    file.rewind().map_err(failed)?;
    file.take(limit).read_to_end(&mut text).map_err(failed)?;
    Ok(text)
}

/// One directory for the reads of one commit.
struct Place<'a> {
    git: &'a Git,
    provider: &'a Provider,
    address: String,
    dir: TempDir,
    until: Instant,
}

impl Place<'_> {
    fn run<const N: usize>(&self, args: [&str; N]) -> Result<Vec<u8>> {
        self.git
            .run(self.provider, self.dir.path(), self.until, &args)
    }
}

impl Git {
    pub fn new(program: PathBuf, connections: BTreeMap<String, Provider>) -> Self {
        Self {
            program,
            connections,
            stopped: AtomicBool::new(false),
        }
    }

    fn command(&self, provider: &Provider) -> Command {
        let mut settings = vec![
            ("http.followRedirects".to_owned(), "false".to_owned()),
            ("credential.helper".into(), String::new()),
            ("core.hooksPath".into(), NOWHERE.into()),
            ("core.autocrlf".into(), "false".into()),
            ("core.symlinks".into(), "true".into()),
            ("protocol.allow".into(), "never".into()),
            ("protocol.https.allow".into(), "always".into()),
            ("protocol.http.allow".into(), "always".into()),
            ("gc.auto".into(), "0".into()),
            ("advice.detachedHead".into(), "false".into()),
        ];
        if let Some(token) = &provider.token {
            let basic = STANDARD.encode(format!("x-access-token:{token}"));
            settings.push((
                format!("http.{}/.extraHeader", provider.base),
                format!("Authorization: Basic {basic}"),
            ));
        }
        let mut command = Command::new(&self.program);
        for (name, _) in std::env::vars_os() {
            let own = name.to_string_lossy();
            if own.starts_with("GIT_") && !own.starts_with("GIT_SSL_") {
                command.env_remove(&name);
            }
        }
        // The token reaches git in its environment, which other users of the
        // computer cannot read.
        command
            .env("GIT_CONFIG_NOSYSTEM", "1")
            .env("GIT_CONFIG_GLOBAL", NOWHERE)
            .env("GIT_TERMINAL_PROMPT", "0")
            .env("GIT_LFS_SKIP_SMUDGE", "1")
            .env("LC_ALL", "C")
            .env("GIT_CONFIG_COUNT", settings.len().to_string());
        for (i, (key, value)) in settings.into_iter().enumerate() {
            command
                .env(format!("GIT_CONFIG_KEY_{i}"), key)
                .env(format!("GIT_CONFIG_VALUE_{i}"), value);
        }
        command
    }

    /// Run git until it ends, its time is over or this process ends. Files
    /// take the output, so a full pipe never stops git.
    fn run(
        &self,
        provider: &Provider,
        dir: &Path,
        until: Instant,
        args: &[&str],
    ) -> Result<Vec<u8>> {
        let out = tempfile::tempfile().map_err(failed)?;
        let problem = tempfile::tempfile().map_err(failed)?;
        let mut child = self
            .command(provider)
            .args(args)
            .current_dir(dir)
            .stdin(Stdio::null())
            .stdout(out.try_clone().map_err(failed)?)
            .stderr(problem.try_clone().map_err(failed)?)
            .spawn()
            .map_err(failed)?;
        let status = loop {
            if let Some(status) = child.try_wait().map_err(failed)? {
                break status;
            }
            let long = out.metadata().map_err(failed)?.len() > MAX_OUTPUT;
            if long || self.stopped.load(Ordering::Acquire) || Instant::now() >= until {
                // It can have ended meanwhile, which changes nothing here.
                let _ = child.kill();
                child.wait().map_err(failed)?;
                if long {
                    break std::process::ExitStatus::default();
                }
                return late();
            }
            thread::sleep(Duration::from_millis(10));
        };
        if !status.success() {
            let problem = beginning(problem, MAX_REASON)?;
            return refused(format!(
                "The repository could not be read: {}",
                reason(&String::from_utf8_lossy(&problem))
            ));
        }
        let out = beginning(out, MAX_OUTPUT + 1)?;
        if out.len() as u64 > MAX_OUTPUT {
            return refused("The answer of the repository is larger than the simulator limit.");
        }
        Ok(out)
    }

    fn open(&self, connection: &str, repository: &str) -> Result<(&Provider, String)> {
        static NAME: LazyLock<Regex> = LazyLock::new(|| {
            Regex::new(r"^[A-Za-z0-9][A-Za-z0-9-]{0,99}/[A-Za-z0-9_.-]{1,100}$")
                .expect("constant pattern")
        });
        let Some(provider) = self.connections.get(connection) else {
            return refused(format!(
                "The simulator was started without --code-connection for the connection {connection}."
            ));
        };
        if !NAME.is_match(repository) || repository.ends_with("/..") || repository.ends_with("/.") {
            return refused(format!(
                "The repository ID {repository:?} is not <owner>/<repository>."
            ));
        }
        Ok((provider, format!("{}/{repository}.git", provider.base)))
    }

    fn place(&self, connection: &str, repository: &str, commit: &str) -> Result<Place<'_>> {
        let (provider, address) = self.open(connection, repository)?;
        if !commit_id(commit) {
            return refused(format!("The commit ID {commit:?} is not a full commit ID."));
        }
        Ok(Place {
            git: self,
            provider,
            address,
            dir: tempfile::Builder::new()
                .prefix("tenka-repository-")
                .tempdir()
                .map_err(failed)?,
            until: Instant::now() + WORK,
        })
    }
}

/// Text in which one U+FFFD stands for each run of other bytes.
fn valid_text(bytes: &[u8]) -> String {
    let mut text = String::new();
    let mut replaced = false;
    for chunk in bytes.utf8_chunks() {
        if !chunk.valid().is_empty() {
            text.push_str(chunk.valid());
            replaced = false;
        }
        if !chunk.invalid().is_empty() && !std::mem::replace(&mut replaced, true) {
            text.push(char::REPLACEMENT_CHARACTER);
        }
    }
    text
}

impl Repositories for Git {
    fn connected(&self, connection: &str, provider: &str) -> bool {
        provider == "GitHub" && self.connections.contains_key(connection)
    }

    fn refs(&self, connection: &str, repository: &str) -> Result<BTreeMap<String, String>> {
        let (provider, address) = self.open(connection, repository)?;
        let args = ["ls-remote", "--heads", "--tags", "--", &address];
        let out = self.run(
            provider,
            &std::env::temp_dir(),
            Instant::now() + LIST,
            &args,
        )?;
        let (mut refs, mut peeled) = (BTreeMap::new(), BTreeMap::new());
        for line in String::from_utf8_lossy(&out).split_terminator('\n') {
            let Some((id, name)) = line.split_once('\t').filter(|(id, _)| commit_id(id)) else {
                return refused("The repository gave an invalid list of branches and tags.");
            };
            // An annotated tag is an object of its own, which names the commit.
            match name.strip_suffix("^{}") {
                Some(tag) => peeled.insert(tag.to_owned(), id.to_owned()),
                None => refs.insert(name.to_owned(), id.to_owned()),
            };
        }
        refs.extend(peeled);
        Ok(refs)
    }

    fn commit(
        &self,
        connection: &str,
        repository: &str,
        commit: &str,
        archive: bool,
    ) -> Result<Commit> {
        let place = self.place(connection, repository, commit)?;
        place.run(["init", "--quiet", "--bare"])?;
        place.run([
            "fetch",
            "--quiet",
            "--depth=1",
            "--no-tags",
            "--",
            &place.address,
            commit,
        ])?;
        let text = place.run(["show", "--no-patch", "--format=%aI%n%B", commit])?;
        let end = text.iter().position(|b| *b == b'\n').unwrap_or(text.len());
        let (date, message) = text.split_at(end);
        let authored = std::str::from_utf8(date)
            .ok()
            .and_then(|date| OffsetDateTime::parse(date, &Rfc3339).ok());
        let Some(authored) = authored else {
            return refused(format!("The commit {commit} has an invalid date."));
        };
        let message = valid_text(message.strip_prefix(b"\n").unwrap_or(message));
        let mut found = Commit {
            authored,
            message: message.trim_end_matches('\n').into(),
            archive: Vec::new(),
        };
        if archive {
            place.run(["archive", "--format=zip", "--output=source.zip", commit])?;
            let file = place.dir.path().join("source.zip");
            if fs::metadata(&file).map_or(true, |data| data.len() > MAX_ARCHIVE) {
                return refused(format!(
                    "The archive of the repository is larger than the simulator limit of {} MiB.",
                    MAX_ARCHIVE >> 20
                ));
            }
            found.archive = fs::read(file).map_err(failed)?;
        }
        Ok(found)
    }

    fn stop(&self) {
        self.stopped.store(true, Ordering::Release);
    }
}

impl Git {
    /// A full clone at a commit, with paths below its top.
    fn full_clone(&self, connection: &str, repository: &str, commit: &str) -> Result<Vec<File>> {
        let place = self.place(connection, repository, commit)?;
        let top = place.dir.path().join("clone");
        place.run([
            "clone",
            "--quiet",
            "--no-checkout",
            "--template=",
            "--",
            &place.address,
            "clone",
        ])?;
        place.run(["-C", "clone", "checkout", "--quiet", "--detach", commit])?;
        let mut walk = Walk {
            place: &place,
            files: Vec::new(),
            total: 0,
        };
        walk.directory(&top, "")?;
        Ok(walk.files)
    }
}

impl ports::Repositories for Git {
    fn clone_at(
        &self,
        connection: &str,
        repository: &str,
        commit: &str,
    ) -> std::result::Result<Vec<File>, String> {
        self.full_clone(connection, repository, commit)
            .map_err(|unread| match unread {
                Unread::Refused(reason) | Unread::Failed(reason) => reason,
            })
    }
}

/// The files of a clone in the order of their names.
struct Walk<'a> {
    place: &'a Place<'a>,
    files: Vec<File>,
    total: u64,
}

impl Walk<'_> {
    fn directory(&mut self, from: &Path, below: &str) -> Result<()> {
        let mut names = fs::read_dir(from)
            .map_err(failed)?
            .map(|entry| Ok(entry?.file_name()))
            .collect::<std::io::Result<Vec<OsString>>>()
            .map_err(failed)?;
        names.sort();
        for name in names {
            let stopped = self.place.git.stopped.load(Ordering::Acquire);
            if stopped || Instant::now() >= self.place.until {
                return late();
            }
            let place = from.join(&name);
            let data = fs::symlink_metadata(&place).map_err(failed)?;
            let mut file = File {
                path: format!("{below}{}", name.to_string_lossy()),
                directory: data.is_dir(),
                mode: permissions(&data) | 0o600,
                link: String::new(),
                data: Vec::new(),
            };
            if file.directory {
                file.mode |= 0o700;
                let below = format!("{}/", file.path);
                self.files.push(file);
                self.directory(&place, &below)?;
                continue;
            }
            if data.is_symlink() {
                let target = fs::read_link(&place).map_err(failed)?;
                file.link = target.to_string_lossy().into_owned();
            } else if data.is_file() {
                self.total += data.len();
                if self.total > MAX_CLONE {
                    return refused(
                        "The clone of the repository is larger than the simulator limit of 1 GiB.",
                    );
                }
                file.data = fs::read(&place).map_err(failed)?;
            } else {
                return refused("The repository has a file that is neither regular nor a link.");
            }
            self.files.push(file);
        }
        Ok(())
    }
}

#[cfg(unix)]
fn permissions(data: &fs::Metadata) -> u32 {
    use std::os::unix::fs::MetadataExt;
    data.mode() & 0o777
}
#[cfg(not(unix))]
fn permissions(_: &fs::Metadata) -> u32 {
    0o666
}

#[cfg(all(test, unix))]
mod tests;
