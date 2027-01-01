//! Match the Go embed tree at compile time, without a runtime filesystem.
#[path = "build/aws.rs"]
mod aws;
#[path = "build/azure.rs"]
mod azure;
#[path = "build/gcp.rs"]
mod gcp;
#[path = "build/partners.rs"]
mod partners;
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

// Match internal/legal's assets/* embed. FileServer uses filename order for
// its directory listing. Fail the build if new files need escaping or subdirectories.
#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_types,
    clippy::disallowed_macros,
    reason = "build-time embedded redistribution notices"
)]
fn notices(output: &Path) {
    let mut names = Vec::new();
    // The second folder holds notices of packages that only the Rust program has.
    for folder in ["../../../internal/legal/assets", "notices"] {
        println!("cargo:rerun-if-changed={folder}");
        for entry in fs::read_dir(folder).unwrap() {
            let entry = entry.unwrap();
            let name = entry.file_name().into_string().unwrap();
            assert!(
                entry.file_type().unwrap().is_file()
                    && name
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b"-_.".contains(&b)),
                "unsupported notice path: {name}"
            );
            names.push((name, folder));
        }
    }
    assert!(!names.is_empty(), "redistribution notices are missing");
    names.sort();
    assert!(
        names.windows(2).all(|pair| pair[0].0 != pair[1].0),
        "two notices share a name"
    );
    let mut code = String::from("&[\n");
    for (name, folder) in names {
        let relative = format!("/{folder}/{name}");
        code.push_str(&format!(
            r#"({name:?}, include_bytes!(concat!(env!("CARGO_MANIFEST_DIR"), {relative:?}))),
"#
        ));
    }
    code.push(']');
    fs::write(output.join("notices.rs"), code).unwrap();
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
    if env::var_os("CARGO_FEATURE_AZURE").is_some() {
        azure::generate();
    }
    if env::var_os("CARGO_FEATURE_AWS").is_some() {
        aws::generate();
    }
    if env::var_os("CARGO_FEATURE_GCP").is_some() {
        gcp::generate();
    }
    if env::var_os("CARGO_FEATURE_PARTNERS").is_some() {
        partners::generate();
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
    notices(Path::new(&output));
    fs::write(Path::new(&output).join("docs.rs"), code).unwrap();
    if directories.is_empty() {
        fs::write(
            Path::new(&output).join("directories.rs"),
            "{ let _ = name; None }",
        )
        .unwrap();
        return;
    }
    let mut index = String::from("match name {\n");
    for (dir, entries) in directories {
        index.push_str(&format!("{dir:?} => Some(&{entries:?}[..]),\n"));
    }
    index.push_str("_ => None }");
    fs::write(Path::new(&output).join("directories.rs"), index).unwrap();
}
