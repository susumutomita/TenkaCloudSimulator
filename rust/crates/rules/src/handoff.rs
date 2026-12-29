use crate::access::{active, operator};
use alloc::{format, string::String};
use serde::Serialize;
#[derive(Clone, Serialize)]
pub struct Scope {
    pub region: String,
    #[serde(flatten)]
    pub target: Target,
}

#[derive(Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub enum Target {
    ParameterName(String),
    InventoryInstanceId(String),
    InstanceId(String),
    CloudShell(bool),
}

#[derive(Default)]
pub struct Fields {
    pub region: String,
    pub parameter: Option<String>,
    pub instance: Option<String>,
    pub inventory: Option<String>,
    pub shell: bool,
}

pub struct Route<'a> {
    pub method: &'a str,
    pub path: &'a str,
    pub query: bool,
    pub signed: bool,
    pub origin: bool,
    pub duplicate: bool,
    pub service: &'a [u8],
    pub content: &'a [u8],
    pub target: &'a [u8],
    pub region: &'a [u8],
    pub credentials: bool,
}

fn instance(id: &str) -> bool {
    id.strip_prefix("i-").is_some_and(|s| {
        (8..=32).contains(&s.len()) && s.bytes().all(|b| matches!(b,b'0'..=b'9' | b'a'..=b'f'))
    })
}

fn parameter(name: &str) -> bool {
    name.len() <= 1011
        && name
            .strip_prefix('/')
            .unwrap_or(name)
            .split('/')
            .all(|part| {
                !part.is_empty()
                    && part
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-' | b'.'))
            })
}

impl Scope {
    pub fn validate(fields: Fields, inventory_available: bool) -> Result<Self, &'static str> {
        let Fields {
            region,
            parameter: name,
            instance: id,
            inventory,
            shell,
        } = fields;
        let valid_region = matches!(
            region.as_str(),
            "us-east-1" | "us-west-2" | "ap-northeast-1" | "eu-west-1"
        );
        let target = match (name, id, inventory, shell) {
            (None, None, Some(id), false) => {
                if !inventory_available || !valid_region || !instance(&id) {
                    return Err("Managed inventory destination unavailable");
                }
                Target::InventoryInstanceId(id)
            }
            (None, None, None, true) if valid_region => Target::CloudShell(true),
            (None, Some(id), None, false) if valid_region && instance(&id) => {
                Target::InstanceId(id)
            }
            (Some(name), None, None, false) if valid_region && parameter(&name) => {
                Target::ParameterName(name)
            }
            _ => return Err("Invalid console destination"),
        };
        Ok(Self { region, target })
    }

    pub fn destination(&self) -> String {
        let page = match self.target {
            Target::InventoryInstanceId(_) => "ssm-inventory",
            Target::CloudShell(_) => "cloudshell",
            _ => "home",
        };
        format!("/_simulator/console/#/{page}?region={}", self.region)
    }

    // This is the route boundary. The original STS binding separately enforces the
    // specific parameter, instance, inventory entry and role on every operation.
    pub fn allows(&self, r: Route<'_>) -> bool {
        let Route {
            method,
            path,
            query,
            signed,
            origin,
            duplicate,
            service,
            content,
            target,
            region,
            credentials,
        } = r;
        if method == "GET"
            && (path == "/_simulator/v1/capabilities"
                || path.starts_with("/_simulator/console/")
                || path.starts_with("/_simulator/docs/"))
        {
            return true;
        }
        if query || signed {
            return false;
        }
        match path {
            "/_simulator/v1/cloudshell" => return method == "GET" || origin,
            "/_simulator/v1/cloudshell/channel" => return method == "GET" && origin,
            _ => {}
        }
        if duplicate {
            return false;
        }
        let ssm = method == "POST"
            && path == "/"
            && content == b"application/x-amz-json-1.1"
            && (service.is_empty() || service == b"ssm");
        match self.target {
            Target::CloudShell(_) => false,
            Target::InstanceId(_) => match (method, path) {
                ("POST", "/") => {
                    service == b"ec2"
                        && target.is_empty()
                        && content.starts_with(b"application/x-www-form-urlencoded")
                }
                ("POST", "/_simulator/v1/terminal-control")
                | ("GET", "/_simulator/v1/terminal-readiness") => true,
                ("GET", path) => origin && path.starts_with("/_simulator/v1/terminal-channel/"),
                _ => false,
            },
            Target::InventoryInstanceId(_) => {
                ssm && matches!(
                    target,
                    b"AmazonSSM.PutInventory" | b"AmazonSSM.ListInventoryEntries"
                ) && (region.is_empty() || region == self.region.as_bytes())
                    && !credentials
            }
            Target::ParameterName(_) => {
                ssm && matches!(
                    target,
                    b"AmazonSSM.GetParameter" | b"AmazonSSM.PutParameter"
                )
            }
        }
    }
}

pub fn verified(name: &str, browser: bool, token: bool) -> bool {
    !browser && !token && !name.is_empty() && !operator(name)
}

pub fn login_form(fields: usize, query: bool) -> Result<(), &'static str> {
    if fields == 1 && !query {
        Ok(())
    } else {
        Err("Invalid handoff request")
    }
}

#[derive(Debug, PartialEq, Eq)]
pub enum Denial {
    CredentialsRequired,
    InvalidParticipant,
    InvalidCode,
    ExpiredParent,
}

// The caller samples the clock only after successful STS revalidation.
pub fn issue(revalidated_at: Option<i64>, parent_expires: i64) -> Result<(), Denial> {
    revalidated_at
        .filter(|now| active(*now, parent_expires))
        .map(|_| ())
        .ok_or(Denial::InvalidParticipant)
}

pub fn expires(now: i64, parent: i64) -> i64 {
    parent.min(now.saturating_add(60_000))
}

pub fn validate_code(code: &str) -> Result<(), Denial> {
    (code.len() == 64).then_some(()).ok_or(Denial::InvalidCode)
}

pub fn redeem(now: i64, expires: i64) -> Result<(), Denial> {
    active(now, expires)
        .then_some(())
        .ok_or(Denial::InvalidCode)
}

pub fn browser_expiry(revalidated: bool, parent: i64) -> Result<i64, Denial> {
    revalidated.then_some(parent).ok_or(Denial::ExpiredParent)
}

pub fn activate(now: i64, expires: i64) -> Result<(), Denial> {
    active(now, expires)
        .then_some(())
        .ok_or(Denial::ExpiredParent)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn binding_requires_a_live_participant_and_an_exclusive_credential() {
        assert!(verified("student", false, false));
        assert!(!verified("student", true, false));
        assert!(!verified("student", false, true));
        assert!(!verified(crate::policy::ADMINISTRATOR, false, false));
        assert_eq!(issue(None, 1), Err(Denial::InvalidParticipant));
        assert_eq!(issue(Some(1), 1), Err(Denial::InvalidParticipant));
        assert_eq!(issue(Some(0), 1), Ok(()));
    }

    #[test]
    fn code_and_browser_expire_independently() {
        assert_eq!(expires(9, 100_000), 60_009);
        assert_eq!(expires(9, 20), 20);
        assert_eq!(expires(i64::MAX - 1, i64::MAX), i64::MAX);
        assert_eq!(redeem(20, 20), Err(Denial::InvalidCode));
        assert_eq!(browser_expiry(false, 42), Err(Denial::ExpiredParent));
        assert_eq!(browser_expiry(true, 42), Ok(42));
        assert_eq!(activate(42, 42), Err(Denial::ExpiredParent));
    }
}
