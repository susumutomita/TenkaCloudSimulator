//! Creating, changing and deleting resources.
use super::{
    Map, Result,
    call::Call,
    failure, hooks, internal, invalid, precondition, read,
    spec::{Collection, Kind},
    store::{self, Row},
};
use rusqlite::Transaction;
use serde_json::Value;
use tenka_sim_rules::gcp::{PROJECT, catalog as rules};

/// The field whose stored value forbids a deletion.
fn protected<'c>(c: &'c Collection, document: &Map) -> Option<&'c str> {
    c.protection
        .iter()
        .find(|(field, value)| document.get(*field) == Some(value))
        .map(|(field, _)| field.as_str())
}

/// RFC 7396. The decoder refuses null, which would delete a member.
pub(super) fn merge(target: &mut Map, patch: Map) {
    for (key, value) in patch {
        if let Value::Object(child) = value {
            if let Some(Value::Object(existing)) = target.get_mut(&key) {
                merge(existing, child);
            } else {
                target.insert(key, child.into());
            }
        } else {
            target.insert(key, value);
        }
    }
}

fn stale(what: &str) -> super::Failure {
    failure("ABORTED", what)
}

impl Call<'_> {
    fn required(&self, c: &Collection, schema: &str) -> Result<()> {
        let schema = self.service.schema(schema).ok_or_else(internal)?;
        let method = format!("{}.{}", self.service.name(), self.id);
        for (name, p) in schema.all() {
            if p.required_for(&method)
                && !p.read_only
                && name != "name"
                && !c.relax.iter().any(|field| field == name)
                && !self.body.contains_key(name)
            {
                return Err(invalid(format!("Field '{name}' is required.")));
            }
        }
        for need in &c.needs {
            if !need.split('|').any(|field| self.body.contains_key(field)) {
                return Err(invalid(format!(
                    "Field '{}' is required.",
                    need.replace('|', "' or '")
                )));
            }
        }
        Ok(())
    }

    fn uuid(&self) -> Result<String> {
        let h = self.hex::<16>()?;
        Ok(format!(
            "{}-{}-4{}-a{}-{}",
            &h[..8],
            &h[8..12],
            &h[13..16],
            &h[17..20],
            &h[20..]
        ))
    }

    /// An output field that the server fills in at creation.
    fn generated(&self, text: &str, name: &str, id: &str, parent: &str) -> Result<Value> {
        Ok(match text {
            "$name" => name.into(),
            "$now" => self.stamp.as_str().into(),
            "$uid" => self.uuid()?.into(),
            "$etag" => self.hex::<8>()?.into(),
            "$fingerprint" => self.fingerprint()?.into(),
            "$id" => id.into(),
            "$project" => PROJECT.into(),
            "$location" => self.location.as_str().into(),
            "$parent" => parent.into(),
            _ => Value::Null,
        })
    }

    /// The ID of a new resource and the resource itself, which a request may
    /// wrap. The official method says who chooses the ID.
    fn new_id(&self, c: &Collection, parent: &str) -> Result<(String, Map)> {
        let (mut body, mut id) = (self.body.clone(), String::new());
        if self.bound.hooks.unwrap.is_some() {
            (body, id) = hooks::unwrap(self)?;
        }
        if id.is_empty() {
            if !c.id_param.is_empty() {
                id = self.text(&c.id_param).to_owned();
                if id.is_empty() {
                    return Err(invalid(format!(
                        "Query parameter {:?} is required.",
                        c.id_param
                    )));
                }
            } else if !c.id_field.is_empty() {
                let field = &c.id_field;
                id = body
                    .get(field)
                    .and_then(Value::as_str)
                    .unwrap_or_default()
                    .to_owned();
                if id.is_empty() {
                    return Err(invalid(format!("Field '{field}' is required.")));
                }
                if c.full_name {
                    let prefix = format!("{parent}/{}/", self.segment());
                    id = rules::normalize(&id)
                        .strip_prefix(&prefix)
                        .ok_or_else(|| {
                            invalid(format!(
                                "Field '{field}' must name a resource under {parent}/{}.",
                                self.segment()
                            ))
                        })?
                        .to_owned();
                }
            } else if self.bound.hooks.unwrap.is_some() {
                return Err(invalid(format!(
                    "The request does not name the new {} ID.",
                    c.id
                )));
            } else {
                return Ok((self.hex::<8>()?, body));
            }
        }
        if !c.valid_id(&id) {
            return Err(invalid(format!(
                "Resource ID {id:?} must match {}.",
                c.pattern()
            )));
        }
        Ok((id, body))
    }

    /// The output fields that every new resource of a flat API has.
    fn flat_fields(&self, c: &Collection, name: &str, document: &mut Map) -> Result<()> {
        let schema = self.service.schema(&c.schema).ok_or_else(internal)?;
        let id = self.number()?;
        let (parent, _) = name.rsplit_once('/').ok_or_else(internal)?;
        let place = match self.place.split('/').next() {
            Some("zones") => "zone",
            Some("regions") => "region",
            _ => "",
        };
        for (field, value) in [
            ("selfLinkWithId", self.link(&format!("{parent}/{id}"))),
            ("id", id),
            ("selfLink", self.link(name)),
            ("creationTimestamp", self.stamp.clone()),
            (place, self.link(&self.root())),
        ] {
            if schema.property(field).is_some() {
                document.insert(field.into(), value.into());
            }
        }
        Ok(())
    }

    pub fn create(&mut self, tx: &Transaction<'_>) -> Result<Value> {
        let c = self.collection()?;
        let api = self.service.name();
        let segment = self.segment();
        let parent = self
            .path
            .strip_suffix(segment)
            .and_then(|p| p.strip_suffix('/'))
            .ok_or_else(|| {
                invalid(format!(
                    "The create path must name the {} collection.",
                    c.id
                ))
            })?
            .to_owned();
        self.parent(tx, c, &parent)?;
        let (id, body) = self.new_id(c, &parent)?;
        self.required(c, &self.method.request)?;
        let name = format!("{parent}/{segment}/{id}");
        self.target.clone_from(&name);
        let mut document = Map::new();
        read::defaults(
            self.service.schema(&c.schema).ok_or_else(internal)?,
            &mut document,
        );
        document.extend(body);
        if c.full_name {
            document.insert(c.id_field.clone(), name.as_str().into());
        }
        let shown = if c.short_name { &id } else { &name };
        document.insert("name".into(), shown.as_str().into());
        for (field, value) in &c.generate {
            let value = match value.as_str().filter(|text| text.starts_with('$')) {
                Some(text) => self.generated(text, &name, &id, &parent)?,
                None if document.contains_key(field) => continue,
                None => value.clone(),
            };
            if !value.is_null() {
                document.insert(field.clone(), value);
            }
        }
        if self.flat() {
            self.flat_fields(c, &name, &mut document)?;
        }
        self.references(tx, c, &mut document, None)?;
        if c.hooks.fit.is_some() {
            hooks::fit(self, tx, None, &mut document)?;
        }
        self.conflicts(tx, c, &name, &document)?;
        store::fits(&document)?;
        if self.lookup(tx, &name)?.is_some() {
            return Err(failure(
                "ALREADY_EXISTS",
                format!("Resource '{name}' already exists."),
            ));
        }
        let (scope, within) = if c.project_limit {
            ("project", None)
        } else {
            ("parent", Some(parent.as_str()))
        };
        if store::count(tx, api, &c.id, within)? >= c.limit() {
            return Err(failure(
                "RESOURCE_EXHAUSTED",
                format!(
                    "The simulator allows at most {} {} per {scope}.",
                    c.limit(),
                    c.id
                ),
            ));
        }
        let row = Row {
            api: api.to_owned(),
            name,
            collection: c.id.clone(),
            id,
            document,
            seq: 0,
            generation: 1,
        };
        if !self.dry() {
            store::insert(tx, &row, &parent)?;
            self.settle(tx, c, &row)?;
        }
        self.respond(tx, row.document, Some(c.message()))
    }

    /// Bring the dependent resources up to date with a stored change, so that
    /// nobody sees one without the other.
    fn settle(&self, tx: &Transaction<'_>, c: &Collection, row: &Row) -> Result<()> {
        if c.hooks.settle.is_some() {
            hooks::settle(self, tx, &row.name, &row.document)?;
        }
        store::budget(tx)
    }

    /// No other resource of the collection may clash with this one, such as
    /// ranges of subnetworks in one network.
    fn conflicts(
        &self,
        tx: &Transaction<'_>,
        c: &Collection,
        name: &str,
        document: &Map,
    ) -> Result<()> {
        if c.hooks.conflict.is_none() {
            return Ok(());
        }
        for other in store::collection(tx, self.service.name(), &c.id)? {
            if other.name != name {
                hooks::conflict(self, document, &other.document)?;
            }
        }
        Ok(())
    }

    /// Whether the caller still sees the current resource, and may go on from
    /// it.
    fn guard(&self, current: &Map) -> Result<()> {
        let print = &self.bound.fingerprint;
        if let Some(given) = self.body.get(print)
            && Some(given) != current.get(print)
        {
            return Err(stale(
                "The fingerprint does not match the current resource; read it again before retrying.",
            ));
        }
        if self.bound.hooks.transition.is_some() {
            hooks::transition(self, current)?;
        }
        Ok(())
    }

    pub fn patch(&mut self, tx: &Transaction<'_>) -> Result<Value> {
        let c = self.collection()?;
        let mut row = self.named_target(tx)?;
        if self.set("allowMissing") {
            return Err(invalid("allowMissing is not supported by the simulator."));
        }
        let mut mask = self.text("updateMask").to_owned();
        if self.bound.hooks.unwrap.is_some() {
            (self.body, mask) = hooks::unwrap(self)?;
        }
        let replace = self.bound.kind == Kind::Replace;
        let same = |given: Option<&Value>, row: &Row| {
            given
                .and_then(Value::as_str)
                .map(|id| row.document.get(&c.id_field) == Some(&rules::normalize(id).into()))
        };
        let fields: Vec<String> = if replace {
            // A replacement keeps the ID and the output fields, and clears
            // what the body leaves out.
            if !mask.is_empty() {
                return Err(invalid("A full replacement does not take an update mask."));
            }
            if same(self.body.get(&c.id_field), &row) == Some(false) {
                return Err(invalid(format!(
                    "Field '{}' cannot change the resource ID.",
                    c.id_field
                )));
            }
            let wrapped = self.bound.hooks.unwrap.is_some();
            self.required(
                c,
                if wrapped {
                    &c.schema
                } else {
                    &self.method.request
                },
            )?;
            self.service
                .schema(&c.schema)
                .ok_or_else(internal)?
                .all()
                .filter(|(name, p)| {
                    !p.read_only && !matches!(*name, "name" | "etag") && *name != c.id_field
                })
                .map(|(name, _)| name.to_owned())
                .collect()
        } else if mask.is_empty() {
            self.body.keys().cloned().collect()
        } else {
            mask.split(',').map(|f| f.trim().to_owned()).collect()
        };
        if let (Some(Value::String(given)), Some(current)) =
            (self.body.get("etag"), row.document.get("etag"))
            && current != given
        {
            return Err(stale("The etag does not match the current resource."));
        }
        self.guard(&row.document)?;
        // A flat API merges the objects of a patch without a mask.
        let merges = self.flat() && mask.is_empty() && !replace;
        let print = &self.bound.fingerprint;
        let mut written = Vec::new();
        for field in &fields {
            if field == "etag" || !print.is_empty() && field == print {
                continue;
            }
            let value = self.body.get(field).cloned();
            if !c.id_field.is_empty()
                && *field == c.id_field
                && same(value.as_ref(), &row) == Some(true)
            {
                // The unchanged ID is no update.
                continue;
            }
            let mutable = c.mutable.contains(field);
            if merges && !mutable && value.as_ref() == row.document.get(field) {
                continue;
            }
            if !replace && !mutable {
                return Err(invalid(format!(
                    "Field {field:?} cannot be updated by the simulator."
                )));
            }
            written.push(field.as_str());
            match (value, row.document.get_mut(field)) {
                (None, _) => {
                    row.document.remove(field);
                }
                (Some(Value::Object(patch)), Some(Value::Object(current))) if merges => {
                    merge(current, patch);
                }
                (Some(value), _) => {
                    row.document.insert(field.clone(), value);
                }
            }
        }
        self.save(tx, c, row, &written)
    }

    /// A custom method writes every field of its request. One that is left
    /// out is cleared, as setLabels clears the labels.
    pub fn assign(&mut self, tx: &Transaction<'_>) -> Result<Value> {
        let c = self.collection()?;
        let mut row = self.named_target(tx)?;
        self.guard(&row.document)?;
        let mut written = Vec::new();
        let request = self
            .service
            .schema(&self.method.request)
            .ok_or_else(internal)?;
        for (field, p) in request.all() {
            if p.read_only || field == self.bound.fingerprint {
                continue;
            }
            written.push(field);
            match self.body.remove(field) {
                Some(value) => row.document.insert(field.into(), value),
                None => row.document.remove(field),
            };
        }
        self.save(tx, c, row, &written)
    }

    fn save(
        &mut self,
        tx: &Transaction<'_>,
        c: &Collection,
        mut row: Row,
        written: &[&str],
    ) -> Result<Value> {
        let document = &mut row.document;
        if !self.bound.fingerprint.is_empty() {
            document.insert(self.bound.fingerprint.clone(), self.fingerprint()?.into());
        }
        if document.contains_key("updateTime") || c.generate.contains_key("updateTime") {
            document.insert("updateTime".into(), self.stamp.as_str().into());
        }
        if document.contains_key("etag") {
            document.insert("etag".into(), self.hex::<8>()?.into());
        }
        self.references(tx, c, document, Some(written))?;
        if c.hooks.fit.is_some() {
            let before = self.lookup(tx, &row.name)?.ok_or_else(internal)?;
            hooks::fit(self, tx, Some(&before.document), document)?;
        }
        self.conflicts(tx, c, &row.name, document)?;
        if self.dry() {
            store::fits(document)?;
        } else {
            store::update(tx, &row)?;
            self.settle(tx, c, &row)?;
        }
        self.respond(tx, row.document, Some(c.message()))
    }

    pub fn remove(&mut self, tx: &Transaction<'_>) -> Result<Value> {
        let c = self.collection()?;
        let row = self.named_target(tx)?;
        let name = &row.name;
        let etag = self.text("etag");
        if !etag.is_empty() && row.document.get("etag").and_then(Value::as_str) != Some(etag) {
            return Err(stale("The etag does not match the current resource."));
        }
        if let Some(field) = protected(c, &row.document) {
            return Err(precondition(format!(
                "Resource '{name}' is protected by '{field}'; disable it before deleting."
            )));
        }
        if let Some(holder) = self.referrer(tx, &row)? {
            return Err(precondition(if self.flat() {
                format!("The resource '{name}' is already being used by '{holder}'.")
            } else {
                format!("Resource '{name}' is still referenced by '{holder}'.")
            }));
        }
        let children = store::descendants(tx, &row.api, name)?;
        if !children.is_empty() {
            let force = self.set("force") || !self.method.parameters.contains_key("force");
            if !(force && c.cascade) {
                return Err(precondition(format!(
                    "Resource '{name}' still has child resources."
                )));
            }
            let collections = &self.service.api.collections;
            if let Some(child) = children.iter().find(|child| {
                collections
                    .get(&child.collection)
                    .is_some_and(|c| protected(c, &child.document).is_some())
            }) {
                return Err(precondition(format!(
                    "Resource '{name}' has the protected child '{}'.",
                    child.name
                )));
            }
        }
        if !self.dry() {
            store::delete(tx, &row)?;
            self.settle(tx, c, &row)?;
            self.withdraw(tx)?;
        }
        // Some methods return the deleted resource, and a flat operation
        // names it as its target.
        let answers = self.method.response == c.schema || self.flat_operation();
        let deleted = if answers { row.document } else { Map::new() };
        self.respond(tx, deleted, None)
    }
}
