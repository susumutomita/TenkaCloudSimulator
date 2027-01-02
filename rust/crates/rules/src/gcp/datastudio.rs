//! Visibility and search rules for synthetic Data Studio assets.
use super::rest::{Refusal, invalid};
use crate::policy::lower;
use alloc::{borrow::ToOwned, collections::BTreeMap, format, string::String, vec::Vec};
use core::ops::Range;
use serde::{Deserialize, Serialize};

/// Also the documented default size of a page.
pub const MAX_PAGE: usize = 1000;
const MAX_WORDS: usize = 50;

/// A basic role. Each one can do all that the roles below it can. The database
/// keeps the numbers.
#[derive(Clone, Copy, Debug, Default, Deserialize, Eq, Ord, PartialEq, PartialOrd, Serialize)]
#[serde(into = "u8", try_from = "u8")]
pub enum Role {
    #[default]
    None,
    Viewer,
    Editor,
    Owner,
}

impl From<Role> for u8 {
    fn from(role: Role) -> Self {
        role as u8
    }
}
impl TryFrom<u8> for Role {
    type Error = &'static str;
    fn try_from(number: u8) -> Result<Self, Self::Error> {
        [Self::None, Self::Viewer, Self::Editor, Self::Owner]
            .get(usize::from(number))
            .copied()
            .ok_or("a role that does not exist")
    }
}

/// The documented Asset message.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Asset {
    pub name: String,
    pub asset_type: String,
    pub title: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    pub owner: String,
    pub creator: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub folder: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub workspace: String,
    pub trashed: bool,
    pub create_time: String,
    pub update_time: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub update_by_me_time: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub last_view_by_me_time: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub last_access_time: String,
}

pub fn is_name(name: &str) -> bool {
    (1..=100).contains(&name.len())
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
}

/// Who may use an asset beside its owner. A member has one role and a link at
/// most one, so no stored value can say otherwise.
#[derive(Clone, Debug, Default, Deserialize, Serialize)]
#[serde(default, rename_all = "camelCase")]
pub struct Sharing {
    members: BTreeMap<String, Role>,
    link: Role,
    /// None until the link gets its first member.
    link_members: Option<Vec<String>>,
}
impl Sharing {
    fn by_link(&self) -> &[String] {
        self.link_members.as_deref().unwrap_or_default()
    }
}

/// The role of a user by the asset itself or, for a caller who names the asset,
/// also by its link. The members of a group are unknown, so a group gives
/// nobody access. Trash is out of reach of viewers.
pub fn role_of(asset: &Asset, sharing: &Sharing, user: &str, by_link: bool) -> Role {
    if asset.owner == user {
        return Role::Owner;
    }
    let domain = format!("domain:{}", user.split_once('@').map_or("", |(_, d)| d));
    let given = |member: &str| sharing.members.get(member).copied().unwrap_or_default();
    let mut held = given(&format!("user:{user}")).max(given(&domain));
    if by_link
        && sharing
            .by_link()
            .iter()
            .any(|member| member == "allUsers" || *member == domain)
    {
        held = held.max(sharing.link);
    }
    if asset.trashed && held < Role::Editor {
        return Role::None;
    }
    held
}

/// An asset out of the user's reach looks like one that does not exist.
pub fn missing() -> Refusal<'static> {
    Refusal {
        code: 404,
        status: "NOT_FOUND",
        message: "The asset does not exist, or the user has no access to it.".into(),
        permission: None,
    }
}

pub fn allow(held: Role, needed: Role) -> Result<(), Refusal<'static>> {
    if held == Role::None {
        return Err(missing());
    }
    if held < needed {
        let roles = match needed {
            Role::Owner => "OWNER",
            _ => "EDITOR or OWNER",
        };
        return Err(Refusal {
            code: 403,
            status: "PERMISSION_DENIED",
            message: format!("The user needs the {roles} role of this asset."),
            permission: None,
        });
    }
    Ok(())
}
/// A part of the search text. An asset must pass all of them.
pub enum Word {
    Owner(String),
    Creator(String),
    /// Occurs in the title or the description.
    Text(String),
}

/// Reads the search text of a user.
pub fn words(text: &str, user: &str) -> Result<Vec<Word>, Refusal<'static>> {
    if text.split_whitespace().count() > MAX_WORDS {
        return Err(invalid(format!(
            "title takes at most {MAX_WORDS} words and filters."
        )));
    }
    text.split_whitespace()
        .map(|word| {
            let (key, value) = word.split_once(':').unwrap_or((word, ""));
            let person = || match lower(value) {
                me if me == "me" => user.to_owned(),
                email => email,
            };
            // Documented filters over facts that the simulator does not have.
            let reason = match key {
                _ if value.is_empty() => return Ok(Word::Text(lower(word))),
                "owner" => return Ok(Word::Owner(person())),
                "creator" => return Ok(Word::Creator(person())),
                "from" | "to" => "it does not record who shared an asset",
                "projectNumber" => "its assets belong to no Google Cloud project",
                "parentWorkspace" => "it has no team workspaces or folders",
                _ => return Ok(Word::Text(lower(word))),
            };
            Err(Refusal {
                code: 501,
                status: "UNIMPLEMENTED",
                message: format!("The simulator cannot search with {key}: because {reason}."),
                permission: None,
            })
        })
        .collect()
}

pub fn matches(asset: &Asset, words: &[Word]) -> bool {
    let text = lower(&format!("{}\n{}", asset.title, asset.description));
    words.iter().all(|word| match word {
        Word::Owner(email) => asset.owner == *email,
        Word::Creator(email) => asset.creator == *email,
        Word::Text(part) => text.contains(part.as_str()),
    })
}

/// A documented sort field. Assets with the same value are sorted by name.
#[derive(Clone, Copy)]
pub enum Order {
    Name,
    Title,
    Created,
    Viewed,
    Accessed,
}

impl Order {
    pub fn of(text: &str) -> Option<Self> {
        Some(match text {
            "" | "id" => Self::Name,
            "title" => Self::Title,
            "create_time" => Self::Created,
            "last_viewed_by_me" => Self::Viewed,
            "last_accessed_time" => Self::Accessed,
            _ => return None,
        })
    }
    pub fn key(self, asset: &Asset) -> &str {
        match self {
            Self::Name => "",
            Self::Title => &asset.title,
            Self::Created => &asset.create_time,
            Self::Viewed => &asset.last_view_by_me_time,
            Self::Accessed => &asset.last_access_time,
        }
    }
}

/// The page of count items that begins at a position, or that ends before it.
pub fn page(count: usize, size: usize, position: usize, is_before: bool) -> Range<usize> {
    if is_before && position > 0 {
        return position.saturating_sub(size)..position;
    }
    let start = if is_before { 0 } else { position };
    start..(start + size).min(count)
}
