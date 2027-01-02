use super::{ADMINISTRATOR, Error, NAMED, Policy, Result, Value, encode, iam, keys, text};
use std::collections::BTreeSet;

const LAMBDA_BASIC: &str = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole";
const LOCAL_SIGNIN: &str = "arn:aws:iam::aws:policy/SignInLocalDevelopmentAccess";

fn builtin(arn: &str) -> bool {
    iam::boundary_key(arn).is_some_and(|k| k.starts_with("/aws/"))
}

pub(super) fn uses_native(p: &Value) -> bool {
    let zero = p.get("AssumeRolePolicyDocument").is_some()
        && p.get("Policies")
            .is_none_or(|v| v.as_array().is_some_and(Vec::is_empty));
    let pinned = matches!(
        p["ManagedPolicyArns"].as_array().map(Vec::as_slice),
        Some([arn]) if builtin(text(arn)) && arn != LAMBDA_BASIC
    );
    zero || pinned
}

fn trust(value: &Value) -> Result<()> {
    crate::roles::document::trust(&encode(value)).map_err(|e| Error::validation(e.message))?;
    // The native IAM validator requires a non-empty explicit principal.
    // Stack roles further exclude even an empty AWS or Condition field.
    let statement = &value["Statement"];
    let statements = statement
        .as_array()
        .map_or_else(|| std::slice::from_ref(statement), Vec::as_slice);
    for s in statements {
        if s.get("Condition").is_some() || s["Principal"].get("AWS").is_some() {
            return Err(Error::validation(
                "Native CFN roles support Service trust without AWS principals or Conditions.",
            ));
        }
    }
    Ok(())
}

pub(super) fn validate(name: &str, p: &Value) -> Result<()> {
    if !iam::role_name(name) || name.eq_ignore_ascii_case(ADMINISTRATOR) {
        return Err(Error::validation("Invalid or reserved native role name."));
    }
    if p.get("Tags")
        .is_some_and(|v| !v.as_array().is_some_and(Vec::is_empty))
    {
        return Err(Error::validation("Native CFN roles do not support Tags."));
    }
    if let Some(raw) = p.get("ManagedPolicyArns") {
        let list = raw
            .as_array()
            .filter(|list| list.len() <= 1)
            .ok_or_else(|| {
                Error::validation(
                    "Native CFN roles support at most one pinned AWS-managed policy attachment.",
                )
            })?;
        if list.first().is_some_and(|v| !builtin(text(v))) {
            return Err(Error::validation("Unsupported native managed policy ARN."));
        }
    }
    trust(&p["AssumeRolePolicyDocument"])?;
    if p.get("Description").is_some_and(|v| !v.is_string()) {
        return Err(Error::validation("Description must be a string."));
    }
    if p.get("MaxSessionDuration")
        .is_some_and(|v| !matches!(text(v).parse::<i64>(), Ok(3600..=43200)))
    {
        return Err(Error::validation("MaxSessionDuration must be 3600–43200."));
    }
    iam::duration("/", "", Some(text(&p["Description"])))
        .map_err(|e| Error::validation(e.message))?;
    if let Some(raw) = p.get("Policies") {
        let policies = raw.as_array().filter(|v| v.len() <= 10).ok_or_else(|| {
            Error::validation("Native roles support zero to ten inline policies.")
        })?;
        let mut names = BTreeSet::new();
        for policy in policies {
            let name = text(&policy["PolicyName"]);
            if keys(policy).count() != 2 || !iam::inline_name(name) || !names.insert(name) {
                return Err(Error::validation(
                    "Use distinct named inline policies with only PolicyName and PolicyDocument.",
                ));
            }
            let encoded = encode(&policy["PolicyDocument"]);
            if encoded.len() > iam::MAX_DOCUMENT {
                return Err(Error::validation("Inline policy exceeds 32 KiB."));
            }
            Policy::parse(encoded.as_bytes()).map_err(|e| Error::validation(e.to_string()))?;
        }
    }
    Ok(())
}

pub(super) fn legacy(name: &str, capability: &str, p: &Value) -> Result<String> {
    if !matches!(capability, "CAPABILITY_IAM" | NAMED) {
        return Err(Error::validation(
            "Acknowledge CAPABILITY_IAM for identity-policy resources.",
        ));
    }
    for k in keys(p) {
        match k {
            "RoleName"
            | "AssumeRolePolicyDocument"
            | "Policies"
            | "Tags"
            | "MaxSessionDuration"
            | "ManagedPolicyArns" => {}
            "Description" => {
                if iam::duration("/", "", p[k].as_str()).is_err() {
                    return Err(Error::validation(
                        "Description must be a string of at most 1000 supported characters.",
                    ));
                }
            }
            _ => return Err(Error::validation(format!("Unsupported role property: {k}"))),
        }
    }
    if let Some(raw) = p.get("ManagedPolicyArns") {
        let arns = raw
            .as_array()
            .ok_or_else(|| Error::validation("ManagedPolicyArns must be an array."))?;
        if arns
            .iter()
            .any(|arn| !matches!(text(arn), LOCAL_SIGNIN | LAMBDA_BASIC))
        {
            return Err(Error::validation(
                "Managed policy permissions are unsupported.",
            ));
        }
    }
    if !text(&p["RoleName"]).is_empty() && capability != NAMED {
        return Err(Error::validation(
            "Explicit RoleName requires CAPABILITY_NAMED_IAM.",
        ));
    }
    if !iam::role_name(name) || name == ADMINISTRATOR {
        return Err(Error::validation(
            "Role name must be 1–64 non-reserved local identity characters.",
        ));
    }
    let Some([policy]) = p["Policies"].as_array().map(Vec::as_slice) else {
        return Err(Error::validation(
            "Exactly one inline identity policy is supported per role.",
        ));
    };
    let encoded = encode(&policy["PolicyDocument"]);
    Policy::parse(encoded.as_bytes()).map_err(|e| Error::validation(e.to_string()))?;
    Ok(encoded)
}
