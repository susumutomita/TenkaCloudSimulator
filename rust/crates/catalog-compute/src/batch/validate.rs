//! Batch-specific constraints after catalog shape decoding.
use super::{Error, Result};
use regex::Regex;
use serde_json::Value;
use std::{collections::BTreeMap, sync::LazyLock};

static IMAGE: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^[a-z0-9]+([._-][a-z0-9]+)*(/[a-z0-9]+([._-][a-z0-9]+)*)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?$").unwrap()
});
static ROLE: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^arn:aws:iam::[0-9]{12}:role/.+$").unwrap());
static REVISION: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^(arn:aws:batch:[a-z0-9-]{1,32}:[0-9]{12}:job-definition/)?[A-Za-z0-9_-]{1,128}:[1-9][0-9]{0,9}$").unwrap()
});
static EXIT: LazyLock<Regex> = LazyLock::new(|| Regex::new(r"^([0-9]+\*?|\*)$").unwrap());
static REASON: LazyLock<Regex> =
    LazyLock::new(|| Regex::new(r"^[A-Za-z0-9.:\t\n\f\r ]*\*?$").unwrap());

fn require(ok: bool, message: &str) -> Result<()> {
    if ok {
        Ok(())
    } else {
        Err(Error::Invalid(message.into()))
    }
}
fn only(v: &Value, what: &str, allowed: &[&str]) -> Result<()> {
    let fields = v
        .as_object()
        .ok_or_else(|| Error::Invalid(format!("Expected {what}.")))?;
    if let Some(k) = fields
        .keys()
        .filter(|k| !allowed.contains(&k.as_str()))
        .min()
    {
        return Err(Error::Invalid(format!(
            "The simulator does not support {k} of {what}."
        )));
    }
    Ok(())
}
pub(super) fn family(v: &Value) -> Result<&str> {
    let name = v.as_str().unwrap_or_default();
    require(
        (1..=128).contains(&name.len())
            && name
                .bytes()
                .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'-' | b'_')),
        "jobDefinitionName must be 1 to 128 letters, digits, hyphens or underscores.",
    )?;
    Ok(name)
}
pub(super) fn revision(v: &Value, list: bool) -> Result<&str> {
    let id = v.as_str().unwrap_or_default();
    require(
        REVISION.is_match(id),
        if list {
            "Each jobDefinitions identifier must be name:revision or a revision ARN."
        } else {
            "A job definition name:revision or revision ARN is required."
        },
    )?;
    Ok(id)
}
pub(super) fn register(input: &Value) -> Result<&str> {
    only(
        input,
        "a job definition",
        &[
            "jobDefinitionName",
            "type",
            "containerProperties",
            "platformCapabilities",
            "parameters",
            "retryStrategy",
            "timeout",
        ],
    )?;
    let name = family(&input["jobDefinitionName"])?;
    require(
        input["type"] == "container",
        "Only the single-container job definition type is supported.",
    )?;
    let fargate = match input.get("platformCapabilities") {
        None => false,
        Some(v)
            if v.as_array()
                .is_some_and(|a| a.len() == 1 && (a[0] == "EC2" || a[0] == "FARGATE")) =>
        {
            v[0] == "FARGATE"
        }
        _ => {
            return Err(Error::Invalid(
                "platformCapabilities must hold either EC2 or FARGATE.".into(),
            ));
        }
    };
    let c = &input["containerProperties"];
    if !c.is_null() {
        only(
            c,
            "containerProperties",
            &[
                "image",
                "resourceRequirements",
                "command",
                "environment",
                "executionRoleArn",
            ],
        )?;
    }
    require(
        c["image"]
            .as_str()
            .is_some_and(|s| s.len() <= 255 && IMAGE.is_match(s)),
        "A bounded image name (optionally with a tag) is required; no image is pulled.",
    )?;
    if let Some(role) = c.get("executionRoleArn") {
        require(
            role.as_str().is_some_and(|s| ROLE.is_match(s)),
            "executionRoleArn must be the ARN of an IAM role.",
        )?;
    } else {
        require(
            !fargate,
            "executionRoleArn is required for jobs that run on Fargate resources.",
        )?;
    }
    environment(c)?;
    resources(c, fargate)?;
    rules(input)?;
    Ok(name)
}
fn environment(c: &Value) -> Result<()> {
    let mut vars = BTreeMap::new();
    let env = c["environment"].as_array().map_or(&[][..], Vec::as_slice);
    require(
        !env.iter().any(|v| {
            v["name"]
                .as_str()
                .is_some_and(|s| s.starts_with("AWS_BATCH"))
        }),
        "Environment variables cannot start with AWS_BATCH, which AWS Batch reserves.",
    )?;
    for item in env {
        let name = item["name"].as_str().unwrap_or_default();
        let value = item["value"].as_str().unwrap_or_default();
        require(
            !name.is_empty() && !name.contains(['=', '\0']) && !value.contains('\0'),
            "An environment variable needs a name without = and no NUL character.",
        )?;
        vars.insert(name, value);
    }
    require(
        vars.len() <= 50 && vars.iter().map(|(k, v)| k.len() + v.len()).sum::<usize>() <= 7168,
        "The simulator allows at most 50 environment variables of 7168 bytes together.",
    )
}
fn resources(c: &Value, fargate: bool) -> Result<()> {
    let req = c["resourceRequirements"]
        .as_array()
        .map_or(&[][..], Vec::as_slice);
    require(
        req.len() == 2,
        "Provide exactly one MEMORY and one VCPU resource requirement.",
    )?;
    let value = |key: &str| {
        req.iter()
            .find(|r| r["type"] == key)
            .and_then(|r| r["value"].as_str())
            .unwrap_or_default()
    };
    let memory = value("MEMORY");
    let cpu = value("VCPU");
    let mib = memory.parse::<i32>().unwrap_or_default();
    require(
        mib >= 4 && mib.to_string() == memory && req[0]["type"] != req[1]["type"],
        "Resource requirements must be one VCPU and one MEMORY, an integer of at least 4 MiB.",
    )?;
    if !fargate {
        return require(
            cpu.parse::<i32>()
                .is_ok_and(|v| v >= 1 && v.to_string() == cpu),
            "VCPU must be an integer of at least 1 for EC2 resources.",
        );
    }
    let within = |low, high, step: i32| (low..=high).contains(&mib) && (mib - low) % step == 0;
    let valid = match cpu {
        "0.25" => matches!(mib, 512 | 1024 | 2048),
        "0.5" => within(1024, 4096, 1024),
        "1" => within(2048, 8192, 1024),
        "2" => within(4096, 16384, 1024),
        "4" => within(8192, 30720, 1024),
        "8" => within(16384, 61440, 4096),
        "16" => within(32768, 122880, 8192),
        "32" => matches!(mib, 61440 | 122880 | 249856),
        _ => false,
    };
    require(
        valid,
        &format!(
            "VCPU {cpu:?} with MEMORY {memory:?} is not a documented size of Fargate resources."
        ),
    )
}
fn rules(input: &Value) -> Result<()> {
    let retry = &input["retryStrategy"];
    if let Some(v) = retry.get("attempts") {
        require(
            v.as_i64().is_some_and(|n| (1..=10).contains(&n)),
            "attempts must be from 1 to 10.",
        )?;
    }
    if let Some(rules) = retry["evaluateOnExit"].as_array() {
        require(
            rules.is_empty() || rules.len() <= 10 && !retry["attempts"].is_null(),
            "evaluateOnExit holds at most 10 conditions and needs attempts.",
        )?;
        for rule in rules {
            require(
                matches!(
                    rule["action"]
                        .as_str()
                        .unwrap_or_default()
                        .to_ascii_uppercase()
                        .as_str(),
                    "RETRY" | "EXIT"
                ),
                "The action of evaluateOnExit must be RETRY or EXIT.",
            )?;
            for (key, re) in [
                ("onExitCode", &EXIT),
                ("onReason", &REASON),
                ("onStatusReason", &REASON),
            ] {
                if let Some(v) = rule.get(key) {
                    require(
                        v.as_str().is_some_and(|s| s.len() <= 512 && re.is_match(s)),
                        &format!(
                            "{key} of evaluateOnExit is not a pattern that the API reference allows."
                        ),
                    )?;
                }
            }
        }
    }
    require(
        input.get("timeout").is_none_or(|v| {
            v["attemptDurationSeconds"]
                .as_i64()
                .is_some_and(|s| s >= 60)
        }),
        "attemptDurationSeconds must be at least 60.",
    )
}
