//! The reader against the HTTP backend of git itself.
#![expect(
    clippy::disallowed_types,
    reason = "a git server of the test on the loopback"
)]
use super::*;
use std::{
    io::{BufRead, BufReader, Write},
    net::{TcpListener, TcpStream},
};

const PASS: &str = "shell";

/// A git command of the owner of the repository. The answer is its output.
fn git(work: &Path, args: &[&str]) -> String {
    let mut command = Command::new("git");
    command.current_dir(work).args(args);
    for (name, value) in [
        ("GIT_CONFIG_GLOBAL", "/dev/null"),
        ("GIT_CONFIG_NOSYSTEM", "1"),
        ("GIT_AUTHOR_NAME", "Ama"),
        ("GIT_AUTHOR_EMAIL", "ama@example.test"),
        ("GIT_COMMITTER_NAME", "Ama"),
        ("GIT_COMMITTER_EMAIL", "ama@example.test"),
        ("GIT_AUTHOR_DATE", "2026-01-02T03:04:05+09:00"),
    ] {
        command.env(name, value);
    }
    let done = command.output().unwrap();
    assert!(done.status.success(), "{args:?}: {done:?}");
    String::from_utf8(done.stdout).unwrap().trim().to_owned()
}

/// Answer one request as a web server that runs the backend for the token.
fn answer(stream: TcpStream, backend: &Path, root: &Path) -> std::io::Result<()> {
    let mut reader = BufReader::new(&stream);
    let mut line = String::new();
    reader.read_line(&mut line)?;
    let mut words = line.split(' ');
    let (method, target) = (words.next().unwrap(), words.next().unwrap_or_default());
    let (path, query) = target.split_once('?').unwrap_or((target, ""));
    let mut headers = BTreeMap::new();
    loop {
        let mut line = String::new();
        reader.read_line(&mut line)?;
        let Some((name, value)) = line.split_once(": ") else {
            break;
        };
        headers.insert(name.to_ascii_lowercase(), value.trim().to_owned());
    }
    let header = |name: &str| headers.get(name).cloned().unwrap_or_default();
    let mut body = vec![0; header("content-length").parse().unwrap_or(0)];
    reader.read_exact(&mut body)?;
    let wanted = format!(
        "Basic {}",
        STANDARD.encode(format!("x-access-token:{PASS}"))
    );
    if header("authorization") != wanted {
        return (&stream).write_all(
            b"HTTP/1.1 401 No\r\nWWW-Authenticate: Basic\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
        );
    }
    let mut child = Command::new(backend)
        .env("GIT_PROJECT_ROOT", root)
        .env("GIT_HTTP_EXPORT_ALL", "1")
        .env("PATH_INFO", path)
        .env("QUERY_STRING", query)
        .env("REQUEST_METHOD", method)
        .env("CONTENT_TYPE", header("content-type"))
        .env("CONTENT_LENGTH", body.len().to_string())
        .env("HTTP_CONTENT_ENCODING", header("content-encoding"))
        .env("GIT_PROTOCOL", header("git-protocol"))
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .spawn()?;
    child.stdin.take().unwrap().write_all(&body)?;
    let out = child.wait_with_output()?.stdout;
    let status = match out.strip_prefix(b"Status: ") {
        Some(rest) => String::from_utf8_lossy(&rest[..3]).into_owned(),
        None => "200".into(),
    };
    (&stream).write_all(format!("HTTP/1.1 {status} X\r\nConnection: close\r\n").as_bytes())?;
    (&stream).write_all(&out)
}

#[test]
fn a_clone_is_at_its_commit_and_keeps_no_token() {
    let (root, work, copy) = (
        TempDir::new().unwrap(),
        TempDir::new().unwrap(),
        TempDir::new().unwrap(),
    );
    let (bare, work) = (root.path().join("tide/pools.git"), work.path());
    git(
        work,
        &["init", "-q", "--bare", "-b", "main", bare.to_str().unwrap()],
    );
    git(work, &["init", "-q", "-b", "main"]);
    git(work, &["remote", "add", "origin", bare.to_str().unwrap()]);
    fs::write(work.join("run.sh"), "one").unwrap();
    std::os::unix::fs::symlink("run.sh", work.join("start")).unwrap();
    git(work, &["add", "."]);
    git(work, &["commit", "-q", "-m", "First tide"]);
    git(work, &["tag", "-a", "v1", "-m", "release"]);
    let first = git(work, &["rev-parse", "HEAD"]);
    fs::write(work.join("run.sh"), "two").unwrap();
    git(
        work,
        &["commit", "-q", "-a", "-m", "Second tide\n\nHigher."],
    );
    let second = git(work, &["rev-parse", "HEAD"]);
    git(work, &["push", "-q", "origin", "main", "v1"]);

    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base = format!("http://{}", listener.local_addr().unwrap());
    let backend = Path::new(&git(work, &["--exec-path"])).join("git-http-backend");
    let served = root.path().to_owned();
    thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            let _ = answer(stream, &backend, &served);
        }
    });
    let provider = |token: Option<&str>| Provider {
        base: base.clone(),
        token: token.map(Into::into),
    };
    let reader = Git::new(
        "git".into(),
        BTreeMap::from([
            ("tides".into(), provider(Some(PASS))),
            ("closed".into(), provider(Some("other"))),
        ]),
    );
    let refs = reader.refs("tides", "tide/pools").unwrap();
    let wanted = [("refs/heads/main", &second), ("refs/tags/v1", &first)];
    assert!(refs.iter().map(|(name, id)| (name.as_str(), id)).eq(wanted));

    use ports::Repositories as _;
    for file in reader.clone_at("tides", "tide/pools", &first).unwrap() {
        let place = copy.path().join(&file.path);
        assert!(
            !file.data.windows(6).any(|part| part == b"xtraHe"),
            "{}",
            file.path
        );
        if file.directory {
            fs::create_dir(place).unwrap();
        } else if !file.link.is_empty() {
            std::os::unix::fs::symlink(file.link, place).unwrap();
        } else {
            fs::write(place, file.data).unwrap();
        }
    }
    let copied = |args: &[&str]| git(copy.path(), args);
    assert_eq!(copied(&["rev-parse", "HEAD"]), first);
    assert_eq!(copied(&["rev-parse", "origin/main"]), second);
    assert_eq!(copied(&["status", "--porcelain"]), "");
    assert_eq!(
        copied(&["remote", "get-url", "origin"]),
        format!("{base}/tide/pools.git")
    );

    for (connection, repository, commit) in [
        ("closed", "tide/pools", first.as_str()),
        ("other", "tide/pools", &first),
        ("tides", "tide/other", &first),
        ("tides", "tide/..", &first),
        ("tides", "tide/pools", "--upload-pack=x"),
        ("tides", "tide/pools", &"0".repeat(40)),
    ] {
        let reason = reader.clone_at(connection, repository, commit).unwrap_err();
        assert!(!reason.is_empty() && !reason.contains(PASS), "{reason}");
    }
}
