//! App Engine: what the IDs, the variables and the traffic of an application
//! may be.
pub mod firewall;
pub mod locations;
pub mod source;
pub mod traffic;
use alloc::{collections::BTreeMap, format, string::String};

use locations::{LOCATIONS, Location};

pub fn location(id: &str) -> Option<&'static Location> {
    LOCATIONS.iter().find(|l| l.id == id)
}

/// The IDs of projects, services and versions.
pub fn valid_id(id: &str) -> bool {
    (1..=63).contains(&id.len())
        && !id.starts_with('-')
        && !id.ends_with('-')
        && id
            .bytes()
            .all(|b| matches!(b, b'a'..=b'z' | b'0'..=b'9' | b'-'))
}

/// The variables that a version gives to its code. The runtime sets the
/// reserved ones.
pub fn environment(variables: &BTreeMap<String, String>) -> Result<(), String> {
    for (name, value) in variables {
        let reserved = name.starts_with("GAE_")
            || name.starts_with("X_GOOGLE_")
            || matches!(name.as_str(), "GOOGLE_CLOUD_PROJECT" | "PORT");
        let named = (1..=128).contains(&name.len())
            && !name.as_bytes()[0].is_ascii_digit()
            && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_');
        if reserved || !named || value.contains('\0') {
            return Err(format!(
                "Environment variable {name} is invalid or reserved (GAE_*, X_GOOGLE_*, GOOGLE_CLOUD_PROJECT and PORT are set by the runtime)."
            ));
        }
    }
    let size: usize = variables.iter().map(|(k, v)| k.len() + v.len()).sum();
    if variables.len() > 32 || size > 4096 {
        return Err("envVariables is limited locally to 32 variables and 4 KiB.".into());
    }
    Ok(())
}
