//! Decisions over decoded flag values, before adding them to the invocation.
use alloc::{collections::BTreeSet, format, string::String};

pub fn repetition(
    command: &str,
    name: &str,
    previous: &[String],
    value: &str,
) -> Result<(), String> {
    if command == "entra-graph register-application"
        && !previous.is_empty()
        && (name != "user-permission" || previous.iter().any(|v| v == value))
    {
        return Err("duplicate option".into());
    }
    Ok(())
}

fn build_variable(value: &str) -> bool {
    (1..=128).contains(&value.len())
        && !value.as_bytes()[0].is_ascii_digit()
        && value
            .bytes()
            .all(|b| b == b'_' || b.is_ascii_alphanumeric())
        && !["AWS_", "CODEBUILD_", "LD_"]
            .iter()
            .any(|p| value.starts_with(p))
        && !matches!(
            value,
            "PATH" | "HOME" | "TMPDIR" | "SHELL" | "ENV" | "BASH_ENV" | "NODE_OPTIONS" | "IFS"
        )
}

fn local_scopes(value: &str) -> bool {
    let mut seen = BTreeSet::new();
    let identifier = |s: &str| {
        (1..=48).contains(&s.len())
            && s.as_bytes()[0].is_ascii_alphabetic()
            && s.bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"_.-".contains(&b))
    };
    for scope in value.split(' ') {
        if !seen.insert(scope) || seen.len() > 16 {
            return false;
        }
        if !matches!(scope, "openid" | "profile" | "email")
            && !scope
                .split_once('/')
                .is_some_and(|(a, b)| identifier(a) && identifier(b))
        {
            return false;
        }
    }
    seen.contains("openid") && seen.contains("email")
}

pub fn validate(
    name: &str,
    previous: &[String],
    value: &str,
    build_actions: &[&str],
) -> Result<(), String> {
    let duplicate = previous.iter().any(|v| v == value);
    let repeated = !previous.is_empty();
    let error = match name {
        "client-scopes" if !local_scopes(value) => "invalid local SAML client scopes",
        "aws-delegation-policy" if repeated || value.is_empty() => "expected one policy file",
        "discovery-cloud-map-service" if repeated || value.is_empty() => {
            "expected one Cloud Map service ID"
        }
        "codebuild-history-env" if duplicate || previous.len() >= 16 || !build_variable(value) => {
            "expected up to 16 distinct non-reserved CodeBuild identifier names"
        }
        "codebuild-allow-action" if duplicate => {
            return Err(format!("duplicate CodeBuild action {value:?}"));
        }
        "codebuild-allow-action" if !build_actions.contains(&value) => {
            return Err(format!("unsupported CodeBuild action {value:?}"));
        }
        "bedrock-runtime-backend"
        | "bedrock-ollama-url"
        | "bedrock-apple-helper"
        | "bedrock-runtime-timeout"
        | "bedrock-runtime-concurrency"
            if repeated =>
        {
            "may be given only once"
        }
        _ => return Ok(()),
    };
    Err(error.into())
}
