//! AWS IoT TwinMaker: component types, entities and static property values.
//! Component types and entities are catalog rows under their workspace, so the
//! shared executor gives them tags and checks the children of a workspace.
mod components;
mod entities;
mod properties;
mod schema;
mod types;
mod values;

use base64::{
    Engine, alphabet,
    engine::{DecodePaddingMode, GeneralPurpose, GeneralPurposeConfig, general_purpose},
};
use rusqlite::Connection;
use std::collections::BTreeMap;
use tenka_sim_aws_catalog::{
    attach::{self, Attachment, Checked, Hook, fault, text},
    authorize::internal,
    dispatch::Fields,
    lookup::Lookup,
    raw::{self, Raw},
    references::Result,
    store::{self, Row, page, read},
    value::{Failure, stamp},
};

const MODEL: &str = "iottwinmaker";
/// The page size of AWS for a request without maxResults.
const PAGE: usize = 25;

pub(super) const HOOKS: &[Attachment] = &[
    (
        "iottwinmaker.CreateComponentType.handle",
        Hook::Handle(types::create),
    ),
    (
        "iottwinmaker.GetComponentType.handle",
        Hook::Handle(types::get),
    ),
    (
        "iottwinmaker.UpdateComponentType.handle",
        Hook::Handle(types::update),
    ),
    (
        "iottwinmaker.DeleteComponentType.handle",
        Hook::Handle(types::delete),
    ),
    (
        "iottwinmaker.ListComponentTypes.handle",
        Hook::Handle(types::list),
    ),
    (
        "iottwinmaker.CreateEntity.handle",
        Hook::Handle(entities::create),
    ),
    ("iottwinmaker.GetEntity.handle", Hook::Handle(entities::get)),
    (
        "iottwinmaker.UpdateEntity.handle",
        Hook::Handle(entities::update),
    ),
    (
        "iottwinmaker.DeleteEntity.handle",
        Hook::Handle(entities::delete),
    ),
    (
        "iottwinmaker.ListEntities.handle",
        Hook::Handle(entities::list),
    ),
    (
        "iottwinmaker.ListComponents.handle",
        Hook::Handle(properties::components),
    ),
    (
        "iottwinmaker.ListProperties.handle",
        Hook::Handle(properties::list),
    ),
    (
        "iottwinmaker.GetPropertyValue.handle",
        Hook::Handle(properties::value),
    ),
];

fn invalid(message: impl Into<String>) -> Failure {
    fault("validation", "", message)
}
fn missing(what: String) -> Failure {
    let message = format!("{what} does not exist.");
    fault("notfound", "ResourceNotFoundException", message)
}
fn quota(message: String) -> Failure {
    fault("limit", "ServiceQuotaExceededException", message)
}

/// Refuse the members that the simulator does not serve.
fn unsupported(input: &Fields, members: &[&str], why: &str) -> Checked {
    match members.iter().find(|member| input.contains_key(**member)) {
        Some(member) => Err(invalid(format!(
            "{member} is not supported by the simulator{why}."
        ))),
        None => Ok(()),
    }
}

fn plain(text: &str, at: &str) -> Checked {
    if text.chars().any(|c| c < ' ' || c == '\u{7f}') {
        return Err(invalid(format!(
            "{at} must not contain control characters."
        )));
    }
    Ok(())
}
fn plain_members(input: &Fields, members: &[&str]) -> Checked {
    members
        .iter()
        .try_for_each(|member| plain(text(input, member), member))
}

fn object(value: &Raw) -> std::result::Result<&Fields, Failure> {
    match value {
        Raw::Object(fields) => Ok(fields),
        _ => Err(internal()),
    }
}
/// The object of a member. None when it is absent.
fn fields<'a>(of: &'a Fields, member: &str) -> Option<&'a Fields> {
    match of.get(member) {
        Some(Raw::Object(fields)) => Some(fields),
        _ => None,
    }
}
fn items<'a>(of: &'a Fields, member: &str) -> &'a [Raw] {
    match of.get(member) {
        Some(Raw::Array(items)) => items,
        _ => &[],
    }
}
fn word(value: &Raw) -> &str {
    match value {
        Raw::String(text) => text,
        _ => "",
    }
}
fn flag(of: &Fields, member: &str) -> bool {
    of.get(member) == Some(&Raw::Bool(true))
}
fn string(text: impl Into<String>) -> Raw {
    Raw::String(text.into())
}
/// Copy the members that are present.
fn copy(from: &Fields, members: &[&str], to: &mut Fields) {
    for member in members {
        if let Some(value) = from.get(*member) {
            to.insert((*member).into(), value.clone());
        }
    }
}
fn state(name: &str) -> Raw {
    Raw::Object(Fields::from([("state".into(), string(name))]))
}

fn tags(input: &Fields) -> std::result::Result<BTreeMap<String, String>, Failure> {
    let mut tags = BTreeMap::new();
    for (key, value) in fields(input, "tags").into_iter().flatten() {
        plain(&format!("{key}{}", word(value)), "tags")?;
        tags.insert(key.clone(), word(value).into());
    }
    Ok(tags)
}

fn workspace_arn(q: &Lookup<'_, '_, '_, '_>, workspace: &str) -> String {
    let (region, account) = (&q.call.region, q.env.account);
    format!("arn:aws:iottwinmaker:{region}:{account}:workspace/{workspace}")
}
fn type_arn(q: &Lookup<'_, '_, '_, '_>, workspace: &str, id: &str) -> String {
    format!("{}/component-type/{id}", workspace_arn(q, workspace))
}
fn entity_arn(q: &Lookup<'_, '_, '_, '_>, workspace: &str, id: &str) -> String {
    format!("{}/entity/{id}", workspace_arn(q, workspace))
}
/// Every resource type that the service lists for the action, in order.
fn authorize(q: &mut Lookup<'_, '_, '_, '_>, arns: &[String]) -> Result<()> {
    for arn in arns {
        q.auth.authorize(arn)?;
    }
    Ok(())
}
fn now(q: &Lookup<'_, '_, '_, '_>) -> Raw {
    Raw::String(stamp::format(attach::clock(q)))
}

fn find(db: &Connection, region: &str, kind: &str, parent: &str, id: &str) -> Result<Option<Row>> {
    match read::find_by(db, MODEL, region, kind, parent, id, "id") {
        Ok(row) => Ok(Some(row)),
        Err(store::Error::Database(rusqlite::Error::QueryReturnedNoRows)) => Ok(None),
        Err(error) => Err(error.into()),
    }
}
fn workspace(db: &Connection, region: &str, id: &str) -> Result<Row> {
    let row = find(db, region, "workspace", "", id)?;
    Ok(row.ok_or_else(|| missing(format!("The workspace {id}")))?)
}
fn entity(db: &Connection, region: &str, workspace: &str, id: &str) -> Result<Row> {
    let row = find(db, region, "entity", workspace, id)?;
    Ok(row.ok_or_else(|| missing(format!("The entity {id}")))?)
}

fn canonical(value: Option<&Raw>) -> std::result::Result<String, Failure> {
    let data = raw::encode(value.unwrap_or(&Raw::Null))?;
    Ok(String::from_utf8_lossy(&data).into_owned())
}

/// One page of a list. A token holds the sequence number or the name of the
/// last item, after a digest of the operation, the Region and the scope.
struct Page {
    size: usize,
    /// Empty for the first page.
    after: Vec<u8>,
    digest: String,
}
// Nonzero bits after the last byte are ignored, as in the reference.
const TOKEN: GeneralPurpose = GeneralPurpose::new(
    &alphabet::URL_SAFE,
    GeneralPurposeConfig::new()
        .with_encode_padding(false)
        .with_decode_padding_mode(DecodePaddingMode::RequireNone)
        .with_decode_allow_trailing_bits(true),
);
impl Page {
    fn read(q: &Lookup<'_, '_, '_, '_>, scope: &str) -> std::result::Result<Self, Failure> {
        let size = match q.input.get("maxResults") {
            Some(Raw::Number(size)) => size.parse().ok().filter(|size| *size > 0),
            _ => None,
        };
        let digest = page::digest(q.call.name, &q.call.region, scope);
        let after = match q.input.get("nextToken") {
            Some(Raw::String(token)) => token
                .strip_prefix(&digest)
                .and_then(|after| TOKEN.decode(after).ok())
                .filter(|after| !after.is_empty())
                .ok_or_else(foreign)?,
            _ => Vec::new(),
        };
        Ok(Self {
            size: size.unwrap_or(PAGE),
            after,
            digest,
        })
    }

    fn token(&self, last: &str) -> Raw {
        let last = general_purpose::URL_SAFE_NO_PAD.encode(last);
        Raw::String(format!("{}{last}", self.digest))
    }

    /// Cut sorted names to this page, with the token of the next one.
    fn names<'a>(&self, names: &[&'a str]) -> (Vec<&'a str>, Option<Raw>) {
        let start = names.partition_point(|name| name.as_bytes() <= self.after.as_slice());
        let end = start.saturating_add(self.size).min(names.len());
        let page = names[start..end].to_vec();
        let last = page.last().filter(|_| end < names.len());
        let next = last.map(|last| self.token(last));
        (page, next)
    }
}
fn foreign() -> Failure {
    invalid("The nextToken does not belong to this list.")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_page_of_names_starts_after_the_last_one() {
        let page = |after: &str, size| Page {
            size,
            after: after.into(),
            digest: "d".into(),
        };
        let names = ["a", "b", "c"];
        assert_eq!(
            page("", 2).names(&names),
            (vec!["a", "b"], Some(string("dYg")))
        );
        assert_eq!(page("b", 2).names(&names), (vec!["c"], None));
        // The name of the token is gone.
        assert_eq!(page("aa", 9).names(&names), (vec!["b", "c"], None));
        assert_eq!(page("c", 1).names(&names), (vec![], None));
    }
}
