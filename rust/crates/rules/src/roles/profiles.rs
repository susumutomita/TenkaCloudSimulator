//! Native IAM instance profiles have a root path and at most one role.
use super::{ADMINISTRATOR, Error, inline_name, role_name};
use alloc::{collections::BTreeMap, string::String};

pub const PREFIX: &str = "arn:aws:iam::000000000000:instance-profile/";

pub fn fields(action: &str) -> Option<&'static [&'static str]> {
    Some(match action {
        "CreateInstanceProfile" => &["InstanceProfileName", "Path"],
        "GetInstanceProfile" | "DeleteInstanceProfile" => &["InstanceProfileName"],
        "AddRoleToInstanceProfile" | "RemoveRoleFromInstanceProfile" => {
            &["InstanceProfileName", "RoleName"]
        }
        "ListInstanceProfiles" => &["PathPrefix", "Marker", "MaxItems"],
        "ListInstanceProfilesForRole" => &["RoleName", "Marker", "MaxItems"],
        _ => return None,
    })
}
pub fn validate(action: &str, params: &BTreeMap<String, String>) -> Result<usize, Error> {
    if !matches!(
        action,
        "ListInstanceProfiles" | "ListInstanceProfilesForRole"
    ) && !params
        .get("InstanceProfileName")
        .is_some_and(|v| inline_name(v))
    {
        return Err(Error::invalid(
            "Use an instance profile name of 1–128 IAM name characters.",
        ));
    }
    if matches!(
        action,
        "AddRoleToInstanceProfile"
            | "RemoveRoleFromInstanceProfile"
            | "ListInstanceProfilesForRole"
    ) && !params
        .get("RoleName")
        .is_some_and(|v| role_name(v) && !v.eq_ignore_ascii_case(ADMINISTRATOR))
    {
        return Err(Error::invalid(
            "Use a native non-reserved root-path role name.",
        ));
    }
    if ["Path", "PathPrefix"]
        .iter()
        .any(|k| params.get(*k).is_some_and(|p| p != "/"))
    {
        return Err(Error::new(
            "NotImplemented",
            "Only the root instance profile path is supported.",
        ));
    }
    match params.get("MaxItems") {
        None => Ok(100),
        Some(raw) => raw
            .parse::<usize>()
            .ok()
            .filter(|n| (1..=1000).contains(n))
            .ok_or_else(|| Error::invalid("MaxItems must be 1–1000.")),
    }
}
pub fn membership(add: bool, existing: Option<&str>, role: &str) -> Result<(), Error> {
    match (add, existing) {
        (true, Some(id)) if id == role => Err(Error::new(
            "EntityAlreadyExists",
            "The role is already in the instance profile.",
        )),
        (true, Some(_)) => Err(Error::limit(
            "An instance profile can contain only one role.",
        )),
        (false, id) if id != Some(role) => {
            Err(Error::missing("The role is not in this instance profile."))
        }
        _ => Ok(()),
    }
}
