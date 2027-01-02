//! STS query admission and role duration constraints.
use super::shared::sdk::{Fields, QueryError};

pub fn sts_action(fields: &Fields) -> Result<&str, QueryError> {
    let get = |name: &str| fields.get(name).map(|v| v.as_str()).unwrap_or_default();
    if get("Version") != "2011-06-15" {
        return Err(QueryError::invalid("Use STS Version 2011-06-15."));
    }
    let action = get("Action");
    if !matches!(action, "AssumeRole" | "GetCallerIdentity") {
        return Err(QueryError(
            501,
            "NotImplemented",
            "Only GetCallerIdentity and AssumeRole are implemented.",
        ));
    }
    for key in fields.keys().map(|v| v.as_str()) {
        if !(matches!(key, "Action" | "Version")
            || action == "AssumeRole"
                && matches!(
                    key,
                    "RoleArn" | "RoleSessionName" | "DurationSeconds" | "ExternalId"
                ))
        {
            return Err(QueryError::invalid("Unsupported STS Query field."));
        }
    }
    Ok(action)
}

pub struct Assume<'a> {
    pub role: &'a str,
    pub name: &'a str,
    pub external: &'a str,
    pub duration: i64,
}
pub const DENIED: QueryError = QueryError(
    403,
    "AccessDenied",
    "The caller is not authorized to assume this role.",
);
pub fn assume(fields: &Fields) -> Result<Assume<'_>, QueryError> {
    let get = |name: &str| fields.get(name).map(|v| v.as_str()).unwrap_or_default();
    let supported = |c: u8| c.is_ascii_alphanumeric() || b"_+=,.@-".contains(&c);
    let name = get("RoleSessionName");
    if !(2..=64).contains(&name.len()) || !name.bytes().all(supported) {
        return Err(QueryError::invalid(
            "RoleSessionName must contain 2–64 supported characters.",
        ));
    }
    let external = get("ExternalId");
    if fields.contains_key("ExternalId")
        && (!(2..=1224).contains(&external.len())
            || !external
                .bytes()
                .all(|b| supported(b) || matches!(b, b':' | b'/')))
    {
        return Err(QueryError::invalid(
            "ExternalId must contain 2–1224 supported characters.",
        ));
    }
    let duration = match fields.get("DurationSeconds") {
        None => 3600,
        Some(s) => s
            .parse::<i64>()
            .ok()
            .filter(|v| (900..=43200).contains(v))
            .ok_or_else(|| {
                QueryError::invalid("DurationSeconds must be an integer from 900 to 43200.")
            })?,
    };
    let role = get("RoleArn")
        .strip_prefix(crate::roles::PREFIX)
        .ok_or(DENIED)?;
    if !crate::roles::role_name(role) || role == crate::policy::ADMINISTRATOR {
        return Err(DENIED);
    }
    Ok(Assume {
        role,
        name,
        external,
        duration,
    })
}
pub fn duration_allowed(duration: i64, limit: i64, chained: bool) -> Result<(), QueryError> {
    if duration > limit || chained && duration > 3600 {
        return Err(QueryError::invalid(
            "Duration exceeds the role or role-chaining limit.",
        ));
    }
    Ok(())
}
