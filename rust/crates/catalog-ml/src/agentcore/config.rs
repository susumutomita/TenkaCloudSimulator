//! What a version of an agent runtime is configured with, and what of it the
//! simulator can run.
use super::invalid;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::text, dispatch::Fields, lookup::lookup_path, raw::Raw, value::Failure,
};

/// The limits page of AWS: 15 minutes without a request and 8 hours in all.
const IDLE_SECONDS: i64 = 900;
const LIFE_SECONDS: i64 = 28800;
/// The limit of Lambda functions in this simulator.
const ENVIRONMENT_BYTES: usize = 4 << 10;

const KEPT: [&str; 8] = [
    "agentRuntimeArtifact",
    "roleArn",
    "networkConfiguration",
    "description",
    "authorizerConfiguration",
    "requestHeaderConfiguration",
    "protocolConfiguration",
    "environmentVariables",
];

/// The configuration that a request gives to a new version.
pub fn requested(input: &Fields) -> Result<Fields, Failure> {
    let vpc = lookup_path(input, "networkConfiguration.networkModeConfig").is_some();
    if (at(input, "networkConfiguration.networkMode") == "VPC") != vpc {
        return Err(invalid(
            "networkModeConfig is required for networkMode VPC and not allowed for PUBLIC.",
        ));
    }
    let mut config = input
        .iter()
        .filter(|(member, _)| KEPT.contains(&member.as_str()))
        .map(|(member, value)| (member.clone(), value.clone()))
        .collect::<Fields>();
    let mut lifecycle = Fields::from([
        (
            "idleRuntimeSessionTimeout".into(),
            Raw::Number(IDLE_SECONDS.to_string()),
        ),
        ("maxLifetime".into(), Raw::Number(LIFE_SECONDS.to_string())),
    ]);
    if let Some(Raw::Object(given)) = input.get("lifecycleConfiguration") {
        lifecycle.extend(given.clone());
    }
    config.insert("lifecycleConfiguration".into(), Raw::Object(lifecycle));
    if config.values().any(holds_nul) {
        return Err(nul());
    }
    Ok(config)
}

pub fn nul() -> Failure {
    invalid("Text members must not contain U+0000.")
}

/// Whether a text of the value has U+0000, where SQLite ends a text.
pub fn holds_nul(value: &Raw) -> bool {
    match value {
        Raw::String(text) => text.contains('\0'),
        Raw::Array(items) => items.iter().any(holds_nul),
        Raw::Object(fields) => fields
            .iter()
            .any(|(name, value)| name.contains('\0') || holds_nul(value)),
        _ => false,
    }
}

pub fn at<'a>(fields: &'a Fields, path: &str) -> &'a str {
    match lookup_path(fields, path) {
        Some(Raw::String(text)) => text,
        _ => "",
    }
}

/// How long a session of the version waits for a request, and how long it may
/// last, in seconds.
pub fn lifetime(config: &Fields) -> Option<(i64, i64)> {
    let seconds = |member: &str| match lookup_path(config, member) {
        Some(Raw::Number(number)) => number.parse::<i64>().ok(),
        _ => None,
    };
    Some((
        seconds("lifecycleConfiguration.idleRuntimeSessionTimeout")?,
        seconds("lifecycleConfiguration.maxLifetime")?,
    ))
}

/// Why the simulator can never run a version, if it cannot.
pub fn unrunnable(config: &Fields) -> Option<&'static str> {
    let has = |member: &str| config.contains_key(member);
    let Some(Raw::Object(code)) = lookup_path(config, "agentRuntimeArtifact.codeConfiguration")
    else {
        return Some(
            "The simulator runs no containers, so a version with containerConfiguration cannot be invoked. Use codeConfiguration with a Python ZIP package.",
        );
    };
    if at(config, "networkConfiguration.networkMode") == "VPC" {
        return Some(
            "The simulator's sandbox has no network, so a version with networkMode VPC cannot be invoked.",
        );
    }
    if has("protocolConfiguration") && at(config, "protocolConfiguration.serverProtocol") != "HTTP"
    {
        return Some("The simulator serves the HTTP protocol contract only, not MCP or A2A.");
    }
    if has("authorizerConfiguration") {
        return Some(
            "The simulator verifies no JWT, so a version with authorizerConfiguration cannot be invoked.",
        );
    }
    if has("requestHeaderConfiguration") {
        return Some(
            "The simulator passes no request header to an agent, so a version with requestHeaderConfiguration cannot be invoked.",
        );
    }
    if entry(code).is_none() {
        return Some(
            "The simulator runs an entryPoint of exactly one Python file, without opentelemetry-instrument.",
        );
    }
    let environment = environment(config);
    if environment.keys().any(|name| name.contains('=')) {
        return Some("The name of an environment variable holds an equals sign.");
    }
    let bytes: usize = environment.iter().map(|(k, v)| k.len() + v.len()).sum();
    if bytes > ENVIRONMENT_BYTES {
        return Some(
            "The environment variables exceed 4 KiB, the simulator's limit for guest code.",
        );
    }
    None
}

/// The one Python file of an entry point, by its path in the package.
fn entry(code: &Fields) -> Option<&str> {
    let Some(Raw::Array(words)) = code.get("entryPoint") else {
        return None;
    };
    let [Raw::String(path)] = words.as_slice() else {
        return None;
    };
    let inside = path.split('/').all(|part| !matches!(part, "" | "." | ".."));
    (path.ends_with(".py") && inside).then_some(path)
}

/// The code package of a version in Amazon S3, and the file that starts it.
pub struct Package<'a> {
    pub role: &'a str,
    pub bucket: &'a str,
    pub key: &'a str,
    pub version: &'a str,
    pub entry: &'a str,
}

pub fn package(config: &Fields) -> Option<Package<'_>> {
    let Some(Raw::Object(code)) = lookup_path(config, "agentRuntimeArtifact.codeConfiguration")
    else {
        return None;
    };
    Some(Package {
        role: text(config, "roleArn"),
        bucket: at(code, "code.s3.bucket"),
        key: at(code, "code.s3.prefix"),
        version: at(code, "code.s3.versionId"),
        entry: entry(code)?,
    })
}

pub fn environment(config: &Fields) -> BTreeMap<String, String> {
    let Some(Raw::Object(given)) = config.get("environmentVariables") else {
        return BTreeMap::new();
    };
    given
        .keys()
        .map(|name| (name.clone(), text(given, name).to_owned()))
        .collect()
}
