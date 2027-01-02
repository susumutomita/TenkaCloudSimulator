//! One ordered list for the target's handlers and startup schema. A build
//! script runs on the host, so use Cargo's target family, never cfg!(target_family).
use std::env;

pub struct Registration {
    name: &'static str,
    requires: &'static [&'static str],
    pub owns: fn(&str) -> bool,
    pub route: bool,
    pub catalog: Option<&'static str>,
    pub provider: &'static str,
    source: &'static str,
}

macro_rules! service {
    (name: $name:literal, requires: $requires:expr, owns: $owns:expr, $(worker: $worker:expr,)?
     $(catalog: $factory:path,)? $(configure: $configure:expr,)? $(visible: $visible:expr,)? $(listed: $listed:literal,)? $(console: $console:expr,)? $(describe: $describe:expr,)? capabilities: $cap:expr, before: $early:expr, handle: $handler:expr $(,)?) => {
        Registration {
            name: $name,
            requires: $requires,
            owns: $owns,
            route: true,
            catalog: [$(stringify!($factory))?].first().copied(),
            provider: "",
            source: "",
        }
    };
}

/// A Google Cloud service whose module answers all of its paths.
macro_rules! google {
    (module: $module:ident, name: $name:literal, tables: $($tables:literal)|+, capability: $about:literal $(, worker: $worker:expr)? $(, state: $state:ident)? $(,)?) => {
        service! {
            name: $name, requires: &[], owns: |name: &str| [$($tables),+].iter().any(|t| name.starts_with(t)),
            capabilities: (), before: (), handle: (),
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
        ($provider:literal,$krate:literal,$id:literal, $route:expr $(, $schema:expr)?) => {{
            let mut entry = include!(concat!("../",$krate,"/src/", $id, "/service.rs"));
            entry.provider=$provider;
            entry.source=concat!("../",$krate,"/src/", $id, "/service.rs");
            assert_eq!(entry.name, $id);
            entry.route = $route;
            if entry.route $(|| $schema)? {
                entries.push(entry);
            }
        }};
    }
    add!("aws", "aws", "codestar-notifications", aws);
    add!("aws", "aws", "support", cfg!(feature = "aws-support"));
    add!(
        "aws",
        "aws",
        "codecatalyst",
        cfg!(feature = "aws-codecatalyst")
    );
    add!("aws", "aws", "simpledb", aws);
    add!("aws", "aws", "sts", aws);
    add!("aws", "aws", "kms", cfg!(feature = "aws-kms"));
    add!(
        "aws",
        "aws",
        "claudeplatform",
        cfg!(feature = "aws-claude-platform")
    );
    // Model calls share the signing name of the Bedrock catalog.
    add!(
        "aws",
        "aws",
        "bedrock_runtime",
        cfg!(feature = "aws-bedrock-runtime")
    );
    add!(
        "aws",
        "catalog-integration",
        "codeconnections",
        cfg!(feature = "aws-codeconnections")
    );
    add!(
        "aws",
        "aws",
        "logs",
        aws || worker,
        cfg!(feature = "aws-lambda")
    );
    add!(
        "aws",
        "aws",
        "apigateway",
        stack || (functions && !wasm),
        cfg!(feature = "aws-cloudformation")
    );
    add!("aws", "aws", "dynamodb", aws);
    add!("aws", "aws", "cloudwatch", aws);
    add!("aws", "aws", "ec2", aws);
    add!(
        "aws",
        "aws",
        "iam",
        aws || worker,
        cfg!(feature = "aws-lambda") || cfg!(feature = "aws-codeconnections")
    );
    add!(
        "aws",
        "aws",
        "lambda",
        functions,
        cfg!(feature = "aws-lambda")
    );
    add!("aws", "aws", "elb", aws);
    add!("aws", "aws", "autoscaling-plans", aws);
    add!("aws", "aws", "wafv2", aws);
    add!("aws", "aws", "sns", aws);
    add!(
        "aws",
        "aws",
        "cloudformation",
        aws || stack,
        cfg!(feature = "aws-cloudformation")
    );
    add!("azure", "azure", "blob", cfg!(feature = "azure-blob"));
    add!(
        "azure-queue",
        "azure",
        "queue",
        cfg!(feature = "azure-queue")
    );
    add!(
        "azure-table",
        "azure",
        "table",
        cfg!(feature = "azure-table")
    );
    add!("aws", "aws", "sqs", aws);
    add!(
        "azure-appconfig",
        "azure",
        "appconfig",
        cfg!(feature = "azure-appconfig")
    );
    // Its keys need a library that has no WebAssembly build.
    add!(
        "azure-keyvault",
        "azure",
        "keyvault",
        cfg!(feature = "azure-keyvault") && !wasm
    );
    add!("aws", "aws", "ssm", cfg!(feature = "aws-ssm"));
    add!(
        "gcp",
        "gcp",
        "cloudscheduler",
        cfg!(feature = "gcp-cloudscheduler")
    );
    add!(
        "gcp",
        "gcp",
        "telcoautomation",
        cfg!(feature = "gcp-telcoautomation")
    );
    add!("sakura", "sakura", "directory", cfg!(feature = "sakura"));
    add!(
        "vmware-cloud",
        "partners",
        "vmware_cloud",
        cfg!(feature = "vmware-cloud")
    );
    add!(
        "gcp",
        "gcp",
        "appengine",
        !wasm && cfg!(feature = "gcp-appengine")
    );
    add!("gcp", "gcp", "cloudsql", cfg!(feature = "gcp-cloudsql"));
    add!(
        "gcp",
        "gcp",
        "cloudfunctions",
        cfg!(feature = "gcp-cloudfunctions")
    );
    add!("gcp", "gcp", "eventarc", cfg!(feature = "gcp-eventarc"));
    add!("gcp", "gcp", "cloudtasks", cfg!(feature = "gcp-cloudtasks"));
    add!("gcp", "gcp", "datastudio", cfg!(feature = "gcp-datastudio"));
    // The catalog has the rest of the paths that one of these serves in part.
    add!("gcp", "gcp", "dns", cfg!(feature = "gcp-dns"));
    add!(
        "gcp",
        "gcp",
        "errorreporting",
        cfg!(feature = "gcp-errorreporting")
    );
    add!("gcp", "gcp", "profiler", cfg!(feature = "gcp-profiler"));
    add!("gcp", "gcp", "trace", cfg!(feature = "gcp-trace"));
    add!(
        "gcp",
        "gcp",
        "firebasestorage",
        cfg!(feature = "gcp-firebasestorage")
    );
    add!(
        "gcp",
        "gcp",
        "licensemanager",
        cfg!(feature = "gcp-licensemanager")
    );
    add!(
        "gcp",
        "gcp",
        "earthengine",
        cfg!(feature = "gcp-earthengine")
    );
    add!("gcp", "gcp", "mediacdn", cfg!(feature = "gcp-mediacdn"));
    add!(
        "gcp",
        "gcp",
        "universalledger",
        !wasm && cfg!(feature = "gcp-universalledger")
    );
    add!(
        "gcp",
        "gcp",
        "secretmanager",
        cfg!(feature = "gcp-secretmanager")
    );
    add!("gcp", "gcp", "kms", !wasm && cfg!(feature = "gcp-kms"));
    add!(
        "gcp",
        "gcp",
        "privateca",
        !wasm && cfg!(feature = "gcp-privateca")
    );
    add!(
        "gcp",
        "gcp",
        "dataflow",
        cfg!(feature = "gcp-dataflow") && !wasm
    );
    add!(
        "gcp",
        "gcp",
        "workflows",
        cfg!(feature = "gcp-workflows") && !wasm
    );
    add!("gcp", "gcp", "batch", cfg!(feature = "gcp-batch") && !wasm);
    add!("gcp", "gcp", "bigquery", cfg!(feature = "gcp-bigquery"));
    add!("gcp", "gcp", "bigtable", cfg!(feature = "gcp-bigtable"));
    add!("gcp", "gcp", "catalog", cfg!(feature = "gcp-catalog"));
    add!("gcp", "gcp", "storage", cfg!(feature = "gcp-storage"));
    add!("gcp", "gcp", "pubsub", cfg!(feature = "gcp-pubsub"));
    add!("aws", "aws", "route53", cfg!(feature = "aws-route53"));
    add!("aws", "aws", "cloudfront", cfg!(feature = "aws-cloudfront"));
    add!("azure-arm", "azure", "arm", cfg!(feature = "azure-arm"));
    add!(
        "aws",
        "aws",
        "secretsmanager",
        cfg!(feature = "aws-secretsmanager")
    );
    add!("aws", "aws", "s3", aws, cfg!(feature = "aws-lambda"));
    for (i, entry) in entries.iter().enumerate() {
        assert!(
            !entries[..i]
                .iter()
                .any(|other| other.provider == entry.provider && other.name == entry.name)
        );
        for dependency in entry.requires {
            assert!(
                entries
                    .iter()
                    .any(|e| e.provider == entry.provider && e.name == *dependency),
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
            r#"({:?},include!(concat!(env!("CARGO_MANIFEST_DIR"), "/{}"))),"#,
            entry.provider, entry.source
        ));
        code.push('\n');
    }
    code.push(']');
    code
}

// Service ownership is authoritative for selective builds. Umbrella profiles
// also keep unported tables to preserve existing database compatibility.
pub fn includes(entries: &[Registration], name: &str) -> bool {
    if entries.iter().any(|entry| (entry.owns)(name)) {
        return true;
    }
    let feature = owner(name);
    feature == "core" || env::var_os(format!("CARGO_FEATURE_{}", feature.to_uppercase())).is_some()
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
