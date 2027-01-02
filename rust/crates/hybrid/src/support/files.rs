//! Each setting in an encrypted file. The key is in the same private directory. It
//! protects a copy of the files without the key.
#![expect(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "the private directory of a native simulator"
)]
use super::setting::Setting;
use anyhow::{Context, Result, bail, ensure};
use openssl::{
    rand::rand_bytes,
    symm::{Cipher, decrypt_aead, encrypt_aead},
};
use std::{
    collections::BTreeMap,
    fs,
    io::{ErrorKind, Write},
    path::{Path, PathBuf},
};

const KEY_FILE: &str = "settings.key";
const KEY_MARK: &[u8] = b"TCSIM-SETTINGS-KEY-1\0";
const SUFFIX: &str = ".setting";
const FILE_LIMIT: u64 = 1 << 20;
const NONCE: usize = 12;
const TAG: usize = 16;

pub struct SettingFiles {
    directory: PathBuf,
    key: [u8; 32],
}

/// Creates a directory that only its owner can read, or takes the one of an
/// earlier start.
pub fn private_directory(path: &Path) -> std::io::Result<()> {
    let mut builder = fs::DirBuilder::new();
    builder.recursive(true);
    #[cfg(unix)]
    std::os::unix::fs::DirBuilderExt::mode(&mut builder, 0o700);
    builder.create(path)
}

/// Whether only the owner can read this directory.
pub fn is_private(path: &Path) -> bool {
    let Ok(about) = fs::metadata(path) else {
        return false;
    };
    #[cfg(unix)]
    if std::os::unix::fs::PermissionsExt::mode(&about.permissions()) & 0o077 != 0 {
        return false;
    }
    about.is_dir()
}

/// Leaves the old content or the new one, even if the process ends.
pub fn replace_file(path: &Path, data: &[u8]) -> std::io::Result<()> {
    let mut part = path.as_os_str().to_owned();
    part.push(".part");
    let part = PathBuf::from(part);
    let mut options = fs::OpenOptions::new();
    options.write(true).create(true).truncate(true);
    #[cfg(unix)]
    std::os::unix::fs::OpenOptionsExt::mode(&mut options, 0o600);
    options.open(&part)?.write_all(data)?;
    fs::rename(part, path)
}

fn read_key(path: &Path) -> Result<[u8; 32]> {
    let data = match fs::read(path) {
        Err(error) if error.kind() == ErrorKind::NotFound => {
            let mut data = [KEY_MARK, &[0; 32]].concat();
            rand_bytes(&mut data[KEY_MARK.len()..])?;
            replace_file(path, &data).context("--aws-support-dir")?;
            data
        }
        read => read.context("--aws-support-dir")?,
    };
    data.strip_prefix(KEY_MARK)
        .and_then(|key| key.try_into().ok())
        .with_context(|| format!("--aws-support-dir has a damaged {KEY_FILE}"))
}

impl SettingFiles {
    pub fn open(support: &Path) -> Result<Self> {
        let key = read_key(&support.join(KEY_FILE))?;
        let directory = support.join("settings");
        private_directory(&directory).context("--aws-support-dir")?;
        Ok(Self { directory, key })
    }

    pub fn write(&self, setting: &Setting) -> Result<()> {
        let data = serde_json::to_vec(setting)?;
        let name = setting.id() + SUFFIX;
        let (mut nonce, mut tag) = ([0; NONCE], [0; TAG]);
        rand_bytes(&mut nonce)?;
        let cipher = Cipher::aes_256_gcm();
        let hidden = encrypt_aead(
            cipher,
            &self.key,
            Some(&nonce),
            name.as_bytes(),
            &data,
            &mut tag,
        )?;
        let sealed = [&nonce[..], &hidden, &tag].concat();
        // `read` would refuse the file.
        ensure!(sealed.len() as u64 <= FILE_LIMIT, "it is larger than 1 MiB");
        Ok(replace_file(&self.directory.join(name), &sealed)?)
    }

    pub fn remove(&self, setting: &Setting) -> Result<()> {
        match fs::remove_file(self.directory.join(setting.id() + SUFFIX)) {
            Err(error) if error.kind() != ErrorKind::NotFound => Err(error.into()),
            _ => Ok(()),
        }
    }

    fn unseal(&self, path: &Path, name: &str) -> Option<Setting> {
        let about = fs::symlink_metadata(path).ok()?;
        if !about.is_file() || about.len() > FILE_LIMIT {
            return None;
        }
        let sealed = fs::read(path).ok()?;
        let (nonce, rest) = sealed.split_at_checked(NONCE)?;
        let (hidden, tag) = rest.split_at_checked(rest.len().checked_sub(TAG)?)?;
        let cipher = Cipher::aes_256_gcm();
        let data = decrypt_aead(cipher, &self.key, Some(nonce), name.as_bytes(), hidden, tag);
        let setting: Setting = serde_json::from_slice(&data.ok()?).ok()?;
        (setting.id() + SUFFIX == name).then_some(setting)
    }

    /// Every setting by its ID. One that cannot be read stops the start: a value
    /// that somebody has set must not disappear unnoticed.
    pub fn read(&self) -> Result<BTreeMap<String, Setting>> {
        let mut settings = BTreeMap::new();
        for entry in fs::read_dir(&self.directory)? {
            let entry = entry?;
            let name = entry.file_name().to_string_lossy().into_owned();
            if !name.ends_with(SUFFIX) {
                continue;
            }
            let Some(setting) = self.unseal(&entry.path(), &name) else {
                bail!(
                    "--aws-support-dir has a setting that {KEY_FILE} does not open: settings/{name}. Restore the key, or delete the file and set the value again"
                );
            };
            settings.insert(setting.id(), setting);
        }
        Ok(settings)
    }
}
