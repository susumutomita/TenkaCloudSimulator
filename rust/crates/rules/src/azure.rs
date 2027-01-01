//! Standalone Azure fixtures may not adopt existing unbound state.
pub mod blob;
pub mod dataplane;
pub mod expression;
pub mod groups;
pub mod keyvault;
pub mod queue;
pub mod table;
use alloc::string::String;
pub const ENV: &str = "local";
pub const ACCOUNT: &str = "tenkacloudlocal";
pub const OWNER: &str = "simulator-admin";
pub const SUBSCRIPTION: &str = "00000000-0000-4000-8000-000000000001";
pub const TENANT: &str = "00000000-0000-4000-8000-000000000000";
pub const CURSOR_BYTES: usize = 32;
pub const MAX_ACCOUNTS: i64 = 1000;
type Check<T = ()> = Result<T, &'static str>;

#[derive(Debug, PartialEq, Eq)]
pub enum Binding {
    Keep,
    Create,
}

pub fn parents(dangling: bool) -> Check {
    if dangling {
        return Err("orphan Azure account/container state preserved; no automatic adoption");
    }
    Ok(())
}

pub fn account(saved: Option<(&str, i64)>) -> Check<Binding> {
    match saved {
        None => Ok(Binding::Create),
        Some((OWNER, size)) if size == CURSOR_BYTES as i64 => Ok(Binding::Keep),
        Some(_) => {
            Err("Azure account ownership or cursor secret drift; preserved for explicit repair")
        }
    }
}

pub fn capacity(count: i64) -> Check {
    if count >= MAX_ACCOUNTS {
        return Err("local Azure account fixture limit reached");
    }
    Ok(())
}

/// Why a storage service does not do what a request asks.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Refusal {
    pub status: u16,
    pub code: &'static str,
    pub text: &'static str,
}

const fn refuse(status: u16, code: &'static str, text: &'static str) -> Refusal {
    Refusal { status, code, text }
}

pub fn account_name(name: &str) -> bool {
    (3..=24).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
}

/// The names of containers and queues.
pub fn resource_name(name: &str) -> bool {
    (3..=63).contains(&name.len())
        && !name.starts_with('-')
        && !name.ends_with('-')
        && !name.contains("--")
        && name
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

/// Whether one more storage account may get a name that the catalog chose.
pub fn create_account(name: &str, accounts: i64, taken: bool) -> Result<(), Refusal> {
    if !account_name(name) {
        return Err(refuse(
            400,
            "AccountNameInvalid",
            "A storage account name has 3 to 24 lower-case letters and digits.",
        ));
    }
    if taken {
        return Err(refuse(
            409,
            "StorageAccountAlreadyTaken",
            "The storage account name is already taken.",
        ));
    }
    if accounts >= MAX_ACCOUNTS {
        return Err(refuse(
            409,
            "SimulatorQuotaExceeded",
            "Local storage account budget exceeded.",
        ));
    }
    Ok(())
}

pub struct StorageScope {
    pub account: String,
    pub environment: String,
    pub owner: String,
}

impl StorageScope {
    fn matches(&self) -> bool {
        self.account == ACCOUNT && self.environment == ENV && self.owner == OWNER
    }
}

pub fn queue(saved: Option<&StorageScope>) -> Check<Binding> {
    match saved {
        None => Ok(Binding::Create),
        Some(scope) if scope.matches() => Ok(Binding::Keep),
        _ => Err("Queue account/environment/owner drift"),
    }
}

pub fn empty_queue_scope(occupied: bool) -> Check {
    if occupied {
        return Err("Queue scope missing with existing data; explicit repair required");
    }
    Ok(())
}

pub fn queue_written(saved: Option<&StorageScope>) -> Check {
    if !saved.is_some_and(StorageScope::matches) {
        return Err("Queue scope insert postcondition failed");
    }
    Ok(())
}

pub fn arm(subscription: &str, tenant: &str, owner: &str) -> Check {
    if subscription != SUBSCRIPTION || tenant != TENANT || owner != OWNER {
        return Err(
            "azure ARM subscription, tenant or owner drift; the persisted binding is preserved for explicit repair",
        );
    }
    Ok(())
}

pub fn table(scope: &StorageScope) -> Check {
    if !scope.matches() {
        return Err(
            "the tables in the state file belong to another account, environment or owner of Azure Table Storage",
        );
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn missing_scopes_and_owner_changes_are_distinct() {
        assert_eq!(queue(None), Ok(Binding::Create));
        assert!(queue_written(None).is_err());
        assert!(empty_queue_scope(true).is_err());
        let scope = StorageScope {
            account: ACCOUNT.into(),
            environment: ENV.into(),
            owner: "other".into(),
        };
        assert!(queue(Some(&scope)).is_err());
        assert!(table(&scope).is_err());
        assert_eq!(account(Some((OWNER, 32))), Ok(Binding::Keep));
        assert!(account(Some((OWNER, 31))).is_err());
        assert!(capacity(1000).is_err());
    }
}

pub mod appconfig;
