//! Versioned SSM key files for standalone AWS exercises.
use std::{
    io::{self, Error, ErrorKind},
    path::Path,
};
use tenka_sim_core::{Host, keys::private_file};
use tenka_sim_rules::keys;
fn invalid(message: &'static str) -> Error {
    Error::new(ErrorKind::InvalidData, message)
}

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
    for other in [token, state] {
        keys::ssm_path(&path, &absolute(other)?).map_err(invalid)?;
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
    use std::{fs, time::Duration};
    use tenka_sim_core::Task;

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
}
