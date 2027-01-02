//! Operator JSON that fills an empty team database once at start.
use std::{fs, io::Read, path::Path};

const LIMIT: u64 = 1 << 20;
const FILE: &str = "CodeCatalyst fixture must be a regular file of at most 1 MiB";
const LEDGER_KEY: &str =
    "Universal Ledger operator key file: it must be a regular file of at most 1024 bytes";

/// The bytes of `--codecatalyst-fixture`. The service checks the fields.
pub fn codecatalyst(option: Option<&str>) -> Result<Option<Vec<u8>>, String> {
    operator_file(option, FILE)
}

/// The bytes of `--universal-ledger-operator-key-file`. The service checks the key.
pub fn ledger_key(option: Option<&str>) -> Result<Option<Vec<u8>>, String> {
    bounded_file(option, 1 << 10, LEDGER_KEY)
}

/// The bytes of a file that an option names. `refusal` tells what it must be.
pub fn operator_file(option: Option<&str>, refusal: &str) -> Result<Option<Vec<u8>>, String> {
    bounded_file(option, LIMIT, refusal)
}

#[expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native operator file"
)]
fn bounded_file(
    option: Option<&str>,
    limit: u64,
    refusal: &str,
) -> Result<Option<Vec<u8>>, String> {
    let Some(name) = option.filter(|name| !name.is_empty()) else {
        return Ok(None);
    };
    let path = Path::new(name);
    let regular = fs::symlink_metadata(path).is_ok_and(|m| m.is_file() && m.len() <= limit);
    if !regular {
        return Err(refusal.into());
    }
    let mut data = Vec::new();
    fs::File::open(path)
        .and_then(|file| file.take(limit + 1).read_to_end(&mut data))
        .map_err(|error| error.to_string())?;
    if data.len() as u64 > limit {
        return Err(refusal.into());
    }
    Ok(Some(data))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    #[expect(clippy::disallowed_methods, reason = "files of this test")]
    fn only_a_small_regular_file_is_read() {
        let dir = std::env::temp_dir().join(format!("tcsim-fixture-{}", std::process::id()));
        fs::create_dir_all(&dir).unwrap();
        let file = dir.join("spaces.json");
        fs::write(&file, b"{}").unwrap();
        let read = |path: &Path| codecatalyst(path.to_str());
        assert_eq!(read(&file).unwrap().as_deref(), Some(b"{}".as_slice()));
        assert_eq!(codecatalyst(None).unwrap(), None);
        assert_eq!(read(&dir).unwrap_err(), FILE);
        assert_eq!(read(&dir.join("missing.json")).unwrap_err(), FILE);
        #[cfg(unix)]
        {
            let link = dir.join("link.json");
            std::os::unix::fs::symlink(&file, &link).unwrap();
            assert_eq!(read(&link).unwrap_err(), FILE);
        }
        fs::write(&file, vec![b' '; LIMIT as usize + 1]).unwrap();
        assert_eq!(read(&file).unwrap_err(), FILE);
        fs::remove_dir_all(&dir).unwrap();
    }
}
