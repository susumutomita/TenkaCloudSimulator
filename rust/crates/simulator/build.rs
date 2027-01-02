//! Assemble the startup schema exported by tenka-parity. Filter at build
//! time so a selected build never embeds DDL for another provider.
use std::collections::BTreeMap;
use std::env;
use std::fs;
use std::path::Path;

use serde_json::Value;

mod services;

// The export emits each object on a new line starting with CREATE.
// Semicolons inside triggers are part of the definition.
fn statements(sql: &str) -> Vec<String> {
    sql.strip_prefix("CREATE ")
        .expect("schema must start with CREATE ")
        .rsplit("\nCREATE ")
        .map(|s| format!("CREATE {s}\n"))
        .collect()
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "build-time schema generation only"
)]
fn main() {
    let selected = services::selected();
    println!("cargo::rustc-check-cfg=cfg(has_services)");
    if selected.iter().any(|s| s.route) {
        println!("cargo::rustc-cfg=has_services");
    }
    println!("cargo::rustc-check-cfg=cfg(has_aws)");
    if selected.iter().any(|s| s.route && s.provider == "aws") {
        println!("cargo::rustc-cfg=has_aws");
    }
    // Instances of EC2 that really run, as virtual machines on this computer.
    println!("cargo::rustc-check-cfg=cfg(has_machines)");
    let on = |feature: &str| env::var_os(format!("CARGO_FEATURE_{feature}")).is_some();
    let system = env::var("CARGO_CFG_TARGET_OS").unwrap();
    if ["AWS", "PYTHON", "VM"].into_iter().all(on) && matches!(system.as_str(), "linux" | "macos") {
        println!("cargo::rustc-cfg=has_machines");
    }
    println!("cargo::rustc-check-cfg=cfg(has_gcp)");
    if selected.iter().any(|s| s.route && s.provider == "gcp") {
        println!("cargo::rustc-cfg=has_gcp");
    }
    let catalog = selected
        .iter()
        .filter(|s| s.route)
        .filter_map(|s| s.catalog)
        .map(|factory| format!("{factory}()"))
        .collect::<Vec<_>>();
    println!("cargo::rustc-check-cfg=cfg(has_catalog)");
    if !catalog.is_empty() {
        println!("cargo::rustc-cfg=has_catalog");
    }
    let dir = Path::new("../../generated/schema");
    println!("cargo::rerun-if-changed={}", dir.display());
    let startup: Value =
        serde_json::from_slice(&fs::read(dir.join("startup.json")).unwrap()).unwrap();
    let mut files = BTreeMap::new();
    let mut batches = Vec::new();
    for group in startup["creation_order"].as_array().unwrap() {
        let file = group["file"].as_str().unwrap();
        let source = files
            .entry(file)
            .or_insert_with(|| statements(&fs::read_to_string(dir.join(file)).unwrap()));
        let option = file.strip_suffix(".sql").unwrap().replace('-', "_");
        let mut sql = String::new();
        for _ in 0..group["statements"].as_u64().unwrap() {
            let statement = source.pop().expect("missing exported SQL statement");
            let kind = [
                "CREATE TABLE ",
                "CREATE INDEX ",
                "CREATE UNIQUE INDEX ",
                "CREATE TRIGGER ",
            ]
            .into_iter()
            .find(|kind| statement.starts_with(kind))
            .expect("unknown DDL");
            let rest = &statement[kind.len()..];
            let name = rest.split([' ', '(', '\n']).next().unwrap();
            if services::includes(&selected, name) {
                // SQLite strips IF NOT EXISTS when writing sqlite_master.
                sql.push_str(kind);
                sql.push_str("IF NOT EXISTS ");
                sql.push_str(rest);
            }
        }
        if file == "default.sql" && sql.is_empty() {
            continue;
        }
        let enabled = if file == "default.sql" {
            "true".to_owned()
        } else if option == "repostspace" {
            "!options.repostspace.is_empty()".to_owned()
        } else if matches!(option.as_str(), "sakura" | "rosa" | "vmware_cloud") {
            format!("options.{option}.is_some()")
        } else {
            format!("options.{option}")
        };
        batches.push(format!("({enabled}, {sql:?})"));
    }
    assert!(
        files.values().all(Vec::is_empty),
        "unexpected exported SQL statement"
    );
    let out = env::var_os("OUT_DIR").unwrap();
    fs::write(
        Path::new(&out).join("catalog.rs"),
        format!("vec![{}]", catalog.join(",")),
    )
    .unwrap();
    fs::write(
        Path::new(&out).join("services.rs"),
        services::routes(&selected),
    )
    .unwrap();
    fs::write(
        Path::new(&out).join("startup.rs"),
        format!("[{}]", batches.join(",\n")),
    )
    .unwrap();
}
