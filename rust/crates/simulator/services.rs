//! One ordered list for the target's handlers and startup schema. A build
//! script runs on the host, so use Cargo's target family, never cfg!(target_family).
use std::env;

pub struct Registration {
    name: &'static str,
    requires: &'static [&'static str],
    pub owns: fn(&str) -> bool,
    route: bool,
}

macro_rules! service {
    (name: $name:literal, requires: $requires:expr, owns: $owns:expr,
     capabilities: $cap:expr, before: $early:expr, handle: $handler:expr $(,)?) => {
        Registration {
            name: $name,
            requires: $requires,
            owns: $owns,
            route: true,
        }
    };
}

pub fn selected() -> Vec<Registration> {
    let wasm = env::var("CARGO_CFG_TARGET_FAMILY")
        .unwrap()
        .split(',')
        .any(|v| v == "wasm");
    let aws = cfg!(feature = "aws");
    let worker = wasm && cfg!(feature = "aws-lambda");
    let functions = worker || (aws && !wasm && cfg!(feature = "python"));
    let stack = wasm && cfg!(feature = "aws-cloudformation");
    let mut entries = Vec::new();
    // Some native library profiles need supporting tables without exposing
    // the corresponding APIs. Never infer HTTP support from schema inclusion.
    macro_rules! add {
        ($id:literal, $route:expr $(, $schema:expr)?) => {{
            let mut entry = include!(concat!("../aws/src/", $id, "/service.rs"));
            assert_eq!(entry.name, $id);
            entry.route = $route;
            if entry.route $(|| $schema)? {
                entries.push(entry);
            }
        }};
    }
    add!("simpledb", aws);
    add!("sts", aws);
    add!("logs", aws || worker, cfg!(feature = "aws-lambda"));
    add!(
        "apigateway",
        stack || (functions && !wasm),
        cfg!(feature = "aws-cloudformation")
    );
    add!("dynamodb", aws);
    add!("iam", aws || worker, cfg!(feature = "aws-lambda"));
    add!("lambda", functions, cfg!(feature = "aws-lambda"));
    add!("sns", aws);
    add!(
        "cloudformation",
        aws || stack,
        cfg!(feature = "aws-cloudformation")
    );
    add!("sqs", aws);
    add!("ssm", cfg!(feature = "aws-ssm"));
    add!("s3", aws, cfg!(feature = "aws-lambda"));
    for (i, entry) in entries.iter().enumerate() {
        assert!(!entries[..i].iter().any(|other| other.name == entry.name));
        for dependency in entry.requires {
            assert!(
                entries.iter().any(|e| e.name == *dependency),
                "missing {dependency} for {}",
                entry.name
            );
        }
    }
    entries
}

pub fn routes(entries: &[Registration]) -> String {
    let mut code = String::from("[\n");
    for entry in entries.iter().filter(|e| e.route) {
        code.push_str(&format!(
            r#"include!(concat!(env!("CARGO_MANIFEST_DIR"), "/../aws/src/{}/service.rs")),"#,
            entry.name
        ));
        code.push('\n');
    }
    code.push(']');
    code
}
