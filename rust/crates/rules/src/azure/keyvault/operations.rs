//! The operations by their names in the official specification, and how a
//! request names one.
use super::{Kind, Refusal, Result, VERSIONS, bad, refuse};
use crate::policy::{equal_fold, lower};
use alloc::{format, string::String};

/// A cryptographic operation of a key.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Use {
    Encrypt,
    Decrypt,
    Sign,
    Verify,
    Wrap,
    Unwrap,
}

impl Use {
    /// As the operation is called in the key_ops of a key.
    pub fn name(self) -> &'static str {
        match self {
            Self::Encrypt => "encrypt",
            Self::Decrypt => "decrypt",
            Self::Sign => "sign",
            Self::Verify => "verify",
            Self::Wrap => "wrapKey",
            Self::Unwrap => "unwrapKey",
        }
    }
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Action {
    List,
    ListDeleted,
    ListVersions,
    SetSecret,
    GetSecret,
    CreateKey,
    ImportKey,
    RotateKey,
    GetKey,
    Use(Use),
    Update,
    Delete,
    GetDeleted,
    Purge,
    Recover,
    /// A backup holds key material in a form that only Azure can protect, and
    /// the others need an HSM or a schedule.
    Refuse,
}

impl Action {
    pub fn has_body(self) -> bool {
        matches!(
            self,
            Self::SetSecret | Self::CreateKey | Self::ImportKey | Self::Use(_) | Self::Update
        )
    }

    fn has_pages(self) -> bool {
        matches!(self, Self::List | Self::ListDeleted | Self::ListVersions)
    }
}

#[derive(Debug)]
pub struct Operation {
    pub id: &'static str,
    method: &'static str,
    /// A literal part of a path stands before a name in braces.
    pub path: &'static str,
    pub action: Action,
}

const fn op(
    id: &'static str,
    method: &'static str,
    path: &'static str,
    action: Action,
) -> Operation {
    Operation {
        id,
        method,
        path,
        action,
    }
}

const SECRET: &str = "/secrets/{secret-name}";
const SECRET_VERSION: &str = "/secrets/{secret-name}/{secret-version}";
const DELETED_SECRET: &str = "/deletedsecrets/{secret-name}";
const KEY: &str = "/keys/{key-name}";
const KEY_VERSION: &str = "/keys/{key-name}/{key-version}";
const DELETED_KEY: &str = "/deletedkeys/{key-name}";
const POLICY: &str = "/keys/{key-name}/rotationpolicy";

#[rustfmt::skip]
const OPERATIONS: &[Operation] = &[
    op("GetSecrets", "GET", "/secrets", Action::List),
    op("SetSecret", "PUT", SECRET, Action::SetSecret),
    op("DeleteSecret", "DELETE", SECRET, Action::Delete),
    op("GetSecretVersions", "GET", "/secrets/{secret-name}/versions", Action::ListVersions),
    op("GetSecret", "GET", SECRET_VERSION, Action::GetSecret),
    op("UpdateSecret", "PATCH", SECRET_VERSION, Action::Update),
    op("GetDeletedSecrets", "GET", "/deletedsecrets", Action::ListDeleted),
    op("GetDeletedSecret", "GET", DELETED_SECRET, Action::GetDeleted),
    op("PurgeDeletedSecret", "DELETE", DELETED_SECRET, Action::Purge),
    op("RecoverDeletedSecret", "POST", "/deletedsecrets/{secret-name}/recover", Action::Recover),
    op("GetKeys", "GET", "/keys", Action::List),
    op("ImportKey", "PUT", KEY, Action::ImportKey),
    op("DeleteKey", "DELETE", KEY, Action::Delete),
    op("CreateKey", "POST", "/keys/{key-name}/create", Action::CreateKey),
    op("RotateKey", "POST", "/keys/{key-name}/rotate", Action::RotateKey),
    op("GetKeyVersions", "GET", "/keys/{key-name}/versions", Action::ListVersions),
    op("GetKeyRotationPolicy", "GET", POLICY, Action::Refuse),
    op("UpdateKeyRotationPolicy", "PUT", POLICY, Action::Refuse),
    op("GetKeyAttestation", "GET", "/keys/{key-name}/{key-version}/attestation", Action::Refuse),
    op("GetKey", "GET", KEY_VERSION, Action::GetKey),
    op("UpdateKey", "PATCH", KEY_VERSION, Action::Update),
    op("encrypt", "POST", "/keys/{key-name}/{key-version}/encrypt", Action::Use(Use::Encrypt)),
    op("decrypt", "POST", "/keys/{key-name}/{key-version}/decrypt", Action::Use(Use::Decrypt)),
    op("sign", "POST", "/keys/{key-name}/{key-version}/sign", Action::Use(Use::Sign)),
    op("verify", "POST", "/keys/{key-name}/{key-version}/verify", Action::Use(Use::Verify)),
    op("wrapKey", "POST", "/keys/{key-name}/{key-version}/wrapkey", Action::Use(Use::Wrap)),
    op("unwrapKey", "POST", "/keys/{key-name}/{key-version}/unwrapkey", Action::Use(Use::Unwrap)),
    op("GetDeletedKeys", "GET", "/deletedkeys", Action::ListDeleted),
    op("GetDeletedKey", "GET", DELETED_KEY, Action::GetDeleted),
    op("PurgeDeletedKey", "DELETE", DELETED_KEY, Action::Purge),
    op("RecoverDeletedKey", "POST", "/deletedkeys/{key-name}/recover", Action::Recover),
    op("RestoreSecret", "POST", "/secrets/restore", Action::Refuse),
    op("BackupSecret", "POST", "/secrets/{secret-name}/backup", Action::Refuse),
    op("RestoreKey", "POST", "/keys/restore", Action::Refuse),
    op("BackupKey", "POST", "/keys/{key-name}/backup", Action::Refuse),
    op("release", "POST", "/keys/{key-name}/{key-version}/release", Action::Refuse),
    op("securewrapkey", "POST", "/keys/{key-name}/{key-version}/securewrapkey", Action::Refuse),
    op("secureunwrapkey", "POST", "/keys/{key-name}/{key-version}/secureunwrapkey", Action::Refuse),
    op("GetRandomBytes", "POST", "/rng", Action::Refuse),
];

/// The names of the served operations.
pub fn served() -> impl Iterator<Item = &'static str> {
    OPERATIONS
        .iter()
        .filter(|o| o.action != Action::Refuse)
        .map(|o| o.id)
}

#[derive(Debug)]
pub struct Target {
    pub operation: &'static Operation,
    pub kind: Kind,
    pub name: String,
    /// Empty for the latest version.
    pub version: String,
}

/// The name and the version, when the path is one of the pattern. The version
/// can be missing or empty. Only names and versions are data: the other parts
/// have no letter case.
fn matches<'a>(pattern: &str, parts: &[&'a str]) -> Option<(&'a str, &'a str)> {
    let words = || pattern.split('/').skip(1);
    let count = words().count();
    let versioned = words().any(|word| word.ends_with("-version}"));
    let short = versioned && parts.len() + 1 == count;
    if parts.len() != count && !short {
        return None;
    }
    let mut parts = parts.iter();
    let (mut name, mut version) = ("", "");
    for word in words() {
        if word.ends_with("-version}") {
            if !short {
                version = parts.next()?;
            }
            continue;
        }
        let part = parts.next()?;
        if word.ends_with("-name}") {
            name = part;
        } else if !equal_fold(word, part) {
            return None;
        }
    }
    Some((name, version))
}

/// The operation that the method and the decoded parts of the path name.
pub fn route(method: &str, parts: &[&str]) -> Result<Target> {
    let mut known = false;
    for operation in OPERATIONS {
        let Some((name, version)) = matches(operation.path, parts) else {
            continue;
        };
        known = true;
        if operation.method != method {
            continue;
        }
        if operation.action == Action::Refuse {
            return Err(refuse(
                501,
                "NotImplemented",
                format!(
                    "The simulator does not have the operation {}.",
                    operation.id
                ),
            ));
        }
        if operation.path.contains("-name}") && !named(name) {
            return Err(bad("A name has 1 to 127 letters, digits and hyphens."));
        }
        return Ok(Target {
            operation,
            kind: if operation.path.contains("keys") {
                Kind::Keys
            } else {
                Kind::Secrets
            },
            name: name.into(),
            version: lower(version),
        });
    }
    Err(if known {
        refuse(405, "MethodNotAllowed", "The method is not allowed here.")
    } else if parts.first().is_some_and(|first| {
        [
            "certificates",
            "deletedcertificates",
            "storage",
            "deletedstorage",
        ]
        .contains(&lower(first).as_str())
    }) {
        refuse(
            501,
            "NotImplemented",
            "The simulator has no certificates and no storage account keys.",
        )
    } else {
        refuse(404, "NotFound", "There is no such operation.")
    })
}

fn named(name: &str) -> bool {
    (1..=127).contains(&name.len()) && name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'-')
}

impl Operation {
    /// Check the names and the values of the query.
    pub fn check_query(&self, query: &[(String, String)]) -> Result<()> {
        let known = |name: &str| {
            name == "api-version"
                || self.action.has_pages() && ["maxresults", "$skiptoken"].contains(&name)
        };
        for (i, (name, _)) in query.iter().enumerate() {
            if !known(name) || query[..i].iter().any(|(other, _)| other == name) {
                return Err(bad(format!(
                    "The operation {} does not have one of the query parameters, or it is given twice.",
                    self.id
                )));
            }
        }
        let version = query.iter().find(|(name, _)| name == "api-version");
        if !version.is_some_and(|(_, version)| VERSIONS.contains(&version.as_str())) {
            return Err(bad(format!(
                "The query parameter api-version must be one of {}.",
                VERSIONS.join(", ")
            )));
        }
        Ok(())
    }

    /// Check that the request has a JSON body only where one belongs.
    pub fn check_body(&self, empty: bool, content_type: &str) -> Result<()> {
        if empty {
            return Ok(());
        }
        if !self.action.has_body() {
            return Err(bad(format!(
                "The operation {} has no request body.",
                self.id
            )));
        }
        if !content_type.contains("json") {
            return Err(unsupported_media());
        }
        Ok(())
    }
}

fn unsupported_media() -> Refusal {
    refuse(
        415,
        "UnsupportedMediaType",
        "The request body must be JSON.",
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    fn outcome(request: &str) -> core::result::Result<(&'static str, String, String), u16> {
        let (method, path) = request.split_once(" /").unwrap();
        let parts = path.split('/').collect::<alloc::vec::Vec<_>>();
        route(method, &parts)
            .map(|t| (t.operation.id, t.name, t.version))
            .map_err(|e| e.status)
    }

    #[test]
    fn a_version_can_be_missing_and_names_have_their_case() {
        let found = |id, name: &str, version: &str| Ok((id, name.into(), version.into()));
        for (request, want) in [
            ("GET /Secrets/Pass/", found("GetSecret", "Pass", "")),
            ("GET /secrets/restore", found("GetSecret", "restore", "")),
            ("GET /secrets/Pass/ABC", found("GetSecret", "Pass", "abc")),
            ("GET /KEYS/k/Versions", found("GetKeyVersions", "k", "")),
            ("POST /keys/k/wrapKey", found("wrapKey", "k", "")),
            ("POST /keys/k//wrapkey", found("wrapKey", "k", "")),
            ("POST /keys/k/create", found("CreateKey", "k", "")),
            ("POST /secrets/restore", Err(501)),
            ("GET /keys/k/rotationpolicy", Err(501)),
            ("GET /Certificates/x", Err(501)),
            ("GET /secrets/", Err(400)),
            ("GET /secrets/a_b", Err(400)),
            ("DELETE /secrets/a/versions", Err(405)),
            ("GET /secrets/a/b/c", Err(404)),
            ("GET /", Err(404)),
        ] {
            assert_eq!(outcome(request), want, "{request}");
        }
        assert_eq!(served().count(), 28);
    }

    #[test]
    fn a_query_has_each_known_name_once() {
        let check = |id: &str, query: &[(&str, &str)]| {
            let operation = OPERATIONS.iter().find(|o| o.id == id).unwrap();
            let query = query
                .iter()
                .map(|(k, v)| ((*k).into(), (*v).into()))
                .collect::<alloc::vec::Vec<_>>();
            operation.check_query(&query).is_ok()
        };
        let version = ("api-version", "7.6");
        assert!(check("GetKeys", &[version, ("$skiptoken", "x")]));
        assert!(!check("GetKey", &[version, ("$skiptoken", "x")]));
        assert!(!check("GetKeys", &[version, version]));
        assert!(!check("GetKeys", &[("api-version", "7.5")]));
        assert!(!check("GetKeys", &[]));
    }
}
