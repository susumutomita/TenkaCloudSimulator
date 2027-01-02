//! The review of a blueprint: a draft is proposed, and then rejected or
//! approved. Every approval leaves a revision that stays as it is. Nothing is
//! deployed, so the content of a file is never interpreted.
use super::rest::{Refusal, invalid};
use alloc::{format, vec, vec::Vec};

pub const REGIONS: &[&str] = &["us-central1", "europe-west1"];
/// The one workspace of the local project.
pub const CLUSTER: &str = "lab";
/// The one blueprint of the library, and the one file in it.
pub const SOURCE: &str = "local-example";
pub const FILE: &str = "config.yaml";
pub const MAX_BLUEPRINTS: u32 = 50;
pub const MAX_REVISIONS: u32 = 20;
const MAX_NAME: usize = 128;
const MAX_CONTENT: usize = 16 << 10;

type Result<T> = core::result::Result<T, Refusal<'static>>;

fn refusal(code: u16, status: &'static str, message: &str) -> Refusal<'static> {
    Refusal {
        code,
        status,
        message: message.into(),
        permission: None,
    }
}
fn precondition(message: &str) -> Refusal<'static> {
    refusal(400, "FAILED_PRECONDITION", message)
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum State {
    Draft,
    Proposed,
    Approved,
}

impl State {
    const ALL: [Self; 3] = [Self::Draft, Self::Proposed, Self::Approved];
    pub fn name(self) -> &'static str {
        match self {
            Self::Draft => "DRAFT",
            Self::Proposed => "PROPOSED",
            Self::Approved => "APPROVED",
        }
    }
    pub fn of(name: &str) -> Option<Self> {
        Self::ALL.into_iter().find(|state| state.name() == name)
    }
    pub fn propose(self) -> Result<Self> {
        match self {
            Self::Draft => Ok(Self::Proposed),
            _ => Err(precondition("Only a draft can be proposed.")),
        }
    }
    pub fn reject(self) -> Result<Self> {
        match self {
            Self::Proposed => Ok(Self::Draft),
            _ => Err(precondition("A proposal is required.")),
        }
    }
    /// The state after an approval and the number of the new revision.
    pub fn approve(self, revisions: u32) -> Result<(Self, u32)> {
        self.reject()?;
        if revisions >= MAX_REVISIONS {
            return Err(refusal(
                429,
                "RESOURCE_EXHAUSTED",
                &format!("A local blueprint holds up to {MAX_REVISIONS} approved revisions."),
            ));
        }
        Ok((Self::Approved, revisions + 1))
    }
}

pub fn is_id(id: &str) -> bool {
    (1..=63).contains(&id.len())
        && id.starts_with(|c: char| c.is_ascii_lowercase())
        && !id.ends_with('-')
        && id
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

/// An ID in a path. Only a blueprint may name a revision, after an @.
pub fn is_path_id(collection: &str, id: &str) -> bool {
    let Some((base, revision)) = id.split_once('@') else {
        return is_id(id);
    };
    collection == "blueprints"
        && is_id(base)
        && (1..=9).contains(&revision.len())
        && !revision.starts_with('0')
        && revision.bytes().all(|b| b.is_ascii_digit())
}

pub fn new_id(id: &str) -> Result<()> {
    if is_id(id) {
        return Ok(());
    }
    Err(invalid(
        "Specify a lowercase blueprintId of 1 to 63 characters starting with a letter and ending with a letter or digit.",
    ))
}

/// Whether one more blueprint may be stored.
pub fn admit(exists: bool, blueprints: u32) -> Result<()> {
    if exists {
        return Err(refusal(
            409,
            "ALREADY_EXISTS",
            "A blueprint with this ID already exists.",
        ));
    }
    if blueprints >= MAX_BLUEPRINTS {
        return Err(refusal(
            429,
            "RESOURCE_EXHAUSTED",
            &format!("A local cluster holds up to {MAX_BLUEPRINTS} blueprints."),
        ));
    }
    Ok(())
}

/// A blueprint as a client sends it. A member is None when it is not given.
pub struct Input<'a> {
    pub name: Option<&'a str>,
    pub source: Option<&'a str>,
    pub display_name: Option<&'a str>,
    pub has_labels: bool,
    pub files: Option<Vec<File<'a>>>,
}
pub struct File<'a> {
    pub path: &'a str,
    pub content: Option<&'a str>,
    pub is_editable: Option<bool>,
}

impl<'a> Input<'a> {
    fn named(&self, name: &str) -> Result<()> {
        if self.name.is_some_and(|given| given != name) {
            return Err(invalid("The blueprint name must match the request path."));
        }
        Ok(())
    }

    /// Checks a new blueprint and gives the content of its file, None for the
    /// one of the library.
    pub fn create(&self, name: &str) -> Result<Option<&'a str>> {
        self.named(name)?;
        match self.source {
            None | Some("") => Err(invalid("A sourceBlueprint ID is required.")),
            Some(SOURCE) => self.content(),
            Some(_) => Err(refusal(
                404,
                "NOT_FOUND",
                "This source blueprint is not available in the local library.",
            )),
        }
    }

    /// Checks the change of a blueprint and gives the new content of its file.
    /// The mask must name all that is given and nothing else, so that no part
    /// of a change is dropped.
    pub fn update(&self, name: &str, state: State, mask: &str) -> Result<Option<&'a str>> {
        self.named(name)?;
        if state == State::Proposed {
            return Err(precondition(
                "Reject the proposal before editing the blueprint.",
            ));
        }
        if self.source.is_some() {
            return Err(invalid("sourceBlueprint is immutable."));
        }
        let mut seen = Vec::new();
        for field in mask.split(',') {
            if seen.contains(&field) || !matches!(field, "files" | "displayName" | "labels") {
                return Err(invalid(
                    "Specify files, displayName or labels once each in updateMask.",
                ));
            }
            seen.push(field);
        }
        let given = [
            ("files", self.files.is_some()),
            ("displayName", self.display_name.is_some()),
            ("labels", self.has_labels),
        ];
        if given
            .iter()
            .any(|(field, is_given)| seen.contains(field) != *is_given)
        {
            return Err(invalid("Supply exactly the fields in updateMask."));
        }
        self.content()
    }

    fn content(&self) -> Result<Option<&'a str>> {
        if self.display_name.is_some_and(|name| {
            name.chars().count() > MAX_NAME || name.contains(['\0', '\r', '\n'])
        }) {
            return Err(invalid(
                "Use a single-line display name of at most 128 characters.",
            ));
        }
        let Some(files) = &self.files else {
            return Ok(None);
        };
        // The library decides which files there are and which can be edited.
        let content = match files.as_slice() {
            [
                File {
                    path: FILE,
                    content: Some(content),
                    is_editable: None | Some(true),
                },
            ] => *content,
            _ => {
                return Err(invalid(
                    "Supply only the editable file config.yaml with its content.",
                ));
            }
        };
        if content.len() > MAX_CONTENT || content.contains('\0') {
            return Err(invalid("File content must be text of at most 16 KiB."));
        }
        Ok(Some(content))
    }
}

/// The states that a list shows: all, or those that the filter names.
pub fn states(filter: &str) -> Result<Vec<State>> {
    if filter.is_empty() {
        return Ok(State::ALL.into());
    }
    let space = ['\t', '\n', '\x0c', '\r', ' '];
    let mut shown = vec![];
    for part in filter.split(" OR ") {
        let state = part
            .trim()
            .strip_prefix("state")
            .and_then(|rest| rest.trim_start_matches(space).strip_prefix('='))
            .and_then(|rest| State::of(rest.trim_start_matches(space)))
            .ok_or_else(|| {
                invalid("Filter by state = DRAFT, PROPOSED or APPROVED, joined with OR.")
            })?;
        shown.push(state);
    }
    Ok(shown)
}
