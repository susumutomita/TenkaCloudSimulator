//! The files of the AWS Emulator that name its authority and its operator.
use crate::sign::Signer;
use anyhow::{Context, Result, bail, ensure};
use std::{io::Read, path::Path};

const LIMIT: u64 = 64 << 10;

pub struct Keys {
    pub port: u16,
    pub authority: Vec<u8>,
    pub signer: Signer,
}

pub fn read(directory: &Path) -> Result<Keys> {
    let name = directory.file_name().and_then(|name| name.to_str());
    let port = name
        .and_then(|name| {
            name.parse::<u16>()
                .ok()
                .filter(|port| *port != 0 && port.to_string() == name)
        })
        .filter(|_| directory.is_absolute())
        .context("--aws-emulator-dir must be an absolute AWS Emulator port directory")?;
    let authority = file(directory, "ca.pem", false)?;
    let credentials = file(directory, "emulator_credentials", true)?;
    Ok(Keys {
        port,
        authority,
        signer: signer(&String::from_utf8_lossy(&credentials))?,
    })
}

#[expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "reads the private files of a native emulator"
)]
fn file(directory: &Path, name: &str, private: bool) -> Result<Vec<u8>> {
    const WRONG: &str = "expected a local AWS Emulator CA and private emulator_credentials";
    let path = directory.join(name);
    let named = std::fs::symlink_metadata(&path).ok().context(WRONG)?;
    ensure!(named.is_file() && named.len() <= LIMIT, WRONG);
    let mut options = std::fs::OpenOptions::new();
    options.read(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::{MetadataExt, PermissionsExt};
        ensure!(!private || named.permissions().mode() & 0o077 == 0, WRONG);
        let opened = options
            .open(&path)
            .context("cannot open local AWS Emulator input")?;
        let now = opened.metadata()?;
        ensure!(
            (now.dev(), now.ino(), now.mode()) == (named.dev(), named.ino(), named.mode()),
            "AWS Emulator configuration changed during startup"
        );
        bounded(opened)
    }
    #[cfg(not(unix))]
    {
        let _ = private;
        bounded(options.open(&path)?)
    }
}

fn bounded(file: impl Read) -> Result<Vec<u8>> {
    let mut data = Vec::new();
    file.take(LIMIT + 1)
        .read_to_end(&mut data)
        .context("invalid local AWS Emulator input")?;
    ensure!(
        data.len() as u64 <= LIMIT,
        "invalid local AWS Emulator input"
    );
    Ok(data)
}

fn signer(text: &str) -> Result<Signer> {
    const WRONG: &str = "expected the AWS Emulator generated default profile";
    let (mut profile, mut key, mut secret) = (false, "", "");
    for line in text.lines().map(str::trim) {
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        if !profile && line == "[default]" {
            profile = true;
            continue;
        }
        let Some((name, value)) = line.split_once('=').filter(|_| profile) else {
            bail!(WRONG);
        };
        let value = value.trim();
        let place = match name.trim() {
            "aws_access_key_id" => &mut key,
            "aws_secret_access_key" => &mut secret,
            _ => bail!(WRONG),
        };
        ensure!(
            place.is_empty()
                && (8..=256).contains(&value.len())
                && !value.contains(char::is_whitespace),
            WRONG
        );
        *place = value;
    }
    ensure!(
        !key.is_empty()
            && !secret.is_empty()
            && !key.contains(['/', ',', '='])
            && !key.starts_with("TCSIM"),
        WRONG
    );
    Ok(Signer {
        key: key.into(),
        secret: secret.into(),
        token: String::new(),
    })
}

#[test]
fn only_the_generated_profile_names_an_operator() {
    let good = "# made by the emulator\n[default]\naws_access_key_id = LOCALKEY\naws_secret_access_key = long-enough\n";
    assert_eq!(signer(good).unwrap().key, "LOCALKEY");
    for wrong in [
        "",
        "[other]\n",
        "aws_access_key_id = LOCALKEY\n",
        "[default]\naws_access_key_id = TCSIMOPERATOR\naws_secret_access_key = long-enough\n",
        "[default]\naws_access_key_id = LOCALKEY\naws_access_key_id = LOCALKEY\n",
        "[default]\naws_access_key_id = LOCALKEY\nregion = us-east-1\n",
    ] {
        assert!(signer(wrong).is_err(), "{wrong}");
    }
}
