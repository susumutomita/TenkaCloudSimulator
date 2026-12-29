//! Export only metadata for implemented local operations. A changed declaration
//! must be reviewed before we advertise new API or live guest support.
use serde_json::Value;
use std::{fs, path::Path};

fn standalone(source: &str, name: &str) -> Value {
    let body = source
        .split_once(&format!(
            "func native{name}Capabilities(enabled bool) map[string]any {{"
        ))
        .expect("SSM feature")
        .1
        .split_once("\n}")
        .expect("function end")
        .0;
    let (setup, literal) = body
        .split_once("return map[string]any{")
        .expect("SSM settings");
    assert!(
        setup
            .trim()
            .starts_with("operations := []string{}\n\tif enabled {")
    );
    assert!(setup.trim().ends_with('}'));
    let fields = literal
        .trim()
        .strip_suffix('}')
        .expect("map end")
        .trim_end()
        .trim_end_matches(',');
    let fields = fields
        .replace("\"enabled\": enabled,", "\"enabled\": false,")
        .replace("\"operations\": operations,", "\"operations\": [],");
    let value: Value =
        serde_json::from_str(&format!("{{{fields}}}")).expect("literal SSM settings");
    assert_eq!(value["enabled"], false);
    assert!(value["operations"].as_array().unwrap().is_empty());
    value
}

#[allow(
    clippy::disallowed_methods,
    clippy::disallowed_macros,
    reason = "export static capabilities at build time"
)]
pub fn export(out: &Path) {
    const SERVER: &str = "../../../internal/server/server.go";
    const SSM: &str = "../../../internal/server/ssm_runtime_capabilities.go";
    println!("cargo::rerun-if-changed={SERVER}");
    println!("cargo::rerun-if-changed={SSM}");
    let server = fs::read_to_string(SERVER).unwrap();
    let ssm = fs::read_to_string(SSM).unwrap();
    let list = server
        .split_once(r#""s3": map[string]any{"operations": []string{"#)
        .expect("S3 operations")
        .1
        .split_once("}}")
        .unwrap()
        .0;
    let operations: Vec<String> = serde_json::from_str(&format!("[{list}]")).unwrap();
    assert_eq!(operations.len(), 33);
    let mut unique = operations.clone();
    unique.sort_unstable();
    unique.dedup();
    assert_eq!(operations.len(), unique.len());
    fs::write(out.join("s3_ops.rs"), format!("&{operations:?}")).unwrap();
    let runtime = serde_json::json!({
        "runCommand":standalone(&ssm,"Command"),
        "interactiveSession":standalone(&ssm,"Session"),
        "customInventory":standalone(&ssm,"Inventory")
    });
    fs::write(out.join("ssm_standalone.json"), runtime.to_string()).unwrap();
}
