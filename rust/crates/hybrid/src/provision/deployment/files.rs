//! The files that a deployment uploads, and the objects that it removes.
use super::{
    Alive, BucketDeployment, MAX_DEPLOYMENT, MAX_KEY, MAX_NAME, fault,
    markers::{replace_markers, too_large},
    path::{base, inside, moves},
    refuse,
};
use crate::provision::{
    error::{Result, new_fault},
    zip::{Archive, Entry},
};
use std::collections::{BTreeMap, BTreeSet};

/// The content of each file by its name.
type Files = BTreeMap<String, Vec<u8>>;

/// Calls `visit` for each item until the work has to end.
pub fn each<I: IntoIterator>(
    alive: Alive,
    items: I,
    mut visit: impl FnMut(I::Item) -> Result,
) -> Result {
    items.into_iter().try_for_each(|item| {
        alive()?;
        visit(item)
    })
}

/// Ends the name of the file to which the function writes a text with replaced markers
/// first.
const REPLACING: &str = ".new";

fn sources<T>(kind: &'static str) -> Result<T> {
    refuse("SourceObjectKeys", kind)
}

/// Whether the function could write a file or a folder with this name. That matters for
/// the ones that it does not upload, too.
fn check_length(name: &str, longest: usize) -> Result {
    if name.len() > MAX_KEY || name.split('/').any(|part| part.len() > longest) {
        return sources(
            "a file has a name that is longer than 255 bytes, 251 in a source with markers, or a path that is longer than 1024 bytes",
        );
    }
    Ok(())
}

/// The name of an entry if the function reads it as this module does. Python takes a name
/// without the flag for UTF-8 as code page 437. It ends a name before a NUL, and prefers
/// another name in an extra field.
fn exact_name(file: &Entry) -> Option<&str> {
    const IN_UTF8: u16 = 0x800;
    const ANOTHER_NAME: u16 = 0x7075;
    let mut extra = file.extra.as_slice();
    while let [a, b, c, d, rest @ ..] = extra {
        let length = usize::from(u16::from_le_bytes([*c, *d]));
        if u16::from_le_bytes([*a, *b]) == ANOTHER_NAME {
            return None;
        }
        extra = rest.get(length..)?;
    }
    let known = file.name.is_ascii() || file.flags & IN_UTF8 != 0;
    let name = str::from_utf8(&file.name).ok()?;
    (known && !name.contains('\0')).then_some(name)
}

/// The directory of all sources.
#[derive(Default)]
struct Directory {
    files: Files,
    folders: BTreeSet<String>,
}

impl Directory {
    /// Records the folders of an entry. It reports false if a path would be both a file
    /// and a folder.
    fn claim(&mut self, name: &str, is_folder: bool) -> bool {
        let mut rest = Some(name);
        if !is_folder {
            if self.folders.contains(name) {
                return false;
            }
            rest = above(name);
        }
        while let Some(name) = rest.filter(|name| !self.folders.contains(*name)) {
            if self.files.contains_key(name) {
                return false;
            }
            self.folders.insert(name.to_owned());
            rest = above(name);
        }
        true
    }
}

fn above(name: &str) -> Option<&str> {
    name.rsplit_once('/').map(|(above, _)| above)
}

impl BucketDeployment {
    /// The files to upload by their name below the prefix. `sources` holds one object for
    /// each source. The work fails soon after `alive` does.
    pub fn files(&self, alive: Alive, sources: &[impl AsRef<[u8]>]) -> Result<Files> {
        self.files_within(alive, sources, MAX_DEPLOYMENT)
    }

    /// Does what the function does with one directory for all sources: it extracts a
    /// source, then replaces the markers in the files of that source.
    pub(super) fn files_within(
        &self,
        alive: Alive,
        objects: &[impl AsRef<[u8]>],
        mut budget: u64,
    ) -> Result<Files> {
        let mut directory = Directory::default();
        for (at, source) in objects.iter().enumerate() {
            let source = source.as_ref();
            if !self.extract {
                let name = base(self.source_object_keys.get(at).map_or("", String::as_str));
                check_length(name, MAX_NAME)?;
                directory.files.insert(name.into(), source.into());
                continue;
            }
            let archive = Archive::new(source)
                .map_err(|_| fault("SourceObjectKeys", "a source is not a zip file"))?;
            let markers = self.markers(alive, at)?;
            let marked = !markers.is_empty();
            let mut names = Vec::new();
            each(alive, &archive.files, |file| {
                let entry = directory.extract(&archive, file, marked, budget)?;
                if let Some((name, content)) = entry {
                    budget -= content.len() as u64;
                    directory.files.insert(name.clone(), content);
                    names.push(name);
                }
                Ok(())
            })?;
            if !marked {
                continue;
            }
            each(alive, &names, |name| {
                let taken = format!("{name}{REPLACING}");
                if directory.files.contains_key(&taken) || directory.folders.contains(&taken) {
                    return sources::<()>(
                        "a source with markers has a file whose name with .new exists too",
                    );
                }
                if let Some(content) = directory.files.get_mut(name) {
                    budget += content.len() as u64;
                    *content = replace_markers(alive, content, &markers, budget)?;
                    budget -= content.len() as u64;
                }
                Ok(())
            })?;
        }
        let filter = self.filter(alive)?;
        let mut left = Files::new();
        each(alive, directory.files, |(name, content)| {
            if filter.selects(&name)? {
                left.insert(name, content);
            }
            Ok(())
        })?;
        Ok(left)
    }

    /// The keys of the objects that the deployment removes from its destination. An empty
    /// object whose key ends with a slash stands for a folder and stays, so every object
    /// needs a size.
    pub fn stale(&self, alive: Alive, objects: &[Object], files: &Files) -> Result<Vec<String>> {
        let filter = self.filter(alive)?;
        let mut stale = Vec::new();
        if !self.prune {
            return Ok(stale);
        }
        let prefix = self.prefix();
        each(alive, objects, |object| {
            let digits = object.size.bytes().all(|byte| byte.is_ascii_digit());
            let Ok(size) = object
                .size
                .parse::<i64>()
                .map_err(drop)
                .and_then(|size| digits.then_some(size).ok_or(()))
            else {
                return Err(new_fault(
                    "s3:ListBucket",
                    "DestinationBucketName",
                    "the list has an object without a valid size",
                )
                .into());
            };
            let Some(name) = object.key.strip_prefix(&prefix) else {
                return Ok(());
            };
            let is_folder = size == 0 && object.key.ends_with('/');
            if !files.contains_key(name) && !is_folder && filter.selects(name)? {
                stale.push(object.key.clone());
            }
            Ok(())
        })?;
        Ok(stale)
    }
}

impl Directory {
    /// Reads a file of an archive. There is none for a folder.
    fn extract(
        &mut self,
        archive: &Archive,
        file: &Entry,
        marked: bool,
        budget: u64,
    ) -> Result<Option<(String, Vec<u8>)>> {
        let Some(original) = exact_name(file) else {
            return sources(
                "a source has a name that is not ASCII and not marked as UTF-8, or that is stated twice",
            );
        };
        let (name, is_folder) = (inside(original), original.ends_with('/'));
        if name.is_empty() {
            return if is_folder {
                Ok(None)
            } else {
                sources("a file in a source has no name")
            };
        }
        let longest = MAX_NAME - if marked { REPLACING.len() } else { 0 };
        check_length(&name, longest)?;
        if !self.claim(&name, is_folder) {
            return sources("the sources have a file and a folder with the same path");
        }
        // The function looks for the markers under the original name.
        if marked && moves(original) {
            return sources("a source with markers has a path that changes on extraction");
        }
        if is_folder {
            return Ok(None);
        }
        match archive.read(file, budget) {
            Ok(Some(content)) => Ok(Some((name, content))),
            Ok(None) => too_large(),
            Err(_) => sources("a file in a source cannot be read"),
        }
    }
}

/// One entry in the list of a bucket. Each field is the text of the list, so a missing size
/// is not a size of zero.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Object {
    pub key: String,
    pub size: String,
    pub last_modified: String,
}
