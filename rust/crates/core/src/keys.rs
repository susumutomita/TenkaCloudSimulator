//! Native operator and SSM files. Read a bounded number of bytes and
//! recheck the opened descriptor rather than relying on path metadata.
use crate::{Host, id};
#[cfg(unix)]
use std::os::unix::fs::{OpenOptionsExt, PermissionsExt};
use std::{
    io::{self, Error, ErrorKind, Read, Write},
    path::Path,
};

fn invalid(message: &'static str) -> Error {
    Error::new(ErrorKind::InvalidData, message)
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native state-key I/O"
)]
fn private_file(
    path: &Path,
    sizes: std::ops::RangeInclusive<usize>,
    message: &'static str,
    remove_failed_write: bool,
    generate: impl FnOnce() -> io::Result<Vec<u8>>,
) -> io::Result<Vec<u8>> {
    use std::fs::OpenOptions;
    match path.symlink_metadata() {
        Err(e) if e.kind() == ErrorKind::NotFound => {
            // A failed entropy source must not leave an empty file.
            let data = generate()?;
            let mut create = OpenOptions::new();
            create.write(true).create_new(true);
            #[cfg(unix)]
            create.mode(0o600);
            // Both Go callers propagate O_EXCL failures. A file that
            // appeared during generation belongs to the other creator.
            let mut file = create.open(path)?;
            if let Err(err) = file.write_all(&data).and_then(|()| file.sync_all()) {
                drop(file);
                // cmd/simulator/local_sdk.go removes incomplete SSM
                // keys. The Go operator-token path leaves the file.
                if remove_failed_write && let Err(cleanup) = std::fs::remove_file(path) {
                    return Err(Error::new(err.kind(), format!("{err}\n{cleanup}")));
                }
                return Err(err);
            }
            return Ok(data);
        }
        Err(e) => return Err(e),
        Ok(meta) if !meta.is_file() => return Err(invalid(message)),
        Ok(_) => {}
    }
    let mut read = OpenOptions::new();
    read.read(true);
    #[cfg(unix)]
    read.custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK);
    let file = read.open(path)?;
    let meta = file.metadata()?;
    if !meta.is_file() || meta.len() > *sizes.end() as u64 || meta.len() < *sizes.start() as u64 {
        return Err(invalid(message));
    }
    #[cfg(unix)]
    if meta.permissions().mode() & 0o077 != 0 {
        return Err(invalid(message));
    }
    let mut bytes = Vec::new();
    file.take(*sizes.end() as u64 + 1).read_to_end(&mut bytes)?;
    if !sizes.contains(&bytes.len()) {
        return Err(invalid(message));
    }
    Ok(bytes)
}

pub fn operator_token(path: &Path, host: &dyn Host) -> io::Result<String> {
    let bytes = private_file(
        path,
        0..=512,
        "token file must be a regular private file (0600) of at most 512 bytes",
        false,
        || {
            let mut text = id::random_hex::<32>(host).map_err(Error::other)?;
            text.push('\n');
            Ok(text.into_bytes())
        },
    )?;
    let token = std::str::from_utf8(&bytes)
        .map_err(|_| invalid("invalid operator token file"))?
        .trim();
    if !(32..=256).contains(&token.len()) {
        return Err(invalid("invalid operator token file length"));
    }
    Ok(token.to_owned())
}

#[cfg(feature = "aws")]
pub fn ssm_key(path: &Path, token: &Path, state: &Path, host: &dyn Host) -> io::Result<[u8; 32]> {
    // Match filepath.Abs, including lexical cleanup for not-yet-created paths.
    fn absolute(path: &Path) -> io::Result<std::path::PathBuf> {
        use std::path::Component;
        let mut clean = std::env::current_dir()?;
        for part in path.components() {
            match part {
                Component::ParentDir => {
                    clean.pop();
                }
                Component::CurDir => {}
                _ => clean.push(part),
            }
        }
        Ok(clean)
    }
    let path = absolute(path)?;
    if path == absolute(token)? || path == absolute(state)? {
        return Err(invalid("use a dedicated SSM key file"));
    }
    const PREFIX: &[u8] = b"TCSIM-SSM-KEY-1\0";
    const SIZE: usize = PREFIX.len() + 32;
    let data = private_file(
        &path,
        SIZE..=SIZE,
        "SSM key must be a private regular simulator key file",
        true,
        || {
            let mut data = vec![0; SIZE];
            data[..PREFIX.len()].copy_from_slice(PREFIX);
            host.random(&mut data[PREFIX.len()..])
                .map_err(Error::other)?;
            Ok(data)
        },
    )?;
    data.strip_prefix(PREFIX)
        .and_then(|key| key.try_into().ok())
        .ok_or_else(|| invalid("invalid SSM key file"))
}

#[cfg(test)]
#[allow(
    clippy::disallowed_methods,
    reason = "native key file permission and byte checks"
)]
mod tests {
    use super::*;
    use crate::{Task, clock};
    use std::{fs, time::Duration};

    struct Fixture(Option<u8>);
    impl Host for Fixture {
        fn unix_millis(&self) -> i64 {
            -100
        }
        fn elapsed(&self) -> Duration {
            unreachable!()
        }
        fn random(&self, bytes: &mut [u8]) -> Result<(), String> {
            bytes.fill(self.0.ok_or("entropy unavailable")?);
            Ok(())
        }
        fn sleep(&self, _: Duration) -> Task {
            unreachable!()
        }
        fn spawn(&self, _: Task) {
            unreachable!()
        }
        fn log(&self, _: &str) {
            unreachable!()
        }
    }

    #[test]
    fn concurrent_creation_does_not_adopt_or_overwrite_the_winner() -> io::Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("operator");
        let error = private_file(&path, 0..=512, "invalid", false, || {
            // This callback runs between the metadata check and create_new.
            operator_token(&path, &Fixture(Some(1)))?;
            Ok(vec![2; 64])
        })
        .unwrap_err();
        assert_eq!(error.kind(), ErrorKind::AlreadyExists);
        assert_eq!(operator_token(&path, &Fixture(None))?, "01".repeat(32));
        Ok(())
    }

    #[test]
    fn token_creation_reuse_and_input_limits() -> io::Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("operator");
        assert!(operator_token(&path, &Fixture(None)).is_err());
        assert!(!path.exists());
        let token = operator_token(&path, &Fixture(Some(10)))?;
        assert_eq!(token, "0a".repeat(32));
        assert_eq!(fs::read(&path)?, format!("{token}\n").as_bytes());
        assert_eq!(operator_token(&path, &Fixture(None))?, token);
        for len in [31, 32, 256, 257] {
            fs::write(&path, "x".repeat(len))?;
            assert_eq!(
                operator_token(&path, &Fixture(None)).is_ok(),
                (32..=256).contains(&len)
            );
        }
        fs::write(&path, format!("{token:512}"))?;
        assert_eq!(operator_token(&path, &Fixture(None))?, token);
        fs::write(&path, format!("{token:513}"))?;
        assert!(operator_token(&path, &Fixture(None)).is_err());
        Ok(())
    }

    #[cfg(unix)]
    #[test]
    fn files_are_private_and_links_are_not_followed() -> io::Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("operator");
        let link = dir.path().join("link");
        let host = Fixture(Some(1));
        operator_token(&path, &host)?;
        assert_eq!(fs::metadata(&path)?.permissions().mode() & 0o777, 0o600);
        std::os::unix::fs::symlink(&path, &link)?;
        assert!(operator_token(&link, &host).is_err());
        fs::set_permissions(&path, fs::Permissions::from_mode(0o640))?;
        assert!(operator_token(&path, &host).is_err());
        Ok(())
    }

    #[cfg(feature = "aws")]
    #[test]
    fn ssm_requires_a_dedicated_versioned_binary_key() -> io::Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("key");
        let token = dir.path().join("token");
        let state = dir.path().join("db");
        let host = Fixture(Some(255));
        assert!(ssm_key(&dir.path().join("foo/../token"), &token, &state, &host).is_err());
        assert!(!token.exists());
        assert!(ssm_key(&state, &token, &state, &host).is_err());
        let bytes = ssm_key(&path, &token, &state, &host)?;
        assert_eq!(bytes, [255; 32]);
        assert_eq!(
            fs::read(&path)?,
            [b"TCSIM-SSM-KEY-1\0".as_slice(), &bytes].concat()
        );
        assert_eq!(ssm_key(&path, &token, &state, &Fixture(None))?, bytes);
        fs::write(&path, [0; 48])?;
        assert!(ssm_key(&path, &token, &state, &host).is_err());
        Ok(())
    }

    #[test]
    fn host_controls_timestamp_and_id_bytes() {
        let host = Fixture(Some(255));
        assert_eq!(clock::timestamp(&host).unwrap(), "1969-12-31T23:59:59.9Z");
        assert_eq!(id::random_text(&host).unwrap(), "7".repeat(26));
    }
}
