//! Functions of one service, attached to the sites that its generated
//! declaration names. An operation is served only when every site that it
//! uses has its function, so a missing one is a refusal and never a success
//! without the check.
use crate::{
    Service,
    authorize::Checks,
    dispatch::Fields,
    lookup::Lookup,
    project::Projection,
    references::Result,
    store::Row,
    value::{Canonical, Failure},
};
use anyhow::{Context as _, ensure};
use rusqlite::Transaction;
use serde_json::Value;
use std::collections::BTreeMap;
use time::OffsetDateTime;

pub type Input = BTreeMap<String, Canonical>;
pub type Checked = std::result::Result<(), Failure>;

#[derive(Clone, Copy)]
pub enum Hook {
    /// The whole operation after its check and the roles it passes.
    Handle(fn(&mut Lookup<'_, '_, '_, '_>, &Input, &mut Projection<'_, '_>) -> Result<Fields>),
    /// The request before any read. It may complete or drop members.
    Check(fn(&mut Fields) -> Checked),
    /// The request before the roles it passes, with the database at hand.
    Preflight(fn(&mut Lookup<'_, '_, '_, '_>) -> Result<()>),
    /// The found row and its parent, after authorization.
    Guard(fn(&mut Lookup<'_, '_, '_, '_>, &Row, Option<&Row>) -> Result<()>),
    /// The document before the request and the one with its members.
    Patch(fn(&Fields, &mut Fields) -> Checked),
    /// The changed document and the members of the request.
    Merged(fn(&mut Fields, &Fields) -> Checked),
    /// The stored document and the one that replaces it.
    Replacement(fn(&Fields, &Fields) -> Checked),
    /// The stored row and the one that replaces it, in the transaction.
    Update(fn(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>, &Row, &Row) -> Result<()>),
    /// The row in the transaction that inserts, changes or removes it.
    Stored(fn(&mut Lookup<'_, '_, '_, '_>, &Transaction<'_>, &mut Row) -> Result<()>),
    /// The row that refers and the one it refers to.
    Reference(fn(&Row, &Row) -> Checked),
    /// Whether a list keeps this document.
    Keep(fn(&Fields, &Fields) -> bool),
    /// The ARN to ask IAM about in place of the row's own.
    Target(fn(&Checks<'_>, &str) -> String),
    /// Every ARN to ask IAM about.
    Targets(fn(&Checks<'_>) -> Vec<String>),
    /// The document as it is at this time.
    At(fn(&mut Fields, OffsetDateTime)),
    /// The document of a new row, or of a reply.
    Document(fn(&mut Fields)),
    /// Whether a row that is still stored is over for its callers.
    Gone(fn(&mut Lookup<'_, '_, '_, '_>, &Row) -> Result<bool>),
}

/// A generated site such as `polly.PutLexicon.handle`. A bare
/// `bedrock.GetFoundationModel` names an operation that the reference serves
/// by a function of its own without declaring one.
pub type Attachment = (&'static str, Hook);

fn fits(hook: Hook, key: &str) -> bool {
    match hook {
        Hook::Handle(_) => key == "handle",
        Hook::Check(_) => key == "check",
        Hook::Preflight(_) => key == "preflight",
        Hook::Guard(_) => key == "guard",
        Hook::Patch(_) => key == "patch",
        Hook::Merged(_) => key == "merged",
        Hook::Replacement(_) => key == "checkReplacement",
        Hook::Update(_) => key == "checkUpdate",
        Hook::Stored(_) => matches!(key, "checkCreate" | "checkDelete" | "checkInUse" | "record"),
        Hook::Reference(_) => key == "checkRef",
        Hook::Keep(_) => key == "keep",
        Hook::Target(_) => key == "authorizeResource",
        Hook::Targets(_) => key == "authorizeEach",
        Hook::At(_) => key == "at",
        Hook::Document(_) => matches!(key, "initDocument" | "projectResponse"),
        Hook::Gone(_) => key == "gone",
    }
}

impl Service {
    /// Refuse a name that the declaration does not have, so a renamed or
    /// mistyped site stops the program at its start.
    pub fn attach(mut self, hooks: &[Attachment]) -> anyhow::Result<Self> {
        let model = self.definition().model.clone();
        for &(site, hook) in hooks {
            let (owner, key) = site
                .rsplit_once('.')
                .context("a site without its service")?;
            let own = owner == model && self.declares(key) && matches!(hook, Hook::Handle(_));
            ensure!(
                own || (self.is_site(site) && fits(hook, key)),
                "{model} has no function site {site} of this kind"
            );
            ensure!(
                self.attached.insert(site, hook).is_none(),
                "two functions for {site}"
            );
        }
        self.settle();
        Ok(self)
    }

    pub(crate) fn attached(&self, spec: &Value, key: &str) -> Option<Hook> {
        self.attached.get(spec[key].as_str()?).copied()
    }

    /// The function that serves the whole operation, if it has one.
    pub(crate) fn handler(&self, name: &str, spec: &Value) -> Option<Hook> {
        if self.attached.is_empty() {
            return None;
        }
        let own = format!("{}.{name}", self.definition().model);
        self.attached
            .get(own.as_str())
            .copied()
            .or_else(|| self.attached(spec, "Handle"))
    }
}

/// The functions of the services that live in this crate.
pub(crate) fn own(model: &str) -> &'static [Attachment] {
    match model {
        _ => &[],
    }
}
