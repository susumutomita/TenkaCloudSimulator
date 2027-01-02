//! CodeCatalyst decisions over authenticated identities and metadata.
use crate::policy::ADMINISTRATOR;
use alloc::string::String;
#[derive(Debug, PartialEq)]
pub enum Error {
    Validation(&'static str),
    Conflict,
    Quota,
    SpaceNotEmpty,
}
pub type Result<T> = core::result::Result<T, Error>;

/// Populated by the authenticated local gateway, never deserialized.
pub struct Actor<'a> {
    pub operator: bool,
    pub authenticated: &'a str,
    pub selected: &'a str,
    pub temporary: bool,
}
pub enum Operation<'a> {
    ListSpaces(Option<&'a str>),
    GetSpace,
    UpdateSpace(&'a str),
    DeleteSpace,
    ListWorkflows {
        project: &'a str,
        limit: Option<usize>,
        token: Option<&'a str>,
    },
    GetWorkflow {
        project: &'a str,
        id: &'a str,
    },
    Create {
        display: &'a str,
        description: &'a str,
    },
    Get(&'a str),
    Update {
        project: &'a str,
        description: &'a str,
    },
    Delete(&'a str),
    List {
        limit: Option<usize>,
        token: Option<&'a str>,
    },
}
pub fn name(s: &str, display: bool) -> bool {
    (3..=63).contains(&s.len())
        && s.split(|c| matches!(c, '-' | '_' | '.') || (display && c == ' '))
            .all(|part| !part.is_empty() && part.bytes().all(|b| b.is_ascii_alphanumeric()))
}
pub fn description_ok(s: &str) -> bool {
    s.is_empty()
        || (s.len() <= 200
            && s.as_bytes()[0].is_ascii_alphanumeric()
            && s.bytes()
                .all(|b| b.is_ascii_alphanumeric() || b"-_.,;:/+=?&$% ".contains(&b)))
}
impl Operation<'_> {
    pub fn validate(&self, space: &str) -> Result<()> {
        use Error::Validation;
        if !matches!(self, Self::ListSpaces(_)) && !name(space, false) {
            return Err(Validation("Provide a valid space name."));
        }
        let project = match *self {
            Self::Get(id)
            | Self::Delete(id)
            | Self::Update { project: id, .. }
            | Self::GetWorkflow { project: id, .. }
            | Self::ListWorkflows { project: id, .. } => Some(id),
            _ => None,
        };
        if project.is_some_and(|id| !name(id, false)) {
            return Err(Validation("Provide a valid project name."));
        }
        match *self {
            Self::GetWorkflow { id, .. } if !uuid(id) => {
                Err(Validation("Provide a workflow UUID."))
            }
            Self::Create { display, .. } if !name(display, true) => Err(Validation(
                "Provide a project displayName of 3 to 63 characters.",
            )),
            Self::Create { description, .. }
            | Self::Update { description, .. }
            | Self::UpdateSpace(description)
                if !description_ok(description) =>
            {
                Err(Validation(
                    "Provide a valid description of at most 200 characters.",
                ))
            }
            Self::List { limit, .. } | Self::ListWorkflows { limit, .. }
                if !(1..=100).contains(&limit.unwrap_or(25)) =>
            {
                Err(Validation("maxResults must be from 1 to 100."))
            }
            Self::List {
                token: Some(""), ..
            }
            | Self::ListWorkflows {
                token: Some(""), ..
            }
            | Self::ListSpaces(Some("")) => Err(Validation("Provide a nonempty nextToken.")),
            _ => Ok(()),
        }
    }
}
pub fn project_name(display: &str) -> String {
    display.to_ascii_lowercase().replace(' ', "-")
}
pub fn uuid(text: &str) -> bool {
    text.len() == 36
        && text.bytes().enumerate().all(|(i, c)| {
            if matches!(i, 8 | 13 | 18 | 23) {
                c == b'-'
            } else {
                c.is_ascii_hexdigit()
            }
        })
}
fn text(s: &str, max: usize) -> bool {
    !s.is_empty() && s.len() <= max && s.trim() == s && !s.chars().any(char::is_control)
}

pub fn operator(actor: &Actor<'_>) -> bool {
    actor.operator
        && actor.authenticated == ADMINISTRATOR
        && actor.selected == actor.authenticated
        && !actor.temporary
}
pub fn can_create(exists: bool, count: i64) -> Result<()> {
    if exists {
        Err(Error::Conflict)
    } else if count >= 100 {
        Err(Error::Quota)
    } else {
        Ok(())
    }
}
pub fn can_delete_space(has_projects: bool) -> Result<()> {
    if has_projects {
        Err(Error::SpaceNotEmpty)
    } else {
        Ok(())
    }
}
pub struct Workflow<'a> {
    pub id: &'a str,
    pub name: &'a str,
    pub repo: &'a str,
    pub branch: &'a str,
    pub path: &'a str,
    pub mode: &'a str,
    pub status: &'a str,
}
impl Workflow<'_> {
    pub fn valid(&self) -> bool {
        let repo = self.repo;
        let path = self.path;
        uuid(self.id)
            && text(self.name, 100)
            && text(self.branch, 100)
            && (1..=100).contains(&repo.len())
            && repo
                .bytes()
                .all(|c| c.is_ascii_alphanumeric() || b"._-".contains(&c))
            && !matches!(repo, "." | "..")
            && !repo.ends_with(".git")
            && text(path, 256)
            && path.starts_with(".codecatalyst/workflows/")
            && !path.contains('\\')
            && path.split('/').all(|s| !matches!(s, "" | "." | ".."))
            && (path.ends_with(".yml") || path.ends_with(".yaml"))
            && matches!(self.mode, "QUEUED" | "PARALLEL" | "SUPERSEDED")
            && matches!(self.status, "ACTIVE" | "INVALID")
    }
}
