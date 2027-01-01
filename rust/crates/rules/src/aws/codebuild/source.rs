//! The source of a build: its location, the file that holds the buildspec and
//! the entries that an archive may have.
use alloc::{
    collections::{BTreeMap, BTreeSet},
    string::String,
};

/// Bounds of a ZIP archive and of what it holds.
#[derive(Clone, Copy, Debug)]
pub struct Limits {
    pub archive: usize,
    pub expanded: u64,
    pub files: usize,
}
pub const WORKER: Limits = Limits {
    archive: 16 << 20,
    expanded: 64 << 20,
    files: 8192,
};

pub const MALFORMED: &str = "source must be a bounded ZIP of unambiguous regular files";
pub const MISSING: &str = "source or buildspec is missing";

/// A relative path in its shortest form, as io/fs defines it.
pub fn valid_path(path: &str) -> bool {
    path == "." || !path.is_empty() && path.split('/').all(|name| !matches!(name, "" | "." | ".."))
}

/// A location `bucket/key` that the simulator supports.
pub fn location(location: &str) -> bool {
    let Some((bucket, key)) = location.split_once('/') else {
        return false;
    };
    let low = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    let ends = |text: &str| low(text.as_bytes()[0]) && low(text.as_bytes()[text.len() - 1]);
    (3..=63).contains(&bucket.len())
        && ends(bucket)
        && bucket.bytes().all(|b| low(b) || matches!(b, b'.' | b'-'))
        && !bucket.contains("..")
        && (1..=1024).contains(&key.len())
        && key
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'/' | b'-'))
        && valid_path(location)
}

/// The file of the source that a buildspec setting names, or none if the
/// setting is the buildspec itself.
pub fn spec_file(spec: &str) -> Option<&str> {
    if spec.is_empty() {
        return Some("buildspec.yml");
    }
    (!spec.contains(['\n', '\r'])
        && valid_path(spec)
        && (spec.ends_with(".yml") || spec.ends_with(".yaml")))
    .then_some(spec)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Kind {
    File,
    Directory,
    Other,
}

/// The entries of one archive so far. Every entry is refused that two readers
/// could place differently.
#[derive(Debug, Default)]
pub struct Entries {
    pub files: BTreeMap<String, u64>,
    directories: BTreeSet<String>,
    seen: BTreeSet<String>,
    total: u64,
}

impl Entries {
    /// Admit an entry before its data is read. Returns its name without the
    /// slash of a directory.
    pub fn admit<'a>(
        &mut self,
        name: &'a str,
        kind: Kind,
        size: u64,
        limits: &Limits,
    ) -> Option<&'a str> {
        let name = name.strip_suffix('/').unwrap_or(name);
        if !valid_path(name)
            || name == "."
            || name.contains(['\\', ':', '\0'])
            || name.len() > 1024
            || size > limits.expanded - self.total
            || name.matches('/').count() > 64
            || !self.seen.insert(name.into())
        {
            return None;
        }
        for (at, _) in name.match_indices('/') {
            if self.files.contains_key(&name[..at]) {
                return None;
            }
            self.directories.insert(name[..at].into());
        }
        match kind {
            Kind::Directory if size == 0 => {
                self.directories.insert(name.into());
            }
            Kind::File if !self.directories.contains(name) => {
                self.total += size;
                self.files.insert(name.into(), size);
            }
            _ => return None,
        }
        Some(name)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn an_archive_has_one_reading() {
        let limits = Limits {
            archive: 0,
            expanded: 10,
            files: 9,
        };
        let mut entries = Entries::default();
        let mut admit = |name, kind, size| entries.admit(name, kind, size, &limits).is_some();
        assert!(admit("src/", Kind::Directory, 0));
        assert!(admit("src/a", Kind::File, 6));
        for (name, kind, size) in [
            ("src/a", Kind::File, 0),
            ("src/a/b", Kind::File, 0),
            ("src", Kind::File, 0),
            ("link", Kind::Other, 0),
            ("../a", Kind::File, 0),
            ("a\\b", Kind::File, 0),
            ("big", Kind::File, 5),
            ("dir/", Kind::Directory, 1),
        ] {
            assert!(!admit(name, kind, size), "{name}");
        }
        assert!(admit("rest", Kind::File, 4));
        assert!(location("tides/a/b.zip") && !location("tides/../b") && !location("ti/x"));
        assert!(!location("ti..des/x") && !location("Tides/x") && !location("tides/"));
        assert_eq!(spec_file("ci/b.yaml"), Some("ci/b.yaml"));
        assert_eq!(
            (spec_file(""), spec_file("version: 0.2\n")),
            (Some("buildspec.yml"), None)
        );
    }
}
