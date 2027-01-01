//! Files of the operator that are read at the start.
use std::{
    fs,
    io::{self, Read},
    path::Path,
};
use tenka_simulator::schema::AssetsFile;

const LIMIT: u64 = 1 << 20;
const FILE: &str = "CodeCatalyst fixture must be a regular file of at most 1 MiB";

/// The bytes of `--codecatalyst-fixture`. The service checks the fields.
pub fn codecatalyst(option: Option<&str>) -> Result<Option<Vec<u8>>, String> {
    operator_file(option, FILE)
}

/// The bytes of a file that an option names. `refusal` tells what it must be.
pub fn operator_file(option: Option<&str>, refusal: &str) -> Result<Option<Vec<u8>>, String> {
    let Some(name) = option.filter(|name| !name.is_empty()) else {
        return Ok(None);
    };
    read(name).map(Some).map_err(|reason| match reason {
        Unread::Content(error) => error.to_string(),
        _ => refusal.into(),
    })
}

/// The user and the assets of `--data-studio-assets-file`. The reason of a
/// refusal is told, because nothing else shows what is wrong in the file.
pub fn data_studio(option: Option<&str>) -> Result<Option<AssetsFile>, String> {
    let Some(name) = option.filter(|name| !name.is_empty()) else {
        return Ok(None);
    };
    read(name)
        .map_err(|reason| match reason {
            Unread::Metadata(error) => format!("lstat {name}: {}", cause(&error)),
            Unread::Irregular => "it must be a regular file, not a link or device".into(),
            Unread::Large => format!("it is larger than {LIMIT} bytes"),
            Unread::Content(error) => format!("open {name}: {}", cause(&error)),
        })
        .and_then(|data| AssetsFile::parse(&data))
        .map(Some)
        .map_err(|reason| format!("Data Studio assets file: {reason}"))
}

/// The words of the system without the number, in lower case.
fn cause(error: &io::Error) -> String {
    let text = error.to_string();
    let text = text.split(" (os error ").next().unwrap_or_default();
    let mut letters = text.chars();
    letters
        .next()
        .map(|first| first.to_lowercase().chain(letters).collect())
        .unwrap_or_default()
}

enum Unread {
    Metadata(io::Error),
    Irregular,
    Large,
    Content(io::Error),
}

#[expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "native operator file"
)]
fn read(name: &str) -> Result<Vec<u8>, Unread> {
    let path = Path::new(name);
    let metadata = fs::symlink_metadata(path).map_err(Unread::Metadata)?;
    if !metadata.is_file() {
        return Err(Unread::Irregular);
    }
    if metadata.len() > LIMIT {
        return Err(Unread::Large);
    }
    let mut data = Vec::new();
    fs::File::open(path)
        .and_then(|file| file.take(LIMIT + 1).read_to_end(&mut data))
        .map_err(Unread::Content)?;
    if data.len() as u64 > LIMIT {
        return Err(Unread::Large);
    }
    Ok(data)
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
        let missing = dir.join("missing.json");
        assert_eq!(read(&missing).unwrap_err(), FILE);
        let studio = |path: &Path| data_studio(path.to_str()).unwrap_err();
        for (path, reason) in [
            (
                &file,
                "user must be the email address of a Data Studio user".into(),
            ),
            (
                &dir,
                "it must be a regular file, not a link or device".into(),
            ),
            (
                &missing,
                format!("lstat {}: no such file or directory", missing.display()),
            ),
        ] {
            assert_eq!(studio(path), format!("Data Studio assets file: {reason}"));
        }
        #[cfg(unix)]
        {
            let link = dir.join("link.json");
            std::os::unix::fs::symlink(&file, &link).unwrap();
            assert_eq!(read(&link).unwrap_err(), FILE);
        }
        fs::write(&file, vec![b' '; LIMIT as usize + 1]).unwrap();
        assert_eq!(read(&file).unwrap_err(), FILE);
        assert_eq!(
            studio(&file),
            "Data Studio assets file: it is larger than 1048576 bytes"
        );
        fs::remove_dir_all(&dir).unwrap();
    }
}
