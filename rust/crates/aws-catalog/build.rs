//! Pair the two checked-in data sources at build time. Never call Go or
//! contact the SDK during a native, offline or browser build.
use std::{
    collections::{BTreeMap, BTreeSet},
    env,
    fmt::Write,
    fs,
    path::PathBuf,
};

#[expect(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "build-time model discovery and Cargo dependency tracking only"
)]
fn main() {
    let root = PathBuf::from(env::var_os("CARGO_MANIFEST_DIR").unwrap());
    let expanded = root.join("../../generated/catalog-expanded.jsonl");
    println!("cargo:rerun-if-changed={}", expanded.display());
    let mut entries = String::from("&[\n");
    for line in fs::read_to_string(expanded).unwrap().lines() {
        let (pattern, translation, owners): (String, String, Vec<String>) =
            serde_json::from_str(line).unwrap();
        let mut cfg = String::from("feature=\"all-services\"");
        // Go adds service-specific expressions after loading the official
        // models. The audit records these without a source-model owner.
        if owners.is_empty() {
            let service = if pattern.contains(":codeguru-reviewer:") {
                Some("codeguru-reviewer")
            } else if pattern.contains(":iam::") && pattern.ends_with(":role/.+$") {
                Some("forecast")
            } else if pattern == r"^[\w+=.:@\-\/]+$" {
                Some("marketplace-catalog")
            } else {
                None
            };
            if let Some(service) = service {
                write!(cfg, ",feature=\"service-{service}\"").unwrap();
            }
        }
        for service in owners {
            write!(cfg, ",feature=\"service-{service}\"").unwrap();
        }
        writeln!(entries, "#[cfg(any({cfg}))] ({pattern:?},{translation:?}),").unwrap();
    }
    entries.push_str("]\n");
    fs::write(
        PathBuf::from(env::var_os("OUT_DIR").unwrap()).join("patterns.rs"),
        entries,
    )
    .unwrap();
    let specs = root.join("../../generated/catalog");
    let models = root.join("../../../internal/aws/catalog/models");
    let hooks = root.join("../../generated/catalog-functions.jsonl");
    for p in [&specs, &models, &hooks] {
        println!("cargo:rerun-if-changed={}", p.display());
    }
    let files = |p: &PathBuf| {
        fs::read_dir(p)
            .unwrap()
            .map(|e| {
                let path = e.unwrap().path();
                assert_eq!(path.extension().unwrap(), "json");
                let name = path.file_stem().unwrap().to_str().unwrap().to_owned();
                assert!(
                    !name.is_empty()
                        && name
                            .bytes()
                            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
                );
                name
            })
            .collect::<BTreeSet<_>>()
    };
    let names = files(&specs);
    assert_eq!(
        names,
        files(&models),
        "official models and exported definitions disagree"
    );
    let mut sites = BTreeMap::<String, Vec<String>>::new();
    for line in fs::read_to_string(hooks).unwrap().lines() {
        let row: serde_json::Value = serde_json::from_str(line).unwrap();
        let id = row["id"].as_str().unwrap();
        let (name, _) = id.split_once('.').unwrap();
        assert!(names.contains(name), "unknown callback owner {id}");
        sites
            .entry(name.to_owned())
            .or_default()
            .push(id.to_owned());
    }
    // Emitting cfgs even for disabled services lets rustc's check-cfg catch
    // a newly exported service missing its Cargo feature.
    let mut index = String::from("&[\n");
    for name in names {
        let callbacks = sites.remove(&name).unwrap_or_default();
        writeln!(index,r#"#[cfg(any(feature="all-services",feature="service-{name}"))]
 Source{{name:"{name}",spec:include_bytes!(concat!(env!("CARGO_MANIFEST_DIR"),"/../../generated/catalog/{name}.json")),
 model:include_bytes!(concat!(env!("CARGO_MANIFEST_DIR"),"/../../../internal/aws/catalog/models/{name}.json")),
 hooks:&{callbacks:?}}},"#).unwrap();
    }
    index.push_str("]\n");
    fs::write(
        PathBuf::from(env::var_os("OUT_DIR").unwrap()).join("catalog.rs"),
        index,
    )
    .unwrap();
}
