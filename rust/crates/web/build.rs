//! Match the Go embed tree at compile time, without a runtime filesystem.
use std::{collections::BTreeMap, env, fs, path::Path};

fn provider(name: &str) -> &'static str {
    // The catalog loader serves all providers. The default index, init.js
    // and response-guide assets specifically load AWS's openapi.json.
    if name == "catalog-init.js" {
        return "SHARED";
    }
    match name.split(['-', '.', '/']).next().unwrap() {
        "gcp" => "GCP",
        "azure" => "AZURE",
        "rosa" | "vmware" => "PARTNERS",
        "boot" | "scalar" | "reference" => "SHARED",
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
    let mut directories: BTreeMap<&str, Vec<&str>> = BTreeMap::new();
    for name in &names {
        // Directory entries are used as both HTML labels and URL segments.
        assert!(
            name.bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"-_./".contains(&b)),
            "reference filename requires escaping: {name}"
        );
        if let Some((dir, file)) = name.rsplit_once('/') {
            directories.entry(dir).or_default().push(file);
        } else if name.ends_with(".html") && env::var_os("CARGO_FEATURE_AWS").is_none() {
            directories.entry("").or_default().push(name);
        }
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
    let output = env::var_os("OUT_DIR").unwrap();
    fs::write(Path::new(&output).join("docs.rs"), code).unwrap();
    let mut index = String::from("match name {\n");
    for (dir, entries) in directories {
        index.push_str(&format!("{dir:?} => Some(&{entries:?}[..]),\n"));
    }
    index.push_str("_ => None }");
    fs::write(Path::new(&output).join("directories.rs"), index).unwrap();
}
