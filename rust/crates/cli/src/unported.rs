//! What the Go program has and this one lacks. The help names none of it, because other
//! programs read there what they can use. Whoever adds one of these removes its name.

const OPTIONS: &[&str] = &[
    "appfabric-tenants-file",
    "artifact-documents-file",
    "aws-delegation-policy",
    "battle-clock-proof-fd",
    "bedrock-apple-helper",
    "chatbot-workspaces-file",
    "claude-platform-model",
    "cognito-local-federation-config",
    "compute-optimizer-recommendations-file",
    "controlcatalog-controls-file",
    "data-studio-assets-file",
    "devopsguru-insights-file",
    "discovery-cloud-map-service",
    "elemental-inference-fixtures-file",
    "enable-sakura-server-console",
    "firehose-s3-delivery",
    "ground-station-data-file",
    "inspector-vulnerability-file",
    "interconnect-environments-file",
    "launchwizard-workloads-file",
    "organizations-member",
    "rds-owned-postgres-config",
    "savingsplans-offerings-file",
    "trustedadvisor-data-file",
];

const COMMANDS: &[&str] = &[
    "github-app",
    "github-app serve",
    "local-saml-setup",
    "local-sso",
];

/// An option of the simulator itself.
pub(crate) fn option(name: &str) -> bool {
    let elsewhere = name.starts_with("codebuild-") && cfg!(not(unix))
        || name == "battle-runtime-config"
            && cfg!(not(any(target_os = "linux", target_os = "macos")));
    elsewhere || OPTIONS.contains(&name)
}

pub(crate) fn command(name: &str) -> bool {
    COMMANDS.contains(&name) || name.starts_with("entra-") && cfg!(not(unix))
}

#[test]
fn only_declared_names_are_missing() {
    let declared = |name: &str| crate::COMMANDS.iter().find(|one| one.name == name);
    let simulator = declared("").unwrap();
    for name in OPTIONS {
        assert!(simulator.flag(name).is_some(), "{name}");
        assert!(!simulator.usage().contains(&format!("  -{name}")), "{name}");
    }
    assert!(COMMANDS.iter().all(|name| declared(name).is_some()));
    assert!(simulator.usage().contains("  -aws-emulator-dir string"));
}
