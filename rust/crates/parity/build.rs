//! Record just the embedded paths, so whole can exercise two binaries outside
//! the checkout. The contents always come from the servers.
#![expect(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "The native build script scans embedded asset paths and emits Cargo directives."
)]

use std::env;
use std::fs;
use std::path::Path;

fn files(dir: &Path, prefix: &str, paths: &mut Vec<String>) {
    for entry in fs::read_dir(dir).unwrap() {
        let entry = entry.unwrap();
        let name = entry.file_name().into_string().unwrap();
        if name.starts_with(['.', '_']) {
            continue;
        }
        let path = format!("{prefix}/{name}");
        if entry.file_type().unwrap().is_dir() {
            files(&entry.path(), &path, paths);
        } else if name == "index.html" {
            paths.push(format!("{prefix}/"));
        } else if !name.ends_with(".txt") {
            paths.push(path);
        }
    }
}

fn main() {
    let mut paths = Vec::new();
    for (dir, prefix) in [
        ("apidocs", "docs"),
        ("web", "console"),
        ("landing", "landing"),
    ] {
        let dir = format!("../../../internal/server/{dir}");
        println!("cargo:rerun-if-changed={dir}");
        files(
            Path::new(&dir),
            &format!("/_simulator/{prefix}"),
            &mut paths,
        );
    }
    paths.sort();
    let out = env::var_os("OUT_DIR").unwrap();
    fs::write(Path::new(&out).join("paths"), paths.join("\n")).unwrap();
}
