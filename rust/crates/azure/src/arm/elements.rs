//! Named elements that a resource holds in arrays, such as the probes and
//! rules of a load balancer. They have resource IDs, refer to one another, and
//! some have operations of their own.
use super::{
    Answer, Result,
    call::{Call, parse_id},
    fail,
    related::holds,
    spec::{Kind, find_type},
    store::find,
    value::{assign, items, lookup, same, text},
};
use regex::Regex;
use rusqlite::Transaction;
use serde_json::{Value, json};
use std::{collections::BTreeMap, sync::LazyLock};
use tenka_sim_rules::policy::lower;

/// The most elements in one array.
pub(super) const ELEMENTS: usize = 50;

impl Call<'_> {
    /// Serve an operation on an element of the parent.
    pub fn element(&self, tx: &Transaction<'_>) -> Result<Answer> {
        if matches!(self.bound.kind, Kind::Put | Kind::Delete) {
            return self.write_element(tx);
        }
        let outer = self.outer()?;
        self.scope_exists(tx, outer.names.len())?;
        let stored = outer.read(tx)?;
        let elements = items(&stored.document, &self.target().spec.within);
        if self.bound.kind == Kind::List {
            let pageable = self
                .bound
                .op
                .pageable
                .as_ref()
                .ok_or_else(super::internal)?;
            let mut out = json!({});
            out[&pageable.item_name] = json!(elements);
            return Ok((200, Some(out)));
        }
        let at = self.element_at(elements).ok_or_else(|| self.not_found())?;
        Ok((200, Some(elements[at].clone())))
    }

    /// The call for the resource that holds the addressed element.
    pub fn outer(&self) -> Result<Call<'_>> {
        let t = self.target();
        let put = t
            .parent()
            .and_then(|parent| parent.operation(Kind::Put))
            .ok_or_else(super::internal)?;
        Ok(self.inner(put, self.names[..t.chain().len() - 1].to_vec()))
    }

    /// The key of the stored resource that a key names: the resource itself,
    /// or the parent of an element.
    pub fn holder(&self, tx: &Transaction<'_>, key: &str, kind: &str) -> Result<Option<String>> {
        let Some(t) = find_type(kind) else {
            return Ok(None);
        };
        let element = !t.spec.within.is_empty();
        let stored = if element {
            key.rsplit_once(&format!("/{}/", lower(t.leaf())))
                .map_or(key, |(parent, _)| parent)
        } else {
            key
        };
        Ok(find(tx, stored)?
            .filter(|row| !element || holds(t, &row.document, key))
            .map(|_| stored.to_owned()))
    }

    /// Refuse to take away an element that another resource needs.
    pub fn elements_kept(&self, tx: &Transaction<'_>, document: &Value) -> Result<()> {
        if !self.target().children().any(|t| !t.spec.within.is_empty()) {
            return Ok(());
        }
        for used in self.element_uses(tx, &self.key())? {
            let gone = parse_id(&used.key)
                .and_then(|(_, kind)| find_type(&kind))
                .is_some_and(|t| !t.spec.within.is_empty() && !holds(t, document, &used.key));
            if gone {
                return Err(fail(
                    409,
                    &used.in_use,
                    format!(
                        "'{}' cannot be taken away because '{}' refers to it.",
                        used.key, used.source
                    ),
                ));
            }
        }
        Ok(())
    }

    pub fn element_at(&self, elements: &[Value]) -> Option<usize> {
        elements
            .iter()
            .position(|element| same(text(element, "name"), self.name()))
    }

    /// Replace, add or remove one element and write the parent with it, so
    /// that every rule of the parent applies.
    pub fn write_element(&self, tx: &Transaction<'_>) -> Result<Answer> {
        let outer = self.outer()?;
        let within = self.target().spec.within.as_str();
        let removing = self.bound.kind == Kind::Delete;
        let mut body = self.body.clone();
        if !removing {
            self.identity_fields(&mut body)?;
        }
        self.scope_exists(tx, outer.names.len())?;
        let stored = outer.read(tx)?;
        let mut elements = items(&stored.document, within).to_vec();
        let mut status = 200;
        match self.element_at(&elements) {
            None if removing => return Ok((204, None)),
            Some(at) if removing => {
                elements.remove(at);
            }
            None => {
                body["name"] = json!(self.name());
                elements.push(body);
                if self.bound.op.responds("201") {
                    status = 201;
                }
            }
            Some(at) => {
                body["name"] = elements[at]["name"].clone();
                elements[at] = body;
            }
        }
        let mut next = stored.document.clone();
        assign(&mut next, within, elements);
        outer.admitted(&next)?;
        let (_, document) = outer
            .write(tx, &Value::Null, next, Some(&stored))
            .map_err(|failure| {
                if removing && &*failure.code == "InvalidResourceReference" {
                    // Taking an element away can only break references to it.
                    return fail(
                        409,
                        "InUseSubResourceCannotBeDeleted",
                        format!(
                            "'{}' cannot be deleted because another part of the resource refers to it.",
                            self.display()
                        ),
                    );
                }
                failure
            })?;
        if removing {
            return Ok((200, None));
        }
        let elements = items(&document, within);
        let at = self.element_at(elements).ok_or_else(super::internal)?;
        Ok((status, Some(elements[at].clone())))
    }
}

static NAME: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r"^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9_])?$").expect("fixed pattern")
});

/// A name that Azure accepts for a network resource.
pub(super) fn network_name(name: &str) -> bool {
    name.len() <= 80 && NAME.is_match(name)
}

/// The place of an element in its document, as a JSON pointer.
pub(super) type At = String;

/// The named elements of one document while it is checked. They are addressed
/// by their places, so that the rules can read and change any of them.
#[derive(Default)]
pub(super) struct Parts {
    /// The key of each element with its place.
    known: BTreeMap<String, At>,
}

/// The element at a place, or null.
pub(super) fn at<'a>(document: &'a Value, place: &str) -> &'a Value {
    document.pointer(place).unwrap_or(&Value::Null)
}

/// The element at a place, to change it.
pub(super) fn at_mut<'a>(document: &'a mut Value, place: &str) -> Result<&'a mut Value> {
    document.pointer_mut(place).ok_or_else(super::internal)
}

impl Parts {
    /// Name the elements of an array in the properties of the document: each
    /// has a unique valid name and gets its ID, ETag and state. The members in
    /// `users` list the elements that refer to it; `link` fills them in again.
    pub fn add(&mut self, document: &mut Value, member: &str, users: &[&str]) -> Result<Vec<At>> {
        self.below(document, "", member, member, users)
    }

    /// The same for an array in the properties of an element. `segment` is the
    /// name of the collection in the IDs.
    pub fn below(
        &mut self,
        document: &mut Value,
        owner: &str,
        member: &str,
        segment: &str,
        users: &[&str],
    ) -> Result<Vec<At>> {
        let list = format!("{owner}/properties/{member}");
        let count = at(document, &list).as_array().map_or(0, Vec::len);
        if count > ELEMENTS {
            return Err(fail(
                409,
                "QuotaExceeded",
                format!("The simulator allows at most {ELEMENTS} elements in '{member}'."),
            ));
        }
        let places: Vec<At> = (0..count).map(|i| format!("{list}/{i}")).collect();
        for place in &places {
            self.named(document, owner, place, segment)?;
            let properties = at_mut(document, &format!("{place}/properties"))?;
            if let Some(properties) = properties.as_object_mut() {
                for user in users {
                    properties.remove(*user);
                }
            }
        }
        Ok(places)
    }

    /// Give one element its ID, ETag and state.
    pub fn named(
        &mut self,
        document: &mut Value,
        owner: &str,
        place: &str,
        segment: &str,
    ) -> Result<()> {
        let invalid = |message: String| Err(fail(400, "InvalidRequestFormat", message));
        let name = text(at(document, place), "name").to_owned();
        if !network_name(&name) {
            return invalid(format!(
                "Each element of '{segment}' needs a valid name of at most 80 characters."
            ));
        }
        let holder = at(document, owner);
        let id = format!("{}/{segment}/{name}", text(holder, "id"));
        let kind = format!("{}/{segment}", text(holder, "type"));
        if self.known.insert(lower(&id), place.to_owned()).is_some() {
            return invalid(format!("The name '{name}' is used twice in '{segment}'."));
        }
        let etag = document.get("etag").cloned().unwrap_or_default();
        let element = at_mut(document, place)?;
        element["id"] = json!(id);
        element["etag"] = etag;
        element["type"] = json!(kind);
        assign(element, "properties.provisioningState", "Succeeded");
        Ok(())
    }

    /// The element of a collection that a member of the properties of another
    /// element refers to, none without the member.
    pub fn target(
        &self,
        document: &mut Value,
        holder: &str,
        member: &str,
        collection: &str,
    ) -> Result<Option<At>> {
        let place = format!("{holder}/properties/{}", member.replace('.', "/"));
        if document.pointer(&place).is_none() {
            return Ok(None);
        }
        self.resolve(document, &place, member, collection).map(Some)
    }

    /// The elements that a list of references names.
    pub fn targets(
        &self,
        document: &mut Value,
        holder: &str,
        member: &str,
        collection: &str,
    ) -> Result<Vec<At>> {
        let list = format!("{holder}/properties/{}", member.replace('.', "/"));
        let count = at(document, &list).as_array().map_or(0, Vec::len);
        (0..count)
            .map(|i| self.resolve(document, &format!("{list}/{i}"), member, collection))
            .collect()
    }

    /// The element that the reference at a place names.
    pub fn resolve(
        &self,
        document: &mut Value,
        place: &str,
        member: &str,
        collection: &str,
    ) -> Result<At> {
        let id = text(at(document, place), "id").to_owned();
        let found = self.known.get(&lower(&id)).filter(|found| {
            let element = at(document, found);
            let own = format!(
                "{}/{collection}/{}",
                text(document, "id"),
                text(element, "name")
            );
            same(&id, &own)
        });
        let Some(found) = found else {
            return Err(fail(
                400,
                "InvalidResourceReference",
                format!(
                    "Member '{member}' refers to '{id}', which is not one of the {collection} of this resource."
                ),
            ));
        };
        let canonical = at(document, found)["id"].clone();
        at_mut(document, place)?["id"] = canonical;
        Ok(found.clone())
    }
}

/// Record in the target that an element refers to it.
pub(super) fn link(
    document: &mut Value,
    target: Option<&At>,
    users: &str,
    from: &str,
) -> Result<()> {
    let Some(target) = target else {
        return Ok(());
    };
    let user = json!({"id":at(document, from)["id"]});
    let element = at_mut(document, target)?;
    let path = format!("properties.{users}");
    let mut list = lookup(element, &path)
        .and_then(Value::as_array)
        .cloned()
        .unwrap_or_default();
    list.push(user);
    assign(element, &path, list);
    Ok(())
}
