//! Only the two durable settings in internal/aws/support_settings.go.
//! No client, credentials, or policy here. The owner serializes replay and updates.
use anyhow::{Context, Result, ensure};
use openssl::{
    rand::rand_bytes,
    sha::sha256,
    symm::{Cipher, decrypt_aead, encrypt_aead},
};
use rustix::fs::OFlags;
use serde_json::{Value, json};
use std::{
    fs,
    io::{Read, Write},
    os::unix::fs::{DirBuilderExt, OpenOptionsExt, PermissionsExt},
    path::{Path, PathBuf},
};

const MARK: &[u8] = b"TCSIM-SETTINGS-KEY-1\0";
const LIMIT: usize = 1 << 20;
const KEY: &str = "settings.key";

pub enum Setting {
    Shield,
    Parameter { region: String, input: Value },
}

impl Setting {
    fn identity(&self) -> Result<(&str, &str, &str)> {
        match self {
            Self::Shield => Ok(("shield", "us-east-1", "")),
            Self::Parameter { region, input } => {
                let name = input["Name"].as_str().context("missing SSM name")?;
                ensure!(
                    !name.is_empty()
                        && !region.is_empty()
                        && input["Value"].is_string()
                        && input.get("Overwrite").is_none(),
                    "expected a saved SSM parameter without Overwrite"
                );
                Ok(("ssm", region, name))
            }
        }
    }

    fn filename(&self) -> Result<String> {
        let (service, region, name) = self.identity()?;
        let digest = sha256(format!("{service}\0{region}\0{name}").as_bytes());
        let hex: String = digest.iter().map(|b| format!("{b:02x}")).collect();
        Ok(format!("{hex}.setting"))
    }

    fn encode(&self) -> Result<Vec<u8>> {
        let (service, region, name) = self.identity()?;
        let mut value = json!({"Service":service,"Region":region});
        if let Self::Parameter { input, .. } = self {
            value["Name"] = json!(name);
            value["Parameter"] = input.clone();
        }
        Ok(serde_json::to_vec(&value)?)
    }

    fn decode(data: &[u8]) -> Result<Self> {
        let v: Value = serde_json::from_slice(data)?;
        match v["Service"].as_str() {
            Some("shield") if v["Region"] == "us-east-1" && v.get("Name").is_none() => {
                Ok(Self::Shield)
            }
            Some("ssm") if v["Parameter"]["Name"] == v["Name"] => {
                let s = Self::Parameter {
                    region: v["Region"].as_str().context("missing region")?.into(),
                    input: v["Parameter"].clone(),
                };
                s.identity()?;
                Ok(s)
            }
            _ => anyhow::bail!("unknown saved setting"),
        }
    }
}

pub struct Store {
    dir: PathBuf,
    key: [u8; 32],
}

#[expect(
    clippy::disallowed_types,
    clippy::disallowed_methods,
    reason = "native owner-only AWS support files"
)]
fn private(path: &Path) -> Result<()> {
    fs::DirBuilder::new()
        .mode(0o700)
        .recursive(true)
        .create(path)?;
    let info = path.symlink_metadata()?;
    ensure!(
        info.is_dir() && info.permissions().mode() & 0o077 == 0,
        "--aws-support-dir must be private"
    );
    Ok(())
}

#[expect(
    clippy::disallowed_types,
    reason = "native bounded read without following setting symlinks"
)]
fn read(path: &Path) -> Result<Vec<u8>> {
    let f = fs::OpenOptions::new()
        .read(true)
        .custom_flags((OFlags::NOFOLLOW | OFlags::NONBLOCK).bits() as i32)
        .open(path)?;
    ensure!(f.metadata()?.is_file(), "expected regular setting file");
    let mut data = Vec::new();
    f.take((LIMIT + 1) as u64).read_to_end(&mut data)?;
    ensure!(data.len() <= LIMIT, "setting exceeds 1 MiB");
    Ok(data)
}

impl Store {
    #[expect(
        clippy::disallowed_methods,
        reason = "native support key initialization"
    )]
    pub fn open(root: &Path) -> Result<Self> {
        ensure!(root.is_absolute(), "--aws-support-dir must be absolute");
        private(root)?;
        let dir = root.join("settings");
        private(&dir)?;
        let path = root.join(KEY);
        if let Err(e) = path.symlink_metadata() {
            if e.kind() != std::io::ErrorKind::NotFound {
                return Err(e.into());
            }
            ensure!(
                !fs::read_dir(&dir)?
                    .collect::<Result<Vec<_>, _>>()?
                    .iter()
                    .any(|e| e.path().extension().is_some_and(|x| x == "setting")),
                "restore missing settings.key before restarting"
            );
            let mut key = [0; 32];
            rand_bytes(&mut key)?;
            let mut tmp = tempfile::NamedTempFile::new_in(root)?;
            tmp.write_all(MARK)?;
            tmp.write_all(&key)?;
            tmp.as_file().sync_all()?;
            tmp.persist_noclobber(&path)?;
        }
        let bytes = read(&path)?;
        let key = bytes
            .strip_prefix(MARK)
            .and_then(|s| s.try_into().ok())
            .context("invalid settings.key")?;
        Ok(Self { dir, key })
    }

    pub fn save(&self, setting: &Setting) -> Result<()> {
        let name = setting.filename()?;
        let plain = setting.encode()?;
        ensure!(plain.len() + 28 <= LIMIT, "setting exceeds 1 MiB");
        let mut nonce = [0; 12];
        let mut tag = [0; 16];
        rand_bytes(&mut nonce)?;
        let encrypted = encrypt_aead(
            Cipher::aes_256_gcm(),
            &self.key,
            Some(&nonce),
            name.as_bytes(),
            &plain,
            &mut tag,
        )?;
        let mut tmp = tempfile::NamedTempFile::new_in(&self.dir)?;
        tmp.write_all(&nonce)?;
        tmp.write_all(&encrypted)?;
        tmp.write_all(&tag)?;
        tmp.as_file().sync_all()?;
        tmp.persist(self.dir.join(name))?;
        Ok(())
    }

    #[expect(clippy::disallowed_methods, reason = "native setting deletion")]
    pub fn remove(&self, setting: &Setting) -> Result<()> {
        match fs::remove_file(self.dir.join(setting.filename()?)) {
            Err(e) if e.kind() != std::io::ErrorKind::NotFound => Err(e.into()),
            _ => Ok(()),
        }
    }

    // Authenticate the entire directory before offering any writes to a new process.
    #[expect(clippy::disallowed_methods, reason = "native setting enumeration")]
    pub fn load(&self) -> Result<Vec<Setting>> {
        let mut files = fs::read_dir(&self.dir)?.collect::<Result<Vec<_>, _>>()?;
        files.sort_by_key(|f| f.file_name());
        let mut result = Vec::new();
        for f in files {
            if !f.file_name().as_encoded_bytes().ends_with(b".setting") {
                continue;
            }
            let bytes = read(&f.path())?;
            ensure!(bytes.len() >= 28, "truncated setting");
            let (nonce, rest) = bytes.split_at(12);
            let (encrypted, tag) = rest.split_at(rest.len() - 16);
            let plain = decrypt_aead(
                Cipher::aes_256_gcm(),
                &self.key,
                Some(nonce),
                f.file_name().as_encoded_bytes(),
                encrypted,
                tag,
            )
            .context(
                "cannot open saved setting. Restore settings.key and the original setting file",
            )?;
            let s = Setting::decode(&plain)?;
            ensure!(
                s.filename()?.as_bytes() == f.file_name().as_encoded_bytes(),
                "inconsistent saved setting"
            );
            result.push(s);
        }
        Ok(result)
    }
}

/// Responses from the existing local adapter. For an existing parameter the
/// adapter reads back its value, never overwriting the emulator's copy.
pub enum Reply {
    Created,
    ExistingSubscription,
    ExistingParameter(String),
    Refused,
    Retry,
    Offline,
}

pub struct Replay {
    store: Store,
    pending: Vec<Setting>,
    pub refused: Vec<Setting>,
}

impl Replay {
    pub fn begin(store: Store, delegated: impl Fn(&str) -> bool) -> Result<Self> {
        let mut pending = Vec::new();
        for s in store.load()? {
            if delegated(s.identity()?.0) {
                pending.push(s)
            }
        }
        Ok(Self {
            store,
            pending,
            refused: Vec::new(),
        })
    }

    /// An accepted change during a late retry supersedes the startup snapshot.
    pub fn changed(&mut self, setting: &Setting, deleted: bool) -> Result<()> {
        let id = setting.identity()?;
        let persisted = if deleted {
            self.store.remove(setting)
        } else {
            self.store.save(setting)
        };
        // An accepted SSM write supersedes the old value even if its local
        // copy cannot be saved. Failed deletions still need the old record.
        if persisted.is_ok() || (!deleted && matches!(setting, Setting::Parameter { .. })) {
            for records in [&mut self.pending, &mut self.refused] {
                records.retain(|s| s.identity().ok() != Some(id));
            }
        }
        persisted
    }

    /// Call once per retry interval, under the same serialization as updates.
    /// Only offer records still owed. A disconnected backend stops this pass.
    pub async fn attempt(&mut self, mut create: impl AsyncFnMut(&Setting) -> Reply) -> bool {
        let mut i = 0;
        while i < self.pending.len() {
            let s = &self.pending[i];
            let response = tokio::time::timeout(std::time::Duration::from_secs(10), create(s))
                .await
                .unwrap_or(Reply::Offline);
            let accepted = match response {
                Reply::Created => true,
                Reply::ExistingSubscription => matches!(s, Setting::Shield),
                Reply::ExistingParameter(v) => {
                    matches!(s,Setting::Parameter{input,..} if input["Value"]==v)
                }
                Reply::Refused => false,
                Reply::Retry => {
                    i += 1;
                    continue;
                }
                Reply::Offline => break,
            };
            let done = self.pending.remove(i);
            if !accepted {
                self.refused.push(done);
            }
        }
        self.pending.is_empty()
    }
}
