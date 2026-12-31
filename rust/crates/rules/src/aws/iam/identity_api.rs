//! Admission order for the simulator identity API.
use crate::{identity::valid_principal, policy::is_administrator};

pub const LIMIT: usize = 32 << 10;
pub enum Operation<'a> {
    List,
    Get(&'a str),
    Put(&'a str, bool),
    Delete(&'a str),
}
pub fn operation<'a>(
    principal: &str,
    path: &'a str,
    method: &str,
    condition: &[u8],
    size: usize,
) -> Result<Operation<'a>, (u16, &'static str)> {
    if !principal.is_empty() && !is_administrator(principal) {
        return Err((
            403,
            "Only simulator-admin can manage identity policy state.",
        ));
    }
    if path == "/_simulator/v1/iam/principals" {
        return if method == "GET" {
            Ok(Operation::List)
        } else {
            Err((405, "Use GET to list principals."))
        };
    }
    let name=path.strip_prefix("/_simulator/v1/iam/principals/").and_then(|p|p.strip_suffix("/policy")).filter(|v|valid_principal(v)).ok_or((400,"Use /_simulator/v1/iam/principals/{name}/policy with a non-reserved 1–64 character name."))?;
    match method {
        "GET" => Ok(Operation::Get(name)),
        "DELETE" => Ok(Operation::Delete(name)),
        "PUT" if !matches!(condition, b"" | b"*") => Err((
            400,
            "Only If-None-Match: * is supported for identity creation.",
        )),
        "PUT" if size > LIMIT => Err((413, "Policies are limited to 32 KiB.")),
        "PUT" => Ok(Operation::Put(name, condition == b"*")),
        _ => Err((405, "Use GET, PUT or DELETE.")),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn actor_before_path_and_condition_before_size() {
        assert!(matches!(
            operation("student", "", "GET", b"", 0),
            Err((403, _))
        ));
        let path = "/_simulator/v1/iam/principals/alice/policy";
        assert!(matches!(
            operation("", path, "PUT", b"x", LIMIT + 1),
            Err((400, _))
        ));
        assert!(matches!(
            operation("", path, "PUT", b"*", LIMIT + 1),
            Err((413, _))
        ));
        assert!(matches!(
            operation("", path, "PUT", b"*", LIMIT),
            Ok(Operation::Put("alice", true))
        ));
    }
}
