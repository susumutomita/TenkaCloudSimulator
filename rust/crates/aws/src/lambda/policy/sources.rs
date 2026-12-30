//! Validate both ends of the grant. A service invokes with a concrete local
//! ARN, while the stored pattern may contain wildcards in service-specific fields.
use super::{INVOKE, Policy, Result, arn, read};
use rusqlite::Connection;
use serde_json::json;
use tenka_sim_core::policy::{Decision, Policy as IdentityPolicy};

const API: &str = "apigateway.amazonaws.com";
const ELB: &str = "elasticloadbalancing.amazonaws.com";

fn hex(text: &str, n: usize) -> bool {
    text.len() == n
        && text
            .bytes()
            .all(|b| b.is_ascii_digit() || matches!(b, b'a'..=b'f'))
}

fn api(region: &str, source: &str) -> bool {
    let Some(rest) = source.strip_prefix(&format!("arn:aws:execute-api:{region}:000000000000:"))
    else {
        return false;
    };
    let mut fields = rest.splitn(4, '/');
    let (Some(id), Some(stage), Some(method), Some(path)) =
        (fields.next(), fields.next(), fields.next(), fields.next())
    else {
        return false;
    };
    hex(id, 10)
        && (1..=128).contains(&stage.len())
        && stage
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b"_*?-".contains(&b))
        && (1..=16).contains(&method.len())
        && method
            .bytes()
            .all(|b| b.is_ascii_uppercase() || b"*?".contains(&b))
        && !path.bytes().any(|b| b.is_ascii_control())
}

fn target<'a>(service: &str, region: &str, source: &'a str) -> Option<&'a str> {
    source.strip_prefix(&format!(
        "arn:aws:{service}:{region}:000000000000:targetgroup/"
    ))
}

pub(super) fn local(principal: &str, region: &str, source: &str) -> bool {
    if source.len() > 1024 {
        return false;
    }
    match principal {
        API => api(region, source),
        ELB | "vpc-lattice.amazonaws.com" => {
            let service = if principal == ELB {
                "elasticloadbalancing"
            } else {
                "vpc-lattice"
            };
            target(service, region, source).is_some_and(|s| {
                !s.is_empty()
                    && s.bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b"-/*?".contains(&b))
            })
        }
        "iot.amazonaws.com" => source
            .strip_prefix(&format!("arn:aws:iot:{region}:000000000000:rule/"))
            .is_some_and(|s| {
                (1..=128).contains(&s.len())
                    && s.bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b"_*?".contains(&b))
            }),
        _ => false,
    }
}

pub fn allows(policy: &Policy, region: &str, name: &str, principal: &str, source: &str) -> bool {
    if !local(principal, region, source) || source.contains(['*', '?']) {
        return false;
    }
    let resource = arn(region, name);
    policy.statement.iter().any(|s| {
        if s.effect != "Allow"
            || s.principal.get("Service").map(String::as_str) != Some(principal)
            || s.action != INVOKE
            || s.resource != resource
        {
            return false;
        }
        let Some(pattern) = s
            .condition
            .get("ArnLike")
            .and_then(|c| c.get("AWS:SourceArn"))
        else {
            return false;
        };
        if !local(principal, region, pattern) {
            return false;
        }
        let document = json!({
            "Version": "2012-10-17",
            "Statement": [{"Effect":"Allow","Action":INVOKE,"Resource":pattern}]
        });
        IdentityPolicy::parse(document.to_string().as_bytes())
            .is_ok_and(|p| p.evaluate(INVOKE, source) == Decision::Allowed)
    })
}

pub fn allows_api(db: &Connection, region: &str, name: &str, source: &str) -> Result<bool> {
    if !local(API, region, source) || source.contains(['*', '?']) {
        return Ok(false);
    }
    let (policy, _) = read(db, region, name)?;
    Ok(allows(&policy, region, name, API, source))
}

pub fn allows_elb(policy: &Policy, region: &str, name: &str, source: &str) -> bool {
    let Some((group, id)) =
        target("elasticloadbalancing", region, source).and_then(|s| s.split_once('/'))
    else {
        return false;
    };
    (1..=32).contains(&region.len())
        && region
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
        && (1..=32).contains(&group.len())
        && group
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'-')
        && hex(id, 16)
        && allows(policy, region, name, ELB, source)
}
