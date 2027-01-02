//! Paths with slashes as Go's `path` package reads them.

/// The last part of a path.
pub(super) fn base(path: &str) -> &str {
    if path.is_empty() {
        return ".";
    }
    let path = path.trim_end_matches('/');
    if path.is_empty() {
        return "/";
    }
    path.rsplit('/').next().unwrap_or(path)
}

/// The end of a name from its last dot, or "".
pub(super) fn extension(name: &str) -> &str {
    name.rfind('.').map_or("", |at| &name[at..])
}

/// Drops the parts of a name that would leave the target directory.
pub(super) fn inside(name: &str) -> String {
    let parts = name.split('/');
    let parts: Vec<_> = parts
        .filter(|part| !matches!(*part, "" | "." | ".."))
        .collect();
    parts.join("/")
}

/// Whether a name is another one after Python has cleaned it.
pub(super) fn moves(name: &str) -> bool {
    name.starts_with('/') || name.ends_with("/.") || name.split('/').any(|part| part == "..")
}
