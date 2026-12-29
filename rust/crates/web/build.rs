//! Match the Go embed tree at compile time, without a runtime filesystem.
use std::{env, fs, path::Path};

fn provider(name: &str) -> &'static str {
    match name.split(['-', '.', '/']).next().unwrap() {
        "gcp" => "GCP",
        "azure" => "AZURE",
        "rosa" | "vmware" => "PARTNERS",
        "boot" | "init" | "index" | "scalar" | "reference" | "response" => "SHARED",
        _ => "AWS",
    }
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    reason = "build-time embedded file selection"
)]
fn collect(root: &Path, folder: &Path, names: &mut Vec<String>) {
    for entry in fs::read_dir(folder).unwrap() {
        let entry = entry.unwrap();
        let path = entry.path();
        if entry.file_type().unwrap().is_dir() {
            collect(root, &path, names)
        } else if entry.file_type().unwrap().is_file() {
            let name = path
                .strip_prefix(root)
                .unwrap()
                .to_str()
                .unwrap()
                .replace('\\', "/");
            let group = provider(&name);
            if group == "SHARED" || env::var_os(format!("CARGO_FEATURE_{group}")).is_some() {
                names.push(name)
            }
        }
    }
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "build-time native reference index"
)]
fn main() {
    if env::var("CARGO_CFG_TARGET_FAMILY").as_deref() == Ok("wasm") {
        return;
    }
    let root = Path::new("../../../internal/server/apidocs");
    println!("cargo:rerun-if-changed={}", root.display());
    let mut names = Vec::new();
    collect(root, root, &mut names);
    names.sort();
    let mut code = String::from("match name {\n");
    for name in names {
        let mime = match name.rsplit('.').next().unwrap() {
            "css" => "text/css; charset=utf-8",
            "js" => "text/javascript; charset=utf-8",
            "html" => "text/html; charset=utf-8",
            "json" => "application/json",
            "txt" => "text/plain; charset=utf-8",
            _ => panic!("unknown reference type: {name}"),
        };
        let relative = format!("/../../../internal/server/apidocs/{name}");
        code.push_str(&format!(r#"{name:?} => Some(({mime:?}, &include_bytes!(concat!(env!("CARGO_MANIFEST_DIR"),{relative:?}))[..])),
"#));
    }
    code.push_str("_ => None }");
    fs::write(
        Path::new(&env::var_os("OUT_DIR").unwrap()).join("docs.rs"),
        code,
    )
    .unwrap();
}
