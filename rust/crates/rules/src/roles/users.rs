//! Local IAM user metadata is independent of simulator authentication.
use super::{ADMINISTRATOR, Error, inline_name};
pub const PREFIX: &str = "arn:aws:iam::000000000000:user/";
pub fn fields(action: &str) -> Option<&'static [&'static str]> {
    Some(match action {
        "CreateUser" => &["UserName", "Path"],
        "ListUsers" => &["PathPrefix", "Marker", "MaxItems"],
        "CreateAccessKey" => &["UserName"],
        "ListAccessKeys" => &["UserName", "Marker", "MaxItems"],
        "UpdateAccessKey" => &["UserName", "AccessKeyId", "Status"],
        _ => return None,
    })
}
pub fn name(raw: &str) -> bool {
    raw.len() <= 64 && inline_name(raw) && !raw.eq_ignore_ascii_case(ADMINISTRATOR)
}
pub fn id(raw: &str) -> bool {
    (16..=128).contains(&raw.len()) && raw.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
}
pub fn status(value: &str) -> bool {
    matches!(value, "Active" | "Inactive")
}
pub fn validate(action: &str, user: &str, path: Option<&str>) -> Result<(), Error> {
    if action != "ListUsers" && !name(user) {
        return Err(Error::invalid(
            "Specify an explicit non-reserved IAM user name.",
        ));
    }
    if path.is_some_and(|p| p != "/") {
        return Err(Error::new(
            "NotImplemented",
            "Only the root IAM user path is supported.",
        ));
    }
    Ok(())
}
pub fn update(key: &str, value: &str) -> Result<(), Error> {
    if !id(key) || !status(value) {
        return Err(Error::invalid(
            "Specify a valid AccessKeyId and Active or Inactive status.",
        ));
    }
    Ok(())
}
