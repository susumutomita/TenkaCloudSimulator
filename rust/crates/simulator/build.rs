//! Assemble the startup schema exported by tenka-parity. Filter at build
//! time so a selected build never embeds DDL for another provider.
use std::collections::BTreeMap;
use std::env;
use std::fs;
use std::path::Path;

use serde_json::Value;

// The SSM adapter also records parameter activity and checks IAM sessions.
// Select only the supporting ownership and policy tables, never their APIs.
fn ssm_schema(name: &str) -> bool {
    name.starts_with("aws_ssm_")
        || name.starts_with("aws_cloudtrail_events")
        || matches!(
            name,
            "aws_cfn_stacks"
                | "aws_cfn_ownership"
                | "aws_iam_roles"
                | "aws_iam_role_generation"
                | "aws_iam_role_policies"
                | "aws_iam_managed_policies"
                | "aws_iam_managed_policy_versions"
                | "aws_iam_role_managed_policies"
                | "aws_iam_role_boundaries"
        )
}

// Lambda reads IAM roles, writes log streams and serves local S3 calls
// through the role-bound SDK channel. DDL selection does not expose routes.
fn lambda_schema(name: &str) -> bool {
    name.starts_with("aws_lambda_")
        || name.starts_with("aws_iam_")
        || name.starts_with("aws_logs_")
        || name.starts_with("aws_s3_")
}

fn owner(name: &str) -> &'static str {
    match name {
        "buckets" | "objects" | "identity_policies" => "core",
        _ => match name.split('_').next().unwrap() {
            "aws" | "glue" | "mwaa" | "comprehend" | "swf" => "aws",
            "gcp" => "gcp",
            "azure" => "azure",
            "sakura" => "sakura",
            "rosa" | "vmware" => "partners",
            _ => panic!("unassigned startup schema object {name}"),
        },
    }
}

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
            let feature = owner(name);
            if feature == "core"
                || (cfg!(feature = "aws-ssm") && ssm_schema(name))
                || (cfg!(feature = "aws-lambda") && lambda_schema(name))
                || (cfg!(feature = "aws-cloudformation")
                    && (name.starts_with("aws_apigateway_")
                        || matches!(
                            name,
                            "aws_cfn_delete_tokens"
                                | "aws_cfn_event_history"
                                | "aws_cfn_events"
                                | "aws_wafv2_associations"
                                | "aws_wafv2_acls"
                        )))
                || env::var_os(format!("CARGO_FEATURE_{}", feature.to_uppercase())).is_some()
            {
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
        } else if matches!(option.as_str(), "sakura" | "rosa") {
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
        Path::new(&out).join("startup.rs"),
        format!("[{}]", batches.join(",\n")),
    )
    .unwrap();
}
