//! Selection and limits for project and location-scoped catalog metadata.
use super::{NUMBER, OWNER, PROJECT};

pub const ID_PATTERN: &str = "^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$";
pub const CATALOG_PATTERN: &str = "^[A-Za-z0-9_][A-Za-z0-9_-]{0,127}$";
pub const REQUEST_LIMIT: usize = 256 << 10;
pub const DOCUMENT_LIMIT: usize = 64 << 10;
pub const STORAGE_LIMIT: i64 = 32 << 20;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Action {
    Create,
    Get,
    List,
    Patch,
    Delete,
}

impl Action {
    pub fn select(
        api: &str,
        collection: &str,
        kind: &str,
        definition_only: bool,
        has_hooks: bool,
    ) -> Option<Self> {
        if !definition_only || has_hooks {
            return None;
        }
        if (api, collection) == ("biglake.v1", "catalogs") {
            return match kind {
                "create" => Some(Self::Create),
                "get" => Some(Self::Get),
                "list" => Some(Self::List),
                _ => None,
            };
        }
        if (api, collection) != ("logging.v2", "exclusions") {
            return None;
        }
        match kind {
            "create" => Some(Self::Create),
            "get" => Some(Self::Get),
            "list" => Some(Self::List),
            "patch" => Some(Self::Patch),
            "delete" => Some(Self::Delete),
            _ => None,
        }
    }
    pub fn permission(self) -> &'static str {
        match self {
            Self::Create => "create",
            Self::Get => "get",
            Self::List => "list",
            Self::Patch => "update",
            Self::Delete => "delete",
        }
    }
}

pub fn authorized(selected: &str, console_scoped: bool, project: &str) -> bool {
    !console_scoped && selected == OWNER && matches!(project, PROJECT | NUMBER)
}

pub fn valid_location(location: &str) -> bool {
    matches!(
        location,
        "global" | "us-central1" | "us-east1" | "us-west1" | "europe-west1" | "asia-northeast1"
    )
}

pub fn valid_id(api: &str, id: &str) -> bool {
    if api == "biglake" {
        return !id.is_empty()
            && id.len() <= 128
            && !id.starts_with('-')
            && id
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'));
    }
    id.len() <= 100
        && id.as_bytes().first().is_some_and(u8::is_ascii_alphanumeric)
        && id
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'_' | b'.' | b'-'))
}
