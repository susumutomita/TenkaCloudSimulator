//! Developer tools, VMware Engine and OS Config.
use super::{given, members, object, objects, text, yes};
use crate::catalog::{Map, Result, invalid};
use std::net::IpAddr;
use tenka_sim_rules::gcp::catalog::network::Range;

/// `projects/{p}/[locations/{l}/]secrets/{s}/versions/{v}`
fn secret_version(name: &str) -> bool {
    let parts: Vec<&str> = name.split('/').collect();
    let named = match parts.as_slice() {
        ["projects", _, "secrets", _, "versions", _]
        | ["projects", _, "locations", _, "secrets", _, "versions", _] => true,
        _ => false,
    };
    named && !parts.contains(&"")
}

/// A field for a secret version holds its name, so that a pasted token,
/// password or key is never stored.
fn secret_names(body: &Map) -> Result<()> {
    members(body, "", &mut |path, key, value| {
        if (key.ends_with("SecretVersion") || key.ends_with("SecretVersionName"))
            && !value.as_str().is_some_and(secret_version)
        {
            return Err(invalid(format!(
                "Field '{path}' must name a Secret Manager secret version; secret values are not stored by the simulator."
            )));
        }
        Ok(())
    })
}

fn repository(body: &Map) -> Result<()> {
    secret_names(body)?;
    let mode = text(body, "mode");
    if yes(body, "disallowUnspecifiedMode") && matches!(mode, "" | "MODE_UNSPECIFIED") {
        return Err(invalid(
            "Field 'mode' is required when disallowUnspecifiedMode is true.",
        ));
    }
    for (field, want) in [
        ("remoteRepositoryConfig", "REMOTE_REPOSITORY"),
        ("virtualRepositoryConfig", "VIRTUAL_REPOSITORY"),
    ] {
        if body.contains_key(field) && mode != want {
            return Err(invalid(format!("Field '{field}' requires mode {want}.")));
        }
    }
    Ok(())
}

/// A build trigger keeps names of Secret Manager versions, no KMS ciphertext.
fn trigger(body: &Map) -> Result<()> {
    secret_names(body)?;
    if object(body, "webhookConfig").is_some_and(|hook| !secret_version(text(hook, "secret"))) {
        return Err(invalid(
            "Field 'webhookConfig.secret' must name a Secret Manager secret version.",
        ));
    }
    let Some(build) = object(body, "build") else {
        return Ok(());
    };
    if build.contains_key("secrets") {
        return Err(invalid(
            "Field 'build.secrets' carries KMS-encrypted secret values, which the simulator does not store; use build.availableSecrets.secretManager.",
        ));
    }
    let Some(available) = object(build, "availableSecrets") else {
        return Ok(());
    };
    if available.contains_key("inline") {
        return Err(invalid(
            "Field 'build.availableSecrets.inline' carries KMS-encrypted secret values, which the simulator does not store.",
        ));
    }
    for (i, entry) in objects(available, "secretManager") {
        if !secret_version(text(entry, "versionName")) {
            return Err(invalid(format!(
                "Field 'build.availableSecrets.secretManager[{i}].versionName' must name a Secret Manager secret version."
            )));
        }
    }
    Ok(())
}

fn no_proxy(body: &Map, field: &str) -> Result<()> {
    if object(body, field).is_some_and(|config| yes(config, "enabled")) {
        return Err(invalid(format!(
            "Field '{field}.enabled' is not supported: the simulator serves no proxy."
        )));
    }
    Ok(())
}

const PROVIDERS: &[&str] = &[
    "githubConfig",
    "githubEnterpriseConfig",
    "gitlabConfig",
    "gitlabEnterpriseConfig",
    "bitbucketCloudConfig",
    "bitbucketDataCenterConfig",
    "secureSourceManagerInstanceConfig",
    "httpConfig",
];

fn connection(body: &Map) -> Result<()> {
    secret_names(body)?;
    if given(body, PROVIDERS) != 1 {
        return Err(invalid(format!(
            "Exactly one of {} is required.",
            PROVIDERS.join(", ")
        )));
    }
    no_proxy(body, "gitProxyConfig")
}

fn account(body: &Map) -> Result<()> {
    if body.contains_key("customOauthConfig") {
        return Err(invalid(
            "Field 'customOauthConfig' requires a plain-text client secret, which the simulator does not store; use providerOauthConfig.",
        ));
    }
    no_proxy(body, "proxyConfig")
}

/// The edge services of a network policy need a private /26 range, and
/// external addresses need access to the internet.
fn network_policy(body: &Map) -> Result<()> {
    if let Some(value) = body.get("edgeServicesCidr").and_then(|v| v.as_str()) {
        let private = Range::parse(value).is_some_and(|r| {
            r.bits == 26
                && r.masked()
                && matches!(r.address, IpAddr::V4(address) if address.is_private())
        });
        if !private {
            return Err(invalid(
                "Field 'edgeServicesCidr' must be an RFC 1918 IPv4 range with a /26 prefix.",
            ));
        }
    }
    let enabled = |field| object(body, field).is_some_and(|config| yes(config, "enabled"));
    if enabled("externalIp") && !enabled("internetAccess") {
        return Err(invalid(
            "Field 'externalIp.enabled' requires internetAccess.enabled.",
        ));
    }
    Ok(())
}

pub(super) fn check(service: &str, method: &str, body: &Map) -> Result<bool> {
    match (service, method) {
        ("artifactregistry", "repositories.create") => repository(body)?,
        ("cloudbuild", "triggers.create" | "triggers.patch") => trigger(body)?,
        ("developerconnect", "connections.create") => connection(body)?,
        ("developerconnect", "accountConnectors.create") => account(body)?,
        ("securesourcemanager", "repositories.create") => {
            if body.contains_key("initialConfig") {
                return Err(invalid(
                    "Field 'initialConfig' is not supported: the simulator stores no Git content.",
                ));
            }
        }
        ("vmwareengine", "vmwareEngineNetworks.create") => {
            if text(body, "type") != "STANDARD" {
                return Err(invalid(
                    "Only VMware Engine networks of type STANDARD are supported by the simulator.",
                ));
            }
        }
        ("vmwareengine", "networkPolicies.create" | "networkPolicies.patch") => {
            network_policy(body)?;
        }
        ("osconfig", "patchDeployments.create") => {
            if given(body, &["oneTimeSchedule", "recurringSchedule"]) != 1 {
                return Err(invalid(
                    "Exactly one of oneTimeSchedule and recurringSchedule is required.",
                ));
            }
        }
        _ => return Ok(false),
    }
    Ok(true)
}
