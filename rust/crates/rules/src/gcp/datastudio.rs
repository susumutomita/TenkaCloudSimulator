//! Who may use a Data Studio asset, what an asset of the operator's file must
//! be, and which assets a search finds.
use super::rest::{Refusal, invalid};
use crate::policy::lower;
use alloc::{borrow::ToOwned, collections::BTreeMap, format, string::String, vec, vec::Vec};
use core::ops::Range;
use serde::{Deserialize, Serialize};

pub const MAX_ASSETS: usize = 1000;
pub const MAX_MEMBERS: usize = 100;
/// Also the documented default size of a page.
pub const MAX_PAGE: usize = 1000;
const MAX_WORDS: usize = 50;
const MAX_TITLE: usize = 1000;
const MAX_DESCRIPTION: usize = 10_000;
const MAX_PLACE: usize = 1000;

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

fn is_domain(text: &str) -> bool {
    let Some((labels, top)) = text.rsplit_once('.') else {
        return false;
    };
    let word = |b: u8| b.is_ascii_lowercase() || b.is_ascii_digit();
    (2..=63).contains(&top.len())
        && top.bytes().all(|b| b.is_ascii_lowercase())
        && labels.split('.').all(|label| {
            (1..=63).contains(&label.len())
                && !label.starts_with('-')
                && !label.ends_with('-')
                && label.bytes().all(|b| word(b) || b == b'-')
        })
}

pub fn is_email(text: &str) -> bool {
    text.split_once('@').is_some_and(|(local, domain)| {
        (1..=64).contains(&local.len())
            && local
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b"._%+'-".contains(&b))
            && is_domain(domain)
    })
}

/// Lowers the letters of an email address, which has no letter case here.
pub fn address(text: &str) -> Option<String> {
    Some(lower(text)).filter(|text| is_email(text))
}

impl Asset {
    /// Checks all but the form of the times.
    pub fn check(&mut self) -> Result<(), &'static str> {
        let long = |text: &str, most: usize| text.chars().count() > most;
        let is_report = self.asset_type == "REPORT";
        if !is_name(&self.name) {
            return Err("name must have 1 to 100 letters, digits, hyphens or underscores");
        }
        if !is_report && self.asset_type != "DATA_SOURCE" {
            return Err("assetType must be REPORT or DATA_SOURCE");
        }
        if self.title.trim().is_empty() || long(&self.title, MAX_TITLE) {
            return Err("title must have 1 to 1000 characters");
        }
        if !self.description.is_empty() && !is_report {
            return Err("only a REPORT has a description");
        }
        if long(&self.description, MAX_DESCRIPTION) {
            return Err("description must have at most 10000 characters");
        }
        if long(&self.folder, MAX_PLACE) || long(&self.workspace, MAX_PLACE) {
            return Err("folder and workspace must have at most 1000 characters");
        }
        let (Some(owner), Some(creator)) = (address(&self.owner), address(&self.creator)) else {
            return Err("owner and creator must be email addresses");
        };
        (self.owner, self.creator) = (owner, creator);
        if self.create_time.is_empty() || self.update_time.is_empty() {
            return Err("createTime and updateTime are required");
        }
        Ok(())
    }
}

/// The members of each role by its name, as in the Permissions message.
pub type Roles = BTreeMap<String, Vec<String>>;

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

/// Why an asset cannot be shared in this way.
#[derive(Debug, PartialEq, Eq)]
pub enum Unshared {
    Owner,
    TooMany,
    Role,
    BothLinks,
    LinkMember { member: String, role: String },
    Member(String),
    Taken(String),
}

/// Lowers the letters of the address in a member, not those of its prefix.
fn lower_member(member: &str) -> String {
    match member.split_once(':') {
        Some((kind, rest)) => format!("{kind}:{}", lower(rest)),
        None => member.to_owned(),
    }
}

fn is_link_member(member: &str) -> bool {
    member == "allUsers" || member.strip_prefix("domain:").is_some_and(is_domain)
}

fn is_person(member: &str) -> bool {
    match member.split_once(':') {
        Some(("user" | "group" | "serviceAccount", email)) => is_email(email),
        Some(("domain", domain)) => is_domain(domain),
        _ => false,
    }
}

impl Sharing {
    /// Reads the roles of a Permissions message.
    pub fn new(owner: &str, roles: &Roles) -> Result<Self, Unshared> {
        let mut sharing = Self::default();
        let mut count = 0;
        for (name, members) in roles {
            if name == "OWNER" {
                let [member] = members.as_slice() else {
                    return Err(Unshared::Owner);
                };
                if lower_member(member) != format!("user:{owner}") {
                    return Err(Unshared::Owner);
                }
                continue;
            }
            count += members.len();
            if count > MAX_MEMBERS {
                return Err(Unshared::TooMany);
            }
            sharing.grant(owner, name, members)?;
        }
        Ok(sharing)
    }

    /// Gives members one more role. A member that has another one is refused.
    fn grant(&mut self, owner: &str, name: &str, members: &[String]) -> Result<(), Unshared> {
        let (granted, by_link) = match name {
            "VIEWER" => (Role::Viewer, false),
            "EDITOR" => (Role::Editor, false),
            "LINK_VIEWER" => (Role::Viewer, true),
            "LINK_EDITOR" => (Role::Editor, true),
            _ => return Err(Unshared::Role),
        };
        if by_link && !members.is_empty() && self.link != Role::None && self.link != granted {
            return Err(Unshared::BothLinks);
        }
        for member in members {
            let member = lower_member(member);
            if by_link {
                if !is_link_member(&member) {
                    let role = name.to_owned();
                    return Err(Unshared::LinkMember { member, role });
                }
                self.link = granted;
                let held = self.link_members.get_or_insert_default();
                if !held.contains(&member) {
                    held.push(member);
                }
                continue;
            }
            if !is_person(&member) {
                return Err(Unshared::Member(member));
            }
            let held = self.members.get(&member).copied().unwrap_or_default();
            if member.strip_prefix("user:") == Some(owner) || held != Role::None && held != granted
            {
                return Err(Unshared::Taken(member));
            }
            self.members.insert(member, granted);
        }
        Ok(())
    }

    fn by_link(&self) -> &[String] {
        self.link_members.as_deref().unwrap_or_default()
    }

    pub fn add(&mut self, owner: &str, role: &str, members: &[String]) -> Result<(), Unshared> {
        self.grant(owner, role, members)?;
        if self.members.len() + self.by_link().len() > MAX_MEMBERS {
            return Err(Unshared::TooMany);
        }
        Ok(())
    }

    /// Removes members from every role. As documented, a member that is not
    /// valid or has no role does not fail the request, and the owner and the
    /// calling user stay.
    pub fn revoke(&mut self, members: &[String], user: &str) {
        for member in members {
            let member = lower_member(member);
            if member.strip_prefix("user:") != Some(user) {
                self.members.remove(&member);
            }
            if let Some(link) = &mut self.link_members {
                link.retain(|held| *held != member);
            }
        }
        if self.by_link().is_empty() {
            self.link = Role::None;
        }
    }

    pub fn roles(&self, owner: &str) -> Roles {
        let mut roles = Roles::from([("OWNER".to_owned(), vec![format!("user:{owner}")])]);
        for (member, role) in &self.members {
            let name = match role {
                Role::Editor => "EDITOR",
                _ => "VIEWER",
            };
            roles.entry(name.into()).or_default().push(member.clone());
        }
        if !self.by_link().is_empty() {
            let name = match self.link {
                Role::Editor => "LINK_EDITOR",
                _ => "LINK_VIEWER",
            };
            roles.insert(name.into(), self.by_link().to_vec());
        }
        roles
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

/// The one asset that the filter of a purge names.
pub fn purged(filter: &str) -> Option<&str> {
    let space = ['\t', '\n', '\x0c', '\r', ' '];
    filter
        .trim_matches(space)
        .strip_prefix("name")?
        .trim_start_matches(space)
        .strip_prefix('=')?
        .trim_start_matches(space)
        .strip_prefix("\"assets/")?
        .strip_suffix('"')
        .filter(|name| is_name(name))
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
