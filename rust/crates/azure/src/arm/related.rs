//! Rules between resources that the types declare: collections of several
//! types, children that hold their parent, exclusive targets, cascading
//! deletion, entity tags and derived members.
use super::{
    Answer, Result,
    call::{Call, Holding, parse_id},
    fail, hooks,
    spec::{Kind, Reference, Type, definition, find_type},
    store::{self, children, documents, exactly_one, find, referrers, rows},
    value::{assign, collect, lookup, objects, project, same, steps, text},
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::BTreeSet;
use tenka_sim_rules::policy::lower;

impl Type {
    /// The types that share the collection, the limit and the list of this.
    pub fn set(&self) -> Vec<&'static str> {
        let all = self.parent().filter(|_| !self.spec.set.is_empty());
        match all {
            None => find_type(&self.key)
                .map(|t| t.key.as_str())
                .into_iter()
                .collect(),
            Some(parent) => parent
                .children()
                .filter(|t| t.spec.set == self.spec.set)
                .map(|t| t.key.as_str())
                .collect(),
        }
    }
}

/// How a member that is not stored follows from other state.
pub(super) enum Derive {
    /// The number of children of the types.
    Counted(&'static [&'static str]),
    /// The IDs of the resources of a type that refer to this one.
    Referring(&'static str),
    /// The same, without the member if there are none.
    SomeReferring(&'static str),
    /// The one resource of a type that refers to this one.
    Owner(&'static str),
    /// The parents of the resources that refer to this one.
    ParentsReferring(&'static str),
    /// The IDs of the children of a type.
    Containing(&'static str),
    /// The children of a type with all of their members, if there are any.
    Nested(&'static str),
    /// The first element, in a member with one of the names, that refers to
    /// this resource.
    User(&'static [&'static str]),
    /// All of these elements.
    Users(&'static [&'static str]),
    /// A rule of one type.
    Other(fn(&Call<'_>, &Transaction<'_>, &str) -> Result<Option<Value>>),
}

pub(super) fn identifiers(list: &[Value]) -> Value {
    list.iter().map(|d| json!({"id":d["id"]})).collect()
}

fn filled(value: Value) -> Option<Value> {
    Some(value).filter(|v| v.as_array().is_some_and(|items| !items.is_empty()))
}

impl Derive {
    fn value(&self, call: &Call<'_>, tx: &Transaction<'_>, key: &str) -> Result<Option<Value>> {
        let referring = |kind: &str| referrers(tx, key, &lower(kind), "");
        let below = |kind: &str| store::below(tx, key, &lower(kind));
        Ok(match self {
            Self::Counted(kinds) => {
                let kinds: Vec<String> = kinds.iter().map(|k| lower(k)).collect();
                let kinds = store::types(kinds.iter().map(String::as_str));
                Some(children(tx, key, &kinds)?.into())
            }
            Self::Referring(kind) => Some(identifiers(&referring(kind)?)),
            Self::SomeReferring(kind) => filled(identifiers(&referring(kind)?)),
            Self::Owner(kind) => referring(kind)?.first().map(|d| json!({"id":d["id"]})),
            Self::ParentsReferring(kind) => Some(identifiers(&documents(rows(
                tx,
                "key IN (SELECT parent FROM azure_arm_resources WHERE type=? AND key IN
                 (SELECT source FROM azure_arm_references WHERE target=?)) ORDER BY seq",
                params![lower(kind), key],
            )?))),
            Self::Containing(kind) => Some(identifiers(&below(kind)?)),
            Self::Nested(kind) => filled(below(kind)?.into()),
            Self::User(holders) => call.users(tx, key, holders)?.into_iter().next(),
            Self::Users(holders) => filled(call.users(tx, key, holders)?.into()),
            Self::Other(rule) => rule(call, tx, key)?,
        })
    }
}

impl Call<'_> {
    /// Add the members that are not stored to a document that is returned.
    pub fn observed(&self, tx: &Transaction<'_>, mut document: Value) -> Result<Value> {
        let t = self.target();
        if t.spec.data_plane {
            hooks::endpoints(self, &mut document);
        }
        let key = lower(text(&document, "id"));
        for path in &t.spec.derived {
            let rule = hooks::derived(&t.spec.name, path)
                .ok_or_else(|| hooks::unported(&format!("{} {path}", t.full)))?;
            if let Some(value) = rule.value(self, tx, &key)? {
                assign(&mut document, path, value);
            }
        }
        Ok(document)
    }

    /// The elements that refer to a resource, in members with one of the
    /// names. For `ipConfigurations` and the reference
    /// `properties.ipConfigurations[].properties.subnet.id` these are the IP
    /// configurations.
    fn users(&self, tx: &Transaction<'_>, key: &str, holders: &[&str]) -> Result<Vec<Value>> {
        let uses: Vec<(String, String)> = tx
            .prepare_cached(
                "SELECT r.source, r.path FROM azure_arm_references r
                 JOIN azure_arm_resources s ON s.key=r.source
                 WHERE r.target=? ORDER BY s.seq, r.path",
            )?
            .query_map([key], |row| Ok((row.get(0)?, row.get(1)?)))?
            .collect::<rusqlite::Result<_>>()?;
        let mut out = Vec::new();
        for (source, path) in uses {
            if !steps(&path).iter().any(|step| holders.contains(step)) {
                continue;
            }
            // A list needs the same document for each of its entries.
            let at = (source, path);
            if !self.holding.borrow().contains_key(&at) {
                let found = holding(tx, &at.0, &steps(&at.1), holders)?;
                self.holding.borrow_mut().insert(at.clone(), found);
            }
            if let Some(elements) = self.holding.borrow().get(&at).and_then(|h| h.get(key)) {
                out.extend(elements.iter().cloned());
            }
        }
        Ok(out)
    }

    /// The resources that refer to the addressed one, in the form of the
    /// operation that lists them.
    pub fn through_reference(&self, tx: &Transaction<'_>) -> Result<Answer> {
        let (kind, path) = self.bound.through.as_ref().ok_or_else(super::internal)?;
        let outer = find_type(kind)
            .and_then(|t| t.operation(Kind::Get))
            .ok_or_else(super::internal)?;
        let outer = self.inner(outer, self.names.clone());
        outer.read(tx)?;
        let key = outer.key();
        let mut items = Vec::new();
        for document in referrers(tx, &key, &self.target().key, "")? {
            if collect(&document, &steps(path))
                .iter()
                .any(|id| same(id, &key))
            {
                items.push(self.observed(tx, document)?);
            }
        }
        let pageable = self
            .bound
            .op
            .pageable
            .as_ref()
            .ok_or_else(super::internal)?;
        let mut out = json!({});
        out[&pageable.item_name] = json!(items);
        let answer = definition(self.bound.op.answer());
        Ok((200, Some(project(self.target().model(), &answer, out, 0))))
    }

    /// Compare the ETag of the stored document with the condition headers
    /// that the operation declares.
    pub fn conditions(&self, stored: Option<&Value>) -> Result<()> {
        for p in self
            .bound
            .op
            .parameters
            .iter()
            .filter(|p| p.place == "header")
        {
            let given = self
                .request
                .headers()
                .get(&p.name)
                .and_then(|v| v.to_str().ok())
                .unwrap_or_default();
            let refused = |message: String| Err(fail(412, "PreconditionFailed", message));
            if p.name == "If-None-Match" && given == "*" && stored.is_some() {
                return refused(format!(
                    "The resource '{}' exists already and hence cannot be created again.",
                    self.display()
                ));
            }
            if p.name == "If-Match"
                && !given.is_empty()
                && stored.is_none_or(|d| given != "*" && given != text(d, "etag"))
            {
                return refused(format!(
                    "The condition in the If-Match header does not hold for '{}'.",
                    self.display()
                ));
            }
        }
        Ok(())
    }

    /// Refuse to delete a child that exists as long as its parent, and a
    /// parent that children still hold.
    pub fn removable(&self, tx: &Transaction<'_>) -> Result<()> {
        let t = self.target();
        if t.parent().is_some_and(|parent| {
            parent
                .spec
                .first
                .iter()
                .any(|f| f.fixed && f.kind == t.spec.name && same(&f.name, self.name()))
        }) {
            return Err(fail(
                400,
                "BadRequest",
                format!(
                    "'{}' exists as long as its parent and cannot be deleted.",
                    self.display()
                ),
            ));
        }
        for child in t.children().filter(|child| !child.spec.holds.is_empty()) {
            if children(tx, &self.key(), &store::types([child.key.as_str()]))? > 0 {
                return Err(fail(
                    409,
                    &child.spec.holds,
                    format!(
                        "Cannot delete '{}' while nested resources of type {} exist. Delete them first.",
                        self.display(),
                        child.full
                    ),
                ));
            }
        }
        Ok(())
    }

    /// Refuse a second user of a target that serves only one. `stored` is the
    /// parent of a target that is an element.
    pub fn exclusive(
        &self,
        tx: &Transaction<'_>,
        reference: &Reference,
        id: &str,
        key: &str,
        stored: &str,
        repeated: bool,
    ) -> Result<()> {
        if reference.exclusive.is_empty() {
            return Ok(());
        }
        let mut source: Option<String> = tx
            .query_row(
                "SELECT source FROM azure_arm_references
                 WHERE target=? AND source<>? AND in_use<>'' LIMIT 1",
                [key, &self.key()],
                |row| row.get(0),
            )
            .optional()?;
        if stored != key {
            source = self
                .element_uses(tx, stored)?
                .into_iter()
                .find(|used| used.key == key)
                .map(|used| used.source)
                .or(source);
        }
        if repeated {
            source = Some("another element of this resource".into());
        }
        match source {
            None => Ok(()),
            Some(source) => Err(fail(
                400,
                &reference.exclusive,
                format!("'{id}' is already in use by {source}."),
            )),
        }
    }

    /// Refuse a target that resources of two types would use although one of
    /// the types needs it for itself. A reference that does not keep its
    /// target, such as a subnet that a firewall rule allows, is no use of it.
    pub fn dedicated(
        &self,
        tx: &Transaction<'_>,
        reference: &Reference,
        id: &str,
        key: &str,
    ) -> Result<()> {
        if reference.in_use.is_empty() {
            return Ok(());
        }
        let uses: Vec<(String, String, String)> = tx
            .prepare_cached(
                "SELECT s.id, s.type, r.path FROM azure_arm_references r
                 JOIN azure_arm_resources s ON s.key=r.source
                 WHERE r.target=? AND s.type<>? AND r.in_use<>'' ORDER BY s.seq",
            )?
            .query_map([key, &self.target().key], |row| {
                Ok((row.get(0)?, row.get(1)?, row.get(2)?))
            })?
            .collect::<rusqlite::Result<_>>()?;
        for (source, kind, path) in uses {
            let declared = find_type(&kind).and_then(|t| {
                t.spec
                    .refs
                    .iter()
                    .find(|r| r.path == path && !r.dedicated.is_empty())
            });
            let code = if reference.dedicated.is_empty() {
                declared.map_or("", |r| r.dedicated.as_str())
            } else {
                &reference.dedicated
            };
            if !code.is_empty() {
                return Err(fail(
                    400,
                    code,
                    format!(
                        "'{id}' cannot be used together with '{source}', because one of them needs it for itself."
                    ),
                ));
            }
        }
        Ok(())
    }

    /// Delete the resources outside of a deleted tree whose reference to it
    /// does not outlive the target.
    pub fn cascade(&self, tx: &Transaction<'_>, key: &str, below: &str) -> Result<()> {
        let uses: Vec<(String, String, String)> = tx
            .prepare_cached(
                "SELECT r.source, r.path, s.type FROM azure_arm_references r
                 JOIN azure_arm_resources s ON s.key=r.source
                 WHERE (r.target=?1 OR r.target LIKE ?2 ESCAPE '\\')
                 AND NOT (r.source=?1 OR r.source LIKE ?2 ESCAPE '\\')",
            )?
            .query_map([key, below], |row| {
                Ok((row.get(0)?, row.get(1)?, row.get(2)?))
            })?
            .collect::<rusqlite::Result<_>>()?;
        let doomed: BTreeSet<String> = uses
            .into_iter()
            .filter(|(_, path, kind)| {
                find_type(kind)
                    .is_some_and(|t| t.spec.refs.iter().any(|r| r.cascade && r.path == *path))
            })
            .map(|(source, ..)| source)
            .collect();
        for source in doomed {
            exactly_one(tx.execute("DELETE FROM azure_arm_resources WHERE key=?", [source])?)?;
        }
        Ok(())
    }
}

fn holding(
    tx: &Transaction<'_>,
    source: &str,
    member: &[&str],
    holders: &[&str],
) -> Result<Holding> {
    let mut out = Holding::new();
    let Some(found) = find(tx, source)? else {
        return Ok(out);
    };
    let mut at = member
        .iter()
        .position(|step| holders.contains(step))
        .map_or(0, |i| i + 1);
    if member.get(at) == Some(&"[]") {
        at += 1;
    }
    for element in objects(&found.document, &member[..at]) {
        let named = collect(element, &member[at..]);
        for (i, id) in named.iter().enumerate() {
            if !named[..i].iter().any(|other| same(other, id)) {
                out.entry(lower(id))
                    .or_default()
                    .push(json!({"id":element["id"]}));
            }
        }
    }
    Ok(out)
}

/// A reference of another resource to an element of a resource.
pub(super) struct ElementUse {
    pub key: String,
    pub source: String,
    pub in_use: String,
}

impl Call<'_> {
    /// The references to the elements of a resource. The store has one to the
    /// resource; its source names the element.
    pub fn element_uses(&self, tx: &Transaction<'_>, owner: &str) -> Result<Vec<ElementUse>> {
        let found: Vec<(String, String, String, String)> = tx
            .prepare_cached(
                "SELECT s.key, s.document, r.path, r.in_use FROM azure_arm_references r
                 JOIN azure_arm_resources s ON s.key=r.source
                 WHERE r.target=? AND s.key<>? AND r.in_use<>'' ORDER BY s.seq, r.path",
            )?
            .query_map([owner, &self.key()], |row| {
                Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?))
            })?
            .collect::<rusqlite::Result<_>>()?;
        let mut out = Vec::new();
        for (source, document, path, in_use) in found {
            let document: Value = serde_json::from_str(&document).map_err(|_| super::internal())?;
            for id in collect(&document, &steps(&path)) {
                if let Some((key, _)) = parse_id(&id).filter(|(key, _)| {
                    key.strip_prefix(owner)
                        .is_some_and(|rest| rest.starts_with('/'))
                }) {
                    out.push(ElementUse {
                        key,
                        source: source.clone(),
                        in_use: in_use.clone(),
                    });
                }
            }
        }
        Ok(out)
    }
}

/// Whether the document of the parent has the element with a key.
pub(super) fn holds(t: &Type, document: &Value, key: &str) -> bool {
    lookup(document, &t.spec.within)
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .any(|element| same(text(element, "id"), key))
}
