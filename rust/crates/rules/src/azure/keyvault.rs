//! Azure Key Vault: which operations exist, what a vault and a key allow, the
//! bounds, and the words of every refusal. No word holds a part of a body.
pub mod keys;
pub mod operations;
pub mod settings;
use alloc::{borrow::Cow, format, string::String};
pub use operations::{Action, Operation, Target, Use, route};
pub use settings::{Attributes, Settings};

pub const RESOURCE_TYPE: &str = "Microsoft.KeyVault/vaults";
/// The served versions, the newest first. Their operations and members are the
/// same here: they differ in certificates, symmetric and external keys only.
pub const VERSIONS: [&str; 3] = ["2026-04-01", "2025-07-01", "7.6"];
/// Holds a secret and its tags of the largest size in the longest spelling.
pub const MAX_REQUEST: usize = 256 << 10;
/// A request that waits longer to make a key is told to come again.
pub const MAX_WAIT_SECONDS: u64 = 10;

/// Of one kind in one vault, with the deleted ones.
pub const MAX_OBJECTS: i64 = 100;
pub const MAX_VERSIONS: i64 = 100;
const MAX_VAULT_BYTES: i64 = 8 << 20;
const MAX_STORED_BYTES: i64 = 32 << 20;
/// Is counted for every version besides its content.
const ROW_BYTES: usize = 256;
pub const MAX_PAGE: usize = 25;

/// The limits of the service, for its users.
pub const BOUNDS: [&str; 6] = [
    "API versions 2026-04-01, 2025-07-01 and 7.6. Microsoft Entra tokens, roles and access policies are not checked: only the configured local owner may call the vaults. A vault with publicNetworkAccess Disabled or the default network action Deny refuses every request with 403.",
    "Secret values and private keys are stored without encryption in the state file, which the simulator creates with mode 0600. On Windows this mode has no effect. There is no HSM. Use dummy values only.",
    "A vault must exist in the resource catalog. Deleting it, or its resource group, deletes its secrets and keys at once, also with purge protection.",
    "100 secrets and 100 keys in a vault, with the deleted ones, 100 versions of each, 8 MiB in a vault and 32 MiB in all vaults, 25 KB for a secret value, 25 items on a page. One key is made at a time; a request that waits for 10 seconds gets 429.",
    "Software keys only: RSA with 2048, 3072 or 4096 bits, and EC with the curves P-256, P-384 and P-521. HSM keys, symmetric keys, the curve P-256K, exportable keys and key release do not exist.",
    "RotateKey makes a new version on request. Rotation policies, certificates, storage account keys, backup and restore, events and request quotas do not exist.",
];

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Refusal {
    pub status: u16,
    pub code: &'static str,
    /// Says more than the code, or is empty.
    pub inner: &'static str,
    pub message: Cow<'static, str>,
}
type Result<T> = core::result::Result<T, Refusal>;

pub fn refuse(status: u16, code: &'static str, message: impl Into<Cow<'static, str>>) -> Refusal {
    Refusal {
        status,
        code,
        inner: "",
        message: message.into(),
    }
}

pub fn bad(message: impl Into<Cow<'static, str>>) -> Refusal {
    refuse(400, "BadParameter", message)
}

fn forbidden(inner: &'static str, message: impl Into<Cow<'static, str>>) -> Refusal {
    Refusal {
        inner,
        ..refuse(403, "Forbidden", message)
    }
}

fn full(message: impl Into<Cow<'static, str>>) -> Refusal {
    refuse(409, "QuotaExceeded", message)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Kind {
    Secrets,
    Keys,
}

impl Kind {
    pub fn name(self) -> &'static str {
        match self {
            Self::Secrets => "secrets",
            Self::Keys => "keys",
        }
    }

    /// Nothing has this name or version, or it is in the other state.
    pub fn missing(self, deleted: bool) -> Refusal {
        let (code, what) = match self {
            Self::Secrets => ("SecretNotFound", "secret"),
            Self::Keys => ("KeyNotFound", "key"),
        };
        let state = if deleted { "deleted " } else { "" };
        refuse(
            404,
            code,
            format!("A {state}{what} with this name or version was not found in this key vault."),
        )
    }

    /// Whether the vault, which has `count` objects, takes one more.
    pub fn object_fits(self, count: i64) -> Result<()> {
        if count < MAX_OBJECTS {
            return Ok(());
        }
        let name = self.name();
        Err(full(format!(
            "The simulator keeps at most {MAX_OBJECTS} {name} in a vault, with the deleted ones. Purge one."
        )))
    }
}

pub fn no_vault() -> Refusal {
    refuse(
        404,
        "VaultNotFound",
        format!(
            "There is no such key vault. Create it through Azure Resource Manager as {RESOURCE_TYPE}."
        ),
    )
}

/// Every caller comes over the public endpoint, which these settings close.
pub fn reachable(network: &super::dataplane::Network) -> Result<()> {
    if network.private {
        return Err(forbidden(
            "ForbiddenByConnection",
            "Public network access is disabled and request is not from a trusted service nor via an approved private link.",
        ));
    }
    if network.firewall {
        return Err(forbidden(
            "ForbiddenByFirewall",
            "Client address is not authorized and caller is not a trusted service.",
        ));
    }
    Ok(())
}

pub fn busy() -> Refusal {
    refuse(
        429,
        "Throttled",
        "The simulator makes one key at a time. Try again later.",
    )
}

/// The key that an operation needs was another one at each look.
pub fn raced() -> Refusal {
    refuse(409, "Conflict", "The key was changed by another request.")
}

/// A name that cannot take a new version.
pub fn recoverable() -> Refusal {
    Refusal {
        inner: "ObjectIsDeletedButRecoverable",
        ..refuse(
            409,
            "Conflict",
            "An object with this name is deleted but recoverable. Its name can be used again after it was recovered or purged.",
        )
    }
}

/// Whether an object, which has `count` versions, takes one more.
pub fn version_fits(count: i64) -> Result<()> {
    if count < MAX_VERSIONS {
        return Ok(());
    }
    Err(full(format!(
        "The simulator keeps at most {MAX_VERSIONS} versions of an object."
    )))
}

/// What a version counts besides its secret value or private key. `tags` and
/// `public` are the lengths of their stored texts.
pub fn size(content_type: Option<&str>, tags: usize, public: usize) -> usize {
    ROW_BYTES + tags + public + content_type.map_or(0, str::len)
}

/// Whether the content of this vault and of all vaults is within the budget.
/// One vault cannot use up the budget of all.
pub fn within_budget(here: i64, all: i64) -> Result<()> {
    if here > MAX_VAULT_BYTES || all > MAX_STORED_BYTES {
        return Err(full(
            "The simulator keeps at most 8 MiB in a vault and 32 MiB in all vaults, with the deleted objects.",
        ));
    }
    Ok(())
}

/// How many items a page has, and after which one it starts.
pub fn page(size: Option<&str>, after: Option<&str>) -> Result<(usize, i64)> {
    let size = match size {
        None => MAX_PAGE,
        Some(text) => text
            .parse()
            .ok()
            .filter(|n| (1..=MAX_PAGE).contains(n))
            .ok_or_else(|| {
                bad(format!(
                    "The query parameter maxresults is 1 to {MAX_PAGE}."
                ))
            })?,
    };
    let after = match after {
        None => 0,
        Some(text) => text
            .parse()
            .ok()
            .filter(|n| *n >= 0)
            .ok_or_else(|| bad("The query parameter $skiptoken must be that of a nextLink."))?,
    };
    Ok((size, after))
}

/// How a vault treats what is deleted in it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Retention {
    soft: bool,
    protected: bool,
    days: i64,
}

impl Retention {
    /// The three are properties of the vault in the resource catalog. A vault
    /// with purge protection keeps deleted objects whatever `soft` says.
    pub fn new(soft: Option<bool>, protected: bool, days: Option<i64>) -> Self {
        Self {
            soft: protected || soft.unwrap_or(true),
            protected,
            days: days.unwrap_or(90),
        }
    }

    /// The recovery level of the objects, and for how many days it holds.
    pub fn level(self) -> (String, i64) {
        if !self.soft {
            return ("Purgeable".into(), 0);
        }
        let mut level = String::new();
        if self.days < 90 {
            level.push_str("Customized");
        }
        level.push_str("Recoverable");
        if !self.protected {
            level.push_str("+Purgeable");
        }
        (level, self.days)
    }

    /// When an object that is deleted now is purged. Without a time it is gone
    /// at once.
    pub fn purge_time(self, now: i64) -> Option<i64> {
        self.soft.then(|| now + self.days * 24 * 60 * 60)
    }

    pub fn purge(self) -> Result<()> {
        if self.protected {
            return Err(forbidden(
                "PurgeProtected",
                "The vault has purge protection. The object is purged at the end of its retention period.",
            ));
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn protection_counts_more_than_soft_delete() {
        let level = |soft, protected, days| Retention::new(soft, protected, days).level();
        assert_eq!(
            level(None, false, None),
            ("Recoverable+Purgeable".into(), 90)
        );
        assert_eq!(
            level(Some(false), true, Some(7)),
            ("CustomizedRecoverable".into(), 7)
        );
        assert_eq!(level(Some(false), false, Some(7)), ("Purgeable".into(), 0));
        let kept = Retention::new(None, true, Some(7));
        assert_eq!(kept.purge_time(1), Some(604_801));
        assert!(kept.purge().is_err());
        assert_eq!(Retention::new(Some(false), false, None).purge_time(1), None);
    }

    #[test]
    fn bounds_hold_at_their_edges() {
        assert!(Kind::Keys.object_fits(99).is_ok() && Kind::Keys.object_fits(100).is_err());
        assert!(version_fits(99).is_ok() && version_fits(100).is_err());
        assert!(within_budget(8 << 20, 32 << 20).is_ok());
        assert!(within_budget((8 << 20) + 1, 9 << 20).is_err());
        assert!(within_budget(1, (32 << 20) + 1).is_err());
        assert_eq!(page(Some("25"), Some("7")), Ok((25, 7)));
        assert_eq!(page(None, None), Ok((25, 0)));
        for (size, after) in [
            ("0", "0"),
            ("26", "0"),
            ("x", "0"),
            ("", "0"),
            ("1", "-1"),
            ("1", ""),
        ] {
            assert!(page(Some(size), Some(after)).is_err(), "{size} {after}");
        }
    }
}
