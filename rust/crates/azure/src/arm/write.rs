//! Creating, changing and deleting resources.
use super::{
    Answer, Failure, Map, Result,
    call::{Call, parse_id},
    fail,
    hooks::{self, Change},
    malformed,
    model::{Model, Schema},
    refuse,
    spec::{self, Kind, definition},
    store::{self, Row, children, exactly_one, find, rows},
    value::{
        any_of, assign, carries, collect, each_object, equal, items, join, lookup, same, steps,
        text,
    },
};
use rusqlite::{OptionalExtension, Transaction, params};
use serde_json::{Value, json};
use std::collections::{BTreeMap, BTreeSet};
use tenka_sim_rules::{
    azure::{TENANT, groups::LOCATIONS},
    policy::lower,
};

const IDENTITY: &str = "microsoft.managedidentity/userassignedidentities";

/// A location without the spaces and capitals of its display name.
pub(super) fn location(text: &str) -> String {
    lower(&text.replace(' ', ""))
}

/// The stored side of a reference.
struct Target {
    key: String,
    path: &'static str,
    in_use: &'static str,
}

/// Whether a new resource of a type can have the name.
pub(super) fn admits(t: &spec::Type, name: &str) -> Result<()> {
    if !t.spec.names(name) {
        return Err(fail(
            400,
            "InvalidResourceName",
            format!(
                "Resource name '{name}' is invalid. It must match {}.",
                t.spec.name_pattern()
            ),
        ));
    }
    if t.spec.hooked("NameRule") {
        hooks::name(&t.full, name)?;
    }
    Ok(())
}

impl Call<'_> {
    pub fn group_missing(&self) -> Failure {
        fail(
            404,
            "ResourceGroupNotFound",
            format!("Resource group '{}' could not be found.", self.group),
        )
    }

    fn parent_missing(name: &str) -> Failure {
        fail(
            404,
            "ParentResourceNotFound",
            format!(
                "Can not perform requested operation on nested resource. Parent resource '{name}' not found."
            ),
        )
    }

    /// Tell a missing group or parent from a missing resource.
    pub fn scope_exists(&self, tx: &Transaction<'_>, parents: usize) -> Result<()> {
        if self.target().group {
            return Ok(());
        }
        find(tx, &self.group_key())?.ok_or_else(|| self.group_missing())?;
        for (i, name) in self.names.iter().enumerate().take(parents) {
            find(tx, &self.key_at(i))?.ok_or_else(|| Self::parent_missing(name))?;
        }
        Ok(())
    }

    pub fn not_found(&self) -> Failure {
        if self.target().group {
            return self.group_missing();
        }
        fail(
            404,
            "ResourceNotFound",
            format!(
                "The Resource '{}' under resource group '{}' was not found.",
                self.display(),
                self.group
            ),
        )
    }

    /// The addressed resource, or the 404 that fits.
    pub fn read(&self, tx: &Transaction<'_>) -> Result<Row> {
        match find(tx, &self.key())? {
            Some(row) => Ok(row),
            None => {
                self.scope_exists(tx, self.names.len().saturating_sub(1))?;
                Err(self.not_found())
            }
        }
    }

    /// The `id` and `name` of a body have to name the target.
    pub fn identity_fields(&self, body: &mut Value) -> Result<()> {
        let Some(object) = body.as_object_mut() else {
            return Ok(());
        };
        if let Some(Value::String(id)) = object.get("id") {
            if !same(id, &self.key()) {
                return Err(malformed("member 'id' does not match the request URI."));
            }
            object.remove("id");
        }
        if let Some(Value::String(name)) = object.get("name") {
            if !same(name, self.name()) {
                return Err(refuse(
                    "Renaming a resource is not supported; member 'name' must match the request URI.",
                ));
            }
            object.remove("name");
        }
        Ok(())
    }

    /// Refuse the unsupported and secret members of a body.
    pub fn admitted(&self, body: &Value) -> Result<()> {
        let spec = &self.target().spec;
        for (path, reason) in &spec.unsupported {
            if carries(body, path) {
                return Err(refuse(format!(
                    "Member '{path}' is not supported by the simulator: {reason}"
                )));
            }
        }
        for path in &spec.secrets {
            if carries(body, path) {
                return Err(refuse(format!(
                    "Member '{path}' would carry a secret; the simulator never accepts or stores secret values."
                )));
            }
        }
        let Some(tags) = body.get("tags").and_then(Value::as_object) else {
            return Ok(());
        };
        if tags.len() > 50 {
            return Err(fail(
                400,
                "InvalidTagCount",
                "A resource can have at most 50 tags.",
            ));
        }
        let wrong = |(name, value): (&String, &Value)| {
            name.is_empty()
                || name.len() > 512
                || value.as_str().is_some_and(|v| v.len() > 256)
                || name.contains(['<', '>', '%', '&', '\\', '?', '/'])
        };
        if tags.iter().any(wrong) {
            return Err(fail(
                400,
                "InvalidTagNameCharacters",
                "Tag names must be 1-512 characters without <>%&\\?/ and values at most 256 characters.",
            ));
        }
        Ok(())
    }

    /// Create or replace the addressed resource, wherever it is kept.
    pub fn place(&self, tx: &Transaction<'_>) -> Result<Answer> {
        let spec = &self.target().spec;
        if !spec.within.is_empty() {
            return self.write_element(tx);
        }
        if spec.data_plane {
            return hooks::data_plane(self, tx);
        }
        self.put(tx)
    }

    /// The addressed resource as it is returned, wherever it is kept, and
    /// the bytes of its text.
    pub fn current(&self, tx: &Transaction<'_>) -> Result<Option<(Value, usize)>> {
        let spec = &self.target().spec;
        let found = if !spec.within.is_empty() {
            let Some(stored) = find(tx, &self.outer()?.key())? else {
                return Ok(None);
            };
            let elements = items(&stored.document, &spec.within);
            self.element_at(elements).map(|at| elements[at].clone())
        } else if spec.data_plane {
            let get = self
                .target()
                .operation(Kind::Get)
                .ok_or_else(super::internal)?;
            match hooks::data_plane(&self.inner(get, self.names.clone()), tx) {
                Ok((_, document)) => document,
                Err(missing) if missing.status == 404 => None,
                Err(other) => return Err(other),
            }
        } else {
            return match find(tx, &self.key())? {
                Some(row) => Ok(Some((self.observed(tx, row.document)?, row.size))),
                None => Ok(None),
            };
        };
        Ok(found.map(|document| {
            let size = store::written(&document, true).len();
            (document, size)
        }))
    }

    /// Create or replace the addressed resource.
    pub fn put(&self, tx: &Transaction<'_>) -> Result<Answer> {
        let mut body = self.body.clone();
        self.identity_fields(&mut body)?;
        self.admitted(&body)?;
        let existing = find(tx, &self.key())?;
        if existing.is_none() {
            admits(self.target(), self.name())?;
        }
        self.conditions(existing.as_ref().map(|row| &row.document))?;
        let (status, document) = self.write(tx, &body, body.clone(), existing.as_ref())?;
        Ok((status, Some(self.observed(tx, document)?)))
    }

    /// Build, check and store the next document. `request` holds the members
    /// that the caller sent.
    pub fn write(
        &self,
        tx: &Transaction<'_>,
        request: &Value,
        content: Value,
        existing: Option<&Row>,
    ) -> Result<(u16, Value)> {
        let t = self.target();
        let key = self.key();
        let parent_key = self.parent_key();
        let mut parent = Value::Null;
        if !t.group {
            parent = find(tx, &self.group_key())?
                .ok_or_else(|| self.group_missing())?
                .document;
            if t.parent().is_some() {
                let name = &self.names[self.names.len() - 2];
                parent = find(tx, &parent_key)?
                    .ok_or_else(|| Self::parent_missing(name))?
                    .document;
            }
        }
        if existing.is_none() {
            self.capacity(tx, &parent_key)?;
        }
        let previous = existing.map_or(&Value::Null, |row| &row.document);
        let mut document = self.build(content, previous, &parent)?;
        let targets = self.references(tx, &mut document)?;
        self.identity(tx, &mut document, previous)?;
        if t.spec.hooked("Check") {
            let siblings = rows(
                tx,
                "parent=? AND type=? AND key<>? ORDER BY seq",
                params![parent_key, t.key, key],
            )?;
            let mut children = BTreeMap::new();
            for child in t.children() {
                children.insert(
                    child.spec.name.as_str(),
                    store::below(tx, &key, &child.key)?,
                );
            }
            hooks::check(
                &t.full,
                &mut Change {
                    request,
                    document: &mut document,
                    previous,
                    parent: if t.parent().is_some() {
                        &parent
                    } else {
                        &Value::Null
                    },
                    siblings: store::documents(siblings),
                    children,
                    name: self.name(),
                    key: &key,
                    tx,
                    taken: None,
                    host: self.host,
                },
            )?;
        }
        if existing.is_some() {
            self.elements_kept(tx, &document)?;
        }
        let id = text(&document, "id").to_owned();
        let document = self.projected(document);
        let data = store::encoded(&document)?;
        let mut status = 200;
        match existing {
            None => {
                tx.execute(
                    "INSERT INTO azure_arm_resources VALUES(?,?,?,?,?,?,?,1)",
                    params![
                        key,
                        id,
                        tenka_sim_rules::azure::SUBSCRIPTION,
                        parent_key,
                        t.key,
                        data,
                        store::next_seq(tx)?
                    ],
                )?;
                if self
                    .bound
                    .op
                    .responses
                    .get("201")
                    .is_some_and(|body| !body.is_empty())
                {
                    status = 201;
                }
            }
            Some(row) => exactly_one(tx.execute(
                "UPDATE azure_arm_resources SET document=?, generation=generation+1
                 WHERE key=? AND generation=?",
                params![data, row.key, row.generation],
            )?)?,
        }
        tx.execute("DELETE FROM azure_arm_references WHERE source=?", [&key])?;
        for target in targets {
            tx.execute(
                "INSERT OR IGNORE INTO azure_arm_references VALUES(?,?,?,?)",
                params![key, target.key, target.path, target.in_use],
            )?;
        }
        if existing.is_none() {
            if t.spec.data_plane {
                hooks::data_created(self, tx)?;
            }
            for first in &t.spec.first {
                let child = spec::find_type(&lower(&format!(
                    "{}/{}",
                    self.bound.provider().namespace,
                    first.kind
                )))
                .and_then(|child| child.operation(Kind::Put))
                .ok_or_else(super::internal)?;
                let mut names = self.names.clone();
                names.push(first.name.clone());
                self.inner(child, names)
                    .write(tx, &Value::Null, first.body.clone(), None)?;
            }
            if t.spec.hooked("Created") {
                hooks::created(self, tx, &document)?;
            }
        }
        if !self.rehearsal {
            // A rehearsal checks all of its writes at once.
            store::within_budget(tx)?;
        }
        Ok((status, document))
    }

    /// The limits of the parent, of names and of the whole catalog.
    fn capacity(&self, tx: &Transaction<'_>, parent_key: &str) -> Result<()> {
        let t = self.target();
        let quota = |what: String| {
            fail(
                409,
                "QuotaExceeded",
                format!("The simulator allows at most {what}."),
            )
        };
        if children(tx, parent_key, &store::types(t.set()))? >= t.spec.limit {
            let collection = match t.parent() {
                Some(parent) if !t.spec.set.is_empty() => {
                    format!("{} {}", parent.full, t.spec.set)
                }
                _ => t.full.clone(),
            };
            return Err(quota(format!(
                "{} {collection} per parent scope",
                t.spec.limit
            )));
        }
        let all: i64 = tx.query_row("SELECT count(*) FROM azure_arm_resources", [], |row| {
            row.get(0)
        })?;
        if all >= store::RESOURCES {
            return Err(quota(format!(
                "{} Azure Resource Manager resources",
                store::RESOURCES
            )));
        }
        if t.spec.global_name {
            let end = store::escaped(&lower(&format!("/{}/{}", t.leaf(), self.name())));
            let taken: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM azure_arm_resources WHERE type=? AND key LIKE ? ESCAPE '\\')",
                params![t.key, format!("%{end}")],
                |row| row.get(0),
            )?;
            if taken {
                return Err(fail(
                    409,
                    "Conflict",
                    format!(
                        "The name '{}' is already in use by another {} in this environment.",
                        self.name(),
                        t.full
                    ),
                ));
            }
        }
        Ok(())
    }

    /// The next document: the checked content with the members that the server
    /// owns.
    fn build(&self, mut document: Value, previous: &Value, parent: &Value) -> Result<Value> {
        let t = self.target();
        let model = t.model();
        let answer = model.view(&t.response);
        if !document.is_object() {
            document = json!({});
        }
        if !previous.is_null() {
            immutable(&mut document, previous, model, &definition(&t.request), "")?;
        }
        let mut name = self.name();
        let id = if t.group {
            format!(
                "/subscriptions/{}/resourceGroups/{name}",
                tenka_sim_rules::azure::SUBSCRIPTION
            )
        } else if t.parent().is_none() {
            format!("{}/providers/{}/{name}", text(parent, "id"), t.full)
        } else {
            format!("{}/{}/{name}", text(parent, "id"), t.leaf())
        };
        let id = previous.get("id").and_then(Value::as_str).unwrap_or(&id);
        name = previous.get("name").and_then(Value::as_str).unwrap_or(name);
        document["id"] = json!(id);
        document["name"] = json!(name);
        if answer.properties.contains_key("type") {
            document["type"] = json!(t.full);
        }
        if let Some(member) = answer.properties.get("location") {
            if t.spec.global {
                self.at_global(&document)?;
                document["location"] = json!("global");
            } else if model.read_only(member) {
                if let Some(location) = parent.get("location").filter(|l| !l.is_null()) {
                    document["location"] = location.clone();
                }
            } else if t.parent().is_none() {
                document["location"] = json!(self.located(&document, previous, name)?);
            }
        }
        if answer.properties.contains_key("systemData") {
            let now = self.stamp();
            let prior = previous.get("systemData").filter(|d| d.is_object());
            document["systemData"] = json!({
                "createdBy": prior.map_or(self.subject, |d| text(d, "createdBy")),
                "createdByType": "User",
                "createdAt": prior.map_or(now.as_str(), |d| text(d, "createdAt")),
                "lastModifiedBy": self.subject,
                "lastModifiedByType": "User",
                "lastModifiedAt": now,
            });
        }
        if let Some(etag) = answer.properties.get("etag")
            && (t.versioned || model.read_only(etag))
        {
            document["etag"] = json!(format!("W/\"{}\"", self.uuid()?));
        }
        if answer
            .properties
            .get("properties")
            .is_some_and(|p| model.merged(p).properties.contains_key("provisioningState"))
        {
            assign(&mut document, "properties.provisioningState", "Succeeded");
        }
        for (path, rule) in &t.spec.generate {
            let prior = lookup(previous, path).cloned();
            let given = lookup(&document, path).cloned();
            let value = match rule.as_str() {
                Some("$uuid") => match given.or(prior) {
                    Some(value) => value,
                    None => self.uuid()?.into(),
                },
                Some("$tenant") => TENANT.into(),
                Some("$kept") => match given.or(prior) {
                    Some(value) => value,
                    None => continue,
                },
                Some("$now") => self.stamp().into(),
                Some("$created") => prior.unwrap_or_else(|| self.stamp().into()),
                _ => given.unwrap_or_else(|| match rule.get("$initially") {
                    Some(initial) => prior.unwrap_or_else(|| initial.clone()),
                    None => rule.clone(),
                }),
            };
            assign(&mut document, path, value);
        }
        Ok(document)
    }

    fn location_required() -> Failure {
        fail(
            400,
            "LocationRequired",
            "The location property is required for this definition.",
        )
    }

    fn at_global(&self, document: &Value) -> Result<()> {
        match text(document, "location") {
            "" => Err(Self::location_required()),
            at if same(at, "global") => Ok(()),
            at => Err(fail(
                400,
                "LocationNotAvailableForResourceType",
                format!(
                    "The provided location '{at}' is not available for resource type '{}'. The resource type exists only in 'global'.",
                    self.target().full
                ),
            )),
        }
    }

    /// The canonical location of a resource, which never changes.
    fn located(&self, document: &Value, previous: &Value, name: &str) -> Result<&'static str> {
        let given = text(document, "location");
        if given.is_empty() {
            return Err(Self::location_required());
        }
        let at = LOCATIONS
            .into_iter()
            .find(|l| *l == location(given))
            .ok_or_else(|| {
                fail(
                    400,
                    "LocationNotAvailableForResourceType",
                    format!(
                        "The provided location is not available for resource type '{}'. List of available regions for the resource type is '{}'.",
                        self.target().full,
                        LOCATIONS.join(",")
                    ),
                )
            })?;
        let before = text(previous, "location");
        if previous.is_null() || same(before, at) {
            return Ok(at);
        }
        Err(if self.target().group {
            fail(
                409,
                "InvalidResourceGroupLocation",
                format!(
                    "Invalid resource group location '{at}'. The resource group '{name}' already exists in location '{before}'."
                ),
            )
        } else {
            fail(
                409,
                "InvalidResourceLocation",
                format!(
                    "The resource '{name}' already exists in location '{before}'. A resource with the same name cannot be created in location '{at}'."
                ),
            )
        })
    }

    /// Resolve every reference to a live resource.
    fn references(&self, tx: &Transaction<'_>, document: &mut Value) -> Result<Vec<Target>> {
        let mut out = Vec::new();
        let mut used = BTreeSet::new();
        for reference in &self.target().spec.refs {
            if reference.bare {
                let path = reference.path.trim_end_matches(".id");
                each_object(document, &steps(path), &mut |holder: &mut Map| {
                    // Clients send empty properties where the definition of a
                    // new resource requires them.
                    if holder
                        .get("properties")
                        .and_then(Value::as_object)
                        .is_some_and(Map::is_empty)
                    {
                        holder.remove("properties");
                    }
                    if holder.len() != 1 || holder.get("id").is_none_or(Value::is_null) {
                        return Err(refuse(format!(
                            "Member '{path}' must contain only the id of an existing {}.",
                            reference.first_type()
                        )));
                    }
                    Ok(())
                })?;
            }
            for id in collect(document, &steps(&reference.path)) {
                let types: Vec<&str> = reference.types().collect();
                let found = match parse_id(&id).filter(|(_, kind)| any_of(kind, &types)) {
                    Some((key, kind)) => self.holder(tx, &key, &kind)?.map(|stored| (key, stored)),
                    None => None,
                };
                let Some((key, stored)) = found else {
                    return Err(fail(
                        400,
                        "InvalidResourceReference",
                        format!(
                            "Resource '{id}' referenced by member '{}' was not found as a {} in this subscription.",
                            reference.path,
                            types.join(" or ")
                        ),
                    ));
                };
                self.exclusive(tx, reference, &id, &key, &stored, used.contains(&key))?;
                self.dedicated(tx, reference, &id, &key)?;
                if !reference.exclusive.is_empty() {
                    used.insert(key);
                }
                out.push(Target {
                    key: stored,
                    path: &reference.path,
                    in_use: &reference.in_use,
                });
            }
        }
        Ok(out)
    }

    /// Assign the principal of the resource and resolve the identities that
    /// the user names.
    fn identity(&self, tx: &Transaction<'_>, document: &mut Value, previous: &Value) -> Result<()> {
        let Some(identity) = document.get_mut("identity").and_then(Value::as_object_mut) else {
            return Ok(());
        };
        let kind = identity
            .get("type")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned();
        let folded = lower(&kind);
        let named = identity
            .get("userAssignedIdentities")
            .and_then(Value::as_object)
            .is_some_and(|assigned| !assigned.is_empty());
        if folded.contains("userassigned") != named {
            return Err(fail(
                400,
                "InvalidIdentity",
                format!(
                    "Identity type '{kind}' must list user-assigned identities exactly when it includes UserAssigned."
                ),
            ));
        }
        if folded.contains("systemassigned") {
            let principal = match lookup(previous, "identity.principalId") {
                Some(Value::String(principal)) => principal.clone(),
                _ => self.uuid()?,
            };
            identity.insert("principalId".into(), principal.into());
            identity.insert("tenantId".into(), TENANT.into());
        } else {
            identity.remove("principalId");
            identity.remove("tenantId");
        }
        let assigned = identity
            .get_mut("userAssignedIdentities")
            .and_then(Value::as_object_mut);
        for (id, value) in assigned.into_iter().flatten() {
            let stored = match parse_id(id).filter(|(_, kind)| kind == IDENTITY) {
                Some((key, _)) => find(tx, &key)?,
                None => None,
            };
            let stored = stored.ok_or_else(|| {
                fail(
                    400,
                    "InvalidIdentity",
                    format!("User-assigned identity '{id}' was not found in this subscription."),
                )
            })?;
            let of = |member: &str| stored.document["properties"][member].clone();
            *value = json!({"principalId":of("principalId"),"clientId":of("clientId")});
        }
        Ok(())
    }

    pub fn patch(&self, tx: &Transaction<'_>) -> Result<Answer> {
        let mut body = self.body.clone();
        self.identity_fields(&mut body)?;
        self.admitted(&body)?;
        let existing = self.read(tx)?;
        let stored = &existing.document;
        self.conditions(Some(stored))?;
        let t = self.target();
        let model = t.model();
        if let Some(own) = self.bound.body() {
            immutable(&mut body, stored, model, &definition(&own.schema), "")?;
        }
        if let Some(Value::String(at)) = body.get("location")
            && location(at) != location(text(stored, "location"))
        {
            return Err(unchangeable("location"));
        }
        let merged = merge(model, &definition(&t.request), stored, &body);
        let (_, document) = self.write(tx, &body, merged, Some(&existing))?;
        Ok((200, Some(self.observed(tx, document)?)))
    }

    pub fn remove(&self, tx: &Transaction<'_>) -> Result<Answer> {
        let op = &self.bound.op;
        let key = self.key();
        let existing = find(tx, &key)?;
        if existing.is_none() {
            self.scope_exists(tx, self.names.len().saturating_sub(1))?;
        }
        self.conditions(existing.as_ref().map(|row| &row.document))?;
        if existing.is_none() {
            if op.responds("204") && !self.target().group {
                return Ok((204, None));
            }
            return Err(self.not_found());
        }
        self.removable(tx)?;
        let below = format!("{}/%", store::escaped(&key));
        let blocked: Option<(String, String, String)> = tx
            .query_row(
                "SELECT source, path, in_use FROM azure_arm_references
                 WHERE in_use<>'' AND (target=?1 OR target LIKE ?2 ESCAPE '\\')
                 AND NOT (source=?1 OR source LIKE ?2 ESCAPE '\\') ORDER BY source, path LIMIT 1",
                [&key, &below],
                |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
            )
            .optional()?;
        if let Some((source, path, in_use)) = blocked {
            return Err(fail(
                409,
                &in_use,
                format!(
                    "The resource cannot be deleted because '{source}' references it through member '{path}'."
                ),
            ));
        }
        self.cascade(tx, &key, &below)?;
        hooks::data_released(self, tx, &key, &below)?;
        // A reference that does not keep its target is released. The
        // referring document keeps the ID, as Azure does.
        tx.execute(
            "DELETE FROM azure_arm_references WHERE target=?1 OR target LIKE ?2 ESCAPE '\\'
             OR source=?1 OR source LIKE ?2 ESCAPE '\\'",
            [&key, &below],
        )?;
        tx.execute(
            "DELETE FROM azure_arm_resources WHERE key LIKE ? ESCAPE '\\'",
            [&below],
        )?;
        exactly_one(tx.execute("DELETE FROM azure_arm_resources WHERE key=?", [&key])?)?;
        tx.execute(
            "DELETE FROM azure_arm_records WHERE scope=? OR scope LIKE ? ESCAPE '\\'",
            [&key, &below],
        )?;
        let status = [200, 204, 202]
            .into_iter()
            .find(|code| op.responds(&code.to_string()))
            .unwrap_or(200);
        Ok((status, None))
    }
}

fn unchangeable(path: &str) -> Failure {
    fail(
        400,
        "PropertyChangeNotAllowed",
        format!("Changing property '{path}' is not allowed."),
    )
}

/// Refuse a change of a member that is set once, and keep its stored value
/// where an update leaves it out.
fn immutable(
    document: &mut Value,
    previous: &Value,
    model: &Model,
    s: &Schema,
    at: &str,
) -> Result<()> {
    for (name, member) in model.merged(s).properties {
        let path = join(at, name);
        if path == "location" {
            // The location has an error of its own.
            continue;
        }
        let old = previous.get(name);
        if member.create_only() {
            match (old, document.get(name)) {
                (Some(old), Some(value)) if !equal(old, value) => return Err(unchangeable(&path)),
                (Some(old), None) => document[name] = old.clone(),
                _ => {}
            }
            continue;
        }
        let Some(old) = old.filter(|old| old.is_object()) else {
            continue;
        };
        if !model.is_object(member) || model.merged(member).properties.is_empty() {
            continue;
        }
        match document.get_mut(name) {
            Some(inner) if inner.is_object() => immutable(inner, old, model, member, &path)?,
            Some(_) => {}
            None => {
                let mut inner = json!({});
                immutable(&mut inner, old, model, member, &path)?;
                if inner.as_object().is_some_and(|inner| !inner.is_empty()) {
                    document[name] = inner;
                }
            }
        }
    }
    Ok(())
}

/// Apply the body of a PATCH. Objects merge member by member; maps such as
/// tags, arrays and simple values replace the stored value.
fn merge(model: &Model, s: &Schema, stored: &Value, patch: &Value) -> Value {
    let mut out = stored.clone();
    let view = model.merged(s);
    for (key, value) in patch.as_object().into_iter().flatten() {
        let inner = view
            .properties
            .get(key.as_str())
            .filter(|member| !model.merged(member).properties.is_empty());
        out[key] = match (inner, out.get(key)) {
            (Some(member), Some(prior)) if prior.is_object() && value.is_object() => {
                merge(model, member, prior, value)
            }
            _ => value.clone(),
        };
    }
    out
}
