//! Pure checks on the typed, pinned manifest. Host names use Go's spellings.
use super::*;
use serde::Serialize;
use std::env::consts;

#[derive(Default, Clone, Debug, Eq, PartialEq, Serialize)]
pub struct File {
    pub path: String,
    pub size: i64,
    pub sha256: String,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub executable: bool,
}

#[derive(Default, Clone, Debug, Eq, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Manifest {
    pub os: String,
    pub arch: String,
    pub archive_sha256: String,
    pub files: Vec<File>,
}

fn digest(value: &str) -> bool {
    value.len() == 64 && value.bytes().all(|c| matches!(c, b'0'..=b'9'|b'a'..=b'f'))
}

fn relative(name: &str) -> bool {
    !name.contains(['\\', ':', '\0']) && name.split('/').all(|s| !matches!(s, "" | "." | ".."))
}

pub(super) const OS: &str = if cfg!(target_os = "macos") {
    "darwin"
} else {
    consts::OS
};
pub(super) const ARCH: &str = if cfg!(target_arch = "aarch64") {
    "arm64"
} else if cfg!(target_arch = "x86_64") {
    "amd64"
} else if cfg!(target_arch = "x86") {
    "386"
} else {
    consts::ARCH
};

impl Manifest {
    pub(super) fn validate(&self) -> Result<BTreeMap<String, File>> {
        ensure!(
            self.os == OS && self.arch == ARCH,
            "guest bundle host platform mismatch"
        );
        ensure!(
            digest(&self.archive_sha256) && (1..=MAX_FILES).contains(&self.files.len()),
            "invalid guest bundle manifest"
        );
        let mut left = MAX_BYTES;
        let mut files = BTreeMap::new();
        for file in &self.files {
            ensure!(
                relative(&file.path) && (0..=left).contains(&file.size) && digest(&file.sha256),
                "invalid guest bundle file"
            );
            ensure!(
                files.insert(file.path.clone(), file.clone()).is_none(),
                "duplicate guest bundle file"
            );
            left -= file.size;
        }
        for path in files.keys() {
            let prefix = format!("{path}/");
            let mut successors = files.range(prefix.clone()..);
            ensure!(
                successors
                    .next()
                    .is_none_or(|(name, _)| !name.starts_with(&prefix)),
                "guest bundle file/directory conflict"
            );
        }
        Ok(files)
    }
}

// Go decodes JSON objects in input order. Null leaves scalars unchanged,
// and a repeated slice starts at index zero, reusing existing elements.
use serde::de::{Deserialize, Deserializer, Error, MapAccess, Visitor};
use std::fmt;

fn member(key: &str) -> String {
    key.replace('ſ', "s").replace('K', "k").to_ascii_lowercase()
}

#[derive(Default)]
struct Fields {
    path: Option<String>,
    sha256: Option<String>,
    executable: Option<bool>,
    size: Option<i64>,
}

fn scalar<'de, T: Deserialize<'de>, A: MapAccess<'de>>(
    map: &mut A,
    field: &mut Option<T>,
) -> Result<(), A::Error> {
    if let Some(v) = map.next_value()? {
        *field = Some(v);
    }
    Ok(())
}

impl<'de> Visitor<'de> for Fields {
    type Value = Self;
    fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
        f.write_str("guest file object")
    }
    fn visit_map<A: MapAccess<'de>>(mut self, mut map: A) -> Result<Self, A::Error> {
        while let Some(k) = map.next_key::<String>()? {
            match member(&k).as_str() {
                "path" => scalar(&mut map, &mut self.path)?,
                "size" => {
                    // Go int64 accepts -0, but not decimal or exponent notation.
                    // Parsing the token directly avoids a floating-point round trip.
                    if let Some(raw) =
                        map.next_value::<Option<Box<serde_json::value::RawValue>>>()?
                    {
                        self.size = Some(raw.get().parse().map_err(A::Error::custom)?);
                    }
                }
                "executable" => scalar(&mut map, &mut self.executable)?,
                "sha256" => scalar(&mut map, &mut self.sha256)?,
                _ => return Err(A::Error::custom("unknown guest file field")),
            }
        }
        Ok(self)
    }
}
impl<'de> Deserialize<'de> for Fields {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        d.deserialize_map(Self::default())
    }
}

impl<'de> Visitor<'de> for Manifest {
    type Value = Self;
    fn expecting(&self, f: &mut fmt::Formatter) -> fmt::Result {
        f.write_str("guest manifest object")
    }
    fn visit_map<A: MapAccess<'de>>(mut self, mut map: A) -> Result<Self, A::Error> {
        let mut length = 0;
        while let Some(k) = map.next_key::<String>()? {
            let field = match member(&k).as_str() {
                "os" => &mut self.os,
                "arch" => &mut self.arch,
                "archivesha256" => &mut self.archive_sha256,
                "files" => {
                    let entries = map
                        .next_value::<Option<Vec<Option<Fields>>>>()?
                        .unwrap_or_default();
                    if entries.is_empty() {
                        self.files = Vec::new();
                    }
                    length = entries.len();
                    if length > self.files.len() {
                        self.files.resize_with(length, File::default);
                    }
                    for (file, patch) in self.files.iter_mut().zip(entries) {
                        let Some(p) = patch else { continue };
                        if let Some(v) = p.path {
                            file.path = v;
                        }
                        if let Some(v) = p.size {
                            file.size = v;
                        }
                        if let Some(v) = p.sha256 {
                            file.sha256 = v;
                        }
                        if let Some(v) = p.executable {
                            file.executable = v;
                        }
                    }
                    continue;
                }
                _ => return Err(A::Error::custom("unknown guest manifest field")),
            };
            if let Some(value) = map.next_value()? {
                *field = value;
            }
        }
        self.files.truncate(length);
        Ok(self)
    }
}
impl<'de> Deserialize<'de> for Manifest {
    fn deserialize<D: Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
        d.deserialize_map(Self::default())
    }
}
