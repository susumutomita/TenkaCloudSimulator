#![allow(
    clippy::disallowed_methods,
    reason = "private temporary image fixtures for the local preflight command"
)]
use super::{
    cli,
    verify::{self, verify},
};
use sha2::{Digest, Sha256, Sha512};
use std::{
    fs,
    io::{self, Write},
    os::unix::fs::{PermissionsExt, symlink},
    path::Path,
};

fn header() -> [u8; 512] {
    let mut b = [0; 512];
    b[..4].copy_from_slice(b"QFI\xfb");
    for (at, n) in [(4, 3u32), (20, 9), (28, 4096), (96, 4), (100, 104)] {
        b[at..at + 4].copy_from_slice(&n.to_be_bytes());
    }
    b
}

struct FailedOutput;
impl Write for FailedOutput {
    fn write(&mut self, _: &[u8]) -> io::Result<usize> {
        Err(io::Error::other("test output unavailable"))
    }
    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

fn check_output(receipt: &verify::Receipt, data: &[u8]) {
    let (mut out, mut err) = (vec![], vec![]);
    assert_eq!(cli::write_result(&mut out, &mut err, receipt), 0);
    assert!(err.is_empty());
    let digest = Sha256::digest(data);
    let expected = format!(
        "{{\"result\":\"pinned-arm-image-preflight-pass\",\"copySha256\":\"{digest:x}\",\"copyRemoved\":true,\"battleReady\":false}}\n"
    );
    assert_eq!(out, expected.as_bytes());
    assert_eq!(cli::write_result(&mut FailedOutput, &mut err, receipt), 1);
    assert_eq!(err, b"test output unavailable\n");
}

#[test]
fn copy_pin_admission_and_cleanup() {
    let tmp = tempfile::tempdir().unwrap();
    let root = tmp.path().canonicalize().unwrap();
    let path = root.join("original");
    let scratch = root.join("scratch");
    fs::create_dir(&scratch).unwrap();
    for case in 0..3 {
        let mut bytes = header();
        if case == 2 {
            bytes[8] = 1;
        }
        fs::write(&path, bytes).unwrap();
        let mut digest = format!("{:x}", Sha512::digest(bytes));
        if case == 1 {
            digest = "0".repeat(128);
        }
        let result = verify(&path, &scratch, 512, &digest);
        if case == 0 {
            check_output(&result.unwrap(), &bytes);
            assert!(verify::official(&path, &scratch).is_err());
        } else {
            let err = result.err().unwrap();
            assert_eq!(
                err.to_string(),
                if case == 1 {
                    "official original pin mismatch"
                } else {
                    "unqualified HVF launch plan"
                }
            );
        }
        assert_eq!(fs::read_dir(&scratch).unwrap().count(), 0);
        assert_eq!(fs::read(&path).unwrap(), bytes);
    }
}

#[test]
fn no_copy_before_open_and_stat() {
    let tmp = tempfile::tempdir().unwrap();
    let root = tmp.path().canonicalize().unwrap();
    let path = root.join("original");
    let alias = root.join("alias");
    let fifo = root.join("fifo");
    fs::write(&path, header()).unwrap();
    symlink(&path, &alias).unwrap();
    use rustix::fs::{CWD, Mode, mkfifoat};
    mkfifoat(CWD, &fifo, Mode::RUSR | Mode::WUSR).unwrap();
    for input in [
        Path::new(""),
        &root.join("missing"),
        &alias,
        &root,
        &path,
        &root.join("./original"),
    ] {
        assert!(verify::official(input, &root).is_err());
    }
    assert_eq!(
        verify::official(&fifo, &root).err().unwrap().to_string(),
        "unexpected original type/size"
    );
    if !rustix::process::geteuid().is_root() {
        fs::set_permissions(&path, fs::Permissions::from_mode(0o0)).unwrap();
        let err = verify(&path, &root, 512, "").err().unwrap();
        fs::set_permissions(&path, fs::Permissions::from_mode(0o600)).unwrap();
        assert_eq!(err.kind(), io::ErrorKind::PermissionDenied);
    }
    assert_eq!(fs::read_dir(&root).unwrap().count(), 3);
    assert_eq!(fs::read(&path).unwrap(), header());
}

#[test]
fn wrong_scratch_fails_without_mutation() {
    let tmp = tempfile::tempdir().unwrap();
    let root = tmp.path().canonicalize().unwrap();
    let path = root.join("original");
    let bytes = header();
    fs::write(&path, bytes).unwrap();
    let pin = format!("{:x}", Sha512::digest(bytes));
    for (parent, kind) in [
        (&path, io::ErrorKind::NotADirectory),
        (&root.join("missing"), io::ErrorKind::NotFound),
    ] {
        assert_eq!(verify(&path, parent, 512, &pin).err().unwrap().kind(), kind);
    }
    assert_eq!(fs::read_dir(&root).unwrap().count(), 1);
    assert_eq!(fs::read(&path).unwrap(), bytes);
}

#[test]
fn cli_codes_and_diagnostics() {
    for (args, status, line) in [
        (vec![], 1, "original and scratch are required"),
        (vec!["-h"], 0, "Usage of guesthvf-preflight:"),
        (vec!["--help"], 0, "Usage of guesthvf-preflight:"),
        (
            vec!["--unknown"],
            2,
            "flag provided but not defined: -unknown",
        ),
        (vec!["-original"], 2, "flag needs an argument: -original"),
        (vec!["--scratch"], 2, "flag needs an argument: -scratch"),
        (vec!["---bad"], 2, "bad flag syntax: ---bad"),
        (vec!["--", "extra"], 2, "unexpected positional arguments"),
        (vec!["extra"], 2, "unexpected positional arguments"),
        (
            vec!["--original=missing", "-scratch", "missing"],
            1,
            "original must be canonical and not symlinked",
        ),
        (
            vec![
                "--original=missing",
                "-original=",
                "-scratch",
                "missing",
                "--",
            ],
            1,
            "original and scratch are required",
        ),
    ] {
        let (mut out, mut err) = (vec![], vec![]);
        assert_eq!(
            cli::run(args.into_iter().map(Into::into), &mut out, &mut err),
            status
        );
        assert!(out.is_empty());
        let msg = String::from_utf8(err).unwrap();
        assert_eq!(msg.lines().next(), Some(line));
        if status == 0 {
            assert!(msg.contains("canonical pinned original image"));
        }
    }
}

#[test]
fn relative_scratch_requires_an_absolute_link_and_checks_pin_first() {
    // A relative scratch argument can only be exercised under the current
    // directory. Use one owned temporary tree and never change the process cwd.
    let tmp = tempfile::tempdir_in(".").unwrap();
    let root = tmp.path().canonicalize().unwrap();
    let relative = Path::new(tmp.path().file_name().unwrap());
    let path = root.join("original");
    let bytes = header();
    fs::write(&path, bytes).unwrap();
    let pin = format!("{:x}", Sha512::digest(bytes));
    let scratch = root.join("scratch");
    fs::create_dir(&scratch).unwrap();
    symlink("scratch", root.join("relative")).unwrap();
    symlink(&scratch, root.join("absolute")).unwrap();
    symlink("absolute", root.join("nested")).unwrap();
    for name in ["scratch", "relative"] {
        let dir = relative.join(name);
        assert_eq!(
            verify(&path, &dir, 512, "wrong").err().unwrap().to_string(),
            "official original pin mismatch"
        );
        assert_eq!(
            verify(&path, &dir, 512, &pin).err().unwrap().to_string(),
            "unqualified HVF launch plan"
        );
    }
    for name in ["absolute", "nested"] {
        verify(&path, &relative.join(name), 512, &pin).unwrap();
    }
    assert_eq!(fs::read_dir(&scratch).unwrap().count(), 0);
    assert_eq!(fs::read(&path).unwrap(), bytes);
}
