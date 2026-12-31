// Adapted from susumutomita/TenkaCloud rust/crates/python at bacfbfc8b3ece00f6ef2f75e6d1525bbd7053cd8 (Apache-2.0).
// Changed to use TenkaCloudSimulator's stream protocol and read-only ZIP assets.
//! The files that a function sees. None of them can be changed, and none is a file of this machine.

use std::collections::{BTreeMap, BTreeSet};
#[cfg(not(target_family = "wasm"))]
use std::io::{Cursor, Read};
use std::sync::Arc;

#[cfg(not(target_family = "wasm"))]
use anyhow::{Context, Result};

/// By the path without its first `/`; a directory has no content.
#[derive(Default, Clone)]
pub(crate) struct Tree(BTreeMap<String, Option<Arc<[u8]>>>);

impl Tree {
    pub fn insert(&mut self, path: &str, content: impl Into<Arc<[u8]>>) {
        for (at, _) in path.match_indices('/') {
            self.0.entry(path[..at].to_owned()).or_default();
        }
        self.0.insert(path.to_owned(), Some(content.into()));
    }
    pub fn directory(&mut self, path: &str) {
        self.0.insert(path.to_owned(), None);
    }
    /// The archive is always the embedded standard library, never user input.
    #[cfg(not(target_family = "wasm"))]
    pub fn library(archive: &[u8]) -> Result<Self> {
        let mut tree = Self::default();
        tree.directory("python/lib/python3.12/lib-dynload");
        let mut zip = zip::ZipArchive::new(Cursor::new(archive))?;
        for n in 0..zip.len() {
            let mut file = zip.by_index(n)?;
            let path = file.enclosed_name().context("invalid library path")?;
            let path = path
                .to_str()
                .context("invalid library name")?
                .replace('\\', "/");
            if file.is_dir() {
                continue;
            }
            let mut data = Vec::new();
            file.read_to_end(&mut data)?;
            tree.insert(&format!("python/lib/python3.12/{path}"), data);
        }
        Ok(tree)
    }
}

pub(crate) enum Node {
    Directory,
    File(Arc<[u8]>),
}

/// The library that all functions share, and one function's own files.
pub(crate) struct Files(pub [Arc<Tree>; 2]);

impl Files {
    pub fn find(&self, path: &str) -> Option<Node> {
        let found = self.0.iter().find_map(|tree| tree.0.get(path));
        match found {
            Some(Some(content)) => Some(Node::File(Arc::clone(content))),
            Some(None) => Some(Node::Directory),
            None => path.is_empty().then_some(Node::Directory),
        }
    }
    /// What is directly in a directory, and whether it is one itself.
    pub fn list(&self, directory: &str) -> Vec<(String, bool)> {
        let prefix = match directory {
            "" => String::new(),
            _ => format!("{directory}/"),
        };
        let mut names = BTreeSet::new();
        for tree in &self.0 {
            for (path, content) in tree.0.range(prefix.clone()..) {
                let Some(name) = path.strip_prefix(&prefix) else {
                    break;
                };
                if !name.contains('/') {
                    names.insert((name.to_owned(), content.is_none()));
                }
            }
        }
        names.into_iter().collect()
    }
}

pub fn package_metadata(name: &str) -> bool {
    let mut parts = name.rsplit('/');
    parts.next() == Some("requirements.txt") || parts.any(|part| part.ends_with(".dist-info"))
}

pub(crate) fn handler_path(handler: &str) -> Option<String> {
    let (module, _) = handler.rsplit_once('.')?;
    for part in handler.split('.') {
        let mut bytes = part.bytes();
        if !(bytes
            .next()
            .is_some_and(|b| b.is_ascii_alphabetic() || b == b'_')
            && bytes.all(|b| b.is_ascii_alphanumeric() || b == b'_'))
        {
            return None;
        }
    }
    Some(format!("{}.py", module.replace('.', "/")))
}
